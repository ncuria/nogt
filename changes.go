package main

// The Files view: a session's git repo, read-only. What has changed (vs HEAD, including untracked
// files) and the diff of a changed file; the list of every file; and one file's contents. Only
// paths git itself lists are served: nothing outside the repo, nothing git ignores (.env and the
// like), no arbitrary paths, and symbolic links are shown as links, never followed. Output is capped.

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

const (
	maxDiffBytes = 400 << 10
	maxNewFile   = 256 << 10
	maxChanges   = 500
	maxFiles     = 5000
	maxFileBytes = 512 << 10
)

type change struct {
	Path    string `json:"path"`
	Status  string `json:"status"` // modified, added, deleted, renamed, copied, new (untracked)
	From    string `json:"from,omitempty"`
	Added   int    `json:"added"`
	Deleted int    `json:"deleted"`
	Binary  bool   `json:"binary,omitempty"`
}

type changeSet struct {
	Repo    bool     `json:"repo"`
	Root    string   `json:"root,omitempty"`
	Branch  string   `json:"branch,omitempty"`
	Files   []change `json:"files"`
	Message string   `json:"message,omitempty"`
	More    int      `json:"more,omitempty"` // changes beyond maxChanges, not listed
}

func git(dir string, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	// A repository's own config can make git run programs: core.fsmonitor on status, textconv and
	// external diff drivers on diff, clean filters on both. These views only read, so those are
	// switched off here. Filters are switched off only where the repository itself (or a file it
	// includes) defines them: one in your own global config, such as Git LFS, is yours and stays.
	// GIT_OPTIONAL_LOCKS=0 keeps status from rewriting the index while Claude works in the repo.
	// A submodule is a repository with config of its own: git doesn't look inside submodules'
	// working trees here (diff.ignoreSubmodules=dirty, submodule.recurse=false), so nothing of
	// theirs runs; a submodule moved to another commit still shows as changed.
	safe := []string{"-C", dir, "-c", "core.quotepath=off", "-c", "core.fsmonitor=false", "-c", "diff.external=",
		"-c", "diff.ignoreSubmodules=dirty", "-c", "submodule.recurse=false"}
	for _, f := range repoFilters(ctx, dir) {
		safe = append(safe, "-c", "filter."+f+".clean=", "-c", "filter."+f+".smudge=",
			"-c", "filter."+f+".process=", "-c", "filter."+f+".required=false")
	}
	cmd := exec.CommandContext(ctx, "git", append(safe, args...)...)
	cmd.Env = gitEnv()
	hideWindow(cmd)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = err.Error()
		}
		return out, errors.New(msg)
	}
	return out, nil
}

// gitEnv: this process's environment for git, without anything that would point it at another
// repository than the session's own (GIT_DIR and its kind, inherited from wherever nogt started),
// and with GIT_OPTIONAL_LOCKS=0 so status never rewrites the index while Claude works there.
func gitEnv() []string {
	env := []string{"GIT_OPTIONAL_LOCKS=0"}
	for _, kv := range os.Environ() {
		switch k, _, _ := strings.Cut(kv, "="); k {
		case "GIT_DIR", "GIT_WORK_TREE", "GIT_INDEX_FILE", "GIT_OBJECT_DIRECTORY", "GIT_ALTERNATE_OBJECT_DIRECTORIES",
			"GIT_COMMON_DIR", "GIT_NAMESPACE", "GIT_OPTIONAL_LOCKS":
		default:
			env = append(env, kv)
		}
	}
	return env
}

// haveGit: whether git can be run here. On a Mac without the developer tools, /usr/bin/git only
// offers to install them (a dialog, each time it runs), so there it counts as missing.
var haveGit = sync.OnceValue(func() bool {
	p, err := exec.LookPath("git")
	if err != nil {
		return false
	}
	if runtime.GOOS == "darwin" && p == "/usr/bin/git" {
		return exec.Command("xcode-select", "-p").Run() == nil
	}
	return true
})

