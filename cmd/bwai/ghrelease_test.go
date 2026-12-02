package main

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
)

func TestParseGhReleaseRefuses(t *testing.T) {
	sha := strings.Repeat("a", 40)
	cases := map[string][]string{
		"no args":            {},
		"missing -R":         {"add", "v1", "a.bin"},
		"bad repo":           {"-R", "o/r/../x", "add", "v1", "a.bin"},
		"unknown subcommand": {"-R", "o/r", "delete", "v1"},
		"no tag":             {"-R", "o/r", "add"},
		"no files":           {"-R", "o/r", "add", "v1"},
		"flag as tag":        {"-R", "o/r", "add", "--clobber", "a.bin"},
		"tag with slash":     {"-R", "o/r", "add", "a/b", "a.bin"},
		"tag with ..":        {"-R", "o/r", "add", "a..b", "a.bin"},
		"tag ending .lock":   {"-R", "o/r", "add", "a.lock", "a.bin"},
		"clobber":            {"-R", "o/r", "add", "v1", "--clobber", "a.bin"},
		"draft":              {"-R", "o/r", "add", "v1", "--draft", "a.bin"},
		"notes":              {"-R", "o/r", "add", "v1", "--notes=x", "a.bin"},
		"short target":       {"-R", "o/r", "add", "v1", "--target", "abc123", "a.bin"},
		"branch target":      {"-R", "o/r", "add", "v1", "--target", "main", "a.bin"},
		"target missing":     {"-R", "o/r", "add", "v1", "a.bin", "--target"},
		"target twice":       {"-R", "o/r", "add", "v1", "--target", sha, "--target", sha, "a.bin"},
		"empty file":         {"-R", "o/r", "add", "v1", ""},
	}
	for name, args := range cases {
		t.Run(name, func(t *testing.T) {
			if _, err := parseGhRelease(args); err == nil {
				t.Fatalf("parseGhRelease(%q) accepted", args)
			}
		})
	}
	many := []string{"-R", "o/r", "add", "v1"}
	for i := 0; i <= ghReleaseMaxFiles; i++ {
		many = append(many, "a.bin")
	}
	if _, err := parseGhRelease(many); err == nil {
		t.Fatal("accepted more than the file cap")
	}
}

func TestParseGhRelease(t *testing.T) {
	sha := strings.Repeat("0", 40)
	ra, err := parseGhRelease([]string{"-R", "o/r", "add", "assets-1", "a.bin", "--by-hash", "--target", sha, "b.bin"})
	if err != nil {
		t.Fatal(err)
	}
	if ra.repo != "o/r" || ra.tag != "assets-1" || !ra.byHash || ra.target != sha || !slices.Equal(ra.files, []string{"a.bin", "b.bin"}) {
		t.Fatalf("parsed %+v", ra)
	}
}

// fakeGhRelease plays GitHub for one repository: releases by tag, each with
// its asset names.
type fakeGhRelease struct {
	releases map[string][]string
	drafts   []string
	calls    [][]string
	uploaded map[string]string // asset name -> contents at upload time
}

func (f *fakeGhRelease) run(dir string, stdout, stderr io.Writer, args ...string) error {
	f.calls = append(f.calls, args)
	switch {
	case args[0] == "api" && args[1] == "--paginate" && strings.HasSuffix(args[2], "/releases"):
		for _, tag := range f.drafts {
			if strings.Contains(args[4], `"`+tag+`"`) {
				io.WriteString(stdout, "99\n")
			}
		}
	case args[0] == "api" && strings.Contains(args[1], "/releases/tags/"):
		tag := args[1][strings.LastIndex(args[1], "/")+1:]
		if _, ok := f.releases[tag]; !ok {
			io.WriteString(stderr, "gh: Not Found (HTTP 404)\n")
			return errFake
		}
		io.WriteString(stdout, "77\n")
	case args[0] == "api" && args[1] == "--paginate":
		for _, names := range f.releases {
			for _, n := range names {
				io.WriteString(stdout, n+"\n")
			}
		}
	case args[0] == "release" && args[1] == "create":
		f.releases[args[2]] = nil
	case args[0] == "release" && args[1] == "upload":
		if slices.Contains(args, "--clobber") {
			panic("--clobber passed to gh")
		}
		for _, name := range args[5:] {
			if strings.ContainsAny(name, "/#") {
				return fmt.Errorf("upload argument %q is not a bare asset name", name)
			}
			data, err := os.ReadFile(filepath.Join(dir, name))
			if err != nil {
				return err
			}
			f.uploaded[name] = string(data)
			f.releases[args[2]] = append(f.releases[args[2]], name)
		}
	}
	return nil
}

var errFake = io.ErrUnexpectedEOF

func newReleaseEnv(t *testing.T) (ghReleaseEnv, *fakeGhRelease, string) {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	fake := &fakeGhRelease{releases: map[string][]string{}, uploaded: map[string]string{}}
	return ghReleaseEnv{
		out:         io.Discard,
		errOut:      io.Discard,
		run:         fake.run,
		cwd:         root,
		roots:       []string{root},
		stagingRoot: filepath.Join(t.TempDir(), "has#hash"),
		freeBytes:   func(string) (int64, error) { return 1 << 40, nil },
	}, fake, root
}

