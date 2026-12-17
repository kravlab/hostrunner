package daemon

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"runtime/debug"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/kravlab/hostrunner/internal/contain"
	"github.com/kravlab/hostrunner/internal/protocol"
	"github.com/kravlab/hostrunner/internal/rules"
	"github.com/kravlab/hostrunner/internal/transport"
)

// defaultAskTimeout is how long an approval request waits for an answer
// when the client sets no limit, unless WithAskTimeout says.
const defaultAskTimeout = 10 * time.Minute

// maxAskTimeout is the longest limit a client may set on the wait.
const maxAskTimeout = time.Hour

// sessionWriteTimeout bounds a write to an approval session. A session
// that does not take a frame within it (suspended, its terminal stopped)
// is taken for gone, so it holds up neither requests nor other sessions.
const sessionWriteTimeout = 2 * time.Second

// Messages a refused approval request ends with; the client prints each
// after "hostrun: ".
const (
	refusedMessage    = "refused on the host"
	noSessionMessage  = "not approved: no approval session serves this devcontainer"
	unansweredMessage = "not approved: nobody answered on the host"
	tooLargeMessage   = "not approved: the request is too large to show"
	stoppingMessage   = "not approved: the hostrunner daemon is stopping"
)

// Errors for the log, beside the messages above.
var (
	errRefused     = errors.New("refused by the human")
	errNoSession   = errors.New("no approval session serves the daemon")
	errUnanswered  = errors.New("nobody answered the approval request")
	errTooLarge    = errors.New("the approval request exceeds a frame")
	errSessionLeft = errors.New("the approval session left")
	errStopping    = errors.New("the daemon stops")
)

// WithApprovals makes the Server take approval sessions on l, its approval
// socket, and report rulesFile, the rules file it loaded, in its hello.
// Serve accepts on l alongside the container's socket and closes l when it
// stops. Without it, nothing is approved.
func WithApprovals(l net.Listener, rulesFile string) Option {
	return func(s *Server) {
		s.approvals = &approvals{listener: l, rulesFile: rulesFile, waiting: map[uint64]*approvalRequest{}, telling: map[uint64]protocol.EndReason{}, going: map[uint64]*approvedRun{}}
	}
}

// approvals is the daemon's side of its approval sessions: the session that
// serves it, if any, and the approval requests waiting for its answer.
type approvals struct {
	listener  net.Listener
	rulesFile string

	// takeovers makes take-overs one at a time: the last wins.
	takeovers sync.Mutex

	mu      sync.Mutex
	serving *sessionConn // nil while no session serves the daemon
	lastID  uint64
	waiting map[uint64]*approvalRequest
	// telling holds the requests that ended while the session is told so.
	telling map[uint64]protocol.EndReason
	// held holds the standing and session approvals, oldest first, under
	// one numbering: standing approvals live as long as the daemon, with a
	// session or without; session approvals as long as the session that
	// granted them serves the daemon.
	held     []heldApproval
	lastHeld uint64
	// standing, when set, is the file the standing approvals live in,
	// beyond the Server (see StandingFiles): grant writes them there, and
	// a hub reads them from it whenever it shows them (see heldNow), held
	// then holding its session approvals alone.
	standing *StandingFiles
	// going holds the approved runs that have not ended, by number, as
	// they started (see startRun), for a session that starts serving the
	// daemon (see serve); noRuns, while one goes, is closed once none
	// does.
	going   map[uint64]*approvedRun
	lastRun uint64
	noRuns  chan struct{}

	// firstServed is closed once a session first serves the daemon (see
	// serve); made as it is first needed (see firstServeLocked).
	firstServed chan struct{}
}

// heldApproval is a standing approval, or a session approval granted
// by the session by, and the path failures it passes as given: those the
// human saw when granting it.
type heldApproval struct {
	protocol.Standing
	passes pathPasses
	by     *sessionConn // nil for a standing approval
}

// heldOf returns h, an approval as a hub tells of it and as the standing
// file keeps it (protocol.HeldApproval), as the daemon holds one: it
// passes as given the path failures h lists (see passesOf) and belongs to
// no session; the caller sets by for a session approval. wire reverses it.
func heldOf(h protocol.HeldApproval) heldApproval {
	return heldApproval{Standing: h.Standing, passes: passesOf(h.Passes)}
}

// wire returns ha as a hub tells of it and as the standing file keeps it
// (protocol.HeldApproval), its path passes by argv index (see
// pathPasses.list), without the session that granted it; heldOf reverses
// it.
func (ha heldApproval) wire() protocol.HeldApproval {
	return protocol.HeldApproval{Standing: ha.Standing, Passes: ha.passes.list()}
}

// kind returns ScopeSession for a session approval, ScopeStanding for a
// standing one.
func (ha heldApproval) kind() protocol.Scope {
	if ha.Session {
		return protocol.ScopeSession
	}
	return protocol.ScopeStanding
}

// Reasons session approvals end before the daemon does; the daemon log
// gives them.
const (
	approvalsEndedLeft      = "session left" // their session left or was dropped
	approvalsEndedTakenOver = "taken over"   // their session was taken over
)

// sessionConn is a connected approval session: its connection, where its
// frames go (each write bounded by sessionWriteTimeout), and its pid,
// which names it in the log.
type sessionConn struct {
	conn            net.Conn
	out             *frameWriter
	pid             int
	notices         atomic.Bool             // it reads FrameRulesReread (protocol.Serve.Notices)
	readsMountCheck atomic.Bool             // it reads FrameMountCheckFailed (protocol.Serve.MountCheck)
	readsNotAllowed atomic.Bool             // it reads FrameRulesNotAllowed (protocol.Serve.RulesNotAllowed)
	readsWarnings   atomic.Bool             // it reads FrameDaemonWarning (protocol.Serve.Warnings)
	runs            atomic.Pointer[runFeed] // where its run frames go, once it asked for them (protocol.Serve.Runs)
	// relay is set for a request process's connection to a hub (see
	// joinSession), which acknowledges each request it is sent (see
	// awaitEnqueued); it is set before the connection serves.
	relay bool
	// hubServed, for a relay, is whether a session served the hub as the
	// relay was taken (protocol.Held.Served; see served).
	hubServed bool
	// hubMountChecks, for a relay, is whether the hub takes the results of
	// the request process's mount checks (protocol.Held.MountChecks; see
	// tellHub).
	hubMountChecks bool
	// helloMountFailures is the count of failed mount checks
	// (mountSnapshot.failures) as its DaemonInfo was sent: a failure that
	// count names is the one DaemonInfo carried
	// (protocol.DaemonInfo.MountCheckFailed), which serveSession does not
	// send it again; only its handleSession uses it.
	helloMountFailures uint64
	// told are the warnings it was told of: those its DaemonInfo carried
	// (protocol.DaemonInfo.Warnings), those serveSession sent as it started
	// serving and those Warned sent it. None of them is told again (see
	// Warning.sameAs). It is guarded by Server.warnMu; see noteTold and
	// wasTold.
	told []Warning
}

// noteTold records that c was told of w. The caller holds Server.warnMu.
func (c *sessionConn) noteTold(w Warning) {
	c.told = append(c.told, w)
}

// wasTold reports whether c was told of w, or of a warning of the same arm
// and kind. The caller holds Server.warnMu.
func (c *sessionConn) wasTold(w Warning) bool {
	return slices.ContainsFunc(c.told, w.sameAs)
}

