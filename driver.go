package main

// Finding a driver: the drivers nogt carries are embedded and unpacked to ~/.nogt/drivers; running
// one and speaking its contract is internal/driver's job.

import (
	"context"
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/ncuria/nogt/internal/driver"
)

//go:embed drivers
var embeddedDrivers embed.FS

// extractDrivers writes the embedded drivers to ~/.nogt/drivers/embedded-<hash>/ once, so the
// directory name changes whenever their content does. Each process writes into a folder of its
// own and renames it into place, so two starting at once can't trip over each other. Folders
// nobody has used for a day are removed: those of older versions (one still running during an
// update touches its own folder each time it starts, so it's never the one removed).
func extractDrivers() (string, error) {
	h := sha256.New()
	var files []string
	err := fs.WalkDir(embeddedDrivers, "drivers", func(p string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			b, _ := embeddedDrivers.ReadFile(p) // embedded: can't fail
			h.Write([]byte(p))
			h.Write(b)
			files = append(files, p)
		}
		return err
	})
	if err != nil {
		return "", err
	}
	root := filepath.Join(nogtDir, "drivers")
	dir := filepath.Join(root, "embedded-"+hex.EncodeToString(h.Sum(nil))[:12])
	defer pruneDrivers(root, dir)
	if _, err := os.Stat(dir); err == nil {
		now := time.Now()
		_ = os.Chtimes(dir, now, now) // in use: see pruneDrivers
		return dir, nil
	}
	if err := os.MkdirAll(root, 0o755); err != nil {
		return "", err
	}
	tmp, err := os.MkdirTemp(root, "unpacking-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(tmp) // empty after the rename; cleans up after a failure
	for _, p := range files {
		b, _ := embeddedDrivers.ReadFile(p)
		if err := os.WriteFile(filepath.Join(tmp, filepath.Base(p)), b, 0o755); err != nil {
			return "", err
		}
	}
	if err := os.Chmod(tmp, 0o755); err != nil {
		return "", err
	}
	if err := os.Rename(tmp, dir); err != nil {
		if _, serr := os.Stat(dir); serr == nil {
			return dir, nil // another process got there first, with the same files
		}
		return "", err
	}
	return dir, nil
}

// keepDriversInUse marks the folder a running driver was unpacked to as in use, every hour, so a
// server that runs for days never has its drivers pruned by another version starting up.
func keepDriversInUse(ctx context.Context, driverPath string) {
	dir := filepath.Dir(driverPath)
	if !strings.HasPrefix(filepath.Base(dir), "embedded-") {
		return // a driver you installed yourself, or none: not pruned anyway
	}
	for {
		now := time.Now()
		_ = os.Chtimes(dir, now, now) // if it fails, the folder is only older-looking
		select {
		case <-ctx.Done():
			return
		case <-time.After(time.Hour):
		}
	}
}

// pruneDrivers removes unpacked driver folders, other than keep, that nobody has used for a day,
// and unpacking leftovers older than that.
func pruneDrivers(root, keep string) {
	old, _ := filepath.Glob(filepath.Join(root, "embedded-*")) // the pattern is valid
	tmps, _ := filepath.Glob(filepath.Join(root, "unpacking-*"))
	for _, o := range append(old, tmps...) {
		if st, err := os.Stat(o); err == nil && o != keep && time.Since(st.ModTime()) > 24*time.Hour {
			_ = os.RemoveAll(o) // best effort: a leftover is only disk space
		}
	}
}

// findDriver: a user-installed ~/.nogt/drivers/nogt-driver-<name>[.ext] wins; else the embedded
// one; else PATH. On Windows a driver may be a PowerShell script (.ps1).
func findDriver(name string) (string, error) {
	base := "nogt-driver-" + name
	names := []string{base}
	if runtime.GOOS == "windows" {
		names = []string{base + ".exe", base + ".ps1", base + ".cmd"}
	}
	dirs := []string{filepath.Join(nogtDir, "drivers")}
	dir, extractErr := extractDrivers()
	if extractErr == nil {
		dirs = append(dirs, dir)
	}
	for _, dir := range dirs {
		for _, n := range names {
			if p := filepath.Join(dir, n); isExec(p) {
				return p, nil
			}
		}
	}
	for _, n := range names {
		if p, err := exec.LookPath(n); err == nil {
			return p, nil
		}
	}
	if extractErr != nil {
		return "", fmt.Errorf("driver not found: %s (unpacking nogt’s own drivers failed: %v)", base, extractErr)
	}
	return "", fmt.Errorf("driver not found: %s", base)
}

func isExec(p string) bool {
	st, err := os.Stat(p)
	if err != nil || st.IsDir() {
		return false
	}
	return runtime.GOOS == "windows" || st.Mode()&0o111 != 0
}

// NewDriver finds the named driver and opens it ("none": a hub-only machine).
func NewDriver(name string) (*driver.Driver, error) {
	if name == "none" { // hub-only: no local sessions; every machine joins
		return driver.None(), nil
	}
	path, err := findDriver(name)
	if err != nil {
		return nil, err
	}
	return driver.Open(name, path, driver.Options{Prepare: hideWindow, Logf: logf})
}
