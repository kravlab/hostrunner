package activation

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"syscall"

	"github.com/kravlab/hostrunner/internal/hostterm"
)

// EnvFile is the environment file of the runtime directory dir: beside
// dir, not in it, since the container mounts dir.
func EnvFile(dir string) string { return filepath.Clean(dir) + ".env" }

// RecordFile is the arm record of the runtime directory dir, beside it as
// EnvFile is.
func RecordFile(dir string) string { return filepath.Clean(dir) + ".arm.json" }

// writeFile replaces the file at path with data, owner-only (mode 0600),
// atomically: it writes a temporary file in the same directory and renames
// it over path, which replaces a symbolic link there rather than following
// it, so a reader sees the old content or the new, never a part.
func writeFile(path string, data []byte) (err error) {
	tmp, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+"-*")
	if err != nil {
		return fmt.Errorf("write %s: %w", hostterm.Display(path), err)
	}
	defer func() {
		if err != nil {
			_ = tmp.Close()
			_ = os.Remove(tmp.Name())
		}
	}()
	if _, err = tmp.Write(data); err != nil {
		return fmt.Errorf("write %s: %w", hostterm.Display(path), err)
	}
	if err = tmp.Chmod(0o600); err != nil {
		return fmt.Errorf("write %s: %w", hostterm.Display(path), err)
	}
	if err = tmp.Close(); err != nil {
		return fmt.Errorf("write %s: %w", hostterm.Display(path), err)
	}
	if err = os.Rename(tmp.Name(), path); err != nil {
		return fmt.Errorf("write %s: %w", hostterm.Display(path), err)
	}
	return nil
}

// readFile returns the content of the regular file at path, refusing a
// symbolic link there rather than following it, and anything but a
// regular file.
func readFile(path string) ([]byte, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", hostterm.Display(path), err)
	}
	defer f.Close()
	if info, err := f.Stat(); err != nil || !info.Mode().IsRegular() {
		return nil, fmt.Errorf("read %s: not a regular file", hostterm.Display(path))
	}
	data, err := io.ReadAll(f)
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", hostterm.Display(path), err)
	}
	return data, nil
}
