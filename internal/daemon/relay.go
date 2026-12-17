package daemon

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sync"
	"time"

	"github.com/kravlab/hostrunner/internal/contain"
	"github.com/kravlab/hostrunner/internal/protocol"
)

// relay is a hub's side of one request process's relay connection, c: the
// requests it forwarded to the hub's session, by the request process's
// ids, and the goroutines awaiting their outcomes; the hub's ids of the
// requests approved, by the request process's, until their runs start;
// and the hub's approved runs of the request process's runs going, by the
// request process's numbers, which only handleRelay's goroutine uses. mu
// guards requests and approved, and is held alone. sending makes each
// frame the relay sends, FrameHeld first, and the move (see move) one at
// a time, and guards moved: once the request process is told the hub
// moved, it is sent nothing more. mount is the hub's mount check, which
// keeps the results the request process forwards.
type relay struct {
	s        *Server
	mount    *mountState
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
// approvals and whether a session serves the hub, once its first session
// served it or by the request process's deadline (see
// awaitFirstSession), or ends unanswered as the connection ends first,
// tells it of each approval its session revokes from then on (see
// tellRevoked), and forwards each FrameApprovalRequest of the request
// process to the hub's session as a request of its own, its
// FrameWithdrawn as the end of that request, and the frames of its
// approved runs as the hub's own approved runs (see runStarted), their
// output reaching the session alone, until the connection ends; the
// requests it forwarded that still wait then end as withdrawn, and its
// runs still going as cancelled for the daemon stopping.
//
// The results of the request process's mount checks, which Held says it
// takes (protocol.Held.MountChecks), it records as its own (see
// mountState.attachRelayed and mountState.requestRelayed), so that its
// session is told of them as a daemon's is.
//
// A frame it cannot take (one that does not decode, of a type that does
// not belong on a relay, of a run that is not going, or a failed mount
// check without its key) is refused and ends the relay too.
func (h *hub) handleRelay(ctx context.Context, c *sessionConn, f protocol.Frame) {
	s := h.s
	rl, ok := decodeRelayed[protocol.Relay](s, c, f)
	if !ok {
		return
	}
	if rl.Version != protocol.ApprovalVersion {
		s.sessionRefused(c.out, c.pid, fmt.Errorf(
			"approval protocol version mismatch: request process %d, hub %d",
			rl.Version,
			protocol.ApprovalVersion,
		))
		return
	}
	if !rl.Deadline.IsZero() && !s.awaitFirstSession(ctx, c, rl.Deadline) {
		return
	}
	r := &relay{
		s: s, mount: h.mount, c: c,
		requests: map[uint64]*relayedRequest{}, approved: map[uint64]uint64{}, runs: map[uint64]*approvedRun{},
	}
	defer r.end()
	// The relay is recorded before the held approvals are read, and sends
	// nothing before FrameHeld: an approval revoked before they are read is
	// not among them, and one revoked after is told the relay after
	// FrameHeld (see tellRevoked).
	r.sending.Lock()
	added := h.moves.add(r)
	if added {
		defer h.moves.remove(r)
	}
	held, err := s.approvals.heldList()
	if err != nil {
		// The request is served with the session approvals alone.
		s.log.Warn("standing approvals not read", "error", err)
	}
	err = c.out.writeJSON(
		protocol.FrameHeld,
		protocol.Held{Approvals: held, Served: s.approvals.served(), MountChecks: true},
	)
	r.sending.Unlock()
	if err != nil {
		return
	}
	// From here on a revoke is told the request process (see tellRevoked).
	s.log.Info("relay answered", "pid", c.pid)
	if !added {
		r.move() // the hub moved as the relay was taken
	}
	for {
		f, err := protocol.ReadFrame(c.conn)
		if err != nil {
			return
		}
		var taken bool
		switch f.Type {
		case protocol.FrameApprovalRequest:
			taken = r.takeApprovalRequest(ctx, f)
		case protocol.FrameWithdrawn:
			taken = r.takeWithdrawn(f)
		case protocol.FrameGrant:
			taken = r.takeGrant(f)
		case protocol.FrameRunStarted:
			taken = r.takeRunStarted(f)
		case protocol.FrameRunOutput:
			taken = r.takeRunOutput(f)
		case protocol.FrameRunEnded:
			taken = r.takeRunEnded(f)
		case protocol.FrameMountCheckFailed:
			taken = r.takeMountCheckFailed(f)
		case protocol.FrameMountCheckPassed:
			taken = r.takeMountCheckPassed(f)
		default:
			s.sessionRefused(c.out, c.pid, fmt.Errorf("frame type %d does not belong on a relay", f.Type))
		}
		if !taken {
			return
		}
	}
}

// decodeRelayed decodes f, a frame of the request process on session
// connection c, as a T. A frame that does not decode is refused, which
// ends the relay, and ok is false.
func decodeRelayed[T any](s *Server, c *sessionConn, f protocol.Frame) (v T, ok bool) {
	if err := protocol.DecodeJSON(f, &v); err != nil {
		s.sessionRefused(c.out, c.pid, err)
		return v, false
	}
	return v, true
}

// takeApprovalRequest forwards the request of FrameApprovalRequest f to
// the hub's session (see forward). It reports whether the relay goes on,
// as each take method of the relay does: false once f is refused.
func (r *relay) takeApprovalRequest(ctx context.Context, f protocol.Frame) bool {
	msg, ok := decodeRelayed[protocol.ApprovalRequest](r.s, r.c, f)
	if !ok {
		return false
	}
	r.forward(ctx, msg)
	return true
}

// takeWithdrawn ends the forwarded request FrameWithdrawn f names for its
// reason (see withdraw), refusing a reason a request is not withdrawn for.
func (r *relay) takeWithdrawn(f protocol.Frame) bool {
	w, ok := decodeRelayed[protocol.Withdrawn](r.s, r.c, f)
	if !ok {
		return false
	}
	reason := endReason(w.Reason)
	if _, ok := reason.withdrawn(); !ok {
		r.s.sessionRefused(r.c.out, r.c.pid, fmt.Errorf("a request withdrawn for %q", w.Reason))
		return false
	}
	r.withdraw(w.ID, reason)
	return true
}

// takeGrant records the standing or session approval of FrameGrant f as
// the hub's (see Server.grantRelayed), refusing a grant of another kind.
func (r *relay) takeGrant(f protocol.Frame) bool {
	g, ok := decodeRelayed[protocol.Grant](r.s, r.c, f)
	if !ok {
		return false
	}
	if g.Kind != protocol.ScopeStanding && g.Kind != protocol.ScopeSession {
		r.s.sessionRefused(r.c.out, r.c.pid, fmt.Errorf("a grant of kind %q", g.Kind))
		return false
	}
	r.s.grantRelayed(g)
	return true
}

// takeRunStarted starts the hub's approved run of the run FrameRunStarted
// f tells of (see runStarted).
func (r *relay) takeRunStarted(f protocol.Frame) bool {
	m, ok := decodeRelayed[protocol.RunStarted](r.s, r.c, f)
	if !ok {
		return false
	}
	r.runStarted(m)
	return true
}

// takeRunOutput passes the output of FrameRunOutput f on to its run,
// refusing output of a run that is not going.
func (r *relay) takeRunOutput(f protocol.Frame) bool {
	m, ok := decodeRelayed[protocol.RunOutput](r.s, r.c, f)
	if !ok {
		return false
	}
	run, ok := r.runs[m.Run]
	if !ok {
		r.s.sessionRefused(r.c.out, r.c.pid, fmt.Errorf("output of run %d, which is not going", m.Run))
		return false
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
	return true
}

// takeRunEnded ends the run FrameRunEnded f tells the end of, refusing
// the end of a run that is not going.
func (r *relay) takeRunEnded(f protocol.Frame) bool {
	m, ok := decodeRelayed[protocol.RunEnded](r.s, r.c, f)
	if !ok {
		return false
	}
	run, ok := r.runs[m.Run]
	if !ok {
		r.s.sessionRefused(r.c.out, r.c.pid, fmt.Errorf("the end of run %d, which is not going", m.Run))
		return false
	}
	delete(r.runs, m.Run)
	run.end(protocol.RunEnded{Code: m.Code, Error: m.Error, Cancelled: m.Cancelled, Dropped: m.Dropped})
	return true
}

// takeMountCheckFailed records the failed mount check of
// FrameMountCheckFailed f as the hub's, refusing one without its key.
func (r *relay) takeMountCheckFailed(f protocol.Frame) bool {
	m, ok := decodeRelayed[protocol.MountCheckFailed](r.s, r.c, f)
	if !ok {
		return false
	}
	if m.Key == nil || m.Key.Reason == "" {
		r.s.sessionRefused(r.c.out, r.c.pid, errors.New("a failed mount check without its path and reason"))
		return false
	}
	if m.Attach {
		r.mount.attachRelayed(relayedKey(m), m.Error)
	} else {
		r.mount.requestRelayed(m.Rule, relayedKey(m), m.Error)
	}
	return true
}

// takeMountCheckPassed records the passed mount check of
// FrameMountCheckPassed f as the hub's.
func (r *relay) takeMountCheckPassed(f protocol.Frame) bool {
	m, ok := decodeRelayed[protocol.MountCheckPassed](r.s, r.c, f)
	if !ok {
		return false
	}
	if m.Attach {
		r.mount.attachRelayed(mountFailureKey{}, "")
	} else {
		r.mount.requestRelayed(m.Rule, mountFailureKey{}, "")
	}
	return true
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

// awaitFirstSession waits, for handleRelay, until a session first serves
// the hub, so that a relay the hub took before then, as it started (a
// request process dialled it as the session's hub started, or as it took
// over the hub of another session and its approval socket), is answered
// as served by that session rather than refused as served by none. The
// wait ends sessionWriteTimeout, the time the answer may take to write,
// before deadline, when the request process stops waiting for the answer
// (protocol.Relay.Deadline), so that the relay is answered, as served by
// no session, while its request process still waits. It reports false
// once the relay's connection ends first, the request process gone or
// the hub stopping, which closes it (see handleSession), or once the
// request process sends anything before the answer: the relay is to end
// unanswered. A session that serves the hub after the first does not
// hold the answer: a relay taken while none serves the hub then is
// answered at once, as served by none.
func (s *Server) awaitFirstSession(ctx context.Context, c *sessionConn, deadline time.Time) bool {
	first := s.approvals.firstServe()
	wait := time.Until(deadline) - sessionWriteTimeout
	if isClosed(first) || wait <= 0 {
		return true
	}
	s.log.Info("relay waits for a session to serve the hub", "pid", c.pid)
	// The request process sends nothing until it is answered, so a read
	// returns only as the connection ends, or as the wait stops it.
	ended := make(chan struct{})
	var stopped bool
	contain.Go(ctx, func() {
		defer close(ended)
		var b [1]byte
		_, err := c.conn.Read(b[:])
		stopped = errors.Is(err, os.ErrDeadlineExceeded)
	})
	bound := time.NewTimer(wait)
	defer bound.Stop()
	select {
	case <-first:
	case <-bound.C:
	case <-ended:
		return false
	}
	_ = c.conn.SetReadDeadline(time.Now())
	<-ended
	_ = c.conn.SetReadDeadline(time.Time{})
	return stopped
}
