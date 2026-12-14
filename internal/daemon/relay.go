package daemon

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"net"
	"slices"
	"sync"
	"time"

	"github.com/kravlab/hostrunner/internal/contain"
	"github.com/kravlab/hostrunner/internal/protocol"
	"github.com/kravlab/hostrunner/internal/transport"
)

// With an activation socket there is no daemon to listen on the approval
// socket: the approval session does, through its hub, a Server that
// serves the session's approvals and no container (WithHub,
// ServeApprovals). Each request process dials the approval socket as it
// starts serving its connection (WithSessionSocket) and, finding a hub
// there, relays its approvals through it: to the request process, the
// hub's connection is the session that serves it, so it sends the hub
// what a daemon sends its session, with the code a daemon uses; the hub
// forwards each request to its own session as one of its own, and sends
// the answer back. A request process that finds nothing listening serves
// as before, with no session. A session that takes over the hub's session
// gets the approval socket instead, unless a stop request reached the hub
// (see takeOverHub): the hub stops listening and tells it
// and every request process relayed that it moved (moveHub); the session
// listens there with a hub of its own, and each request process follows
// it there with its waiting requests and approved run (hubLink.rejoin).

// WithHub makes the Server the hub of an approval session: it serves its
// approval socket (see WithApprovals) with ServeApprovals, no container's
// socket, and takes on it, besides sessions, the relays of request
// processes (see handleRelay). Its policy and options are those a request
// process of the same runtime directory gets, and, as a daemon's, with
// WithRereadEvery it rereads its rules file by itself (see
// ServeApprovals). Its standing approvals are
// those of standing, the runtime directory's standing file, read whenever
// it shows them and written as it grants them; its session approvals it
// holds in memory, numbered by the file too. It numbers its requests after
// after: the last request number of the hub its session took over
// (protocol.Moved), 0 for none, so that no request it numbers has the
// number of one a request process sends it again (see approvals.enqueue).
// An arm from `hostrunner up` only gets its answer from a hub (see arm).
// A hub checks no mounts, WithMountCheck notwithstanding: it keeps the
// results of the mount checks its request processes forward (see
// handleRelay) as a daemon keeps those of its own.
func WithHub(standing StandingFiles, after uint64) Option {
	return func(s *Server) {
		s.hub, s.hubAfter = true, after
		s.moves = &hubMoves{relays: map[*relay]struct{}{}, done: make(chan struct{})}
		s.standingFiles = &standing
	}
}

// hubMoves is a hub's record of the relays it serves, so that a take over
// of its session tells each of them that the hub moved (see moveHub), and
// whether one did: moving is set once, and done is closed once every
// relay and both sessions are told. mu guards moving and relays; it is
// taken under approvals.takeovers, and a relay's sending under it.
// lastRequest, the hub's last request number as it moved, which the
// sessions told of the move are told (protocol.Moved), is guarded by
// approvals.takeovers.
type hubMoves struct {
	mu          sync.Mutex
	moving      bool
	relays      map[*relay]struct{}
	done        chan struct{}
	lastRequest uint64
}

// add records r, a relay that started, and reports whether it did: once
// the hub moves, it records none. A Server that is no hub (nil m) never
// moves: it records nothing and reports true.
func (m *hubMoves) add(r *relay) bool {
	if m == nil {
		return true
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.moving {
		return false
	}
	m.relays[r] = struct{}{}
	return true
}

// remove forgets r, a relay that ended; a nil m holds none.
func (m *hubMoves) remove(r *relay) {
	if m == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.relays, r)
}

