// Command hostrunner is the host side of hostrun: it runs commands sent by
// the hostrun client from inside a devcontainer.
//
// Usage:
//
//	hostrunner up [--restart [--kill | --wait]] --dir <runtime-dir>
//	    --workspace <host-path> --container-workspace <path> [settings]
//	hostrunner serve --socket <path> --workspace <host-path> --container-workspace <path>
//	    [--watch] [settings]
//	hostrunner shared --socket <path> [--ready-timeout <duration>]
//	hostrunner test [--settings <path>] [--workspace-settings <path>] [--rules-file <path>]
//	    [--] <command> [args...]
//	hostrunner allow [<workspace>]
//	hostrunner deny [<workspace>]
//	hostrunner approve [--dir <runtime-dir>] [settings]
//	hostrunner stop [--dir <runtime-dir> | --all | --choose] [--kill | --wait] [settings]
//	hostrunner restart [--dir <runtime-dir> | --all | --choose] [--kill | --wait] [settings]
//	hostrunner update [--check]
//	hostrunner instructions [--append [<path>]]
//	hostrunner version
//
// `up` is meant for devcontainer's initializeCommand: it installs the client
// into the runtime directory and adds the daemon to the shared process of
// its build (process: shared, the default), starting a detached `shared` in
// the runtime root first when none listens on its control socket there or
// the one listening is ending, under a lock there, so that concurrent ups
// of one build start one process (see internal/launch); the process runs
// each daemon it is asked for as serve would, and ends with the last, or
// when its first is not added within --ready-timeout, what remains of up's
// ready_timeout as up starts it (see internal/shared). With process: own it
// starts a detached `serve --watch` there instead, which exits by itself
// once its armed container stops. With process: per-request it starts no
// daemon: the user service manager holds the socket, and the template
// service it runs for each connection runs the hidden `hostrunner request
// --runtime-dir <runtime-dir>`, which serves that one connection as a
// daemon would (see runRequest); only that service runs it, so usage does
// not name it. With --restart it replaces a daemon
// already serving it. `stop` stops a daemon, or an activation socket, from
// the host, the one serving the current directory by default, asking what
// becomes of the commands, or the requests, it runs unless --kill or
// --wait says, and removes what `up` left of an activation socket;
// `restart` then starts a new one for it, as `up` would now (see
// internal/stop). `test` runs the Rules test: whether the rules file
// `up` would use with the current directory as the workspace (default
// .devcontainer/hostrunner-rules.yaml) allows a command; it exits 0 when it
// does, 126 when it does not, and 1 on any error. `allow` is what a human on
// the host runs to trust a workspace's rules: `up` starts a daemon only for
// rules and settings so allowed, and an `up` refused records what it asked
// for (the rules file, its digest and the daemon settings the allow covers)
// in $XDG_DATA_HOME/hostrunner/allow; `allow` allows exactly that request
// once the rules file still has that digest and prints what it allowed;
// without a request it allows nothing and fails, telling to start the
// container first.
// Each runtime directory of a workspace keeps only its latest allow, and
// `deny` removes those of every runtime directory, damaged allow files
// included, with a warning naming each of these; the workspace is the
// current directory unless one is named (see internal/allow).
// `update` switches the versioned install
// of hostrunner and hostrun to the latest release (see internal/update).
// `version` prints the module version Go stamped into the binary (see
// buildVersion). `approve` runs an approval session in a host terminal: it
// serves the daemon of the runtime directory, or one chosen from the list
// of daemons, showing each approval request and sending the human's
// answer (see internal/approval). `instructions` prints the instructions
// for agents working with hostrun, or with --append adds them to a file,
// AGENTS.md by default (see internal/instructions).
//
// The settings of `up` and `serve` are [--settings <path>]
// [--workspace-settings <path>] [--startup-timeout <duration>]
// [--grace <duration>] [--reread | --no-reread]; a setting no flag gives
// comes from its HOSTRUNNER_* variable, the workspace settings file
// (<workspace>/.devcontainer/hostrunner.yaml unless --workspace-settings
// or HOSTRUNNER_WORKSPACE_SETTINGS names another), the host settings file
// ($XDG_CONFIG_HOME/hostrunner/settings.yaml unless --settings or
// HOSTRUNNER_SETTINGS names another; its section for the workspace, then
// its common part) or the default (see internal/settings). `up` resolves
// them and starts the daemon with every one as a flag. The settings of
// `stop` and `restart` are [--settings <path>] [--runtime-root <path>]
// [--stop-timeout <duration>], those of `approve` [--settings <path>]
// [--runtime-root <path>] [--approve-tail-lines <integer>]; a setting no
// flag gives comes from its HOSTRUNNER_* variable, the common part of the
// host settings file or the default. `up` takes [--stop-timeout
// <duration>] too, read from the same sources, for what it stops before
// it starts a daemon. `restart` resolves the new daemon's settings as
// `up` does, for the old daemon's workspace, also taking
// [--workspace-settings <path>] and [--rules-file <path>] (not with
// --all).
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"slices"
	"syscall"
	"time"

	"golang.org/x/sys/unix"

	"github.com/kravlab/hostrunner/internal/activation"
	"github.com/kravlab/hostrunner/internal/allow"
	"github.com/kravlab/hostrunner/internal/approval"
	"github.com/kravlab/hostrunner/internal/daemon"
	"github.com/kravlab/hostrunner/internal/hostterm"
	"github.com/kravlab/hostrunner/internal/instructions"
	"github.com/kravlab/hostrunner/internal/launch"
	"github.com/kravlab/hostrunner/internal/serving"
	"github.com/kravlab/hostrunner/internal/settings"
	"github.com/kravlab/hostrunner/internal/shared"
	"github.com/kravlab/hostrunner/internal/stop"
	"github.com/kravlab/hostrunner/internal/transport"
	"github.com/kravlab/hostrunner/internal/update"
	"github.com/kravlab/hostrunner/internal/watch"
)