// approvalRequest is a request waiting for its outcome, which arrives once
// on done: the answer of session, the session it waits for (one that
// takes the daemon over gets it), or why it ended unanswered. Whatever
// ends it first is its outcome; the rest find it no longer waiting.
type approvalRequest struct {
	session  *sessionConn
	done     chan outcome
	msg      protocol.ApprovalRequest // as sent, for a session that takes over
	deadline time.Time                // when its limit runs out
	// logID is the number the daemon log names it by: its id, or for a
	// request sent to a hub, the hub's id for it, the number the human
	// sees; set by enqueue.
	logID uint64
	// acked, for a request sent to a hub, takes the hub's id for it once
	// the hub showed it (see enqueued); nil otherwise.
	acked chan uint64
	// hubID, for a request sent to a hub, is the hub's id for it once the
	// hub showed it, which it is sent to the next hub with, should the hub
	// move (see rejoined); 0 before. Guarded by approvals.mu.
	hubID uint64
}

// outcome is how an approval request ended: the human's answer, given in
// the session by, or, when ended is set, why it got none, and, when the
// reason does not say it (endedMountCheck, endedNoSession, endedTooLarge),
// what its client is refused with.
type outcome struct {
	answer  protocol.Answer
	by      *sessionConn
	ended   endReason
	refused *refusal
}

// refusal is what the client of a request that ended unanswered with o is
// told: the refusal o carries, else the one its reason implies, or nil
// when the client went away.
func (o outcome) refusal() *refusal {
	if o.refused != nil {
		return o.refused
	}
	return o.ended.refusal()
}

// endReason is why an approval request ended unanswered.
type endReason string

// Reasons an approval request ends unanswered; the daemon log gives them.
const (
	endedWithdrawn             = endReason(protocol.WithdrawnByClient)   // the client went away
	endedExpired               = endReason(protocol.WithdrawnExpired)    // its limit ran out
	endedSessionLeft endReason = "session left"                          // its session left
	endedStopping    endReason = "daemon stopping"                       // the daemon stops or steps aside
	endedDraining              = endReason(protocol.WithdrawnStopping)   // the daemon drains
	endedMountCheck            = endReason(protocol.WithdrawnMountCheck) // the mount check failed (see MountChecked)
	endedNoSession   endReason = "no session"                            // its hub has no session (see relayOutcome)
	endedTooLarge    endReason = "too large"                             // its hub could not show it (see relayOutcome)
)

// withdrawn returns the reason the session is told of the end with
// (FrameWithdrawn), and whether it is told: it still shows the request,
// while a session that left or a stopping daemon takes it along. A
// draining daemon keeps the session connected until it stops, so the
// session is told; so is the session of a request the mount check ended.
func (r endReason) withdrawn() (protocol.EndReason, bool) {
	switch r {
	case endedWithdrawn, endedExpired, endedDraining, endedMountCheck:
		return protocol.EndReason(r), true
	}
	return "", false
}

// refusal is what the client of a request that ended for r is told, or nil
// when it went away or the outcome carries it (endedMountCheck,
// endedNoSession, endedTooLarge).
func (r endReason) refusal() *refusal {
	switch r {
	case endedExpired:
		return &refusal{protocol.ExitRejected, unansweredMessage, errUnanswered}
	case endedSessionLeft:
		return &refusal{protocol.ExitRejected, refusedMessage, errSessionLeft}
	case endedStopping, endedDraining:
		return &refusal{protocol.ExitRejected, stoppingMessage, errStopping}
	}
	return nil
}

// enqueue registers msg as a new approval request and sends it to the
// serving session. It returns the request's id and the request, whose
// outcome arrives on its done channel, or errNoSession when no session
// serves the daemon or the session does not take the request (it is then
// taken for gone and its connection closed), or errTooLarge when the
// request exceeds a frame. The write happens outside the lock, so a slow
// session holds up only the request it is sent. A request sent to a hub
// returns once the hub acknowledged it, or with errUnanswered when its
// limit ran out first (see awaitEnqueued). The request's deadline is
// msg.TimeoutMs from its registration, so the caller counts its limit to
// the request's deadline, not from this return. A hub keeps
// the id msg.HubID gives, a request process's request numbered by the hub
// it moved from, and numbers any other msg anew.
func (a *approvals) enqueue(msg protocol.ApprovalRequest) (uint64, *approvalRequest, error) {
	a.mu.Lock()
	c := a.serving
	if c == nil {
		a.mu.Unlock()
		return 0, nil, errNoSession
	}
	if msg.HubID != 0 {
		msg.ID, msg.HubID = msg.HubID, 0
	} else {
		a.lastID++
		msg.ID = a.lastID
	}
	r := &approvalRequest{
		session:  c,
		done:     make(chan outcome, 1),
		msg:      msg,
		deadline: time.Now().Add(time.Duration(msg.TimeoutMs) * time.Millisecond),
		logID:    msg.ID,
	}
	if c.relay {
		r.acked = make(chan uint64, 1)
	}
	a.waiting[msg.ID] = r
	a.mu.Unlock()
	if err := c.out.writeJSON(protocol.FrameApprovalRequest, msg); err != nil {
		a.mu.Lock()
		// A take-over may have passed the request on as c went: it waits
		// for the session that took over.
		moved := r.session != c
		if !moved {
			delete(a.waiting, msg.ID)
		}
		a.mu.Unlock()
		if moved {
			return msg.ID, r, nil
		}
		if errors.Is(err, protocol.ErrPayloadTooLarge) {
			return 0, nil, errTooLarge
		}
		// Its handleSession then sees the connection end, and leaves.
		c.conn.Close()
		return 0, nil, errNoSession
	}
	if c.relay {
		return a.awaitEnqueued(msg.ID, r)
	}
	return msg.ID, r, nil
}

// awaitEnqueued waits until the hub that request id, r, was sent to
// acknowledges it, so that its client is told it waits (see Server.ask)
// once the human sees it, or, with errUnanswered, before its refusal: it
// returns id and r once the hub showed it, r's log id then the hub's (see
// enqueued), and otherwise the error a daemon refuses the request with at
// once: errTooLarge when the hub could not show it; errUnanswered when the
// request's limit ran out first while the hub it was sent to still serves
// the daemon, which ends it as expired, as a limit that runs out in the
// hub does, the hub told so (see end); and
// errNoSession when no session serves the hub, the relay ended first, or
// the limit ran out while its hub moved and no next one took it (see
// rejoined). A request that ended once the hub showed it, its answer or
// end having come with the acknowledgement before this looked for either,
// is returned as shown, its outcome left on its done channel for the
// caller, as if it had ended after this returned: which of the two ready
// channels select takes says nothing of the order they came in.
func (a *approvals) awaitEnqueued(id uint64, r *approvalRequest) (uint64, *approvalRequest, error) {
	timer := time.NewTimer(time.Until(r.deadline))
	defer timer.Stop()
	var o outcome
	select {
	case r.logID = <-r.acked:
		return id, r, nil
	case o = <-r.done:
		// The acknowledgement, sent before the outcome when it came first
		// (see enqueued), is waiting then.
		select {
		case r.logID = <-r.acked:
			// Nothing else sends on r.done: the request left a.waiting as
			// it ended.
			r.done <- o
			return id, r, nil
		default:
		}
	case <-timer.C:
		a.mu.Lock()
		away := a.serving != r.session
		if away {
			delete(a.waiting, id)
		}
		a.mu.Unlock()
		if away {
			return 0, nil, errNoSession
		}
		o = a.end(id, r, endedExpired)
	}
	switch o.ended {
	case endedTooLarge:
		return 0, nil, errTooLarge
	case endedExpired:
		return 0, nil, errUnanswered
	}
	return 0, nil, errNoSession
}

