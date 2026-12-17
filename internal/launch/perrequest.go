package launch

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"strings"
	"time"

	"github.com/kravlab/hostrunner/internal/activation"
	"github.com/kravlab/hostrunner/internal/allow"
	"github.com/kravlab/hostrunner/internal/hostterm"
	"github.com/kravlab/hostrunner/internal/transport"
)

// systemctlWaitDelay bounds how long a systemctl killed at the deadline
// may keep its output open (see exec.Cmd.WaitDelay).
const systemctlWaitDelay = 200 * time.Millisecond

// socketPollInterval is how often upPerRequest looks for the activation
// socket, and ActivationSocket.Remove for it to be gone.
const socketPollInterval = 20 * time.Millisecond

// stepAsideDaemon is UpLocked with process: per-request before it installs
// the activation socket (ADR 0014): it arms the daemon answering on the
// approval socket of cfg.Dir with up's settings, which carry process:
// per-request, so that the daemon steps aside, and waits, within
// cfg.ReadyTimeout, until the daemon has closed its socket, which the
// activation socket then takes. No daemon answering on the approval socket
// is nothing to do, unless `up` installed no activation socket for cfg.Dir
// (see installedActivationSocket) and something listens on Socket(cfg.Dir),
// a daemon older than approval sockets: that is an error, as for process
// own or shared (see notTakingArms), before any unit is installed. Nor is
// the hub of an approval session answering there (protocol.Armed.Hub),
// which holds no socket of the container's: it keeps serving the session,
// and the request processes of the activation socket installed again
// relay through it. It dials
// Socket(cfg.Dir) only when no activation socket is installed, where an
// installed one would start a request process. An arm that fails, a
// lookup that fails, or a daemon that keeps serving or does not stop, is an
// error naming the socket or the lookup.
func (p *Prepared) stepAsideDaemon(ctx context.Context) error {
	cfg, socket := p.cfg, p.socket
	armed, err := arm(ctx, ApprovalSocket(cfg.Dir), upArm(p.digest, cfg.Settings))
	if errors.Is(err, errNotListening) {
		_, installed, lookupErr := p.installedActivationSocket()
		if lookupErr != nil {
			return fmt.Errorf("look for the activation socket of %s: %w", hostterm.Display(cfg.Dir), lookupErr)
		}
		if installed {
			return nil
		}
		err = notTakingArms(ctx, socket, err)
		if errors.Is(err, errNotListening) {
			return nil
		}
	}
	switch {
	case err != nil:
		return fmt.Errorf("%w; stop the process serving %s and retry", err, hostterm.Display(socket))
	case armed.Hub:
		return nil
	case !armed.Restart:
		return fmt.Errorf(
			"the daemon on %s did not step aside for process: per-request; stop it and retry",
			hostterm.Display(socket),
		)
	}
	if err := WaitStopped(ctx, socket, cfg.ReadyTimeout); err != nil {
		return fmt.Errorf("%w after stepping aside", err)
	}
	return nil
}

// endActivationSocket is UpLocked with process own or shared before it
// arms or starts a daemon (ADR 0014): when `up` installed an activation
// socket for cfg.Dir (see activation.Lookup, in the unit directory of
// $XDG_RUNTIME_DIR; unset, there is none to look for, as up installs none),
// it stops it as a drain, its running request processes left to finish on
// their own, and removes it (see ActivationSocket.Stop and Remove), each
// within cfg.StopTimeout, so that the daemon takes its socket. It looks
// before any connection to Socket(cfg.Dir), which would start a request
// process. A step that fails is an error naming it.
func (p *Prepared) endActivationSocket(ctx context.Context) error {
	cfg := p.cfg
	a, installed, err := p.installedActivationSocket()
	if err != nil || !installed {
		return err
	}
	if err := a.Stop(ctx, cfg.StopTimeout); err != nil {
		return err
	}
	return a.Remove(ctx, cfg.StopTimeout)
}

