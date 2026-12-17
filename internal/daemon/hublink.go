package daemon

import (
	"cmp"
	"context"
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
		s.role = requestProcessRole{daemonRole: daemonRole{s}, socket: socket}
		s.standingFiles = &standing
		s.approvals = &approvals{
			waiting: map[uint64]*approvalRequest{},
			telling: map[uint64]protocol.EndReason{},
			going:   map[uint64]*approvedRun{},
		}
	}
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

// relayed makes c, a request process's connection to a hub, the session
// that serves the daemon, and held, the approvals the hub holds (see
// heldList), the approvals the daemon holds, by the hub's numbers, which
// a revoke the hub tells of names (see heldRevoked): a session approval
// among them belongs to c, the session that serves it.
func (a *approvals) relayed(c *sessionConn, held []protocol.HeldApproval) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.serving = c
	for _, h := range held {
		ha := heldOf(h)
		if h.Session {
			ha.by = c
		}
		a.held = append(a.held, ha)
		a.lastHeld = max(a.lastHeld, h.N)
	}
}

// heldRevoked ends approval n, which a hub told the request process its
// session revoked (protocol.HeldRevoked), so that no request decided from
// now on is let through by it; it matches the approvals held by the number
// the hub gave them (see relayed and rejoined, which keep it). It returns
// the kind of the approval ended, and whether one was: the hub tells
// every relay of a revoke, also one that never held n.
func (a *approvals) heldRevoked(n uint64) (protocol.Scope, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	i := slices.IndexFunc(a.held, func(ha heldApproval) bool { return ha.N == n })
	if i < 0 {
		return "", false
	}
	kind := a.held[i].kind()
	a.held = slices.Delete(a.held, i, i+1)
	return kind, true
}

// away makes c, a request process's connection to a hub that moved, serve
// the Server no more: until the next hub serves it (see rejoined), no
// session does, and the requests waiting for c's answer wait for that
// hub's. The session approvals held through c, those of the session taken
// over, end, as they ended at the hub (see moveHub), so that none lets a
// command through meanwhile; the standing approvals stay until the next
// hub's replace them.
func (a *approvals) away(c *sessionConn) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.serving == c {
		a.serving = nil
	}
	a.endSessionApprovals(c)
}

// rejoined makes c, a request process's connection to the hub that old's
// hub moved to, the session that serves the daemon, and held, the
// approvals c's hub holds, the approvals the daemon holds, in place of
// old's, by that hub's numbers (see heldRevoked): a session approval
// among them belongs to c. It announces on c's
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
		ha := heldOf(h)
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
// are the ones reading the hubs (see read) and pumping the feeds. socket
// is the session socket the hubs listen on.
type hubLink struct {
	s          *Server
	socket     string
	ctx        context.Context
	redial     context.Context
	mu         sync.Mutex
	c          *sessionConn
	feed       *runFeed
	left       bool
	goroutines sync.WaitGroup
}

