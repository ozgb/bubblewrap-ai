package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
)

// ghReleaseUsage is printed by `gh-release --help` and on argv errors.
const ghReleaseUsage = `gh-release — append-only GitHub release uploads for the bwai broker.

Usage:
  gh-release -R <owner/repo> add <tag> [--by-hash] [--target <sha>] <file>...

add creates the release <tag> when it does not exist (titled <tag>, no
notes, not marked latest), then uploads each file as a new asset. The asset
is named after the file, or with --by-hash after the sha256 of its contents.
--target <sha> (40 hex digits) is the commit a new release's tag points at;
without it GitHub tags the default branch's head. It is ignored when the
release already exists.

An asset whose name already exists in the release is refused: nothing is
ever replaced, edited or deleted, and there is no draft, notes or title
from the caller. Files must be regular files inside the project, not
symlinks, at most 50 per call, each under 2 GiB and 4 GiB in all. One
upload runs at a time. -R comes first and is
required. Nothing else is accepted, and nothing is passed through to gh.

The rule pins the repository:
["gh-release", "-R", "owner/repo", "**"].`

// The tag slot must not read as a flag, and must not be a ref git would
// refuse, so a release cannot be created on a tag nobody can fetch.
var ghReleaseTagPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,99}$`)

// ghAssetNamePattern keeps names GitHub stores unchanged; it renames other
// characters on upload, which would defeat the already-exists check.
var ghAssetNamePattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,254}$`)

var ghCommitPattern = regexp.MustCompile(`^[0-9a-f]{40}$`)

const (
	ghReleaseMaxFiles = 50
	// GitHub requires each asset to be under 2 GiB.
	ghReleaseMaxFileSize = 2<<30 - 1
	// Every byte is copied to host disk and uploaded, and auto_allow is not
	// rate limited: a sparse file costs the agent nothing but costs the host
	// its full apparent size, so the call as a whole is capped too.
	ghReleaseMaxTotal = 4 << 30
	// Free space left on the staging filesystem after a call's copies.
	ghReleaseFreeHeadroom = 1 << 30
)

type releaseAdd struct {
	repo, tag, target string
	byHash            bool
	files             []string
}

func parseGhRelease(args []string) (releaseAdd, error) {
	var ra releaseAdd
	if len(args) < 3 || args[0] != "-R" {
		return ra, errors.New("expected -R <owner/repo> add …")
	}
	ra.repo = args[1]
	if !ghRepoPattern.MatchString(ra.repo) {
		return ra, fmt.Errorf("not an owner/repo: %q", ra.repo)
	}
	if args[2] != "add" {
		return ra, fmt.Errorf("unknown subcommand %q", args[2])
	}
	if len(args) < 4 {
		return ra, errors.New("add needs a tag")
	}
	ra.tag = args[3]
	if !ghReleaseTagPattern.MatchString(ra.tag) || strings.Contains(ra.tag, "..") ||
		strings.HasSuffix(ra.tag, ".") || strings.HasSuffix(ra.tag, ".lock") {
		return ra, fmt.Errorf("not an allowed tag: %q", ra.tag)
	}
	rest := args[4:]
	for i := 0; i < len(rest); i++ {
		switch a := rest[i]; {
		case a == "--by-hash" && !ra.byHash:
			ra.byHash = true
		case a == "--target" && ra.target == "":
			if i+1 >= len(rest) || !ghCommitPattern.MatchString(rest[i+1]) {
				return ra, errors.New("--target takes a full 40-digit lowercase commit sha")
			}
			i++
			ra.target = rest[i]
		case a == "" || strings.HasPrefix(a, "-"):
			return ra, fmt.Errorf("unexpected argument %q (a file starting with - can be given as ./%s)", a, a)
		default:
			ra.files = append(ra.files, a)
		}
	}
	if len(ra.files) == 0 {
		return ra, errors.New("add needs at least one file")
	}
	if len(ra.files) > ghReleaseMaxFiles {
		return ra, fmt.Errorf("at most %d files per call, got %d", ghReleaseMaxFiles, len(ra.files))
	}
	return ra, nil
}

// openConfined opens one file the caller names. The host runs this with
// the host user's access, so the check is on what was actually opened (the
// descriptor's /proc path), not on the name: a directory swapped for a
// symlink between a check and an open cannot redirect it.
func openConfined(cwd, name string, roots []string) (*os.File, error) {
	p := name
	if !filepath.IsAbs(p) {
		p = filepath.Join(cwd, p)
	}
	// O_NONBLOCK so a FIFO cannot hang the open; the fstat below refuses it.
	f, err := os.OpenFile(p, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		if errors.Is(err, syscall.ELOOP) {
			return nil, fmt.Errorf("%s is a symlink", name)
		}
		return nil, err
	}
	info, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, err
	}
	if !info.Mode().IsRegular() {
		f.Close()
		return nil, fmt.Errorf("%s is not a regular file", name)
	}
	if roots != nil {
		real, err := os.Readlink(fmt.Sprintf("/proc/self/fd/%d", f.Fd()))
		if err != nil {
			f.Close()
			return nil, err
		}
		if !withinAny(real, roots) {
			f.Close()
			return nil, fmt.Errorf("%s is outside the project (%s)", name, real)
		}
	}
	return f, nil
}