// moved reports whether the hub of m moved; a Server that is no hub (nil
// m) never does.
func (m *hubMoves) moved() bool {
	if m == nil {
		return false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.moving
}

// start marks the hub as moving and returns the relays to tell.
func (m *hubMoves) start() []*relay {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.moving = true
	return slices.Collect(maps.Keys(m.relays))
}

// takeOverHub serves FrameServe of c, taking over with takeOver, for a
// hub, and reports whether it did: a take over of the session serving
// the hub moves the hub (see moveHub), and a hub that moved tells c so
// too, with FrameMoved and its last request number, so that it takes its
// turn on the approval socket with a hub of its own. A hub that a stop
// request reached does not move: a take over is served as by a stopping
// daemon, so that c learns the hub ended as the stop closes its connection
// and waits for the next one. Any other Serve is served as by a daemon.
// The caller holds approvals.takeovers, which a stop takes to set
// stopping (see Server.stop), so that a stop confirmed after this check
// finds the hub moved or not moving, never moving later.
func (s *Server) takeOverHub(c *sessionConn, takeOver bool) bool {
	if s.moves.moved() {
		_ = c.out.writeJSON(protocol.FrameMoved, protocol.Moved{LastRequest: s.moves.lastRequest})
		return true
	}
	old := s.approvals.servingConn()
	if !takeOver || old == nil || old == c || s.isStopping() {
		return false
	}
	s.moveHub(c, old)
	return true
}

// moveHub hands the approval socket to c, the session taking over old,
// the session serving the hub: the hub stops listening, which removes the
// socket; each relay is told FrameMoved, and sends nothing more, so that
// its request process opens a relay again on the socket, with the
// requests it waits on; old's session approvals end and nothing more
// reaches old; c is told FrameMoved, with the hub's last request number
// (protocol.Moved), so that it listens there with a hub of its own that
// numbers its requests after it; and old is told it was taken over (FrameTakenOver) and
// dropped. Its session gone, the hub serves no more: ServeApprovals
// returns once it has told them (see hubMoves.done). The relays are told
// before old, whose process stops the hub as old ends.
func (s *Server) moveHub(c, old *sessionConn) {
	relays := s.moves.start()
	defer close(s.moves.done)
	s.approvals.listener.Close()
	for _, r := range relays {
		r.move()
	}
	// Once no relay hears of it: a request forwarded meanwhile went to old,
	// and its request process sends it to the next hub.
	var ended int
	ended, s.moves.lastRequest = s.approvals.drop(old)
	_ = c.out.writeJSON(protocol.FrameMoved, protocol.Moved{LastRequest: s.moves.lastRequest})
	s.log.Info("approval session taken over", "pid", old.pid, "by", c.pid)
	if ended > 0 {
		s.log.Info("session approvals ended", "count", ended, "reason", approvalsEndedTakenOver, "pid", old.pid)
	}
	_ = old.out.write(protocol.Frame{Type: protocol.FrameTakenOver})
	old.conn.Close()
}

// drop makes c, if it serves the daemon, serve it no more, and returns how
// many session approvals it granted, which end with it, and the last
// request id given, which, with no session serving, stays the last. The
// requests waiting for c's answer stay until c leaves (see leave).
func (a *approvals) drop(c *sessionConn) (ended int, lastID uint64) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.serving == c {
		a.serving = nil
	}
	return a.endSessionApprovals(c), a.lastID
}

// WithSessionSocket makes the Server, a request process's, relay its
// approvals through the hub on socket, the approval socket of its runtime
// directory, when one listens there as ServeConn starts (see
// joinSession); without one it serves as it would without the option,
// nothing approved, but for the standing approvals of standing, the
// runtime directory's standing file, which it reads as it starts (see
// holdStanding). A standing approval it grants with no hub to tell (the
// hub went while the approved command was checked) it writes there.
func WithSessionSocket(socket string, standing StandingFiles) Option {
	return func(s *Server) {
		s.sessionSocket = socket
		s.standingFiles = &standing
		s.approvals = &approvals{waiting: map[uint64]*approvalRequest{}, telling: map[uint64]protocol.EndReason{}, going: map[uint64]*approvedRun{}}
	}
}

// ServeApprovals serves the approval socket of a hub (see WithHub) alone
// until ctx ends: it accepts approval sessions and relays, then closes
// the socket, which removes it, and returns once every connection it
// accepted is finished. With WithRereadEvery it rereads the rules file
// once it changes meanwhile, as Serve does for a daemon (see watchRules),
// so that its session is told of a change not allowed, and of a reread,
// as a daemon's is; that watcher ends before it returns. A take over
// of the hub's session ends it as well, once the hub has moved (see
// moveHub), and so does a stop request
// (FrameStop), draining or not, which closes the socket before it is
// confirmed (see Server.stop), as it stops Serve: a hub runs no command
// to wait for, the approved runs it relays being its request processes'.
// It returns nil once ctx ended, the hub moved or a stop request stopped
// it, and the accept error that ended it otherwise.
func (s *Server) ServeApprovals(ctx context.Context) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	closeListener := func() { s.approvals.listener.Close() }
	s.mu.Lock()
	s.stopServe, s.closeListeners = cancel, closeListener
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		s.stopServe, s.closeListeners = nil, nil
		s.mu.Unlock()
	}()
	stop := contain.AfterFunc(ctx, closeListener)
	defer stop()
	var wg sync.WaitGroup
	if s.rereadsByItself() {
		contain.GoIn(ctx, &wg, func() { s.watchRules(ctx) })
	}
	err := s.serveApprovals(ctx, &wg)
	if s.isStopping() {
		// The stop closed the socket: it is confirmed (see Server.stop)
		// before the connections are closed.
		<-ctx.Done()
	}
	if s.moves.moved() {
		// The connections close once they are told of the move.
		<-s.moves.done
	}
	s.approvals.listener.Close()
	cancel()
	wg.Wait()
	if err != nil {
		return fmt.Errorf("serve the approval socket: %w", err)
	}
	return nil
}

