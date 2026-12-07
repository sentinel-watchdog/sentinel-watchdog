// Package fstrust holds the checks on files and directories that a root
// daemon trusts: configuration it reads and state it writes. Whoever can
// write one of them, or a directory on the way to it, could choose what
// sentineld does, so ownership and write bits are checked on every
// directory a path goes through (D-070, ADR-0011).
package fstrust

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
)

// maxLinkHops bounds how many symbolic links Resolve follows in one path,
// and CheckLink in a row.
const maxLinkHops = 8

// CheckOwnership requires a file or directory the daemon trusts to be owned
// by root or by the user running sentineld (euid), and not writable by
// group or others. Otherwise another local user could change what a root
// daemon reads or writes (ADR-0015 rule 8, ADR-0011).
func CheckOwnership(info fs.FileInfo, euid int) error {
	if perm := info.Mode().Perm(); perm&0o022 != 0 {
		return fmt.Errorf("is writable by group or others (mode %04o); remove the write bits with chmod go-w", perm)
	}
	return checkOwner(info, euid)
}

// Resolve resolves the absolute path dir like filepath.EvalSymlinks,
// one component at a time, and applies the ancestor rule to every
// directory it looks into: the parents of the written path, every
// directory a symbolic link leads through, and the final directory. A
// directory writable by group or others is accepted only with
// the sticky bit (such as /tmp), where other users cannot rename or
// replace entries they do not own. Without these checks, whoever can write
// one of those directories could swap a link or a directory and choose
// what the root daemon reads or writes. The caller still checks the final
// directory strictly (CheckOwnership) on its opened descriptor.
func Resolve(dir string, euid int) (string, error) {
	return resolve(dir, euid, osLookup{})
}

// lookup is how resolve reads the file system. It isolates the directory
// entries, so that a test can change one between two looks at it, as a
// local user racing sentineld would (review 3e-6b, re-review R1).
type lookup interface {
	Lstat(name string) (fs.FileInfo, error)
	Readlink(name string) (string, error)
}

// osLookup is the real file system.
type osLookup struct{}

func (osLookup) Lstat(name string) (fs.FileInfo, error) { return os.Lstat(name) }
func (osLookup) Readlink(name string) (string, error)   { return os.Readlink(name) }

func resolve(dir string, euid int, fsys lookup) (string, error) {
	resolved := "/"
	// Not cleaned: "link/.." must go back from where the link leads, not
	// from the link's own directory (review 3b-2 R2). The loop below
	// gives "", "." and ".." their file-system meaning.
	pending := strings.Split(dir, "/")
	links := 0
	for len(pending) > 0 {
		name := pending[0]
		pending = pending[1:]
		switch name {
		case "", ".":
			continue
		case "..":
			// Looking up ".." looks into the current directory too.
			if err := checkParentDir(fsys, resolved, euid); err != nil {
				return "", err
			}
			resolved = filepath.Dir(resolved)
			continue
		}
		if err := checkParentDir(fsys, resolved, euid); err != nil {
			return "", err
		}
		next := filepath.Join(resolved, name)
		info, err := fsys.Lstat(next)
		if err != nil {
			return "", err
		}
		if info.Mode()&fs.ModeSymlink == 0 {
			if !info.IsDir() {
				return "", fmt.Errorf("%s is not a directory", next)
			}
			// Its owner, from this same look (F3, 3e-6b): owned by another
			// user, it could be swapped by that user (a sticky parent stops
			// only the others) for a link root would follow or a FIFO an
			// open would block on. Owned by root or euid in a parent that is
			// checked too, nobody else can replace it, so the caller's open
			// by name finds what was checked. Its write bits stay the
			// caller's strict check (CheckOwnership), with its message.
			if err := checkOwner(info, euid); err != nil {
				return "", fmt.Errorf("directory %s %w", next, err)
			}
			resolved = next
			continue
		}
		if err := checkOwner(info, euid); err != nil {
			return "", fmt.Errorf("symbolic link %s %w", next, err)
		}
		if links++; links > maxLinkHops {
			return "", fmt.Errorf("more than %d symbolic links in %s", maxLinkHops, dir)
		}
		target, err := fsys.Readlink(next)
		if err != nil {
			return "", err
		}
		if filepath.IsAbs(target) {
			resolved = "/"
		}
		pending = append(strings.Split(target, "/"), pending...)
	}
	return resolved, nil
}

// checkParentDir applies the ancestor rule to directory dir.
func checkParentDir(fsys lookup, dir string, euid int) error {
	info, err := fsys.Lstat(dir)
	if err != nil {
		return err
	}
	if err := checkAncestor(info, euid); err != nil {
		return fmt.Errorf("parent directory %s %w", dir, err)
	}
	return nil
}

// checkAncestor applies the ancestor rule to one directory or link.
func checkAncestor(info fs.FileInfo, euid int) error {
	// A symbolic link's own mode is always 0777 and means nothing: who can
	// replace it is decided by its parent, which is checked too.
	isLink := info.Mode()&fs.ModeSymlink != 0
	writable := info.Mode().Perm()&0o022 != 0
	if !isLink && writable && info.Mode()&fs.ModeSticky == 0 {
		return fmt.Errorf("is writable by group or others (mode %04o) without the sticky bit", info.Mode().Perm())
	}
	return checkOwner(info, euid)
}

// checkOwner requires info to be owned by root or by euid. Without owner
// information the check fails: the daemon runs on Linux, where it is
// always available, and a missing check must not look like a pass.
func checkOwner(info fs.FileInfo, euid int) error {
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return errors.New("has no owner information on this platform")
	}
	if uid := int(st.Uid); uid != 0 && uid != euid {
		return fmt.Errorf("is owned by uid %d; it must be owned by root or by the user running sentineld (uid %d)", uid, euid)
	}
	return nil
}

// CheckLink allows name in r to be a symbolic link only when it names an
// entry of the same directory (a single path component, such as
// alpha.yaml -> alpha-v2.yaml), following up to maxLinkHops links. A
// target in another directory would make that directory part of the
// trusted path without checking it. A missing name is reported as
// fs.ErrNotExist.
func CheckLink(r *os.Root, name string) error {
	for range maxLinkHops {
		info, err := r.Lstat(name)
		if err != nil {
			return err
		}
		if info.Mode()&fs.ModeSymlink == 0 {
			return nil
		}
		target, err := r.Readlink(name)
		if err != nil {
			return err
		}
		if target == "." || target == ".." || strings.ContainsRune(target, '/') {
			return fmt.Errorf("is a symbolic link to %q; a link may only name an entry of its own directory", target)
		}
		name = target
	}
	return fmt.Errorf("more than %d symbolic links in a row", maxLinkHops)
}