// repoFilters: the filter drivers the repository's own config defines (reading config runs
// nothing). Kept for a few seconds per repository, since every git call here needs it. On a git
// too old to say where a setting comes from (before 2.26), every filter counts as the
// repository's: switching off one of yours too is the safe way to be wrong.
func repoFilters(ctx context.Context, dir string) []string {
	stamp := configStamp(dir)
	filterCache.Lock()
	c, ok := filterCache.byDir[dir]
	filterCache.Unlock()
	if ok && c.stamp == stamp && time.Since(c.at) < 10*time.Second {
		return c.names
	}
	names, err := filterNames(ctx, dir, true)
	if err != nil {
		names, _ = filterNames(ctx, dir, false) // nothing listed either way: nothing to switch off
	}
	filterCache.Lock()
	if filterCache.byDir == nil || len(filterCache.byDir) > 200 {
		filterCache.byDir = map[string]filterHit{}
	}
	filterCache.byDir[dir] = filterHit{time.Now(), stamp, names}
	filterCache.Unlock()
	return names
}

type filterHit struct {
	at    time.Time
	stamp string // the repository's config file as it was: a change to it is seen at once
	names []string
}

// configStamp: the size and time of dir's git config, when dir is a repository's top. In a
// worktree or a submodule, .git is a file naming the real git folder; a worktree's config is the
// main repository's (commondir), and its own config.worktree counts too. (Files that config
// includes aren't followed: a change there is seen within the cache's 10 s.)
func configStamp(dir string) string {
	gitDir := filepath.Join(dir, ".git")
	if b, err := os.ReadFile(gitDir); err == nil { // a file: "gitdir: <path>"
		p := strings.TrimSpace(strings.TrimPrefix(string(b), "gitdir:"))
		if !filepath.IsAbs(p) {
			p = filepath.Join(dir, p)
		}
		gitDir = p
	}
	files := []string{filepath.Join(gitDir, "config"), filepath.Join(gitDir, "config.worktree")}
	if b, err := os.ReadFile(filepath.Join(gitDir, "commondir")); err == nil {
		c := strings.TrimSpace(string(b))
		if !filepath.IsAbs(c) {
			c = filepath.Join(gitDir, c)
		}
		files = append(files, filepath.Join(c, "config"))
	}
	var stamp strings.Builder
	for _, f := range files {
		if st, err := os.Stat(f); err == nil {
			fmt.Fprint(&stamp, st.Size(), st.ModTime().UnixNano(), ";")
		}
	}
	return stamp.String()
}

var filterCache struct {
	sync.Mutex
	byDir map[string]filterHit
}

// filterNames lists filter drivers in dir's config: with scopes, only those not from the user's
// global or system config. "No such setting" is an empty list, not an error.
func filterNames(ctx context.Context, dir string, scoped bool) ([]string, error) {
	args := []string{"-C", dir, "config", "--get-regexp", `^filter\.`}
	if scoped {
		args = []string{"-C", dir, "config", "--show-scope", "--get-regexp", `^filter\.`}
	}
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Env = gitEnv()
	hideWindow(cmd)
	out, err := cmd.Output()
	var exit *exec.ExitError
	if errors.As(err, &exit) && exit.ExitCode() == 1 { // git config's "nothing matched"
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var names []string
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		if scoped {
			scope, rest, ok := strings.Cut(line, "\t")
			if !ok || scope == "global" || scope == "system" {
				continue
			}
			line = rest
		}
		key, _, _ := strings.Cut(line, " ")
		key = strings.TrimPrefix(key, "filter.")
		if i := strings.LastIndexByte(key, '.'); i > 0 && !slices.Contains(names, key[:i]) {
			names = append(names, key[:i])
		}
	}
	return names, nil
}

// diffBase: what changes are measured against. Normally HEAD; in a repository with no commits yet,
// the empty tree (whose id depends on the repository's hash, SHA-1 or SHA-256), so everything
// staged shows as added rather than as an error.
func diffBase(root string) string {
	if _, err := git(root, "rev-parse", "--verify", "-q", "HEAD^{commit}"); err == nil {
		return "HEAD"
	}
	if f, _ := git(root, "rev-parse", "--show-object-format"); strings.TrimSpace(string(f)) == "sha256" {
		return "6ef19b41225c5369f1c104d45d8d85efa9b057b53b14b4b9b939dd74decc5321"
	}
	return "4b825dc642cb6eb9a060e54bf8d69288fbee4904"
}