const (
	usage             = "usage: hostrunner up|serve|shared|test|allow|deny|approve|stop|restart|update|instructions|version [flags]; see `hostrunner <command> -h`"
	sharedUsage       = "usage: hostrunner shared --socket <path> [--ready-timeout <duration>]"
	allowUsage        = "usage: hostrunner allow [<workspace>]"
	denyUsage         = "usage: hostrunner deny [<workspace>]"
	updateUsage       = "usage: hostrunner update [--check]"
	instructionsUsage = "usage: hostrunner instructions [--append [<path>]]"
	versionUsage      = "usage: hostrunner version"
)

// The usages of the commands with settings, whose flags package settings
// names.
var (
	upUsage      = "usage: hostrunner up [--restart [--kill | --wait]] " + settings.UpUsage() + " --dir <runtime-dir> --workspace <host-path> --container-workspace <path>"
	testUsage    = "usage: hostrunner test " + settings.RulesFileUsage() + " [--] <command> [args...]"
	stopUsage    = "usage: hostrunner stop [--dir <runtime-dir> | --all | --choose] [--kill | --wait] " + settings.StopUsage()
	restartUsage = "usage: hostrunner restart [--dir <runtime-dir> | --all | --choose] [--kill | --wait] " + settings.RestartUsage()
	approveUsage = "usage: hostrunner approve [--dir <runtime-dir>] " + settings.ApproveUsage()
)

// errNoRuntimeRoot is the error of stop, restart and approve given no
// runtime directory when no source gives a runtime root and
// XDG_RUNTIME_DIR, its default, is unset.
var errNoRuntimeRoot = errors.New("XDG_RUNTIME_DIR is not set: give the runtime root with --runtime-root, HOSTRUNNER_RUNTIME_ROOT or runtime_root in the host settings file, or the runtime directory with --dir")

// updateTimeout bounds `update`'s version lookup and downloads; it is not
// a setting (see internal/settings).
const updateTimeout = 5 * time.Minute

