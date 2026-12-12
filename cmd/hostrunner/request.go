package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"time"

	"github.com/kravlab/hostrunner/internal/activation"
	"github.com/kravlab/hostrunner/internal/allow"
	"github.com/kravlab/hostrunner/internal/daemon"
	"github.com/kravlab/hostrunner/internal/launch"
	"github.com/kravlab/hostrunner/internal/protocol"
	"github.com/kravlab/hostrunner/internal/rules"
	"github.com/kravlab/hostrunner/internal/settings"
	"github.com/kravlab/hostrunner/internal/watch"
	"github.com/kravlab/hostrunner/internal/workspace"
)

// requestUsage is the usage of `hostrunner request`, which only the
// template service of an activation socket runs (see runRequest), so the
// usage of hostrunner does not name it.
const requestUsage = "usage: hostrunner request --runtime-dir <dir>"

// runRequest is `hostrunner request --runtime-dir <dir>`, the request
// process the template service of an activation socket of `hostrunner up`
// with process: per-request runs for each connection (ADR 0014): it serves
// that one connection, which socket activation hands it as fd 3 (see
// checkActivation), as the daemon `serve` would with the arguments of the
// arm record of the runtime directory dir and the environment of that up
// (see prepareRequest and serveRequest), logging to the daemon log in dir
// as a daemon does, each line marked with its pid (request_pid), and
// returns once the request is done. Without a connection handed to it, it
// fails, serving nothing; once it has one, a failure to open the log or
// to read the arm is answered on it with 125 and returned, for main to
// print on stderr; the failure to read the arm is also logged to the
// daemon log, the failure to open it is not, having no log to go to.
// args are the flags after the subcommand; output receives the flag help.
func runRequest(
	ctx context.Context,
	args []string,
	output io.Writer,
	version string,
) error {
	dir, err := parseRequest(args, output)
	if err != nil {
		return err
	}
	if err := checkActivation(os.Getenv, os.Getpid()); err != nil {
		return err
	}
	conn, err := activatedConn(activationFD)
	if err != nil {
		return err
	}
	logFile, err := launch.OpenLog(filepath.Join(dir, launch.LogName))
	if err != nil {
		// There is no log to record err in: it goes to the client only in
		// words that name no path, and to main, which prints it on stderr
		// once, so the logger of the refusal discards it.
		daemon.RefuseRequest(
			conn,
			slog.New(slog.DiscardHandler),
			daemon.Refusal{
				Code:    protocol.ExitHostrunError,
				Message: "the request process cannot open the daemon log",
				Err:     err,
			},
		)
		return err
	}
	defer logFile.Close()
	log := slog.New(slog.NewTextHandler(logFile, nil)).With("request_pid", os.Getpid())
	cfg, runtimes, record, err := prepareRequest(dir, version)
	if err != nil {
		return refuseHostrunError(
			conn,
			log,
			"the request process cannot read what hostrunner up left for it",
			err,
		)
	}
	return serveRequest(
		ctx,
		conn,
		cfg,
		runtimes,
		record,
		log,
	)
}

// refuseHostrunError refuses the request on conn, which the request
// process cannot serve, with 125 and message, to which it adds that the
// cause is in the daemon log, and returns err. err takes two channels, for
// two readers: RefuseRequest logs it to the daemon log, the record of the
// workspace, and the caller returns it, for main to print on stderr, the
// journal of the service manager, and to set the exit status. opts are
// those of daemon.RefuseRequest.
func refuseHostrunError(
	conn net.Conn,
	log *slog.Logger,
	message string,
	err error,
	opts ...daemon.Option,
) error {
	daemon.RefuseRequest(
		conn,
		log,
		daemon.Refusal{
			Code:    protocol.ExitHostrunError,
			Message: message + " (see the daemon log)",
			Err:     err,
		},
		opts...,
	)
	return err
}

// parseRequest parses the flags of `hostrunner request` and returns the
// runtime directory, --runtime-dir, which is required; output receives the
// flag help for -h.
func parseRequest(args []string, output io.Writer) (dir string, err error) {
	fs := flag.NewFlagSet("request", flag.ContinueOnError)
	fs.SetOutput(output)
	fs.StringVar(
		&dir,
		"runtime-dir",
		"",
		"runtime directory of the activation socket whose connection to serve",
	)
	if err := parseFlags(fs, args, requestUsage); err != nil {
		return "", err
	}
	if dir == "" {
		return "", errors.New(requestUsage)
	}
	return dir, nil
}

// activationFD is the descriptor socket activation hands a request process
// its connection on: the first after stdin, stdout and stderr
// (SD_LISTEN_FDS_START).
const activationFD = 3

