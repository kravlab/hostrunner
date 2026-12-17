package stop

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/kravlab/hostrunner/internal/activation"
	"github.com/kravlab/hostrunner/internal/daemonlist"
	"github.com/kravlab/hostrunner/internal/hostterm"
	"github.com/kravlab/hostrunner/internal/launch"
)

// errNoActivation means the activation socket of a runtime directory is
// no longer there to be stopped: it is gone, or replaced by a daemon.
var errNoActivation = errors.New("no activation socket")

// stopActivationOrDaemon is stopActivation for the activation socket of
// the runtime directory dir that a stop chose before it held the lock: if
// a concurrent `up` replaced it meanwhile (stopActivation returns
// errNoActivation, its lock released), the daemon serving dir now is
// stopped as stopDaemon stops it, which takes the lock again; with none,
// the error is errGone, as for a daemon gone meanwhile. The fallback runs
// after the lock is released, as stopDaemon takes the same lock and
// holding it twice would deadlock.
func (t *term) stopActivationOrDaemon(ctx context.Context, cfg Config, dir string) error {
	err := t.stopActivation(ctx, cfg, dir)
	if errors.Is(err, errNoActivation) {
		return t.stopDaemon(ctx, cfg, launch.ApprovalSocket(dir))
	}
	return err
}

// stopActivation stops the activation socket of the runtime directory dir
// and removes what `up` left of it, holding dir's lock throughout, as
// stopDaemon does. Each systemctl step runs within cfg.StopTimeout; a step
// that fails is an error naming it and leaves what later steps would
// remove. A restart prepares its replacement first (activationEnding).
//
// The socket is looked up again under the lock, since a concurrent `up`
// may have replaced it: none found is errNoActivation, with no systemctl
// call; a failed lookup is an error naming dir, and the socket keeps
// running.
//
// While request processes run, cfg.Answer or the human decides whether they
// are killed or left to finish; leaving the socket running stops nothing.
// Before anything stops, even if the stop is then left running, it reports
// how many standing and session approvals end with the approval-session
// hub, since removing the socket deletes the standing approvals.
//
// After the socket stops, the requests are killed or awaited, then the
// socket is removed. Only then, so that no new request process starts, is
// the hub stopped (launch.StopHub). A wait that ends early still removes
// the socket, but keeps the hub for the requests finishing on their own,
// starts no replacement, and is an error saying so.
func (t *term) stopActivation(ctx context.Context, cfg Config, dir string) error {
	name := hostterm.Display(dir)
	unlock, err := t.lock(ctx, dir)
	if err != nil {
		return err
	}
	defer unlock()
	_, found, err := activation.Lookup(dir, cfg.UnitDir)
	if err != nil {
		return fmt.Errorf("%s: %w; the activation socket keeps running", name, err)
	}
	if !found {
		return named(name, errNoActivation)
	}
	a, err := launch.NewActivationSocket(dir, cfg.UnitDir)
	if err != nil {
		return named(name, err)
	}
	e, err := t.activationEnding(cfg, dir)
	if err != nil {
		return err
	}
	// Asked before anything is stopped, and so before a.Remove deletes the
	// standing approvals file, which the hub counts them from.
	t.sayHubApprovals(ctx, name, dir)
	requests, err := a.RequestProcesses(ctx, cfg.StopTimeout)
	if err != nil {
		return named(name, err)
	}
	answer := cfg.Answer
	if len(requests) > 0 {
		if answer, err = t.whatOfRequests(ctx, cfg, name, len(requests)); err != nil {
			return err
		}
	}
	if err := a.Stop(ctx, cfg.StopTimeout); err != nil {
		return named(name, err)
	}
	interrupted, err := t.endRequests(ctx, cfg, a, name, len(requests), answer)
	if err != nil {
		return err
	}
	// Once stopped, it is removed whatever ends the stop meanwhile, so
	// that no unit or file of a stopped activation socket stays behind.
	if err := a.Remove(context.WithoutCancel(ctx), cfg.StopTimeout); err != nil {
		return named(name, err)
	}
	if interrupted != nil {
		return fmt.Errorf("%s: stopped, %w", name, interrupted)
	}
	if err := launch.StopHub(ctx, dir); err != nil {
		return fmt.Errorf("%s: stopped, but the approval session's hub did not stop: %w", name, err)
	}
	// Nothing accepts on its socket any more; stopped waits for the hub to
	// close the approval socket.
	return t.stopped(ctx, cfg, dir, e)
}

// sayHubApprovals says, as stopDaemon does for a daemon (see sayApprovals),
// how many standing and session approvals end with the hub of an approval
// session answering on the approval socket of dir, named name, as the hub
// counts them with FrameRunning. Nothing answering, or a hub that does not
// say what it holds, needs nothing said: the stop goes on, and stops the hub
// all the same (see launch.StopHub).
func (t *term) sayHubApprovals(ctx context.Context, name, dir string) {
	conn, err := dial(ctx, launch.ApprovalSocket(dir))
	if err != nil {
		return
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(launch.ExchangeTimeout))
	if _, err := daemonlist.Hello(conn); err != nil {
		return
	}
	if list, err := running(conn); err == nil {
		t.sayApprovals(name, list)
	}
}

