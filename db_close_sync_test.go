//go:build linux

package bbolt

import (
	"errors"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

// Close syncs the file of a writable, syncing database before it unmaps and
// closes it: an error of that sync is what Close returns.
func TestDB_Close_SyncsFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "db")
	db, err := Open(path, 0600, nil)
	if err != nil {
		t.Fatal(err)
	}
	// Make the sync fail: close the descriptor behind bbolt's back.
	if err := syscall.Close(int(db.file.Fd())); err != nil {
		t.Fatal(err)
	}
	err = db.Close()
	if !errors.Is(err, syscall.EBADF) || strings.Contains(err.Error(), "funlock") {
		t.Fatalf("Close: want the sync's EBADF, got %v", err)
	}
	// Closed already: no sync, no error.
	if err := db.Close(); err != nil {
		t.Fatalf("second Close: %v", err)
	}
}

// Close does not sync a database opened with NoSync (or read-only).
func TestDB_Close_NoSyncSkipsSync(t *testing.T) {
	path := filepath.Join(t.TempDir(), "db")
	db, err := Open(path, 0600, &Options{NoSync: true})
	if err != nil {
		t.Fatal(err)
	}
	if err := syscall.Close(int(db.file.Fd())); err != nil {
		t.Fatal(err)
	}
	err = db.Close()
	if err == nil || !strings.Contains(err.Error(), "funlock") {
		t.Fatalf("Close: want funlock's error (no sync ran), got %v", err)
	}
	ro, err := Open(path, 0600, &Options{ReadOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	if err := ro.Close(); err != nil {
		t.Fatalf("read-only Close: %v", err)
	}
}
