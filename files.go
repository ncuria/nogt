package main

import (
	"errors"
	"os"
	"path/filepath"
)

// writeFileAtomic writes a private file (mode 600) all at once: a uniquely named copy is written
// and synced, renamed into place, and the folder synced. A reader, another writer or a power cut
// sees the old file or the new one, never a mix or an empty file.
func writeFileAtomic(path string, b []byte) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, filepath.Base(path)+".tmp-*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	defer os.Remove(tmp) // gone after the rename; cleans up after a failure
	_, err = f.Write(b)
	err = errors.Join(err, f.Chmod(0o600), f.Sync(), f.Close())
	if err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		return err
	}
	if d, err := os.Open(dir); err == nil {
		_ = d.Sync() // makes the rename itself durable; not possible on Windows, where it's not needed
		d.Close()
	}
	return nil
}

// errLocked: someone else holds the lock (tryLockFile only).
var errLocked = errors.New("locked by another process")

// lockFile takes an exclusive lock on path (created if needed), waiting for it, across processes.
// The lock ends with the returned function, or when the process exits, however it exits.
func lockFile(path string) (unlock func(), err error) { return takeLock(path, true) }

// tryLockFile is lockFile without the wait: errLocked if another process holds it.
func tryLockFile(path string) (unlock func(), err error) { return takeLock(path, false) }

func takeLock(path string, wait bool) (func(), error) {
	f, err := openLocked(path, wait)
	if err != nil {
		return nil, err
	}
	return func() { f.Close() }, nil // closing the file releases the lock
}

// openLocked opens path (creating it) and takes an exclusive lock on it; the lock lasts as long
// as the file stays open.
func openLocked(path string, wait bool) (*os.File, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := lockFD(f, wait); err != nil {
		f.Close()
		return nil, err
	}
	return f, nil
}
