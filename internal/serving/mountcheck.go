package serving

import (
	"context"
	"errors"
	"path/filepath"
	"time"

	"github.com/kravlab/hostrunner/internal/daemon"
	"github.com/kravlab/hostrunner/internal/mountcheck"
	"github.com/kravlab/hostrunner/internal/rules"
	"github.com/kravlab/hostrunner/internal/rulesfile"
	"github.com/kravlab/hostrunner/internal/settings"
	"github.com/kravlab/hostrunner/internal/watch"
)

// wireMountCheck sets up the mount check of a `serve --watch` of cfg, the
// one place of a daemon that looks at cfg.MountCheck: with it on, it sets
// in wc the callbacks that bring the Server each arm and the check of each
// attach (see attachCheck), and returns the option that has the Server
// refuse commands by the check's results and check the live mount tables
// of the watcher before every request (see mountCheckOption); with it off,
// it leaves wc as it is and returns none, so nothing is checked, mount
// requirements included. The caller calls bind once with the Server made
// with the options and the watcher made with wc, before the watcher runs
// and the Server serves.
func wireMountCheck(cfg Config, wc *watch.Config) (opts []daemon.Option, bind func(*daemon.Server, *watch.Watcher)) {
	if !cfg.MountCheck {
		return nil, func(*daemon.Server, *watch.Watcher) {}
	}
	b := new(watchBinding)
	wc.Attached = func(armedAt time.Time, armed []watch.Container) {
		b.srv.MountChecked(armedAt, attachCheck(cfg, armed))
	}
	// Before `up` gets its reply, so before its container starts.
	wc.Armed = func(armedAt time.Time) { b.srv.MountRearmed(armedAt) }
	live := func(ctx context.Context) ([]watch.Container, error) { return b.watcher.Live(ctx) }
	return []daemon.Option{mountCheckOption(cfg, live, watch.ErrNotAttached)}, b.bind
}

// attachCheck is the mount check of armed, the armed containers an arm of
// cfg's daemon or request process attached to, that the Server is told
// (daemon.Server.MountChecked): whether they can write the protected paths
// of cfg or reach the files it reads from (see checkMounts).
func attachCheck(cfg Config, armed []watch.Container) error {
	return checkMounts(mountcheck.Read(armed), cfg)
}

// checkMounts judges mounts, read from the armed containers of cfg's daemon
// or request process, for the protected-path stage of its mount check: the
// first failure of whether they can write the protected paths of cfg (see
// protectedPaths and mountcheck.Mounts.Check) or reach the files a request
// process reads from (cfg.readsFrom, see mountcheck.Mounts.CheckUnreachable),
// in that order, or nil. A daemon reads from none.
func checkMounts(mounts mountcheck.Mounts, cfg Config) error {
	if err := mounts.Check(protectedPaths(cfg)); err != nil {
		return err
	}
	return mounts.CheckUnreachable(cfg.readsFrom)
}

// mountCheckOption is the option that has the Server of cfg check the
// mounts (daemon.WithMountCheck), live being the per-request lookup of the
// armed containers with their live mount tables: it reads them once
// (mountcheck.Read) and judges what it read for the protected paths first,
// the protected-path stage of daemon.MountCheck, then for the mount
// requirements of one rule that starts the request, relative to the host
// workspace root, its requirements stage. live failing with notAttached,
// which says no armed container is known yet, leaves the check pending
// (daemon.ErrMountCheckPending), as before the first attach.
func mountCheckOption(
	cfg Config,
	live func(context.Context) ([]watch.Container, error),
	notAttached error,
) daemon.Option {
	check := func(ctx context.Context) (daemon.MountRequirementsCheck, error) {
		armed, err := live(ctx)
		if errors.Is(err, notAttached) {
			return nil, daemon.ErrMountCheckPending
		}
		if err != nil {
			return nil, err
		}
		mounts := mountcheck.Read(armed)
		if err := checkMounts(mounts, cfg); err != nil {
			return nil, err
		}
		return func(reqs []rules.MountRequirement) error {
			return mounts.CheckRequirements(cfg.Workspace, reqs)
		}, nil
	}
	return daemon.WithMountCheck(settings.MountCheckOffHint(), check)
}

// protectedPaths are the host paths of cfg's daemon configuration that the
// armed container must not be able to write (see mountcheck.Mounts.Check): the
// workspace's .devcontainer directory, the rules file and the workspace
// settings file, wherever these two lie. The files a request process reads
// from (Config.readsFrom) are not among them: the container must not
// reach those at all, which checkMounts judges apart.
func protectedPaths(cfg Config) []string {
	return []string{filepath.Join(cfg.Workspace, rulesfile.Dir), cfg.RulesFile, cfg.workspaceSettings}
}
