package main

import (
	"encoding/json"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// TestHostArgv pins the sandbox-name → host-command mapping. The point of
// the mapping is that `git-safe` never has to be installed on the host,
// while every other argv still goes to the PATH exactly as requested.
func TestHostArgv(t *testing.T) {
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name string
		in   []string
		want []string
	}{
		{
			name: "empty argv is left alone",
			in:   nil,
			want: nil,
		},
		{
			name: "unrelated commands are untouched",
			in:   []string{"git", "push", "--force", "origin", "main"},
			want: []string{"git", "push", "--force", "origin", "main"},
		},
		{
			name: "git-safe resolves to the broker's own binary",
			in:   []string{"git-safe", "push"},
			want: []string{self, "git-safe", "push"},
		},
		{
			name: "gh-safe resolves to the broker's own binary",
			in:   []string{"gh-safe", "-R", "o/r", "blocked-by", "63"},
			want: []string{self, "gh-safe", "-R", "o/r", "blocked-by", "63"},
		},
		{
			name: "gh-release resolves to the broker's own binary",
			in:   []string{"gh-release", "-R", "o/r", "add", "v1", "a.bin"},
			want: []string{self, "gh-release", "-R", "o/r", "add", "v1", "a.bin"},
		},
		{
			name: "git-sign resolves to the broker's own binary",
			in:   []string{"git-sign"},
			want: []string{self, "git-sign"},
		},
		{
			name: "git-safe arguments are preserved",
			in:   []string{"git-safe", "commit", "-m", "fix bug", "-m", "body"},
			want: []string{self, "git-safe", "commit", "-m", "fix bug", "-m", "body"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := hostArgv(tc.in)
			if !slices.Equal(got, tc.want) {
				t.Fatalf("hostArgv(%v) = %v, want %v", tc.in, got, tc.want)
			}
		})
	}
}

// newTestBroker builds a broker against a per-test tmpdir without
// starting its accept loops, so a test can inject fields (e.g. a fake
// desktopNotifier) before calling Serve. Closes itself via t.Cleanup.
// We override the on-disk layout by setting the broker's tmp dir to a
// per-test path; the production path uses /tmp/bwai-$PID, but tests need
// isolation.
func newTestBroker(t *testing.T, cfg BrokerConfig, projectDir string, extraRoots ...string) *Broker {
	t.Helper()
	tmpDir := t.TempDir()
	for _, sub := range []string{"bin", "cwd"} {
		if err := os.MkdirAll(filepath.Join(tmpDir, sub), 0o700); err != nil {
			t.Fatalf("mkdir %s: %v", sub, err)
		}
	}
	auditPath := filepath.Join(tmpDir, "broker.log")

	brokerSock := filepath.Join(tmpDir, "broker.sock")
	approveSock := filepath.Join(tmpDir, "approve.sock")
	brokerLn, err := net.Listen("unix", brokerSock)
	if err != nil {
		t.Fatalf("listen broker: %v", err)
	}
	approveLn, err := net.Listen("unix", approveSock)
	if err != nil {
		_ = brokerLn.Close()
		t.Fatalf("listen approve: %v", err)
	}
	audit, err := newAuditLogger(auditPath)
	if err != nil {
		_ = brokerLn.Close()
		_ = approveLn.Close()
		t.Fatalf("audit: %v", err)
	}
	if cfg.ApprovalTimeoutS <= 0 {
		cfg.ApprovalTimeoutS = defaultApprovalTimeoutSec
	}
	b := &Broker{
		cfg:        cfg,
		projectDir: projectDir,
		extraRoots: extraRoots,
		auditLog:   audit,
		brokerLn:   brokerLn,
		approveLn:  approveLn,
		tmpDir:     tmpDir,
		pending:    map[string]*pendingRequest{},
		notifByID:  map[uint32]*pendingRequest{},
	}
	t.Cleanup(func() {
		_ = b.Close()
	})
	return b
}

// startTestBroker builds a broker and starts its accept loops.
func startTestBroker(t *testing.T, cfg BrokerConfig, projectDir string, extraRoots ...string) *Broker {
	t.Helper()
	b := newTestBroker(t, cfg, projectDir, extraRoots...)
	go b.Serve()
	return b
}

func sendRequest(t *testing.T, sockPath string, req brokerRequest) []brokerFrame {
	t.Helper()
	conn, err := net.Dial("unix", sockPath)
	if err != nil {
		t.Fatalf("dial broker: %v", err)
	}
	defer conn.Close()
	if err := json.NewEncoder(conn).Encode(req); err != nil {
		t.Fatalf("encode req: %v", err)
	}
	var frames []brokerFrame
	dec := json.NewDecoder(conn)
	for {
		var fr brokerFrame
		if err := dec.Decode(&fr); err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			t.Fatalf("decode frame: %v", err)
		}
		frames = append(frames, fr)
	}
	return frames
}

