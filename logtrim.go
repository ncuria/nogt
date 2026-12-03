package main

import (
	"io"
	"os"
	"time"
)

// Logs are capped by copy-and-truncate: past maxLog, the log is copied to <log>.1 (replacing the
// previous one) and emptied in place. Every writer opens it for appending, so the running server
// keeps writing at the new end; nothing has to reopen it. A line written mid-copy may be lost.
const maxLog = 10 << 20

func trimLog(path string, limit int64) {
	st, err := os.Stat(path)
	if err != nil || st.Size() <= limit {
		return
	}
	src, err := os.Open(path)
	if err != nil {
		return
	}
	defer src.Close()
	dst, err := os.OpenFile(path+".1", os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return
	}
	_, err = io.Copy(dst, src)
	if cerr := dst.Close(); err == nil {
		err = cerr
	}
	if err == nil { // only once the copy is safe
		_ = os.Truncate(path, 0) // on failure the log just keeps growing until the next try
	}
}

// keepLogTrimmed checks the log now and every ten minutes.
func keepLogTrimmed(path string) {
	trimLog(path, maxLog)
	go func() {
		for range time.Tick(10 * time.Minute) {
			trimLog(path, maxLog)
		}
	}()
}
