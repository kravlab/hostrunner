package launch

import (
	"context"
	"slices"
	"strings"

	"github.com/kravlab/hostrunner/internal/activation"
	"github.com/kravlab/hostrunner/internal/daemonlist"
	"github.com/kravlab/hostrunner/internal/protocol"
)

// Found is a runtime directory under a runtime root, as Find returns it:
// a daemon, or the hub of an approval session, answers on its approval
// socket, `up` installed an activation socket for it, or both, as while a
// session's hub listens for the activation socket.
type Found struct {
	// Dir is the runtime directory, its path named as Find's root is.
	Dir string
	// Daemon is what the daemon or hub answering on the approval socket
	// of Dir says of itself; nil when none answers.
	Daemon *protocol.DaemonInfo
	// Activation is the arm record of the activation socket `up`
	// installed for Dir (see activation.Lookup); nil when there is none.
	Activation *activation.Record
}

// Find returns the runtime directories under root with a daemon answering
// on their approval sockets (see daemonlist.List) or an activation socket
// in the unit directory unitDir (see activation.Find), one entry for each,
// sorted by directory. Like activation.Find, it returns one error for each
// runtime directory whose arm record cannot be read, or whose unit file
// cannot be looked at, beside those found: such a directory is found only
// for a daemon answering there, with no Activation. An empty unitDir
// finds no activation sockets.
func Find(ctx context.Context, root, unitDir string) ([]Found, []error) {
	var found []Found
	for _, d := range daemonlist.List(ctx, root) {
		found = append(found, Found{Dir: RuntimeDir(d.Socket), Daemon: &d.Info})
	}
	activations, errs := activation.Find(root, unitDir)
	for _, a := range activations {
		i := slices.IndexFunc(found, func(f Found) bool { return f.Dir == a.Dir })
		if i < 0 {
			found = append(found, Found{Dir: a.Dir})
			i = len(found) - 1
		}
		found[i].Activation = &a.Record
	}
	slices.SortFunc(found, func(a, b Found) int { return strings.Compare(a.Dir, b.Dir) })
	return found, errs
}
