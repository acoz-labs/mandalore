package foundlings

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

// A file swapped for a FIFO between the walk's Lstat and its open doesn't
// block the read (acceptance 5's FIFO row): the open is non-blocking and
// the opened file must be the regular file the walk saw. The control shows
// a plain open of the same FIFO blocks.
func TestFolderReadSurvivesAFIFOSwap(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "note.md")
	if err := os.WriteFile(path, []byte("a note"), 0o600); err != nil {
		t.Fatal(err)
	}
	// Control: a plain open of a FIFO with no writer doesn't return.
	fifo := filepath.Join(t.TempDir(), "control")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Fatal(err)
	}
	opened := make(chan struct{})
	go func() {
		if f, err := os.Open(fifo); err == nil {
			f.Close()
		}
		close(opened)
	}()
	select {
	case <-opened:
		t.Fatal("control: a plain open of a FIFO returned without a writer")
	case <-time.After(time.Second):
	}
	if w, err := os.OpenFile(fifo, os.O_WRONLY, 0); err == nil { // release the control's reader
		w.Close()
	}
	<-opened

	swapped := false
	beforeOpen = func(name string) {
		if name == "note.md" && !swapped {
			swapped = true
			if err := os.Remove(path); err != nil {
				t.Error(err)
			}
			if err := syscall.Mkfifo(path, 0o600); err != nil {
				t.Error(err)
			}
		}
	}
	t.Cleanup(func() { beforeOpen = nil })
	done := make(chan error, 1)
	go func() {
		_, err := ReadFolder(context.Background(), root, nil)
		done <- err
	}()
	select {
	case err := <-done:
		if !swapped || !errors.Is(err, ErrChanged) {
			t.Fatalf("swapped %v: got %v", swapped, err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("the read blocked on a swapped-in FIFO")
	}
}
