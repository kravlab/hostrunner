package serving

import (
	"context"
	"io"
	"log/slog"
	"path/filepath"

	"github.com/kravlab/hostrunner/internal/daemon"
	"github.com/kravlab/hostrunner/internal/launch"
	"github.com/kravlab/hostrunner/internal/settings"
	"github.com/kravlab/hostrunner/internal/shared"
	"github.com/kravlab/hostrunner/internal/watch"
)

// SharedDaemon is the daemon a shared process of build version adds for
// an AddDaemon request: args, the arguments of `hostrunner serve`, parsed
// as serve parses them but with the settings resolved in env, the
// environment of the `up` that sent it, which the daemon also runs its
// commands with and finds the container runtimes in (see
// newSharedDaemon).
func SharedDaemon(args, env []string, version string) (shared.Daemon, error) {
	environment := daemon.NewEnvironment(env)
	cfg, runtimes, err := Prepare(args, environment.Getenv, environment, io.Discard, version)
	if err != nil {
		return shared.Daemon{}, err
	}
	return newSharedDaemon(cfg, runtimes)
}

// newSharedDaemon is the daemon of a shared process that serves cfg,
// watching with runtimes. It logs to daemon.log in its runtime directory,
// the directory of its socket, opened here as up opens it (see
// launch.OpenLog) and closed by the process once it ends (see
// shared.Daemon).
func newSharedDaemon(cfg Config, runtimes []watch.Runtime) (shared.Daemon, error) {
	cfg.runsIn = settings.ProcessShared
	logFile, err := launch.OpenLog(filepath.Join(filepath.Dir(cfg.socket), launch.LogName))
	if err != nil {
		return shared.Daemon{}, err
	}
	return shared.Daemon{Socket: cfg.socket, Log: logFile, Serve: func(ctx context.Context) error {
		return Serve(ctx, cfg, slog.New(slog.NewTextHandler(logFile, nil)), runtimes)
	}}, nil
}
