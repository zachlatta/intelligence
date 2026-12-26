//go:build linux

package runner

import (
	"os"
	"path/filepath"
	"sync"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// openAttemptSubRootFrom must never hang when the attempt directory is concurrently swapped with a
// FIFO. Only Linux has RENAME_EXCHANGE.
func TestOpenAttemptSubRootNeverHangsOnFIFODirSwap(t *testing.T) {
	t.Parallel()
	ioDir := t.TempDir()
	dirName := "land-" + attemptTestCmd1
	fifoName := "fifo-swap"

	// Tight RENAME_EXCHANGE loop swapping a real directory and a FIFO while
	// openAttemptSubRoot and readAttemptIntIn run concurrently.
	if err := os.MkdirAll(filepath.Join(ioDir, dirName), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ioDir, dirName, attemptPIDFile), []byte("42\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(filepath.Join(ioDir, fifoName), 0o600); err != nil {
		t.Fatal(err)
	}
	dirFD, err := unix.Open(ioDir, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = unix.Close(dirFD) }()

	stopSwap := make(chan struct{})
	var swapWG sync.WaitGroup
	swapWG.Add(1)
	go func() {
		defer swapWG.Done()
		for {
			select {
			case <-stopSwap:
				return
			default:
				_ = unix.Renameat2(dirFD, dirName, dirFD, fifoName, unix.RENAME_EXCHANGE)
			}
		}
	}()

	doneRace := make(chan struct{})
	go func() {
		defer close(doneRace)
		for range 400 {
			if sub, closeFn, err := openAttemptSubRoot(ioDir, dirName); err == nil {
				closeFn()
				_ = sub
			}
			_, _ = readAttemptIntIn(ioDir, dirName, attemptPIDFile)
			_, _ = readGuestResult(filepath.Join(ioDir, dirName), attemptPIDFile, maxGuestFile)
		}
	}()
	select {
	case <-doneRace:
	case <-time.After(5 * time.Second):
		close(stopSwap)
		t.Fatal("openAttemptSubRoot hung during concurrent FIFO RENAME_EXCHANGE swap")
	}
	close(stopSwap)
	swapWG.Wait()
}
