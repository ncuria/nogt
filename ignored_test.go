package main

// "Show ignored" in Files: what git ignores, listed on request, opened only after a step-up.

import (
	"context"
	"encoding/json"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ncuria/nogt/internal/fleet"
)

// ignoredRepo: makeRepo, plus what Claude might leave that git ignores: a dependency folder, notes,
// and a draft in a subfolder.
func ignoredRepo(t *testing.T) string {
	t.Helper()
	dir := makeRepo(t)
	for name, body := range map[string]string{
		".gitignore":                ".env\nnode_modules/\nnotes.md\ndraft.md\n",
		"node_modules/a.js":         "a\n",
		"node_modules/pkg/index.js": "module.exports = 1\n",
		"notes.md":                  "# Plan\n",
		"docs/draft.md":             "draft\n",
	} {
		os.MkdirAll(filepath.Dir(filepath.Join(dir, name)), 0o700)
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func filesOf(t *testing.T, body string) fileList {
	t.Helper()
	var fl fileList
	if err := json.Unmarshal([]byte(body), &fl); err != nil {
		t.Fatalf("%v: %s", err, body)
	}
	return fl
}

func TestShowIgnored(t *testing.T) {
	dir := ignoredRepo(t)
	t.Setenv("NOGT_FAKE_CWD", dir)
	ts := newTestServer(t, "desk", false)
	get := func(path string, v url.Values, hdr map[string]string) (int, string) {
		v.Set("id", "desk:tty1")
		code, body, _ := ts.do(t, "GET", path+"?"+v.Encode(), "", hdr)
		return code, body
	}

	// Off by default: nothing ignored is listed.
	_, body := get("/api/files", url.Values{}, nil)
	if fl := filesOf(t, body); fl.Ignored != nil || strings.Contains(body, "node_modules") {
		t.Errorf("without ignored=1, nothing ignored is listed: %s", body)
	}
	// On: ignored files, and ignored folders as one entry each, not looked into.
	_, body = get("/api/files", url.Values{"ignored": {"1"}}, nil)
	fl := filesOf(t, body)
	for _, want := range []string{".env", "node_modules/", "notes.md", "docs/draft.md"} {
		if !slices.Contains(fl.Ignored, want) {
			t.Errorf("ignored list is missing %s: %v", want, fl.Ignored)
		}
	}
	if slices.Contains(fl.Ignored, "node_modules/a.js") || slices.Contains(fl.Ignored, "a.txt") {
		t.Errorf("an ignored folder isn't looked into, and tracked files aren't ignored: %v", fl.Ignored)
	}

	// An ignored folder is read when it's opened, that folder alone.
	code, body := get("/api/dir", url.Values{"ignored": {"1"}, "path": {"node_modules/"}}, nil)
	var dl dirList
	json.Unmarshal([]byte(body), &dl)
	if code != 200 || !slices.Equal(dl.Entries, []string{"node_modules/a.js", "node_modules/pkg/"}) {
		t.Errorf("node_modules/: %d %s", code, body)
	}
	if code, body := get("/api/dir", url.Values{"ignored": {"1"}, "path": {"node_modules/pkg/"}}, nil); code != 200 || !strings.Contains(body, "index.js") {
		t.Errorf("a folder inside an ignored one: %d %s", code, body)
	}
	for _, p := range []string{"docs/", "../", "/etc/", "node_modules/../", "node_modules"} {
		if code, _ := get("/api/dir", url.Values{"ignored": {"1"}, "path": {p}}, nil); code != 400 {
			t.Errorf("folder %q must be refused: %d", p, code)
		}
	}
	if code, _ := get("/api/dir", url.Values{"path": {"node_modules/"}}, nil); code != 400 {
		t.Errorf("a folder is read only with ignored=1: %d", code)
	}

	// Opening one needs a step-up; with one, ignored files open, and nothing else does this way.
	file := func(p string, hdr map[string]string) (int, string) {
		return get("/api/file", url.Values{"ignored": {"1"}, "path": {p}}, hdr)
	}
	if code, body := file(".env", nil); code != 403 || !strings.Contains(body, `"step_up":true`) || strings.Contains(body, "SECRET") {
		t.Errorf("an ignored file without a step-up: %d %s", code, body)
	}
	if code, body := get("/api/file", url.Values{"ignored": {"1"}, "vouch": {"1"}, "path": {".env"}}, nil); code != 403 || strings.Contains(body, "SECRET") {
		t.Errorf("vouch=1 counts only from the hub, never from a browser: %d %s", code, body)
	}
	up := ts.stepUp(t)
	if code, body := file(".env", up); code != 200 || !strings.Contains(body, "SECRET=1") {
		t.Errorf("with a step-up: %d %s", code, body)
	}
	if code, body := file("node_modules/pkg/index.js", up); code != 200 || !strings.Contains(body, "module.exports") {
		t.Errorf("a file inside an ignored folder: %d %s", code, body)
	}
	for _, p := range []string{"a.txt", "../outside", "/etc/passwd", "node_modules/", "node_modules/../a.txt", ""} {
		if code, _ := file(p, up); code != 400 {
			t.Errorf("%q must be refused this way: %d", p, code)
		}
	}
	if code, _ := get("/api/file", url.Values{"path": {".env"}}, up); code != 400 {
		t.Errorf("without ignored=1, an ignored file is refused as before: %d", code)
	}
}

// A link inside an ignored folder is shown as a link, never followed.
func TestShowIgnoredDoesntFollowLinks(t *testing.T) {
	dir := ignoredRepo(t)
	secret := filepath.Join(t.TempDir(), "outside.txt")
	os.WriteFile(secret, []byte("OUTSIDE\n"), 0o600)
	if err := os.Symlink(secret, filepath.Join(dir, "node_modules", "link.txt")); err != nil {
		t.Skip("no symbolic links here:", err)
	}
	os.Symlink(filepath.Dir(secret), filepath.Join(dir, "node_modules", "away"))
	if fv, err := ignoredFile(dir, "node_modules/link.txt"); err != nil || fv.Link != secret || fv.Text != "" {
		t.Errorf("link: %v %+v", err, fv)
	}
	if _, err := ignoredDir(dir, "node_modules/away/"); err == nil {
		t.Error("a link to a folder outside isn't listed through")
	}
	if _, err := ignoredFile(dir, "node_modules/away/outside.txt"); err == nil {
		t.Error("nor read through")
	}
}

// Only the session's folder: a session in docs/ sees what's ignored there, not at the top.
func TestShowIgnoredStaysInTheSessionsFolder(t *testing.T) {
	dir := ignoredRepo(t)
	sub := filepath.Join(dir, "docs")
	fl := fileList{}
	if _, err := filesIgnored(sub, &fl); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(fl.Ignored, []string{"docs/draft.md"}) {
		t.Errorf("ignored in docs/: %v", fl.Ignored)
	}
	if _, err := ignoredFile(sub, ".env"); err == nil {
		t.Error("an ignored file outside the session's folder must be refused")
	}
	if fv, err := ignoredFile(sub, "docs/draft.md"); err != nil || fv.Text != "draft\n" {
		t.Errorf("docs/draft.md: %v %+v", err, fv)
	}
}

// A folder without git is listed the same way: all of it, opened only after a step-up.
func TestShowIgnoredWithoutGit(t *testing.T) {
	dir := t.TempDir()
	os.MkdirAll(filepath.Join(dir, "sub"), 0o700)
	os.WriteFile(filepath.Join(dir, "plan.md"), []byte("# Plan\n"), 0o600)
	os.WriteFile(filepath.Join(dir, "sub", "x.txt"), []byte("x\n"), 0o600)
	t.Setenv("NOGT_FAKE_CWD", dir)
	ts := newTestServer(t, "desk", false)
	_, body, _ := ts.do(t, "GET", "/api/files?id=desk:tty1&ignored=1", "", nil)
	fl := filesOf(t, body)
	if !fl.Plain || fl.Message != "" || !slices.Equal(fl.Ignored, []string{"plan.md", "sub/"}) {
		t.Fatalf("a folder without git: %s", body)
	}
	if code, body, _ := ts.do(t, "GET", "/api/dir?id=desk:tty1&ignored=1&path=sub/", "", nil); code != 200 || !strings.Contains(body, "sub/x.txt") {
		t.Errorf("its subfolder: %d %s", code, body)
	}
	if code, _, _ := ts.do(t, "GET", "/api/file?id=desk:tty1&ignored=1&path=plan.md", "", nil); code != 403 {
		t.Errorf("opening needs a step-up: %d", code)
	}
	if code, body, _ := ts.do(t, "GET", "/api/file?id=desk:tty1&ignored=1&path=plan.md", "", ts.stepUp(t)); code != 200 || !strings.Contains(body, "# Plan") {
		t.Errorf("with one: %d %s", code, body)
	}
}

// A session on a joined machine: the hub checks the step-up and vouches for it; the machine
// serves the ignored file on its hub's word, and on nobody else's.
func TestShowIgnoredOnAMachine(t *testing.T) {
	defer os.Remove(joinTokensFile())
	defer os.Remove(joinFile())
	dir := ignoredRepo(t)
	t.Setenv("NOGT_FAKE_CWD", dir)
	hub := newTestServer(t, "hub", false)
	m := newTestServer(t, "laptop-self", false)
	m.sv.joinBackoff = 20 * time.Millisecond
	join(t, hub, m, "laptop")
	waitFor(t, "the machine's sessions on the hub", 10*time.Second, func() bool {
		_, body, _ := hub.do(t, "GET", "/api/sessions", "", nil)
		return strings.Contains(body, `"laptop:tty1"`)
	})
	q := func(path string, v url.Values) string { v.Set("id", "laptop:tty1"); return path + "?" + v.Encode() }

	if _, body, _ := hub.do(t, "GET", q("/api/files", url.Values{"ignored": {"1"}}), "", nil); !strings.Contains(body, `"node_modules/"`) {
		t.Errorf("the ignored list through the hub: %s", body)
	}
	if code, body, _ := hub.do(t, "GET", q("/api/dir", url.Values{"ignored": {"1"}, "path": {"node_modules/"}}), "", nil); code != 200 || !strings.Contains(body, "node_modules/pkg/") {
		t.Errorf("an ignored folder through the hub: %d %s", code, body)
	}
	file := q("/api/file", url.Values{"ignored": {"1"}, "path": {".env"}})
	if code, body, _ := hub.do(t, "GET", file, "", nil); code != 403 || strings.Contains(body, "SECRET") {
		t.Errorf("through the hub without a step-up: %d %s", code, body)
	}
	if code, body, _ := hub.do(t, "GET", file, "", hub.stepUp(t)); code != 200 || !strings.Contains(body, "SECRET=1") {
		t.Errorf("through the hub with one: %d %s", code, body)
	}
	// The machine itself: from its hub without the vouch, refused; with it, served.
	cmd := func(path string) fleet.Result {
		return m.sv.execLocal(context.Background(), fleet.Cmd{ID: 1, Method: "GET", Path: path})
	}
	if res := cmd("/api/file?id=tty1&ignored=1&path=.env"); res.Status != 403 {
		t.Errorf("a hub request without its vouch: %d %s", res.Status, res.Body)
	}
	if res := cmd("/api/file?id=tty1&ignored=1&vouch=1&path=.env"); res.Status != 200 || !strings.Contains(string(res.Body), "SECRET=1") {
		t.Errorf("with the hub's vouch: %d %s", res.Status, res.Body)
	}
}