// enqueued delivers e, the acknowledgement of the hub on c, to the request
// it names, while it waits for c's answer (see awaitEnqueued), and records
// the hub's id for it.
func (a *approvals) enqueued(c *sessionConn, e protocol.Enqueued) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if r, ok := a.waiting[e.ID]; ok && r.session == c && r.acked != nil {
		r.hubID = e.HubID
		select {
		case r.acked <- e.HubID:
		default:
		}
	}
}

// end ends request id, r, unanswered for reason, unless something else
// ended it first, and returns its outcome. A session still serving is told
// when the reason says so. Until it is told, an answer it sends for the
// request learns the reason from answer, so the session reports the end
// whichever frame reaches it first.
func (a *approvals) end(id uint64, r *approvalRequest, reason endReason) outcome {
	return a.endWith(id, r, outcome{ended: reason})
}

// endWith is end for o, an outcome that carries why the request ended
// (o.ended) and, when that reason does not say it, its client's refusal.
func (a *approvals) endWith(id uint64, r *approvalRequest, o outcome) outcome {
	a.mu.Lock()
	_, waiting := a.waiting[id]
	if waiting {
		delete(a.waiting, id)
		r.done <- o
	}
	// A take-over may move the request to another session: the one told is
	// the one it has under the lock.
	session := r.session
	told, tell := o.ended.withdrawn()
	tell = tell && waiting && a.serving == session
	if tell {
		a.telling[id] = told
	}
	a.mu.Unlock()
	if tell {
		a.tellWithdrawn(session, told, []uint64{id}, nil)
	}
	return <-r.done
}

// tellWithdrawn tells session c that requests ids ended for told, which
// the caller marked in a.telling under a.mu: first the frames before
// sends, if any, then FrameWithdrawn for each of ids in their order, with
// no other frame between them. It writes outside a.mu, then unmarks the
// ids. As in enqueue, a session that does not take the frames is gone: its
// connection is closed.
func (a *approvals) tellWithdrawn(c *sessionConn, told protocol.EndReason, ids []uint64, before func(send func(protocol.FrameType, any) error) error) {
	err := c.out.batch(func(send func(protocol.FrameType, any) error) error {
		if before != nil {
			if err := before(send); err != nil {
				return err
			}
		}
		for _, id := range ids {
			if err := send(protocol.FrameWithdrawn, protocol.Withdrawn{ID: id, Reason: told}); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		c.conn.Close()
	}
	a.mu.Lock()
	for _, id := range ids {
		delete(a.telling, id)
	}
	a.mu.Unlock()
}

// answer delivers ans from session c to its request and returns why it was
// not taken, or "", and, for a request that ended unanswered while the
// session is being told so, the reason (see end).
func (a *approvals) answer(c *sessionConn, ans protocol.Answer) (string, protocol.EndReason) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if why := a.checkServing(c); why != "" {
		return why, ""
	}
	if ans.Scope != "" && !ans.Scope.Valid() {
		return fmt.Sprintf("unknown scope %q", ans.Scope), ""
	}
	r, ok := a.waiting[ans.ID]
	if !ok {
		return fmt.Sprintf("request %d is not waiting any more", ans.ID), a.telling[ans.ID]
	}
	delete(a.waiting, ans.ID)
	r.done <- outcome{answer: ans, by: c}
	return "", ""
}

// handover is what a session that starts serving the daemon gets: when
// it asked for runs, the approved runs going, as they started, marked as
// started earlier (see approvedRun.announced), in the order of their
// numbers; and, from the session it takes the daemon over from, old, the
// requests waiting for old's answer, now waiting for the new session's,
// and how many session approvals old granted, which ended with it.
type handover struct {
	earlier []protocol.RunStarted
	old     *sessionConn
	moved   []*approvalRequest
	ended   int
}

// serve makes c the session that serves the daemon, taking it over from
// the session serving it with takeOver, and returns why not, or "", and
// the handover to c: the caller announces the runs going to c, sends it
// the requests moved to it and tells the session it replaced (see
// serveSession). The runs going are taken as c starts serving, under the
// same lock, when c asked for runs (its feed is set before it asks to
// serve): their frames go to c from then on (see startRun and
// approvedRun.end), none before; a chunk of output counts as of when the
// container began taking it (see runTee.Write). A session already serving
// starts nothing, and gets an empty handover. The first session to serve
// the daemon releases the relays a hub holds until then (see firstServe).
func (a *approvals) serve(c *sessionConn, takeOver bool) (string, handover) {
	a.mu.Lock()
	defer a.mu.Unlock()
	old := a.serving
	if old == c {
		return "", handover{}
	}
	if old != nil && !takeOver {
		return protocol.ServedRefusal, handover{}
	}
	a.serving = c
	if first := a.firstServeLocked(); old == nil && !isClosed(first) {
		close(first)
	}
	h := handover{old: old, ended: a.endSessionApprovals(old)}
	if c.runs.Load() != nil {
		for _, r := range a.going {
			h.earlier = append(h.earlier, r.announced())
		}
		slices.SortFunc(h.earlier, func(x, y protocol.RunStarted) int { return cmp.Compare(x.Run, y.Run) })
	}
	for _, r := range a.waiting {
		if r.session == old {
			r.session = c
			h.moved = append(h.moved, r)
		}
	}
	slices.SortFunc(h.moved, func(x, y *approvalRequest) int { return cmp.Compare(x.msg.ID, y.msg.ID) })
	return "", h
}

// leave drops c, if it served the daemon, and reports whether it did and
// how many session approvals it granted end with it. Every request still
// waiting for c's answer ends unanswered for reason (endedSessionLeft, or
// endedStopping when c leaves because the daemon stops): nobody else
// would see it.
func (a *approvals) leave(c *sessionConn, reason endReason) (left bool, ended int) {
	a.mu.Lock()
	defer a.mu.Unlock()
	for id, r := range a.waiting {
		if r.session == c {
			delete(a.waiting, id)
			r.done <- outcome{ended: reason}
		}
	}
	if a.serving != c {
		return false, 0
	}
	a.serving = nil
	return true, a.endSessionApprovals(c)
}

// endSessionApprovals ends the session approvals session c granted, if
// any, and returns how many. The caller holds a.mu.
func (a *approvals) endSessionApprovals(c *sessionConn) int {
	if c == nil {
		return 0
	}
	n := len(a.held)
	a.held = slices.DeleteFunc(a.held, func(ha heldApproval) bool { return ha.by == c })
	return n - len(a.held)
}

// servingConn returns the session that serves the daemon, or nil: for a
// request process, its connection to the hub, if any (see joinSession).
func (a *approvals) servingConn() *sessionConn {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.serving
}

// firstServe returns a channel closed once a session first serves the
// daemon (see serve), and stays closed whether or not one serves it
// later.
func (a *approvals) firstServe() <-chan struct{} {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.firstServeLocked()
}

// firstServeLocked returns firstServed, made if it is not yet. The caller
// holds a.mu.
func (a *approvals) firstServeLocked() chan struct{} {
	if a.firstServed == nil {
		a.firstServed = make(chan struct{})
	}
	return a.firstServed
}

// isClosed reports whether ch is closed; nothing is ever sent on it.
func isClosed(ch <-chan struct{}) bool {
	select {
	case <-ch:
		return true
	default:
		return false
	}
}

// served reports whether a session serves the daemon; for a request
// process relayed to a hub, whether a session served the hub as the relay
// was taken.
func (a *approvals) served() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.serving != nil && (!a.serving.relay || a.serving.hubServed)
}