// main runs hostrunner with the command-line arguments, prints an error to
// stderr, and exits with the code the error selects.
func main() {
	if err := run(os.Args[1:], os.Stdout, os.Stderr); err != nil {
		fmt.Fprintf(os.Stderr, "hostrunner: %v\n", err)
		os.Exit(exitCode(err))
	}
}

// exitError is an error that makes hostrunner exit with code instead of 1.
type exitError struct {
	code int
	err  error
}

// Error returns the message of the wrapped error.
func (e *exitError) Error() string { return e.err.Error() }

// Unwrap returns the wrapped error.
func (e *exitError) Unwrap() error { return e.err }

// exitCode is the code hostrunner exits with after run returned err: 0 for
// nil, the code of an exitError, and 1 for any other error.
func exitCode(err error) int {
	if err == nil {
		return 0
	}
	if e, ok := errors.AsType[*exitError](err); ok {
		return e.code
	}
	return 1
}

// run dispatches the subcommand in args; stdout receives `version`'s,
// `update`'s, `instructions`', `allow`'s and `deny`'s output and the
// approval session, which reads the human's answers from stdin; stderr
// flag help, the daemon's log or the shared process's, a request
// process's errors, the Rules test's
// verdict, the warning of `allow` and the questions of `instructions
// --append`, answered on stdin.
// The caller prints a returned error; see exitCode for the exit code.
func run(args []string, stdout, stderr io.Writer) error {
	if len(args) == 0 {
		return errors.New(usage)
	}
	ctx, release := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer release()
	version := buildVersion(debug.ReadBuildInfo())
	switch args[0] {
	case "up":
		exe, err := os.Executable()
		if err != nil {
			return err
		}
		// The service must run the version directory's executable, not the
		// current link; same as runUpdate.
		if exe, err = filepath.EvalSymlinks(exe); err != nil {
			return err
		}
		cfg, err := parseUp(args[1:], exe, os.Getenv, stderr)
		if err != nil {
			return err
		}
		hostterm.WarnIgnoredRules(stderr, cfg.ignored, cfg.launch.RulesFile)
		cfg.launch.BuildVersion = version
		if !cfg.restart {
			return launch.Up(ctx, cfg.launch)
		}
		sctx, commands, releaseSignals := stopCommands(stop.Commands{Answer: cfg.answer, StopTimeout: cfg.launch.StopTimeout})
		defer releaseSignals()
		return stop.UpRestart(sctx, cfg.launch, commands, os.Stdin, stderr)
	case "stop", "restart":
		exe, err := os.Executable()
		if err != nil {
			return err
		}
		cfg, err := parseStop(args[0], args[1:], exe, os.Getenv, stderr)
		if err != nil {
			return err
		}
		if cfg.Restart != nil {
			cfg.Restart.Runtimes = watch.Detect()
		}
		cfg.BuildVersion = version
		sctx, commands, releaseSignals := stopCommands(cfg.Commands)
		defer releaseSignals()
		cfg.Commands = commands
		return stop.Run(sctx, cfg, os.Stdin, stderr)
	case "serve":
		cfg, runtimes, err := serving.Prepare(args[1:], os.Getenv, daemon.NewEnvironment(os.Environ()), stderr, version)
		if err != nil {
			return err
		}
		return serving.Serve(ctx, cfg, slog.New(slog.NewTextHandler(stderr, nil)), runtimes)
	case "shared":
		socket, firstAdd, err := parseShared(args[1:], stderr)
		if err != nil {
			return err
		}
		l, err := transport.Unix{Path: socket}.Listen()
		if err != nil {
			return err
		}
		return shared.Serve(ctx, l, func(args, env []string) (shared.Daemon, error) {
			return serving.SharedDaemon(args, env, version)
		}, firstAdd, slog.New(slog.NewTextHandler(stderr, nil)))
	case "request":
		return runRequest(ctx, args[1:], stderr, version)
	case "test":
		cfg, err := parseTest(args[1:], os.Getenv, stderr)
		if err != nil {
			return err
		}
		return rulesTest(cfg, stderr)
	case "allow":
		cfg, err := parseAllow(args[1:], os.Getenv, stderr)
		if err != nil {
			return err
		}
		return runAllow(cfg, stdout)
	case "deny":
		cfg, err := parseDeny(args[1:], os.Getenv, stderr)
		if err != nil {
			return err
		}
		return runDeny(cfg, stdout, stderr)
	case "approve":
		cfg, err := parseApprove(args[1:], os.Getenv, stderr)
		if err != nil {
			return err
		}
		cfg.BuildVersion = version
		cfg.Hub = serving.ApprovalHub(version, cfg.UnitDir)
		return approval.Run(ctx, cfg, os.Stdin, stdout)
	case "update":
		check, err := parseUpdate(args[1:], stderr)
		if err != nil {
			return err
		}
		return runUpdate(ctx, check, version, stdout)
	case "instructions":
		cfg, err := parseInstructions(args[1:], stderr)
		if err != nil {
			return err
		}
		return runInstructions(cfg, os.Stdin, isTerminal(os.Stdin), stdout, stderr)
	case "version":
		if err := parseVersion(args[1:], stderr); err != nil {
			return err
		}
		_, err := fmt.Fprintln(stdout, version)
		return err
	default:
		return errors.New(usage)
	}
}

