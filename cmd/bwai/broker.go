package main

import (
	"bufio"
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"
)

// Wire protocol — sandbox → host (broker.sock).
//
// Op selects the request kind. Backward-compat: an absent or empty
// Op means "exec" (the original behaviour).
type brokerRequest struct {
	V            int      `json:"v"`
	Op           string   `json:"op,omitempty"` // "exec" (default) | "list_rules" | "check"
	Argv         []string `json:"argv"`
	Cwd          string   `json:"cwd"`
	StdinInherit bool     `json:"stdin_inherit"`
	// Stdin is fed to the host command, then closed. Bytes rather than a
	// string because a commit buffer handed to the signer need not be UTF-8.
	Stdin []byte `json:"stdin,omitempty"`
}

// maxRequestBytes bounds one decoded request, stdin included, so a
// sandbox client cannot make the broker buffer without limit.
const maxRequestBytes = 4 << 20

const (
	opExec      = "exec"
	opListRules = "list_rules"
	opCheck     = "check"
	opContext   = "context"
)

// Wire protocol — host → sandbox reply frames. Pointer for Code so the
// difference between "exit 0" and "no exit yet" survives JSON encoding.
type brokerFrame struct {
	Type   string `json:"type"`
	ID     string `json:"id,omitempty"`
	Data   string `json:"data,omitempty"`
	Code   *int   `json:"code,omitempty"`
	Reason string `json:"reason,omitempty"`
	Rules  []Rule `json:"rules,omitempty"` // populated only for frameTypeRules
	// Matched names the rule the matcher picked. Attached to pending and
	// denied frames so the sandbox sees which rule fired without having
	// to re-derive first-match precedence from the rule list, and is the
	// whole payload of a frameTypeCheck dry run.
	Matched *matchedRule `json:"matched,omitempty"`
}

const (
	frameTypePending = "pending"
	frameTypeStdout  = "stdout"
	frameTypeStderr  = "stderr"
	frameTypeExit    = "exit"
	frameTypeDenied  = "denied"
	frameTypeRules   = "rules"
	frameTypeCheck   = "check"
	frameTypeContext = "context"
)

// matchedRule reports which rule the matcher selected for an argv.
// Rule is nil when Idx is -1 (no rule matched — the implicit auto_deny).
// Action is the *effective* action: the exec path promotes a confirm to
// auto_allow for session-allowed argv, and the check dry run mirrors
// that so its answer matches what a real exec would do.
type matchedRule struct {
	Idx    int    `json:"idx"`
	Action string `json:"action"`
	Rule   *Rule  `json:"rule,omitempty"`
}

const (
	denyReasonRule      = "rule"
	denyReasonUser      = "user"
	denyReasonTimeout   = "timeout"
	denyReasonRateLimit = "ratelimit"
	denyReasonInvalid   = "invalid"
	denyReasonPath      = "path"
)

// Defaults that match the doc.
const (
	defaultApprovalTimeoutSec = 120
	rateLimitMinIntervalMs    = 2000
	rateLimitConfirmsPerSess  = 30
)

// pendingRequest sits in the broker's queue waiting for an approver
// decision. The decision chan is closed by the approver path.
type pendingRequest struct {
	id       string
	token    string // single-use secret authorizing a web decision
	req      brokerRequest
	matchIdx int
	enqueued time.Time
	decision chan string // "approve" | "deny" | "always"
	once     sync.Once
	notifID  uint32 // D-Bus notification id, 0 if none was posted
}

// resolve delivers a decision to the waiting request exactly once.
func (p *pendingRequest) resolve(decision string) {
	p.once.Do(func() {
		p.decision <- decision
		close(p.decision)
	})
}

// Broker owns the host-side state for one bwai run. It listens on two
// sockets (broker.sock for the sandbox client, approve.sock for the
// approver client) and serializes confirm prompts through a pending
// queue.
type Broker struct {
	// cfg, extraRoots and allowedUIDs can be replaced by reload while
	// requests are in flight; read them through conf, roots and uids.
	cfgMu      sync.RWMutex
	cfg        BrokerConfig
	projectDir string
	// extraRoots are additional host directories whose sandbox paths are
	// accepted as request cwd alongside projectDir. These are the bind
	// worktree root and the revealed host paths; without them a request
	// made from a worktree would be denied before rules are consulted.
	extraRoots []string
	auditLog   *auditLogger
	brokerLn   net.Listener
	approveLn  net.Listener
	// httpLn / baseURL back the "web" prompt mode: a loopback HTTP
	// server serving the token-protected approval page. Both are zero
	// when web mode is off.
	httpLn  net.Listener
	baseURL string
	// dbus posts rich desktop notifications with Approve/Deny/Open
	// buttons. nil when web mode is off or no session bus is reachable
	// (headless) — the broker degrades to the oob notify-send nudge.
	dbus       desktopNotifier
	tmpDir     string
	brokerSock string
	// allowedUIDs, when non-nil, is checked against the peer credentials
	// of every broker.sock connection.
	allowedUIDs   []int
	confirmWindow time.Duration
	daemon        bool
	mu            sync.Mutex
	pending       map[string]*pendingRequest
	notifByID     map[uint32]*pendingRequest // D-Bus notification id → request
	sessAllow     [][]string                 // per-session "always-this-session" allowlist
	confirmHist   []time.Time
}

