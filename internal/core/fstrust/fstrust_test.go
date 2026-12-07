package fstrust

import (
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// fakeInfo is a fs.FileInfo with chosen mode and owner.
type fakeInfo struct {
	mode fs.FileMode
	sys  any
}

func (f fakeInfo) Name() string       { return "f" }
func (f fakeInfo) Size() int64        { return 0 }
func (f fakeInfo) Mode() fs.FileMode  { return f.mode }
func (f fakeInfo) ModTime() time.Time { return time.Time{} }
func (f fakeInfo) IsDir() bool        { return f.mode.IsDir() }
func (f fakeInfo) Sys() any           { return f.sys }

func TestCheckOwnership(t *testing.T) {
	euid := os.Geteuid()
	other := euid + 1
	if euid == 0 {
		other = 4242
	}
	tests := []struct {
		name string
		info fakeInfo
		want string // "" = allowed
	}{
		{"root owned", fakeInfo{0o644, &syscall.Stat_t{Uid: 0}}, ""},
		{"owned by the daemon user", fakeInfo{0o600, &syscall.Stat_t{Uid: uint32(euid)}}, ""},
		{"owned by another user", fakeInfo{0o644, &syscall.Stat_t{Uid: uint32(other)}}, "must be owned by root"},
		{"group writable", fakeInfo{0o664, &syscall.Stat_t{Uid: 0}}, "writable by group or others"},
		{"world writable directory", fakeInfo{fs.ModeDir | 0o757, &syscall.Stat_t{Uid: 0}}, "writable by group or others"},
		// Fail closed: a check that cannot run must not look like a pass.
		{"no owner information", fakeInfo{0o644, nil}, "no owner information"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := CheckOwnership(tt.info, euid)
			switch {
			case tt.want == "" && err != nil:
				t.Errorf("unexpected error %v", err)
			case tt.want != "" && (err == nil || !strings.Contains(err.Error(), tt.want)):
				t.Errorf("err = %v, want %q", err, tt.want)
			}
		})
	}
}

func TestCheckAncestor(t *testing.T) {
	euid := os.Geteuid()
	other := euid + 1
	if euid == 0 {
		other = 4242
	}
	tests := []struct {
		name string
		info fakeInfo
		want string
	}{
		{"root directory", fakeInfo{fs.ModeDir | 0o755, &syscall.Stat_t{Uid: 0}}, ""},
		{"sticky world-writable (like /tmp)", fakeInfo{fs.ModeDir | fs.ModeSticky | 0o777, &syscall.Stat_t{Uid: 0}}, ""},
		{"world-writable without sticky bit", fakeInfo{fs.ModeDir | 0o777, &syscall.Stat_t{Uid: 0}}, "without the sticky bit"},
		{"owned by another user", fakeInfo{fs.ModeDir | 0o755, &syscall.Stat_t{Uid: uint32(other)}}, "must be owned by root"},
		// A link's mode is always 0777; its parent decides who can replace it.
		{"symbolic link", fakeInfo{fs.ModeSymlink | 0o777, &syscall.Stat_t{Uid: 0}}, ""},
		{"symbolic link owned by another user", fakeInfo{fs.ModeSymlink | 0o777, &syscall.Stat_t{Uid: uint32(other)}}, "must be owned by root"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := checkAncestor(tt.info, euid)
			switch {
			case tt.want == "" && err != nil:
				t.Errorf("unexpected error %v", err)
			case tt.want != "" && (err == nil || !strings.Contains(err.Error(), tt.want)):
				t.Errorf("err = %v, want %q", err, tt.want)
			}
		})
	}
}

// resolveChecked follows the filesystem's rules: every component before
// ".." must be a directory, and it is checked like any other directory.
func TestResolveValidatesDirectoryBeforeDotDot(t *testing.T) {
	for _, kind := range []string{"writable directory", "regular file"} {
		t.Run(kind, func(t *testing.T) {
			base := t.TempDir()
			if err := os.Mkdir(filepath.Join(base, "conf"), 0o700); err != nil {
				t.Fatal(err)
			}
			p := filepath.Join(base, "shared")
			if kind == "writable directory" {
				if err := os.Mkdir(p, 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.Chmod(p, 0o777); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = os.Chmod(p, 0o700) })
			} else if err := os.WriteFile(p, nil, 0o600); err != nil {
				t.Fatal(err)
			}
			entry := filepath.Join(base, "entry")
			if err := os.Symlink("shared/../conf", entry); err != nil {
				t.Fatal(err)
			}
			if got, err := Resolve(entry, os.Geteuid()); err == nil {
				t.Fatalf("resolved %s through %s", got, kind)
			}
		})
	}
}

// Review 3b-2 R2: ".." after a symbolic link goes back from where the link
// leads, as the kernel resolves it, not from the link's own directory.
func TestResolveDotDotAfterLink(t *testing.T) {
	b, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(b+"/right/inner", 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("right/inner", b+"/alias"); err != nil {
		t.Fatal(err)
	}
	got, err := Resolve(b+"/alias/..", os.Geteuid())
	if err != nil || got != b+"/right" {
		t.Errorf("Resolve = %q, %v; want %q", got, err, b+"/right")
	}
}

// F3 (3e-6b): the final directory is checked like every directory before
// it. Owned by another user under a sticky parent (/tmp), it could be
// swapped by its owner between Resolve and the open by name: for a link,
// root would follow it; for a FIFO, the open would block.
func TestResolveChecksTheFinalDirectory(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("needs a directory owned by a user other than the one checked for; as root, run it as another user")
	}
	// /tmp is root-owned (sticky); a directory made in it is ours, so with
	// euid 0 it is "another user's".
	dir, err := os.MkdirTemp("/tmp", "fstrust-final-")
	if err != nil {
		t.Skip("no /tmp:", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })

	if _, err := Resolve(dir, 0); err == nil || !strings.Contains(err.Error(), "is owned by uid") {
		t.Errorf("Resolve(%s, 0) = %v, want an ownership error for the final directory", dir, err)
	}
	if _, err := Resolve(dir, os.Geteuid()); err != nil {
		t.Errorf("Resolve as its owner: %v", err)
	}
}

// swapLookup is a file system whose final entry changes after the first
// look: a directory owned by another user, then a root-owned link, as its
// owner could swap it while Resolve works.
type swapLookup struct {
	final string
	seen  int
}

func (s *swapLookup) Lstat(name string) (fs.FileInfo, error) {
	root := &syscall.Stat_t{Uid: 0}
	switch name {
	case "/", "/tmp":
		return fakeInfo{fs.ModeDir | fs.ModeSticky | 0o777, root}, nil
	case s.final:
		if s.seen++; s.seen == 1 {
			return fakeInfo{fs.ModeDir | 0o755, &syscall.Stat_t{Uid: 4242}}, nil
		}
		return fakeInfo{fs.ModeSymlink | 0o777, root}, nil
	}
	return nil, fs.ErrNotExist
}

func (s *swapLookup) Readlink(string) (string, error) { return "/etc", nil }

// Re-review 3e-6b R1: type and owner of the final directory are read from
// one look at it; a second look could see a link swapped in meanwhile.
func TestResolveChecksTheFinalDirectoryInOneLook(t *testing.T) {
	fsys := &swapLookup{final: "/tmp/job"}
	if got, err := resolve("/tmp/job", 0, fsys); err == nil {
		t.Errorf("resolve = %q, nil; want the first look's owner refused", got)
	}
}