type stagedAsset struct {
	name, sum string
	size      int64
}

// stageAsset copies f into dir, hashing it on the way, and refuses a file
// that grows past size, the length it was budgeted at. Uploading the
// private copy, not the agent's file, means the bytes hashed are the bytes
// published even if the agent rewrites the file in place meanwhile.
func stageAsset(f *os.File, base, dir string, size int64, byHash bool) (stagedAsset, error) {
	if !byHash && !ghAssetNamePattern.MatchString(base) {
		return stagedAsset{}, fmt.Errorf("%q is not a plain asset name (letters, digits, . _ -); use --by-hash or rename it", base)
	}
	tmp, err := os.CreateTemp(dir, ".staging-*")
	if err != nil {
		return stagedAsset{}, err
	}
	defer os.Remove(tmp.Name())
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(tmp, h), io.LimitReader(f, size+1))
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return stagedAsset{}, err
	}
	if n > size {
		return stagedAsset{}, fmt.Errorf("%s grew while it was being read", base)
	}
	a := stagedAsset{name: base, sum: hex.EncodeToString(h.Sum(nil)), size: n}
	if byHash {
		a.name = a.sum
	}
	path := filepath.Join(dir, a.name)
	if _, err := os.Lstat(path); err == nil {
		return stagedAsset{}, fmt.Errorf("asset name %s is given twice", a.name)
	}
	if err := os.Rename(tmp.Name(), path); err != nil {
		return stagedAsset{}, err
	}
	return a, nil
}

// lockStaging makes uploads run one at a time, which bounds the host disk
// a burst of parallel calls can take. Holding the lock also means anything
// else under root is left over from a run that died, so it is removed.
func lockStaging(root string) (unlock func(), err error) {
	if err := os.MkdirAll(root, 0o700); err != nil {
		return nil, err
	}
	lf, err := os.OpenFile(filepath.Join(root, ".lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(lf.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		lf.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, errors.New("another gh-release upload is running; retry when it has finished")
		}
		return nil, err
	}
	entries, _ := os.ReadDir(root)
	for _, ent := range entries {
		if ent.Name() != ".lock" {
			os.RemoveAll(filepath.Join(root, ent.Name()))
		}
	}
	return func() { lf.Close() }, nil
}

func statfsFree(path string) (int64, error) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(path, &st); err != nil {
		return 0, err
	}
	return int64(st.Bavail) * st.Bsize, nil
}

// ghRun runs gh in dir ("" for the caller's own) with the given output
// streams. Swapped out in tests.
type ghRun func(dir string, stdout, stderr io.Writer, args ...string) error

type ghReleaseEnv struct {
	out, errOut io.Writer
	run         ghRun
	cwd         string
	roots       []string
	stagingRoot string
	freeBytes   func(path string) (int64, error)
}

// releaseAssetNames returns the names of the release's assets, and false
// when there is no release <tag>. A draft <tag> is an error: the tags
// endpoint does not see drafts, so creating would publish a second release
// beside it.
func releaseAssetNames(e ghReleaseEnv, repo, tag string) ([]string, bool, error) {
	var out, stderr bytes.Buffer
	if err := e.run("", &out, &stderr, "api", "repos/"+repo+"/releases/tags/"+tag, "--jq", ".id"); err != nil {
		if strings.Contains(stderr.String(), "HTTP 404") {
			out.Reset()
			// tag is pattern-checked, so it cannot break out of the jq string.
			if err := e.run("", &out, e.errOut, "api", "--paginate", "repos/"+repo+"/releases",
				"--jq", `.[] | select(.draft and .tag_name == "`+tag+`") | .id`); err != nil {
				return nil, false, err
			}
			if strings.TrimSpace(out.String()) != "" {
				return nil, false, fmt.Errorf("release %s is a draft; gh-release only adds to published releases", tag)
			}
			return nil, false, nil
		}
		e.errOut.Write(stderr.Bytes())
		return nil, false, err
	}
	id := strings.TrimSpace(out.String())
	if !ghIDPattern.MatchString(id) {
		return nil, false, fmt.Errorf("unexpected release id for %s: %q", tag, id)
	}
	out.Reset()
	if err := e.run("", &out, e.errOut, "api", "--paginate", "repos/"+repo+"/releases/"+id+"/assets", "--jq", ".[].name"); err != nil {
		return nil, false, err
	}
	return strings.Fields(out.String()), true, nil
}