// notice tells the session serving the daemon, if it reads notices, that
// the daemon reread its rules file by itself (n).
func (a *approvals) notice(n protocol.RulesReread) {
	a.tell(func(c *sessionConn) bool { return c.notices.Load() }, protocol.FrameRulesReread, n)
}

// noticeNotAllowed tells the session serving the daemon, if it reads the
// frame (protocol.Serve.RulesNotAllowed), that the rules or the daemon
// settings changed to ones not allowed, which the daemon keeps the old
// ones against (n). A Server without approvals tells nobody.
func (a *approvals) noticeNotAllowed(n protocol.RulesNotAllowed) {
	if a == nil {
		return
	}
	a.tell(func(c *sessionConn) bool { return c.readsNotAllowed.Load() }, protocol.FrameRulesNotAllowed, n)
}

// tell sends the session serving the daemon, if reads says it reads
// frames of type t, a frame of that type carrying v. A session that does
// not take the frame is gone, as in enqueue.
func (a *approvals) tell(reads func(c *sessionConn) bool, t protocol.FrameType, v any) {
	a.mu.Lock()
	c := a.serving
	a.mu.Unlock()
	if c == nil || !reads(c) {
		return
	}
	if err := c.out.writeJSON(t, v); err != nil {
		c.conn.Close()
	}
}

// counts returns how many standing and session approvals the daemon
// holds; they all end with it. With a standing file the standing approvals
// are the file's (see heldNow); one it cannot read is returned as err,
// with the session approvals counted alone.
func (a *approvals) counts() (standing, session int, err error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	held, err := a.heldNow()
	if err != nil {
		held = a.held
	}
	for _, ha := range held {
		if ha.kind() == protocol.ScopeSession {
			session++
		} else {
			standing++
		}
	}
	return standing, session, err
}

// grant grants a standing approval for req's argv from its container
// directory, or, with by, a session approval of session by, guarded or
// not, passing as given the path failures passes does, and returns its
// number. One the daemon holds for the same argv and directory already
// takes the new approval's kind and terms and keeps its number, so one
// revoke ends it. A session approval of a session that no longer serves
// the daemon (it left while the approved command was checked) is not
// granted: ok is false. With a standing file the numbers and standing
// approvals are the file's (see grantInFile), and an error writing it is
// returned, nothing granted.
func (a *approvals) grant(
	req protocol.Request,
	guarded bool,
	passes pathPasses,
	by *sessionConn,
) (n uint64, ok bool, err error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if by != nil && a.serving != by {
		return 0, false, nil
	}
	if a.standing != nil {
		n, err := a.grantInFile(req, guarded, passes, by)
		return n, err == nil, err
	}
	if i := a.heldIndex(req); i >= 0 {
		a.held[i].Guarded = guarded
		a.held[i].Session = by != nil
		a.held[i].passes = passes
		a.held[i].by = by
		return a.held[i].N, true, nil
	}
	a.lastHeld++
	a.held = append(a.held, heldApproval{
		Standing: protocol.Standing{N: a.lastHeld, Argv: slices.Clone(req.Argv), Cwd: req.Cwd, Guarded: guarded, Session: by != nil},
		passes:   passes,
		by:       by,
	})
	return a.lastHeld, true, nil
}

// heldIndex returns the index in a.held of the approval
// for req, its argv byte for byte from the same container directory, or
// -1. The caller holds a.mu.
func (a *approvals) heldIndex(req protocol.Request) int {
	return slices.IndexFunc(a.held, func(ha heldApproval) bool {
		return approves(ha.Standing, req)
	})
}

// approves reports whether the standing or session approval st is one for
// req: its argv byte for byte from the same container directory, the one
// key approvals are matched by, held in memory or in the standing file.
func approves(st protocol.Standing, req protocol.Request) bool {
	return st.Cwd == req.Cwd && slices.Equal(st.Argv, req.Argv)
}

// notServing is why a session that does not serve the daemon is not
// heard.
const notServing = "this session does not serve the daemon"

// checkServing returns notServing unless c serves the daemon, or "". The
// caller holds a.mu.
func (a *approvals) checkServing(c *sessionConn) string {
	if a.serving != c {
		return notServing
	}
	return ""
}

// heard is checkServing for a caller that does not hold a.mu.
func (a *approvals) heard(c *sessionConn) string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.checkServing(c)
}

// approvalFor returns the standing or session approval that lets req
// through, its argv byte for byte from the same container directory, or
// nil. A Server without approvals has none.
func (a *approvals) approvalFor(req protocol.Request) *heldApproval {
	if a == nil {
		return nil
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	i := a.heldIndex(req)
	if i < 0 {
		return nil
	}
	ha := a.held[i]
	return &ha
}

// list returns the standing and session approvals for session c, or why c
// may not see them: also that the standing file cannot be read (see
// heldNow).
func (a *approvals) list(c *sessionConn) ([]protocol.Standing, string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if why := a.checkServing(c); why != "" {
		return nil, why
	}
	held, err := a.heldNow()
	if err != nil {
		return nil, err.Error()
	}
	list := make([]protocol.Standing, len(held))
	for i, ha := range held {
		list[i] = ha.Standing
	}
	return list, ""
}

// revoke revokes standing or session approval n for session c and returns
// why not, or "", and its kind: with a standing file, a standing approval
// is revoked from the file (see revokeInFile). A command it let through
// keeps running. A hub's caller then tells its relays (see
// hub.tellRevoked), whose request processes hold n no more.
func (a *approvals) revoke(c *sessionConn, n uint64) (why string, kind protocol.Scope) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if why := a.checkServing(c); why != "" {
		return why, ""
	}
	i := slices.IndexFunc(a.held, func(ha heldApproval) bool { return ha.N == n })
	if i < 0 && a.standing != nil {
		switch found, err := a.revokeInFile(n); {
		case err != nil:
			return err.Error(), ""
		case found:
			return "", protocol.ScopeStanding
		}
	}
	if i < 0 {
		return fmt.Sprintf("no approval %d", n), ""
	}
	kind = a.held[i].kind()
	a.held = slices.Delete(a.held, i, i+1)
	return "", kind
}

// serveApprovals accepts approval sessions on the approval socket until it
// is closed, handling each in wg. It returns an accept error it cannot
// retry, which ends approvals, not the daemon, and nil once ctx ended, a
// stop request closed the socket, draining or not (see Server.stop), or
// the hub moved (see moveHub).
func (s *Server) serveApprovals(ctx context.Context, wg *sync.WaitGroup) error {
	for {
		conn, err := s.approvals.listener.Accept()
		if err != nil {
			if ctx.Err() != nil || s.isStopping() || s.role.moved() {
				return nil
			}
			if transport.IsTemporary(err) {
				time.Sleep(50 * time.Millisecond)
				continue
			}
			return err
		}
		contain.GoIn(ctx, wg, func() { s.handleSession(ctx, conn) })
	}
}