// buildVersion is the main module version the Go toolchain stamped into the
// binary, as returned by debug.ReadBuildInfo: the tag for a release or
// `go install …@vX.Y.Z`, a pseudo-version between tags. A build without
// VCS data reports "(devel)" or nothing, which becomes
// hostterm.DevVersion.
func buildVersion(info *debug.BuildInfo, ok bool) string {
	if !ok || info.Main.Version == "" || info.Main.Version == "(devel)" {
		return hostterm.DevVersion
	}
	return info.Main.Version
}

// parseUp parses the flags of `hostrunner up`; --dir and both workspace
// paths are required. exe is the running hostrunner, which becomes the
// daemon; the client is the hostrun binary installed next to it. The
// settings are resolved here, with getenv reading the environment, and
// all of them given to the daemon, with the workspace settings file they
// were read from (see settings.Flags.WorkspaceFile), which the daemon
// protects in its mount check. The allow store up checks is the one
// allow.Open opens. output, which receives the flags' help and errors, is
// where up tells the human what it says besides an error.
func parseUp(args []string, exe string, getenv func(string) string, output io.Writer) (upConfig, error) {
	var (
		dir        string
		ws         serving.WorkspaceFlags
		restart    bool
		kill, wait bool
		sf         settings.Flags
	)
	fs := flag.NewFlagSet("up", flag.ContinueOnError)
	fs.SetOutput(output)
	fs.StringVar(&dir, "dir", "", "per-container runtime directory (mounted at /run/hostrunner)")
	ws.Register(fs)
	fs.BoolVar(&restart, "restart", false, "replace the daemon serving the runtime directory, if any, with a new one")
	sf.RegisterUp(fs)
	registerAnswer(fs, &kill, &wait)
	if err := settings.ParseFlags(fs, args, upUsage); err != nil {
		return upConfig{}, err
	}
	if dir == "" || ws.Workspace == "" || ws.ContainerWorkspace == "" || (kill || wait) && !restart {
		return upConfig{}, errors.New(upUsage)
	}
	answer, err := parseAnswer(kill, wait, upUsage)
	if err != nil {
		return upConfig{}, err
	}
	if err := ws.Absolute(); err != nil {
		return upConfig{}, err
	}
	s, err := sf.Resolve(getenv, ws.Workspace)
	if _, ok := errors.AsType[*settings.FlagError](err); ok {
		return upConfig{}, fmt.Errorf("%w; %s", err, upUsage)
	}
	if err != nil {
		return upConfig{}, err
	}
	wsSettings, err := sf.WorkspaceFile(getenv, ws.Workspace)
	if err != nil {
		return upConfig{}, err
	}
	allows, err := allow.Open(getenv)
	if err != nil {
		return upConfig{}, err
	}
	cfg := daemonBinaries(exe)
	cfg.Dir, cfg.Workspace, cfg.ContainerWorkspace = dir, ws.Workspace, ws.ContainerWorkspace
	cfg.Allows = allows
	cfg.Stderr = output
	cfg.Getenv = getenv
	cfg.WorkspaceSettings = wsSettings
	cfg.Settings = s.Settings
	return upConfig{launch: cfg, ignored: s.IgnoredRules, restart: restart, answer: answer}, nil
}

