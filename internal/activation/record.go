package activation

import (
	"encoding/json"
	"fmt"
	"time"

	"github.com/kravlab/hostrunner/internal/hostterm"
	"github.com/kravlab/hostrunner/internal/protocol"
	"github.com/kravlab/hostrunner/internal/settings"
)

// RecordVersion is the version of the arm record format WriteRecord
// writes and ReadRecord reads.
const RecordVersion = 1

// Record is the arm record of a runtime directory with process:
// per-request (see RecordFile): the arm `up` gives its activation socket,
// for the request processes it starts, which have no daemon to receive
// it. Its JSON form is, for example:
//
//	{"version":1,"armed_at":"2026-12-12T10:11:12.123456789Z","rules_digest":"…",
//	 "rules":"<base64>","settings":{"process":"per-request",…},"serve_args":["--socket",…],
//	 "workspace":"/home/u/app","container_workspace":"/workspaces/app","build_version":"v1.2.3"}
type Record struct {
	// Version is RecordVersion; WriteRecord sets it.
	Version int `json:"version"`
	// ArmedAt is when up armed, RFC 3339 with nanoseconds: the start-time
	// rule picks the armed containers by it.
	ArmedAt time.Time `json:"armed_at"`
	// RulesDigest is the digest of the rules up armed with.
	RulesDigest string `json:"rules_digest"`
	// Rules is the content of the rules up armed with, of RulesDigest
	// (none for a missing rules file), which request processes that do
	// not reread the rules file (reread: false) serve, as a daemon serves
	// the rules it loaded (see rules.FromContent).
	Rules []byte `json:"rules,omitempty"`
	// Settings are the daemon settings up armed with, by key name, as
	// settings.Settings.ArmSettings returns them, process included.
	Settings map[string]string `json:"settings"`
	// ServeArgs are the arguments `hostrunner serve` would get after the
	// subcommand to serve as a daemon of this up: the workspace, the
	// container workspace, the socket, --watch and every setting serve
	// takes as its flag.
	ServeArgs []string `json:"serve_args"`
	// Workspace is the workspace folder on the host of the up that armed.
	Workspace string `json:"workspace"`
	// ContainerWorkspace is the same folder inside the container.
	ContainerWorkspace string `json:"container_workspace"`
	// BuildVersion is the build version of the hostrunner of the up that
	// armed, as `hostrunner version` prints it; none (empty) leaves the
	// key out.
	BuildVersion string `json:"build_version,omitempty"`
}

// WriteRecord writes r, its Version set to RecordVersion, to the arm
// record at path as one line of JSON, replacing the file atomically,
// owner-only (see writeFile).
func WriteRecord(path string, r Record) error {
	r.Version = RecordVersion
	data, err := json.Marshal(r)
	if err != nil {
		return fmt.Errorf("arm record %s: %w", hostterm.Display(path), err)
	}
	return writeFile(path, append(data, '\n'))
}

// ReadRecord reads the arm record at path, as WriteRecord wrote it; a
// record of another version is an error.
func ReadRecord(path string) (Record, error) {
	data, err := readFile(path)
	if err != nil {
		return Record{}, err
	}
	var r Record
	if err := json.Unmarshal(data, &r); err != nil {
		return Record{}, fmt.Errorf("arm record %s: %w", hostterm.Display(path), err)
	}
	if r.Version != RecordVersion {
		return Record{}, fmt.Errorf("arm record %s has version %d, want %d", hostterm.Display(path), r.Version, RecordVersion)
	}
	return r, nil
}

// DaemonInfo is what r says of its activation socket, as a daemon says it
// of itself (see protocol.DaemonInfo): the approval protocol version of
// this hostrunner, its workspaces, its build version, the process
// per-request, and the rules file, the rereading and the daemon settings
// it armed with (by their key names, which carry the container selector a
// restart keeps).
func (r Record) DaemonInfo() protocol.DaemonInfo {
	return protocol.DaemonInfo{
		Version:            protocol.ApprovalVersion,
		Workspace:          r.Workspace,
		ContainerWorkspace: r.ContainerWorkspace,
		BuildVersion:       r.BuildVersion,
		Process:            string(settings.ProcessPerRequest),
		RulesFile:          r.Settings[settings.RulesFileKey],
		Rereads:            r.Settings[settings.RereadKey] == "true",
		NoReread:           r.Settings[settings.RereadKey] == "false",
		Settings:           r.Settings,
	}
}