// joinSession dials the hub on socket, the Server's session socket (see
// WithSessionSocket), under ctx, the daemon's context, and relays the
// Server's approvals through it: the hub's connection becomes the session
// that serves the Server, which asked for runs, and goroutines read the
// hub's answers (see readHub) and write the frames of the request's
// approved run (see runFeed). The hub is told the result of the
// attach-time mount check, made before (see mountState.relayAttach), and
// then that of each per-request check (see mountState.record), if it takes
// them. A hub that moves, its session taken over, is followed to the next
// one (see rejoin), which is told the result of the attach-time check as
// well.
//
// It returns what ends that once the request is done: it stops following,
// lets the run feed write what it holds, within stopReportTimeout, closes
// the connection and waits for the goroutines.
//
// With nothing listening on the socket, or a hub that does not take the
// relay, which is logged, the Server carries on with no session, holding
// the standing approvals of its standing file (see holdStanding).
func (s *Server) joinSession(ctx context.Context, socket string) (leave func()) {
	conn, held, err := s.dialHub(ctx, socket)
	if err != nil {
		if !transport.NothingListens(err) {
			s.log.Warn("approval session not reached", "socket", socket, "error", err)
		}
		s.holdStanding()
		return func() {}
	}
	redial, endRedial := context.WithCancel(ctx)
	l := &hubLink{s: s, socket: socket, ctx: ctx, redial: redial}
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

// dialHub dials the hub on socket, the Server's session socket, and opens
// a relay on the connection (see openRelay), both under ctx, so that
// either ends as ctx does; on an error it has closed the connection.
func (s *Server) dialHub(ctx context.Context, socket string) (net.Conn, protocol.Held, error) {
	conn, err := transport.Unix{Path: socket}.Dial(ctx)
	if err != nil {
		return nil, protocol.Held{}, err
	}
	held, err := openRelay(ctx, conn, s.requestTimeout)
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
	c := &sessionConn{
		conn:           conn,
		out:            &frameWriter{conn: conn, timeout: sessionWriteTimeout},
		pid:            pid,
		relay:          true,
		hubServed:      held.Served,
		hubMountChecks: held.MountChecks,
	}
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
		conn, held, err := l.s.dialHub(l.redial, l.socket)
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
// timeout, which it tells the hub (protocol.Relay.Deadline), and returns
// the hub's answer: the approvals it holds, and whether a session serves
// it. It stops waiting as ctx ends, a hub holding its answer (see
// awaitFirstSession) notwithstanding, and returns ctx's error then; the
// caller closes conn on an error.
func openRelay(ctx context.Context, conn net.Conn, timeout time.Duration) (protocol.Held, error) {
	deadline := time.Now().Add(timeout)
	_ = conn.SetDeadline(deadline)
	// The deadline is moved to now as ctx ends, which ends the write or
	// read under way; it is cleared only once that is done, so that a
	// relay opened leaves with no deadline.
	cancelled := make(chan struct{})
	stop := context.AfterFunc(ctx, func() {
		defer close(cancelled)
		_ = conn.SetDeadline(time.Now())
	})
	defer func() {
		if !stop() {
			<-cancelled
		}
		_ = conn.SetDeadline(time.Time{})
	}()
	relay := protocol.Relay{Version: protocol.ApprovalVersion, Deadline: deadline}
	if err := protocol.WriteJSON(conn, protocol.FrameRelay, relay); err != nil {
		return protocol.Held{}, relayEnded(ctx, err)
	}
	f, err := protocol.ReadFrame(conn)
	if err != nil {
		return protocol.Held{}, fmt.Errorf("the hub did not answer: %w", relayEnded(ctx, err))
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

// relayEnded returns why openRelay's write or read failed with err: ctx's
// cause once ctx ended, which moved the connection's deadline to end it,
// err otherwise.
func relayEnded(ctx context.Context, err error) error {
	if ctx.Err() != nil {
		return context.Cause(ctx)
	}
	return err
}

// readHub reads the frames of the hub on c, the session that serves the
// Server, until the connection ends: an answer goes to its request, as a
// session's does; FrameEnqueued acknowledges its request (see
// awaitEnqueued); FrameUnanswered ends its request as the hub ended it
// (see relayOutcome); FrameMoved says the hub moved, which readHub reports
// (moved), c no longer serving the Server and the requests waiting for its
// answer waiting for the next hub's (see approvals.away);
// FrameHeldRevoked says the hub's session revoked an approval, which the
// Server then holds no more (see approvals.heldRevoked). Any other frame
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
		case protocol.FrameHeldRevoked:
			var hr protocol.HeldRevoked
			if err := protocol.DecodeJSON(f, &hr); err != nil {
				s.hubRefused(c, err)
				return
			}
			if kind, ok := s.approvals.heldRevoked(hr.N); ok {
				s.log.Info(string(kind)+" approval revoked by the hub", "approval", hr.N, "pid", c.pid)
			}
		default:
			s.hubRefused(c, fmt.Errorf("frame type %d does not belong on a relay", f.Type))
			return
		}
	}
}

// tellGrant has the hub on c, a request process's connection to it, grant
// g (see grantRelayed), and returns the error of writing the frame, nil
// once it is written. As in enqueue, a hub that does not take the frame is
// gone: the connection is closed. The caller decides what becomes of a grant
// the hub did not take (see the grant of Server.ask).
func (c *sessionConn) tellGrant(g protocol.Grant) error {
	err := c.out.writeJSON(protocol.FrameGrant, g)
	if err != nil {
		c.conn.Close()
	}
	return err
}

// hubRefused logs err, a frame of the hub on c that breaks the relay, and
// closes the connection.
func (s *Server) hubRefused(c *sessionConn, err error) {
	s.log.Warn("approval session relay failed", "pid", c.pid, "error", err)
	c.conn.Close()
}