// handleSession serves one connection to the approval socket. Only a
// process of the daemon's own uid may use it; it opens with FrameHello and
// then takes FrameServe, FrameAnswer, FrameStanding, FrameRevoke and
// FrameReread, and from `hostrunner stop` FrameRunning and FrameStop,
// whatever the hello's version. Any other frame ends it. A connection
// that opens with FrameArm instead, from `hostrunner up`, carries that
// one arm, checked for its protocol version (see checkVersion) and
// handled as arm does: the container does not reach this socket, so
// only the host arms the daemon. A hub (see WithHub) also takes a
// connection that opens with FrameRelay, from a request process, which
// handleRelay serves; a daemon refuses it as any frame but a hello. A
// hub marks its answer to the hello as a hub's (protocol.DaemonInfo.Hub).
func (s *Server) handleSession(ctx context.Context, conn net.Conn) {
	defer conn.Close()
	uid, pid, err := transport.PeerCred(conn)
	if err != nil || uid != os.Getuid() {
		s.log.Warn("approval socket connection refused", "uid", uid, "pid", pid, "error", err)
		return
	}
	out := &frameWriter{conn: conn, timeout: sessionWriteTimeout}
	c := &sessionConn{conn: conn, out: out, pid: pid}
	stop := contain.AfterFunc(ctx, func() { s.closeStopping(c) })
	defer stop()
	defer func() {
		if feed := c.runs.Load(); feed != nil {
			feed.stop()
		}
	}()
	// A bug triggered by one session must not take the daemon down.
	defer func() {
		if r := recover(); r != nil {
			s.log.Warn("approval session failed", "pid", pid, "error", fmt.Errorf("panic: %v\n%s", r, debug.Stack()))
			_ = out.writeJSON(protocol.FrameError, protocol.Error{Code: protocol.ExitHostrunError, Message: "internal error in the hostrunner daemon"})
		}
	}()
	_ = conn.SetReadDeadline(time.Now().Add(s.requestTimeout))
	f, err := protocol.ReadFrame(conn)
	_ = conn.SetReadDeadline(time.Time{})
	if err == nil && f.Type == protocol.FrameArm {
		if err := checkVersion(f); err != nil {
			s.reject(out, protocol.ExitHostrunError, err.Error(), err)
			return
		}
		s.arm(out, f)
		return
	}
	if err == nil && f.Type == protocol.FrameRelay && s.role.takeRelay(ctx, c, f) {
		return
	}
	var hello protocol.Hello
	if err == nil && f.Type != protocol.FrameHello {
		err = fmt.Errorf("expected a hello on the approval socket, got frame type %d", f.Type)
	}
	if err == nil {
		err = protocol.DecodeJSON(f, &hello)
	}
	if err != nil {
		s.sessionRefused(out, pid, err)
		return
	}
	host, container := s.mapper.Roots()
	mountFailed, mountFailures := s.mount.failure()
	c.helloMountFailures = mountFailures
	_ = out.writeJSON(protocol.FrameDaemonInfo, protocol.DaemonInfo{
		Version: protocol.ApprovalVersion, Workspace: host, ContainerWorkspace: container,
		RulesFile: s.approvals.rulesFile, RulesDigest: s.rulesDigest(), Served: s.approvals.served(),
		Stops: true, ContainerStopped: s.containerStopped != nil && s.containerStopped(),
		Rereads: s.rereadsByItself(), NoReread: !s.rereadsByItself(), BuildVersion: s.buildVersion,
		Runs: true, Settings: s.settings, MountCheckFailed: mountFailed, Process: s.process,
		Warnings: s.helloWarnings(c), Hub: s.role.isHub(),
	})
	defer func() {
		// The daemon stopping closes the connection too: its requests end
		// for that, not for the session leaving.
		reason := endedSessionLeft
		if ctx.Err() != nil {
			reason = endedStopping
		}
		left, ended := s.approvals.leave(c, reason)
		if left {
			s.log.Info("approval session left", "pid", pid)
		}
		if ended > 0 && reason == endedSessionLeft {
			s.log.Info("session approvals ended", "count", ended, "reason", approvalsEndedLeft, "pid", pid)
		}
	}()
	for {
		f, err := protocol.ReadFrame(conn)
		if err != nil {
			return
		}
		switch f.Type {
		case protocol.FrameServe:
			if hello.Version != protocol.ApprovalVersion {
				s.sessionRefused(out, pid, fmt.Errorf("approval protocol version mismatch: session %d, daemon %d", hello.Version, protocol.ApprovalVersion))
				return
			}
			var sv protocol.Serve
			if len(f.Payload) > 0 {
				if err := protocol.DecodeJSON(f, &sv); err != nil {
					s.sessionRefused(out, pid, err)
					return
				}
			}
			c.notices.Store(sv.Notices)
			c.readsMountCheck.Store(sv.MountCheck)
			c.readsNotAllowed.Store(sv.RulesNotAllowed)
			c.readsWarnings.Store(sv.Warnings)
			if sv.Runs && c.runs.Load() == nil {
				feed := newRunFeed(out)
				c.runs.Store(feed)
				contain.Go(ctx, feed.pump) // stopped as handleSession returns
			}
			if why := s.serveSession(c, sv.TakeOver); why != "" {
				_ = out.writeJSON(protocol.FrameError, protocol.Error{Code: protocol.ExitRejected, Message: why})
				continue
			}
		case protocol.FrameAnswer:
			var ans protocol.Answer
			if err := protocol.DecodeJSON(f, &ans); err != nil {
				s.sessionRefused(out, pid, err)
				return
			}
			why, ended := s.approvals.answer(c, ans)
			_ = out.writeJSON(protocol.FrameAnswered, protocol.Answered{ID: ans.ID, Error: why, Ended: ended})
		case protocol.FrameStanding:
			list, why := s.approvals.list(c)
			_ = out.writeJSON(protocol.FrameStandingList, protocol.StandingList{Approvals: list, Error: why})
		case protocol.FrameRevoke:
			var rv protocol.Revoke
			if err := protocol.DecodeJSON(f, &rv); err != nil {
				s.sessionRefused(out, pid, err)
				return
			}
			why, kind := s.approvals.revoke(c, rv.N)
			if why == "" {
				s.log.Info(string(kind)+" approval revoked", "approval", rv.N, "pid", pid)
				// A hub's request processes are told before the session.
				s.role.tellRevoked(rv.N)
			}
			_ = out.writeJSON(protocol.FrameRevoked, protocol.Revoked{N: rv.N, Error: why})
		case protocol.FrameReread:
			var rr protocol.Reread
			if err := protocol.DecodeJSON(f, &rr); err != nil {
				s.sessionRefused(out, pid, err)
				return
			}
			_ = out.writeJSON(protocol.FrameRereadResult, s.reread(ctx, c, rr))
		case protocol.FrameRunning:
			_ = out.writeJSON(protocol.FrameRunningList, s.runningList())
		case protocol.FrameStop:
			var st protocol.Stop
			if err := protocol.DecodeJSON(f, &st); err != nil {
				s.sessionRefused(out, pid, err)
				return
			}
			s.stop(out, pid, st)
		default:
			s.sessionRefused(out, pid, fmt.Errorf("frame type %d does not belong on the approval socket", f.Type))
			return
		}
	}
}

// closeStopping closes session c's connection as the daemon stops. A
// session that asked for runs is closed once the approved runs going,
// which the stop cancels, have ended and it has been sent their ends, so
// it learns how they ended; both waits end within stopReportTimeout.
func (s *Server) closeStopping(c *sessionConn) {
	if feed := c.runs.Load(); feed != nil {
		deadline := time.Now().Add(stopReportTimeout)
		s.approvals.awaitRuns(deadline)
		feed.drain(deadline)
	}
	c.conn.Close()
}

