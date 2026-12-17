package serving

import (
	"context"
	"fmt"
	"log/slog"
	"path/filepath"
	"slices"
	"sync"

	"github.com/kravlab/hostrunner/internal/allow"
	"github.com/kravlab/hostrunner/internal/contain"
	"github.com/kravlab/hostrunner/internal/daemon"
	"github.com/kravlab/hostrunner/internal/launch"
	"github.com/kravlab/hostrunner/internal/protocol"
	"github.com/kravlab/hostrunner/internal/rules"
	"github.com/kravlab/hostrunner/internal/selector"
	"github.com/kravlab/hostrunner/internal/settings"
	"github.com/kravlab/hostrunner/internal/transport"
	"github.com/kravlab/hostrunner/internal/watch"
	"github.com/kravlab/hostrunner/internal/workspace"
)

// Serve runs the daemon until ctx is cancelled or, with watch, until the
// devcontainer has stopped (as reported by runtimes). An arm request from
// `hostrunner up` puts the watcher back into waiting for the container.
//
// The rules file is read here: an invalid file stops the daemon from
// starting (fail closed), a missing one makes it deny every command. Later
// edits, e.g. by a `git pull` on the host, are reread once the daemon sees
// the file changed (every PollInterval), once their content is allowed
// in cfg's allow store for the workspace and the daemon's settings, as
// `up` checks it: an edit not allowed keeps the rules served, and records
// the allow request, until a `hostrunner allow` (see allowOptions).
// Without Reread they take
// effect only in a new daemon, except that an approval session which adds
// a rule makes the daemon reread the file, and one that found the file
// edited by hand has it reread once allowed. The digest of the rules
// reread is the one arms compare.
//
// With watch, the daemon also checks the mounts of the armed container on
// every attach (see protectedPaths and daemon.WithMountCheck): it refuses
// every command until the first check of each arm, and while the latest
// one finds that the container can write its configuration. It checks
// them again for every request, on the live mount tables of the armed
// containers (see watch.Watcher.Live), and refuses the request while that
// check finds the same, or finds that the container does not meet the mount
// requirements of the rule that selects the request, which refuses only
// that rule's commands. Without watch there is no container to check, and
// no check; with MountCheck off, which only a human on the host can set,
// none either.
//
// With watch, whether or not the mount check is on, the approval session
// serving the daemon is shown the watcher's warnings about the armed
// containers (see wireDiagnostics), and a refusal of a failed mount check
// says when the request comes from another armed container than the
// failing one, which it tells by the requester's mount namespace.
func Serve(ctx context.Context, cfg Config, log *slog.Logger, runtimes []watch.Runtime) error {
	policy, err := rules.Load(cfg.RulesFile)
	if err != nil {
		return err
	}
	mapper, err := workspace.NewMapper(cfg.Workspace, cfg.ContainerWorkspace)
	if err != nil {
		return err
	}
	var wc watch.Config // the watcher's, with cfg.watch
	if cfg.watch {
		if wc, err = watcherConfig(cfg); err != nil {
			return err
		}
	}
	// The approval socket lies beside the runtime directory, the socket's
	// directory, which the container mounts: the container must not reach
	// the channel a human approves on.
	approvalSocket := launch.ApprovalSocket(filepath.Dir(cfg.socket))
	if err := checkApprovalSocket(cfg.Workspace, approvalSocket); err != nil {
		return err
	}
	l, err := transport.Unix{Path: cfg.socket}.Listen()
	if err != nil {
		return err
	}
	al, err := transport.Unix{Path: approvalSocket}.Listen()
	if err != nil {
		l.Close()
		return err
	}
	log.Info(
		"listening",
		"socket", cfg.socket,
		"approval_socket", approvalSocket,
		"workspace", cfg.Workspace,
		"container_workspace", cfg.ContainerWorkspace,
		"rules_file", cfg.RulesFile,
		"rules_digest", policy.Digest(),
		"watch", cfg.watch,
		"no_reread", !cfg.Reread,
		"mount_check", cfg.MountCheck,
	)

	// The watcher ends once ctx is cancelled, below: Serve returns after
	// it, so that no panic of it outlives the daemon.
	var watching sync.WaitGroup
	defer watching.Wait()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var (
		watcher   *watch.Watcher
		watchOpts []daemon.Option                      // see wireWatch
		bindWatch func(*daemon.Server, *watch.Watcher) // see wireWatch
	)
	if cfg.watch {
		watchOpts, bindWatch = wireWatch(cfg, &wc)
		watcher = watch.New(runtimes, wc, log)
	}
	opts := append(serverOptions(cfg),
		daemon.WithArmHandler(armHandler(cfg.RulesFile, cfg.Reread, cfg.Settings.ArmSettings(), watcher, log)),
		daemon.WithApprovals(al, cfg.RulesFile),
		daemon.WithReread(policy.Digest(), rereadRulesFile(cfg)))
	opts = append(opts, watchRulesOptions(cfg)...)
	if watcher != nil {
		opts = append(opts, daemon.WithContainerStopped(watcher.ContainerStopped))
		opts = append(opts, watchOpts...)
	}
	srv := daemon.New(mapper, policy, log, opts...)
	if watcher != nil {
		bindWatch(srv, watcher)
		contain.GoIn(ctx, &watching, func() {
			defer cancel()
			if err := watcher.Run(ctx); err != nil && ctx.Err() == nil {
				log.Warn("stopping", "reason", err)
			}
		})
	}
	return srv.Serve(ctx, l)
}