// gitChanges lists what changed in the repo containing dir.
func gitChanges(dir string) (changeSet, error) {
	if !haveGit() {
		return changeSet{Message: "git isn’t installed on this machine"}, nil
	}
	top, err := git(dir, "rev-parse", "--show-toplevel")
	if err != nil {
		return changeSet{Message: "not a git repository"}, nil
	}
	root := strings.TrimSpace(string(top))
	cs := changeSet{Repo: true, Root: root, Files: []change{}}
	if b, err := git(root, "branch", "--show-current"); err == nil {
		cs.Branch = strings.TrimSpace(string(b))
	}
	byPath := map[string]*change{}
	order := []string{}
	add := func(c change) *change {
		if p, ok := byPath[c.Path]; ok {
			return p
		}
		cc := c
		byPath[c.Path] = &cc
		order = append(order, c.Path)
		return &cc
	}

	// Status: porcelain v1, NUL-separated (renames are "R  new\0old\0").
	st, err := git(root, "status", "--ignore-submodules=dirty", "--porcelain=v1", "-z", "--untracked-files=all")
	if err != nil {
		return cs, err
	}
	parts := strings.Split(string(st), "\x00")
	for i := 0; i < len(parts); i++ {
		e := parts[i]
		if len(e) < 4 {
			continue
		}
		xy, path := e[:2], e[3:]
		c := change{Path: path}
		switch {
		case xy == "??":
			c.Status = "new"
		case strings.ContainsRune(xy, 'R') || strings.ContainsRune(xy, 'C'): // both are "new\0old\0"
			c.Status = "renamed"
			if strings.ContainsRune(xy, 'C') {
				c.Status = "copied"
			}
			if i+1 < len(parts) {
				c.From = parts[i+1]
				i++
			}
		case strings.ContainsRune(xy, 'D'):
			c.Status = "deleted"
		case strings.ContainsRune(xy, 'A'):
			c.Status = "added"
		default:
			c.Status = "modified"
		}
		add(c)
	}

	// Line counts vs HEAD (tracked files; works for staged and unstaged alike).
	if ns, err := git(root, "diff", diffBase(root), "--numstat", "-z", "-M", "--no-textconv", "--no-ext-diff"); err == nil {
		fields := strings.Split(string(ns), "\x00")
		for i := 0; i < len(fields); i++ {
			f := strings.SplitN(fields[i], "\t", 3)
			if len(f) < 3 {
				continue
			}
			path := f[2]
			if path == "" && i+2 < len(fields) { // rename: "a\td\t\0old\0new"
				path = fields[i+2]
				i += 2
			}
			c, ok := byPath[path]
			if !ok {
				continue
			}
			if f[0] == "-" {
				c.Binary = true
				continue
			}
			c.Added, _ = strconv.Atoi(f[0])
			c.Deleted, _ = strconv.Atoi(f[1])
		}
	}
	// New (untracked) files: their lines all count as added.
	for i, p := range order {
		if i == maxChanges {
			break
		}
		c := byPath[p]
		if c.Status != "new" {
			continue
		}
		b, err := readCapped(root, p, maxNewFile)
		switch {
		case err != nil:
		case bytes.IndexByte(b, 0) >= 0:
			c.Binary = true
		default:
			c.Added = bytes.Count(b, []byte("\n"))
			if len(b) > 0 && b[len(b)-1] != '\n' {
				c.Added++
			}
		}
	}
	for i, p := range order {
		if i == maxChanges {
			cs.More = len(order) - maxChanges
			break
		}
		cs.Files = append(cs.Files, *byPath[p])
	}
	if len(cs.Files) == 0 {
		cs.Message = "no changes since the last commit"
	}
	return cs, nil
}

// readCapped reads up to n+1 bytes of a regular file in the repo at root (rel is a path git
// listed). It never follows a symbolic link out of the repo, whether the link is the file itself
// or a folder on the way (os.Root refuses to leave root), and a file swapped for a link between the
// check and the read is refused too (the opened file must be the one that was checked).
func readCapped(root, rel string, n int64) ([]byte, error) {
	r, err := os.OpenRoot(root)
	if err != nil {
		return nil, err
	}
	defer r.Close()
	name := filepath.FromSlash(rel)
	st, err := r.Lstat(name)
	switch {
	case err != nil:
		return nil, err
	case st.Mode()&os.ModeSymlink != 0:
		return nil, errors.New("a symbolic link (not followed)")
	case !st.Mode().IsRegular():
		return nil, errors.New("not a regular file")
	}
	f, err := r.Open(name)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	if now, err := f.Stat(); err != nil || !os.SameFile(st, now) {
		return nil, errors.New("the file changed while it was being read")
	}
	return io.ReadAll(io.LimitReader(f, n+1))
}