// stopHub is UpLocked with process own or shared when the hub of an
// approval session answered its arm (protocol.Armed.Hub): it stops the
// hub as a stop does (see StopHub) and waits, within cfg.StopTimeout as a
// stop waits for a daemon it stopped, until nothing accepts on the
// approval socket, which the daemon then takes; the session sees its hub
// end and serves the daemon. A hub that does not stop within the stop
// timeout is an error naming the approval socket and the timeout.
func (p *Prepared) stopHub(ctx context.Context) error {
	cfg := p.cfg
	socket := ApprovalSocket(cfg.Dir)
	if err := StopHub(ctx, cfg.Dir); err != nil {
		return fmt.Errorf("stop the hub of the approval session on %s: %w", hostterm.Display(socket), err)
	}
	if WaitStopped(ctx, socket, cfg.StopTimeout) != nil {
		return fmt.Errorf(
			"the hub of the approval session on %s did not stop within the stop timeout, %v",
			hostterm.Display(socket),
			cfg.StopTimeout,
		)
	}
	return nil
}

// StopHub stops whatever answers on the approval socket of dir, the hub of
// an approval session serving the activation socket of dir as a rule, with
// FrameStop, as a stop stops a daemon, and returns once the stop is
// confirmed (FrameStopping): the hub's approval socket takes no connection
// by then, and the hub ends at once, its session waiting for the next
// daemon. A stop of the activation socket calls it, and so
// does UpLocked with process own or shared, before it starts the daemon.
// Nothing answering needs nothing, and so does one that fails the exchange
// and stops accepting within GoneTimeout, gone meanwhile.
func StopHub(ctx context.Context, dir string) error {
	socket := ApprovalSocket(dir)
	dialCtx, cancel := context.WithTimeout(ctx, ExchangeTimeout)
	conn, err := transport.Unix{Path: socket}.Dial(dialCtx)
	cancel()
	if transport.NothingListens(err) {
		return nil
	}
	if err == nil {
		defer conn.Close()
		err = confirmStop(conn)
	}
	if err != nil && WaitStopped(ctx, socket, GoneTimeout) != nil {
		return err
	}
	return nil
}

// confirmStop has the stop exchange (see stopExchange) with the daemon or
// hub on conn, and returns once it confirmed the stop, the whole exchange
// within ExchangeTimeout.
func confirmStop(conn net.Conn) error {
	_ = conn.SetDeadline(time.Now().Add(ExchangeTimeout))
	return stopExchange(conn)
}

// installedActivationSocket returns the activation socket `up` installed
// for cfg.Dir and true, or false when none is (see activation.Lookup, in
// the user unit directory, see activation.UserUnitDir; with none, there is no
// socket to look for). It connects to nothing. A lookup that fails is an
// error.
func (p *Prepared) installedActivationSocket() (ActivationSocket, bool, error) {
	unitDir, ok := activation.UserUnitDir(p.cfg.getenv())
	if !ok {
		return ActivationSocket{}, false, nil
	}
	a, err := NewActivationSocket(p.cfg.Dir, unitDir)
	if err != nil {
		return ActivationSocket{}, false, err
	}
	_, found, err := activation.Lookup(a.canonical, unitDir)
	return a, found, err
}