func TestGhReleaseCreatesThenAppends(t *testing.T) {
	e, fake, root := newReleaseEnv(t)
	writeFile(t, filepath.Join(root, "a.bin"), "alpha")
	writeFile(t, filepath.Join(root, "b.bin"), "beta")
	sha := strings.Repeat("c", 40)

	if code := ghRelease([]string{"-R", "o/r", "add", "v1", "--target", sha, "a.bin"}, e); code != 0 {
		t.Fatalf("first add: exit %d", code)
	}
	create := []string{"release", "create", "v1", "-R", "o/r", "--title", "v1", "--notes", "", "--latest=false", "--target", sha}
	if !slices.ContainsFunc(fake.calls, func(c []string) bool { return slices.Equal(c, create) }) {
		t.Fatalf("no %q in %q", create, fake.calls)
	}

	fake.calls = nil
	if code := ghRelease([]string{"-R", "o/r", "add", "v1", "b.bin"}, e); code != 0 {
		t.Fatalf("second add: exit %d", code)
	}
	for _, c := range fake.calls {
		if c[0] == "release" && c[1] == "create" {
			t.Fatal("created an existing release again")
		}
	}
	if got := fake.releases["v1"]; !slices.Equal(got, []string{"a.bin", "b.bin"}) {
		t.Fatalf("assets %q", got)
	}
}

func TestGhReleaseRefusesExistingName(t *testing.T) {
	e, fake, root := newReleaseEnv(t)
	fake.releases["v1"] = []string{"a.bin"}
	writeFile(t, filepath.Join(root, "a.bin"), "new contents")
	if code := ghRelease([]string{"-R", "o/r", "add", "v1", "a.bin"}, e); code == 0 {
		t.Fatal("replaced an existing asset")
	}
	if len(fake.uploaded) != 0 {
		t.Fatalf("uploaded %v", fake.uploaded)
	}
}

func TestGhReleaseByHash(t *testing.T) {
	e, fake, root := newReleaseEnv(t)
	writeFile(t, filepath.Join(root, "weird name.bin"), "payload")
	sum := sha256.Sum256([]byte("payload"))
	want := hex.EncodeToString(sum[:])
	if code := ghRelease([]string{"-R", "o/r", "add", "v1", "--by-hash", "weird name.bin"}, e); code != 0 {
		t.Fatalf("exit %d", code)
	}
	if fake.uploaded[want] != "payload" {
		t.Fatalf("uploaded %v, want %s", fake.uploaded, want)
	}
}

func TestGhReleaseRefusesFiles(t *testing.T) {
	outside := t.TempDir()
	writeFile(t, filepath.Join(outside, "secret"), "secret")
	cases := map[string]func(t *testing.T, root string) string{
		"symlink": func(t *testing.T, root string) string {
			writeFile(t, filepath.Join(root, "real.bin"), "x")
			if err := os.Symlink("real.bin", filepath.Join(root, "link.bin")); err != nil {
				t.Fatal(err)
			}
			return "link.bin"
		},
		"absolute path outside the roots": func(t *testing.T, root string) string {
			return filepath.Join(outside, "secret")
		},
		"relative path escaping the roots": func(t *testing.T, root string) string {
			rel, _ := filepath.Rel(root, filepath.Join(outside, "secret"))
			return rel
		},
		"symlinked directory pointing outside": func(t *testing.T, root string) string {
			if err := os.Symlink(outside, filepath.Join(root, "dir")); err != nil {
				t.Fatal(err)
			}
			return "dir/secret"
		},
		"directory": func(t *testing.T, root string) string {
			if err := os.Mkdir(filepath.Join(root, "d"), 0o755); err != nil {
				t.Fatal(err)
			}
			return "d"
		},
		"fifo": func(t *testing.T, root string) string {
			if err := syscall.Mkfifo(filepath.Join(root, "pipe"), 0o644); err != nil {
				t.Skip(err)
			}
			return "pipe"
		},
		"name that is not a plain asset name": func(t *testing.T, root string) string {
			writeFile(t, filepath.Join(root, "a b.bin"), "x")
			return "a b.bin"
		},
	}
	for name, setup := range cases {
		t.Run(name, func(t *testing.T) {
			e, fake, root := newReleaseEnv(t)
			file := setup(t, root)
			if code := ghRelease([]string{"-R", "o/r", "add", "v1", file}, e); code == 0 {
				t.Fatal("accepted")
			}
			if len(fake.calls) != 0 {
				t.Fatalf("gh called: %q", fake.calls)
			}
		})
	}
}