// brokerLayout says where a broker keeps its sockets and who may connect.
type brokerLayout struct {
	// dir is host-only (0700): approve.sock, the helper binary, and the
	// empty directory host commands run in.
	dir        string
	brokerSock string
	sockMode   os.FileMode
	// allowedUIDs gates broker.sock by the connecting process's uid
	// (SO_PEERCRED). The per-sandbox broker allows only its own uid; the
	// daemon allows the agent users it serves.
	allowedUIDs []int
	// confirmWindow is the period the confirm cap counts over; zero means
	// the broker's lifetime, which suits a per-session broker but would
	// lock a long-running daemon out after the first thirty prompts.
	confirmWindow time.Duration
	// daemon marks `bwai broker serve`, whose agents run as another user
	// rather than in a sandbox.
	daemon bool
}

// NewBroker prepares the tmpdir and listeners. extraRoots, when non-empty,
// names additional host directories accepted as request cwd (the persistent
// worktree root). The caller is
// responsible for invoking Serve in a goroutine and Close on shutdown.
func NewBroker(cfg BrokerConfig, projectDir string, auditPath string, extraRoots ...string) (*Broker, error) {
	dir := fmt.Sprintf("/tmp/bwai-%d", os.Getpid())
	return newBroker(cfg, brokerLayout{
		dir:         dir,
		brokerSock:  filepath.Join(dir, "broker.sock"),
		sockMode:    0o600,
		allowedUIDs: []int{os.Getuid()},
	}, projectDir, auditPath, extraRoots)
}

func newBroker(cfg BrokerConfig, l brokerLayout, projectDir, auditPath string, extraRoots []string) (*Broker, error) {
	tmpDir := l.dir
	if err := os.MkdirAll(tmpDir, 0o700); err != nil {
		return nil, fmt.Errorf("create tmpdir: %w", err)
	}
	if err := os.Chmod(tmpDir, 0o700); err != nil {
		return nil, fmt.Errorf("chmod tmpdir: %w", err)
	}
	for _, sub := range []string{"bin", "cwd"} {
		if err := os.MkdirAll(filepath.Join(tmpDir, sub), 0o700); err != nil {
			return nil, fmt.Errorf("create %s dir: %w", sub, err)
		}
	}

	brokerSock := l.brokerSock
	approveSock := filepath.Join(tmpDir, "approve.sock")
	if c, err := net.Dial("unix", brokerSock); err == nil {
		_ = c.Close()
		return nil, fmt.Errorf("%s is in use by another broker", brokerSock)
	}
	_ = os.Remove(brokerSock)
	_ = os.Remove(approveSock)

	brokerLn, err := net.Listen("unix", brokerSock)
	if err != nil {
		return nil, fmt.Errorf("listen broker.sock: %w", err)
	}
	if err := os.Chmod(brokerSock, l.sockMode); err != nil {
		_ = brokerLn.Close()
		return nil, fmt.Errorf("chmod broker.sock: %w", err)
	}
	approveLn, err := net.Listen("unix", approveSock)
	if err != nil {
		_ = brokerLn.Close()
		return nil, fmt.Errorf("listen approve.sock: %w", err)
	}
	if err := os.Chmod(approveSock, 0o600); err != nil {
		_ = brokerLn.Close()
		_ = approveLn.Close()
		return nil, fmt.Errorf("chmod approve.sock: %w", err)
	}

	audit, err := newAuditLogger(auditPath)
	if err != nil {
		_ = brokerLn.Close()
		_ = approveLn.Close()
		return nil, fmt.Errorf("open audit log: %w", err)
	}

	if cfg.ApprovalTimeoutS <= 0 {
		cfg.ApprovalTimeoutS = defaultApprovalTimeoutSec
	}

	b := &Broker{
		cfg:           cfg,
		projectDir:    projectDir,
		extraRoots:    extraRoots,
		auditLog:      audit,
		brokerLn:      brokerLn,
		approveLn:     approveLn,
		tmpDir:        tmpDir,
		brokerSock:    brokerSock,
		allowedUIDs:   l.allowedUIDs,
		confirmWindow: l.confirmWindow,
		daemon:        l.daemon,
		pending:       map[string]*pendingRequest{},
		notifByID:     map[uint32]*pendingRequest{},
	}

	// "web" prompt mode: bind a loopback HTTP server for the approval
	// page and, if a session bus is reachable, a D-Bus notifier for the
	// rich toast. Everything here is best-effort — a failed loopback
	// bind or a missing session bus (headless/SSH) degrades to the oob
	// nudge, and `bwai approve` works regardless. The address was
	// already validated as loopback at config load.
	if cfg.webApprove() {
		addr := cfg.Web.Addr
		if addr == "" {
			addr = defaultWebAddr
		}
		if httpLn, lerr := net.Listen("tcp", addr); lerr != nil {
			fmt.Fprintf(os.Stderr, "bwai: web approval disabled (listen %q failed: %v); falling back to oob/CLI\n", addr, lerr)
		} else {
			b.httpLn = httpLn
			b.baseURL = "http://" + httpLn.Addr().String()
			if n, derr := newDBUSNotifier(); derr == nil {
				b.dbus = n
			}
		}
	}

	return b, nil
}

