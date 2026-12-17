package activation_test

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"

	"github.com/kravlab/hostrunner/internal/activation"
	"github.com/kravlab/hostrunner/internal/protocol"
)

// A standing approvals file that is not there reads as no approvals.
func TestReadStandingOfAMissingFileIsEmpty(t *testing.T) {
	path := activation.StandingFile(filepath.Join(t.TempDir(), "rt"))
	got, err := activation.ReadStanding(path)
	if err != nil {
		t.Fatal(err)
	}
	want := activation.Standing{Version: 1}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("ReadStanding = %+v, want %+v", got, want)
	}
}

// An update that fails writes nothing: the file there was is as it was.
func TestUpdateStandingWritesNothingWhenTheUpdateFails(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "rt")
	path, lock := activation.StandingFile(dir), activation.StandingLockFile(dir)
	const before = `{"version":1,"last":2,"approvals":[]}`
	if err := os.WriteFile(path, []byte(before), 0o600); err != nil {
		t.Fatal(err)
	}
	failure := errors.New("refused")
	err := activation.UpdateStanding(lock, path, func(s *activation.Standing) error {
		s.Last = 9
		return failure
	})
	if !errors.Is(err, failure) {
		t.Errorf("UpdateStanding = %v, want %v", err, failure)
	}
	if data, err := os.ReadFile(path); err != nil || string(data) != before {
		t.Errorf("the standing file: %q, %v; want it unchanged", data, err)
	}
	other := filepath.Join(t.TempDir(), "rt.standing.json")
	if err := activation.UpdateStanding(lock, other, func(*activation.Standing) error { return failure }); err == nil {
		t.Error("UpdateStanding of a missing file with a failing update succeeded")
	}
	if _, err := os.Lstat(other); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the standing file: %v; want none written", err)
	}
}

// A symbolic link where the standing approvals belong is refused, not
// followed.
func TestReadStandingRefusesASymbolicLink(t *testing.T) {
	root := t.TempDir()
	target := filepath.Join(root, "target")
	if err := os.WriteFile(target, []byte(`{"version":1,"last":0,"approvals":[]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	path := activation.StandingFile(filepath.Join(root, "rt"))
	if err := os.Symlink(target, path); err != nil {
		t.Fatal(err)
	}
	if _, err := activation.ReadStanding(path); err == nil || errors.Is(err, os.ErrNotExist) {
		t.Errorf("ReadStanding of a symbolic link = %v, want a refusal", err)
	}
}

// Content that is not standing approvals of this version is an error naming
// the file.
func TestReadStandingRefusesInvalidContent(t *testing.T) {
	tests := []struct {
		name, content string
	}{
		{"invalid JSON", `{"version":`},
		{"unknown version", `{"version":2,"last":0,"approvals":[]}`},
		{"no version", `{"last":0,"approvals":[]}`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path := activation.StandingFile(filepath.Join(t.TempDir(), "rt"))
			if err := os.WriteFile(path, []byte(tt.content), 0o600); err != nil {
				t.Fatal(err)
			}
			_, err := activation.ReadStanding(path)
			if err == nil || !strings.Contains(err.Error(), path) {
				t.Errorf("ReadStanding = %v, want an error naming %s", err, path)
			}
		})
	}
}

// Updates that run at once, as the request processes and the approval
// session do, lose none: each sees the approvals of the one before it.
func TestUpdateStandingLosesNoConcurrentUpdate(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "rt")
	path, lock := activation.StandingFile(dir), activation.StandingLockFile(dir)
	const updates = 20
	var wg sync.WaitGroup
	errs := make(chan error, updates)
	for range updates {
		wg.Add(1)
		go func() {
			defer wg.Done()
			err := activation.UpdateStanding(lock, path, func(s *activation.Standing) error {
				s.Last++
				s.Approvals = append(s.Approvals, protocol.HeldApproval{
					Standing: protocol.Standing{N: s.Last, Argv: []string{"date"}, Cwd: "/work"},
				})
				return nil
			})
			errs <- err
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Error(err)
		}
	}
	got, err := activation.ReadStanding(path)
	if err != nil {
		t.Fatal(err)
	}
	if got.Last != updates || len(got.Approvals) != updates {
		t.Fatalf("last %d with %d approvals, want %d with %d", got.Last, len(got.Approvals), updates, updates)
	}
	seen := map[uint64]bool{}
	for _, a := range got.Approvals {
		seen[a.N] = true
	}
	if len(seen) != updates {
		t.Errorf("%d distinct approval numbers, want %d", len(seen), updates)
	}
}

// The approvals an update writes read back as written, from an owner-only
// file beside the runtime directory.
func TestUpdateStandingWritesApprovalsThatReadStandingReturns(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "rt")
	path, lock := activation.StandingFile(dir), activation.StandingLockFile(dir)
	if path != dir+".standing.json" || lock != dir+".standing.lock" {
		t.Fatalf("StandingFile, StandingLockFile = %s, %s", path, lock)
	}
	want := activation.Standing{
		Version: 1,
		Last:    7,
		Approvals: []protocol.HeldApproval{
			{
				Standing: protocol.Standing{N: 3, Argv: []string{"git", "push"}, Cwd: "/work/app", Guarded: true},
				Passes:   []protocol.PathPass{{Index: 1, Message: "outside the workspace"}},
			},
			{Standing: protocol.Standing{N: 7, Argv: []string{"date"}, Cwd: "/work"}},
		},
	}
	err := activation.UpdateStanding(lock, path, func(s *activation.Standing) error {
		s.Last = want.Last
		s.Approvals = append(s.Approvals, want.Approvals...)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if info, err := os.Stat(path); err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("the standing file: %v, %v; want mode 0600", info, err)
	}
	got, err := activation.ReadStanding(path)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("ReadStanding = %+v, want %+v", got, want)
	}
}
