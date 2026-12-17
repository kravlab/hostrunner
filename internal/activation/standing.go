package activation

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"

	"golang.org/x/sys/unix"

	"github.com/kravlab/hostrunner/internal/hostterm"
	"github.com/kravlab/hostrunner/internal/protocol"
)

// StandingVersion is the version of the standing approvals file.
const StandingVersion = 1

// StandingFile is the standing approvals file of the runtime directory dir,
// beside it as EnvFile is: with `process: per-request` no daemon keeps the
// standing approvals in memory, so they live here, owner-only and out of
// the container's reach.
func StandingFile(dir string) string { return filepath.Clean(dir) + ".standing.json" }

// StandingLockFile is the lock file of the standing approvals of the runtime
// directory dir, beside it as StandingFile is.
func StandingLockFile(dir string) string { return filepath.Clean(dir) + ".standing.lock" }

// Standing is the content of the standing approvals file.
type Standing struct {
	Version int `json:"version"`
	// Last is the last approval number given, standing or session, so that
	// numbers never repeat.
	Last uint64 `json:"last"`
	// Approvals are the standing approvals, oldest first, each with the
	// path-check failures the human saw and approved, as a hub tells a
	// request process of them (protocol.Held), so that the file and the
	// wire hold one shape; none is a session approval.
	Approvals []protocol.HeldApproval `json:"approvals"`
}

// ReadStanding returns the standing approvals at path. A file that is not
// there is no approvals: an empty Standing of StandingVersion.
func ReadStanding(path string) (Standing, error) {
	data, err := readFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return Standing{Version: StandingVersion}, nil
	}
	if err != nil {
		return Standing{}, err
	}
	var s Standing
	if err := json.Unmarshal(data, &s); err != nil {
		return Standing{}, fmt.Errorf("the standing approvals %s: %w", hostterm.Display(path), err)
	}
	if s.Version != StandingVersion {
		return Standing{}, fmt.Errorf(
			"the standing approvals %s: version %d, want %d",
			hostterm.Display(path),
			s.Version,
			StandingVersion,
		)
	}
	return s, nil
}

// UpdateStanding reads the standing approvals at path, calls update on
// them, and writes the result atomically, owner-only (see writeFile); what
// it wrote is what ReadStanding returns next. An error of update is
// returned and nothing is written. It holds an exclusive lock on the file
// at lockPath, created owner-only, from the read to the write, so that
// updates of different processes lose none of each other.
func UpdateStanding(lockPath, path string, update func(*Standing) error) error {
	lock, err := os.OpenFile(lockPath, os.O_RDWR|os.O_CREATE|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0o600)
	if err != nil {
		return fmt.Errorf("lock %s: %w", hostterm.Display(lockPath), err)
	}
	defer lock.Close()
	if err := unix.Flock(int(lock.Fd()), unix.LOCK_EX); err != nil {
		return fmt.Errorf("lock %s: %w", hostterm.Display(lockPath), err)
	}
	s, err := ReadStanding(path)
	if err != nil {
		return err
	}
	if err := update(&s); err != nil {
		return err
	}
	s.Version = StandingVersion
	data, err := json.Marshal(s)
	if err != nil {
		return fmt.Errorf("the standing approvals %s: %w", hostterm.Display(path), err)
	}
	return writeFile(path, data)
}