// rereadRulesFile returns the reread of the rules file of cfg that a
// daemon (see Serve) and the hub of an approval session (see ApprovalHub)
// are given (daemon.WithReread): it loads the file as `hostrunner up`
// would, and returns the rules and their digest.
func rereadRulesFile(cfg Config) func() (daemon.Policy, string, error) {
	return withDigest(func() (*rules.Policy, error) { return rules.Load(cfg.RulesFile) })
}

// withDigest turns load into the reread daemon.WithReread takes, which
// returns the rules with their digest, so that every reread reports the
// digest of the very rules it loaded; a load that fails returns no rules
// and no digest.
func withDigest(load func() (*rules.Policy, error)) func() (daemon.Policy, string, error) {
	return func() (daemon.Policy, string, error) {
		p, err := load()
		if err != nil {
			return nil, "", err
		}
		return p, p.Digest(), nil
	}
}

// watchRulesOptions returns the options that have a Server of cfg reread
// its rules file by itself once it changes, looking at it every
// poll_interval (daemon.WithRereadEvery): a daemon (see Serve) and the hub
// of an approval session (see ApprovalHub) get them alike. Without reread
// there are none.
func watchRulesOptions(cfg Config) []daemon.Option {
	if !cfg.Reread {
		return nil
	}
	return []daemon.Option{daemon.WithRereadEvery(cfg.PollInterval)}
}

// serverOptions returns the options of the Server of cfg that a daemon
// (see Serve) and a request process (see servePrepared) share, so that both
// serve a request alike: the timeouts, the build version, the settings
// and the process reported, the environment commands run with and the
// allow (see allowOptions). What only a daemon has, its arm handler, its
// approval socket, the rereading of its rules file and its watch, Serve
// adds; the mount check each adds as it finds the armed containers (see
// wireMountCheck and wireRequestMountCheck).
func serverOptions(cfg Config) []daemon.Option {
	opts := []daemon.Option{
		daemon.WithAskTimeout(cfg.AskTimeout),
		daemon.WithRequestTimeout(cfg.RequestTimeout),
		daemon.WithBuildVersion(cfg.version),
		daemon.WithSettings(cfg.Settings.AllowedSettings()),
		daemon.WithProcess(cfg.runsIn),
		daemon.WithEnvironment(cfg.environment),
	}
	return append(opts, allowOptions(cfg)...)
}

// watcherConfig returns the configuration of the watcher of a `serve
// --watch` of cfg: its workspace, its container selector, built from the
// settings id_label, config_file and devcontainer_id, and the settings
// that tune it. The callbacks of the mount check and of the diagnostics
// are set in it afterwards (see wireWatch). It fails when the selector's settings pick no
// container.
func watcherConfig(cfg Config) (watch.Config, error) {
	sel, err := selector.New(cfg.Workspace, cfg.IDLabels, cfg.ConfigFile, cfg.DevcontainerID)
	if err != nil {
		return watch.Config{}, err
	}
	return watch.Config{
		Workspace:               cfg.Workspace,
		Selector:                sel,
		PollInterval:            cfg.PollInterval,
		StoppedInspectionMaxAge: cfg.StoppedInspectionMaxAge,
		QueryTimeout:            queryTimeout,
		StartupTimeout:          cfg.StartupTimeout,
		Grace:                   cfg.Grace,
	}, nil
}

// watchBinding holds the Server and the watcher of a `serve --watch` for
// the callbacks and options a wire function makes before either exists
// (see wireMountCheck and wireDiagnostics); they reach both once bind has
// set them.
type watchBinding struct {
	srv     *daemon.Server
	watcher *watch.Watcher
}

// bind sets the Server and the watcher b holds. It is called once, before
// the watcher runs and the Server serves, so the goroutines those start
// see both.
func (b *watchBinding) bind(srv *daemon.Server, watcher *watch.Watcher) {
	b.srv, b.watcher = srv, watcher
}

// servePlace returns the Place of the daemon Serve runs for cfg: its
// workspace and its runtime directory, the one its socket lies in, the
// cfg.Dir of the `up` that started it.
func servePlace(cfg Config) allow.Place {
	return allow.Place{Workspace: cfg.Workspace, RuntimeDir: filepath.Dir(cfg.socket)}
}

