// Package fleet is the protocol between a hub and the machines that join it (docs/design.md,
// "Architecture" and "Fleet operations"), and the session record they share with the page.
//
// Every machine other than the hub joins it: it dials out and holds a long-poll over TLS,
//
//	machine -> hub  POST SyncPath     SyncRequest      (Authorization: Bearer <join token>)
//	hub -> machine                    SyncAnswer       after up to ~25 s, or at once with work
//	machine -> hub  POST ResultsPath  ResultsRequest   as each command finishes
//
// Commands are ordinary API requests (/api/tail, /api/send, ...) that the machine runs against
// its own handler, so it applies its own validation, driver and Esc guard. A join token lets a
// machine act as itself only: it grants no UI access and no say over other machines.
package fleet

import (
	"encoding/json"
	"errors"
	"strings"

	"github.com/ncuria/nogt/internal/driver"
)

// Proto is the protocol version, sent in /api/info and every request here. A hub refuses a
// machine that speaks another one: both must run compatible builds.
const Proto = 1

const (
	SyncPath    = "/api/machine/sync"
	ResultsPath = "/api/machine/results"
)

// Session is one Claude session: as a machine reports it, as the hub lists it, and as the page
// shows it.
type Session struct {
	ID         string   `json:"id"`       // machine:local_id, set by the hub
	LocalID    string   `json:"local_id"` // the driver's own id (a tty, a pid, a pane)
	Machine    string   `json:"machine"`  // set by the hub: a machine doesn't name itself
	Pid        int      `json:"pid"`
	Agent      string   `json:"agent,omitempty"` // "claude" or "codex" (empty: Claude, from a machine whose nogt doesn't say)
	Cwd        string   `json:"cwd"`
	Title      string   `json:"title"`
	Branch     string   `json:"branch"`
	Status     string   `json:"status"` // one of the Status values
	StatusSrc  string   `json:"status_src"`
	Preview    []string `json:"preview"`
	LastActive int64    `json:"last_active"`
	LastInput  int64    `json:"last_input"`
	Offline    bool     `json:"offline,omitempty"` // set by the hub: its machine is offline; this is how it last reported
	// Question: the questions of a multi-question prompt Claude is showing (its AskUserQuestion
	// tool's input, as its hook saw it), while one is waiting: for guided answers.
	Question json.RawMessage `json:"question,omitempty"`
}

// A session's status. The page shows each as a label and colors it by the same name.
const (
	StatusNeedsApproval = "needs_approval" // a permission prompt is waiting
	StatusWaiting       = "waiting"        // Claude asked something
	StatusRunning       = "running"
	StatusIdle          = "idle"
	StatusDone          = "done" // idle, and the last turn has finished
	StatusEnded         = "ended"
)

// Failure: a failed update, and when it happened (unix seconds). The time goes as a time, not as
// text, so the page shows it in the reader's own time zone, not the machine's.
type Failure struct {
	Why     string `json:"why"`
	At      int64  `json:"at"`
	Version string `json:"version"` // the build that failed: which update this is about
}

// SyncRequest: a machine reports itself and its sessions, and (unless Hold is false) waits for
// commands. A hub and its machines are updated one after another, never all at once, and updates
// travel over this very request: so a hub and a machine a version apart must each be able to read
// what the other sends. Add fields; never change one's type.
type SyncRequest struct {
	Proto      int                 `json:"proto"`
	Hold       bool                `json:"hold"` // false: just report, and be answered at once
	Version    string              `json:"version"`
	OS         string              `json:"os"`
	Arch       string              `json:"arch"`
	UpdateErr  Failure             `json:"update_error,omitzero"` // the last failed update
	Caps       driver.Capabilities `json:"caps"`
	Sessions   []Session           `json:"sessions"`
	Duplicate  bool                `json:"duplicate"`              // this copy recently read that its poll was taken over
	Supervised bool                `json:"supervised"`             // something restarts this machine after an update
	DriverErr  string              `json:"driver_error,omitempty"` // why the machine's own list just failed (then Sessions is empty)
}

// SyncAnswer: the commands for the machine, if any.
type SyncAnswer struct {
	Proto      int   `json:"proto"`
	Commands   []Cmd `json:"commands"`
	Active     bool  `json:"active"`     // someone is watching on the hub: keep screens fresh
	Superseded bool  `json:"superseded"` // a newer poll from this machine took over from this one
}

// Cmd is one API request for the machine to run.
type Cmd struct {
	ID     int             `json:"id"`
	Method string          `json:"method"`
	Path   string          `json:"path"`
	Body   json.RawMessage `json:"body,omitempty"`
	TTLms  int64           `json:"ttl_ms"` // how long the hub still waits for it, at least 1; after that the machine refuses it
}

// Result is a command's answer: its HTTP status and body.
type Result struct {
	ID     int             `json:"id"`
	Status int             `json:"status"`
	Body   json.RawMessage `json:"body"`
}

// ResultsRequest carries finished commands' answers.
type ResultsRequest struct {
	Proto   int      `json:"proto"`
	Results []Result `json:"results"`
}

// JoinCode is what the hub hands out for one machine: nj1.<secret>.<pin>, the pin empty when the
// hub's certificate is verified normally.
func JoinCode(token, pin string) string { return "nj1." + token + "." + pin }

// ParseJoinCode splits a join code into its token and pin.
func ParseJoinCode(code string) (token, pin string, err error) {
	parts := strings.Split(strings.TrimSpace(code), ".")
	if len(parts) != 3 || parts[0] != "nj1" || parts[1] == "" {
		return "", "", errors.New("that isn’t a join code (it should start with nj1.); copy it again from the hub’s Machines page")
	}
	// A pin is a base64url SHA-256, 43 characters. A shorter one is a paste that lost its end:
	// say so, rather than let it look like a hub that isn't the right one.
	if pin := parts[2]; pin != "" && len(pin) != 43 {
		return "", "", errors.New("that join code is cut short (its last part should be 43 characters); copy all of it again")
	}
	return parts[1], parts[2], nil
}
