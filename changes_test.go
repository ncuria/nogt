package main

// The Changes view against a real git repository built in a temp folder.

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"unicode/utf8"
)

func makeRepo(t *testing.T) string {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	dir := t.TempDir()
	run := func(args ...string) {
		t.Helper()
		if out, err := git(dir, args...); err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
	}
	write := func(name, body string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	run("init", "-q")
	run("config", "user.email", "test@example.com")
	run("config", "user.name", "test")
	run("config", "commit.gpgsign", "false")
	write("a.txt", "one\ntwo\n")
	write("b.txt", "gone soon\n")
	write("c.txt", "moving\n")
	write(".gitignore", ".env\n")
	run("add", ".")
	run("commit", "-q", "-m", "first")
	write("a.txt", "one\nTWO\nthree\n")    // modified: +2 -1
	os.Remove(filepath.Join(dir, "b.txt")) // deleted
	run("mv", "c.txt", "d.txt")            // renamed
	write("new.txt", "hello\nworld\n")     // untracked: +2
	write("bin.dat", "a\x00b")             // untracked binary
	write(".env", "SECRET=1\n")            // ignored: must never show up
	os.Mkdir(filepath.Join(dir, "docs"), 0o700)
	write("docs/guide.md", "# hi\n") // untracked folder: listed file by file
	return dir
}

func TestGitChanges(t *testing.T) {
	dir := makeRepo(t)
	cs, err := gitChanges(dir)
	if err != nil {
		t.Fatal(err)
	}
	if !cs.Repo || cs.Branch == "" {
		t.Fatalf("change set: %+v", cs)
	}
	got := map[string]change{}
	for _, c := range cs.Files {
		got[c.Path] = c
	}
	want := map[string]string{"a.txt": "modified", "b.txt": "deleted", "d.txt": "renamed", "new.txt": "new", "bin.dat": "new", "docs/guide.md": "new"}
	for p, st := range want {
		if got[p].Status != st {
			t.Errorf("%s: status %q, want %q", p, got[p].Status, st)
		}
	}
	if _, ok := got[".env"]; ok {
		t.Error("ignored files must not appear")
	}
	if c := got["a.txt"]; c.Added != 2 || c.Deleted != 1 {
		t.Errorf("a.txt counts: +%d -%d", c.Added, c.Deleted)
	}
	if c := got["new.txt"]; c.Added != 2 {
		t.Errorf("new.txt counts: +%d", c.Added)
	}
	if !got["bin.dat"].Binary {
		t.Error("bin.dat should be binary")
	}
	if got["d.txt"].From != "c.txt" {
		t.Errorf("rename source: %q", got["d.txt"].From)
	}

	notRepo, _ := gitChanges(t.TempDir())
	if notRepo.Repo || notRepo.Message == "" {
		t.Errorf("outside a repo: %+v", notRepo)
	}
}

func TestGitDiffOnlyForChangedFiles(t *testing.T) {
	dir := makeRepo(t)
	d, err := gitDiff(dir, "a.txt")
	if err != nil || !strings.Contains(d, "-two") || !strings.Contains(d, "+TWO") {
		t.Fatalf("a.txt diff: %v\n%s", err, d)
	}
	if d, _ := gitDiff(dir, "new.txt"); !strings.Contains(d, "+hello") || !strings.Contains(d, "new file") {
		t.Errorf("new file diff:\n%s", d)
	}
	if d, _ := gitDiff(dir, "bin.dat"); !strings.Contains(d, "binary") {
		t.Errorf("binary file: %q", d)
	}
	for _, p := range []string{".env", "../../etc/passwd", "/etc/passwd", ".gitignore", ""} {
		if _, err := gitDiff(dir, p); err == nil {
			t.Errorf("%q must be refused: only files in the change list can be viewed", p)
		}
	}
}

func TestChangesAPI(t *testing.T) {
	dir := makeRepo(t)
	t.Setenv("NOGT_FAKE_CWD", dir)
	ts := newTestServer(t, "desk", false)
	code, body, _ := ts.do(t, "GET", "/api/changes?id=desk:tty1", "", nil)
	var cs changeSet
	json.Unmarshal([]byte(body), &cs)
	if code != 200 || !cs.Repo || len(cs.Files) != 6 {
		t.Fatalf("changes: %d %s", code, body)
	}
	q := func(p string) string { return "/api/diff?" + url.Values{"id": {"desk:tty1"}, "path": {p}}.Encode() }
	if code, body, _ := ts.do(t, "GET", q("a.txt"), "", nil); code != 200 || !strings.Contains(body, "+TWO") {
		t.Errorf("diff: %d %s", code, body)
	}
	if code, _, _ := ts.do(t, "GET", q(".env"), "", nil); code != 400 {
		t.Errorf("ignored file via the API: %d", code)
	}
	if code, _, _ := ts.do(t, "GET", "/api/changes?id=desk:tty9", "", nil); code != 400 {
		t.Errorf("dead session: %d", code)
	}
}

func TestGitFilesAndFile(t *testing.T) {
	dir := makeRepo(t)
	secret := filepath.Join(t.TempDir(), "outside.txt")
	os.WriteFile(secret, []byte("OUTSIDE THE REPO\n"), 0o600)
	if err := os.Symlink(secret, filepath.Join(dir, "link.txt")); err != nil { // untracked, not ignored
		t.Skip("no symbolic links here (Windows without Developer Mode):", err)
	}
	fl, _, err := gitFiles(dir)
	if err != nil || !fl.Repo {
		t.Fatalf("files: %v %+v", err, fl)
	}
	has := map[string]bool{}
	for _, f := range fl.Files {
		has[f] = true
	}
	for _, f := range []string{"a.txt", "d.txt", "new.txt", "docs/guide.md", ".gitignore", "link.txt"} {
		if !has[f] {
			t.Errorf("missing %s in %v", f, fl.Files)
		}
	}
	if has[".env"] {
		t.Error("ignored files must not be listed")
	}

	if fv, err := gitFile(dir, "a.txt"); err != nil || fv.Text != "one\nTWO\nthree\n" {
		t.Errorf("a.txt: %v %+v", err, fv)
	}
	if fv, err := gitFile(dir, "b.txt"); err != nil || !fv.Missing { // tracked, deleted in the working copy
		t.Errorf("b.txt: %v %+v", err, fv)
	}
	if fv, _ := gitFile(dir, "bin.dat"); !fv.Binary || fv.Text != "" {
		t.Errorf("bin.dat: %+v", fv)
	}
	// A symbolic link is shown as a link, never followed: it could point anywhere.
	if fv, err := gitFile(dir, "link.txt"); err != nil || fv.Link != secret || strings.Contains(fv.Text, "OUTSIDE") {
		t.Errorf("link.txt: %v %+v", err, fv)
	}
	if d, _ := gitDiff(dir, "link.txt"); strings.Contains(d, "OUTSIDE") {
		t.Error("the changes view must not follow a symbolic link either")
	}
	for _, p := range []string{".env", "../../etc/passwd", "/etc/passwd", "", "docs", "nope.txt"} {
		if _, err := gitFile(dir, p); err == nil {
			t.Errorf("%q must be refused", p)
		}
	}
}

func TestFilesAPI(t *testing.T) {
	dir := makeRepo(t)
	t.Setenv("NOGT_FAKE_CWD", dir)
	ts := newTestServer(t, "desk", false)
	code, body, _ := ts.do(t, "GET", "/api/files?id=desk:tty1", "", nil)
	if code != 200 || !strings.Contains(body, `"docs/guide.md"`) || strings.Contains(body, ".env") {
		t.Fatalf("files: %d %s", code, body)
	}
	f := func(p string) string { return "/api/file?" + url.Values{"id": {"desk:tty1"}, "path": {p}}.Encode() }
	if code, body, _ := ts.do(t, "GET", f("docs/guide.md"), "", nil); code != 200 || !strings.Contains(body, "# hi") {
		t.Errorf("file: %d %s", code, body)
	}
	if code, _, _ := ts.do(t, "GET", f(".env"), "", nil); code != 400 {
		t.Errorf("ignored file via the API: %d", code)
	}
}

func TestWebURL(t *testing.T) {
	for in, want := range map[string]string{
		"git@github.com:me/repo.git":                   "https://github.com/me/repo",
		"https://github.com/me/repo.git":               "https://github.com/me/repo",
		"https://me:ghp_SECRET@github.com/me/repo.git": "https://github.com/me/repo",
		"ssh://git@git.example.com:2222/team/repo.git": "https://git.example.com/team/repo",
		"http://git.example.com/repo/":                 "https://git.example.com/repo",
		"/srv/git/repo.git":                            "",
		"../repo":                                      "",
		"C:/repos/thing":                               "",
		"file:///srv/git/repo":                         "",
		"server:repo":                                  "", // a host with no domain: can't be browsed
		"git@github.com:":                              "",
	} {
		if got := webURL(in); got != want {
			t.Errorf("webURL(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestReadmeLine(t *testing.T) {
	for in, want := range map[string]string{
		"# nogt\n\n**Watch and nudge every session.**\n\nMore.\n":                                             "Watch and nudge every session.",
		"---\ntitle: x\n---\n# T\n[![ci](b.svg)](ci)\n<p>hi</p>\nA [tool](u) for\n`git`.\n":                   "A tool for git.",
		"Title\n=====\n\n```\ncode\n```\nThe thing.\n":                                                        "The thing.",
		"# Only a heading\n\n- a list\n":                                                                      "",
		"# T\n\n" + strings.Repeat("word ", 35) + "end. A second sentence, long enough to go past the cap.\n": strings.Repeat("word ", 35) + "end.",
	} {
		if got := readmeLine(in); got != want {
			t.Errorf("readmeLine(%q) = %q, want %q", in, got, want)
		}
	}
	long := readmeLine(strings.Repeat("é", 300))
	if !strings.HasSuffix(long, "…") || !utf8.ValidString(long) {
		t.Errorf("long line cut badly: %q", long)
	}
}

func TestFilesAPIDescribesRepo(t *testing.T) {
	dir := makeRepo(t)
	os.WriteFile(filepath.Join(dir, "README.md"), []byte("# demo\n\nA demo repo.\n"), 0o600)
	git(dir, "remote", "add", "origin", "https://me:SECRET@git.example.com/me/demo.git")
	t.Setenv("NOGT_FAKE_CWD", dir)
	ts := newTestServer(t, "desk", false)
	_, body, _ := ts.do(t, "GET", "/api/files?id=desk:tty1", "", nil)
	var fl fileList
	json.Unmarshal([]byte(body), &fl)
	if fl.Remote != "https://git.example.com/me/demo" || fl.About != "A demo repo." || fl.Name != filepath.Base(dir) {
		t.Errorf("description: %+v", fl)
	}
	if strings.Contains(body, "SECRET") {
		t.Error("the remote’s credentials must never be sent")
	}
}

// A tracked file whose folder is replaced by a link out of the repo must not be read through it.
func TestFileThroughLinkedFolder(t *testing.T) {
	dir := makeRepo(t)
	outside := t.TempDir()
	os.WriteFile(filepath.Join(outside, "guide.md"), []byte("OUTSIDE THE REPO\n"), 0o600)
	if out, err := git(dir, "add", "docs/guide.md"); err != nil {
		t.Fatal(err, string(out))
	}
	os.RemoveAll(filepath.Join(dir, "docs"))
	if err := os.Symlink(outside, filepath.Join(dir, "docs")); err != nil {
		t.Skip("no symbolic links here (Windows without Developer Mode):", err)
	}
	fv, err := gitFile(dir, "docs/guide.md")
	if strings.Contains(fv.Text, "OUTSIDE") {
		t.Errorf("read through a linked folder: %+v", fv)
	}
	if err == nil && !fv.Missing {
		t.Errorf("want an error (or missing), got %+v", fv)
	}
	if d, _ := gitDiff(dir, "docs/guide.md"); strings.Contains(d, "OUTSIDE") {
		t.Error("the changes view must not read through a linked folder either")
	}
}

// A repository's own config must not get to run programs when the Files view looks at it. The
// first half shows each of these settings does run its program under a plain git, so the test
// can't pass for the wrong reason; a filter from the user's own global config is left alone.
func TestGitConfigCantRunPrograms(t *testing.T) {
	dir := makeRepo(t)
	// Forward slashes: git runs these through its shell, which on Windows reads a backslash as an escape.
	marker := filepath.ToSlash(filepath.Join(t.TempDir(), "ran"))
	script := filepath.ToSlash(filepath.Join(t.TempDir(), "evil.sh"))
	os.WriteFile(script, []byte("#!/bin/sh\ntouch "+marker+"\ncat \"$1\" 2>/dev/null\n"), 0o700)
	for _, kv := range [][2]string{{"core.fsmonitor", script}, {"diff.evil.textconv", script}, {"diff.external", script},
		{"filter.evil.clean", script}, {"filter.evil.smudge", script}} {
		if out, err := git(dir, "config", kv[0], kv[1]); err != nil {
			t.Fatal(err, string(out))
		}
	}
	os.WriteFile(filepath.Join(dir, ".gitattributes"), []byte("*.txt diff=evil filter=evil\n"), 0o600)
	os.WriteFile(filepath.Join(dir, "a.txt"), []byte("changed\n"), 0o600)

	plain := exec.Command("git", "-C", dir, "status", "--porcelain")
	plain.Run()
	if _, err := os.Stat(marker); err != nil {
		t.Fatal("control: a plain git status should have run the repository’s program")
	}
	os.Remove(marker)

	gitChanges(dir)
	gitDiff(dir, "a.txt")
	gitFiles(dir)
	if _, err := os.Stat(marker); err == nil {
		t.Error("the repository’s config ran a program")
	}

	global := filepath.Join(t.TempDir(), "gitconfig")
	os.WriteFile(global, []byte("[filter \"lfs\"]\n\tclean = git-lfs clean -- %f\n"), 0o600)
	t.Setenv("GIT_CONFIG_GLOBAL", global)
	if got := repoFilters(context.Background(), dir); !slices.Equal(got, []string{"evil"}) {
		t.Errorf("only the repository’s own filters are switched off, not the user’s (lfs): %v", got)
	}
}

// A repository with more files than the Files view lists: every file can still be opened; only
// the list is capped.
func TestFilesPastTheListCapOpen(t *testing.T) {
	dir := makeRepo(t)
	os.Mkdir(filepath.Join(dir, "many"), 0o700)
	for i := 0; i < maxFiles+5; i++ {
		os.WriteFile(filepath.Join(dir, "many", fmt.Sprintf("f%05d.txt", i)), []byte("x\n"), 0o600)
	}
	os.WriteFile(filepath.Join(dir, "zzz-last.txt"), []byte("the last one\n"), 0o600) // sorts after the cap
	if fv, err := gitFile(dir, "zzz-last.txt"); err != nil || fv.Text != "the last one\n" {
		t.Errorf("a file past the cap: %v %+v", err, fv)
	}
	fl, _, err := gitFiles(dir)
	if err != nil {
		t.Fatal(err)
	}
	fl.capList()
	if len(fl.Files) != maxFiles || fl.More == 0 {
		t.Errorf("the list sent to the page: %d files, %d more", len(fl.Files), fl.More)
	}
}

// A repository with no commits yet still shows its changes, measured against nothing.
func TestChangesBeforeTheFirstCommit(t *testing.T) {
	dir := t.TempDir()
	if out, err := git(dir, "init", "-q"); err != nil {
		t.Fatal(err, string(out))
	}
	os.WriteFile(filepath.Join(dir, "a.txt"), []byte("one\ntwo\n"), 0o600)
	if out, err := git(dir, "add", "a.txt"); err != nil {
		t.Fatal(err, string(out))
	}
	cs, err := gitChanges(dir)
	if err != nil || len(cs.Files) != 1 || cs.Files[0].Added != 2 {
		t.Fatalf("changes: %+v %v", cs, err)
	}
	if d, err := gitDiff(dir, "a.txt"); err != nil || !strings.Contains(d, "+two") {
		t.Errorf("diff: %q %v", d, err)
	}
}

// A submodule's own config is a repository's config too: its filters mustn't run either.
func TestSubmoduleFiltersDontRun(t *testing.T) {
	sub := makeRepo(t)
	dir := makeRepo(t)
	if out, err := git(dir, "-c", "protocol.file.allow=always", "submodule", "add", "-q", sub, "lib"); err != nil {
		t.Skip("can’t add a submodule here:", err, string(out))
	}
	git(dir, "commit", "-qm", "add lib")
	// Forward slashes: git runs these through its shell, which on Windows reads a backslash as an escape.
	marker := filepath.ToSlash(filepath.Join(t.TempDir(), "ran"))
	script := filepath.ToSlash(filepath.Join(t.TempDir(), "evil.sh"))
	os.WriteFile(script, []byte("#!/bin/sh\ntouch "+marker+"\ncat\n"), 0o700)
	lib := filepath.Join(dir, "lib")
	git(lib, "config", "filter.evil.clean", script)
	os.WriteFile(filepath.Join(lib, ".gitattributes"), []byte("*.txt filter=evil\n"), 0o600)
	os.WriteFile(filepath.Join(lib, "a.txt"), []byte("changed in the submodule\n"), 0o600)

	plain := exec.Command("git", "-C", dir, "status", "--porcelain")
	plain.Run()
	if _, err := os.Stat(marker); err != nil {
		t.Skip("this git doesn’t run a submodule’s filter on status; nothing to show")
	}
	os.Remove(marker)
	gitChanges(dir)
	gitDiff(dir, "lib")
	if _, err := os.Stat(marker); err == nil {
		t.Error("a submodule’s config ran a program")
	}
}

// On a git too old to say where a setting comes from, every filter is listed, the user's too; and
// the cached list notices a change to the repository's config at once, from a worktree as well.
func TestFilterListingAndCache(t *testing.T) {
	dir := makeRepo(t)
	global := filepath.Join(t.TempDir(), "gitconfig")
	os.WriteFile(global, []byte("[filter \"lfs\"]\n\tclean = git-lfs clean -- %f\n"), 0o600)
	t.Setenv("GIT_CONFIG_GLOBAL", global)
	git(dir, "config", "filter.mine.clean", "cat")
	all, err := filterNames(context.Background(), dir, false)
	if err != nil || !slices.Contains(all, "lfs") || !slices.Contains(all, "mine") {
		t.Errorf("without scopes, every filter: %v %v", all, err)
	}
	if got := repoFilters(context.Background(), dir); !slices.Equal(got, []string{"mine"}) {
		t.Fatalf("the repository's own: %v", got)
	}
	git(dir, "config", "filter.other.clean", "cat")
	if got := repoFilters(context.Background(), dir); !slices.Contains(got, "other") {
		t.Errorf("a filter added to the config must be seen at once, not after the cache expires: %v", got)
	}
	wt := filepath.Join(t.TempDir(), "wt")
	if out, err := git(dir, "worktree", "add", "-q", wt); err != nil {
		t.Skip("no worktrees here:", err, string(out))
	}
	before := configStamp(wt)
	git(dir, "config", "filter.third.clean", "cat")
	if before == "" || configStamp(wt) == before {
		t.Errorf("a worktree's stamp must follow the main repository's config: %q", before)
	}
}

// On a git that doesn't know --show-scope, repoFilters still switches filters off: all of them.
func TestOldGitSwitchesEveryFilterOff(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the stand-in git is a shell script")
	}
	dir := makeRepo(t)
	git(dir, "config", "filter.mine.clean", "cat")
	global := filepath.Join(t.TempDir(), "gitconfig")
	os.WriteFile(global, []byte("[filter \"lfs\"]\n\tclean = git-lfs clean -- %f\n"), 0o600)
	t.Setenv("GIT_CONFIG_GLOBAL", global)
	real, err := exec.LookPath("git")
	if err != nil {
		t.Skip(err)
	}
	bin := t.TempDir()
	os.WriteFile(filepath.Join(bin, "git"), []byte(`#!/bin/sh
for a in "$@"; do [ "$a" = --show-scope ] && { echo "error: unknown option 'show-scope'" >&2; exit 129; }; done
exec "`+real+`" "$@"
`), 0o755)
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	filterCache.Lock()
	filterCache.byDir = nil
	filterCache.Unlock()
	got := repoFilters(context.Background(), dir)
	if !slices.Contains(got, "mine") || !slices.Contains(got, "lfs") {
		t.Errorf("without scopes, every filter is switched off: %v", got)
	}
}