// upPerRequest is UpLocked for process: per-request (ADR 0014): it starts
// and arms no daemon. It installs the client and writes, beside cfg.Dir at
// its canonical path (allow.Canonical), the environment file, the arm record
// with the validated rules, and the copy of those rules as the last allowed;
// it installs the .socket unit and its template service, named by the same
// path, into the user service manager's unit directory. The canonical path
// makes every spelling of the directory, symbolic links included, find the
// same files and units.
//
// It then reloads the manager. When the activation socket is not active, it
// removes the standing approvals and their lock file: they end with the
// socket, and a socket stopped outside hostrunner, or whose stop was
// interrupted, may have left them. An active socket, which a second `up`
// finds, keeps them.
//
// Finally it starts the socket and waits until it exists, within
// cfg.ReadyTimeout from the reload. It never connects to the socket, which
// would start a request process, and never looks for a daemon: UpLocked
// stepped one aside, or restart stopped it. A step that fails fails it,
// named in the error; it never falls back to a daemon.
func (p *Prepared) upPerRequest(ctx context.Context) error {
	cfg, socket := p.cfg, p.socket
	if err := installClient(cfg.Client, cfg.Dir); err != nil {
		return err
	}
	base, err := allow.Canonical(cfg.Dir)
	if err != nil {
		return fmt.Errorf("resolve the runtime directory: %w", err)
	}
	env := cfg.Environ
	if env == nil {
		env = os.Environ()
	}
	if err := activation.WriteEnv(activation.EnvFile(base), env); err != nil {
		return fmt.Errorf("write the environment file: %w", err)
	}
	record := activation.Record{
		ArmedAt:     time.Now(),
		RulesDigest: p.digest,
		Rules:       p.content,
		Settings:    cfg.Settings.ArmSettings(),
		ServeArgs:   ServeArgs(cfg, socket)[1:], // without the subcommand

		Workspace:          cfg.Workspace,
		ContainerWorkspace: cfg.ContainerWorkspace,
		BuildVersion:       cfg.BuildVersion,
	}
	if err := activation.WriteRecord(activation.RecordFile(base), record); err != nil {
		return fmt.Errorf("write the arm record: %w", err)
	}
	if err := activation.WriteRulesCopy(activation.RulesCopyFile(base), p.digest, p.content); err != nil {
		return fmt.Errorf("write the copy of the allowed rules: %w", err)
	}
	unitDir, err := activation.UnitDir(cfg.getenv()("XDG_RUNTIME_DIR"))
	if err != nil {
		return fmt.Errorf("write the units: %w", err)
	}
	if err := activation.InstallUnits(unitDir, base, socket, cfg.Daemon); err != nil {
		return fmt.Errorf("write the units into %s: %w", hostterm.Display(unitDir), err)
	}
	ctx, cancel := context.WithTimeout(ctx, cfg.ReadyTimeout)
	defer cancel()
	ready := namedTimeout{name: "the ready timeout", d: cfg.ReadyTimeout}
	if _, err := systemctl(ctx, ready, "daemon-reload"); err != nil {
		return fmt.Errorf("reload the user service manager: %w", err)
	}
	active, err := socketActive(ctx, ready, activation.SocketUnit(base))
	if err != nil {
		return fmt.Errorf("check whether the activation socket is active: %w", err)
	}
	if !active {
		if err := activation.RemoveStanding(base); err != nil {
			return fmt.Errorf("remove the standing approvals of the stopped activation socket: %w", err)
		}
	}
	if _, err := systemctl(ctx, ready, "start", activation.SocketUnit(base)); err != nil {
		return fmt.Errorf("start the activation socket: %w", err)
	}
	return waitSocket(ctx, socket, cfg.ReadyTimeout)
}

// namedTimeout is a timeout, its duration d, with the name its errors give
// it (see systemctl).
type namedTimeout struct {
	name string
	d    time.Duration
}

// stopTimeoutName is the name the errors of a stop of an activation socket
// give the timeout within which it takes each step.
const stopTimeoutName = "the stop timeout"

// systemctlWithinStop is systemctl within the stop timeout of duration
// timeout: it runs `systemctl --user args…`, killed once timeout has passed.
func systemctlWithinStop(ctx context.Context, timeout time.Duration, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	return systemctl(ctx, namedTimeout{name: stopTimeoutName, d: timeout}, args...)
}

// socketActive says whether the activation socket unit named unit is active
// for the user service manager (`systemctl --user is-active <unit>`), until
// ctx ends, within timeout (see systemctl). systemctl exits non-zero and
// prints the state, such as inactive or failed, for a unit that is not
// active, which is an answer, not an error; a systemctl that cannot run or
// that prints nothing as it fails is an error.
func socketActive(ctx context.Context, timeout namedTimeout, unit string) (bool, error) {
	out, err := systemctl(ctx, timeout, "is-active", unit)
	var exit *exec.ExitError
	if errors.As(err, &exit) && strings.TrimSpace(out) != "" {
		return false, nil
	}
	return err == nil, err
}