// relay is a hub's side of one request process's relay connection, c: the
// requests it forwarded to the hub's session, by the request process's
// ids, and the goroutines awaiting their outcomes; the hub's ids of the
// requests approved, by the request process's, until their runs start;
// and the hub's approved runs of the request process's runs going, by the
// request process's numbers, which only handleRelay's goroutine uses. mu
// guards requests and approved, and is held alone. sending makes each
// frame the relay sends and the move (see move) one at a time, and guards
// moved: once the request process is told the hub moved, it is sent
// nothing more.
type relay struct {
	s        *Server
	c        *sessionConn
	awaiting sync.WaitGroup
	mu       sync.Mutex
	requests map[uint64]*relayedRequest
	approved map[uint64]uint64
	runs     map[uint64]*approvedRun
	sending  sync.Mutex
	moved    bool
}

// relayedRequest is a request a relay forwarded: id, the hub's number for
// it, and r, the hub's request, whose outcome its await takes; withdraw
// tells await that the request process ended it unanswered, and why.
type relayedRequest struct {
	id       uint64
	r        *approvalRequest
	withdraw chan endReason // buffered: one reason is enough
}

// handleRelay serves session connection c, which opened with f, a
// FrameRelay from a request process: it answers FrameHeld with the held
// approvals, then forwards each FrameApprovalRequest of the request
// process to the hub's session as a request of its own, its
// FrameWithdrawn as the end of that request, and the frames of its
// approved runs as the hub's own approved runs (see runStarted), their
// output reaching the session alone, until the connection ends; the
// requests it forwarded that still wait then end as withdrawn, and its
// runs still going as cancelled for the daemon stopping. The results of
// the request process's mount checks, which Held says it takes
// (protocol.Held.MountChecks), it records as its own (see
// mountState.attachRelayed and mountState.requestRelayed), so that its
// session is told of them as a daemon's is. A frame it
// cannot take (one that does not decode, of a type that does not belong
// on a relay, of a run that is not going, or a failed mount check without
// its key) is refused and ends the relay too.
func (s *Server) handleRelay(ctx context.Context, c *sessionConn, f protocol.Frame) {
	var rl protocol.Relay
	if err := protocol.DecodeJSON(f, &rl); err != nil {
		s.sessionRefused(c.out, c.pid, err)
		return
	}
	if rl.Version != protocol.ApprovalVersion {
		s.sessionRefused(c.out, c.pid, fmt.Errorf("approval protocol version mismatch: request process %d, hub %d", rl.Version, protocol.ApprovalVersion))
		return
	}
	held, err := s.approvals.heldList()
	if err != nil {
		// The request is served with the session approvals alone.
		s.log.Warn("standing approvals not read", "error", err)
	}
	if err := c.out.writeJSON(protocol.FrameHeld, protocol.Held{Approvals: held, Served: s.approvals.served(), MountChecks: true}); err != nil {
		return
	}
	r := &relay{s: s, c: c, requests: map[uint64]*relayedRequest{}, approved: map[uint64]uint64{}, runs: map[uint64]*approvedRun{}}
	defer r.end()
	if s.moves.add(r) {
		defer s.moves.remove(r)
	} else {
		r.move() // the hub moved as the relay was taken
	}
	for {
		f, err := protocol.ReadFrame(c.conn)
		if err != nil {
			return
		}
		switch f.Type {
		case protocol.FrameApprovalRequest:
			var msg protocol.ApprovalRequest
			if err := protocol.DecodeJSON(f, &msg); err != nil {
				s.sessionRefused(c.out, c.pid, err)
				return
			}
			r.forward(ctx, msg)
		case protocol.FrameWithdrawn:
			var w protocol.Withdrawn
			if err := protocol.DecodeJSON(f, &w); err != nil {
				s.sessionRefused(c.out, c.pid, err)
				return
			}
			reason := endReason(w.Reason)
			if _, ok := reason.withdrawn(); !ok {
				s.sessionRefused(c.out, c.pid, fmt.Errorf("a request withdrawn for %q", w.Reason))
				return
			}
			r.withdraw(w.ID, reason)
		case protocol.FrameGrant:
			var g protocol.Grant
			if err := protocol.DecodeJSON(f, &g); err != nil {
				s.sessionRefused(c.out, c.pid, err)
				return
			}
			if g.Kind != protocol.ScopeStanding && g.Kind != protocol.ScopeSession {
				s.sessionRefused(c.out, c.pid, fmt.Errorf("a grant of kind %q", g.Kind))
				return
			}
			s.grantRelayed(g)
		case protocol.FrameRunStarted:
			var m protocol.RunStarted
			if err := protocol.DecodeJSON(f, &m); err != nil {
				s.sessionRefused(c.out, c.pid, err)
				return
			}
			r.runStarted(m)
		case protocol.FrameRunOutput:
			var m protocol.RunOutput
			if err := protocol.DecodeJSON(f, &m); err != nil {
				s.sessionRefused(c.out, c.pid, err)
				return
			}
			run, ok := r.runs[m.Run]
			if !ok {
				s.sessionRefused(c.out, c.pid, fmt.Errorf("output of run %d, which is not going", m.Run))
				return
			}
			// For a relayed run, which session a chunk reaches is decided
			// here, when the hub reads it, not when the container took it
			// (unlike runTee.Write, which decides before the container
			// write). So the "earlier output not received" boundary of a
			// take over is best effort: a chunk the container already took
			// but still on its way to the hub may reach the session that
			// took over. The window is the latency from the request
			// process to the hub.
			run.output(m.Stderr, m.Data)
		case protocol.FrameRunEnded:
			var m protocol.RunEnded
			if err := protocol.DecodeJSON(f, &m); err != nil {
				s.sessionRefused(c.out, c.pid, err)
				return
			}
			run, ok := r.runs[m.Run]
			if !ok {
				s.sessionRefused(c.out, c.pid, fmt.Errorf("the end of run %d, which is not going", m.Run))
				return
			}
			delete(r.runs, m.Run)
			run.end(protocol.RunEnded{Code: m.Code, Error: m.Error, Cancelled: m.Cancelled, Dropped: m.Dropped})
		case protocol.FrameMountCheckFailed:
			var m protocol.MountCheckFailed
			if err := protocol.DecodeJSON(f, &m); err != nil {
				s.sessionRefused(c.out, c.pid, err)
				return
			}
			if m.Key == nil || m.Key.Reason == "" {
				s.sessionRefused(c.out, c.pid, errors.New("a failed mount check without its path and reason"))
				return
			}
			if m.Attach {
				s.hubMount.attachRelayed(relayedKey(m), m.Error)
			} else {
				s.hubMount.requestRelayed(m.Rule, relayedKey(m), m.Error)
			}
		case protocol.FrameMountCheckPassed:
			var m protocol.MountCheckPassed
			if err := protocol.DecodeJSON(f, &m); err != nil {
				s.sessionRefused(c.out, c.pid, err)
				return
			}
			if m.Attach {
				s.hubMount.attachRelayed(mountFailureKey{}, "")
			} else {
				s.hubMount.requestRelayed(m.Rule, mountFailureKey{}, "")
			}
		default:
			s.sessionRefused(c.out, c.pid, fmt.Errorf("frame type %d does not belong on a relay", f.Type))
			return
		}
	}
}