func TestBroker_AutoAllow(t *testing.T) {
	projectDir := t.TempDir()
	cfg := BrokerConfig{
		Enabled: true,
		Rules: []Rule{
			{Match: []string{"echo", "hello"}, Action: ActionAutoAllow},
		},
	}
	b := startTestBroker(t, cfg, projectDir)
	frames := sendRequest(t, b.BrokerSocketPath(), brokerRequest{
		V: 1, Argv: []string{"echo", "hello"}, Cwd: projectDir,
	})

	// Expect: stdout("hello\n") + exit 0. Streaming may split output
	// across multiple frames, so concatenate before comparing.
	gotStdout, _, exitCode := collectStreams(t, frames)
	if gotStdout != "hello\n" {
		t.Errorf("stdout = %q, want %q", gotStdout, "hello\n")
	}
	for _, fr := range frames {
		if fr.Type == frameTypePending || fr.Type == frameTypeDenied {
			t.Errorf("unexpected frame: %+v", fr)
		}
	}
	if exitCode == nil || *exitCode != 0 {
		t.Errorf("exit code = %v, want 0", exitCode)
	}
}

// TestBroker_RunsOutsideTheProject pins the property that stops a planted
// .git/hooks or .git/config from running on the host: host commands never
// get the agent's tree as their working directory.
func TestBroker_RunsOutsideTheProject(t *testing.T) {
	projectDir := t.TempDir()
	cfg := BrokerConfig{
		Enabled: true,
		Rules:   []Rule{{Match: []string{"pwd"}, Action: ActionAutoAllow}},
	}
	b := startTestBroker(t, cfg, projectDir)
	frames := sendRequest(t, b.BrokerSocketPath(), brokerRequest{
		V: 1, Argv: []string{"pwd"}, Cwd: projectDir,
	})
	gotStdout, _, exitCode := collectStreams(t, frames)
	if exitCode == nil || *exitCode != 0 {
		t.Fatalf("exit code = %v, want 0", exitCode)
	}
	if got, want := strings.TrimSpace(gotStdout), filepath.Join(b.TmpDir(), "cwd"); got != want {
		t.Fatalf("host command ran in %q, want the broker's empty dir %q", got, want)
	}
}

func TestBroker_RejectsCwdSymlinkOutOfProject(t *testing.T) {
	projectDir := t.TempDir()
	outside := t.TempDir()
	link := filepath.Join(projectDir, "escape")
	if err := os.Symlink(outside, link); err != nil {
		t.Fatal(err)
	}
	cfg := BrokerConfig{
		Enabled: true,
		Rules:   []Rule{{Match: []string{"true"}, Action: ActionAutoAllow}},
	}
	b := startTestBroker(t, cfg, projectDir)
	frames := sendRequest(t, b.BrokerSocketPath(), brokerRequest{
		V: 1, Argv: []string{"true"}, Cwd: link,
	})
	if len(frames) != 1 || frames[0].Type != frameTypeDenied || frames[0].Reason != denyReasonInvalid {
		t.Fatalf("frames = %+v, want a single invalid denial", frames)
	}
}

