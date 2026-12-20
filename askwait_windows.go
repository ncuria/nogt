package main

// Phone answers through the hook are macOS and Linux only (askwait.go): a Windows console has no
// device recording its last input, so a wait couldn't be released by a key at the desk. Windows
// sessions keep the prompt at the terminal, answered from the phone with typed keys (answer.go).

import (
	"io"
)

type askingRec struct {
	Pids      string
	Questions []byte
}

func noteViewed(string)                                         {}
func noteSent(string)                                           {}
func askHook(io.Reader, io.Writer)                              {}
func hookAsking(string) (askingRec, bool)                       { return askingRec{}, false }
func handToHook(string, []askQuestion, answerReq) (bool, error) { return false, nil }