// reread rereads the rules file for session c, which wrote rr.Rule into
// it, or, with no rule, found it changed by hand before proposing one,
// and logs both; a failed reread keeps the old rules and is logged as a
// warning. Content not allowed (see WithAllowed) is not reread: the old
// rules stay, and the result says why (see refuseNotAllowed). A hand edit
// is checked as it is; a rule is allowed when the file it was written over
// was, and the allow is recorded as the file is reread (see allowAddedRule).
func (s *Server) reread(ctx context.Context, c *sessionConn, rr protocol.Reread) protocol.RereadResult {
	if why := s.approvals.heard(c); why != "" {
		return protocol.RereadResult{Error: why}
	}
	var record func(digest string) error // the allow to record, for a rule added
	if rr.Rule != "" {
		var err error
		if record, err = s.allowAddedRule(rr); err != nil {
			return protocol.RereadResult{Error: err.Error()}
		}
		s.log.Info("rule added", "file", s.approvals.rulesFile, "rule", rr.Rule, "edited", rr.Edited, "pid", c.pid)
	} else {
		// A file changed by hand, reread before a rule is proposed, unless
		// its content is not allowed (see WithAllowed).
		if err := s.refuseNotAllowed(rr.Digest); err != nil {
			return protocol.RereadResult{Error: err.Error()}
		}
		s.log.Info("hand-edited rules reread", "file", s.approvals.rulesFile, "pid", c.pid)
	}
	digest, _, err := s.rereadRules(rr.Digest, record)
	s.logReread(digest, err)
	if err != nil {
		return protocol.RereadResult{Error: err.Error()}
	}
	res := protocol.RereadResult{Digest: digest}
	if msg, ok := s.approvals.waitingMsg(rr.ID); ok {
		// As the request will be run once answered (see ask): its checks
		// under the new rules, as a dry run.
		p, r := s.prepare(ctx, protocol.Request{Version: protocol.Version, Argv: msg.Argv, Cwd: msg.Cwd}, true)
		if r != nil {
			res.RunsOnce = r.message
		} else {
			p.close()
		}
	}
	return res
}

// waitingMsg returns the request id as sent to the session, while it
// waits for an answer.
func (a *approvals) waitingMsg(id uint64) (protocol.ApprovalRequest, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	r, ok := a.waiting[id]
	if !ok {
		return protocol.ApprovalRequest{}, false
	}
	return r.msg, true
}

// serveSession makes c the session that serves the daemon, taking it over
// from the one serving it with takeOver, and returns why not, or "". It
// confirms with FrameServing, announces to c the approved runs going
// that the handover holds (see serve), and sends it the requests a
// take-over passed to it, each with the rest of its limit, holding c's
// writer from before c serves: no request, end of one or frame of a run
// reaches c before them. Right after FrameServing, a c that reads it
// (protocol.Serve.MountCheck) is told the mount check failed, unless its
// DaemonInfo said so already, and a c that reads the notice of a change
// not allowed (protocol.Serve.RulesNotAllowed) is told of each change not
// allowed pending (see pendingChanges), its allow checked again, so not of
// one allowed by now; what the session serving was told becomes those
// changes (see noticeChanges), and a c that reads the warnings
// (protocol.Serve.Warnings) is told of each warning that holds now but
// its DaemonInfo did not carry (see untoldWarnings). It then tells the
// session it replaced, which it drops. Take-overs run one at a time. A
// hub moves instead on a take over (see hub.takeOver).
func (s *Server) serveSession(c *sessionConn, takeOver bool) string {
	s.approvals.takeovers.Lock()
	defer s.approvals.takeovers.Unlock()
	if s.role.takeOver(c, takeOver) {
		return ""
	}
	// A failed mount check reaches c either here or from MountChecked once
	// c serves: never both, never neither.
	release := s.mount.holdReports()
	defer release()
	// A change not allowed pending reaches c either here or from
	// noticeChanges once c serves: never both, never neither.
	s.noticing.Lock()
	var (
		why string
		h   handover
	)
	pending := s.pendingChanges()
	// A warning of the latest arm reaches c in its DaemonInfo, here or from
	// Warned once c serves (see Warned).
	s.warnMu.Lock()
	defer s.warnMu.Unlock()
	warnings := s.untoldWarnings(c)
	err := c.out.batch(func(send func(protocol.FrameType, any) error) error {
		if why, h = s.approvals.serve(c, takeOver); why != "" {
			return nil
		}
		if err := send(protocol.FrameServing, nil); err != nil {
			return err
		}
		if failed, failures := s.mount.failure(); failed != "" && failures != c.helloMountFailures {
			if err := c.sendMountCheckFailed(send, failed, ""); err != nil {
				return err
			}
		}
		if c.readsNotAllowed.Load() {
			for _, n := range pending {
				if err := send(protocol.FrameRulesNotAllowed, n); err != nil {
					return err
				}
			}
		}
		if c.readsWarnings.Load() {
			for _, w := range warnings {
				if err := send(protocol.FrameDaemonWarning, protocol.DaemonWarning{Text: w.Text}); err != nil {
					return err
				}
				c.noteTold(w)
			}
		}
		for _, m := range h.earlier {
			if err := send(protocol.FrameRunStarted, m); err != nil {
				return err
			}
		}
		for _, r := range h.moved {
			msg := r.msg
			msg.TimeoutMs = max(time.Until(r.deadline).Milliseconds(), 1)
			if err := send(protocol.FrameApprovalRequest, msg); err != nil {
				return err
			}
		}
		return nil
	})
	if why == "" {
		s.noticed = pending
	}
	s.noticing.Unlock()
	if why != "" {
		return why
	}
	if err != nil {
		// As in enqueue: a session that does not take its frames is gone.
		c.conn.Close()
	}
	if old := h.old; old != nil {
		s.log.Info("approval session taken over", "pid", old.pid, "by", c.pid)
		if h.ended > 0 {
			s.log.Info("session approvals ended", "count", h.ended, "reason", approvalsEndedTakenOver, "pid", old.pid)
		}
		_ = old.out.write(protocol.Frame{Type: protocol.FrameTakenOver})
		// Its handleSession sees the connection end; it no longer serves.
		old.conn.Close()
	}
	s.log.Info("approval session serving", "pid", c.pid)
	return ""
}

// sessionRefused reports err to the session at pid, in the log too.
func (s *Server) sessionRefused(out *frameWriter, pid int, err error) {
	s.log.Warn("approval socket connection refused", "pid", pid, "error", err)
	_ = out.writeJSON(protocol.FrameError, protocol.Error{Code: protocol.ExitHostrunError, Message: err.Error()})
}