// TmpDir is the host-side path bind-mounted into the sandbox at
// /run/bwai/.
func (b *Broker) TmpDir() string { return b.tmpDir }

// BrokerSocketPath is the host-side path of broker.sock. The sandbox
// sees this at /run/bwai/broker.sock.
func (b *Broker) BrokerSocketPath() string {
	if b.brokerSock != "" {
		return b.brokerSock
	}
	return filepath.Join(b.tmpDir, "broker.sock")
}

// ApproveSocketPath is the host-side path of approve.sock. Never
// bind-mounted into the sandbox.
func (b *Broker) ApproveSocketPath() string {
	return filepath.Join(b.tmpDir, "approve.sock")
}

// WebURL is the base URL of the loopback approval server, or "" when
// web mode is off. The per-request page lives at <WebURL>/r/<id>?k=<token>.
func (b *Broker) WebURL() string { return b.baseURL }

// Serve runs the accept loops until Close is called. Returns when all
// listeners are closed. With web mode on it also serves the loopback
// approval page and pumps D-Bus notification actions.
func (b *Broker) Serve() {
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		b.serveBroker()
	}()
	go func() {
		defer wg.Done()
		b.serveApprover()
	}()
	if b.httpLn != nil {
		wg.Add(1)
		go func() {
			defer wg.Done()
			// Returns ErrClosed once Close shuts the listener down.
			_ = http.Serve(b.httpLn, b.approvalHandler())
		}()
	}
	if b.dbus != nil {
		wg.Add(1)
		go func() {
			defer wg.Done()
			b.pumpNotifications()
		}()
	}
	wg.Wait()
}

