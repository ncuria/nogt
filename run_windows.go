//go:build windows

package main

import (
	"fmt"
	"os"
)

// runMain: Windows keeps nogt running with `nogt install` (a scheduled task) instead.
func runMain(args []string) {
	fmt.Fprintln(os.Stderr, "nogt run is for macOS. On Windows, `nogt install` keeps nogt running in the background (see README).")
	os.Exit(2)
}