func TestBroker_RejectsHostPathArguments(t *testing.T) {
	projectDir := t.TempDir()
	inside := filepath.Join(projectDir, "body.md")
	if err := os.WriteFile(inside, []byte("hi"), 0o644); err != nil {
		t.Fatal(err)
	}
	secret := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(secret, []byte("s3cret"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := BrokerConfig{
		Enabled: true,
		Rules:   []Rule{{Match: []string{"echo", "**"}, Action: ActionAutoAllow}},
	}
	b := startTestBroker(t, cfg, projectDir)
	denied := [][]string{
		{"echo", "--body-file", secret},
		{"echo", "--body-file=" + secret},
		{"echo", "-F", "field=@" + secret},
		{"echo", "../../../../../../../../" + secret},
	}
	for _, argv := range denied {
		frames := sendRequest(t, b.BrokerSocketPath(), brokerRequest{V: 1, Argv: argv, Cwd: projectDir})
		if len(frames) != 1 || frames[0].Type != frameTypeDenied || frames[0].Reason != denyReasonPath {
			t.Errorf("%v: frames = %+v, want a path denial", argv, frames)
		}
	}
	allowed := [][]string{
		{"echo", "--body-file", inside},
		{"echo", "-R", "owner/repo", "--title", "fix a/b"},
		{"echo", "-"},
	}
	for _, argv := range allowed {
		frames := sendRequest(t, b.BrokerSocketPath(), brokerRequest{V: 1, Argv: argv, Cwd: projectDir})
		if _, _, code := collectStreams(t, frames); code == nil || *code != 0 {
			t.Errorf("%v: frames = %+v, want exit 0", argv, frames)
		}
	}
}

func TestBroker_FeedsStdin(t *testing.T) {
	projectDir := t.TempDir()
	cfg := BrokerConfig{
		Enabled: true,
		Rules:   []Rule{{Match: []string{"cat"}, Action: ActionAutoAllow}},
	}
	b := startTestBroker(t, cfg, projectDir)
	payload := []byte("tree x\n\xff not utf-8\n")
	frames := sendRequest(t, b.BrokerSocketPath(), brokerRequest{
		V: 1, Argv: []string{"cat"}, Cwd: projectDir, Stdin: payload,
	})
	gotStdout, _, exitCode := collectStreams(t, frames)
	if exitCode == nil || *exitCode != 0 {
		t.Fatalf("exit code = %v, want 0", exitCode)
	}
	if !strings.HasPrefix(gotStdout, "tree x\n") {
		t.Fatalf("stdout = %q, want the stdin payload echoed", gotStdout)
	}
}

// collectStreams concatenates stdout/stderr frames in arrival order and
// returns the final exit code. Streaming means a single conceptual
// "stdout" can arrive as several frames; tests should never assume a
// fixed frame count.
func collectStreams(t *testing.T, frames []brokerFrame) (stdout, stderr string, exit *int) {
	t.Helper()
	var sb, eb strings.Builder
	for _, fr := range frames {
		switch fr.Type {
		case frameTypeStdout:
			sb.WriteString(fr.Data)
		case frameTypeStderr:
			eb.WriteString(fr.Data)
		case frameTypeExit:
			exit = fr.Code
		}
	}
	return sb.String(), eb.String(), exit
}

func TestBroker_AutoDenyImplicit(t *testing.T) {
	projectDir := t.TempDir()
	cfg := BrokerConfig{Enabled: true} // empty rules → implicit deny
	b := startTestBroker(t, cfg, projectDir)
	frames := sendRequest(t, b.BrokerSocketPath(), brokerRequest{
		V: 1, Argv: []string{"echo", "no"}, Cwd: projectDir,
	})
	if len(frames) != 1 || frames[0].Type != frameTypeDenied || frames[0].Reason != denyReasonRule {
		t.Fatalf("expected single deny:rule frame, got %+v", frames)
	}
}

func TestBroker_RejectsCwdOutsideProject(t *testing.T) {
	projectDir := t.TempDir()
	cfg := BrokerConfig{
		Enabled: true,
		Rules:   []Rule{{Match: []string{"echo", "x"}, Action: ActionAutoAllow}},
	}
	b := startTestBroker(t, cfg, projectDir)
	frames := sendRequest(t, b.BrokerSocketPath(), brokerRequest{
		V: 1, Argv: []string{"echo", "x"}, Cwd: "/etc",
	})
	if len(frames) != 1 || frames[0].Type != frameTypeDenied || frames[0].Reason != denyReasonInvalid {
		t.Fatalf("expected deny:invalid for out-of-project cwd, got %+v", frames)
	}
}

func TestBroker_CwdInWorktreeRootAllowed(t *testing.T) {
	projectDir := t.TempDir()
	worktreeRoot := filepath.Join(filepath.Dir(projectDir), ".proj.worktrees")
	if err := os.MkdirAll(filepath.Join(worktreeRoot, "wt"), 0o755); err != nil {
		t.Fatalf("mkdir worktree: %v", err)
	}
	cfg := BrokerConfig{
		Enabled: true,
		Rules:   []Rule{{Match: []string{"echo", "x"}, Action: ActionAutoAllow}},
	}
	b := startTestBroker(t, cfg, projectDir, worktreeRoot)
	frames := sendRequest(t, b.BrokerSocketPath(), brokerRequest{
		V: 1, Argv: []string{"echo", "x"}, Cwd: filepath.Join(worktreeRoot, "wt"),
	})
	if len(frames) < 2 || frames[len(frames)-1].Type != frameTypeExit {
		t.Fatalf("expected exec to succeed from worktree cwd, got %+v", frames)
	}

	// A sibling directory that is not a registered root stays denied.
	frames = sendRequest(t, b.BrokerSocketPath(), brokerRequest{
		V: 1, Argv: []string{"echo", "x"}, Cwd: filepath.Join(filepath.Dir(projectDir), ".other.worktrees"),
	})
	if len(frames) != 1 || frames[0].Type != frameTypeDenied || frames[0].Reason != denyReasonInvalid {
		t.Fatalf("expected deny:invalid for unregistered worktree root, got %+v", frames)
	}
}

// A worktree-start session with expose_main passes the main checkout as
// an extra root; the broker must accept it as request cwd just like the
// managed worktree root.
func TestBroker_CwdInExposedMainTreeAllowed(t *testing.T) {
	projectDir := t.TempDir() // the worktree this session started in
	mainTree := filepath.Join(t.TempDir(), "main")
	if err := os.MkdirAll(mainTree, 0o755); err != nil {
		t.Fatalf("mkdir main tree: %v", err)
	}
	cfg := BrokerConfig{
		Enabled: true,
		Rules:   []Rule{{Match: []string{"echo", "x"}, Action: ActionAutoAllow}},
	}
	b := startTestBroker(t, cfg, projectDir, mainTree)
	frames := sendRequest(t, b.BrokerSocketPath(), brokerRequest{
		V: 1, Argv: []string{"echo", "x"}, Cwd: mainTree,
	})
	if len(frames) < 2 || frames[len(frames)-1].Type != frameTypeExit {
		t.Fatalf("expected exec to succeed from main-tree cwd, got %+v", frames)
	}
}

func TestBroker_ConfirmApproved(t *testing.T) {
	projectDir := t.TempDir()
	cfg := BrokerConfig{
		Enabled:          true,
		ApprovalTimeoutS: 5,
		Rules: []Rule{
			{Match: []string{"echo", "approved"}, Action: ActionConfirm},
		},
	}
	b := startTestBroker(t, cfg, projectDir)

	// Send request in background; main goroutine plays approver.
	type result struct {
		frames []brokerFrame
		err    error
	}
	resCh := make(chan result, 1)
	go func() {
		frames := sendRequest(t, b.BrokerSocketPath(), brokerRequest{
			V: 1, Argv: []string{"echo", "approved"}, Cwd: projectDir,
		})
		resCh <- result{frames: frames}
	}()

	// Poll approve.sock until the request shows up, then approve it.
	deadline := time.Now().Add(2 * time.Second)
	var approvedID string
	for time.Now().Before(deadline) {
		conn, err := net.Dial("unix", b.ApproveSocketPath())
		if err != nil {
			t.Fatalf("dial approve: %v", err)
		}
		_ = json.NewEncoder(conn).Encode(approverRequest{Op: "list"})
		var reply approverReply
		if err := json.NewDecoder(conn).Decode(&reply); err != nil {
			conn.Close()
			t.Fatalf("decode list: %v", err)
		}
		if len(reply.Pending) == 1 {
			approvedID = reply.Pending[0].ID
			_ = json.NewEncoder(conn).Encode(approverRequest{Op: "decide", ID: approvedID, Decision: "approve"})
			var dreply approverReply
			if err := json.NewDecoder(conn).Decode(&dreply); err != nil {
				conn.Close()
				t.Fatalf("decode decide: %v", err)
			}
			if !dreply.OK {
				conn.Close()
				t.Fatalf("decide not OK: %s", dreply.Error)
			}
			conn.Close()
			break
		}
		conn.Close()
		time.Sleep(20 * time.Millisecond)
	}
	if approvedID == "" {
		t.Fatal("never saw pending request on approve.sock")
	}

	select {
	case res := <-resCh:
		if res.err != nil {
			t.Fatalf("client err: %v", res.err)
		}
		var sawPending bool
		for _, fr := range res.frames {
			if fr.Type == frameTypePending {
				sawPending = true
				if fr.ID != approvedID {
					t.Errorf("pending id %q want %q", fr.ID, approvedID)
				}
				// The pending frame must name the rule that prompted, so
				// the sandbox can see why it is waiting.
				if fr.Matched == nil || fr.Matched.Idx != 0 || fr.Matched.Rule == nil ||
					fr.Matched.Action != ActionConfirm {
					t.Errorf("pending frame matched = %+v, want rules[0] confirm", fr.Matched)
				}
			}
		}
		gotStdout, _, exitCode := collectStreams(t, res.frames)
		if !sawPending {
			t.Error("missing pending frame")
		}
		if strings.TrimSpace(gotStdout) != "approved" {
			t.Errorf("stdout %q", gotStdout)
		}
		if exitCode == nil || *exitCode != 0 {
			t.Errorf("exit = %v want 0", exitCode)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("client never returned")
	}
}

func TestBroker_ConfirmDenied(t *testing.T) {
	projectDir := t.TempDir()
	cfg := BrokerConfig{
		Enabled:          true,
		ApprovalTimeoutS: 5,
		Rules:            []Rule{{Match: []string{"echo", "denyme"}, Action: ActionConfirm}},
	}
	b := startTestBroker(t, cfg, projectDir)

	resCh := make(chan []brokerFrame, 1)
	go func() {
		resCh <- sendRequest(t, b.BrokerSocketPath(), brokerRequest{
			V: 1, Argv: []string{"echo", "denyme"}, Cwd: projectDir,
		})
	}()

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		conn, err := net.Dial("unix", b.ApproveSocketPath())
		if err != nil {
			t.Fatalf("dial approve: %v", err)
		}
		_ = json.NewEncoder(conn).Encode(approverRequest{Op: "list"})
		var reply approverReply
		_ = json.NewDecoder(conn).Decode(&reply)
		if len(reply.Pending) == 1 {
			_ = json.NewEncoder(conn).Encode(approverRequest{Op: "decide", ID: reply.Pending[0].ID, Decision: "deny"})
			var dreply approverReply
			_ = json.NewDecoder(conn).Decode(&dreply)
			conn.Close()
			break
		}
		conn.Close()
		time.Sleep(20 * time.Millisecond)
	}

	select {
	case frames := <-resCh:
		var sawDenied bool
		for _, fr := range frames {
			if fr.Type == frameTypeDenied && fr.Reason == denyReasonUser {
				sawDenied = true
				// The denial must name the confirm rule that fired.
				if fr.Matched == nil || fr.Matched.Idx != 0 || fr.Matched.Rule == nil {
					t.Errorf("denied frame matched = %+v, want rules[0]", fr.Matched)
				}
			}
		}
		if !sawDenied {
			t.Fatalf("expected deny:user, got %+v", frames)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("client never returned")
	}
}

func TestBroker_AlwaysThisSessionPromotesToAutoAllow(t *testing.T) {
	projectDir := t.TempDir()
	cfg := BrokerConfig{
		Enabled:          true,
		ApprovalTimeoutS: 5,
		Rules:            []Rule{{Match: []string{"echo", "twice"}, Action: ActionConfirm}},
	}
	b := startTestBroker(t, cfg, projectDir)

	// First request: approve with "always".
	resCh := make(chan []brokerFrame, 1)
	go func() {
		resCh <- sendRequest(t, b.BrokerSocketPath(), brokerRequest{
			V: 1, Argv: []string{"echo", "twice"}, Cwd: projectDir,
		})
	}()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		conn, err := net.Dial("unix", b.ApproveSocketPath())
		if err != nil {
			t.Fatalf("dial approve: %v", err)
		}
		_ = json.NewEncoder(conn).Encode(approverRequest{Op: "list"})
		var reply approverReply
		_ = json.NewDecoder(conn).Decode(&reply)
		if len(reply.Pending) == 1 {
			_ = json.NewEncoder(conn).Encode(approverRequest{Op: "decide", ID: reply.Pending[0].ID, Decision: "always"})
			var dreply approverReply
			_ = json.NewDecoder(conn).Decode(&dreply)
			conn.Close()
			break
		}
		conn.Close()
		time.Sleep(20 * time.Millisecond)
	}
	<-resCh

	// Second request: same argv. Should auto_allow without a pending frame.
	frames := sendRequest(t, b.BrokerSocketPath(), brokerRequest{
		V: 1, Argv: []string{"echo", "twice"}, Cwd: projectDir,
	})
	for _, fr := range frames {
		if fr.Type == frameTypePending {
			t.Fatalf("second request should not have prompted: %+v", frames)
		}
	}
}

func TestBroker_ConfirmTimesOut(t *testing.T) {
	projectDir := t.TempDir()
	cfg := BrokerConfig{
		Enabled:          true,
		ApprovalTimeoutS: 1, // shortest the protocol allows in seconds
		Rules:            []Rule{{Match: []string{"echo", "slow"}, Action: ActionConfirm}},
	}
	b := startTestBroker(t, cfg, projectDir)

	frames := sendRequest(t, b.BrokerSocketPath(), brokerRequest{
		V: 1, Argv: []string{"echo", "slow"}, Cwd: projectDir,
	})
	// Expected: pending frame, then denied:timeout. No exec.
	if len(frames) < 2 {
		t.Fatalf("expected pending+denied, got %+v", frames)
	}
	if frames[0].Type != frameTypePending {
		t.Errorf("first frame = %+v, want pending", frames[0])
	}
	last := frames[len(frames)-1]
	if last.Type != frameTypeDenied || last.Reason != denyReasonTimeout {
		t.Errorf("last frame = %+v, want denied:timeout", last)
	}
}

// TestBroker_StreamsOutputIncrementally exercises the streaming path:
// a bash one-liner emits two lines with a sleep between them. The
// stdout frames must arrive before the exit frame, and at least one
// stdout frame must arrive before the second line is even written by
// the child (i.e., the first echo's frame shows up while the sleep
// is still in progress). Without streaming this test cannot pass —
// buffering would deliver everything after cmd.Wait returns.
func TestBroker_StreamsOutputIncrementally(t *testing.T) {
	projectDir := t.TempDir()
	cfg := BrokerConfig{
		Enabled: true,
		Rules: []Rule{
			{Match: []string{"bash", "-c", "echo first; sleep 0.2; echo second"}, Action: ActionAutoAllow},
		},
	}
	b := startTestBroker(t, cfg, projectDir)

	conn, err := net.Dial("unix", b.BrokerSocketPath())
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer conn.Close()
	req := brokerRequest{
		V: 1, Argv: []string{"bash", "-c", "echo first; sleep 0.2; echo second"}, Cwd: projectDir,
	}
	if err := json.NewEncoder(conn).Encode(req); err != nil {
		t.Fatalf("encode: %v", err)
	}

	dec := json.NewDecoder(conn)
	start := time.Now()

	// First stdout frame must arrive well before the child's 200ms sleep
	// elapses. If we still see nothing after 150ms, streaming is broken.
	var first brokerFrame
	if err := dec.Decode(&first); err != nil {
		t.Fatalf("decode first frame: %v", err)
	}
	if first.Type != frameTypeStdout {
		t.Fatalf("first frame = %+v, want stdout", first)
	}
	if elapsed := time.Since(start); elapsed > 150*time.Millisecond {
		t.Fatalf("first stdout frame took %v; expected to arrive before the child's sleep ended (output was buffered)", elapsed)
	}
	if !strings.Contains(first.Data, "first") {
		t.Errorf("first stdout frame = %q, want it to contain %q", first.Data, "first")
	}

	// Drain the rest. We don't care how many frames the second line
	// arrives in, only that "second" is in there and exit comes last.
	var rest []brokerFrame
	for {
		var fr brokerFrame
		if err := dec.Decode(&fr); err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			t.Fatalf("decode: %v", err)
		}
		rest = append(rest, fr)
	}
	all := append([]brokerFrame{first}, rest...)
	stdout, _, exit := collectStreams(t, all)
	if !strings.Contains(stdout, "second") {
		t.Errorf("stdout missing %q; got %q", "second", stdout)
	}
	if exit == nil || *exit != 0 {
		t.Errorf("exit = %v, want 0", exit)
	}
	if all[len(all)-1].Type != frameTypeExit {
		t.Errorf("last frame = %+v, want exit", all[len(all)-1])
	}
}

// TestBroker_MultiBroker_ApproverRoutesPerSocket pins the invariant
// that each broker's approve.sock owns only its own pending queue:
// two brokers running in parallel must not see each other's pending
// requests, and a decide on broker A must not resolve a request
// belonging to broker B. This is the contract `bwai approve` relies
// on when it fans out across /tmp/bwai-*/approve.sock — if it broke,
// the approver would route decisions to the wrong broker and confirms
// would silently time out.
func TestBroker_MultiBroker_ApproverRoutesPerSocket(t *testing.T) {
	projectDirA := t.TempDir()
	projectDirB := t.TempDir()
	cfg := BrokerConfig{
		Enabled:          true,
		ApprovalTimeoutS: 5,
		Rules:            []Rule{{Match: []string{"echo", "multi"}, Action: ActionConfirm}},
	}
	bA := startTestBroker(t, cfg, projectDirA)
	bB := startTestBroker(t, cfg, projectDirB)

	resA := make(chan []brokerFrame, 1)
	resB := make(chan []brokerFrame, 1)
	go func() {
		resA <- sendRequest(t, bA.BrokerSocketPath(), brokerRequest{
			V: 1, Argv: []string{"echo", "multi"}, Cwd: projectDirA,
		})
	}()
	go func() {
		resB <- sendRequest(t, bB.BrokerSocketPath(), brokerRequest{
			V: 1, Argv: []string{"echo", "multi"}, Cwd: projectDirB,
		})
	}()

	// Wait for both to enqueue, then snapshot each approve.sock and
	// verify the queues are disjoint and project-tagged correctly.
	listOne := func(sockPath string) []approverPending {
		conn, err := net.Dial("unix", sockPath)
		if err != nil {
			t.Fatalf("dial %s: %v", sockPath, err)
		}
		defer conn.Close()
		if err := json.NewEncoder(conn).Encode(approverRequest{Op: "list"}); err != nil {
			t.Fatalf("encode list: %v", err)
		}
		var reply approverReply
		if err := json.NewDecoder(conn).Decode(&reply); err != nil {
			t.Fatalf("decode list: %v", err)
		}
		return reply.Pending
	}

	var pendA, pendB []approverPending
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		pendA = listOne(bA.ApproveSocketPath())
		pendB = listOne(bB.ApproveSocketPath())
		if len(pendA) == 1 && len(pendB) == 1 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if len(pendA) != 1 || len(pendB) != 1 {
		t.Fatalf("expected 1 pending per broker, got A=%d B=%d", len(pendA), len(pendB))
	}
	if pendA[0].ID == pendB[0].ID {
		t.Fatalf("ids collided across brokers: %s", pendA[0].ID)
	}
	if pendA[0].ProjectDir != projectDirA {
		t.Errorf("brokerA project_dir = %q, want %q", pendA[0].ProjectDir, projectDirA)
	}
	if pendB[0].ProjectDir != projectDirB {
		t.Errorf("brokerB project_dir = %q, want %q", pendB[0].ProjectDir, projectDirB)
	}

	// Cross-broker decide must fail: brokerA does not own brokerB's id.
	{
		conn, err := net.Dial("unix", bA.ApproveSocketPath())
		if err != nil {
			t.Fatalf("dial A: %v", err)
		}
		_ = json.NewEncoder(conn).Encode(approverRequest{Op: "decide", ID: pendB[0].ID, Decision: "approve"})
		var reply approverReply
		_ = json.NewDecoder(conn).Decode(&reply)
		conn.Close()
		if reply.OK {
			t.Fatalf("brokerA accepted decide for brokerB's id %s", pendB[0].ID)
		}
	}

	// Approve each on its own socket; both client requests should
	// complete successfully.
	approveOn := func(sockPath, id, decision string) {
		conn, err := net.Dial("unix", sockPath)
		if err != nil {
			t.Fatalf("dial %s: %v", sockPath, err)
		}
		defer conn.Close()
		_ = json.NewEncoder(conn).Encode(approverRequest{Op: "decide", ID: id, Decision: decision})
		var reply approverReply
		_ = json.NewDecoder(conn).Decode(&reply)
		if !reply.OK {
			t.Fatalf("decide on %s failed: %s", sockPath, reply.Error)
		}
	}
	approveOn(bA.ApproveSocketPath(), pendA[0].ID, "approve")
	approveOn(bB.ApproveSocketPath(), pendB[0].ID, "approve")

	for _, ch := range []chan []brokerFrame{resA, resB} {
		select {
		case frames := <-ch:
			_, _, exit := collectStreams(t, frames)
			if exit == nil || *exit != 0 {
				t.Errorf("exit = %v, want 0; frames = %+v", exit, frames)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("client never returned")
		}
	}
}

// captureNotifier swaps the package notifier for one that records
// invocations on a channel, restoring the original via t.Cleanup.
func captureNotifier(t *testing.T) <-chan [2]string {
	t.Helper()
	ch := make(chan [2]string, 8)
	orig := notifier
	notifier = func(summary, body string) { ch <- [2]string{summary, body} }
	t.Cleanup(func() { notifier = orig })
	return ch
}

// decideFirstPending polls sockPath until exactly one request is queued,
// then posts decision for it. Returns the id it acted on.
func decideFirstPending(t *testing.T, sockPath, decision string) string {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		conn, err := net.Dial("unix", sockPath)
		if err != nil {
			t.Fatalf("dial approve: %v", err)
		}
		_ = json.NewEncoder(conn).Encode(approverRequest{Op: "list"})
		var reply approverReply
		_ = json.NewDecoder(conn).Decode(&reply)
		if len(reply.Pending) == 1 {
			id := reply.Pending[0].ID
			_ = json.NewEncoder(conn).Encode(approverRequest{Op: "decide", ID: id, Decision: decision})
			var dreply approverReply
			_ = json.NewDecoder(conn).Decode(&dreply)
			conn.Close()
			return id
		}
		conn.Close()
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("never saw a single pending request")
	return ""
}

// TestBroker_ConfirmFiresDesktopNotification verifies the out-of-band
// approver nudges the host: a confirm request with "oob" in the prompt
// stack fires a desktop notification naming the command, then resolves
// normally once approved.
func TestBroker_ConfirmFiresDesktopNotification(t *testing.T) {
	notes := captureNotifier(t)
	projectDir := t.TempDir()
	cfg := BrokerConfig{
		Enabled:          true,
		Prompt:           []string{"oob"},
		ApprovalTimeoutS: 5,
		Rules:            []Rule{{Match: []string{"echo", "notifyme"}, Action: ActionConfirm}},
	}
	b := startTestBroker(t, cfg, projectDir)

	resCh := make(chan []brokerFrame, 1)
	go func() {
		resCh <- sendRequest(t, b.BrokerSocketPath(), brokerRequest{
			V: 1, Argv: []string{"echo", "notifyme"}, Cwd: projectDir,
		})
	}()

	select {
	case n := <-notes:
		summary, body := n[0], n[1]
		if summary == "" {
			t.Error("empty notification summary")
		}
		if !strings.Contains(body, "echo notifyme") {
			t.Errorf("notification body = %q, want it to name the command", body)
		}
		if !strings.Contains(body, projectDir) {
			t.Errorf("notification body = %q, want it to name the project dir", body)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("no desktop notification fired for confirm request")
	}

	// Approve so the in-flight client returns cleanly before the test ends.
	decideFirstPending(t, b.ApproveSocketPath(), "approve")
	select {
	case <-resCh:
	case <-time.After(3 * time.Second):
		t.Fatal("client never returned")
	}
}

// TestBroker_AutoAllowDoesNotNotify pins that the notification is scoped
// to the confirm/approval path — auto_allow runs immediately and must
// not nudge the host, even with "oob" enabled.
func TestBroker_AutoAllowDoesNotNotify(t *testing.T) {
	notes := captureNotifier(t)
	projectDir := t.TempDir()
	cfg := BrokerConfig{
		Enabled: true,
		Prompt:  []string{"oob"},
		Rules:   []Rule{{Match: []string{"echo", "hi"}, Action: ActionAutoAllow}},
	}
	b := startTestBroker(t, cfg, projectDir)
	frames := sendRequest(t, b.BrokerSocketPath(), brokerRequest{
		V: 1, Argv: []string{"echo", "hi"}, Cwd: projectDir,
	})
	if _, _, exit := collectStreams(t, frames); exit == nil || *exit != 0 {
		t.Fatalf("exit = %v, want 0", exit)
	}
	select {
	case n := <-notes:
		t.Fatalf("auto_allow should not notify, got %+v", n)
	case <-time.After(100 * time.Millisecond):
	}
}

// TestBroker_ConfirmWithoutOobDoesNotNotify verifies the gate: a confirm
// still prompts via approve.sock, but with "oob" absent from the prompt
// stack no desktop notification fires.
func TestBroker_ConfirmWithoutOobDoesNotNotify(t *testing.T) {
	notes := captureNotifier(t)
	projectDir := t.TempDir()
	cfg := BrokerConfig{
		Enabled:          true,
		Prompt:           []string{"gui"}, // no "oob"
		ApprovalTimeoutS: 5,
		Rules:            []Rule{{Match: []string{"echo", "silent"}, Action: ActionConfirm}},
	}
	b := startTestBroker(t, cfg, projectDir)

	resCh := make(chan []brokerFrame, 1)
	go func() {
		resCh <- sendRequest(t, b.BrokerSocketPath(), brokerRequest{
			V: 1, Argv: []string{"echo", "silent"}, Cwd: projectDir,
		})
	}()

	// The request still enqueues for approval; approve it once it lands.
	decideFirstPending(t, b.ApproveSocketPath(), "approve")
	select {
	case <-resCh:
	case <-time.After(3 * time.Second):
		t.Fatal("client never returned")
	}
	select {
	case n := <-notes:
		t.Fatalf("confirm without oob should not notify, got %+v", n)
	case <-time.After(100 * time.Millisecond):
	}
}

func TestBroker_RejectsInvalidVersion(t *testing.T) {
	projectDir := t.TempDir()
	cfg := BrokerConfig{
		Enabled: true,
		Rules:   []Rule{{Match: []string{"echo", "ok"}, Action: ActionAutoAllow}},
	}
	b := startTestBroker(t, cfg, projectDir)
	frames := sendRequest(t, b.BrokerSocketPath(), brokerRequest{
		V: 99, Argv: []string{"echo", "ok"}, Cwd: projectDir,
	})
	if len(frames) != 1 || frames[0].Type != frameTypeDenied || frames[0].Reason != denyReasonInvalid {
		t.Fatalf("expected deny:invalid, got %+v", frames)
	}
}
