package serving

import (
	"context"
	"errors"
	"fmt"
	"net"
	"time"

	"github.com/kravlab/hostrunner/internal/daemon"
	"github.com/kravlab/hostrunner/internal/mountns"
	"github.com/kravlab/hostrunner/internal/transport"
	"github.com/kravlab/hostrunner/internal/watch"
)

// wireWatch ties the Server of a `serve --watch` of cfg to its watcher:
// it sets in wc the callbacks, and returns the options, of the mount check
// (see wireMountCheck) and of the diagnostics (see wireDiagnostics). The
// caller calls bind once with the Server made with the options and the
// watcher made with wc, before the watcher runs and the Server serves.
func wireWatch(cfg Config, wc *watch.Config) (opts []daemon.Option, bind func(*daemon.Server, *watch.Watcher)) {
	mountOpts, bindMountCheck := wireMountCheck(cfg, wc)
	diagnosticsOpts, bindDiagnostics := wireDiagnostics(wc)
	bind = func(srv *daemon.Server, watcher *watch.Watcher) {
		bindMountCheck(srv, watcher)
		bindDiagnostics(srv, watcher)
	}
	return append(mountOpts, diagnosticsOpts...), bind
}

// wireDiagnostics sets up what a `serve --watch` tells about its armed
// containers, whether or not the mount check is on: it sets in wc the
// callback that tells the Server of each warning of the watcher, which
// logs it itself (daemon.Server.Warned), and returns the options that have
// the Server report the watcher's current warnings (daemon.WithWarnings)
// and identify the armed container a request comes from
// (daemon.WithRequester, see identifyRequester). The caller calls bind
// once with the Server made with the options and the watcher made with
// wc, before the watcher runs and the Server serves.
func wireDiagnostics(wc *watch.Config) (opts []daemon.Option, bind func(*daemon.Server, *watch.Watcher)) {
	b := new(watchBinding)
	wc.Warned = func(_ time.Time, w watch.Warning) { b.srv.Warned(daemonWarning(w)) }
	current := func() []daemon.Warning { return daemonWarnings(b.watcher.Warnings()) }
	identify := func(ctx context.Context, conn net.Conn) (string, error) {
		return identifyRequester(ctx, conn, b.watcher)
	}
	return []daemon.Option{daemon.WithWarnings(current), daemon.WithRequester(identify)}, b.bind
}

// daemonWarning is w, a warning of the watcher, as the daemon takes it:
// its text, its kind (the watcher's, as the daemon uses it too) and the
// time of the arm it is for.
func daemonWarning(w watch.Warning) daemon.Warning {
	return daemon.Warning{Text: w.Text(), Kind: w.Kind, ArmedAt: w.ArmedAt}
}

// daemonWarnings is ws, warnings of the watcher, as the daemon takes them
// (see daemonWarning), in their order; nil for none.
func daemonWarnings(ws []watch.Warning) []daemon.Warning {
	var warnings []daemon.Warning
	for _, w := range ws {
		warnings = append(warnings, daemonWarning(w))
	}
	return warnings
}

// identifyRequester returns the ID of the armed container of watcher that
// the peer of conn, a connection to the container's socket, runs in: the
// one whose init process shares the peer's mount namespace (see
// identifyPeer), looked for under ctx, the request's. It fails when it
// cannot read the peer's pid, the latest arm has not attached, or no armed
// container matches.
func identifyRequester(ctx context.Context, conn net.Conn, watcher *watch.Watcher) (string, error) {
	return identifyConn(ctx, conn, watcher.Armed, watcher.ArmedWithCurrentProcesses)
}

// identifyConn returns the ID of the armed container the peer of conn, a
// connection to the container's socket, runs in: the one whose init process
// shares the peer's mount namespace (see identifyPeer, which takes armed and
// current as it does), looked for under ctx, the request's. It fails when it
// cannot read the peer's pid or no armed container matches. A daemon (see
// identifyRequester) and a request process (see wireRequestMountCheck) both
// identify their requests with it.
func identifyConn(
	ctx context.Context,
	conn net.Conn,
	armed func() ([]watch.Container, error),
	current func(context.Context) ([]watch.Container, error),
) (string, error) {
	_, pid, err := transport.PeerCred(conn)
	if err != nil {
		return "", err
	}
	return identifyPeer(ctx, pid, armed, current, mountns.Same)
}

// identifyPeer returns the ID of the armed container whose init process
// shares the mount namespace of process pid (see armedContainerOf), as
// armed, the containers as last recorded, tell, else as current tells: a
// container restarted since the last inspection has a new init process the
// recorded one does not name, and current inspects such a container again,
// reading no mount table (see watch.Watcher.ArmedWithCurrentProcesses). It
// calls current only when armed has no match, once, under ctx, and returns
// the error of armed, or of current wrapped, at once, such as
// watch.ErrNotAttached before the latest arm has attached.
func identifyPeer(
	ctx context.Context,
	pid int,
	armed func() ([]watch.Container, error),
	current func(context.Context) ([]watch.Container, error),
	same func(a, b int) (bool, error),
) (string, error) {
	recorded, err := armed()
	if err != nil {
		return "", err
	}
	if id, err := armedContainerOf(pid, recorded, same); err == nil {
		return id, nil
	}
	inspected, err := current(ctx)
	if err != nil {
		return "", fmt.Errorf("inspecting the armed containers again: %w", err)
	}
	return armedContainerOf(pid, inspected, same)
}

// armedContainerOf returns the ID of the first of armed whose init process
// (watch.Container.Pid) shares the mount namespace of process pid, as same
// tells (mountns.Same), skipping a container without one (Pid 0). It fails
// when none does: no container armed, none sharing it, or comparisons that
// failed, whose errors it wraps.
func armedContainerOf(pid int, armed []watch.Container, same func(a, b int) (bool, error)) (string, error) {
	var errs []error
	for _, c := range armed {
		if c.Pid <= 0 {
			continue
		}
		ok, err := same(pid, c.Pid)
		if err != nil {
			errs = append(errs, fmt.Errorf("container %s: %w", c.ID, err))
			continue
		}
		if ok {
			return c.ID, nil
		}
	}
	noMatch := fmt.Errorf("process %d shares the mount namespace of no armed container", pid)
	if len(errs) == 0 {
		return "", noMatch
	}
	return "", fmt.Errorf("%w: %w", noMatch, errors.Join(errs...))
}