// forward enqueues msg, request msg.ID of the request process, as a
// request of the hub, to be shown to its session, acknowledges it with
// FrameEnqueued, and awaits its outcome in a goroutine of its own (see
// await). A request the hub cannot enqueue is answered at once with
// FrameUnanswered, as a daemon refuses it.
func (r *relay) forward(ctx context.Context, msg protocol.ApprovalRequest) {
	theirs := msg.ID
	id, req, err := r.s.approvals.enqueue(msg)
	if err != nil {
		reason := protocol.UnansweredNoSession
		if errors.Is(err, errTooLarge) {
			reason = protocol.UnansweredTooLarge
		}
		r.send(protocol.FrameUnanswered, protocol.Unanswered{ID: theirs, Reason: reason})
		return
	}
	rr := &relayedRequest{id: id, r: req, withdraw: make(chan endReason, 1)}
	r.mu.Lock()
	r.requests[theirs] = rr
	r.mu.Unlock()
	// Before await starts: its answer follows the acknowledgement.
	r.send(protocol.FrameEnqueued, protocol.Enqueued{ID: theirs, HubID: id})
	contain.GoIn(ctx, &r.awaiting, func() { r.await(theirs, rr) })
}

// await takes the outcome of rr, the request process's request theirs:
// the human's answer, sent back as FrameAnswer; or its end at the hub,
// sent back as FrameUnanswered when its reason is the hub's (see
// unansweredReason); or its end in the request process, which the hub's
// session is told of as a daemon tells it (see approvals.end).
func (r *relay) await(theirs uint64, rr *relayedRequest) {
	var o outcome
	select {
	case o = <-rr.r.done:
	case reason := <-rr.withdraw:
		o = r.s.approvals.end(rr.id, rr.r, reason)
	}
	r.mu.Lock()
	delete(r.requests, theirs)
	if o.ended == "" && o.answer.Scope != "" {
		// Before the answer goes: the run it starts names theirs.
		r.approved[theirs] = rr.id
	}
	r.mu.Unlock()
	if o.ended == "" {
		r.send(protocol.FrameAnswer, protocol.Answer{ID: theirs, Scope: o.answer.Scope, Note: o.answer.Note})
		return
	}
	if reason, ok := unansweredReason(o.ended); ok {
		r.send(protocol.FrameUnanswered, protocol.Unanswered{ID: theirs, Reason: reason})
	}
}

