package activation_test

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/kravlab/hostrunner/internal/activation"
)

func TestFilesBesideTheRuntimeDir(t *testing.T) {
	for _, dir := range []string{"/run/user/1000/hostrunner/id", "/run/user/1000/hostrunner/id/"} {
		if got, want := activation.EnvFile(dir), "/run/user/1000/hostrunner/id.env"; got != want {
			t.Errorf("EnvFile(%q) = %q, want %q", dir, got, want)
		}
		if got, want := activation.RecordFile(dir), "/run/user/1000/hostrunner/id.arm.json"; got != want {
			t.Errorf("RecordFile(%q) = %q, want %q", dir, got, want)
		}
	}
}

func TestWriteEnvWritesNULTerminatedEntriesOwnerOnly(t *testing.T) {
	path := filepath.Join(t.TempDir(), "id.env")
	env := []string{"A=1", "B=x\ny=z", "EMPTY="}
	if err := activation.WriteEnv(path, env); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if want := "A=1\x00B=x\ny=z\x00EMPTY=\x00"; string(data) != want {
		t.Fatalf("env file %q, want %q", data, want)
	}
	if info, _ := os.Stat(path); info.Mode().Perm() != 0o600 {
		t.Fatalf("env file mode %v, want 0600", info.Mode().Perm())
	}
	got, err := activation.ReadEnv(path)
	if err != nil || !slices.Equal(got, env) {
		t.Fatalf("ReadEnv = %q, %v; want %q", got, err, env)
	}
}

func TestWriteEnvRefusesAnEntryWithANUL(t *testing.T) {
	path := filepath.Join(t.TempDir(), "id.env")
	if err := activation.WriteEnv(path, []string{"A=1\x00B=2"}); err == nil {
		t.Fatal("WriteEnv of an entry with a NUL succeeded")
	}
	if _, err := os.Lstat(path); !os.IsNotExist(err) {
		t.Fatalf("env file after a refused write: %v, want none", err)
	}
}

func TestReadEnvRefusesACutFileAndASymlink(t *testing.T) {
	dir := t.TempDir()
	cut := filepath.Join(dir, "cut.env")
	if err := os.WriteFile(cut, []byte("A=1\x00B=2"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got, err := activation.ReadEnv(cut); err == nil {
		t.Errorf("ReadEnv of a file not ending with a NUL = %q, want an error", got)
	}
	whole := filepath.Join(dir, "whole.env")
	if err := os.WriteFile(whole, []byte("A=1\x00"), 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "link.env")
	if err := os.Symlink(whole, link); err != nil {
		t.Fatal(err)
	}
	if got, err := activation.ReadEnv(link); err == nil {
		t.Errorf("ReadEnv through a symlink = %q, want an error", got)
	}
}

func TestWriteEnvReplacesASymlinkInsteadOfFollowingIt(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "target")
	if err := os.WriteFile(target, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "id.env")
	if err := os.Symlink(target, path); err != nil {
		t.Fatal(err)
	}
	if err := activation.WriteEnv(path, []string{"A=1"}); err != nil {
		t.Fatal(err)
	}
	if data, _ := os.ReadFile(target); string(data) != "keep" {
		t.Fatalf("symlink target now %q, want it untouched", data)
	}
	if info, err := os.Lstat(path); err != nil || !info.Mode().IsRegular() {
		t.Fatalf("env file: %v, %v; want a regular file", info, err)
	}
}

func TestReadEnvOfAnEmptyEnvironmentHasNoEntries(t *testing.T) {
	path := filepath.Join(t.TempDir(), "id.env")
	if err := activation.WriteEnv(path, nil); err != nil {
		t.Fatal(err)
	}
	if got, err := activation.ReadEnv(path); err != nil || len(got) != 0 {
		t.Fatalf("ReadEnv = %q, %v; want no entries", got, err)
	}
}
