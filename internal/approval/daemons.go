package approval

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/kravlab/hostrunner/internal/daemonlist"
	"github.com/kravlab/hostrunner/internal/hostterm"
	"github.com/kravlab/hostrunner/internal/launch"
	"github.com/kravlab/hostrunner/internal/protocol"
	"github.com/kravlab/hostrunner/internal/transport"
)

// pollInterval is how often the session looks for daemons while it lists
// them or waits for one.
const pollInterval = 2 * time.Second

// choose lists the daemons under cfg.Root, with the activation sockets
// there (see listed), and returns the approval socket of the one the human
// chooses, and whether to take it over from the session serving it; ok is
// false when the human quits or input ends. It
// looks for daemons every pollInterval, showing the list again when it
// changes, and waits while there is none. A daemon of another approval
// protocol version cannot be chosen; one another session serves is taken
// over only once the human confirms.
func (t *term) choose(ctx context.Context, cfg Config) (socket string, takeOver, ok bool) {
	tick := time.NewTicker(pollInterval)
	defer tick.Stop()
	var shown []daemonlist.Daemon
	show := func(force bool) {
		found := listed(ctx, cfg)
		if !force && slices.EqualFunc(found, shown, sameListing) {
			return
		}
		shown = found
		t.printList(shown, cfg.Cwd)
	}
	show(true)
	for {
		select {
		case <-ctx.Done():
			return "", false, false
		case <-tick.C:
			show(false)
		case l, more := <-t.Lines():
			if !more {
				return "", false, false
			}
			text, fresh := t.Take(l)
			if !fresh {
				continue
			}
			if hostterm.IsQuit(text) {
				return "", false, false
			}
			i, chosen := hostterm.List{Daemons: shown, Cwd: cfg.Cwd}.Pick(text)
			switch {
			case !chosen:
				t.prompt(t.asking)
			case shown[i].Info.Version != protocol.ApprovalVersion:
				fmt.Fprintf(t.out, "daemon %d speaks another approval protocol version: restart its container\n", i+1)
				show(true)
			case shown[i].Info.Served:
				yes, more := t.askTakeOver(ctx, takeOverPrompt)
				if !more {
					return "", false, false
				}
				if yes {
					return shown[i].Socket, true, true
				}
				show(true)
			default:
				return shown[i].Socket, false, true
			}
		}
	}
}

// listed returns the daemons under cfg.Root, by approval socket, and, for
// a session that serves activation sockets (see Config.UnitDir), the
// activation sockets under it that nothing listens for yet, each as its
// arm record says of it (see activation.Record.DaemonInfo; nothing
// listening serves it yet), sorted by approval socket. Both come from
// launch.Find, one for each runtime directory: the daemon or the hub
// answering on its approval socket is the one listed for it. Activation
// sockets whose arm record cannot be read are left out.
func listed(ctx context.Context, cfg Config) []daemonlist.Daemon {
	unitDir := cfg.UnitDir
	if cfg.Hub == nil {
		unitDir = "" // no activation sockets: the session has no hub to serve them
	}
	dirs, _ := launch.Find(ctx, cfg.Root, unitDir)
	found := make([]daemonlist.Daemon, len(dirs))
	for i, d := range dirs {
		found[i] = daemonlist.Daemon{Socket: launch.ApprovalSocket(d.Dir)}
		if d.Daemon != nil {
			found[i].Info = *d.Daemon
		} else {
			found[i].Info = d.Activation.DaemonInfo()
		}
	}
	slices.SortStableFunc(found, func(a, b daemonlist.Daemon) int { return strings.Compare(a.Socket, b.Socket) })
	return found
}

// sameListing reports whether a and b show alike in the list: a change of
// what the list does not show (a reread's digest) does not show it again.
func sameListing(a, b daemonlist.Daemon) bool {
	return a.Socket == b.Socket && a.Info.Version == b.Info.Version && a.Info.Served == b.Info.Served &&
		a.Info.Workspace == b.Info.Workspace && a.Info.ContainerWorkspace == b.Info.ContainerWorkspace &&
		a.Info.BuildVersion == b.Info.BuildVersion
}

// printList prints the daemons, marking the one whose workspace holds cwd
// and those of another version than the session's, and asks to choose
// one, or, when there is none, says that it waits for one.
func (t *term) printList(shown []daemonlist.Daemon, cwd string) {
	if len(shown) == 0 {
		t.prompt("no daemons yet: waiting for one (q quits)\n")
		return
	}
	t.prompt(hostterm.List{Daemons: shown, Cwd: cwd, BuildVersion: t.version}.Print(t.out))
}

// isYes reports whether text says yes to taking a daemon over.
func isYes(text string) bool { return text == "y" || text == "yes" }

// askTakeOver asks, with prompt, whether to take over a daemon another
// session serves, and reports whether the human said yes, and more,
// whether they answered at all: input or ctx ending is no answer.
func (t *term) askTakeOver(ctx context.Context, prompt string) (yes, more bool) {
	t.prompt(prompt)
	for {
		select {
		case <-ctx.Done():
			return false, false
		case l, ok := <-t.Lines():
			if !ok {
				return false, false
			}
			if text, fresh := t.Take(l); fresh {
				return isYes(text), true
			}
		}
	}
}

// awaitDaemon waits for the next daemon on socket, its runtime directory's,
// asking for it every pollInterval, and returns nextServe once there is one
// (see hasDaemon), to be served; nextList when the human asks for the list
// of daemons (cfg.Root), and nextQuit when they quit or input ends.
// Anything else typed gets a reminder of what it takes. said, what the
// session said of the daemon gone, is the wait's prompt: a line typed once
// it shows counts. A hub that cannot be started there ends the wait with
// nextFailed and its error.
func (t *term) awaitDaemon(ctx context.Context, cfg Config, h *hubs, socket string, said string) (next, error) {
	tick := time.NewTicker(pollInterval)
	defer tick.Stop()
	canList := cfg.Root != ""
	hint := "waiting for the next daemon: q quits"
	if canList {
		hint += ", daemons lists them"
	}
	t.prompt(said)
	for {
		select {
		case <-ctx.Done():
			return nextQuit, nil
		case <-tick.C:
			if found, err := hasDaemon(ctx, cfg, h, socket); err != nil {
				return nextFailed, err
			} else if found {
				return nextServe, nil
			}
		case l, more := <-t.Lines():
			if !more {
				return nextQuit, nil
			}
			text, fresh := t.Take(l)
			switch {
			case !fresh:
			case hostterm.IsQuit(text):
				return nextQuit, nil
			case text == "daemons" && canList:
				return nextList, nil
			default:
				t.prompt(hint + "\n")
			}
		}
	}
}

// hasDaemon reports whether socket has a daemon to serve: one answers
// there (a daemon, or another session's hub), or, for a session that
// serves activation sockets (see Config.UnitDir), nothing listens there
// and the session starts its hub on it (see hubs.listen). The hub factory
// alone says whether there is an activation socket to serve: one it makes
// no hub for is none. It returns the error of a hub that cannot be
// started.
func hasDaemon(ctx context.Context, cfg Config, h *hubs, socket string) (bool, error) {
	_, err := daemonlist.Probe(ctx, socket)
	if err == nil {
		return true, nil
	}
	if cfg.Hub == nil || cfg.UnitDir == "" || !transport.NothingListens(err) || h.started(socket) {
		return false, nil
	}
	return h.listen(ctx, cfg.Hub, socket)
}