// grantRelayed grants g, the standing or session approval a request
// process's approved command granted as it started, as the hub's own: a
// session approval belongs to the session serving the hub, and is not
// granted, which is logged, while none serves. Both are logged as a
// daemon logs them, by the hub's numbers.
func (s *Server) grantRelayed(g protocol.Grant) {
	req := protocol.Request{Argv: g.Argv, Cwd: g.Cwd}
	var by *sessionConn
	if g.Kind == protocol.ScopeSession {
		if by = s.approvals.servingConn(); by == nil {
			s.log.Info("session approval not granted", "approval_id", g.Request, "reason", approvalsEndedLeft)
			return
		}
	}
	n, ok, err := s.approvals.grant(req, g.Guarded, passesOf(g.Passes), by)
	if err != nil {
		s.log.Error(string(g.Kind)+" approval not granted", "approval_id", g.Request, "error", err)
		return
	}
	if !ok {
		s.log.Info("session approval not granted", "approval_id", g.Request, "reason", approvalsEndedLeft)
		return
	}
	s.log.Info(string(g.Kind)+" approval granted", "approval", n, "argv", g.Argv, "cwd", g.Cwd, "approval_id", g.Request)
}

// rereadAdded rereads the rules file of a request process whose request
// the session answered by adding a rule, which the hub reread as the
// session wrote it (see reread): the request process read its rules as it
// started, before the rule was there. A Server that does not reread its
// rules (see WithReread) keeps them, as does a reread that fails, which is
// logged.
func (s *Server) rereadAdded() {
	if s.rereadFile == nil {
		return
	}
	s.rereading.Lock()
	defer s.rereading.Unlock()
	p, digest, err := s.rereadFile()
	if err != nil {
		s.log.Warn("rules not reread", "file", s.approvals.rulesFile, "error", err)
		return
	}
	s.mu.Lock()
	s.policy, s.digest = p, digest
	s.mu.Unlock()
}

// withdraw ends the request process's request theirs, if the hub awaits
// it, unanswered for reason.
func (r *relay) withdraw(theirs uint64, reason endReason) {
	r.mu.Lock()
	rr := r.requests[theirs]
	r.mu.Unlock()
	if rr != nil {
		rr.end(reason)
	}
}

// runStarted starts the hub's approved run of m, the start of the request
// process's run m.Run, the run of the request the hub's id names, or a
// repeat: the hub's session is told of it as of the hub's own (see
// approvals.startRun). A run that started before (m.Earlier), announced
// by a request process that moved here from the hub before (see
// approvals.rejoined), names a request this hub never had: it keeps the
// request process's id, which marks it as no repeat.
func (r *relay) runStarted(m protocol.RunStarted) {
	theirs := m.Run
	if request := m.Request; request != 0 {
		r.mu.Lock()
		if id, ok := r.approved[request]; ok || !m.Earlier {
			m.Request = id
		}
		delete(r.approved, request)
		r.mu.Unlock()
	}
	r.runs[theirs] = r.s.approvals.startRun(m)
}

// end, as the relay connection ends, ends every request it forwarded that
// still waits as withdrawn, waits for their awaits, and ends the runs
// still going as cancelled for the daemon stopping: the request process
// is gone.
func (r *relay) end() {
	r.mu.Lock()
	for _, rr := range r.requests {
		rr.end(endedWithdrawn)
	}
	r.mu.Unlock()
	r.awaiting.Wait()
	for _, run := range r.runs {
		run.end(protocol.RunEnded{Cancelled: protocol.CancelledStopping})
	}
}

// end tells rr's await that the request process ended rr for reason,
// unless it was told already.
func (rr *relayedRequest) end(reason endReason) {
	select {
	case rr.withdraw <- reason:
	default:
	}
}

// send sends the request process a frame of type t carrying v. As in
// enqueue, a peer that does not take it is gone: its connection is
// closed, which ends the relay. Once the relay moved (see move) nothing is
// sent: the request process sends its requests to the next hub.
func (r *relay) send(t protocol.FrameType, v any) {
	r.sending.Lock()
	defer r.sending.Unlock()
	if r.moved {
		return
	}
	if err := r.c.out.writeJSON(t, v); err != nil {
		r.c.conn.Close()
	}
}

// move tells the request process that the hub moved (FrameMoved), after
// every frame sent before and before none: it opens a relay again on the
// approval socket. The relay goes on until the request process closes
// it.
func (r *relay) move() {
	r.sending.Lock()
	defer r.sending.Unlock()
	r.moved = true
	if err := r.c.out.write(protocol.Frame{Type: protocol.FrameMoved}); err != nil {
		r.c.conn.Close()
	}
}

// unansweredReason returns how the hub tells a request process that its
// request ended at the hub for reason, and whether it does: not for an end
// the request process itself told the hub of.
func unansweredReason(reason endReason) (protocol.UnansweredReason, bool) {
	switch reason {
	case endedSessionLeft:
		return protocol.UnansweredSessionLeft, true
	case endedStopping:
		return protocol.UnansweredStopping, true
	}
	return "", false
}

// relayOutcome returns the outcome of a request the hub ended unanswered
// for reason, which its client is refused with as a daemon refuses it for
// that reason, and whether reason is known.
func relayOutcome(reason protocol.UnansweredReason) (outcome, bool) {
	switch reason {
	case protocol.UnansweredNoSession:
		return outcome{ended: endedNoSession, refused: &refusal{protocol.ExitRejected, noSessionMessage, errNoSession}}, true
	case protocol.UnansweredTooLarge:
		return outcome{ended: endedTooLarge, refused: &refusal{protocol.ExitRejected, tooLargeMessage, errTooLarge}}, true
	case protocol.UnansweredSessionLeft:
		return outcome{ended: endedSessionLeft}, true
	case protocol.UnansweredStopping:
		return outcome{ended: endedStopping}, true
	}
	return outcome{}, false
}

