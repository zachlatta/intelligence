package webtest

import (
	"bytes"
	"log"
	"os"
	"sync"
	"testing"
)

var (
	logTapMu sync.Mutex
	logTaps  = map[*bytes.Buffer]struct{}{}
)

type logTapWriter struct{}

func (logTapWriter) Write(p []byte) (int, error) {
	logTapMu.Lock()
	for b := range logTaps {
		b.Write(p)
	}
	logTapMu.Unlock()
	return os.Stderr.Write(p)
}

func init() {
	log.SetOutput(logTapWriter{})
}

// CaptureServerLog returns what the server logs from now on, until the test ends.
func CaptureServerLog(t *testing.T) func() string {
	t.Helper()
	var logs bytes.Buffer
	logTapMu.Lock()
	logTaps[&logs] = struct{}{}
	logTapMu.Unlock()
	t.Cleanup(func() {
		logTapMu.Lock()
		delete(logTaps, &logs)
		logTapMu.Unlock()
	})
	return func() string {
		logTapMu.Lock()
		defer logTapMu.Unlock()
		return logs.String()
	}
}
