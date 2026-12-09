package daemon

import (
	"slices"

	"github.com/kravlab/hostrunner/internal/protocol"
)

// Warning is a warning about the daemon's containers, as the container
// watcher gives it (see WithWarnings and Server.Warned): Text is its one
// text, which the log and the approval session both show. SeveralConfigs
// marks the warning that the armed containers belong to more than one
// devcontainer config while no container selector is set.
type Warning struct {
	Text           string
	SeveralConfigs bool
}

// WithWarnings lets the Server report in its hello the warnings about its
// containers that hold now (protocol.DaemonInfo.Warnings), as current
// returns them: those of the latest arm (e.g. the container watcher's).
// current is called from connection goroutines, so it must be safe for
// concurrent use, and while the Server holds a lock that Warned takes, so
// it must not wait for a call of Warned. A session that starts serving is
// also told of each warning that holds then and its hello did not carry
// (see Warned). Without it, the Server reports none. With WithMountCheck
// too, the refusal of a failed mount check built while a SeveralConfigs
// warning holds says so (see mountState.failureRefusal).
func WithWarnings(current func() []Warning) Option {
	return func(s *Server) { s.warnings = current }
}

// currentWarnings returns the texts of the warnings that hold now (see
// WithWarnings), in the order current gives them; nil without the option
// or while none holds.
func (s *Server) currentWarnings() []string {
	if s.warnings == nil {
		return nil
	}
	var texts []string
	for _, w := range s.warnings() {
		texts = append(texts, w.Text)
	}
	return texts
}

// untoldWarnings returns the texts of the warnings that hold now (see
// WithWarnings) that c's DaemonInfo did not carry
// (sessionConn.helloWarnings), for serveSession to send c as it starts
// serving. The caller holds s.warnMu.
func (s *Server) untoldWarnings(c *sessionConn) []string {
	return slices.DeleteFunc(s.currentWarnings(), func(text string) bool {
		return slices.Contains(c.helloWarnings, text)
	})
}

// Warned tells the session serving the daemon, if it reads the frame
// (protocol.Serve.Warnings), of w, a warning about the daemon's
// containers that the caller logged, with protocol.FrameDaemonWarning.
// Without a serving session, or without approvals, it does nothing. A
// session that does not take the frame is gone, as in enqueue. It is safe
// for concurrent use.
//
// The caller makes w one of the warnings that hold (see WithWarnings)
// before it calls Warned, as the container watcher does. A session then
// never misses a warning of the latest arm: its DaemonInfo carries it, or
// it is told of it as it starts serving (see serveSession), or here once
// it serves; Warned and a session starting to serve take turns (warnMu).
// A session that says Hello or starts serving between the moment w comes
// to hold and this call may be told of w twice.
func (s *Server) Warned(w Warning) {
	if s.approvals == nil {
		return
	}
	s.warnMu.Lock()
	defer s.warnMu.Unlock()
	s.approvals.tell(func(c *sessionConn) bool { return c.readsWarnings.Load() }, protocol.FrameDaemonWarning, protocol.DaemonWarning{Text: w.Text})
}
