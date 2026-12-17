package stop

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"

	"github.com/kravlab/hostrunner/internal/activation"
	"github.com/kravlab/hostrunner/internal/hostterm"
	"github.com/kravlab/hostrunner/internal/launch"
)

// UpRestart is `hostrunner up --restart`: as launch.Up, but a daemon
// serving up.Dir, whatever its rules and whether its container runs, is
// first stopped as Run stops it, its commands treated as commands says,
// and then replaced by one for up. An activation socket `up` installed
// for up.Dir (see activation.Lookup, in the user unit directory, where up
// installs it) is looked for first, before any
// connection to its socket, which would start a request process: it is
// stopped and removed as Run stops it, its running request processes
// treated as commands says, and then up runs in its place (see
// launch.Prepared.UpLocked), installing a new one or starting a daemon as
// up's process setting says. Invalid rules, rules or settings that are
// not allowed (see launch.PrepareAllowed), or a busy daemon or activation
// socket nobody says what to do with, leave it running. An activation
// socket found that a concurrent `up` replaced by a daemon while the stop
// waited for the lock of up.Dir is not touched: that daemon is stopped
// instead (see stopActivationOrDaemon), and with none, up runs as for no
// daemon to replace. The hub of an approval session answering on the
// approval socket of up.Dir, with no activation socket installed, is not
// stopped by the restart: up runs as for no daemon to replace, which
// leaves the hub for process: per-request and stops it, to start the
// daemon, for own and shared (see launch.Prepared.UpLocked); the runtime
// directory's lock is held meanwhile, as when a daemon is replaced.
func UpRestart(ctx context.Context, up launch.Config, commands Commands, in io.Reader, out io.Writer) error {
	commands = commands.withStopTimeout()
	p, err := launch.PrepareAllowed(up)
	if err != nil {
		return err
	}
	cfg := Config{Dir: up.Dir, Commands: commands, up: p}
	// up installs and removes activation sockets in the user unit directory
	// (see launch.UpLocked, activation.UserUnitDir); with none, it installed
	// none.
	if unitDir, ok := activation.UserUnitDir(os.Getenv); ok {
		cfg.UnitDir = unitDir
	}
	t := &term{in: in, out: out, interrupts: commands.Interrupts}
	defer t.close()
	// Looked for before any connection to Socket(up.Dir), which would
	// start a request process of an activation socket.
	_, found, err := activation.Lookup(up.Dir, cfg.UnitDir)
	if err != nil {
		return fmt.Errorf("%s: %w; the activation socket keeps running", hostterm.Display(up.Dir), err)
	}
	if found {
		err = t.stopActivationOrDaemon(ctx, cfg, up.Dir)
	} else {
		err = t.stopDaemon(ctx, cfg, launch.ApprovalSocket(up.Dir))
	}
	if errors.Is(err, errGone) {
		// No daemon to replace: as up, with what was prepared and
		// checked above.
		unlock, err := launch.LockDir(up.Dir)
		if err != nil {
			return err
		}
		defer unlock()
		return p.UpLocked(ctx)
	}
	return err
}
