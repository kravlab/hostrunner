package activation_test

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/kravlab/hostrunner/internal/activation"
)

func TestRemoveFilesRemovesTheFilesBesideTheRuntimeDirOnly(t *testing.T) {
	root := t.TempDir()
	dir, other := filepath.Join(root, "a"), filepath.Join(root, "b")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	mine := []string{
		activation.EnvFile(dir), activation.RecordFile(dir), activation.RulesCopyFile(dir),
		activation.StandingFile(dir), activation.StandingLockFile(dir),
	}
	others := []string{
		other + ".env", other + ".arm.json", other + ".rules.yaml",
		other + ".standing.json", other + ".standing.lock", dir + ".other",
	}
	for _, name := range append(append([]string{}, mine...), others...) {
		if err := os.WriteFile(name, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := activation.RemoveFiles(dir); err != nil {
		t.Fatalf("RemoveFiles: %v", err)
	}
	for _, name := range mine {
		if _, err := os.Lstat(name); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s: %v; want it removed", name, err)
		}
	}
	for _, name := range append(others, dir) {
		if _, err := os.Lstat(name); err != nil {
			t.Errorf("%s: %v; want it left", name, err)
		}
	}
}

func TestRemoveFilesIgnoresMissingFiles(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "a")
	if err := activation.RemoveFiles(dir); err != nil {
		t.Errorf("RemoveFiles with no files: %v", err)
	}
	// Only the arm record is there.
	if err := os.WriteFile(activation.RecordFile(dir), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := activation.RemoveFiles(dir); err != nil {
		t.Errorf("RemoveFiles with the arm record only: %v", err)
	}
	if _, err := os.Lstat(activation.RecordFile(dir)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("arm record: %v; want it removed", err)
	}
}

// A symbolic link where a file belongs is removed, and what it points to
// is left.
func TestRemoveFilesRemovesASymbolicLinkWithoutFollowingIt(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "a")
	target := filepath.Join(root, "target")
	if err := os.WriteFile(target, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, activation.EnvFile(dir)); err != nil {
		t.Fatal(err)
	}
	if err := activation.RemoveFiles(dir); err != nil {
		t.Fatalf("RemoveFiles: %v", err)
	}
	if _, err := os.Lstat(activation.EnvFile(dir)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("environment file link: %v; want it removed", err)
	}
	if data, err := os.ReadFile(target); err != nil || string(data) != "keep" {
		t.Errorf("target of the link: %q, %v; want it left", data, err)
	}
}

func TestRemoveFilesNamesTheFileItCannotRemoveAndRemovesTheRest(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "a")
	// A directory with a file in it where the arm record belongs cannot be
	// removed as a file.
	stuck := activation.RecordFile(dir)
	if err := os.MkdirAll(stuck, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stuck, "x"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(activation.RulesCopyFile(dir), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	err := activation.RemoveFiles(dir)
	if err == nil || !strings.Contains(err.Error(), stuck) {
		t.Errorf("RemoveFiles = %v, want an error naming %s", err, stuck)
	}
	if _, err := os.Lstat(activation.RulesCopyFile(dir)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("copy of the rules: %v; want it removed all the same", err)
	}
}