// systemctl runs `systemctl --user args…` until ctx ends, killing it then,
// and returns its stdout, also when it fails with a non-zero exit status.
// When it fails, the error names the command line and quotes its stderr,
// trimmed; when ctx's deadline ended it, the timeout it ran within, timeout.
func systemctl(ctx context.Context, timeout namedTimeout, args ...string) (string, error) {
	argv := append([]string{"--user"}, args...)
	cmd := exec.CommandContext(ctx, "systemctl", argv...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	cmd.WaitDelay = systemctlWaitDelay
	err := cmd.Run()
	if err == nil {
		return stdout.String(), nil
	}
	name := hostterm.Display("systemctl " + strings.Join(argv, " "))
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return "", fmt.Errorf("%s did not finish within %s %v", name, timeout.name, timeout.d)
	}
	if ctx.Err() != nil {
		return "", ctx.Err()
	}
	return stdout.String(), fmt.Errorf("%s: %w: %s", name, err, hostterm.Display(strings.TrimSpace(stderr.String())))
}

// ActivationSocket is the activation socket `up` installed with process:
// per-request for one runtime directory (see upPerRequest), for a stop,
// a restart or a mode change to end it: its methods list and stop its
// request processes, stop it and remove what `up` left of it. Each
// systemctl call of a method runs within the timeout the method is
// given, killed past it.
type ActivationSocket struct {
	dir       string // the runtime directory, as given; its socket is Socket(dir)
	canonical string // allow.Canonical(dir), which names its units and the files beside it, as up names them
	unitDir   string // the unit directory of the user service manager
}

// NewActivationSocket returns the activation socket of the runtime
// directory dir, whose units are in unitDir, the unit directory of the
// user service manager (activation.UnitDir of $XDG_RUNTIME_DIR, as up
// writes them there). It names the units and the files beside dir by
// allow.Canonical(dir), as up does, so that every spelling of dir names
// the same ones; a dir that cannot be resolved is an error.
func NewActivationSocket(dir, unitDir string) (ActivationSocket, error) {
	canonical, err := allow.Canonical(dir)
	if err != nil {
		return ActivationSocket{}, fmt.Errorf("resolve the runtime directory: %w", err)
	}
	return ActivationSocket{dir: dir, canonical: canonical, unitDir: unitDir}, nil
}

// liveStates are the values of the ACTIVE column of list-units that name a
// unit with a running process.
var liveStates = map[string]bool{"active": true, "activating": true, "deactivating": true, "reloading": true}

// RequestProcesses returns the unit names of the running request
// processes of a, the live instances of its template service the user
// service manager lists (`systemctl --user list-units --plain --no-legend
// --full <activation.InstancePattern>`, the first field of each line whose
// third, the ACTIVE column, is active, activating, deactivating or
// reloading), within timeout; none when none runs. A failed or inactive
// instance, which the manager lists too, runs no request and is not one.
func (a ActivationSocket) RequestProcesses(ctx context.Context, timeout time.Duration) ([]string, error) {
	out, err := systemctlWithinStop(
		ctx,
		timeout,
		"list-units", "--plain", "--no-legend", "--full",
		activation.InstancePattern(a.canonical),
	)
	if err != nil {
		return nil, fmt.Errorf("list the running request processes: %w", err)
	}
	var names []string
	for line := range strings.Lines(out) {
		if fields := strings.Fields(line); len(fields) >= 3 && liveStates[fields[2]] {
			names = append(names, fields[0])
		}
	}
	return names, nil
}

