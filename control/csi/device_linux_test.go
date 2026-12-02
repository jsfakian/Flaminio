package csi

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/unix"
)

func TestHostDeviceFSOpenRefusesSymlink(t *testing.T) {
	fs := hostDeviceFS{}
	path := filepath.Join(t.TempDir(), "regular")
	if err := os.WriteFile(path, []byte("untouched"), 0o600); err != nil {
		t.Fatal(err)
	}
	link := path + "-link"
	if err := os.Symlink(path, link); err != nil {
		t.Fatal(err)
	}
	for _, fixture := range []struct {
		path string
		mode os.FileMode
	}{{path, 0}, {link, os.ModeSymlink}} {
		st, err := fs.lstat(fixture.path)
		if err != nil || st.mode != fixture.mode {
			t.Fatalf("lstat %s: mode=%v err=%v", fixture.path, st.mode, err)
		}
	}
	opened, err := fs.open(link)
	if opened != nil {
		_ = opened.Close()
		t.Fatal("symlink open returned a handle")
	}
	if !errors.Is(err, unix.ELOOP) {
		t.Fatalf("symlink open: want ELOOP, got %v", err)
	}
	// The underlying opener permits a regular file; the higher-level pin performs the
	// block-device checks. This control distinguishes nofollow from an arbitrary refusal.
	opened, err = fs.open(path)
	if err != nil || opened == nil {
		t.Fatalf("regular open: handle=%v err=%v", opened, err)
	}
	defer opened.Close()
	st, err := opened.stat()
	if err != nil || st.mode != 0 {
		t.Fatalf("regular fstat: mode=%v err=%v", st.mode, err)
	}
}