// ask handles FrameAsk: a command the rules allow, and whose path checks
// pass, runs as for FrameRequest. One the rules refuse, or whose path
// checks fail, waits for the serving session's answer and runs if
// approved, as the rule that refused it runs its allowed commands (in the
// mirrored directory with nothing injected when no rule matched). A
// refusal that cannot be approved is the one a plain request gets. A
// command a standing or session approval lets through runs at once, as
// for a plain request; the answer "standing" or "session" grants one,
// once the approved command has passed its checks.
//
// A waiting request ends unanswered when its client goes away, its limit
// runs out (counted from when the request was enqueued, the wait for a
// hub's acknowledgement included), its session leaves or the daemon
// stops; but for the first,
// the client is told why. To tell it the daemon stops, ask closes the
// connection on ctx's end itself, once nothing waits (ServeConn does not).
// The waiting frame carries the warning of the daemon (see pendingAllowWarning).
func (s *Server) ask(ctx context.Context, x exchange, f protocol.Frame) {
	// The connection closes when the daemon stops, as ServeConn closes it for
	// other requests, but while a request waits: ask then tells its client
	// that the daemon stops first.
	closeOnStop := contain.AfterFunc(ctx, func() { x.conn.Close() })
	defer func() { closeOnStop() }()
	var ask protocol.Ask
	if err := protocol.DecodeJSON(f, &ask); err != nil {
		s.reject(x.out, protocol.ExitHostrunError, err.Error(), err)
		return
	}
	req := ask.Request
	if len(req.Argv) == 0 {
		err := errors.New("empty command")
		s.reject(x.out, protocol.ExitHostrunError, err.Error(), err)
		return
	}
	timeout := s.askTimeout
	if ask.TimeoutMs > 0 {
		timeout = time.Duration(ask.TimeoutMs) * time.Millisecond
		if timeout > maxAskTimeout {
			err := fmt.Errorf("--ask limit %s exceeds %s", timeout, maxAskTimeout)
			s.reject(x.out, protocol.ExitHostrunError, err.Error(), err)
			return
		}
	}
	if s.mountRefused(x.daemon, x.requester, s.arrivalRequirements(req.Argv), s.rejecter(x.out)) {
		return
	}
	need, r := s.assessApproval(x.daemon, req)
	if r != nil {
		s.reject(x.out, r.code, r.message, r.err)
		return
	}
	if need == nil {
		// It runs as a plain request does, but a refusal (a file changed
		// since the assessment) does not hint at --ask: it was asked with it.
		p, r := s.prepare(x.daemon, req, false)
		if r != nil {
			s.reject(x.out, r.code, r.message, r.err)
			return
		}
		s.startUnasked(ctx, x, req, p)
		return
	}
	// From here on the daemon stopping does not close the connection: a
	// waiting request tells its client first (see the wait below). Had it
	// closed it already, nothing is asked.
	if !closeOnStop() {
		return
	}
	if s.isDraining() {
		// A draining daemon shows the session nothing new.
		r := endedDraining.refusal()
		s.log.Info("approval not answered", "reason", string(endedDraining), "argv", req.Argv, "dir", need.hostDir)
		s.reject(x.out, r.code, r.message, r.err)
		return
	}
	var (
		id      uint64
		request *approvalRequest
	)
	err := errNoSession
	if s.approvals != nil {
		id, request, err = s.approvals.enqueue(protocol.ApprovalRequest{
			Argv: req.Argv, Cwd: req.Cwd, Reasons: need.text.sessionReasons, Guards: need.text.guards, TimeoutMs: timeout.Milliseconds(),
		})
	}
	if err != nil {
		reason, message := "no session", noSessionMessage
		switch {
		case errors.Is(err, errTooLarge):
			reason, message = "too large", tooLargeMessage
		case errors.Is(err, errUnanswered):
			// Its limit ran out before the hub showed it (see awaitEnqueued).
			// Its client is told it waits all the same, as a daemon's is
			// before its limit runs out.
			reason, message = string(endedExpired), unansweredMessage
			_ = x.out.writeJSON(protocol.FrameWaiting, s.waiting(need))
		}
		s.log.Info("approval not answered", "reason", reason, "argv", req.Argv, "dir", need.hostDir)
		s.reject(x.out, protocol.ExitRejected, message, err)
		return
	}
	// The mount check may have failed between the gate above and the
	// enqueue, after the requests waiting then were ended for it.
	o, rechecked := s.mount.recheck(id, request, x.requester)
	waiting := s.waiting(need)
	guarded := waiting.Guarded
	// The log names the request as the human sees it, which for a request
	// relayed to a hub is the hub's number.
	logID := request.logID
	s.log.Info(
		"approval requested",
		"approval_id", logID,
		"argv", req.Argv,
		"dir", need.hostDir,
		"reasons", waiting.Reasons,
		"guarded", guarded,
		"timeout", timeout,
	)
	_ = x.out.writeJSON(protocol.FrameWaiting, waiting)

	frames := readFrames(ctx, x.conn, x.reads)
	// The limit runs from the moment enqueue set the request's deadline,
	// not from its return, which for a request relayed to a hub came after
	// the hub's acknowledgement.
	timer := time.NewTimer(time.Until(request.deadline))
	defer timer.Stop()
	if !rechecked {
		select {
		case o = <-request.done:
		case <-frames:
			// The client sends nothing before its command starts: it went away.
			o = s.approvals.end(id, request, endedWithdrawn)
		case <-timer.C:
			o = s.approvals.end(id, request, endedExpired)
		case <-ctx.Done():
			o = s.approvals.end(id, request, endedStopping)
		case <-s.draining:
			o = s.approvals.end(id, request, endedDraining)
		}
	}
	if o.ended != "" {
		s.log.Info("approval not answered", "approval_id", logID, "reason", string(o.ended))
		if r := o.refusal(); r != nil {
			s.reject(x.out, r.code, r.message, r.err)
		}
		return
	}
	closeOnStop = contain.AfterFunc(ctx, func() { x.conn.Close() })
	ans := o.answer
	if ans.Scope == "" {
		s.log.Info("approval answered", "approval_id", logID, "scope", "refused", "note", ans.Note)
		message := refusedMessage
		if ans.Note != "" {
			message += ": " + ans.Note
		}
		s.reject(x.out, protocol.ExitRejected, message, errRefused)
		return
	}
	scope := ans.Scope
	var p *prepared
	if scope == protocol.ScopeRule {
		// The session added a rule and the daemon reread it: the command
		// runs under it. The session answers once when the reread found
		// the daemon's checks refusing it still (see reread); should they
		// refuse it now all the same (the host changed meanwhile), it runs
		// as approved once, and the agent and the log are told so.
		// A request process rereads it first: the hub did (see
		// requestProcessRole.rereadAdded).
		s.role.rereadAdded()
		var r *refusal
		if p, r = s.prepare(x.daemon, req, false); r != nil {
			scope = protocol.ScopeOnce
		}
	}
	s.log.Info("approval answered", "approval_id", logID, "scope", scope)
	// The session learns how the run it approved goes, also when it never
	// starts.
	run := s.approvals.startRun(protocol.RunStarted{Argv: req.Argv, Cwd: req.Cwd, Approval: scope, Request: id})
	if s.isDraining() {
		// Answered as the daemon began to drain: it runs nothing new, and
		// grants nothing.
		if p != nil {
			p.close()
		}
		s.log.Info("approval not run", "approval_id", logID, "reason", string(endedDraining))
		s.rejectRun(x.out, run, *endedDraining.refusal(), drainingMessage)
		return
	}
	_ = x.out.writeJSON(protocol.FrameApproved, protocol.Approved{Scope: scope})
	// Only the path failures the human saw are passed as given, for the
	// reason they saw: one that fails its check only now, or otherwise (a
	// file swapped for a symlink meanwhile), refuses the command.
	seen := seenPaths(need.pathFailures)
	if p == nil {
		var r *refusal
		if p, r = s.prepareAllowed(x.daemon, req, need.approved, false, seen); r != nil {
			s.rejectRun(x.out, run, *r, r.message)
			return
		}
	}
	var grant func()
	if scope == protocol.ScopeStanding || scope == protocol.ScopeSession {
		// Granted by start once the approved command has passed every
		// check, the mount check right before its start included, so a
		// request refused before it starts leaves nothing standing. A
		// session approval belongs to the session that gave the answer.
		// A request process gives either to its hub to grant; a hub that
		// does not take it (the write fails, which is logged) is gone: a
		// standing approval is then granted by the request process itself,
		// in the standing approvals file, as with no hub, and a session
		// approval is not granted, its session being gone with the hub.
		var by *sessionConn
		if scope == protocol.ScopeSession {
			by = o.by
		}
		grant = func() {
			// A session approval given through a hub that moved since is
			// not the next hub's session's: it is not granted (see grant).
			if hub := s.approvals.servingConn(); hub != nil && hub.relay && (by == nil || by == hub) {
				// The hub grants it, by its numbers (see grantRelayed), once it
				// takes the frame (see tellGrant).
				err := hub.tellGrant(protocol.Grant{
					Request: logID,
					Argv:    req.Argv,
					Cwd:     req.Cwd,
					Guarded: guarded,
					Passes:  seen.list(),
					Kind:    scope,
				})
				if err == nil {
					return
				}
				s.log.Warn(string(scope)+" approval not given to the hub", "approval_id", logID, "error", err)
				if scope == protocol.ScopeSession {
					// The hub is gone, and its session with it: nothing is
					// held for a session approval but its session.
					s.log.Info("session approval not granted", "approval_id", logID, "reason", approvalsEndedLeft)
					return
				}
				// A standing approval outlives the hub: granted here, as with
				// no hub.
			}
			n, ok, err := s.approvals.grant(req, guarded, seen, by)
			switch {
			case err != nil:
				s.log.Error(string(scope)+" approval not granted", "approval_id", logID, "error", err)
			case ok:
				s.log.Info(
					string(scope)+" approval granted",
					"approval", n,
					"argv", req.Argv,
					"dir", need.hostDir,
					"approval_id", logID,
				)
			default:
				// The session left while the command was checked: it runs
				// as approved, but nothing is held for it.
				s.log.Info("session approval not granted", "approval_id", logID, "reason", approvalsEndedLeft)
			}
		}
	}
	s.start(ctx, x, startArgs{
		req:        req,
		p:          p,
		next:       frames.next,
		run:        run,
		approvalID: logID,
		passed:     grant,
		logArgs:    []any{"approved", scope, "approval_id", logID},
	})
}