// heldList returns the standing and session approvals the daemon holds,
// oldest first, with the path failures each passes as given, as a hub
// tells a request process of them (protocol.Held). With a standing file it
// cannot read it returns the error and the session approvals alone.
func (a *approvals) heldList() ([]protocol.HeldApproval, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	held, err := a.heldNow()
	if err != nil {
		held = a.held
	}
	list := make([]protocol.HeldApproval, len(held))
	for i, ha := range held {
		list[i] = protocol.HeldApproval{Standing: ha.Standing, Passes: ha.passes.list()}
	}
	return list, err
}

// list returns the path failures pp passes as given, by argv index, as the
// wire gives them (protocol.PathPass).
func (pp pathPasses) list() []protocol.PathPass {
	var list []protocol.PathPass
	for _, index := range slices.Sorted(maps.Keys(pp.seen)) {
		list = append(list, protocol.PathPass{Index: index, Message: pp.seen[index]})
	}
	return list
}

// passesOf returns the pathPasses that pass as given the path failures
// list gives (see pathPasses.list).
func passesOf(list []protocol.PathPass) pathPasses {
	pp := pathPasses{seen: make(map[int]string, len(list))}
	for _, p := range list {
		pp.seen[p.Index] = p.Message
	}
	return pp
}

// relayed makes c, a request process's connection to a hub, the session
// that serves the daemon, and held, the approvals the hub holds (see
// heldList), the approvals the daemon holds: a session approval among
// them belongs to c, the session that serves it.
func (a *approvals) relayed(c *sessionConn, held []protocol.HeldApproval) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.serving = c
	for _, h := range held {
		ha := heldApproval{Standing: h.Standing, passes: passesOf(h.Passes)}
		if h.Session {
			ha.by = c
		}
		a.held = append(a.held, ha)
		a.lastHeld = max(a.lastHeld, h.N)
	}
}

// away makes c, a request process's connection to a hub that moved, serve
// the Server no more: until the next hub serves it (see rejoined), no
// session does, and the requests waiting for c's answer wait for that
// hub's.
func (a *approvals) away(c *sessionConn) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.serving == c {
		a.serving = nil
	}
}

// rejoined makes c, a request process's connection to the hub that old's
// hub moved to, the session that serves the daemon, and held, the
// approvals c's hub holds, the approvals the daemon holds, in place of
// old's: a session approval among them belongs to c. It announces on c's
// run feed the approved runs going, marked as started earlier, as a
// session that starts serving a daemon is announced them (see serve), and
// sends c the requests that waited for old's answer, each with the rest of
// its limit and the id old's hub gave it, if it showed it, which c's hub
// keeps (protocol.ApprovalRequest.HubID); they wait for c's answer now. As
// in enqueue, a hub that does not take them is gone: c is closed.
func (a *approvals) rejoined(old, c *sessionConn, held []protocol.HeldApproval) {
	a.mu.Lock()
	a.serving = c
	a.held = nil
	for _, h := range held {
		ha := heldApproval{Standing: h.Standing, passes: passesOf(h.Passes)}
		if h.Session {
			ha.by = c
		}
		a.held = append(a.held, ha)
		a.lastHeld = max(a.lastHeld, h.N)
	}
	feed := c.runs.Load()
	for _, n := range slices.Sorted(maps.Keys(a.going)) {
		feed.started(a.going[n].announced())
	}
	var moved []protocol.ApprovalRequest
	for _, r := range a.waiting {
		if r.session == old {
			r.session = c
			msg := r.msg
			msg.TimeoutMs = max(time.Until(r.deadline).Milliseconds(), 1)
			msg.HubID = r.hubID
			moved = append(moved, msg)
		}
	}
	a.mu.Unlock()
	slices.SortFunc(moved, func(x, y protocol.ApprovalRequest) int { return cmp.Compare(x.ID, y.ID) })
	for _, msg := range moved {
		if err := c.out.writeJSON(protocol.FrameApprovalRequest, msg); err != nil {
			c.conn.Close()
			return
		}
	}
}

// unanswered ends request id, waiting for c's answer, with o, the outcome
// of its end at the hub c is the connection to, unless something else
// ended it first.
func (a *approvals) unanswered(c *sessionConn, id uint64, o outcome) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if r, ok := a.waiting[id]; ok && r.session == c {
		delete(a.waiting, id)
		r.done <- o
	}
}

// rejoinInterval is how often a request process whose hub moved dials the
// approval socket again, until the next hub serves there (see rejoin).
const rejoinInterval = 20 * time.Millisecond

