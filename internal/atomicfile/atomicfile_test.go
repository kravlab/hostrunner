package atomicfile_test

import (
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/kravlab/hostrunner/internal/atomicfile"
)

// writeString returns a write callback that writes s.
func writeString(s string) func(io.Writer) error {
	return func(w io.Writer) error {
		_, err := io.WriteString(w, s)
		return err
	}
}

func TestWriteWritesTheContentWithTheMode(t *testing.T) {
	path := filepath.Join(t.TempDir(), "file")
	if err := atomicfile.Write(path, 0o640, writeString("content")); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil || string(data) != "content" {
		t.Fatalf("content = %q, %v; want %q", data, err, "content")
	}
	if info, _ := os.Stat(path); info.Mode().Perm() != 0o640 {
		t.Fatalf("mode %v, want 0640", info.Mode().Perm())
	}
}

func TestWriteReplacesASymlinkInsteadOfFollowingIt(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "target")
	if err := os.WriteFile(target, []byte("untouched"), 0o600); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "link")
	if err := os.Symlink(target, path); err != nil {
		t.Fatal(err)
	}
	if err := atomicfile.Write(path, 0o600, writeString("new")); err != nil {
		t.Fatal(err)
	}
	if info, err := os.Lstat(path); err != nil || !info.Mode().IsRegular() {
		t.Fatalf("path is %v, %v; want a regular file", info, err)
	}
	if data, _ := os.ReadFile(path); string(data) != "new" {
		t.Fatalf("content of path = %q, want %q", data, "new")
	}
	if data, _ := os.ReadFile(target); string(data) != "untouched" {
		t.Fatalf("content of the symlink's target = %q, want it untouched", data)
	}
}

// names returns the names of the entries of dir.
func names(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, e := range entries {
		got = append(got, e.Name())
	}
	return got
}

func TestWriteWithAFailingCallbackLeavesNoTemporaryFileAndTheOriginal(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "file")
	if err := os.WriteFile(path, []byte("original"), 0o600); err != nil {
		t.Fatal(err)
	}
	boom := errors.New("boom")
	err := atomicfile.Write(path, 0o600, func(w io.Writer) error {
		_, _ = io.WriteString(w, "partial")
		return boom
	})
	if !errors.Is(err, boom) {
		t.Fatalf("Write = %v, want the error of the callback", err)
	}
	if data, _ := os.ReadFile(path); string(data) != "original" {
		t.Fatalf("content = %q, want the original", data)
	}
	if got := names(t, dir); !slices.Equal(got, []string{"file"}) {
		t.Fatalf("directory holds %v, want only file", got)
	}
}

func TestWriteWithAFailingRenameLeavesNoTemporaryFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "occupied")
	if err := os.Mkdir(path, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := atomicfile.Write(path, 0o600, writeString("new")); err == nil {
		t.Fatal("Write over a directory succeeded, want an error")
	}
	if got := names(t, dir); !slices.Equal(got, []string{"occupied"}) {
		t.Fatalf("directory holds %v, want only occupied", got)
	}
}

func TestCreateTempReturnsTheFileInTheDirectoryWithTheContentAndMode(t *testing.T) {
	dir := t.TempDir()
	path, err := atomicfile.CreateTemp(dir, ".temp-*", 0o640, writeString("content"))
	if err != nil {
		t.Fatal(err)
	}
	if filepath.Dir(path) != dir || !strings.HasPrefix(filepath.Base(path), ".temp-") {
		t.Fatalf("path %q, want a file named .temp-* in %q", path, dir)
	}
	if data, err := os.ReadFile(path); err != nil || string(data) != "content" {
		t.Fatalf("content = %q, %v; want %q", data, err, "content")
	}
	if info, _ := os.Stat(path); info.Mode().Perm() != 0o640 {
		t.Fatalf("mode %v, want 0640", info.Mode().Perm())
	}
}

func TestCreateTempWithAFailingCallbackLeavesNoFile(t *testing.T) {
	dir := t.TempDir()
	boom := errors.New("boom")
	path, err := atomicfile.CreateTemp(dir, ".temp-*", 0o600, func(w io.Writer) error {
		_, _ = io.WriteString(w, "partial")
		return boom
	})
	if !errors.Is(err, boom) || path != "" {
		t.Fatalf("CreateTemp = %q, %v; want no path and the error of the callback", path, err)
	}
	if got := names(t, dir); len(got) != 0 {
		t.Fatalf("directory holds %v, want it empty", got)
	}
}

func TestWriteReplacesAnExistingFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(path, []byte("old content, longer"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := atomicfile.Write(path, 0o600, writeString("new")); err != nil {
		t.Fatal(err)
	}
	if data, _ := os.ReadFile(path); string(data) != "new" {
		t.Fatalf("content = %q, want %q", data, "new")
	}
	if info, _ := os.Stat(path); info.Mode().Perm() != 0o600 {
		t.Fatalf("mode %v, want 0600", info.Mode().Perm())
	}
}

func TestWriteInAMissingDirectoryFailsNamingTheCause(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "missing")
	err := atomicfile.Write(filepath.Join(dir, "file"), 0o600, writeString("x"))
	if !errors.Is(err, fs.ErrNotExist) || !strings.Contains(err.Error(), dir) {
		t.Fatalf("Write = %v, want an error that is fs.ErrNotExist and names %s", err, dir)
	}
}