// The variables of socket activation (sd_listen_fds(3)) that hand a
// request process its connection.
const (
	listenPIDEnv     = "LISTEN_PID"
	listenFDsEnv     = "LISTEN_FDS"
	listenFDNamesEnv = "LISTEN_FDNAMES"
)

// checkActivation returns nil when getenv, the environment of the process
// pid, says socket activation handed that process one descriptor, fd 3:
// LISTEN_PID is pid and LISTEN_FDS is 1. Otherwise it says why the request
// process has no connection to serve.
func checkActivation(getenv func(string) string, pid int) error {
	const notActivated = "a request process serves the connection socket activation hands it, from the activation socket of hostrunner up"
	switch got := getenv(listenPIDEnv); {
	case got == "":
		return fmt.Errorf("%s is not set: %s", listenPIDEnv, notActivated)
	case got != strconv.Itoa(pid):
		return fmt.Errorf(
			"%s is %q, not this process (%d): %s",
			listenPIDEnv,
			got,
			pid,
			notActivated,
		)
	}
	switch got := getenv(listenFDsEnv); got {
	case "1":
		return nil
	case "":
		return fmt.Errorf("%s is not set: %s", listenFDsEnv, notActivated)
	default:
		return fmt.Errorf(
			"%s is %q, want 1: %s",
			listenFDsEnv,
			got,
			notActivated,
		)
	}
}

// activatedConn returns the connection on fd, the descriptor socket
// activation handed the process (activationFD once checkActivation
// passed), as a net.Conn of its own descriptor: fd itself is closed. It
// unsets the variables of the activation, so that nothing the process
// starts takes them as its own.
func activatedConn(fd uintptr) (net.Conn, error) {
	f := os.NewFile(fd, "activation socket connection")
	defer f.Close()
	for _, name := range []string{listenPIDEnv, listenFDsEnv, listenFDNamesEnv} {
		if err := os.Unsetenv(name); err != nil {
			return nil, err
		}
	}
	conn, err := net.FileConn(f)
	if err != nil {
		return nil, fmt.Errorf("the connection socket activation handed: %w", err)
	}
	return conn, nil
}

// prepareRequest prepares the request process of build version for the
// runtime directory dir as prepareServe prepares the daemon `serve` would
// run with the arguments of dir's arm record (activation.Record.ServeArgs),
// resolved with the environment of the `up` that wrote it, which the
// environment file beside dir holds, in place of the process's (that of
// the service manager): the settings and the allow store are resolved in
// it, the commands and secret sources run with it, and the container
// runtimes are found in its PATH. It returns the record too, whose
// ArmedAt picks the armed containers.
func prepareRequest(dir, version string) (serveConfig, []watch.Runtime, activation.Record, error) {
	env, err := activation.ReadEnv(activation.EnvFile(dir))
	if err != nil {
		return serveConfig{}, nil, activation.Record{}, err
	}
	record, err := activation.ReadRecord(activation.RecordFile(dir))
	if err != nil {
		return serveConfig{}, nil, activation.Record{}, err
	}
	environment := daemon.NewEnvironment(env)
	cfg, runtimes, err := prepareServe(
		record.ServeArgs,
		environment.Getenv,
		environment,
		io.Discard,
		version,
	)
	if err != nil {
		return serveConfig{}, nil, activation.Record{}, fmt.Errorf("the arm record: %w", err)
	}
	cfg.runsIn = settings.ProcessPerRequest
	return cfg, runtimes, record, nil
}

// serveRequest serves conn, the one connection of a request process, as
// the daemon `serve` would serve it for cfg, logging to log: it loads the
// rules file, checks that its content, with the daemon settings, is
// allowed as up checks it (see allowRequest), finds the armed containers
// of the arm of record with runtimes for the mount check (see
// wireRequestMountCheck), then serves the request with a Server built
// with the options a daemon has too (see serverOptions). When it cannot,
// it refuses the request (see daemon.RefuseRequest): rules not allowed
// with 126, any other failure, which it returns too, with 125. The
// message of the 126 goes to the container, so it holds no host path (see
// notAllowedMessage); the full *launch.NotAllowedError goes to log only.
func serveRequest(
	ctx context.Context,
	conn net.Conn,
	cfg serveConfig,
	runtimes []watch.Runtime,
	record activation.Record,
	log *slog.Logger,
) error {
	opts := serverOptions(cfg)
	fail := func(message string, err error) error {
		return refuseHostrunError(conn, log, message, err, opts...)
	}
	policy, err := rules.Load(cfg.RulesFile)
	if err != nil {
		return fail("the request process cannot load the rules file", err)
	}
	mapper, err := workspace.NewMapper(cfg.workspace, cfg.containerWorkspace)
	if err != nil {
		return fail("the request process cannot map the workspace", err)
	}
	notAllowed, err := allowRequest(cfg, policy.Digest())
	if err != nil {
		return fail("the request process cannot check the allow of the rules file", err)
	}
	if notAllowed != nil {
		daemon.RefuseRequest(
			conn,
			log,
			daemon.Refusal{
				Code:    protocol.ExitRejected,
				Message: notAllowedMessage(policy.Digest()),
				Err:     notAllowed,
			},
			opts...,
		)
		return nil
	}
	mountOpts, attach, err := wireRequestMountCheck(
		cfg,
		runtimes,
		record.ArmedAt,
		log,
	)
	if err != nil {
		return fail("the request process cannot select the containers of the workspace", err)
	}
	log.Info(
		"serving a request",
		"workspace", cfg.workspace,
		"container_workspace", cfg.containerWorkspace,
		"rules_file", cfg.RulesFile,
		"rules_digest", policy.Digest(),
		"watch", cfg.watch,
		"mount_check", cfg.MountCheck,
	)
	srv := daemon.New(
		mapper,
		policy,
		log,
		append(opts, mountOpts...)...,
	)
	attach(ctx, srv)
	srv.ServeConn(ctx, conn)
	return nil
}

