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

	"github.com/kravlab/hostrunner/internal/daemon"
	"github.com/kravlab/hostrunner/internal/launch"
	"github.com/kravlab/hostrunner/internal/protocol"
	"github.com/kravlab/hostrunner/internal/serving"
	"github.com/kravlab/hostrunner/internal/settings"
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
// (see serving.ServeRequest), logging to the daemon log in dir
// as a daemon does, each line marked with its pid (request_pid), and
// returns once the request is done. Without a connection handed to it, it
// fails, serving nothing; once it has one, a failure to open the log or
// to read the arm is answered on it with 125 and returned, for main to
// print on stderr; the failure to read the arm is logged to the daemon
// log, and what is returned only points to it (see
// serving.ServeRequest), while the failure to open the log is returned
// itself, having no log to go to.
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
	return serving.ServeRequest(ctx, conn, dir, version, log)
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
	if err := settings.ParseFlags(fs, args, requestUsage); err != nil {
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
	const notActivated = "a request process serves the connection socket activation hands it, " +
		"from the activation socket of hostrunner up"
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