// daemonBinaries is the part of a launch.Config that `up` and `restart`
// share: the hostrunner at exe started as the daemon and the hostrun
// beside it installed as the client.
func daemonBinaries(exe string) launch.Config {
	return launch.Config{
		Daemon: exe,
		Client: filepath.Join(filepath.Dir(exe), launch.ClientName),
	}
}

// upConfig is a parsed `hostrunner up`: with restart, the daemon serving
// the runtime directory is replaced, its commands treated as answer says.
type upConfig struct {
	launch  launch.Config
	ignored string // older default rules file left unread, if any
	restart bool
	answer  stop.Answer
}

// registerAnswer registers --kill and --wait, which say what becomes of
// the commands a daemon runs when it is stopped.
func registerAnswer(fs *flag.FlagSet, kill, wait *bool) {
	fs.BoolVar(kill, "kill", false, "kill the commands the daemon runs, without asking")
	fs.BoolVar(wait, "wait", false, "let the commands the daemon runs finish first, without asking")
}

// parseAnswer returns the answer --kill and --wait give, which exclude
// each other (a usage error then, with usage).
func parseAnswer(kill, wait bool, usage string) (stop.Answer, error) {
	switch {
	case kill && wait:
		return stop.Ask, fmt.Errorf("--kill and --wait exclude each other; %s", usage)
	case kill:
		return stop.Kill, nil
	case wait:
		return stop.Wait, nil
	}
	return stop.Ask, nil
}

// parseStop parses the flags of `hostrunner stop` or, for name "restart",
// `hostrunner restart`, which starts the hostrunner at exe, and its
// hostrun beside it, as the new daemons. Without --dir the daemons are
// looked for under the runtime root, $XDG_RUNTIME_DIR/hostrunner (where
// `hostrunner up` puts their runtime directories) unless a setting says,
// and the activation sockets too, their units in
// $XDG_RUNTIME_DIR/systemd/user (none without XDG_RUNTIME_DIR);
// the settings are resolved with getenv reading the environment, those
// of a new daemon as up resolves them, for the old daemon's workspace,
// when restart starts it, but the container selector, the old daemon's
// unless restart's flags replace it (see settings.Flags.ResolveRestart).
// restart checks them in the allow store
// allow.Open opens, as up does.
func parseStop(name string, args []string, exe string, getenv func(string) string, output io.Writer) (stop.Config, error) {
	usage := stopUsage
	if name == "restart" {
		usage = restartUsage
	}
	var (
		cfg        stop.Config
		kill, wait bool
		sf         settings.Flags
	)
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(output)
	fs.StringVar(
		&cfg.Dir,
		"dir",
		"",
		"runtime directory of the daemon or activation socket (default: the one serving the current directory)",
	)
	fs.BoolVar(&cfg.All, "all", false, "every daemon and activation socket")
	fs.BoolVar(&cfg.Choose, "choose", false, "choose the daemon or activation socket from the list")
	registerAnswer(fs, &kill, &wait)
	if name == "restart" {
		sf.RegisterRestart(fs)
	} else {
		sf.RegisterStop(fs)
	}
	if err := settings.ParseFlags(fs, args, usage); err != nil {
		return stop.Config{}, err
	}
	chosen := 0
	for _, set := range []bool{cfg.Dir != "", cfg.All, cfg.Choose} {
		if set {
			chosen++
		}
	}
	if chosen > 1 {
		return stop.Config{}, fmt.Errorf("--dir, --all and --choose exclude each other; %s", usage)
	}
	var err error
	if cfg.All {
		// The new daemons' path flags name one workspace's files.
		fs.Visit(func(f *flag.Flag) {
			if err == nil && slices.Contains([]string{"rules-file", "config", "workspace-settings"}, f.Name) {
				err = fmt.Errorf("--%s and --all exclude each other: it names a file of one workspace; %s", f.Name, usage)
			}
		})
		if err != nil {
			return stop.Config{}, err
		}
	}
	if cfg.Answer, err = parseAnswer(kill, wait, usage); err != nil {
		return stop.Config{}, err
	}
	if cfg.Cwd, err = os.Getwd(); err != nil {
		return stop.Config{}, err
	}
	s, err := hostSettings(&sf, getenv, usage)
	if err != nil {
		return stop.Config{}, err
	}
	cfg.StopTimeout = s.StopTimeout
	cfg.UnitDir = installedUnitDir(getenv)
	if cfg.Dir == "" {
		if s.RuntimeRoot == "" {
			return stop.Config{}, errNoRuntimeRoot
		}
		cfg.Root = s.RuntimeRoot
	}
	if name == "restart" {
		allows, err := allow.Open(getenv)
		if err != nil {
			return stop.Config{}, err
		}
		b := daemonBinaries(exe)
		cfg.Restart = &stop.Restart{Daemon: b.Daemon, Client: b.Client, Allows: allows, Settings: func(workspace string, running map[string]string) (settings.Resolved, error) {
			return sf.ResolveRestart(getenv, workspace, running)
		}, WorkspaceSettings: func(workspace string) (string, error) {
			return sf.WorkspaceFile(getenv, workspace)
		}}
	}
	return cfg, nil
}