// gitDiff returns the diff of one file, only if it's in the current change list.
func gitDiff(dir, path string) (string, error) {
	cs, err := gitChanges(dir)
	if err != nil {
		return "", err
	}
	if !cs.Repo {
		return "", badRequest{cs.Message}
	}
	var c *change
	for i := range cs.Files {
		if cs.Files[i].Path == path {
			c = &cs.Files[i]
		}
	}
	if c == nil {
		return "", badRequest{"not in this session’s changes: " + path}
	}
	if c.Binary {
		return "(binary file: " + c.Status + ")", nil
	}
	if c.Status == "new" {
		b, err := readCapped(cs.Root, path, maxNewFile)
		if err != nil {
			return "", err
		}
		truncated := len(b) > maxNewFile
		if truncated {
			b = b[:maxNewFile]
		}
		text := strings.TrimSuffix(string(b), "\n")
		lines := strings.Split(text, "\n")
		var out strings.Builder
		fmt.Fprintf(&out, "new file %s\n@@ -0,0 +1,%d @@\n", path, len(lines))
		for _, l := range lines {
			out.WriteString("+" + l + "\n")
		}
		if truncated {
			out.WriteString("… (truncated)\n")
		}
		return out.String(), nil
	}
	args := []string{"diff", diffBase(cs.Root), "--no-color", "--no-ext-diff", "--no-textconv", "-M", "--"}
	if c.From != "" {
		args = append(args, c.From)
	}
	b, err := git(cs.Root, append(args, path)...)
	if err != nil {
		return "", err
	}
	if len(b) > maxDiffBytes {
		return string(b[:maxDiffBytes]) + "\n… (truncated)\n", nil
	}
	return string(b), nil
}

type fileList struct {
	Repo    bool     `json:"repo"`
	Branch  string   `json:"branch,omitempty"`
	Files   []string `json:"files"`
	More    int      `json:"more,omitempty"`
	Message string   `json:"message,omitempty"`
	Name    string   `json:"name,omitempty"`   // the repo folder's name
	Remote  string   `json:"remote,omitempty"` // a web link for the origin remote, when it has one
	About   string   `json:"about,omitempty"`  // the README's opening line

	// With "Show ignored" (filesIgnored): what git ignores under the session's folder, files and
	// whole folders (ending in "/", not looked into: see ignoredDir), and how many more weren't
	// listed. Plain: the folder has no git, so all of it is listed this way.
	Ignored     []string `json:"ignored,omitempty"`
	IgnoredMore int      `json:"ignored_more,omitempty"`
	Plain       bool     `json:"plain,omitempty"`
}

// gitFiles lists every file git tracks or would add (untracked but not ignored), sorted.
func gitFiles(dir string) (fileList, string, error) {
	if !haveGit() {
		return fileList{Message: "git isn’t installed on this machine"}, "", nil
	}
	top, err := git(dir, "rev-parse", "--show-toplevel")
	if err != nil {
		return fileList{Message: "not a git repository"}, "", nil
	}
	root := strings.TrimSpace(string(top))
	fl := fileList{Repo: true, Files: []string{}}
	if b, err := git(root, "branch", "--show-current"); err == nil {
		fl.Branch = strings.TrimSpace(string(b))
	}
	out, err := git(root, "ls-files", "-z", "--cached", "--others", "--exclude-standard")
	if err != nil {
		return fl, root, err
	}
	seen := map[string]bool{}
	for _, p := range strings.Split(string(out), "\x00") {
		if p != "" && !seen[p] {
			seen[p] = true
			fl.Files = append(fl.Files, p)
		}
	}
	sort.Strings(fl.Files)
	return fl, root, nil
}

// capList limits a file list to what the Files view shows (maxFiles), counting the rest. Only the
// list sent to the page is cut: gitFile checks a path against the whole list, so a file past the
// first maxFiles can still be opened.
func (fl *fileList) capList() {
	if len(fl.Files) > maxFiles {
		fl.More = len(fl.Files) - maxFiles
		fl.Files = fl.Files[:maxFiles]
	}
}