// endRequests ends the n request processes of a, stopped and named name, as
// answer says: Kill kills them, otherwise they are waited for (see
// waitRequests); none needs nothing. A wait that ended early returns
// interrupted, the requests finishing on their own, and no error; a step
// that fails is an error naming name.
func (t *term) endRequests(
	ctx context.Context,
	cfg Config,
	a launch.ActivationSocket,
	name string,
	n int,
	answer Answer,
) (interrupted, err error) {
	switch {
	case n == 0:
		return nil, nil
	case answer == Kill:
		if err := a.KillRequestProcesses(ctx, cfg.StopTimeout); err != nil {
			return nil, named(name, err)
		}
		return nil, nil
	}
	err = t.waitRequests(ctx, cfg, a, name)
	if err != nil && !errors.Is(err, errInterrupted) {
		return nil, named(name, err)
	}
	return err, nil
}

// named returns err with the name of the activation socket it is about, as
// the errors of stopActivation give it: "name: err".
func named(name string, err error) error {
	return fmt.Errorf("%s: %w", name, err)
}

// activationEnding returns what follows the activation socket of dir
// stopping: for `up --restart`, what up prepared (see UpRestart), checked
// already; for a restart, a new one, or a daemon if the settings now say
// so, prepared now from its arm record (see replacement), so that invalid
// or not allowed settings or rules leave it running; a restart replaces
// it whether or not a container of its workspace runs, which it cannot
// tell. Its arm record gone, unreadable, or naming no workspace (written
// by an older `up`, so that no settings can be resolved for it) is an
// error, the activation socket keeping running.
func (t *term) activationEnding(cfg Config, dir string) (ending, error) {
	if cfg.up != nil {
		return ending{kind: startNew, up: cfg.up}, nil
	}
	if cfg.Restart == nil {
		return ending{kind: justStop}, nil
	}
	name := hostterm.Display(dir)
	record, found, err := activation.Lookup(dir, cfg.UnitDir)
	if err != nil {
		return ending{}, fmt.Errorf("%s: %w; the activation socket keeps running", name, err)
	}
	if !found {
		return ending{}, fmt.Errorf("%s: no activation socket to restart", name)
	}
	if record.Workspace == "" {
		return ending{}, fmt.Errorf(
			"%s: its arm record names no workspace; the activation socket keeps running: "+
				"run hostrunner up in its workspace again",
			name,
		)
	}
	info := record.DaemonInfo()
	return t.replacement(cfg, dir, &info, "the activation socket")
}

// whatOfRequests returns what becomes of the n running request processes
// of the activation socket named name: Kill or Wait, as cfg.Answer, or
// the human, says. Leaving the activation socket running, or no human to
// ask, is an error.
func (t *term) whatOfRequests(ctx context.Context, cfg Config, name string, n int) (Answer, error) {
	if cfg.Answer != Ask {
		return cfg.Answer, nil
	}
	if !cfg.Terminal {
		return Ask, fmt.Errorf("%s runs requests: give --kill or --wait to stop it", name)
	}
	// A request process does not say what it runs.
	fmt.Fprintf(t.out, "%s runs %d requests\n", name, n)
	text, err := t.pick(
		ctx,
		"k kills them, w waits for them to finish, q leaves the activation socket running [k/w/q] ? ",
		"kwq",
		nil,
	)
	switch {
	case errors.Is(err, errInterrupted):
		return Ask, fmt.Errorf("%w: %s left running", err, name)
	case err != nil || text == "q":
		return Ask, fmt.Errorf("%s left running", name)
	case text == "k":
		return Kill, nil
	}
	return Wait, nil
}

// requestPoll is how often a stop waiting for the request processes of a
// stopped activation socket lists them again.
const requestPoll = 100 * time.Millisecond

// errRequestsFinish is errInterrupted for a wait for request processes that
// ended early: they finish on their own.
var errRequestsFinish = fmt.Errorf("%w: its requests finish on their own", errInterrupted)

// waitRequests waits until none of the request processes of a, stopped,
// runs, listing them every requestPoll. On a terminal, Ctrl+C asks
// whether to kill what still runs; ending the stop otherwise (ctx, or
// Ctrl+C without a terminal) ends the wait with errInterrupted, the
// requests finishing on their own.
func (t *term) waitRequests(ctx context.Context, cfg Config, a launch.ActivationSocket, name string) error {
	hint := ""
	if cfg.Terminal {
		hint = " (Ctrl+C asks again)"
	}
	tick := time.NewTicker(requestPoll)
	defer tick.Stop()
	for {
		fmt.Fprintf(t.out, "%s: waiting for the running requests to finish%s\n", name, hint)
		interrupted, err := t.pollRequests(ctx, cfg, a, tick)
		if !interrupted {
			return err
		}
		if !cfg.Terminal {
			return errRequestsFinish
		}
		text, err := t.pick(ctx, "k kills what still runs, w keeps waiting [k/w] ? ", "kw", nil)
		switch {
		case err != nil:
			return errRequestsFinish
		case text == "k":
			return a.KillRequestProcesses(ctx, cfg.StopTimeout)
		}
	}
}

// pollRequests lists the request processes of a, stopped, on every tick of
// tick, until none runs. It returns interrupted when Ctrl+C arrives first;
// otherwise it returns the error ending the wait, nil once none runs, or
// errRequestsFinish once ctx ends.
func (t *term) pollRequests(
	ctx context.Context,
	cfg Config,
	a launch.ActivationSocket,
	tick *time.Ticker,
) (interrupted bool, err error) {
	for {
		requests, err := a.RequestProcesses(ctx, cfg.StopTimeout)
		if ctx.Err() != nil {
			return false, errRequestsFinish
		}
		if err != nil {
			return false, err
		}
		if len(requests) == 0 {
			return false, nil
		}
		select {
		case <-ctx.Done():
			return false, errRequestsFinish
		case <-t.interrupts:
			return true, nil
		case <-tick.C:
		}
	}
}
