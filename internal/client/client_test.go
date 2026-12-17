package client_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/kravlab/hostrunner/internal/activation"
	"github.com/kravlab/hostrunner/internal/allow"
	"github.com/kravlab/hostrunner/internal/allow/allowtest"
	"github.com/kravlab/hostrunner/internal/approval"
	"github.com/kravlab/hostrunner/internal/client"
	"github.com/kravlab/hostrunner/internal/daemon"
	"github.com/kravlab/hostrunner/internal/launch"
	"github.com/kravlab/hostrunner/internal/protocol"
	"github.com/kravlab/hostrunner/internal/rules"
	"github.com/kravlab/hostrunner/internal/serving"
	"github.com/kravlab/hostrunner/internal/settings"
	"github.com/kravlab/hostrunner/internal/transport"
	"github.com/kravlab/hostrunner/internal/workspace"
)

const containerRoot = "/workspaces/app"

// harness is a daemon serving a temporary host workspace over a temporary
// socket, and approval sessions over its approval socket beside the
// socket's directory, torn down when the test ends; in perRequestMode, an
// activation socket that `up` armed, which hands each connection to a
// request process instead (see upPerRequest and serveRequests), and an
// approval socket that nothing listens on until a session starts its hub
// there.
type harness struct {
	transport      transport.Unix
	hostRoot       string
	runtimeDir     string // the directory holding the socket
	approvalSocket string // the daemon's, or in perRequestMode the hub's, approval socket
	rulesFile      string // the rules file a session adds rules to
	stop           func() // shuts the daemon down; safe to call more than once
	served         *serveResult
	// unitDir is where a session looks for activation sockets
	// (approval.Config.UnitDir), shared by the runtime directories beside
	// runtimeDir (see unitDirOf); in perRequestMode the .socket unit of
	// runtimeDir is there.
	unitDir string
	// serving is what the harness does as its mode serves the socket: a
	// daemonHarness or a perRequestHarness.
	serving modeHarness
}

// modeHarness is the part of a harness that depends on its mode (see
// mode.serve): the daemon of daemonMode (daemonHarness), or the activation
// socket, request processes and session hub of perRequestMode
// (perRequestHarness).
type modeHarness interface {
	// daemon returns the daemon serving the harness, for what serve tells
	// it besides its sockets (e.g. MountChecked); a perRequestMode harness
	// has none, which fails t.
	daemon(t *testing.T) *daemon.Server
	// perRequest returns the perRequestMode part of the harness; a
	// daemonMode harness has none, which fails t.
	perRequest(t *testing.T) *perRequestHarness
	// mountChecked brings the harness the result err of the attach-time
	// mount check (see harness.mountChecked).
	mountChecked(err error)
	// hub is the hub a session makes on the approval socket
	// (approval.Config.Hub): nil in daemonMode, where the daemon listens
	// there.
	hub() approval.HubFactory
	// listenApprovals makes the approval socket of h, this harness, listen
	// without a session serving it (see harness.listenApprovals).
	listenApprovals(t *testing.T, h harness)
	// serveLater serves the rules content of h, this harness, from now on
	// besides the policy the harness serves (see harness.serveLater).
	serveLater(t *testing.T, h harness, content string)
	// injectingHub returns the harness's part with the injected hub (see
	// harness.injectingHub).
	injectingHub() modeHarness
	// logs is the log lines of the harness a test reads (see harness.logs).
	logs(log *lockedBuffer) logText
	// allowEdit allows content of digest of the rules file of h, this
	// harness (see harness.allowEdit).
	allowEdit(t *testing.T, h harness, digest string)
	// damageAllowStore breaks the allow store the harness checks its rules
	// file's allow in (see harness.damageAllowStore).
	damageAllowStore(t *testing.T)
	// stopHub stops the hub answering on the approval socket of h, this
	// harness, as a stop of its activation socket does besides (see
	// harness.stopHub).
	stopHub(t *testing.T, h harness)
}

// daemonHarness is the part of a daemonMode harness: srv, the daemon
// serving its sockets.
type daemonHarness struct {
	srv *daemon.Server
}

// daemon returns srv.
func (d *daemonHarness) daemon(*testing.T) *daemon.Server { return d.srv }

// perRequest fails t: a daemon serves no request processes.
func (*daemonHarness) perRequest(t *testing.T) *perRequestHarness {
	t.Helper()
	t.Fatal("a daemonMode harness has no request processes")
	return nil
}

// mountChecked gives the daemon err at once, as its watcher does once it
// attached.
func (d *daemonHarness) mountChecked(err error) { d.srv.MountChecked(time.Time{}, err) }

// hub returns nil: the daemon listens on the approval socket.
func (*daemonHarness) hub() approval.HubFactory { return nil }

// listenApprovals does nothing: the daemon's approval socket listens
// already.
func (*daemonHarness) listenApprovals(*testing.T, harness) {}

// serveLater does nothing: the daemon serves the policy the test sets.
func (*daemonHarness) serveLater(*testing.T, harness, string) {}

// injectingHub returns d: the daemon is its own hub.
func (d *daemonHarness) injectingHub() modeHarness { return d }

// logs returns log, where the daemon writes every line.
func (*daemonHarness) logs(log *lockedBuffer) logText { return log }

// allowEdit does nothing: the daemons of these tests check no allow.
func (*daemonHarness) allowEdit(*testing.T, harness, string) {}

// damageAllowStore does nothing: a daemon of these tests checks the allow
// with a function the test breaks itself.
func (*daemonHarness) damageAllowStore(*testing.T) {}

// stopHub does nothing: the daemon, which h.stop stops, is its own hub.
func (*daemonHarness) stopHub(*testing.T, harness) {}

// perRequestHarness is the part of a perRequestMode harness.
type perRequestHarness struct {
	// hubFactory makes a session's hub on the approval socket
	// (approval.Config.Hub), the one of `hostrunner approve`
	// (serving.ApprovalHub), which prepares it from what up left in the
	// runtime directory, or the injected one (see injectingHub).
	hubFactory approval.HubFactory
	// hubLog is the daemon log of the runtime directory, which the hub
	// writes to (see logs); empty for an injected hub, which writes where
	// the request processes do.
	hubLog string
	// injectedHub is the hub of a session as a Server of the policy and
	// the options of the harness's setup (see injectingHub).
	injectedHub approval.HubFactory
	// attach is the result of the attach-time mount check each Server
	// serveInjected starts is given as it starts (see mountChecked);
	// request processes find none, the mount check being off.
	attach *attachResult
	// allows is the allow store, and the place and settings, the request
	// processes check the allow of their rules file in (see allowStoreAt).
	allows allowStore
	// rearm arms the activation socket again as `up` does, once a test
	// removed what up left (see upPerRequest), with the rules file as it
	// is then.
	rearm func(t *testing.T)
}

