package launch

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"time"

	"github.com/kravlab/hostrunner/internal/activation"
	"github.com/kravlab/hostrunner/internal/allow"
	"github.com/kravlab/hostrunner/internal/hostterm"
	"github.com/kravlab/hostrunner/internal/settings"
)

// systemctlWaitDelay bounds how long a systemctl killed at the deadline
// may keep its output open (see exec.Cmd.WaitDelay).
const systemctlWaitDelay = 200 * time.Millisecond

// socketPollInterval is how often upPerRequest looks for the activation
// socket.
const socketPollInterval = 20 * time.Millisecond

// refuseServingDaemon is the check Up makes, under the lock and before it
// looks at the allow, for process: per-request (ADR 0014): a daemon answering
// on the approval socket of cfg.Dir fails the up, telling to stop that daemon
// first, whether or not the rules and settings are allowed, so that it is
// never armed to keep serving. Other processes, and no daemon answering, give
// nil. It lives here, not in upPerRequest, which UpLocked's other callers
// (restart) reach only once the daemon they replaced has stopped.
func (p *Prepared) refuseServingDaemon(ctx context.Context) error {
	cfg := p.cfg
	if cfg.Process != settings.ProcessPerRequest || !listening(ctx, ApprovalSocket(cfg.Dir)) {
		return nil
	}
	dir := hostterm.Display(cfg.Dir)
	return fmt.Errorf("a daemon serves the runtime directory %s: stop it first (hostrunner stop --dir %s), then run up with process: per-request again", dir, dir)
}

// upPerRequest is UpLocked with process: per-request (ADR 0014): no daemon
// is started or armed. It installs the client, writes the environment file
// (cfg.Environ, see Config), the arm record (see activation.Record), which
// holds the content of the rules validated, and the copy of those rules as
// the last allowed (see activation.RulesCopyFile) beside cfg.Dir as the
// allow store keys it (allow.Canonical, so that a cfg.Dir reached through a
// symbolic link has its files where the request processes and
// `hostrunner allow` look for them), and the .socket unit file and its
// template service into the unit directory of the user service manager
// (see activation.InstallUnits); then
// it reloads the manager, starts the activation socket and waits until the
// socket exists, all within one deadline, cfg.ReadyTimeout from when it
// reloads. It does not look for a daemon serving cfg.Dir: Up refused one
// before (see refuseServingDaemon), and restart stopped it. It makes no
// connection to the socket, which would start a request process. Each step
// that fails fails it, named in the error; it never falls back to a daemon.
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
		ServeArgs:   serveArgs(cfg, socket)[1:], // without the subcommand
	}
	if err := activation.WriteRecord(activation.RecordFile(base), record); err != nil {
		return fmt.Errorf("write the arm record: %w", err)
	}
	if err := activation.WriteRulesCopy(activation.RulesCopyFile(base), p.digest, p.content); err != nil {
		return fmt.Errorf("write the copy of the allowed rules: %w", err)
	}
	unitDir, err := activation.UnitDir(os.Getenv("XDG_RUNTIME_DIR"))
	if err != nil {
		return fmt.Errorf("write the units: %w", err)
	}
	if err := activation.InstallUnits(unitDir, cfg.Dir, socket, cfg.Daemon); err != nil {
		return fmt.Errorf("write the units into %s: %w", hostterm.Display(unitDir), err)
	}
	ctx, cancel := context.WithTimeout(ctx, cfg.ReadyTimeout)
	defer cancel()
	if err := systemctl(ctx, cfg.ReadyTimeout, "daemon-reload"); err != nil {
		return fmt.Errorf("reload the user service manager: %w", err)
	}
	if err := systemctl(ctx, cfg.ReadyTimeout, "start", activation.SocketUnit(cfg.Dir)); err != nil {
		return fmt.Errorf("start the activation socket: %w", err)
	}
	return waitSocket(ctx, socket, cfg.ReadyTimeout)
}

// systemctl runs `systemctl --user args…` until ctx ends, killing it then.
// When it fails, the error names the command line and quotes its stderr,
// trimmed; when ctx's deadline ended it, the ready timeout, timeout.
func systemctl(ctx context.Context, timeout time.Duration, args ...string) error {
	argv := append([]string{"--user"}, args...)
	cmd := exec.CommandContext(ctx, "systemctl", argv...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	cmd.WaitDelay = systemctlWaitDelay
	err := cmd.Run()
	if err == nil {
		return nil
	}
	name := hostterm.Display("systemctl " + strings.Join(argv, " "))
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return fmt.Errorf("%s did not finish within the ready timeout %v", name, timeout)
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return fmt.Errorf("%s: %w: %s", name, err, hostterm.Display(strings.TrimSpace(stderr.String())))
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
				return fmt.Errorf("the activation socket %s did not appear within the ready timeout %v", hostterm.Display(socket), timeout)
			}
			return ctx.Err()
		case <-ticker.C:
		}
	}
}