// hubLink is a request process's relay through the hubs on its session
// socket: the connection to the hub it goes through now and that
// connection's run feed, which a move to the next hub replaces (see
// rejoin); left, once the request is done (see joinSession), after which
// no connection replaces them. mu guards c, feed and left, and is held
// alone. ctx is the daemon's context; redial ends with it or once the
// request is done, and with it the dialling of the next hub. goroutines
// are the ones reading the hubs (see read) and pumping the feeds.
type hubLink struct {
	s          *Server
	ctx        context.Context
	redial     context.Context
	mu         sync.Mutex
	c          *sessionConn
	feed       *runFeed
	left       bool
	goroutines sync.WaitGroup
}

// joinSession dials the hub on the Server's session socket (see
// WithSessionSocket) under ctx, the daemon's context, and relays the
// Server's approvals through it: the hub's connection becomes the session
// that serves the Server, which asked for runs, and goroutines read the
// hub's answers (see readHub) and write the frames of the request's
// approved run (see runFeed). The hub is told the result of the
// attach-time mount check, made before (see mountState.relayAttach), and
// then that of each per-request check (see mountState.record), if it takes
// them. A hub that moves, its session taken over,
// is followed to the next one (see rejoin), which is told the result of the
// attach-time check as well. It returns what ends that once
// the request is done: it stops following, lets the run feed write what it
// holds, within stopReportTimeout, closes the connection and waits for the
// goroutines. With nothing listening on the socket, or a hub that does not
// take the relay, which is logged, the Server carries on with no session,
// holding the standing approvals of its standing file (see holdStanding).
func (s *Server) joinSession(ctx context.Context) (leave func()) {
	conn, held, err := s.dialHub(ctx)
	if err != nil {
		if !transport.NothingListens(err) {
			s.log.Warn("approval session not reached", "socket", s.sessionSocket, "error", err)
		}
		s.holdStanding()
		return func() {}
	}
	redial, endRedial := context.WithCancel(ctx)
	l := &hubLink{s: s, ctx: ctx, redial: redial}
	c := l.attach(conn, held)
	s.approvals.relayed(c, held.Approvals)
	s.mount.relayAttach()
	contain.GoIn(ctx, &l.goroutines, func() { l.read(c) })
	stop := contain.AfterFunc(ctx, l.closeConn)
	return func() {
		stop()
		endRedial()
		l.mu.Lock()
		l.left = true
		c, feed := l.c, l.feed
		l.mu.Unlock()
		// The end of the request's run goes to the hub before the
		// connection closes.
		feed.drain(time.Now().Add(stopReportTimeout))
		feed.stop()
		c.conn.Close()
		l.goroutines.Wait()
	}
}

// dialHub dials the hub on the Server's session socket under ctx and
// opens a relay on the connection (see openRelay); on an error it has
// closed the connection.
func (s *Server) dialHub(ctx context.Context) (net.Conn, protocol.Held, error) {
	conn, err := transport.Unix{Path: s.sessionSocket}.Dial(ctx)
	if err != nil {
		return nil, protocol.Held{}, err
	}
	held, err := openRelay(conn, s.requestTimeout)
	if err != nil {
		conn.Close()
		return nil, protocol.Held{}, err
	}
	return conn, held, nil
}

// attach makes conn, a relay the hub took with held, the connection l
// goes through, with a run feed of its own, whose pump it starts, and
// returns it as the session that serves the Server; the caller makes it
// serve (see approvals.relayed and approvals.rejoined). It returns nil,
// conn closed, once the request is done.
func (l *hubLink) attach(conn net.Conn, held protocol.Held) *sessionConn {
	_, pid, _ := transport.PeerCred(conn) // the pid names the hub in the log only
	c := &sessionConn{conn: conn, out: &frameWriter{conn: conn, timeout: sessionWriteTimeout}, pid: pid, relay: true, hubServed: held.Served, hubMountChecks: held.MountChecks}
	feed := newRunFeed(c.out)
	c.runs.Store(feed)
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.left {
		conn.Close()
		return nil
	}
	l.c, l.feed = c, feed
	contain.GoIn(l.ctx, &l.goroutines, feed.pump)
	return c
}

// closeConn closes the connection l goes through, as the daemon stops.
func (l *hubLink) closeConn() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.c.conn.Close()
}

// read reads the hub on c (see readHub) and, each time the hub moves, the
// next one (see rejoin), until a hub's connection ends or the request is
// done.
func (l *hubLink) read(c *sessionConn) {
	for c != nil && l.s.readHub(l.ctx, c) {
		c = l.rejoin(c)
	}
}

