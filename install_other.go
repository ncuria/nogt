//go:build !windows

package main

import (
	"fmt"
	"os"
)

func installMain(args []string) {
	fmt.Fprintln(os.Stderr, "nogt install is for Windows. On macOS start `nogt run` from Terminal.app (see README).")
	os.Exit(2)
}

func uninstallMain(args []string) {
	fmt.Fprintln(os.Stderr, "nogt uninstall is for Windows. On macOS: stop `nogt run`, run `nogt hook --uninstall` if you added the hooks, then delete ~/.nogt.")
	os.Exit(2)
}

func serviceMain(args []string) { serveMain(append([]string{"--join"}, args...)) }