// stopCommands returns the context a stop, restart or `up --restart` runs
// in, cancelled by SIGTERM, and how it treats the commands of a daemon it
// stops: parsed, the Answer and StopTimeout of the command line, with the
// human on stdin when it is a terminal and Ctrl+C (SIGINT) asking what
// becomes of a draining daemon rather than ending the command; release
// stops both signals.
func stopCommands(parsed stop.Commands) (ctx context.Context, commands stop.Commands, release func()) {
	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGTERM)
	ch := make(chan os.Signal, 1)
	signal.Notify(ch, os.Interrupt)
	commands = parsed
	commands.Terminal, commands.Interrupts = isTerminal(os.Stdin), ch
	return ctx, commands, func() {
		signal.Stop(ch)
		cancel()
	}
}

// parseShared parses the flags of `hostrunner shared`: --socket, the
// control socket, is required; --ready-timeout, how long the process
// waits for its first daemon before it ends (see shared.Serve), is what
// remains of the ready_timeout of the up that starts it as it starts it,
// settings.DefaultReadyTimeout when not given.
func parseShared(args []string, output io.Writer) (socket string, firstAdd time.Duration, err error) {
	fs := flag.NewFlagSet("shared", flag.ContinueOnError)
	fs.SetOutput(output)
	fs.StringVar(&socket, "socket", "", "control socket to listen on")
	fs.DurationVar(&firstAdd, "ready-timeout", settings.DefaultReadyTimeout, "how long to wait for the first daemon before exiting")
	if err := settings.ParseFlags(fs, args, sharedUsage); err != nil {
		return "", 0, err
	}
	if socket == "" {
		return "", 0, errors.New(sharedUsage)
	}
	return socket, firstAdd, nil
}