// daemon fails t: request processes serve the socket, no daemon.
func (*perRequestHarness) daemon(t *testing.T) *daemon.Server {
	t.Helper()
	t.Fatal("a perRequestMode harness has no daemon")
	return nil
}

// perRequest returns p.
func (p *perRequestHarness) perRequest(*testing.T) *perRequestHarness { return p }

// mountChecked has every Server serveInjected starts from now on get err
// before it serves its request, as each request process makes that check
// itself.
func (p *perRequestHarness) mountChecked(err error) {
	p.attach.mu.Lock()
	defer p.attach.mu.Unlock()
	p.attach.set, p.attach.err = true, err
}

// hub returns hubFactory.
func (p *perRequestHarness) hub() approval.HubFactory { return p.hubFactory }

// listenApprovals starts a hub on the approval socket of h with
// hubFactory, as a session that finds nothing listening does, which
// listens until the test ends, and has a session serve it once and leave
// it (see harness.listenApprovals).
func (p *perRequestHarness) listenApprovals(t *testing.T, h harness) {
	t.Helper()
	serve, _, err := p.hubFactory(t.Context(), h.approvalSocket, 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- serve(ctx) }()
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil {
			t.Errorf("the hub: %v", err)
		}
	})
	helloThenServe(t, h, func() {}, protocol.Serve{}).Close()
	deadline := time.Now().Add(5 * time.Second)
	for helloInfo(t, h.approvalSocket).Served {
		if time.Now().After(deadline) {
			t.Fatal("the hub is still served after its session left")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// serveLater writes content into the rules file of h and allows it, as a
// human on the host edits and allows it, for the request processes and
// the hub of `hostrunner approve`, which read the rules file.
func (p *perRequestHarness) serveLater(t *testing.T, h harness, content string) {
	t.Helper()
	writeRules(t, h.rulesFile, content)
	if err := p.allows.keep(h.rulesFile, rules.ContentDigest([]byte(content)), []byte(content)); err != nil {
		t.Fatal(err)
	}
}

// injectingHub returns a copy of p whose hub is injectedHub, logging where
// the request processes do.
func (p *perRequestHarness) injectingHub() modeHarness {
	injected := *p
	injected.hubFactory, injected.hubLog = p.injectedHub, ""
	return &injected
}

// logs returns the lines of the request processes, which write to log,
// followed by those of the hub of a session, which writes to the daemon
// log of the runtime directory (see hubLogged), or log alone for an
// injected hub, which writes there too.
func (p *perRequestHarness) logs(log *lockedBuffer) logText {
	if p.hubLog == "" {
		return log
	}
	return hubLogged{requests: log, hubLog: p.hubLog}
}

// allowEdit allows the content of digest of the rules file of h in
// allows, as a human on the host does (hostrunner allow).
func (p *perRequestHarness) allowEdit(t *testing.T, h harness, digest string) {
	t.Helper()
	scope := allow.Scope{Digest: digest, Settings: p.allows.settings}
	allowtest.Allow(t, p.allows.store, p.allows.place(), allow.Target{RulesFile: h.rulesFile, Scope: scope})
}

// damageAllowStore damages the allow file of allows (see damageAllowFile).
func (p *perRequestHarness) damageAllowStore(t *testing.T) {
	t.Helper()
	damageAllowFile(t, p.allows)
}

// stopHub stops the hub answering on the approval socket of h (see
// stop.Run) and waits, as stop.Run then does, until it has ended, once
// nothing accepts on its socket.
func (*perRequestHarness) stopHub(t *testing.T, h harness) {
	t.Helper()
	if err := launch.StopHub(t.Context(), h.runtimeDir); err != nil {
		t.Fatal(err)
	}
	if err := launch.WaitStopped(t.Context(), h.approvalSocket, 5*time.Second); err != nil {
		t.Fatal(err)
	}
}

// attachResult is the result of the attach-time mount check that the
// Servers serveInjected starts for a perRequestMode harness are given, as
// `hostrunner request` gives its Server the check of the containers it
// finds before it serves (daemon.Server.MountChecked): none until the test
// sets one, the check then staying pending, as with no container found. It
// is safe for concurrent use.
type attachResult struct {
	mu  sync.Mutex
	set bool
	err error
}

// give gives srv, a new request process's Server, the result set, if one
// is, before it serves.
func (r *attachResult) give(srv *daemon.Server) {
	r.mu.Lock()
	set, err := r.set, r.err
	r.mu.Unlock()
	if set {
		srv.MountChecked(time.Time{}, err)
	}
}

// mountChecked brings h the result err of the attach-time mount check (nil
// for a pass): in daemonMode the daemon gets it at once, as from its
// watcher once it attached; in perRequestMode every Server serveInjected
// starts from then on gets it before it serves its request, as each
// request process makes that check itself.
func (h harness) mountChecked(err error) { h.serving.mountChecked(err) }

// daemon returns the daemon of h, a daemonMode harness, for what serve
// tells it besides its sockets (e.g. MountChecked).
func (h harness) daemon(t *testing.T) *daemon.Server {
	t.Helper()
	return h.serving.daemon(t)
}

// perRequest returns the perRequestMode part of h, a perRequestMode
// harness.
func (h harness) perRequest(t *testing.T) *perRequestHarness {
	t.Helper()
	return h.serving.perRequest(t)
}

// hub is the hub a session makes on h's approval socket
// (approval.Config.Hub): in perRequestMode the one of `hostrunner approve`
// (serving.ApprovalHub), which prepares it from what up left in the
// runtime directory; nil in daemonMode, where the daemon listens there.
func (h harness) hub() approval.HubFactory { return h.serving.hub() }

// damageAllowStore breaks, in perRequestMode, the allow store the request
// processes and the hub check the allow of the rules file in: its allow
// file is damaged (see damageAllowFile). The daemons of these tests check
// the allow with a function the test breaks itself, so in daemonMode it
// does nothing.
func (h harness) damageAllowStore(t *testing.T) {
	t.Helper()
	h.serving.damageAllowStore(t)
}

// stopHub does, in perRequestMode, what a stop of the activation socket
// does besides ending it (h.stop ends the activation socket alone): it
// stops the hub answering on the approval socket and waits until it has
// ended. In daemonMode, whose daemon is its own hub, it does nothing.
func (h harness) stopHub(t *testing.T) {
	t.Helper()
	h.serving.stopHub(t, h)
}

// unitDirOf is the unit directory of the activation sockets of the
// runtime directories under root, as `up` installs their units, so that
// a session listing root finds them (activation.Find).
func unitDirOf(root string) string { return filepath.Join(root, "units") }

// mode is how a harness serves the container's socket.
type mode string

const (
	// daemonMode serves it with one Server for the harness's lifetime, as
	// a daemon does, with an approval socket.
	daemonMode mode = "daemon"
	// perRequestMode hands each connection to a request process
	// (serving.ServeRequest), as an activation socket that `up` armed
	// does, which serves it as the arm record and the files beside the
	// runtime directory say, and whose approvals go through the hub of a
	// session, if one listens on the approval socket.
	perRequestMode mode = "per-request"
)

// forEachMode runs f as a subtest for each mode, named by it.
func forEachMode(t *testing.T, f func(t *testing.T, m mode)) {
	t.Helper()
	for _, m := range []mode{daemonMode, perRequestMode} {
		t.Run(string(m), func(t *testing.T) { f(t, m) })
	}
}

// allowAll is a policy that allows every command, for tests about
// everything but the rules.
type allowAll struct{}

func (allowAll) Check([]string) (rules.Allowed, error) { return rules.Allowed{}, nil }

// startDaemon starts, in mode m, a daemon with the given policy, or one
// allowing every command.
func (m mode) startDaemon(t *testing.T, policies ...daemon.Policy) harness {
	t.Helper()
	return m.startLoggingDaemon(t, slog.New(slog.DiscardHandler), policies...)
}

// startLoggingDaemon is startDaemon with the daemon logging to log.
func (m mode) startLoggingDaemon(t *testing.T, log *slog.Logger, policies ...daemon.Policy) harness {
	t.Helper()
	var p daemon.Policy = allowAll{}
	if len(policies) > 0 {
		p = policies[0]
	}
	return m.startDaemonWith(t, log, p)
}

// startDaemonWith is startLoggingDaemon with policy p and the Server
// options opts besides its approval socket; in perRequestMode they go only
// to an injected hub (see harness.injectingHub), the request processes and
// the hub of `hostrunner approve` reading theirs from what up left (see
// startDaemonTuned).
func (m mode) startDaemonWith(t *testing.T, log *slog.Logger, p daemon.Policy, opts ...daemon.Option) harness {
	t.Helper()
	return m.startDaemonTuned(t, log, p, nil, opts...)
}

// startDaemonTuned is startDaemonWith with, in perRequestMode, the
// settings `up` arms the request processes with changed by tune (see
// requestArm.tune), which say what opts say to the daemon and an injected
// hub.
func (m mode) startDaemonTuned(
	t *testing.T, log *slog.Logger, p daemon.Policy, tune func(*settings.Settings), opts ...daemon.Option,
) harness {
	t.Helper()
	base := realTempDir(t)
	setup := func(string) (daemon.Policy, []daemon.Option) { return p, opts }
	return m.startHarnessGiving(t, log, base, appRoot(base), setup, requestArm{tune: tune})
}

// startDaemonInjected is startDaemonWith for a test that brings the mount
// check itself (daemon.WithMountCheck, harness.mountChecked), or a policy
// no rules file can say (see startAllowingAnyProgram): in
// perRequestMode each connection goes to a Server of p and opts in place of
// a request process (see serveInjected).
func (m mode) startDaemonInjected(t *testing.T, log *slog.Logger, p daemon.Policy, opts ...daemon.Option) harness {
	t.Helper()
	base := realTempDir(t)
	setup := func(string) (daemon.Policy, []daemon.Option) { return p, opts }
	return m.startHarnessGiving(t, log, base, appRoot(base), setup, requestArm{injected: true})
}

// startAllowingAnyProgram is startDaemon for a test of the checks on the
// program after the rules allow it, run by a relative path (./script): no
// rule can name such a program, so a request process refuses it before
// those checks, and in perRequestMode each connection goes to a Server of
// allowAll in place of a request process (see startDaemonInjected).
func (m mode) startAllowingAnyProgram(t *testing.T) harness {
	t.Helper()
	return m.startDaemonInjected(t, slog.New(slog.DiscardHandler), allowAll{})
}

// startHarness starts, in mode m, a daemon on a new host workspace, whose
// rules file lies at its .devcontainer/hostrun.yaml; setup returns, for that
// path, the policy the daemon serves and the Server options besides its
// approval socket.
func (m mode) startHarness(
	t *testing.T, log *slog.Logger, setup func(rulesFile string) (daemon.Policy, []daemon.Option),
) harness {
	t.Helper()
	return m.startHarnessAt(t, log, realTempDir(t), setup)
}

// realTempDir returns a new temporary directory, its path free of symlinks.
func realTempDir(t *testing.T) string {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return dir
}

// appRoot is the host workspace of a harness whose runtime directory is
// base.
func appRoot(base string) string { return filepath.Join(base, "app") }

// startHarnessAt is startHarness with the daemon's runtime directory, its
// socket's, at base, the host workspace in it: a daemon started again at
// the same base serves the same sockets.
func (m mode) startHarnessAt(
	t *testing.T, log *slog.Logger, base string, setup func(rulesFile string) (daemon.Policy, []daemon.Option),
) harness {
	t.Helper()
	return m.startHarnessGiving(t, log, base, appRoot(base), setup, requestArm{})
}

// startSymlinkedDaemon starts a daemon serving policy p on a new host
// workspace that it is handed through a symlink, base/link, to the
// workspace's real path.
func (m mode) startSymlinkedDaemon(t *testing.T, p daemon.Policy) harness {
	t.Helper()
	base := realTempDir(t)
	link := filepath.Join(base, "link")
	if err := os.Symlink(appRoot(base), link); err != nil {
		t.Fatal(err)
	}
	setup := func(string) (daemon.Policy, []daemon.Option) { return p, nil }
	return m.startHarnessGiving(t, slog.New(slog.DiscardHandler), base, link, setup, requestArm{})
}

// startHarnessGiving is startHarnessAt with the workspace, appRoot(base),
// handed to the daemon as given, which may be a path leading to it through
// a symlink. In perRequestMode `up` arms the activation socket as ra says
// (see upPerRequest), with the rules of the policy setup returns written
// into the rules file (see writePolicyRules), and each connection goes to a
// request process (see serveRequests), which relays its approvals through
// the session's hub on the approval socket; that hub, which a session makes
// with the harness's hub as it starts (see startSession), is the one of
// `hostrunner approve` (serving.ApprovalHub), which prepares itself from
// what up left and logs to the daemon log of base (see harness.logs), or,
// for harness.injectingHub, a Server of the policy and the options setup
// returns.
func (m mode) startHarnessGiving(
	t *testing.T, log *slog.Logger, base, given string,
	setup func(rulesFile string) (daemon.Policy, []daemon.Option), ra requestArm,
) harness {
	t.Helper()
	hostRoot := appRoot(base)
	if err := os.MkdirAll(filepath.Join(hostRoot, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	mapper, err := workspace.NewMapper(given, containerRoot)
	if err != nil {
		t.Fatal(err)
	}
	tr := transport.Unix{Path: filepath.Join(base, launch.SocketName)} // where `up` puts it
	l, err := tr.Listen()
	if err != nil {
		t.Fatal(err)
	}
	approvalSocket := launch.ApprovalSocket(base)
	ctx, cancel := context.WithCancel(context.Background())
	served := &serveResult{done: make(chan struct{})}
	rulesFile := rulesFileOf(hostRoot)
	p, opts := setup(rulesFile)
	start := harnessStart{
		ctx: ctx, l: l, served: served, base: base, given: given, approvalSocket: approvalSocket,
		rulesFile: rulesFile, mapper: mapper, p: p, opts: opts, log: log, ra: ra,
	}
	part := m.serve(t, start)
	stop := sync.OnceFunc(func() {
		cancel()
		<-served.done
		if served.err != nil {
			t.Errorf("Serve: %v", served.err)
		}
	})
	t.Cleanup(stop)
	return harness{
		transport:      tr,
		hostRoot:       hostRoot,
		runtimeDir:     base,
		approvalSocket: approvalSocket,
		rulesFile:      rulesFile,
		stop:           stop,
		served:         served,
		unitDir:        unitDirOf(filepath.Dir(base)),
		serving:        part,
	}
}

// harnessStart is what a mode serves a harness's socket with (see
// mode.serve): l, the socket, served until ctx ends, what that returned
// recorded in served; base, the runtime directory, given, the workspace
// as handed to the daemon, and mapper, its mapping; approvalSocket and
// rulesFile, the harness's; p and opts, the policy and the Server options
// besides the approval socket its setup returned; log, the logger the
// harness was started with; and ra, how `up` arms an activation socket.
type harnessStart struct {
	ctx            context.Context
	l              net.Listener
	served         *serveResult
	base, given    string
	approvalSocket string
	rulesFile      string
	mapper         *workspace.Mapper
	p              daemon.Policy
	opts           []daemon.Option
	log            *slog.Logger
	ra             requestArm
}

// serve serves the harness's socket as m does, as s says, and returns the
// part of the harness that depends on m: the one place a mode picks how a
// harness serves.
func (m mode) serve(t *testing.T, s harnessStart) modeHarness {
	t.Helper()
	if m == daemonMode {
		return serveDaemon(t, s)
	}
	return servePerRequest(t, s)
}

// serveDaemon serves s.l with one Server for the harness's lifetime, as a
// daemon does, with an approval socket at s.approvalSocket.
func serveDaemon(t *testing.T, s harnessStart) *daemonHarness {
	t.Helper()
	al, err := transport.Unix{Path: s.approvalSocket}.Listen()
	if err != nil {
		t.Fatal(err)
	}
	opts := append([]daemon.Option{daemon.WithApprovals(al, s.rulesFile)}, s.opts...)
	srv := daemon.New(s.mapper, s.p, s.log, opts...)
	go func() {
		s.served.err = srv.Serve(s.ctx, s.l)
		close(s.served.done)
	}()
	return &daemonHarness{srv: srv}
}

// servePerRequest has `up` arm s.l as an activation socket as s.ra says
// (see upPerRequest), with the rules of s.p written into the rules file
// (see writePolicyRules), and hands each connection to a request process
// (see serveRequests), or, for s.ra.injected, to a Server of s.p and
// s.opts (see serveInjected), which relays its approvals through the
// session's hub on the approval socket (see startHarnessGiving).
func servePerRequest(t *testing.T, s harnessStart) *perRequestHarness {
	t.Helper()
	writePolicyRules(t, s.rulesFile, s.p)
	set := harnessSettings(s.rulesFile, s.ra.tune)
	allows := allowStoreAt(s.base, s.given, s.rulesFile, set)
	unitDir := unitDirOf(filepath.Dir(s.base))
	rearm := func(t *testing.T) {
		t.Helper()
		upPerRequest(t, allows, s.given, unitDir, set, s.ra.testAllows)
	}
	rearm(t)
	standing := daemon.StandingFiles{Path: activation.StandingFile(s.base), Lock: activation.StandingLockFile(s.base)}
	attach := &attachResult{}
	if s.ra.injected {
		requestOpts := append([]daemon.Option{daemon.WithSessionSocket(s.approvalSocket, standing)}, s.opts...)
		go func() {
			s.served.err = serveInjected(s.ctx, s.l, s.mapper, s.p, s.log, requestOpts, attach.give)
			close(s.served.done)
		}()
	} else {
		failed := func(err error) { t.Logf("a request process failed: %v", err) }
		go func() {
			s.served.err = serveRequests(s.ctx, s.l, s.base, s.log, failed)
			close(s.served.done)
		}()
	}
	injectedHub := func(
		_ context.Context, socket string, after uint64, inherited net.Listener,
	) (func(context.Context) error, bool, error) {
		hl, err := transport.Unix{Path: socket}.ListenOn(inherited)
		if err != nil {
			return nil, false, err
		}
		hubOpts := append([]daemon.Option{daemon.WithApprovals(hl, s.rulesFile), daemon.WithHub(standing, after)}, s.opts...)
		return daemon.New(s.mapper, s.p, s.log, hubOpts...).ServeApprovals, true, nil
	}
	return &perRequestHarness{
		hubFactory:  serving.ApprovalHub("", unitDir),
		hubLog:      filepath.Join(s.base, launch.LogName),
		injectedHub: injectedHub,
		attach:      attach,
		allows:      allows,
		rearm:       rearm,
	}
}

// listenApprovals makes h's approval socket listen without a session
// serving it: a daemon's listens already; in perRequestMode it starts a
// hub there with h.hub, as a session that finds nothing listening does
// (see approval.Config.Hub), which listens until the test ends. A session
// serves that hub once and leaves it, as a session whose hub listens
// while it serves another daemon: a hub no session served yet holds its
// answer to a relay until one does.
func (h harness) listenApprovals(t *testing.T) {
	t.Helper()
	h.serving.listenApprovals(t, h)
}

// helloInfo says Hello on the approval socket at socket and returns the
// DaemonInfo it is answered with.
func helloInfo(t *testing.T, socket string) protocol.DaemonInfo {
	t.Helper()
	conn, err := transport.Unix{Path: socket}.Dial(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	hello := protocol.Hello{Version: protocol.ApprovalVersion}
	if err := protocol.WriteJSON(conn, protocol.FrameHello, hello); err != nil {
		t.Fatal(err)
	}
	f, err := protocol.ReadFrame(conn)
	if err != nil {
		t.Fatal(err)
	}
	var info protocol.DaemonInfo
	if err := protocol.DecodeJSON(f, &info); err != nil {
		t.Fatal(err)
	}
	return info
}

// serveResult is what the harness's Serve, or serveRequests in
// perRequestMode, returned, once done is closed.
type serveResult struct {
	done chan struct{}
	err  error
}

// waitServed waits for the daemon to stop by itself, without the harness
// stopping it, and checks Serve returned nil.
func (h harness) waitServed(t *testing.T) {
	t.Helper()
	select {
	case <-h.served.done:
		if h.served.err != nil {
			t.Fatalf("Serve: %v", h.served.err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the daemon did not stop")
	}
}

// arm arms the daemon of h as `hostrunner up` does, on its approval
// socket, with a, waits for its answer and returns it.
func (h harness) arm(t *testing.T, a protocol.Arm) protocol.Armed {
	t.Helper()
	conn, err := transport.Unix{Path: h.approvalSocket}.Dial(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	a.Version = protocol.Version
	if err := protocol.WriteJSON(conn, protocol.FrameArm, a); err != nil {
		t.Fatal(err)
	}
	f, err := protocol.ReadFrame(conn)
	var armed protocol.Armed
	if err != nil || f.Type != protocol.FrameArmed || protocol.DecodeJSON(f, &armed) != nil {
		t.Fatalf("frame %v, err %v; want armed", f.Type, err)
	}
	return armed
}

// result is what the user of hostrun observes.
type result struct {
	code           int
	stdout, stderr string
}

func (h harness) run(t *testing.T, cwd, stdin string, argv ...string) result {
	t.Helper()
	var stdout, stderr bytes.Buffer
	code := client.Run(context.Background(), h.transport, argv, cwd, strings.NewReader(stdin), &stdout, &stderr)
	return result{code: code, stdout: stdout.String(), stderr: stderr.String()}
}

func TestRunStreamsOutputAndPropagatesExitCode(t *testing.T) {
	forEachMode(t, func(t *testing.T, m mode) {
		h := m.startDaemon(t)
		got := h.run(t, containerRoot, "", "sh", "-c", "echo out; echo err >&2; exit 3")
		want := result{code: 3, stdout: "out\n", stderr: "err\n"}
		if got != want {
			t.Fatalf("got %+v, want %+v", got, want)
		}
	})
}

func TestRunForwardsStdin(t *testing.T) {
	forEachMode(t, func(t *testing.T, m mode) {
		h := m.startDaemon(t)
		got := h.run(t, containerRoot, "hello\nworld\n", "cat")
		if want := (result{stdout: "hello\nworld\n"}); got != want {
			t.Fatalf("got %+v, want %+v", got, want)
		}
	})
}

func TestRunStreamsOutputLargerThanOneFrame(t *testing.T) {
	forEachMode(t, func(t *testing.T, m mode) {
		h := m.startDaemon(t)
		const size = 3 * protocol.MaxPayload
		got := h.run(t, containerRoot, "", "head", "-c", strconv.Itoa(size), "/dev/zero")
		if got.code != 0 || len(got.stdout) != size || got.stderr != "" {
			t.Fatalf("got code %d, %d stdout bytes, stderr %q; want 0, %d, empty", got.code, len(got.stdout), got.stderr, size)
		}
	})
}

func TestRunMirrorsContainerCwdOnHost(t *testing.T) {
	forEachMode(t, func(t *testing.T, m mode) {
		h := m.startDaemon(t)
		got := h.run(t, containerRoot+"/sub", "", "pwd")
		if want := (result{stdout: filepath.Join(h.hostRoot, "sub") + "\n"}); got != want {
			t.Fatalf("got %+v, want %+v", got, want)
		}
	})
}

func TestRunRejectsCwdOutsideWorkspace(t *testing.T) {
	forEachMode(t, func(t *testing.T, m mode) {
		h := m.startDaemon(t)
		got := h.run(t, "/etc", "", "pwd")
		if got.code != protocol.ExitRejected || got.stdout != "" || !strings.HasPrefix(got.stderr, "hostrun: ") {
			t.Fatalf("got %+v, want code %d, no stdout, hostrun error", got, protocol.ExitRejected)
		}
	})
}

func TestRunReportsUnknownCommand(t *testing.T) {
	forEachMode(t, func(t *testing.T, m mode) {
		h := m.startDaemon(t)
		got := h.run(t, containerRoot, "", "hostrunner-no-such-command")
		if got.code != protocol.ExitNotFound || !strings.HasPrefix(got.stderr, "hostrun: ") {
			t.Fatalf("got %+v, want code %d with a hostrun error", got, protocol.ExitNotFound)
		}
	})
}

func TestRunReportsTerminationBySignal(t *testing.T) {
	forEachMode(t, func(t *testing.T, m mode) {
		h := m.startDaemon(t)
		got := h.run(t, containerRoot, "", "sh", "-c", "kill -TERM $$")
		if want := 128 + int(syscall.SIGTERM); got.code != want {
			t.Fatalf("got code %d, want %d", got.code, want)
		}
	})
}

func TestRunUsesHostEnvironment(t *testing.T) {
	forEachMode(t, func(t *testing.T, m mode) {
		t.Setenv("HOSTRUNNER_TEST_VAR", "from-host")
		h := m.startDaemon(t)
		got := h.run(t, containerRoot, "", "sh", "-c", "printf %s \"$HOSTRUNNER_TEST_VAR\"")
		if want := (result{stdout: "from-host"}); got != want {
			t.Fatalf("got %+v, want %+v", got, want)
		}
	})
}

func TestRunRejectsEmptyCommand(t *testing.T) {
	forEachMode(t, func(t *testing.T, m mode) {
		h := m.startDaemon(t)
		got := h.run(t, containerRoot, "")
		if got.code != protocol.ExitHostrunError || !strings.Contains(got.stderr, "usage") {
			t.Fatalf("got %+v, want code %d with usage", got, protocol.ExitHostrunError)
		}
	})
}

func TestRunFailsWhenDaemonIsUnreachable(t *testing.T) {
	var stdout, stderr bytes.Buffer
	tr := transport.Unix{Path: filepath.Join(t.TempDir(), "missing.sock")}
	code := client.Run(context.Background(), tr, []string{"true"}, containerRoot, strings.NewReader(""), &stdout, &stderr)
	if code != protocol.ExitHostrunError || !strings.HasPrefix(stderr.String(), "hostrun: ") {
		t.Fatalf("got code %d, stderr %q; want %d with a hostrun error", code, stderr.String(), protocol.ExitHostrunError)
	}
}

// rawRequest sends req on a fresh connection and returns the first
// status frame (Exit or Error) the daemon answers with.
func (h harness) rawRequest(t *testing.T, req protocol.Request) protocol.Frame {
	t.Helper()
	payload, err := json.Marshal(req)
	if err != nil {
		t.Fatal(err)
	}
	f, _ := h.rawFrame(t, protocol.FrameRequest, string(payload))
	return f
}

// rawFrame sends payload as a frame of type typ on a fresh connection and
// returns the first frame the daemon answers with that is neither output
// nor stdin credit, and the stdout before it.
func (h harness) rawFrame(t *testing.T, typ protocol.FrameType, payload string) (protocol.Frame, string) {
	t.Helper()
	conn, err := h.transport.Dial(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if err := protocol.WriteFrame(conn, protocol.Frame{Type: typ, Payload: []byte(payload)}); err != nil {
		t.Fatal(err)
	}
	var stdout strings.Builder
	for {
		f, err := protocol.ReadFrame(conn)
		if err != nil {
			t.Fatal(err)
		}
		switch f.Type {
		case protocol.FrameStdout:
			stdout.Write(f.Payload)
		case protocol.FrameStderr, protocol.FrameStdinCredit:
		default:
			return f, stdout.String()
		}
	}
}

func TestDaemonRejectsProtocolViolations(t *testing.T) {
	forEachMode(t, func(t *testing.T, m mode) {
		h := m.startDaemon(t)
		cases := map[string]protocol.Request{
			"version mismatch": {Version: protocol.Version + 1, Argv: []string{"true"}, Cwd: containerRoot},
			"empty argv":       {Version: protocol.Version, Cwd: containerRoot},
		}
		for name, req := range cases {
			t.Run(name, func(t *testing.T) {
				f := h.rawRequest(t, req)
				var e protocol.Error
				if f.Type != protocol.FrameError {
					t.Fatalf("got frame type %d, want FrameError", f.Type)
				}
				if err := protocol.DecodeJSON(f, &e); err != nil {
					t.Fatal(err)
				}
				if e.Code != protocol.ExitHostrunError {
					t.Fatalf("got code %d, want %d", e.Code, protocol.ExitHostrunError)
				}
			})
		}
	})
}

// readStdoutLine reads frames until the first stdout line and returns it.
func readStdoutLine(t *testing.T, conn net.Conn) string {
	t.Helper()
	var out []byte
	for {
		f, err := protocol.ReadFrame(conn)
		if err != nil {
			t.Fatalf("read frame: %v", err)
		}
		if f.Type != protocol.FrameStdout {
			continue
		}
		out = append(out, f.Payload...)
		if i := bytes.IndexByte(out, '\n'); i >= 0 {
			return string(out[:i])
		}
	}
}

func TestDaemonKillsCommandAndItsChildrenWhenClientDisconnects(t *testing.T) {
	forEachMode(t, func(t *testing.T, m mode) {
		h := m.startDaemon(t)
		// The shell stays the direct child; the sleep is a grandchild in its
		// process group, as ssh is under git.
		conn := h.startRaw(t, "sh", "-c", "sleep 60 & echo $!; wait")
		pid, err := strconv.Atoi(readStdoutLine(t, conn))
		if err != nil {
			t.Fatal(err)
		}
		conn.Close()
		waitForExit(t, pid)
	})
}

// endlessReader is a stdin that never ends, like `yes | hostrun ...`.
type endlessReader struct{}

func (endlessReader) Read(p []byte) (int, error) {
	clear(p)
	return len(p), nil
}

// firstLineWriter delivers the first line written to it on a channel.
type firstLineWriter struct {
	line chan string // buffered, receives exactly one line

	mu   sync.Mutex
	buf  []byte
	sent bool
}

func (w *firstLineWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.buf = append(w.buf, p...)
	if i := bytes.IndexByte(w.buf, '\n'); i >= 0 && !w.sent {
		w.line <- string(w.buf[:i])
		w.sent = true
	}
	return len(p), nil
}

// waitForExit fails the test unless process pid is gone within 5 s.
func waitForExit(t *testing.T, pid int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for syscall.Kill(pid, 0) == nil {
		if time.Now().After(deadline) {
			syscall.Kill(pid, syscall.SIGKILL)
			t.Fatalf("process %d still alive", pid)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestInterruptKillsCommandThatIgnoresFloodedStdin(t *testing.T) {
	forEachMode(t, func(t *testing.T, m mode) {
		h := m.startDaemon(t)
		ctx, cancel := context.WithCancel(context.Background())
		stdout := &firstLineWriter{line: make(chan string, 1)}
		codeCh := make(chan int, 1)
		go func() {
			argv := []string{"sh", "-c", "echo $$; exec sleep 60"}
			codeCh <- client.Run(ctx, h.transport, argv, containerRoot, endlessReader{}, stdout, io.Discard)
		}()
		pid, err := strconv.Atoi(<-stdout.line)
		if err != nil {
			t.Fatal(err)
		}
		time.Sleep(200 * time.Millisecond) // let stdin back up behind the sleeping command
		cancel()

		if code := <-codeCh; code != exitInterrupted {
			t.Errorf("got code %d, want %d", code, exitInterrupted)
		}
		waitForExit(t, pid)
	})
}

// exitInterrupted is the conventional exit code after Ctrl+C (128 + SIGINT).
const exitInterrupted = 130

func TestRunReportsInterruption(t *testing.T) {
	forEachMode(t, func(t *testing.T, m mode) {
		h := m.startDaemon(t)
		ctx, cancel := context.WithCancel(context.Background())
		stdout := &firstLineWriter{line: make(chan string, 1)}
		var stderr bytes.Buffer
		codeCh := make(chan int, 1)
		go func() {
			argv := []string{"sh", "-c", "echo started; exec sleep 60"}
			codeCh <- client.Run(ctx, h.transport, argv, containerRoot, strings.NewReader(""), stdout, &stderr)
		}()
		<-stdout.line
		cancel()
		if code := <-codeCh; code != exitInterrupted || stderr.String() != "hostrun: interrupted\n" {
			t.Fatalf("got code %d, stderr %q; want %d, %q", code, stderr.String(), exitInterrupted, "hostrun: interrupted\n")
		}
	})
}

// startRaw opens a connection and sends a request for argv, returning the
// connection for the test to drive by hand.
func (h harness) startRaw(t *testing.T, argv ...string) net.Conn {
	t.Helper()
	conn, err := h.transport.Dial(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	req := protocol.Request{Version: protocol.Version, Argv: argv, Cwd: containerRoot}
	if err := protocol.WriteJSON(conn, protocol.FrameRequest, req); err != nil {
		t.Fatal(err)
	}
	return conn
}

// expectHostrunError reads frames until a status frame and asserts it is an
// Error with ExitHostrunError.
func expectHostrunError(t *testing.T, conn net.Conn) {
	t.Helper()
	for {
		f, err := protocol.ReadFrame(conn)
		if err != nil {
			t.Fatalf("connection ended without an error frame: %v", err)
		}
		switch f.Type {
		case protocol.FrameExit:
			t.Fatalf("got FrameExit, want FrameError")
		case protocol.FrameError:
			var e protocol.Error
			if err := protocol.DecodeJSON(f, &e); err != nil {
				t.Fatal(err)
			}
			if e.Code != protocol.ExitHostrunError {
				t.Fatalf("got code %d, want %d", e.Code, protocol.ExitHostrunError)
			}
			return
		}
	}
}

func TestDaemonReportsUnexpectedFrameFromClient(t *testing.T) {
	forEachMode(t, func(t *testing.T, m mode) {
		h := m.startDaemon(t)
		conn := h.startRaw(t, "sleep", "60")
		if err := protocol.WriteFrame(conn, protocol.Frame{Type: protocol.FrameStdout, Payload: []byte("x")}); err != nil {
			t.Fatal(err)
		}
		expectHostrunError(t, conn)
	})
}

func TestDaemonReportsStdinBeyondGrantedCredit(t *testing.T) {
	forEachMode(t, func(t *testing.T, m mode) {
		h := m.startDaemon(t)
		conn := h.startRaw(t, "sleep", "60")
		// The daemon grants StdinWindow up front plus whatever the command's stdin
		// pipe absorbs (64 KiB by default), so four windows exceed any credit.
		// Writing stops once the daemon hangs up on the violation.
		chunk := make([]byte, 32*1024)
		for sent := 0; sent < 4*protocol.StdinWindow; sent += len(chunk) {
			if err := protocol.WriteFrame(conn, protocol.Frame{Type: protocol.FrameStdin, Payload: chunk}); err != nil {
				break
			}
		}
		expectHostrunError(t, conn)
	})
}

func TestRunErrorsDoNotRevealHostPaths(t *testing.T) {
	forEachMode(t, func(t *testing.T, m mode) {
		h := m.startDaemon(t)
		outside := t.TempDir()
		if err := os.Symlink(outside, filepath.Join(h.hostRoot, "escape")); err != nil {
			t.Fatal(err)
		}
		for _, cwd := range []string{containerRoot + "/missing", containerRoot + "/escape"} {
			got := h.run(t, cwd, "", "pwd")
			if got.code != protocol.ExitRejected {
				t.Errorf("cwd %s: got code %d, want %d", cwd, got.code, protocol.ExitRejected)
			}
			if strings.Contains(got.stderr, h.hostRoot) || strings.Contains(got.stderr, outside) {
				t.Errorf("cwd %s: error reveals a host path: %q", cwd, got.stderr)
			}
			if !strings.Contains(got.stderr, cwd) {
				t.Errorf("cwd %s: error does not name the container path: %q", cwd, got.stderr)
			}
		}
	})
}

func TestDaemonChecksVersionBeforeRequestShape(t *testing.T) {
	forEachMode(t, func(t *testing.T, m mode) {
		futures := map[string]string{
			"another shape":       `{"version": 99, "argv": {"program": "git"}}`,
			"invalid UTF-8 bytes": "{\"version\": 99, \"argv\": [\"\xff\"], \"cwd\": \"" + containerRoot + "\"}",
		}
		for name, future := range futures {
			t.Run(name, func(t *testing.T) {
				h := m.startDaemon(t)
				f, _ := h.rawFrame(t, protocol.FrameRequest, future)
				if f.Type != protocol.FrameError {
					t.Fatalf("got frame %v; want FrameError", f.Type)
				}
				var e protocol.Error
				if err := protocol.DecodeJSON(f, &e); err != nil {
					t.Fatal(err)
				}
				if !strings.Contains(e.Message, "version") {
					t.Fatalf("message %q does not mention the version mismatch", e.Message)
				}
			})
		}
	})
}

func TestRunFinishesWhenBackgroundChildHoldsOutputOpen(t *testing.T) {
	forEachMode(t, func(t *testing.T, m mode) {
		h := m.startDaemon(t)
		start := time.Now()
		got := h.run(t, containerRoot, "", "sh", "-c", "sleep 30 & echo done")
		if got.code != 0 || got.stdout != "done\n" {
			t.Fatalf("got %+v, want code 0 and stdout %q", got, "done\n")
		}
		if elapsed := time.Since(start); elapsed > 10*time.Second {
			t.Fatalf("hostrun waited %v for a background child", elapsed)
		}
	})
}

func TestRunReportsDaemonGoingAwayMidCommand(t *testing.T) {
	h := daemonMode.startDaemon(t)
	stdout := &firstLineWriter{line: make(chan string, 1)}
	var stderr bytes.Buffer
	codeCh := make(chan int, 1)
	go func() {
		codeCh <- client.Run(context.Background(), h.transport, []string{"sh", "-c", "echo started; exec sleep 60"}, containerRoot, strings.NewReader(""), stdout, &stderr)
	}()
	<-stdout.line
	h.stop()
	if code := <-codeCh; code != protocol.ExitHostrunError || !strings.HasPrefix(stderr.String(), "hostrun: ") {
		t.Fatalf("got code %d, stderr %q; want %d with a hostrun error", code, stderr.String(), protocol.ExitHostrunError)
	}
}

func TestRunRejectsNonExecutableFile(t *testing.T) {
	forEachMode(t, func(t *testing.T, m mode) {
		h := m.startAllowingAnyProgram(t)
		if err := os.WriteFile(filepath.Join(h.hostRoot, "script"), []byte("#!/bin/sh\necho hi\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		got := h.run(t, containerRoot, "", "./script")
		if got.code != protocol.ExitRejected || got.stdout != "" || !strings.HasPrefix(got.stderr, "hostrun: ") {
			t.Fatalf("got %+v, want code %d with a hostrun error", got, protocol.ExitRejected)
		}
	})
}

// contentPolicy is the policy of rules parsed from content, which a
// perRequestMode harness writes into its rules file for its request
// processes to read (see writePolicyRules).
type contentPolicy struct {
	*rules.Policy
	content string
}

// policy parses a rules config for a test.
func policy(t *testing.T, config string) daemon.Policy {
	t.Helper()
	p, err := rules.Parse([]byte(config))
	if err != nil {
		t.Fatal(err)
	}
	return contentPolicy{Policy: p, content: config}
}

const echoOnly = `
rules:
  - command: echo
    args: any
  - command: sh
    flags:
      allow: [-c]
`

func TestRunAllowsCommandPermittedByRules(t *testing.T) {
	forEachMode(t, func(t *testing.T, m mode) {
		h := m.startDaemon(t, policy(t, echoOnly))
		if got := h.run(t, containerRoot, "", "echo", "hi"); got != (result{stdout: "hi\n"}) {
			t.Fatalf("got %+v", got)
		}
	})
}

func TestRunRejectsCommandDeniedByRules(t *testing.T) {
	forEachMode(t, func(t *testing.T, m mode) {
		h := m.startDaemon(t, policy(t, echoOnly))
		for argv, want := range map[string]string{
			"rm -rf /tmp/x": "hostrun: no rule allows \"rm -rf\"\n",
			"sh -x script":  "hostrun: denied by rule \"sh\": flag -x is not allowed\n",
		} {
			got := h.run(t, containerRoot, "", strings.Fields(argv)...)
			if got != (result{code: protocol.ExitRejected, stderr: want}) {
				t.Errorf("%s: got %+v, want code %d and %q", argv, got, protocol.ExitRejected, want)
			}
		}
	})
}

// A plain refusal and its dry run name only the first reason, though the
// rules find every one (the Rules test lists them all).
func TestRunAndDryRunReportTheFirstReasonOnly(t *testing.T) {
	forEachMode(t, func(t *testing.T, m mode) {
		h := m.startDaemon(t, policy(t, `rules:
  - command: sh
    flags:
      allow: [-c]
    positional:
      deny: ["+*"]
`))
		want := result{code: protocol.ExitRejected, stderr: "hostrun: denied by rule \"sh\": flag -x is not allowed\n"}
		for _, argv := range [][]string{{"sh", "-x", "+script"}, {"--dry-run", "sh", "-x", "+script"}} {
			if got := h.run(t, containerRoot, "", argv...); got != want {
				t.Errorf("%q: got %+v, want %+v", argv, got, want)
			}
		}
	})
}

func TestRunChecksRulesBeforeTheWorkingDirectory(t *testing.T) {
	forEachMode(t, func(t *testing.T, m mode) {
		h := m.startDaemon(t, policy(t, echoOnly))
		got := h.run(t, "/etc", "", "rm", "x")
		if got.code != protocol.ExitRejected || !strings.Contains(got.stderr, "no rule allows") {
			t.Fatalf("got %+v, want the rule denial", got)
		}
	})
}

func TestRunDeniesEverythingWithoutConfig(t *testing.T) {
	forEachMode(t, func(t *testing.T, m mode) {
		p, err := rules.Load(filepath.Join(t.TempDir(), "hostrun.yaml"))
		if err != nil {
			t.Fatal(err)
		}
		h := m.startDaemon(t, p)
		got := h.run(t, containerRoot, "", "echo", "hi")
		if got.code != protocol.ExitRejected || !strings.Contains(got.stderr, "no rules file") {
			t.Fatalf("got %+v, want the missing-config denial", got)
		}
	})
}

func TestRunSetsPhysicalAndLogicalWorkingDirectory(t *testing.T) {
	forEachMode(t, func(t *testing.T, m mode) {
		t.Setenv("PWD", "/daemon/started/elsewhere") // must not leak into the command
		h := m.startDaemon(t)
		want := filepath.Join(h.hostRoot, "sub")
		if got := h.run(t, containerRoot+"/sub", "", "pwd", "-P"); got != (result{stdout: want + "\n"}) {
			t.Fatalf("physical: got %+v, want %s", got, want)
		}
		// printenv reads the environment as given; a shell would repair a bad
		// PWD by itself and hide the difference.
		if got := h.run(t, containerRoot+"/sub", "", "printenv", "PWD"); got != (result{stdout: want + "\n"}) {
			t.Fatalf("logical: got %+v, want %s", got, want)
		}
	})
}
