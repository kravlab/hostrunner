package daemon

import (
	"slices"
	"time"

	"github.com/kravlab/hostrunner/internal/protocol"
)

// WarningKind tells what a Warning is about.
type WarningKind int

// The kinds of Warning. WarningUnknown, the zero value, is that of a
// Warning whose kind was never set: it is about nothing the daemon acts on.
const (
	WarningUnknown WarningKind = iota
	// WarningSeveralConfigs: the armed containers belong to more than one
	// devcontainer config while no container selector is set.
	WarningSeveralConfigs
	// WarningPicksNothing: a container selector is set and picks none of
	// the workspace's containers.
	WarningPicksNothing
)

// Warning is a warning about the daemon's containers, as the container
// watcher gives it (see WithWarnings and Server.Warned): Text is its one
// text, which the log and the approval session both show, and Kind tells
// what it is about. ArmedAt is the time of the arm it is for: a warning is
// identified by its arm and its kind, so a warning of a later arm with the
// same text is another warning, which a session that was told of the first
// is told of too (see Warned).
type Warning struct {
	Text    string
	Kind    WarningKind
	ArmedAt time.Time
}

// WithWarnings lets the Server report in its hello the warnings about its
// containers that hold now (protocol.DaemonInfo.Warnings), as current
// returns them: those of the latest arm (e.g. the container watcher's).
// current is called from connection goroutines, so it must be safe for
// concurrent use, and while the Server holds a lock that Warned takes, so
// it must not wait for a call of Warned. A session that starts serving is
// also told of each warning that holds then and its hello did not carry
// (see Warned); the Kind and ArmedAt of each warning current returns must
// be those Warned gets for it, as they identify it. Without it, the Server
// reports none. With WithMountCheck too, the refusal of a failed mount
// check built while a WarningSeveralConfigs warning holds says so (see
// mountState.failureRefusal).
func WithWarnings(current func() []Warning) Option {
	return func(s *Server) { s.warnings = current }
}

// sameAs reports whether w and o are the same warning: of the same arm
// and of the same kind, whatever their texts. The watcher warns of each
// kind once per arm, so those two identify a warning.
func (w Warning) sameAs(o Warning) bool {
	return w.Kind == o.Kind && w.ArmedAt.Equal(o.ArmedAt)
}

// currentWarnings returns a copy of the warnings that hold now (see
// WithWarnings), in the order current gives them; nil without the option
// or while none holds.
func (s *Server) currentWarnings() []Warning {
	if s.warnings == nil {
		return nil
	}
	return slices.Clone(s.warnings())
}

// helloWarnings returns the texts of the warnings that hold now (see
// WithWarnings), in the order current gives them, for the DaemonInfo
// that answers the hello of c, and records them as told to c: serveSession
// and Warned do not tell c of them again. It takes s.warnMu.
func (s *Server) helloWarnings(c *sessionConn) []string {
	s.warnMu.Lock()
	defer s.warnMu.Unlock()
	var texts []string
	for _, w := range s.currentWarnings() {
		c.noteTold(w)
		texts = append(texts, w.Text)
	}
	return texts
}

// untoldWarnings returns the warnings that hold now (see WithWarnings)
// that c was not told of (sessionConn.told), for serveSession to send c as
// it starts serving. The caller holds s.warnMu.
func (s *Server) untoldWarnings(c *sessionConn) []Warning {
	return slices.DeleteFunc(s.currentWarnings(), c.wasTold)
}

// Warned tells the session serving the daemon, if it reads the frame
// (protocol.Serve.Warnings), of w, a warning about the daemon's
// containers that the caller logged, with protocol.FrameDaemonWarning,
// unless it was told of w already. Without a serving session, or without
// approvals, it does nothing. A session that does not take the frame is
// gone, as in enqueue. It is safe for concurrent use.
//
// The caller makes w one of the warnings that hold (see WithWarnings)
// before it calls Warned, as the container watcher does. A session then
// never misses a warning of the latest arm, and is told of it once: its
// DaemonInfo carries it, or it is told of it as it starts serving (see
// serveSession), or here once it serves, whichever comes first; a
// session is told of a warning, by whichever of the three, only if it was
// not told of one of the same arm and kind (see Warning.sameAs), so a
// warning with the text of an earlier arm's is told. A hello, a session
// starting to serve and Warned take turns (warnMu).
func (s *Server) Warned(w Warning) {
	if s.approvals == nil {
		return
	}
	s.warnMu.Lock()
	defer s.warnMu.Unlock()
	s.approvals.tell(func(c *sessionConn) bool {
		if !c.readsWarnings.Load() || c.wasTold(w) {
			return false
		}
		c.noteTold(w)
		return true
	}, protocol.FrameDaemonWarning, protocol.DaemonWarning{Text: w.Text})
}