// notAllowedMessage is the message a request refused as not allowed
// carries to the container: the digest of the rules file, what is not
// allowed, and the command a human on the host runs to allow it. Unlike
// (*launch.NotAllowedError).Error, it names no host path, which must not
// reach the container (see daemon.RefuseRequest).
func notAllowedMessage(digest string) string {
	return "the rules file (digest " + digest + ") and the daemon settings are not allowed for this workspace: " +
		"a human on the host runs " + protocol.AllowCommand + " to allow them"
}

// allowRequest checks that the rules of cfg, whose content has digest,
// and the daemon settings the allow covers are allowed in cfg's allow
// store for its workspace and runtime directory (see servePlace), as up
// checks them: when they are not, it records them as the pending request
// of that runtime directory, for hostrunner allow to allow, and returns
// the *launch.NotAllowedError up would fail with, which the caller logs
// but does not send to the container. A store that cannot be
// read, or where the request cannot be recorded, is an error.
func allowRequest(cfg serveConfig, digest string) (*launch.NotAllowedError, error) {
	place := servePlace(cfg)
	target := allow.NewTarget(cfg.RulesFile, digest, cfg.Settings.AllowedSettings())
	ok, err := cfg.allows.Allowed(place, target.Scope)
	if err != nil || ok {
		return nil, err
	}
	if err := cfg.allows.Request(place, target); err != nil {
		return nil, fmt.Errorf("record the request: %w", err)
	}
	return &launch.NotAllowedError{Workspace: cfg.workspace, RulesFile: cfg.RulesFile, Digest: digest}, nil
}

// wireRequestMountCheck sets up the mount check of a request process of
// cfg, the one place of a request process that looks at cfg.MountCheck:
// with it on and a watch (cfg.watch), it returns the option that has the
// Server check the live mount tables of the armed containers before every
// request, as a daemon's does (see mountCheckOption), each time finding
// them by the start-time rule with grace 0 (watch.FindArmed) for the arm
// at armedAt with runtimes; none armed leaves the check pending. attach
// gives the Server, before it serves, the arm and the result of the check
// of the armed containers found then (see attachCheck), as a daemon's
// watcher does once it attaches; when none is found, the check stays
// pending, which refuses the request as a daemon does before it attached,
// and the reason is logged. With the check off, or no watch, it returns
// no option and attach does nothing. It fails when the settings of the
// container selector pick no container (see watcherConfig).
func wireRequestMountCheck(
	cfg serveConfig,
	runtimes []watch.Runtime,
	armedAt time.Time,
	log *slog.Logger,
) (opts []daemon.Option, attach func(context.Context, *daemon.Server), err error) {
	if !cfg.watch || !cfg.MountCheck {
		return nil, func(context.Context, *daemon.Server) {}, nil
	}
	wc, err := watcherConfig(cfg)
	if err != nil {
		return nil, nil, err
	}
	find := func(ctx context.Context) ([]watch.Container, error) {
		return watch.FindArmed(
			ctx,
			runtimes,
			wc,
			armedAt,
			log,
		)
	}
	attach = func(ctx context.Context, srv *daemon.Server) {
		srv.MountRearmed(armedAt)
		armed, err := find(ctx)
		if err != nil {
			log.Warn("mount check pending", "reason", err)
			return
		}
		srv.MountChecked(armedAt, attachCheck(cfg, armed))
	}
	return []daemon.Option{mountCheckOption(cfg, find, watch.ErrNoArmedContainer)}, attach, nil
}
