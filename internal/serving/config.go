// Package serving is what serves the commands of a devcontainer on the
// host, as hostrunner's commands start it: the daemon of `hostrunner serve`
// and of a shared process (see Serve and SharedDaemon), the request process
// an activation socket starts for each connection (see ServeRequest), and
// the hub of an approval session for the request processes of an
// activation socket (see ApprovalHub). Each reads the arguments of
// `hostrunner serve` (see Prepare), which `up` passes to the daemon it
// starts and records for the request processes of its activation socket.
package serving

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"path/filepath"
	"time"

	"github.com/kravlab/hostrunner/internal/allow"
	"github.com/kravlab/hostrunner/internal/daemon"
	"github.com/kravlab/hostrunner/internal/settings"
	"github.com/kravlab/hostrunner/internal/watch"
)

// serveUsage is the usage of `hostrunner serve`, whose flags package
// settings names.
var serveUsage = "usage: hostrunner serve --socket <path> --workspace <host-path> " +
	"--container-workspace <path> [--watch] " + settings.Usage()

// queryTimeout bounds one docker/podman ps call; it is not a setting (see
// internal/settings).
const queryTimeout = 10 * time.Second

// WorkspaceFlags are the flags `up` and `serve` share.
type WorkspaceFlags struct {
	Workspace          string // workspace path on the host
	ContainerWorkspace string // the same workspace's path inside the container
}

// Register adds --workspace and --container-workspace to fs.
func (w *WorkspaceFlags) Register(fs *flag.FlagSet) {
	fs.StringVar(&w.Workspace, "workspace", "", "workspace directory on the host")
	fs.StringVar(&w.ContainerWorkspace, "container-workspace", "", "workspace directory inside the container")
}

// Absolute makes the host workspace path absolute against the current
// directory, so that `up` and the daemon it starts, which may run
// elsewhere, resolve the same rules file from it.
func (w *WorkspaceFlags) Absolute() error {
	abs, err := filepath.Abs(w.Workspace)
	if err != nil {
		return fmt.Errorf("--workspace: %w", err)
	}
	w.Workspace = abs
	return nil
}

// Config holds the settings of `hostrunner serve`, as Prepare makes them.
type Config struct {
	socket string // Unix socket to listen on
	WorkspaceFlags
	watch             bool        // exit once the armed container stops
	workspaceSettings string      // the workspace settings file, absolute (see settings.Flags.WorkspaceFile)
	version           string      // the build version the daemon reports
	allows            allow.Store // where a hand edit of the rules file is checked as allowed
	// environment is what its commands and secret sources run with; never
	// nil: the process's as parseServe sets it (see daemon.WithEnvironment).
	environment *daemon.Environment
	// runsIn is the process it runs in: ProcessOwn, ProcessShared once
	// newSharedDaemon made it, or ProcessPerRequest once prepareRequest made
	// it; its hello reports it, not the process setting (which the arm
	// compares).
	runsIn settings.Process
	// readsFrom lists the files beside the runtime directory a request
	// process reads its environment, arm record and rules from, and its
	// approval socket and standing approvals files, which no mount of the
	// armed container may reach and which prepareRequest sets (see
	// checkMounts); none for a daemon.
	readsFrom         []string
	settings.Settings // the daemon's settings
}

// parseServe parses the flags of `hostrunner serve`; the socket and both
// workspace paths are required. The settings no flag gives are resolved
// like `up` does, with getenv reading the environment, so a hand-started
// serve runs like one `up` starts; given all of them, as `up` does, it
// reads no other source. The workspace settings file, which a --watch
// daemon protects in its mount check, is named by the rule `up` follows
// (see settings.Flags.WorkspaceFile), so the one `up` passes with
// --workspace-settings. The allow store a hand edit of the rules file
// is checked in is the one allow.Open opens, as `up` checks.
func parseServe(args []string, getenv func(string) string, output io.Writer) (Config, error) {
	var cfg Config
	var sf settings.Flags
	fs := flag.NewFlagSet("serve", flag.ContinueOnError)
	fs.SetOutput(output)
	fs.StringVar(&cfg.socket, "socket", "", "Unix socket path to listen on")
	cfg.WorkspaceFlags.Register(fs)
	fs.BoolVar(&cfg.watch, "watch", false, "exit once the armed container stops")
	sf.Register(fs)
	if err := settings.ParseFlags(fs, args, serveUsage); err != nil {
		return cfg, err
	}
	if cfg.socket == "" || cfg.Workspace == "" || cfg.ContainerWorkspace == "" {
		return cfg, errors.New(serveUsage)
	}
	if err := cfg.WorkspaceFlags.Absolute(); err != nil {
		return cfg, err
	}
	s, err := sf.ResolveAsGiven(getenv, cfg.Workspace)
	if _, ok := errors.AsType[*settings.FlagError](err); ok {
		return cfg, fmt.Errorf("%w; %s", err, serveUsage)
	}
	if err != nil {
		return cfg, err
	}
	cfg.Settings = s
	cfg.runsIn = settings.ProcessOwn
	cfg.environment = daemon.ProcessEnvironment()
	if cfg.workspaceSettings, err = sf.WorkspaceFile(getenv, cfg.Workspace); err != nil {
		return cfg, err
	}
	if cfg.allows, err = allow.Open(getenv); err != nil {
		return cfg, err
	}
	return cfg, nil
}

// Prepare prepares the daemon of build version that args, the flags
// of `hostrunner serve`, describe: it parses them, resolving the settings
// with getenv and writing flag help to output, sets environment as the
// one the daemon runs its commands with, and finds the container runtimes
// its watch polls in it (see serveRuntimes). Both `serve` and a daemon of
// the shared process (see SharedDaemon) are prepared so.
func Prepare(
	args []string,
	getenv func(string) string,
	environment *daemon.Environment,
	output io.Writer,
	version string,
) (Config, []watch.Runtime, error) {
	cfg, err := parseServe(args, getenv, output)
	if err != nil {
		return Config{}, nil, err
	}
	cfg.environment = environment
	runtimes, err := serveRuntimes(cfg)
	if err != nil {
		return Config{}, nil, err
	}
	cfg.version = version
	return cfg, runtimes, nil
}

// serveRuntimes returns the container runtimes the watch of the daemon cfg
// describes polls, found in the PATH of its environment: none without
// watch, and an error with watch when there is neither docker nor podman.
func serveRuntimes(cfg Config) ([]watch.Runtime, error) {
	if !cfg.watch {
		return nil, nil
	}
	runtimes := watch.DetectIn(cfg.environment)
	if len(runtimes) == 0 {
		return nil, errors.New("--watch needs docker or podman in PATH")
	}
	return runtimes, nil
}
