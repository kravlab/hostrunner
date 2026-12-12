package activation

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"syscall"

	"github.com/kravlab/hostrunner/internal/atomicfile"
	"github.com/kravlab/hostrunner/internal/hostterm"
)

// EnvFile is the environment file of the runtime directory dir: beside
// dir, not in it, since the container mounts dir. The files beside a
// runtime directory (see RecordFile, RulesCopyFile) are named by one
// dir, its allow.Canonical path, by every caller (up, a request process and
// hostrunner allow), so that they agree on them whatever way dir, a
// symbolic link for one, is reached.
func EnvFile(dir string) string { return filepath.Clean(dir) + ".env" }

// RecordFile is the arm record of the runtime directory dir, beside it as
// EnvFile is.
func RecordFile(dir string) string { return filepath.Clean(dir) + ".arm.json" }

// writeFile replaces the file at path with data, owner-only (mode 0600),
// atomically: it writes a temporary file in the same directory and renames
// it over path, which replaces a symbolic link there rather than following
// it, so a reader sees the old content or the new, never a part.
func writeFile(path string, data []byte) error {
	err := atomicfile.Write(path, 0o600, func(w io.Writer) error {
		_, err := w.Write(data)
		return err
	})
	if err != nil {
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
	info, err := f.Stat()
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", hostterm.Display(path), err)
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("read %s: not a regular file", hostterm.Display(path))
	}
	data, err := io.ReadAll(f)
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", hostterm.Display(path), err)
	}
	return data, nil
}
