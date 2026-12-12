package watch

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"time"
)

// ErrNoArmedContainer is why FindArmed returns no armed containers: none of
// the containers the runtimes reported is armed for the arm, or none of the
// armed ones runs, so none of them can be the container a request comes
// from. A caller refuses the request as a daemon does before its watcher has
// attached (ErrNotAttached).
var ErrNoArmedContainer = errors.New("no armed container runs")

// FindArmed is the one-shot lookup of a request process (see CONTEXT.md),
// which has no watcher: it queries every runtime once, each within
// cfg.QueryTimeout, for the containers cfg.Selector picks (nil: the selector
// of cfg.Workspace without settings), and returns the armed containers of
// the arm at armedAt that run, in the order the runtimes reported them, each
// with its live mount table read now, so mountcheck.Read can judge them as
// it judges a Watcher's Live.
//
// The armed containers are picked by the start-time rule with grace 0: those
// started after the arm, running or not, else the running ones started
// before it. A grace only lets a container that is still starting show up
// before a watcher settles for the old ones; a request comes from a
// container that already runs, so there is nothing to wait for. Of the armed
// containers, those that do not run are left out: they cannot write. A
// container whose process is gone when its table is read is inspected again
// once (see Live); one that runs without a process ID (restarting) is
// inspected again once too and, still without one, is returned with
// ErrNoProcessID as its Live.Err.
//
// If no runtime answers, it returns why; if no armed container runs, it
// returns ErrNoArmedContainer. It reads only Workspace, Selector and
// QueryTimeout of cfg, and log only for a process found gone.
func FindArmed(ctx context.Context, runtimes []Runtime, cfg Config, armedAt time.Time, log *slog.Logger) ([]Container, error) {
	if cfg.Selector == nil {
		cfg.Selector = workspaceSelector(cfg.Workspace)
	}
	in := &inspector{runtimes: runtimes, cfg: cfg, log: log}
	inspected := merge(time.Now(), in.pollRuntimes(ctx))
	if !inspected.answered {
		return nil, inspected.err
	}
	ids := findArmed(inspected.containers, armedAt, inspected.at, 0)
	var armed []tracked
	for i, c := range inspected.containers {
		if ids[c.ID] && c.Running {
			armed = append(armed, inspected.tracked(i))
		}
	}
	// Running holds here only for a container that runs without a process
	// ID: it is inspected again, as Live inspects one.
	in.readArmed(ctx, armed, armedRead{stale: func(t *tracked) bool { return t.Running }, noProcessID: true})
	// A container without Live stopped, or was removed, before its table
	// could be read.
	armed = slices.DeleteFunc(armed, func(t tracked) bool { return t.Live == nil })
	if len(armed) == 0 {
		return nil, ErrNoArmedContainer
	}
	return containersOf(armed), nil
}