// rejoin follows the hub on old, which moved (FrameMoved), to the next
// one: it dials the session socket every rejoinInterval until a hub served
// by a session takes the relay, or the request is done (nil). That hub's
// connection replaces old (see attach), whose feed stops, and serves the
// Server with the approvals it holds (see approvals.rejoined), which sends
// it the requests waiting and announces the approved runs going. That hub,
// which starts with no mount state, is told the result of the attach-time
// mount check, if it takes it (see mountState.relayAttach), as joinSession
// tells the first, holding no lock.
func (l *hubLink) rejoin(old *sessionConn) *sessionConn {
	l.mu.Lock()
	oldFeed := l.feed
	l.mu.Unlock()
	tick := time.NewTicker(rejoinInterval)
	defer tick.Stop()
	for {
		conn, held, err := l.s.dialHub(l.redial)
		if err == nil {
			if held.Served {
				c := l.attach(conn, held)
				if c == nil {
					return nil
				}
				oldFeed.stop()
				old.conn.Close()
				l.s.approvals.rejoined(old, c, held.Approvals)
				l.s.mount.relayAttach()
				return c
			}
			conn.Close()
		}
		select {
		case <-l.redial.Done():
			return nil
		case <-tick.C:
		}
	}
}

// openRelay opens a relay on conn, a new connection to a hub, within
// timeout, and returns the hub's answer: the approvals it holds, and
// whether a session serves it.
func openRelay(conn net.Conn, timeout time.Duration) (protocol.Held, error) {
	_ = conn.SetDeadline(time.Now().Add(timeout))
	defer func() { _ = conn.SetDeadline(time.Time{}) }()
	if err := protocol.WriteJSON(conn, protocol.FrameRelay, protocol.Relay{Version: protocol.ApprovalVersion}); err != nil {
		return protocol.Held{}, err
	}
	f, err := protocol.ReadFrame(conn)
	if err != nil {
		return protocol.Held{}, fmt.Errorf("the hub did not answer: %w", err)
	}
	if f.Type != protocol.FrameHeld {
		var e protocol.Error
		if f.Type == protocol.FrameError && protocol.DecodeJSON(f, &e) == nil {
			return protocol.Held{}, fmt.Errorf("the hub refused the relay: %s", e.Message)
		}
		return protocol.Held{}, fmt.Errorf("the hub answered the relay with frame type %d", f.Type)
	}
	var held protocol.Held
	if err := protocol.DecodeJSON(f, &held); err != nil {
		return protocol.Held{}, err
	}
	return held, nil
}

// readHub reads the frames of the hub on c, the session that serves the
// Server, until the connection ends: an answer goes to its request, as a
// session's does; FrameEnqueued acknowledges its request (see
// awaitEnqueued); FrameUnanswered ends its request as the hub ended it
// (see relayOutcome); FrameMoved says the hub moved, which readHub reports
// (moved), c no longer serving the Server and the requests waiting for its
// answer waiting for the next hub's (see approvals.away). Any other frame
// ends the connection. Once it ends, c leaves, as a session that leaves a
// daemon does: every request still waiting for its answer ends, for the
// daemon stopping once ctx ended.
func (s *Server) readHub(ctx context.Context, c *sessionConn) (moved bool) {
	defer func() {
		if moved {
			s.approvals.away(c)
			return
		}
		reason := endedSessionLeft
		if ctx.Err() != nil {
			reason = endedStopping
		}
		s.approvals.leave(c, reason)
	}()
	for {
		f, err := protocol.ReadFrame(c.conn)
		if err != nil {
			return false
		}
		switch f.Type {
		case protocol.FrameMoved:
			s.log.Info("approval session moved", "pid", c.pid)
			return true
		case protocol.FrameAnswer:
			var ans protocol.Answer
			if err := protocol.DecodeJSON(f, &ans); err != nil {
				s.hubRefused(c, err)
				return
			}
			s.approvals.answer(c, ans)
		case protocol.FrameEnqueued:
			var e protocol.Enqueued
			if err := protocol.DecodeJSON(f, &e); err != nil {
				s.hubRefused(c, err)
				return
			}
			s.approvals.enqueued(c, e)
		case protocol.FrameUnanswered:
			var u protocol.Unanswered
			if err := protocol.DecodeJSON(f, &u); err != nil {
				s.hubRefused(c, err)
				return
			}
			o, ok := relayOutcome(u.Reason)
			if !ok {
				s.hubRefused(c, fmt.Errorf("a request unanswered for %q", u.Reason))
				return
			}
			s.approvals.unanswered(c, u.ID, o)
		default:
			s.hubRefused(c, fmt.Errorf("frame type %d does not belong on a relay", f.Type))
			return
		}
	}
}

// tellGrant has the hub on c, a request process's connection to it, grant
// g (see grantRelayed). As in enqueue, a hub that does not take the frame
// is gone: the connection is closed.
func (c *sessionConn) tellGrant(g protocol.Grant) {
	if err := c.out.writeJSON(protocol.FrameGrant, g); err != nil {
		c.conn.Close()
	}
}

// hubRefused logs err, a frame of the hub on c that breaks the relay, and
// closes the connection.
func (s *Server) hubRefused(c *sessionConn, err error) {
	s.log.Warn("approval session relay failed", "pid", c.pid, "error", err)
	c.conn.Close()
}
