package daemon

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"sync"

	"github.com/kravlab/hostrunner/internal/contain"
	"github.com/kravlab/hostrunner/internal/protocol"
	"github.com/kravlab/hostrunner/internal/transport"
)

// WithHub makes the Server the hub of an approval session: it serves its
// approval socket (see WithApprovals) with ServeApprovals, no container's
// socket, and takes on it, besides sessions, the relays of request
// processes (see handleRelay). Its policy and options are those a request
// process of the same runtime directory gets, and, as a daemon's, with
// WithRereadEvery it rereads its rules file by itself.
//
// Its standing approvals are those of standing, the runtime directory's
// standing file, read whenever it shows them and written as it grants
// them; its session approvals it holds in memory, numbered by the file
// too. It numbers its requests after after: the last request number of the
// hub its session took over (protocol.Moved), 0 for none, so that no
// request it numbers has the number of one a request process sends it
// again.
//
// An arm from `hostrunner up` only gets its answer from a hub. A hub
// checks no mounts, WithMountCheck notwithstanding: it keeps the results of
// the mount checks its request processes forward as a daemon keeps those of
// its own.
//
// A take over of its session hands its approval socket, a listener of
// transport.Unix.Listen or one handed over to it
// (transport.ReceiveListener), still listening, to the session taking over.
func WithHub(standing StandingFiles, after uint64) Option {
	return func(s *Server) {
		s.role = newHub(s, after)
		s.standingFiles = &standing
	}
}

// newHub returns the hub role of s, numbering its requests after after,
// with no relays yet and no mount check until setUp.
func newHub(s *Server, after uint64) *hub {
	return &hub{s: s, after: after, moves: &hubMoves{relays: map[*relay]struct{}{}, done: make(chan struct{})}}
}

// hub is the role of a Server that is the hub of an approval session (see
// WithHub): s, numbering its requests after after, with moves, the record
// of the relays it serves, and mount, its mount check, which keeps what
// its request processes forward (see handleRelay), set up by New.
type hub struct {
	s     *Server
	after uint64
	moves *hubMoves
	mount *mountState
}

// setUp gives the hub its mount check, which checks no mounts itself, and
// numbers its requests after h.after.
func (h *hub) setUp() {
	s := h.s
	h.mount = &mountState{log: s.log, approvals: s.approvals, warnings: s.warnings}
	s.mount = h.mount
	if s.approvals != nil {
		s.approvals.lastID = h.after
	}
}

// arm only answers: a hub serves no container, so there is nothing to
// arm. It records no change not allowed, tells its session nothing, does
// not call the arm handler and keeps serving; its answer is marked as a
// hub's (protocol.Armed.Hub), so that up does not take it for a daemon.
func (h *hub) arm(out *frameWriter, _ protocol.Arm) {
	h.s.log.Info("armed by hostrunner up: a hub, nothing to arm")
	_ = out.writeJSON(protocol.FrameArmed, protocol.Armed{Version: protocol.Version, Hub: true})
}

// takeRelay serves the relay c opened with f (see handleRelay).
func (h *hub) takeRelay(ctx context.Context, c *sessionConn, f protocol.Frame) bool {
	h.handleRelay(ctx, c, f)
	return true
}

// isHub reports true.
func (*hub) isHub() bool { return true }

// lockStop takes approvals.takeovers, so that a stop waits for a take over
// in progress, which may move the hub (see Server.stop).
func (h *hub) lockStop() func() {
	h.s.approvals.takeovers.Lock()
	return h.s.approvals.takeovers.Unlock
}

// moved reports whether the hub moved (see moveHub).
func (h *hub) moved() bool { return h.moves.moved() }

// awaitMoved returns once every relay and both sessions are told of the
// move, if the hub moved.
func (h *hub) awaitMoved() {
	if h.moves.moved() {
		<-h.moves.done
	}
}

// joinSession joins nothing: a hub serves its session's approvals itself.
func (*hub) joinSession(context.Context) func() { return func() {} }

// rereadAdded does nothing: a hub rereads the rule as its session adds it
// (see reread).
func (*hub) rereadAdded() {}

// hubMoves is a hub's record of the relays it serves, so that a take over
// of its session tells each of them that the hub moved (see moveHub), and
// a revoke by its session that the approval is revoked (see tellRevoked),
// and whether one did: moving is set once, and done is closed once every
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
// the hub moves, it records none.
func (m *hubMoves) add(r *relay) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.moving {
		return false
	}
	m.relays[r] = struct{}{}
	return true
}

// remove forgets r, a relay that ended.
func (m *hubMoves) remove(r *relay) {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.relays, r)
}

// moved reports whether the hub of m moved.
func (m *hubMoves) moved() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.moving
}

// current returns the relays recorded now.
func (m *hubMoves) current() []*relay {
	m.mu.Lock()
	defer m.mu.Unlock()
	return slices.Collect(maps.Keys(m.relays))
}

// start marks the hub as moving and returns the relays to tell.
func (m *hubMoves) start() []*relay {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.moving = true
	return slices.Collect(maps.Keys(m.relays))
}