type fileView struct {
	Path      string `json:"path"`
	Text      string `json:"text,omitempty"`
	Size      int64  `json:"size"`
	Binary    bool   `json:"binary,omitempty"`
	Link      string `json:"link,omitempty"` // a symbolic link: where it points (not followed)
	Missing   bool   `json:"missing,omitempty"`
	Truncated bool   `json:"truncated,omitempty"`
}

// gitFile returns one file's contents, only if git lists it (see gitFiles).
func gitFile(dir, path string) (fileView, error) {
	fl, root, err := gitFiles(dir)
	if err != nil {
		return fileView{}, err
	}
	if !fl.Repo {
		return fileView{}, badRequest{fl.Message}
	}
	i := sort.SearchStrings(fl.Files, path)
	if path == "" || i == len(fl.Files) || fl.Files[i] != path {
		return fileView{}, badRequest{"not a file in this session’s repository: " + path}
	}
	return viewFile(root, path)
}

// viewFile reads one file under root for the Files view: a symbolic link isn't followed, a
// binary file isn't sent, and a long one is cut at maxFileBytes.
func viewFile(root, path string) (fileView, error) {
	fv := fileView{Path: path}
	r, err := os.OpenRoot(root)
	if err != nil {
		return fv, err
	}
	defer r.Close()
	name := filepath.FromSlash(path)
	st, err := r.Lstat(name)
	switch {
	case os.IsNotExist(err):
		fv.Missing = true // tracked, but deleted in the working copy
		return fv, nil
	case err != nil:
		return fv, err
	case st.Mode()&os.ModeSymlink != 0:
		fv.Link, _ = r.Readlink(name)
		return fv, nil
	}
	fv.Size = st.Size()
	b, err := readCapped(root, path, maxFileBytes)
	if err != nil {
		return fv, err
	}
	if len(b) > maxFileBytes {
		b, fv.Truncated = b[:maxFileBytes], true
	}
	if bytes.IndexByte(b, 0) >= 0 {
		fv.Binary = true
		return fv, nil
	}
	fv.Text = string(b)
	return fv, nil
}

// describeRepo fills in the repo's name, a web link for its remote and a one-line description from
// its README: whatever of those exists. Only for the file list (not every file view).
func describeRepo(fl *fileList, root string) {
	fl.Name = filepath.Base(root)
	if b, err := git(root, "remote", "get-url", "origin"); err == nil {
		fl.Remote = webURL(strings.TrimSpace(string(b)))
	} else if b, err := git(root, "remote"); err == nil {
		if r := strings.Fields(string(b)); len(r) > 0 {
			if b, err := git(root, "remote", "get-url", r[0]); err == nil {
				fl.Remote = webURL(strings.TrimSpace(string(b)))
			}
		}
	}
	for _, f := range fl.Files { // top-level README* files, in sorted order; the first with prose wins
		if strings.Contains(f, "/") || !strings.HasPrefix(strings.ToLower(f), "readme") {
			continue
		}
		if b, err := readCapped(root, f, 16<<10); err == nil {
			if fl.About = readmeLine(string(b)); fl.About != "" {
				return
			}
		}
	}
}

var hostRe = regexp.MustCompile(`^[A-Za-z0-9.-]+$`)

// webURL turns a git remote into a browsable https link, or "" when it can't. Credentials in the
// remote (https://user:token@host/...) are dropped, never shown.
//
//	git@github.com:me/repo.git, ssh://git@host:22/me/repo, https://tok@host/me/repo.git → https://host/me/repo
func webURL(remote string) string {
	var host, path string
	switch {
	case strings.Contains(remote, "://"):
		u, err := url.Parse(remote)
		if err != nil || (u.Scheme != "https" && u.Scheme != "http" && u.Scheme != "ssh" && u.Scheme != "git") {
			return ""
		}
		host, path = u.Hostname(), u.Path
	default: // scp style: [user@]host:path
		i := strings.Index(remote, ":")
		if i <= 0 || strings.Contains(remote[:i], "/") {
			return "" // a local path
		}
		host, path = remote[:i], remote[i+1:]
		if at := strings.LastIndex(host, "@"); at >= 0 {
			host = host[at+1:]
		}
	}
	path = strings.Trim(strings.TrimSuffix(strings.Trim(path, "/"), ".git"), "/")
	if !hostRe.MatchString(host) || !strings.Contains(host, ".") || path == "" {
		return ""
	}
	return (&url.URL{Scheme: "https", Host: host, Path: "/" + path}).String()
}

