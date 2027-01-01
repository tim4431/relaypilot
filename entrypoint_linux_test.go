package main

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

func TestDataOwner(t *testing.T) {
	for _, existing := range []bool{false, true} {
		dir := t.TempDir()
		if err := os.Chmod(dir, 0750); err != nil {
			t.Fatal(err)
		}
		if existing {
			if err := os.WriteFile(filepath.Join(dir, ".hidden"), []byte("keep"), 0600); err != nil {
				t.Fatal(err)
			}
		}
		owner := func() (int, int, os.FileMode) {
			t.Helper()
			fi, err := os.Stat(dir)
			if err != nil {
				t.Fatal(err)
			}
			s := fi.Sys().(*syscall.Stat_t)
			return int(s.Uid), int(s.Gid), fi.Mode().Perm()
		}
		uid, gid, mode := owner()
		runUID, runGID, err := dataOwner(dir)
		if err != nil {
			t.Fatal(err)
		}
		if runUID == 0 || runGID == 0 || (uid != 0 && runUID != uid) {
			t.Fatalf("invalid process identity %d:%d for folder %d:%d", runUID, runGID, uid, gid)
		}
		if uid == 0 && !existing {
			uid, gid, mode = 10001, 10001, 0700
		}
		if u, g, m := owner(); u != uid || g != gid || m != mode {
			t.Fatalf("got %d:%d %o, want %d:%d %o", u, g, m, uid, gid, mode)
		}
	}
}

func TestDataOwnerRejectsSymlink(t *testing.T) {
	link := filepath.Join(t.TempDir(), "data")
	if err := os.Symlink(t.TempDir(), link); err != nil {
		t.Fatal(err)
	}
	if _, _, err := dataOwner(link); err == nil {
		t.Fatal("followed symlink")
	}
}