func addReleaseAssets(e ghReleaseEnv, ra releaseAdd) error {
	unlock, err := lockStaging(e.stagingRoot)
	if err != nil {
		return err
	}
	defer unlock()

	files := make([]*os.File, 0, len(ra.files))
	defer func() {
		for _, f := range files {
			f.Close()
		}
	}()
	sizes := make([]int64, 0, len(ra.files))
	var total int64
	for _, name := range ra.files {
		f, err := openConfined(e.cwd, name, e.roots)
		if err != nil {
			return err
		}
		files = append(files, f)
		info, err := f.Stat()
		if err != nil {
			return err
		}
		if info.Size() > ghReleaseMaxFileSize {
			return fmt.Errorf("%s is %d bytes; GitHub assets must be under 2 GiB", name, info.Size())
		}
		sizes = append(sizes, info.Size())
		total += info.Size()
	}
	if total > ghReleaseMaxTotal {
		return fmt.Errorf("the files total %d bytes; one call uploads at most 4 GiB", total)
	}
	free, err := e.freeBytes(e.stagingRoot)
	if err != nil {
		return err
	}
	if free-total < ghReleaseFreeHeadroom {
		return fmt.Errorf("not enough free space to stage %d bytes (%d free)", total, free)
	}

	dir, err := os.MkdirTemp(e.stagingRoot, "")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)

	var assets []stagedAsset
	for i, f := range files {
		a, err := stageAsset(f, filepath.Base(ra.files[i]), dir, sizes[i], ra.byHash)
		if err != nil {
			return err
		}
		assets = append(assets, a)
	}

	existing, exists, err := releaseAssetNames(e, ra.repo, ra.tag)
	if err != nil {
		return err
	}
	for _, a := range assets {
		for _, x := range existing {
			if a.name == x {
				return fmt.Errorf("release %s already has an asset named %s; assets are never replaced", ra.tag, a.name)
			}
		}
	}
	if !exists {
		args := []string{"release", "create", ra.tag, "-R", ra.repo, "--title", ra.tag, "--notes", "", "--latest=false"}
		if ra.target != "" {
			args = append(args, "--target", ra.target)
		}
		if err := e.run("", io.Discard, e.errOut, args...); err != nil {
			return err
		}
		fmt.Fprintf(e.out, "created release %s\n", ra.tag)
	}
	// No --clobber, ever: GitHub refuses a duplicate name, which also
	// covers an asset added between the listing above and this upload.
	// Bare names from inside dir, because gh reads "path#label" and the
	// host's staging path may contain a '#'.
	args := []string{"release", "upload", ra.tag, "-R", ra.repo}
	for _, a := range assets {
		args = append(args, a.name)
	}
	if err := e.run(dir, io.Discard, e.errOut, args...); err != nil {
		return err
	}
	for _, a := range assets {
		fmt.Fprintf(e.out, "added %s (%d bytes, sha256 %s)\n", a.name, a.size, a.sum)
	}
	return nil
}

func execGhStreams(dir string, stdout, stderr io.Writer, args ...string) error {
	cmd := exec.Command("gh", args...)
	cmd.Dir = dir
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	return cmd.Run()
}

// runGhReleaseClient is the sandbox-side half, reached as the `gh-release`
// persona. It decides nothing: it forwards ["gh-release", …] to the broker.
func runGhReleaseClient(args []string) int {
	if len(args) == 1 && (args[0] == "-h" || args[0] == "--help" || args[0] == "help") {
		fmt.Println(ghReleaseUsage)
		return 0
	}
	return runOutsideExec(append([]string{"gh-release"}, args...))
}

// runGhRelease is the host-side half: the `bwai gh-release …` subcommand
// the broker runs once a ["gh-release", …] rule matches.
func runGhRelease(args []string) int {
	roots, err := releaseRoots()
	if err != nil {
		fmt.Fprintf(os.Stderr, "gh-release: %v\n", err)
		return 1
	}
	cwd := os.Getenv(requestCwdEnv)
	if cwd == "" {
		cwd, _ = os.Getwd()
	}
	return ghRelease(args, ghReleaseEnv{
		out:         os.Stdout,
		errOut:      os.Stderr,
		run:         execGhStreams,
		cwd:         cwd,
		roots:       roots,
		stagingRoot: filepath.Join(brokerPrivateDir(), "release-staging"),
		freeBytes:   statfsFree,
	})
}

// releaseRoots is allowedRoots, except that a variable set to nothing is
// refused rather than read as "run by hand, trusted": the broker always
// sets it, so empty there means no root resolved, not no confinement.
func releaseRoots() ([]string, error) {
	v, set := os.LookupEnv(allowedRootsEnv)
	if !set {
		return nil, nil
	}
	var roots []string
	for _, r := range strings.Split(v, "\n") {
		if r != "" {
			roots = append(roots, r)
		}
	}
	if len(roots) == 0 {
		return nil, fmt.Errorf("%s is set but empty; refusing to read files with no project root", allowedRootsEnv)
	}
	return roots, nil
}

func ghRelease(args []string, e ghReleaseEnv) int {
	if len(args) == 1 && (args[0] == "-h" || args[0] == "--help" || args[0] == "help") {
		fmt.Fprintln(e.out, ghReleaseUsage)
		return 0
	}
	ra, err := parseGhRelease(args)
	if err != nil {
		fmt.Fprintf(e.errOut, "gh-release: %v\n", err)
		fmt.Fprintln(e.errOut, ghReleaseUsage)
		return 2
	}
	if err := addReleaseAssets(e, ra); err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			return ee.ExitCode()
		}
		fmt.Fprintf(e.errOut, "gh-release: %v\n", err)
		return 1
	}
	return 0
}
