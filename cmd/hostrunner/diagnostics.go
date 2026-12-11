package main

import (
	"context"
	"errors"
	"fmt"
	"net"

	"github.com/kravlab/hostrunner/internal/mountns"
	"github.com/kravlab/hostrunner/internal/transport"
	"github.com/kravlab/hostrunner/internal/watch"
)

// identifyRequester returns the ID of the armed container of watcher that
// the peer of conn, a connection to the container's socket, runs in: the
// one whose init process shares the peer's mount namespace (see
// identifyPeer), looked for under ctx, the request's. It fails when it
// cannot read the peer's pid, the latest arm has not attached, or no armed
// container matches.
func identifyRequester(ctx context.Context, conn net.Conn, watcher *watch.Watcher) (string, error) {
	_, pid, err := transport.PeerCred(conn)
	if err != nil {
		return "", err
	}
	return identifyPeer(ctx, pid, watcher.Armed, watcher.ArmedWithCurrentProcesses, mountns.Same)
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
