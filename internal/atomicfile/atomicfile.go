// Package atomicfile writes files so that a reader sees the old content or
// the new, never a part: it writes a temporary file in the directory of the
// target, sets its mode, and renames it into place.
//
// Its functions return the errors of the operating system and of the write
// callback as they are, for the caller to give context.
package atomicfile

import (
	"io"
	"io/fs"
	"os"
	"path/filepath"
)

// CreateTemp creates a new file in dir, its name made from pattern as
// os.CreateTemp makes it, writes its content with write, sets its mode to
// perm and closes it. It returns the path of the file, for the caller to
// rename into place, possibly later. When any step fails it closes and
// removes the file.
func CreateTemp(dir, pattern string, perm fs.FileMode, write func(io.Writer) error) (path string, err error) {
	f, err := os.CreateTemp(dir, pattern)
	if err != nil {
		return "", err
	}
	defer func() {
		if err != nil {
			_ = f.Close()
			_ = os.Remove(f.Name())
		}
	}()
	if err = write(f); err != nil {
		return "", err
	}
	if err = f.Chmod(perm); err != nil {
		return "", err
	}
	if err = f.Close(); err != nil {
		return "", err
	}
	return f.Name(), nil
}

// Write replaces the file at path with a file of the mode perm and the
// content write writes to it: it creates a temporary file in the directory
// of path (see CreateTemp) and renames it over path, which replaces a
// symbolic link there rather than following it. When any step fails it
// removes the temporary file and leaves path as it was.
func Write(path string, perm fs.FileMode, write func(io.Writer) error) error {
	tmp, err := CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+"-*", perm, write)
	if err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}