var (
	mdLink  = regexp.MustCompile(`!?\[([^\]]*)\]\([^)]*\)`)
	mdMarks = regexp.MustCompile("[*_`]+")
	mdTags  = regexp.MustCompile(`<[^>]*>`)
)

// readmeLine: the first paragraph of prose in a README (skipping headings, badges, images, HTML,
// code and front matter), as plain text, cut to about one sentence.
func readmeLine(md string) string {
	var para []string
	fence, front := false, false
	lines := strings.Split(strings.ReplaceAll(md, "\r\n", "\n"), "\n")
	underline := func(t string) bool { return t != "" && strings.Trim(t, "=-") == "" }
	for i, l := range lines {
		t := strings.TrimSpace(l)
		if i+1 < len(lines) && t != "" && underline(strings.TrimSpace(lines[i+1])) {
			t = "#" // a heading underlined with === or ---
		}
		switch {
		case i == 0 && t == "---":
			front = true
			continue
		case front:
			front = t != "---"
			continue
		case strings.HasPrefix(t, "```") || strings.HasPrefix(t, "~~~"):
			fence = !fence
			continue
		case fence:
			continue
		}
		skip := t == "" || strings.HasPrefix(t, "#") || strings.HasPrefix(t, "<") || strings.HasPrefix(t, "![") ||
			strings.HasPrefix(t, "[![") || strings.HasPrefix(t, ">") || strings.HasPrefix(t, "|") ||
			underline(t) || strings.HasPrefix(t, "- ") || strings.HasPrefix(t, "* ")
		if skip {
			if len(para) > 0 {
				break
			}
			continue
		}
		para = append(para, t)
	}
	s := strings.Join(para, " ")
	s = mdLink.ReplaceAllString(s, "$1")
	s = mdTags.ReplaceAllString(s, "")
	s = strings.Join(strings.Fields(mdMarks.ReplaceAllString(s, "")), " ")
	const most = 200
	if len(s) > most {
		if i := strings.Index(s, ". "); i > 0 && i < most {
			return s[:i+1]
		}
		cut := strings.LastIndex(s[:most], " ")
		if cut < most/2 {
			for cut = most; cut > 0 && !utf8.RuneStart(s[cut]); cut-- {
			}
		}
		s = strings.TrimRight(s[:cut], " ,;:") + "…"
	}
	return s
}

// localCwd: the working directory the driver reported for a local session.
func (s *Sessions) localCwd(local string) string {
	s.localMu.Lock()
	defer s.localMu.Unlock()
	return s.cwds[local]
}

// ---- what git ignores ("Show ignored") ----

// What git ignores is listed only on request, and opening one of its files needs a step-up (see
// repo in web.go). Folders it ignores whole come back as one entry each, so a node_modules costs
// one line; opening one reads that folder alone (ignoredDir).

const maxDirEntries = 2000

// ignoredRoot: the folder the Files view starts from (the repository's top, or the session's
// folder when it has no git), and the session's folder within it ("" at the top, else "sub/"),
// which bounds what's listed as ignored.
func ignoredRoot(dir string) (root, prefix string, plain bool, err error) {
	if !haveGit() {
		return dir, "", true, nil
	}
	top, err := git(dir, "rev-parse", "--show-toplevel")
	if err != nil {
		return dir, "", true, nil // no git here: the folder itself, all of it
	}
	pre, err := git(dir, "rev-parse", "--show-prefix")
	if err != nil {
		return "", "", false, err
	}
	return strings.TrimSpace(string(top)), strings.TrimSpace(string(pre)), false, nil
}

// filesIgnored adds what git ignores under the session's folder to fl (or, without git, that
// folder's own entries, all of them listed this way). It returns the root.
func filesIgnored(dir string, fl *fileList) (string, error) {
	root, prefix, plain, err := ignoredRoot(dir)
	if err != nil {
		return "", err
	}
	var list []string
	if plain {
		fl.Plain, fl.Message, fl.Name = true, "", filepath.Base(root)
		list, err = readDirEntries(root, "")
	} else {
		list, err = gitIgnored(root, prefix)
	}
	if err != nil {
		return root, err
	}
	if len(list) > maxFiles {
		fl.IgnoredMore, list = len(list)-maxFiles, list[:maxFiles]
	}
	fl.Ignored = list
	return root, nil
}