// parseApprove parses the flags of `hostrunner approve`: --dir, the runtime
// directory of the daemon to serve, whose approval socket is beside it.
// Without it the session lists the daemons of the runtime root,
// $XDG_RUNTIME_DIR/hostrunner (where `hostrunner up` puts their runtime
// directories) unless a setting says, and the current directory chooses
// the default; with it, the session serves that daemon alone. The
// settings are resolved with getenv reading the environment; the number
// of tail lines applies with --dir or without. The unit directory of the
// user service manager in that environment, if any, is where the session
// looks for activation sockets, whose approvals a hub of its own takes
// (approval.Config.UnitDir; run sets the hub, see serving.ApprovalHub).
func parseApprove(args []string, getenv func(string) string, output io.Writer) (approval.Config, error) {
	var (
		dir string
		sf  settings.Flags
	)
	fs := flag.NewFlagSet("approve", flag.ContinueOnError)
	fs.SetOutput(output)
	fs.StringVar(&dir, "dir", "", "runtime directory of the daemon to serve (default: choose from the list)")
	sf.RegisterApprove(fs)
	if err := settings.ParseFlags(fs, args, approveUsage); err != nil {
		return approval.Config{}, err
	}
	cwd, err := os.Getwd()
	if err != nil {
		return approval.Config{}, err
	}
	s, err := hostSettings(&sf, getenv, approveUsage)
	if err != nil {
		return approval.Config{}, err
	}
	c := approval.Config{Cwd: cwd, TailLines: s.ApproveTailLines}
	// The session's hub takes the approvals of the activation sockets there.
	c.UnitDir = installedUnitDir(getenv)
	if dir != "" {
		c.Socket = launch.ApprovalSocket(dir)
		return c, nil
	}
	if s.RuntimeRoot == "" {
		return approval.Config{}, errNoRuntimeRoot
	}
	c.Root = s.RuntimeRoot
	return c, nil
}

// installedUnitDir returns the unit directory `up` installs activation
// sockets in, in the environment getenv reads (see activation.UserUnitDir),
// so that a stop, a restart and an approval session look for them where up
// put them; with none there, it returns "": there is nothing to look for.
func installedUnitDir(getenv func(string) string) string {
	if unitDir, ok := activation.UserUnitDir(getenv); ok {
		return unitDir
	}
	return ""
}

// hostSettings resolves the settings of stop, restart or approve that sf
// registered, with getenv reading the environment; a flag error carries
// usage.
func hostSettings(sf *settings.Flags, getenv func(string) string, usage string) (settings.Settings, error) {
	s, err := sf.ResolveHost(getenv)
	if _, ok := errors.AsType[*settings.FlagError](err); ok {
		return s, fmt.Errorf("%w; %s", err, usage)
	}
	return s, err
}

// parseVersion parses the arguments of `hostrunner version`, which takes
// none; output receives the usage for -h.
func parseVersion(args []string, output io.Writer) error {
	fs := flag.NewFlagSet("version", flag.ContinueOnError)
	fs.SetOutput(output)
	return settings.ParseFlags(fs, args, versionUsage)
}

// parseUpdate parses the flags of `hostrunner update` and returns whether
// --check was given; output receives the flag help for -h.
func parseUpdate(args []string, output io.Writer) (check bool, err error) {
	fs := flag.NewFlagSet("update", flag.ContinueOnError)
	fs.SetOutput(output)
	fs.BoolVar(&check, "check", false, "only report whether a newer release exists")
	err = settings.ParseFlags(fs, args, updateUsage)
	return check, err
}

// runUpdate switches the install of the running hostrunner, whose version
// is current, and its hostrun to the latest release (only reports with check)
// and prints the outcome to stdout. Errors are prefixed "update: ". The
// network calls are bounded by updateTimeout.
func runUpdate(ctx context.Context, check bool, current string, stdout io.Writer) error {
	exe, err := os.Executable()
	if err != nil {
		return fmt.Errorf("update: %w", err)
	}
	// update.Run needs the version directory, not the bin/ symlink. On
	// Linux os.Executable already resolves symlinks (/proc/self/exe);
	// resolving again keeps that true where it does not.
	if exe, err = filepath.EvalSymlinks(exe); err != nil {
		return fmt.Errorf("update: %w", err)
	}
	ctx, cancel := context.WithTimeout(ctx, updateTimeout)
	defer cancel()
	res, err := update.Run(ctx, update.Config{
		APIURL:      update.APIURL,
		DownloadURL: update.DownloadURL,
		Current:     current,
		Dir:         filepath.Dir(exe),
		GOOS:        runtime.GOOS,
		GOARCH:      runtime.GOARCH,
		UnitDir:     installedUnitDir(os.Getenv),
		CheckOnly:   check,
	})
	if err != nil {
		return fmt.Errorf("update: %w", err)
	}
	_, err = fmt.Fprintln(stdout, updateMessage(res))
	return err
}

