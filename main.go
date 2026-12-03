// nogt: watch and nudge Claude Code sessions on all your machines from a phone.
//
//	nogt serve [flags]        serve the web UI and API; a hub for the machines that join it
//	nogt run [flags]          macOS: keep `nogt serve` running (restart, health check, cert renewal)
//	nogt join <hub> <code>    join this machine to a hub
//	nogt install | uninstall  Windows: stay connected in the background (a per-user scheduled task)
//	nogt machine add <name>   on the hub: the join command for a new machine
//	nogt hook                 Claude Code hook handler (reads the hook JSON on stdin); --install, --uninstall
//	nogt doctor               check this machine's driver and hooks
//	nogt version
//
// See docs/design.md.
//
// Everything platform-specific lives in drivers (docs/design.md, "Drivers"), which are embedded in this
// binary and extracted to ~/.nogt/drivers/ on first use.
package main

import (
	"crypto/rand"
	"encoding/base64"
	"errors"
	"flag"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
)

var version = "dev" // set with -ldflags "-X main.version=..."

// nogt's files all live under nogtDir (~/.nogt). Each file is a function of it, so tests move
// everything by setting home and nogtDir alone.
var (
	home    = homeDir()
	nogtDir = filepath.Join(home, ".nogt")
)

// homeDir is the user's home folder. Without one, nogt stops rather than keep its keys and token
// in whatever folder it happened to start in.
func homeDir() string {
	h, err := os.UserHomeDir()
	if err != nil {
		fmt.Fprintln(os.Stderr, "nogt: can't find your home folder:", err)
		os.Exit(1)
	}
	return h
}

func tokenFile() string      { return filepath.Join(nogtDir, "web-token") }
func joinTokensFile() string { return filepath.Join(nogtDir, "join-tokens.json") } // on the hub: machine -> sha256(join token)
func joinFile() string       { return filepath.Join(nogtDir, "join.json") }
func hubFile() string        { return filepath.Join(nogtDir, "hub.json") }

// distDir: the builds a hub hands out; a container image ships its own in NOGT_DIST.
func distDir() string {
	if d := os.Getenv("NOGT_DIST"); d != "" {
		return d
	}
	return filepath.Join(nogtDir, "dist")
}

func hookDB() string {
	if p := os.Getenv("NOGT_DB"); p != "" {
		return p
	}
	return filepath.Join(nogtDir, "nogt.db")
}

func main() {
	if len(os.Args) < 2 {
		usage()
		// 1, not the usual 2: to a Claude Code hook, 2 means "block this", and a Claude Code too
		// old to pass nogt's hook its "hook" argument (see hookFor) must not block every tool.
		os.Exit(1)
	}
	switch os.Args[1] {
	case "-h", "--help", "help":
		usage()
		return
	}
	args := os.Args[2:]
	switch os.Args[1] {
	case "serve":
		serveMain(args)
	case "run":
		runMain(args)
	case "hook":
		hookMain(args)
	case "join":
		joinMain(args)
	case "machine":
		machineMain(args)
	case "url":
		urlMain(args)
	case "health":
		healthMain(args)
	case "doctor":
		doctorMain(args)
	case "install":
		installMain(args)
	case "uninstall":
		uninstallMain(args)
	case "service":
		serviceMain(args)
	case "version", "--version", "-v":
		fmt.Println("nogt", version)
	default:
		usage()
		os.Exit(2)
	}
}

func usage() {
	fmt.Fprint(os.Stderr, `nogt: watch and nudge Claude Code sessions across your machines.

  nogt run   [--join] [serve flags] [--acme-home DIR]     keep nogt serve running (macOS)
  nogt serve [--host IP] [--port 7420] [--driver NAME] [--machine NAME]
             [--tls-dir DIR --name HOST] [--behind-proxy] [--allow-sleep]
                                                          serve the web UI and API; a hub for machines that join it
  nogt join  <hub-url> <join-code> [serve flags]          join a hub (saves ~/.nogt/join.json)
  nogt install | uninstall                                Windows: stay connected in the background
  nogt hook  [--install | --uninstall | --print-config]   Claude Code hooks for improved status tracking
  nogt doctor                                             check this machine's driver and hooks
  nogt url                                                the login link for this machine (it holds the token)
  nogt health [--port 7420]                               exit 0 if this machine's server answers
  nogt machine add <name> | list | remove <name>          on the hub: join a machine, list them, revoke one
  nogt version

Docs: README.md, docs/design.md, SECURITY.md
`)
}

// healthMain asks this machine's own server whether it's up, on its plain-HTTP side: what a
// container's HEALTHCHECK runs, since the image has no shell or curl.
func healthMain(args []string) {
	set := flag.NewFlagSet("health", flag.ExitOnError)
	port := set.Int("port", 7420, "the server’s port")
	_ = set.Parse(args) // ExitOnError: a bad flag has already exited
	c := &http.Client{Timeout: 4 * time.Second}
	resp, err := c.Get(fmt.Sprintf("http://127.0.0.1:%d/healthz", *port))
	if err == nil {
		resp.Body.Close()
		if resp.StatusCode == 200 {
			return
		}
		err = errors.New(resp.Status)
	}
	fmt.Fprintln(os.Stderr, "not healthy:", err)
	os.Exit(1)
}

// randToken: n random bytes, base64url-encoded. crypto/rand never returns an error (since Go 1.24
// it crashes the program instead), so nothing here or at other crypto/rand calls checks for one.
func randToken(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return base64.RawURLEncoding.EncodeToString(b)
}

// psQuote quotes s for PowerShell, in single quotes. PowerShell also takes the curly quote
// marks (U+2018 to U+201B) as single quotes, so each of those is doubled too, like ' itself:
// otherwise a path such as C:\Users\O’Brien would end the string early.
func psQuote(s string) string {
	var b strings.Builder
	b.WriteByte('\'')
	for _, r := range s {
		b.WriteRune(r)
		if r == '\'' || (r >= '\u2018' && r <= '\u201B') {
			b.WriteRune(r)
		}
	}
	b.WriteByte('\'')
	return b.String()
}

// withoutFlag drops --name value / --name=value from args.
func withoutFlag(args []string, name string) []string {
	var out []string
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--"+name || a == "-"+name {
			i++
			continue
		}
		if strings.HasPrefix(a, "--"+name+"=") || strings.HasPrefix(a, "-"+name+"=") { // Go's flags accept both forms
			continue
		}
		out = append(out, a)
	}
	return out
}