// Close shuts both listeners down and removes the tmpdir. Safe to call
// more than once.
func (b *Broker) Close() error {
	var firstErr error
	if b.brokerLn != nil {
		if err := b.brokerLn.Close(); err != nil {
			firstErr = err
		}
	}
	if b.approveLn != nil {
		if err := b.approveLn.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	if b.httpLn != nil {
		if err := b.httpLn.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	if b.dbus != nil {
		// Closing the bus connection ends the action pump goroutine.
		if err := b.dbus.Shutdown(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	if b.auditLog != nil {
		if err := b.auditLog.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	if b.tmpDir != "" {
		if err := os.RemoveAll(b.tmpDir); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	if b.brokerSock != "" && !isWithin(b.tmpDir, b.brokerSock) {
		_ = os.Remove(b.brokerSock)
	}
	return firstErr
}

func (b *Broker) serveBroker() {
	for {
		conn, err := b.brokerLn.Accept()
		if err != nil {
			if isClosedConn(err) {
				return
			}
			continue
		}
		go b.handleBrokerConn(conn)
	}
}

func (b *Broker) handleBrokerConn(conn net.Conn) {
	defer conn.Close()
	dec := json.NewDecoder(io.LimitReader(conn, maxRequestBytes))
	enc := json.NewEncoder(conn)

	var req brokerRequest
	if err := dec.Decode(&req); err != nil {
		_ = enc.Encode(brokerFrame{Type: frameTypeDenied, Reason: denyReasonInvalid})
		return
	}
	// Checked after reading the request: closing with it unread would
	// reset the connection before the client sees the denial.
	if uids := b.uids(); uids != nil {
		uid, err := peerUID(conn)
		if err != nil || !slices.Contains(uids, uid) {
			b.auditLog.write(auditEntry{Decision: fmt.Sprintf("denied:peer uid %d not allowed", uid)})
			_ = enc.Encode(brokerFrame{Type: frameTypeDenied, Reason: denyReasonInvalid})
			return
		}
	}

	if req.V != 1 {
		_ = enc.Encode(brokerFrame{Type: frameTypeDenied, Reason: denyReasonInvalid})
		return
	}
	// Op dispatch. Empty/missing Op == "exec" for backward compat.
	switch req.Op {
	case "", opExec:
		// fall through to the exec path below
	case opListRules:
		_ = enc.Encode(brokerFrame{Type: frameTypeRules, Rules: b.conf().Rules})
		return
	case opCheck:
		b.handleCheck(enc, req)
		return
	case opContext:
		rules := b.conf().Rules
		ctx := agentContext(rules, "", "", false)
		if b.daemon {
			ctx = daemonAgentContext(rules)
		}
		_ = enc.Encode(brokerFrame{Type: frameTypeContext, Data: ctx})
		return
	default:
		_ = enc.Encode(brokerFrame{Type: frameTypeDenied, Reason: denyReasonInvalid})
		return
	}
	if len(req.Argv) == 0 {
		_ = enc.Encode(brokerFrame{Type: frameTypeDenied, Reason: denyReasonInvalid})
		return
	}
	resolved, ok := b.resolveCwd(req.Cwd)
	if !ok {
		b.auditLog.write(auditEntry{Argv: req.Argv, Cwd: req.Cwd, Decision: "denied:" + denyReasonInvalid})
		_ = enc.Encode(brokerFrame{Type: frameTypeDenied, Reason: denyReasonInvalid})
		return
	}
	req.Cwd = resolved
	if tok := b.pathOutsideRoots(req.Argv[1:]); tok != "" {
		b.auditLog.write(auditEntry{Argv: req.Argv, Cwd: req.Cwd, Decision: "denied:" + denyReasonPath})
		_ = enc.Encode(brokerFrame{Type: frameTypeDenied, Reason: denyReasonPath,
			Data: fmt.Sprintf("argument %q names a host path outside the project", tok)})
		return
	}

	verdict := b.matchVerdict(req.Argv)
	action, idx := verdict.Action, verdict.Idx

	switch action {
	case ActionAutoDeny:
		b.auditLog.write(auditEntry{Argv: req.Argv, Cwd: req.Cwd, MatchedRule: idx, Decision: "denied:" + denyReasonRule})
		_ = enc.Encode(brokerFrame{Type: frameTypeDenied, Reason: denyReasonRule, Matched: verdict})
		return
	case ActionAutoAllow:
		b.execAndStream(enc, req, idx, "auto_allow")
		return
	case ActionConfirm:
		if !b.checkRateLimit() {
			b.auditLog.write(auditEntry{Argv: req.Argv, Cwd: req.Cwd, MatchedRule: idx, Decision: "denied:" + denyReasonRateLimit})
			_ = enc.Encode(brokerFrame{Type: frameTypeDenied, Reason: denyReasonRateLimit, Matched: verdict})
			return
		}
		decision := b.awaitApproval(req, verdict, enc)
		switch decision {
		case "approve":
			b.execAndStream(enc, req, idx, "confirm")
		case "always":
			b.recordSessionAllow(req.Argv)
			b.execAndStream(enc, req, idx, "confirm:always")
		case "deny":
			b.auditLog.write(auditEntry{Argv: req.Argv, Cwd: req.Cwd, MatchedRule: idx, Decision: "denied:" + denyReasonUser})
			_ = enc.Encode(brokerFrame{Type: frameTypeDenied, Reason: denyReasonUser, Matched: verdict})
		case "timeout":
			b.auditLog.write(auditEntry{Argv: req.Argv, Cwd: req.Cwd, MatchedRule: idx, Decision: "denied:" + denyReasonTimeout})
			_ = enc.Encode(brokerFrame{Type: frameTypeDenied, Reason: denyReasonTimeout, Matched: verdict})
		}
	}
}

// matchVerdict runs the matcher plus session promotion. Shared by the
// exec and check paths so a dry run cannot drift from what would
// actually execute.
func (b *Broker) matchVerdict(argv []string) *matchedRule {
	rules := b.conf().Rules
	action, idx := matchRules(rules, argv)
	// "always-this-session" promotes a previously-confirmed argv to
	// auto_allow for the lifetime of this broker.
	if action == ActionConfirm && b.isSessionAllowed(argv) {
		action = ActionAutoAllow
	}
	m := &matchedRule{Idx: idx, Action: action}
	if idx >= 0 {
		r := rules[idx]
		m.Rule = &r
	}
	return m
}

// handleCheck answers a dry-run "which rule would fire?" probe. Nothing
// executes and cwd is not consulted — matching is a pure function of the
// rule list and argv — so the sandbox may ask freely; the answer exposes
// nothing the --list-rules op does not already hand out. Session
// promotion is applied so the reported action is the one an exec would
// take.
func (b *Broker) handleCheck(enc *json.Encoder, req brokerRequest) {
	if len(req.Argv) == 0 {
		_ = enc.Encode(brokerFrame{Type: frameTypeDenied, Reason: denyReasonInvalid})
		return
	}
	_ = enc.Encode(brokerFrame{Type: frameTypeCheck, Matched: b.matchVerdict(req.Argv)})
}

// awaitApproval enqueues req, sends the pending frame, and blocks until
// the approver responds or the timeout fires. verdict is attached to the
// pending frame so the waiting sandbox knows which rule prompted.
func (b *Broker) awaitApproval(req brokerRequest, verdict *matchedRule, enc *json.Encoder) string {
	p := &pendingRequest{
		id:       newRequestID(),
		token:    newToken(),
		req:      req,
		matchIdx: verdict.Idx,
		enqueued: time.Now(),
		decision: make(chan string, 1),
	}
	b.mu.Lock()
	b.pending[p.id] = p
	b.mu.Unlock()
	defer func() {
		b.mu.Lock()
		delete(b.pending, p.id)
		notifID := p.notifID
		if notifID != 0 {
			delete(b.notifByID, notifID)
		}
		b.mu.Unlock()
		// Dismiss the toast however the request resolved (toast, web,
		// CLI, or timeout) so stale notifications don't linger.
		if notifID != 0 && b.dbus != nil {
			_ = b.dbus.Close(notifID)
		}
	}()

	if err := enc.Encode(brokerFrame{Type: frameTypePending, ID: p.id, Matched: verdict}); err != nil {
		return "deny"
	}

	b.notifyApprover(p)

	select {
	case d := <-p.decision:
		return d
	case <-time.After(time.Duration(b.conf().ApprovalTimeoutS) * time.Second):
		// once.Do means whoever fired resolve() first wins — if an
		// approver decision raced the timer, that decision is already
		// in the buffered channel. Read it back so we honour it
		// rather than always reporting "timeout".
		p.resolve("timeout")
		return <-p.decision
	}
}

// execAndStream runs argv on the host (host env, request cwd) and
// streams stdout/stderr/exit frames back as data arrives.
//
// Each pipe read becomes one frame, so a long-running command shows
// incremental output to the sandbox client instead of being buffered
// until exit. Frames can interleave at chunk boundaries between
// stdout and stderr — that matches real terminal behaviour.
func (b *Broker) execAndStream(enc *json.Encoder, req brokerRequest, matchIdx int, decision string) {
	argv := hostArgv(req.Argv)
	cmd := exec.Command(argv[0], argv[1:]...)
	// Never the agent's tree: a repository there carries hooks and config
	// that any git the command runs would execute with host credentials.
	cmd.Dir = filepath.Join(b.tmpDir, "cwd")
	cmd.Env = os.Environ() // host env, not sandbox env
	if len(req.Stdin) > 0 {
		cmd.Stdin = bytes.NewReader(req.Stdin)
	}
	// Hand git-safe its allowlist from this broker's in-memory
	// config. It is set unconditionally (empty included) so a stray host
	// environment value can never widen it.
	if len(req.Argv) > 0 && req.Argv[0] == "git-safe" {
		cfg := b.conf()
		cmd.Env = append(cmd.Env,
			allowedRemotesEnv+"="+allowedRemotesJSON(cfg.AllowedRemotes),
			requestCwdEnv+"="+req.Cwd,
			allowedRootsEnv+"="+strings.Join(b.resolvedRoots(), "\n"),
		)
	}
	// gh-release reads the files it publishes, so it needs the same
	// confinement. Always set: unset would mean "trusted, run by hand".
	if len(req.Argv) > 0 && req.Argv[0] == "gh-release" {
		cmd.Env = append(cmd.Env,
			requestCwdEnv+"="+req.Cwd,
			allowedRootsEnv+"="+strings.Join(b.resolvedRoots(), "\n"),
		)
	}

	// Acquire pipes before Start; Wait closes them so readers must
	// drain to EOF before Wait returns.
	stdoutPipe, err := cmd.StdoutPipe()
	if err != nil {
		b.emitStartFailure(enc, req, matchIdx, decision, err)
		return
	}
	stderrPipe, err := cmd.StderrPipe()
	if err != nil {
		b.emitStartFailure(enc, req, matchIdx, decision, err)
		return
	}
	if err := cmd.Start(); err != nil {
		b.emitStartFailure(enc, req, matchIdx, decision, err)
		return
	}

	// json.Encoder is not safe for concurrent use; serialize writes
	// from both reader goroutines through a mutex.
	var encMu sync.Mutex
	emit := func(fr brokerFrame) {
		encMu.Lock()
		defer encMu.Unlock()
		_ = enc.Encode(fr)
	}

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		streamPipe(stdoutPipe, frameTypeStdout, emit)
	}()
	go func() {
		defer wg.Done()
		streamPipe(stderrPipe, frameTypeStderr, emit)
	}()
	wg.Wait()

	exitCode := 0
	if runErr := cmd.Wait(); runErr != nil {
		var ee *exec.ExitError
		if errors.As(runErr, &ee) {
			exitCode = ee.ExitCode()
		} else {
			exitCode = -1
			emit(brokerFrame{Type: frameTypeStderr, Data: "bwai broker: " + runErr.Error() + "\n"})
		}
	}
	code := exitCode
	emit(brokerFrame{Type: frameTypeExit, Code: &code})

	b.auditLog.write(auditEntry{
		Argv:        req.Argv,
		Cwd:         req.Cwd,
		MatchedRule: matchIdx,
		Decision:    decision,
		ExitCode:    &code,
	})
}

// streamPipe reads chunks from r and turns each non-empty read into a
// frame of the given type. Stops on EOF or read error.
func streamPipe(r io.Reader, frameType string, emit func(brokerFrame)) {
	buf := make([]byte, 4096)
	for {
		n, err := r.Read(buf)
		if n > 0 {
			emit(brokerFrame{Type: frameType, Data: string(buf[:n])})
		}
		if err != nil {
			return
		}
	}
}

// emitStartFailure synthesizes the stderr+exit frame pair when the
// child never started (bad path, fork failure, pipe alloc failure).
// We can't ask the OS for an exit code in that case, so we use -1 to
// match the previous behaviour.
func (b *Broker) emitStartFailure(enc *json.Encoder, req brokerRequest, matchIdx int, decision string, runErr error) {
	_ = enc.Encode(brokerFrame{Type: frameTypeStderr, Data: "bwai broker: " + runErr.Error() + "\n"})
	code := -1
	_ = enc.Encode(brokerFrame{Type: frameTypeExit, Code: &code})
	b.auditLog.write(auditEntry{
		Argv:        req.Argv,
		Cwd:         req.Cwd,
		MatchedRule: matchIdx,
		Decision:    decision,
		ExitCode:    &code,
	})
}

// hostArgv maps a sandbox-facing command name onto this binary, so a
// wrapper the agent calls inside the sandbox does not have to exist on
// the host PATH. The sandbox copies of `git-safe` and `git-sign` are
// broker clients; the policy they defer to is the same-named subcommand
// of this binary, which the broker runs here on the host.
//
// The mapping happens after the rules have matched the original argv, so
// it cannot name a command the rules did not authorize — the request
// still has to look exactly like ["git-safe", …] to get this far.
func hostArgv(argv []string) []string {
	if len(argv) == 0 || !hostSubcommands[argv[0]] {
		return argv
	}
	self, err := os.Executable()
	if err != nil {
		// Degrade to a PATH lookup rather than refusing: the exec will
		// fail loudly, which is the honest outcome, and the sandbox
		// cannot influence whether os.Executable succeeds.
		return argv
	}
	return append([]string{self}, argv...)
}

// hostSubcommands are the argv[0] names hostArgv resolves to this binary.
var hostSubcommands = map[string]bool{"git-safe": true, "gh-safe": true, "gh-release": true, "git-sign": true}

// resolveCwd checks that a request cwd lies inside the project or one of
// the extra roots, after resolving symlinks — the agent can plant a link
// in its tree that points anywhere on the host — and returns the resolved
// path.
func (b *Broker) resolveCwd(cwd string) (string, bool) {
	if !filepath.IsAbs(cwd) {
		return "", false
	}
	resolved, err := filepath.EvalSymlinks(cwd)
	if err != nil {
		return "", false
	}
	return resolved, withinAny(resolved, b.resolvedRoots())
}

// pathOutsideRoots returns the first argument that names an existing host
// path outside the roots, or "". Host commands run with the host user's
// file access, so without this an allowed command that reads a file —
// `gh issue create --body-file ~/.git-credentials`, `gh api -F x=@key` —
// posts host secrets wherever the command writes. A rule cannot express
// "any file-valued flag", so the check is on every argument: the whole
// token, the value after "=", and a leading "@" stripped. Relative paths
// resolve against the empty directory commands run in.
func (b *Broker) pathOutsideRoots(args []string) string {
	roots := b.resolvedRoots()
	cwd := filepath.Join(b.tmpDir, "cwd")
	for _, tok := range args {
		cands := []string{tok}
		if _, v, ok := strings.Cut(tok, "="); ok {
			cands = append(cands, v)
		}
		for _, c := range cands {
			c = strings.TrimPrefix(c, "@")
			if c == "" || c == "-" {
				continue
			}
			p := c
			if !filepath.IsAbs(p) {
				p = filepath.Join(cwd, p)
			}
			if _, err := os.Stat(p); err != nil {
				continue
			}
			resolved, err := filepath.EvalSymlinks(p)
			if err != nil || !withinAny(resolved, roots) {
				if resolved != cwd {
					return tok
				}
			}
		}
	}
	return ""
}

func (b *Broker) conf() BrokerConfig {
	b.cfgMu.RLock()
	defer b.cfgMu.RUnlock()
	return b.cfg
}

func (b *Broker) roots() []string {
	b.cfgMu.RLock()
	defer b.cfgMu.RUnlock()
	return b.extraRoots
}

func (b *Broker) uids() []int {
	b.cfgMu.RLock()
	defer b.cfgMu.RUnlock()
	return b.allowedUIDs
}

// resolvedRoots is the project dir plus the extra roots, each resolved
// through symlinks so they compare against resolved request paths.
func (b *Broker) resolvedRoots() []string {
	var out []string
	for _, root := range append([]string{b.projectDir}, b.roots()...) {
		if root == "" {
			continue
		}
		if r, err := filepath.EvalSymlinks(root); err == nil {
			out = append(out, r)
		}
	}
	return out
}

// checkRateLimit enforces both the inter-confirm minimum interval and
// the per-session cap. Confirms only — auto_allow is unbounded.
func (b *Broker) checkRateLimit() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	now := time.Now()
	if b.confirmWindow > 0 {
		b.confirmHist = slices.DeleteFunc(b.confirmHist, func(t time.Time) bool {
			return now.Sub(t) > b.confirmWindow
		})
	}
	if len(b.confirmHist) >= rateLimitConfirmsPerSess {
		return false
	}
	if n := len(b.confirmHist); n > 0 {
		if now.Sub(b.confirmHist[n-1]) < time.Duration(rateLimitMinIntervalMs)*time.Millisecond {
			return false
		}
	}
	b.confirmHist = append(b.confirmHist, now)
	return true
}

func (b *Broker) recordSessionAllow(argv []string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	cp := make([]string, len(argv))
	copy(cp, argv)
	b.sessAllow = append(b.sessAllow, cp)
}

func (b *Broker) isSessionAllowed(argv []string) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, a := range b.sessAllow {
		if argvEqual(a, argv) {
			return true
		}
	}
	return false
}

func argvEqual(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// Approver protocol — host-only, used by `bwai approve`. NDJSON over
// approve.sock. Op kinds: "list" returns the pending queue; "decide"
// resolves one request.
type approverRequest struct {
	Op       string `json:"op"`
	ID       string `json:"id,omitempty"`
	Decision string `json:"decision,omitempty"` // "approve" | "deny" | "always"
}

type approverPending struct {
	ID         string   `json:"id"`
	Argv       []string `json:"argv"`
	Cwd        string   `json:"cwd"`
	AgeMs      int64    `json:"age_ms"`
	ProjectDir string   `json:"project_dir,omitempty"`
}

type approverReply struct {
	OK      bool              `json:"ok"`
	Error   string            `json:"error,omitempty"`
	Pending []approverPending `json:"pending,omitempty"`
}

func (b *Broker) serveApprover() {
	for {
		conn, err := b.approveLn.Accept()
		if err != nil {
			if isClosedConn(err) {
				return
			}
			continue
		}
		go b.handleApproverConn(conn)
	}
}

func (b *Broker) handleApproverConn(conn net.Conn) {
	defer conn.Close()
	r := bufio.NewReader(conn)
	dec := json.NewDecoder(r)
	enc := json.NewEncoder(conn)

	for {
		var req approverRequest
		if err := dec.Decode(&req); err != nil {
			if !errors.Is(err, io.EOF) {
				_ = enc.Encode(approverReply{Error: "decode: " + err.Error()})
			}
			return
		}
		switch req.Op {
		case "list":
			_ = enc.Encode(approverReply{OK: true, Pending: b.snapshotPending()})
		case "decide":
			if req.Decision != "approve" && req.Decision != "deny" && req.Decision != "always" {
				_ = enc.Encode(approverReply{Error: "invalid decision"})
				continue
			}
			b.mu.Lock()
			p, ok := b.pending[req.ID]
			b.mu.Unlock()
			if !ok {
				_ = enc.Encode(approverReply{Error: "no such id"})
				continue
			}
			p.resolve(req.Decision)
			_ = enc.Encode(approverReply{OK: true})
		default:
			_ = enc.Encode(approverReply{Error: "unknown op"})
		}
	}
}

func (b *Broker) snapshotPending() []approverPending {
	b.mu.Lock()
	defer b.mu.Unlock()
	out := make([]approverPending, 0, len(b.pending))
	now := time.Now()
	for _, p := range b.pending {
		out = append(out, approverPending{
			ID:         p.id,
			Argv:       p.req.Argv,
			Cwd:        p.req.Cwd,
			AgeMs:      now.Sub(p.enqueued).Milliseconds(),
			ProjectDir: b.projectDir,
		})
	}
	return out
}

func newRequestID() string {
	var buf [4]byte
	_, _ = rand.Read(buf[:])
	return hex.EncodeToString(buf[:])
}

// newToken mints the single-use secret that authorizes a web decision.
// 128 bits of entropy → 32 hex chars, big enough that the sandbox can't
// guess or brute-force it even though it can reach the loopback port.
func newToken() string {
	var buf [16]byte
	_, _ = rand.Read(buf[:])
	return hex.EncodeToString(buf[:])
}

// urlFor builds the token-protected approval URL for a pending request.
// Returns "" when web mode is off (no base URL bound).
func (b *Broker) urlFor(p *pendingRequest) string {
	if b.baseURL == "" {
		return ""
	}
	return b.baseURL + "/r/" + p.id + "?k=" + p.token
}

// notifyApprover fires the best-effort host-side nudge for a pending
// confirm request. With web mode on and a session bus reachable it
// posts a rich D-Bus toast (Approve/Deny/Open) linking to the
// token-protected page; otherwise it falls back to the oob notify-send
// nudge. Either way `bwai approve` remains available — this only adds a
// shortcut, it never gates approval.
func (b *Broker) notifyApprover(p *pendingRequest) {
	cfg := b.conf()
	if cfg.webApprove() && b.dbus != nil {
		url := b.urlFor(p)
		summary, body := webNotification(p.req.Argv, b.projectDir, url)
		// Action pairs: id, label. "default" fires on body click.
		actions := []string{"default", "", "approve", "Approve", "deny", "Deny", "open", "Open page"}
		id, err := b.dbus.Notify(summary, body, url, actions, int32(cfg.ApprovalTimeoutS*1000))
		if err == nil {
			b.mu.Lock()
			p.notifID = id
			b.notifByID[id] = p
			b.mu.Unlock()
			return
		}
		// D-Bus send failed — degrade to the oob nudge below.
	}
	if cfg.oobNotify() {
		summary, body := pendingNotification(p.req.Argv, b.projectDir)
		notifier(summary, body)
	}
}

// peerUID returns the uid of the process on the other end of a unix
// socket, as the kernel recorded it at connect time.
func peerUID(conn net.Conn) (int, error) {
	uc, ok := conn.(*net.UnixConn)
	if !ok {
		return -1, errors.New("not a unix socket")
	}
	raw, err := uc.SyscallConn()
	if err != nil {
		return -1, err
	}
	var cred *syscall.Ucred
	var credErr error
	if err := raw.Control(func(fd uintptr) {
		cred, credErr = syscall.GetsockoptUcred(int(fd), syscall.SOL_SOCKET, syscall.SO_PEERCRED)
	}); err != nil {
		return -1, err
	}
	if credErr != nil {
		return -1, credErr
	}
	return int(cred.Uid), nil
}

func isClosedConn(err error) bool {
	return errors.Is(err, net.ErrClosed)
}

// allowedRemotesJSON encodes the allowlist for allowedRemotesEnv. It holds
// only strings, so Marshal cannot fail.
func allowedRemotesJSON(r []AllowedRemote) string {
	b, _ := json.Marshal(r)
	return string(b)
}