// allowOptions returns the options that have the daemon of cfg reread only
// rules file content allowed in cfg's allow store for its workspace, its
// runtime directory and the daemon settings its allow covers (their
// AllowedSettings: the allow does not cover the process), as `up` checks
// them (with the settings the daemon gives, its own or those of a change an
// arm reports not allowed), and record a pending request of its own rules
// file and settings for content not allowed under its runtime directory, so
// that `hostrunner allow` allows what the daemon checks. They also have it
// allow a rule added from the approval session to a rules file that was
// allowed, for every runtime directory that covered it (see
// allow.Store.AllowAddedRule). The runtime directory is the one its socket
// lies in, beside which its approval socket lies, the cfg.Dir of the `up`
// that started it.
func allowOptions(cfg Config) []daemon.Option {
	place := servePlace(cfg)
	// target is what the daemon's own rules file and settings, with the
	// given digest of its content, are allowed as.
	target := func(digest string) allow.Target {
		return allow.NewTarget(cfg.RulesFile, digest, cfg.Settings.AllowedSettings())
	}
	return []daemon.Option{
		daemon.WithAllowed(func(sc allow.Scope) (bool, error) {
			return cfg.allows.Allowed(place, sc)
		}),
		daemon.WithAllowRequest(func(digest string) error {
			return cfg.allows.Request(place, target(digest))
		}),
		daemon.WithAllowRecorder(func(writtenOver allow.Scope, digest string) error {
			_, err := cfg.allows.AllowAddedRule(place, writtenOver, digest)
			return err
		}),
	}
}

// checkApprovalSocket refuses an approval socket inside the workspace,
// which the container mounts and so could reach to answer its own
// requests. Other mounts the daemon cannot see: the runtime directory
// `hostrunner up` uses lies under $XDG_RUNTIME_DIR, which no container
// mounts whole.
func checkApprovalSocket(workspace, socket string) error {
	ws, err := filepath.EvalSymlinks(workspace)
	if err != nil {
		return err
	}
	dir, err := filepath.EvalSymlinks(filepath.Dir(socket))
	if err != nil {
		return err
	}
	if rel, err := filepath.Rel(ws, dir); err == nil && filepath.IsLocal(rel) {
		return fmt.Errorf("approval socket %s lies inside the workspace %s, which the container mounts", socket, workspace)
	}
	return nil
}

// armHandler answers the arms of `hostrunner up`, which arms the daemon on
// every container start with the digest of the rules it validated and the
// daemon settings it resolved. digest is that of the rules the daemon
// serves from rulesFile, which a reread changes; ownSettings are the
// daemon's settings (settings.Settings.ArmSettings, not AllowedSettings:
// the process is compared too), reread among them. The daemon steps aside
// for a new one when the digests differ, when a setting the arm carries is
// not its own or an arm carrying settings lacks a key of the daemon's
// container selector (see changedSettings), when an arm carrying none, from
// an `up` that predates them, does not reread as the daemon does, or when
// watcher has ended and will not follow the arm; otherwise watcher, if
// any, waits for the container of this arm.
func armHandler(
	rulesFile string,
	reread bool,
	ownSettings map[string]string,
	watcher *watch.Watcher,
	log *slog.Logger,
) func(a protocol.Arm, digest string) (stepAside bool) {
	return func(a protocol.Arm, digest string) bool {
		if a.ConfigDigest != digest {
			log.Info("stepping aside: the rules file changed", "rules_file", rulesFile)
			return true
		}
		if rereads := !a.NoReread; a.Settings == nil && rereads != reread {
			log.Info("stepping aside: --no-reread changed", "no_reread", a.NoReread)
			return true
		}
		if changed := changedSettings(ownSettings, a.Settings); len(changed) > 0 {
			var args []any // each key changed, with the daemon's value and the arm's
			for _, name := range changed {
				args = append(args, name, valueOrNone(ownSettings, name)+" → "+valueOrNone(a.Settings, name))
			}
			log.Info("stepping aside: the settings changed", args...)
			return true
		}
		if watcher == nil {
			return false
		}
		if err := watcher.Arm(); err != nil {
			log.Info("stepping aside", "reason", err)
			return true
		}
		return false
	}
}

// valueOrNone is the value of the setting name in m as the log of a step
// aside shows it: "(none)" when m lacks it.
func valueOrNone(m map[string]string, name string) string {
	if v, ok := m[name]; ok {
		return v
	}
	return "(none)"
}

// changedSettings returns the keys, sorted, of the settings in armed
// whose value differs from own; a key own lacks differs, whatever its
// value. A key armed lacks is compared only when armed carries settings
// and the key is one left out when unset (settings.OmittedWhenUnset, the
// container selector's): such a key own has and armed lacks was dropped,
// and differs. Any other key armed lacks is not compared, as an older up
// carried fewer keys.
func changedSettings(own, armed map[string]string) []string {
	var changed []string
	for name, v := range armed {
		if got, ok := own[name]; !ok || got != v {
			changed = append(changed, name)
		}
	}
	if armed != nil {
		for name := range own {
			if _, ok := armed[name]; !ok && settings.OmittedWhenUnset(name) {
				changed = append(changed, name)
			}
		}
	}
	slices.Sort(changed)
	return changed
}