// takeOver serves FrameServe of c, taking over with takeOver, for a
// hub, and reports whether it did: a take over of the session serving
// the hub moves the hub (see moveHub), handing c the approval socket, and
// a hub that moved tells c so too, with FrameMoved and its last request
// number but no socket, which it handed over already, so that c takes its
// turn on the approval socket with a hub of its own, finding the socket
// of the session the hub moved to listening there.
//
// A hub that a stop request reached does not move: a take over is served
// as by a stopping daemon, so that c learns the hub ended as the stop
// closes its connection and waits for the next one. Any other Serve is
// served as by a daemon.
//
// The caller holds approvals.takeovers, which a stop takes to set
// stopping (see Server.stop), so that a stop confirmed after this check
// finds the hub moved or not moving, never moving later.
func (h *hub) takeOver(c *sessionConn, takeOver bool) bool {
	if h.moves.moved() {
		_ = c.out.writeJSON(protocol.FrameMoved, protocol.Moved{LastRequest: h.moves.lastRequest})
		return true
	}
	old := h.s.approvals.servingConn()
	if !takeOver || old == nil || old == c || h.s.isStopping() {
		return false
	}
	h.moveHub(c, old)
	return true
}

// moveHub hands the approval socket to c, the session taking over old,
// the session serving the hub: the hub stops accepting on the socket but
// leaves it listening, in place (transport.Detach); each relay is told
// FrameMoved, and sends nothing more, so that its request process opens a
// relay again on the socket, with the requests it waits on, and holds
// old's session approvals no more (see approvals.away); old's session
// approvals end and nothing more reaches old; c is told FrameMoved, with
// the hub's last request number and that the socket follows
// (protocol.Moved), and is then handed the socket (see handOver), so that
// it serves it with a hub of its own that numbers its requests after it;
// and old is told it was taken over (FrameTakenOver) and dropped. The
// connections dialled meanwhile wait in the socket's backlog for c's hub.
// A socket that cannot be handed over is closed, which removes it, and c,
// told FrameMoved without it, listens there anew. Its session gone, the
// hub serves no more: ServeApprovals returns once it has told them (see
// hubMoves.done). The relays are told before old, whose process stops the
// hub as old ends.
func (h *hub) moveHub(c, old *sessionConn) {
	s := h.s
	relays := h.moves.start()
	defer close(h.moves.done)
	detached, err := transport.Detach(s.approvals.listener)
	if err != nil {
		s.log.Warn("approval socket not handed over", "error", err)
		s.approvals.listener.Close()
	}
	for _, r := range relays {
		r.move()
	}
	// Once no relay hears of it: a request forwarded meanwhile went to old,
	// and its request process sends it to the next hub.
	var ended int
	ended, h.moves.lastRequest = s.approvals.drop(old)
	if detached != nil {
		h.handOver(c, detached)
	} else {
		_ = c.out.writeJSON(protocol.FrameMoved, protocol.Moved{LastRequest: h.moves.lastRequest})
	}
	s.log.Info("approval session taken over", "pid", old.pid, "by", c.pid)
	if ended > 0 {
		s.log.Info("session approvals ended", "count", ended, "reason", approvalsEndedTakenOver, "pid", old.pid)
	}
	_ = old.out.write(protocol.Frame{Type: protocol.FrameTakenOver})
	old.conn.Close()
}

// handOver tells c, the session taking over, that the hub moved and that
// the approval socket follows (FrameMoved, protocol.Moved.Listener), then
// hands it detached, the socket, and closes the hub's copy, which leaves
// the socket to c. A socket not handed over, c gone first say, is logged,
// and closing it removes it, as a hub that does not hand it over does, so
// that nothing stale is left: c, should it read the frame, listens there
// anew.
func (h *hub) handOver(c *sessionConn, detached *transport.Detached) {
	s := h.s
	err := c.out.writeJSON(protocol.FrameMoved, protocol.Moved{LastRequest: h.moves.lastRequest, Listener: true})
	if err == nil {
		// c is not serving yet: no other frame comes between the two.
		err = detached.Send(c.conn)
	}
	if err != nil {
		s.log.Warn("approval socket not handed over", "pid", c.pid, "error", err)
	}
	if err := detached.Close(); err != nil {
		s.log.Warn("approval socket not closed", "error", err)
	}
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

// ServeApprovals serves the approval socket of a hub (see WithHub) alone
// until ctx ends: it accepts approval sessions and relays, then closes
// the socket, which removes it, and returns once every connection it
// accepted is finished. With WithRereadEvery it rereads the rules file
// once it changes meanwhile, as Serve does for a daemon (see watchRules),
// so that its session is told of a change not allowed, and of a reread,
// as a daemon's is; that watcher ends before it returns. A take over
// of the hub's session ends it as well, once the hub has moved (see
// moveHub), the socket handed over to the session taking over, which its
// close then leaves in place, and so does a stop request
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
	// The connections close once they are told of the move.
	s.role.awaitMoved()
	s.approvals.listener.Close()
	cancel()
	wg.Wait()
	if err != nil {
		return fmt.Errorf("serve the approval socket: %w", err)
	}
	return nil
}

// tellRevoked tells each relay the hub serves that its session revoked
// approval n, standing or session (FrameHeldRevoked), so that its request
// process, which may hold n since its relay opened (protocol.Held), lets
// nothing through by it any more. A relay told already that the hub moved
// is told nothing (see send), nor is one that ended; one that does not
// take the frame ends (see send).
func (h *hub) tellRevoked(n uint64) {
	for _, r := range h.moves.current() {
		r.send(protocol.FrameHeldRevoked, protocol.HeldRevoked{N: n})
	}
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
		list[i] = ha.wire()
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