// Stop stops a (`systemctl --user stop <activation.SocketUnit>`) within
// timeout: it takes no new connection, and the user service manager
// removes its socket file (RemoveOnStop=yes); its running request
// processes keep running until they end or KillRequestProcesses stops
// them. Its units and files stay, for Remove.
func (a ActivationSocket) Stop(ctx context.Context, timeout time.Duration) error {
	if _, err := systemctlWithinStop(ctx, timeout, "stop", activation.SocketUnit(a.canonical)); err != nil {
		return fmt.Errorf("stop the activation socket: %w", err)
	}
	return nil
}

// KillRequestProcesses stops the request processes of a that run now, those
// RequestProcesses lists (`systemctl --user stop <names…>`, only those
// names, never a pattern): the user service manager ends each, SIGTERM then
// SIGKILL. Listing and stopping each take timeout at most. None running is
// nothing to do, with no stop call.
func (a ActivationSocket) KillRequestProcesses(ctx context.Context, timeout time.Duration) error {
	names, err := a.RequestProcesses(ctx, timeout)
	if err != nil || len(names) == 0 {
		return err
	}
	if _, err := systemctlWithinStop(ctx, timeout, append([]string{"stop"}, names...)...); err != nil {
		return fmt.Errorf("stop the request processes: %w", err)
	}
	return nil
}

// Remove removes what up left of a, stopped (see Stop), all within
// timeout: its unit files (activation.RemoveUnits), then reloads the user
// service manager so that it drops them, then removes the files beside
// the runtime directory (activation.RemoveFiles), and waits until the
// socket file is gone, which the manager removes as the socket stops. A
// step that fails ends it, the error naming the step, and leaves what
// the later steps would remove.
func (a ActivationSocket) Remove(ctx context.Context, timeout time.Duration) error {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	if err := activation.RemoveUnits(a.unitDir, a.canonical); err != nil {
		return fmt.Errorf("remove the units: %w", err)
	}
	// One deadline for every step, waitSocketGone included, so systemctl
	// is called with ctx as it is, not through systemctlWithinStop.
	if _, err := systemctl(ctx, namedTimeout{name: stopTimeoutName, d: timeout}, "daemon-reload"); err != nil {
		return fmt.Errorf("reload the user service manager: %w", err)
	}
	if err := activation.RemoveFiles(a.canonical); err != nil {
		return fmt.Errorf("remove the files beside the runtime directory: %w", err)
	}
	return waitSocketGone(ctx, Socket(a.dir), timeout)
}

// waitSocketGone waits until nothing is at socket, polling it, until ctx
// ends: a deadline that ends it is an error naming the file and the stop
// timeout, timeout.
func waitSocketGone(ctx context.Context, socket string, timeout time.Duration) error {
	ticker := time.NewTicker(socketPollInterval)
	defer ticker.Stop()
	for {
		if _, err := os.Lstat(socket); errors.Is(err, os.ErrNotExist) {
			return nil
		}
		select {
		case <-ctx.Done():
			if errors.Is(ctx.Err(), context.DeadlineExceeded) {
				return fmt.Errorf(
					"the activation socket %s is still there after the stop timeout %v",
					hostterm.Display(socket),
					timeout,
				)
			}
			return ctx.Err()
		case <-ticker.C:
		}
	}
}

// waitSocket waits until socket exists and is a socket, until ctx ends: a
// deadline that ends it is an error naming the ready timeout, timeout.
func waitSocket(ctx context.Context, socket string, timeout time.Duration) error {
	ticker := time.NewTicker(socketPollInterval)
	defer ticker.Stop()
	for {
		if info, err := os.Lstat(socket); err == nil && info.Mode().Type() == os.ModeSocket {
			return nil
		}
		select {
		case <-ctx.Done():
			if errors.Is(ctx.Err(), context.DeadlineExceeded) {
				return fmt.Errorf(
					"the activation socket %s did not appear within the ready timeout %v",
					hostterm.Display(socket),
					timeout,
				)
			}
			return ctx.Err()
		case <-ticker.C:
		}
	}
}
