// Package mountns tells whether two processes share a mount namespace,
// for diagnosis only: callers treat any error as "unknown".
//
// The namespace links in /proc/<pid>/ns are compared first. A process
// that cannot read a link (a non-root one asking about a root process)
// can still read /proc/<pid>/mountinfo; every mount namespace holds its
// own copies of its mounts with their own mount IDs, so the mount ID of
// the root mount tells the namespaces apart.
package mountns

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// procFS reads process information below a proc filesystem root.
type procFS struct {
	root string
}

// Same reports whether processes a and b are in the same mount namespace.
// It returns an error when neither the namespace links nor the mountinfo
// files allow the comparison.
func Same(a, b int) (bool, error) {
	return procFS{root: "/proc"}.same(a, b)
}

// same reports whether processes a and b are in the same mount namespace:
// by the namespace links when both can be read, otherwise by the root
// mount IDs. When both ways fail, the error wraps both causes.
func (p procFS) same(a, b int) (bool, error) {
	fa, errA := os.Stat(p.nsLink(a))
	fb, errB := os.Stat(p.nsLink(b))
	if errA == nil && errB == nil {
		return os.SameFile(fa, fb), nil
	}
	nsErr := errors.Join(errA, errB)

	ida, err := p.rootMountID(a)
	if err != nil {
		return false, errors.Join(nsErr, err)
	}
	idb, err := p.rootMountID(b)
	if err != nil {
		return false, errors.Join(nsErr, err)
	}
	return ida == idb, nil
}

// nsLink returns the path of the mount namespace link of process pid.
func (p procFS) nsLink(pid int) string {
	return filepath.Join(p.root, strconv.Itoa(pid), "ns", "mnt")
}

// rootMountID returns the mount ID of the root mount of process pid: the
// last mountinfo line whose mount point is "/", because a later mount at
// the same point covers an earlier one. It fails when the file cannot be
// read, a line is malformed (fewer than five fields, or a mount ID that is
// not a number), or no line mounts "/".
func (p procFS) rootMountID(pid int) (string, error) {
	path := filepath.Join(p.root, strconv.Itoa(pid), "mountinfo")
	data, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	id := ""
	for line := range strings.Lines(string(data)) {
		fields := strings.Fields(line)
		if len(fields) == 0 {
			continue
		}
		if len(fields) < 5 {
			return "", fmt.Errorf("%s: malformed line %q", path, strings.TrimSpace(line))
		}
		if _, err := strconv.Atoi(fields[0]); err != nil {
			return "", fmt.Errorf("%s: malformed mount id in line %q", path, strings.TrimSpace(line))
		}
		// Octal escapes (proc(5)) never turn another string into "/",
		// so the raw field is compared.
		if fields[4] == "/" {
			id = fields[0]
		}
	}
	if id == "" {
		return "", fmt.Errorf("%s: no root mount", path)
	}
	return id, nil
}