// approvalNeed is what --ask would ask a human about a request: what the
// command would run with, the path failures that would be passed as
// given, the host directory it would run from (for the log), and how the
// request reads.
type approvalNeed struct {
	approved     rules.Allowed
	pathFailures []pathFailure
	hostDir      string
	text         requestText
}

// waiting returns what a client whose request needs an approval is told
// while it waits for it: the reasons, whether approving it is guarded, and
// the daemon's pending warning.
func (s *Server) waiting(need *approvalNeed) protocol.Waiting {
	return protocol.Waiting{
		Reasons: need.text.agentReasons,
		Guarded: need.text.guarded(),
		Warning: s.pendingAllowWarning(),
	}
}

// assessApproval runs the checks --ask runs on req before asking a human:
// the rules, then, as a dry run, every check an approval cannot lift
// (directories, secrets' sources, the program), with the path checks
// collected rather than refusing. It returns nil and nil when req would run
// without asking (the rules, or a standing or session approval, let it
// through), a refusal when it would be refused without asking, or what
// the human would be asked. A command whose approval no longer lets it
// through (a path check failing for a reason the human did not see) is
// assessed as if it had none, so the human is asked again.
func (s *Server) assessApproval(ctx context.Context, req protocol.Request) (*approvalNeed, *refusal) {
	if s.approvals.approvalFor(req) != nil {
		p, r := s.prepare(ctx, req, true)
		if r == nil {
			r = lookupStart(s.environment, p, req)
		}
		if r == nil {
			p.close()
			return nil, nil
		}
	}
	approved, err := s.rules().Check(req.Argv)
	var d *rules.Denial
	if err != nil {
		var ok bool
		if d, ok = rules.ApprovableDenial(err); !ok {
			return nil, &refusal{protocol.ExitRejected, err.Error(), err}
		}
		approved = d.Approved
	}
	// Starting the command checks all of it again. Every path check may
	// fail here: its failure is asked about.
	p, r := s.prepareAllowed(ctx, req, approved, true, pathPasses{all: true})
	if r == nil {
		r = lookupStart(s.environment, p, req)
	}
	if r != nil {
		return nil, r
	}
	p.close()
	if d == nil && len(p.pathFailures) == 0 {
		return nil, nil
	}
	return &approvalNeed{
		approved:     approved,
		pathFailures: p.pathFailures,
		hostDir:      p.hostPath,
		text:         describeRequest(d, approved, p.pathFailures),
	}, nil
}

// withAskHint returns r, the refusal of a plain request or dry run of req,
// with a hint at --ask added to its message when a session serves the
// daemon and --ask would ask a human about req; the hint says whether
// approving it is guarded, judged over every reason. Otherwise it returns
// r.
func (s *Server) withAskHint(ctx context.Context, req protocol.Request, r *refusal) *refusal {
	if s.approvals == nil || !s.approvals.served() {
		return r
	}
	// A refusal --ask would get comes without what it would ask.
	need, _ := s.assessApproval(ctx, req)
	if need == nil {
		return r
	}
	hint := "ask for an approval: hostrun --ask …"
	if need.text.guarded() {
		hint += "; guarded: needs a second confirmation"
	}
	return &refusal{r.code, r.message + " (" + hint + ")", r.err}
}

// requestText is how an approval request reads: its reasons for the
// client and the log, the first naming the rule that refused it, as a
// refusal does; the same reasons as the session shows them, each also
// naming a deny list that gave it; and its guarded reasons, one line each.
type requestText struct {
	agentReasons   []string
	sessionReasons []string
	guards         []string
}

// guarded reports whether approving the request needs a warning and a
// second confirmation: it has a guard.
func (t requestText) guarded() bool { return len(t.guards) > 0 }

// describeRequest describes a request the rules refused as d says, or,
// with d nil, one they allowed, and whose arguments failed their path
// checks as pathFailures say; approved is what the command would run
// with.
func describeRequest(d *rules.Denial, approved rules.Allowed, pathFailures []pathFailure) requestText {
	var text requestText
	if d != nil {
		for i, reason := range d.Reasons {
			agent := reason.Text
			if i == 0 {
				agent = d.WithRule(agent)
			}
			session := agent
			if reason.Kind == rules.ReasonDenied {
				session += " (deny list)"
			}
			text.agentReasons = append(text.agentReasons, agent)
			text.sessionReasons = append(text.sessionReasons, session)
			if guard := reason.Guard(); guard != "" {
				text.guards = append(text.guards, guard)
			}
		}
	}
	for _, failure := range pathFailures {
		text.agentReasons = append(text.agentReasons, failure.message)
		text.sessionReasons = append(text.sessionReasons, failure.message)
		text.guards = append(text.guards, "path check: "+failure.message)
	}
	if names := approved.SecretNames(); len(names) > 0 {
		text.guards = append(text.guards, "injects secrets: "+strings.Join(names, ", "))
	}
	return text
}

// clientFrames carries what the client sends, read once, so that waiting
// for an answer and then running the command share one reader of the
// connection.
type clientFrames chan frameRead

// frameRead is one read of the client's connection.
type frameRead struct {
	f   protocol.Frame
	err error
}

// readFrames reads the client's frames on conn into the returned channel,
// in a goroutine counted in wg, until a read fails, which it delivers
// last, or ctx ends; then it closes the channel. The goroutine ends once
// conn is closed and ctx ended, whatever reads the channel.
func readFrames(ctx context.Context, conn net.Conn, wg *sync.WaitGroup) clientFrames {
	ch := make(clientFrames)
	contain.GoIn(ctx, wg, func() {
		defer close(ch)
		for {
			f, err := protocol.ReadFrame(conn)
			select {
			case ch <- frameRead{f, err}:
			case <-ctx.Done():
				return
			}
			if err != nil {
				return
			}
		}
	})
	return ch
}

// next is a frameSource over the frames read; once they end it reports
// io.EOF.
func (ch clientFrames) next() (protocol.Frame, error) {
	r, ok := <-ch
	if !ok {
		return protocol.Frame{}, io.EOF
	}
	return r.f, r.err
}