// updateMessage is the line `hostrunner update` prints for res.
func updateMessage(res update.Result) string {
	switch res.Outcome {
	case update.Available:
		return fmt.Sprintf("hostrunner: %s available (current %s)", res.Latest, res.Current)
	case update.Updated:
		return fmt.Sprintf("hostrunner: updated %s -> %s", res.Current, res.Latest)
	default:
		return fmt.Sprintf("hostrunner: already up to date (%s)", res.Current)
	}
}

// defaultInstructionsFile is the file `instructions --append` writes when
// given no path, relative to the current directory.
const defaultInstructionsFile = "AGENTS.md"

// instructionsConfig holds the settings of `hostrunner instructions`.
type instructionsConfig struct {
	append bool   // add the block to path instead of printing it
	path   string // with append: the file to add it to
}

// parseInstructions parses the arguments of `hostrunner instructions`:
// --append and, after it, at most one path, defaultInstructionsFile when
// none is given. A path without --append is an error.
func parseInstructions(args []string, output io.Writer) (instructionsConfig, error) {
	var cfg instructionsConfig
	fs := flag.NewFlagSet("instructions", flag.ContinueOnError)
	fs.SetOutput(output)
	fs.BoolVar(&cfg.append, "append", false, "add the instructions to the file named after the flags (default "+defaultInstructionsFile+") instead of printing them")
	if err := fs.Parse(args); err != nil {
		return cfg, err
	}
	paths := 0
	if cfg.append {
		paths = 1
	}
	if fs.NArg() > paths {
		return cfg, fmt.Errorf("unexpected argument %q; %s", fs.Arg(paths), instructionsUsage)
	}
	if cfg.append {
		cfg.path = defaultInstructionsFile
		if fs.NArg() == 1 {
			cfg.path = fs.Arg(0)
		}
		if cfg.path == "" {
			return cfg, errors.New("empty path; " + instructionsUsage)
		}
	}
	return cfg, nil
}

// runInstructions prints the instructions block to stdout or, with
// cfg.append, adds it to cfg.path, asking on stderr and reading the
// answers from stdin when terminal says stdin is one, then prints the
// outcome to stdout.
func runInstructions(cfg instructionsConfig, stdin io.Reader, terminal bool, stdout, stderr io.Writer) error {
	if !cfg.append {
		_, err := io.WriteString(stdout, instructions.Block())
		return err
	}
	outcome, err := instructions.AppendFile(cfg.path, instructions.Prompt{In: stdin, Out: stderr, Terminal: terminal})
	if err != nil {
		return err
	}
	_, err = fmt.Fprintln(stdout, instructionsMessage(outcome, cfg.path))
	return err
}

// instructionsMessage is the line `instructions --append` prints after
// writing path with outcome.
func instructionsMessage(outcome instructions.Outcome, path string) string {
	switch outcome {
	case instructions.Created:
		return "hostrunner: created " + path
	case instructions.Appended:
		return "hostrunner: appended instructions to " + path
	case instructions.Replaced:
		return "hostrunner: replaced instructions in " + path
	default:
		return "hostrunner: " + path + " left unchanged"
	}
}

// isTerminal reports whether f is a terminal, so a human can answer
// questions read from it. The descriptor is reached through SyscallConn,
// not Fd, which would put a pipe into blocking mode.
func isTerminal(f *os.File) bool {
	raw, err := f.SyscallConn()
	if err != nil {
		return false
	}
	terminal := false
	_ = raw.Control(func(fd uintptr) {
		_, err := unix.IoctlGetTermios(int(fd), unix.TCGETS)
		terminal = err == nil
	})
	return terminal
}