func TestGhReleaseRefusesDuplicateNames(t *testing.T) {
	e, fake, root := newReleaseEnv(t)
	if err := os.Mkdir(filepath.Join(root, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(root, "a.bin"), "one")
	writeFile(t, filepath.Join(root, "sub", "a.bin"), "two")
	if code := ghRelease([]string{"-R", "o/r", "add", "v1", "a.bin", "sub/a.bin"}, e); code == 0 {
		t.Fatal("accepted two assets with one name")
	}
	if len(fake.calls) != 0 {
		t.Fatalf("gh called: %q", fake.calls)
	}
}

// TestGhReleasePublishesWhatWasOpened swaps the path for another file
// after the open; the swapped-in file must not reach the upload.
func TestGhReleasePublishesWhatWasOpened(t *testing.T) {
	_, _, root := newReleaseEnv(t)
	path := filepath.Join(root, "a.bin")
	writeFile(t, path, "original")
	dir := t.TempDir()
	f, err := openConfined(root, "a.bin", []string{root})
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	writeFile(t, filepath.Join(root, "other"), "swapped")
	if err := os.Rename(filepath.Join(root, "other"), path); err != nil {
		t.Fatal(err)
	}
	a, err := stageAsset(f, "a.bin", dir, 8, false)
	if err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(filepath.Join(dir, a.name)); string(got) != "original" {
		t.Fatalf("staged %q", got)
	}
	sum := sha256.Sum256([]byte("original"))
	if a.sum != hex.EncodeToString(sum[:]) {
		t.Fatal("hash is not of the opened contents")
	}
}

func TestGhReleaseUsageNamesAdd(t *testing.T) {
	if !strings.Contains(ghReleaseUsage, " add <tag>") {
		t.Fatal("usage does not describe add")
	}
}

func TestGhReleaseBudget(t *testing.T) {
	sparse := func(t *testing.T, path string, size int64) {
		t.Helper()
		writeFile(t, path, "")
		if err := os.Truncate(path, size); err != nil {
			t.Fatal(err)
		}
	}
	cases := map[string]func(t *testing.T, e *ghReleaseEnv, root string) []string{
		"file of exactly 2 GiB": func(t *testing.T, e *ghReleaseEnv, root string) []string {
			sparse(t, filepath.Join(root, "big"), 2<<30)
			return []string{"big"}
		},
		"total over 4 GiB": func(t *testing.T, e *ghReleaseEnv, root string) []string {
			var names []string
			for i := 0; i < 3; i++ {
				n := fmt.Sprintf("part%d", i)
				sparse(t, filepath.Join(root, n), 1536<<20)
				names = append(names, n)
			}
			return names
		},
		"not enough free space": func(t *testing.T, e *ghReleaseEnv, root string) []string {
			e.freeBytes = func(string) (int64, error) { return ghReleaseFreeHeadroom + 2, nil }
			writeFile(t, filepath.Join(root, "a.bin"), "abc")
			return []string{"a.bin"}
		},
		"another upload running": func(t *testing.T, e *ghReleaseEnv, root string) []string {
			unlock, err := lockStaging(e.stagingRoot)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(unlock)
			writeFile(t, filepath.Join(root, "a.bin"), "abc")
			return []string{"a.bin"}
		},
	}
	for name, setup := range cases {
		t.Run(name, func(t *testing.T) {
			e, fake, root := newReleaseEnv(t)
			files := setup(t, &e, root)
			if code := ghRelease(append([]string{"-R", "o/r", "add", "v1"}, files...), e); code == 0 {
				t.Fatal("accepted")
			}
			if len(fake.calls) != 0 {
				t.Fatalf("gh called: %q", fake.calls)
			}
		})
	}
}

func TestGhReleaseSweepsStaleStaging(t *testing.T) {
	e, _, root := newReleaseEnv(t)
	stale := filepath.Join(e.stagingRoot, "stale")
	if err := os.MkdirAll(stale, 0o700); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(root, "a.bin"), "abc")
	if code := ghRelease([]string{"-R", "o/r", "add", "v1", "a.bin"}, e); code != 0 {
		t.Fatalf("exit %d", code)
	}
	if _, err := os.Lstat(stale); err == nil {
		t.Fatal("stale staging dir left in place")
	}
}

func TestGhReleaseRefusesDraft(t *testing.T) {
	e, fake, root := newReleaseEnv(t)
	fake.drafts = []string{"v1"}
	writeFile(t, filepath.Join(root, "a.bin"), "abc")
	if code := ghRelease([]string{"-R", "o/r", "add", "v1", "a.bin"}, e); code == 0 {
		t.Fatal("added to a tag that has a draft release")
	}
	for _, c := range fake.calls {
		if c[0] == "release" {
			t.Fatalf("ran %q", c)
		}
	}
}

func TestReleaseRootsRefusesEmpty(t *testing.T) {
	t.Setenv(allowedRootsEnv, "")
	if _, err := releaseRoots(); err == nil {
		t.Fatal("empty roots read as unconfined")
	}
	t.Setenv(allowedRootsEnv, "/a\n/b")
	if roots, err := releaseRoots(); err != nil || !slices.Equal(roots, []string{"/a", "/b"}) {
		t.Fatalf("roots %q, err %v", roots, err)
	}
}