// gitIgnored: what git ignores under prefix, from root: files, and folders ignored whole (with a
// trailing "/"), sorted.
func gitIgnored(root, prefix string) ([]string, error) {
	spec := prefix
	if spec == "" {
		spec = "."
	}
	out, err := git(root, "ls-files", "-z", "--others", "--ignored", "--exclude-standard", "--directory", "--", spec)
	if err != nil {
		return nil, err
	}
	list := []string{}
	for _, p := range strings.Split(string(out), "\x00") {
		if p != "" {
			list = append(list, p)
		}
	}
	sort.Strings(list)
	return list, nil
}

// readDirEntries lists one folder (dir: "" or "a/b/") under root: paths from root, folders with
// a trailing "/", sorted; at most maxDirEntries+1, so the caller can tell there were more.
func readDirEntries(root, dir string) ([]string, error) {
	r, err := os.OpenRoot(root)
	if err != nil {
		return nil, err
	}
	defer r.Close()
	name := "."
	if dir != "" {
		name = filepath.FromSlash(strings.TrimSuffix(dir, "/"))
	}
	f, err := r.Open(name)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	ents, err := f.ReadDir(maxDirEntries + 1)
	if err != nil && !errors.Is(err, io.EOF) {
		return nil, err
	}
	list := make([]string, 0, len(ents))
	for _, e := range ents {
		if e.Name() == ".git" && dir == "" {
			continue
		}
		p := dir + e.Name()
		if e.IsDir() { // a link to a folder isn't one here: it's shown, not followed
			p += "/"
		}
		list = append(list, p)
	}
	sort.Strings(list)
	return list, nil
}

// cleanRel: a path from the root as the page sends it, if it stays inside: no "..", not absolute.
func cleanRel(p string) (string, bool) {
	dirSlash := strings.HasSuffix(p, "/")
	q := strings.TrimSuffix(p, "/")
	if q == "" || !filepath.IsLocal(filepath.FromSlash(q)) || path.Clean(q) != q || strings.Contains(q, "\\") {
		return "", false
	}
	if dirSlash {
		q += "/"
	}
	return q, true
}

// ignoredAllowed: p is something "Show ignored" lists, or lies in a folder it lists (its root and
// whether that's a folder without git, where everything is). Checked against a fresh list, so
// nothing the page sends widens it.
func ignoredAllowed(dir, p string) (root string, err error) {
	q, ok := cleanRel(p)
	if !ok || q != p {
		return "", badRequest{"not a path in this session’s folder: " + p}
	}
	root, prefix, plain, err := ignoredRoot(dir)
	if err != nil {
		return "", err
	}
	if plain {
		return root, nil
	}
	list, err := gitIgnored(root, prefix)
	if err != nil {
		return "", err
	}
	for _, e := range list {
		if p == e || (strings.HasSuffix(e, "/") && strings.HasPrefix(p, e)) {
			return root, nil
		}
	}
	return "", badRequest{"not something git ignores in this session’s folder: " + p}
}

type dirList struct {
	Path    string   `json:"path"`
	Entries []string `json:"entries"`
	More    bool     `json:"more,omitempty"` // more than maxDirEntries: the rest aren't listed
}

// ignoredDir lists one folder that "Show ignored" reaches (dir ends in "/").
func ignoredDir(cwd, dir string) (dirList, error) {
	if !strings.HasSuffix(dir, "/") {
		return dirList{}, badRequest{"not a folder: " + dir}
	}
	root, err := ignoredAllowed(cwd, dir)
	if err != nil {
		return dirList{}, err
	}
	list, err := readDirEntries(root, dir)
	if err != nil {
		return dirList{}, err
	}
	dl := dirList{Path: dir, Entries: list}
	if len(list) > maxDirEntries {
		dl.Entries, dl.More = list[:maxDirEntries], true
	}
	return dl, nil
}

// ignoredFile: one file that "Show ignored" reaches, read as Files reads any file.
func ignoredFile(cwd, p string) (fileView, error) {
	if strings.HasSuffix(p, "/") {
		return fileView{}, badRequest{"a folder, not a file: " + p}
	}
	root, err := ignoredAllowed(cwd, p)
	if err != nil {
		return fileView{}, err
	}
	return viewFile(root, p)
}
