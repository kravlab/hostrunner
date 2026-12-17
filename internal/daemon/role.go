package daemon

import (
	"context"

	"github.com/kravlab/hostrunner/internal/protocol"
)

// role is what a Server does that depends on what it serves: a daemon
// (daemonRole), the hub of an approval session (hub, see WithHub) or a
// request process (requestProcessRole, see WithSessionSocket). Every Server
// holds one, a daemon's unless an option makes it another, so that the
// code they share asks the role rather than which one it is.
type role interface {
	// setUp completes the Server once its options are applied (see New):
	// its mount check and how its approvals start.
	setUp()
	// arm answers a, the arm from `hostrunner up`, on out (see Server.arm).
	arm(out *frameWriter, a protocol.Arm)
	// takeRelay serves c, a connection to the approval socket that opened
	// with FrameRelay f, and reports whether it did; one it does not take
	// is refused as any frame but a hello (see handleSession).
	takeRelay(ctx context.Context, c *sessionConn, f protocol.Frame) bool
	// isHub reports whether the Server is a hub, as its sessions are told
	// (protocol.DaemonInfo.Hub).
	isHub() bool
	// takeOver serves FrameServe of c, taking over with takeOver, and
	// reports whether it did; otherwise serveSession serves it. The caller
	// holds approvals.takeovers.
	takeOver(c *sessionConn, takeOver bool) bool
	// lockStop takes what a stop holds as it sets stopping (see
	// markStopping), besides mu, and returns what releases it.
	lockStop() (unlock func())
	// moved reports whether the Server moved to the session that took over
	// its own (see moveHub), which ends its serving of the approval socket.
	moved() bool
	// awaitMoved returns once the connections are told of the move, if the
	// Server moved.
	awaitMoved()
	// tellRevoked tells the request processes the Server relays for that
	// its session revoked approval n.
	tellRevoked(n uint64)
	// joinSession joins the approval session the Server's requests are
	// answered by under ctx, the daemon's context, as ServeConn starts,
	// and returns what leaves it once the request is done.
	joinSession(ctx context.Context) (leave func())
	// rereadAdded rereads the rules a request runs under once its session
	// answered it by adding a rule, which the Server did not reread itself.
	rereadAdded()
}

// daemonRole is the role of a Server that is a daemon: it serves its
// container's socket and the approval session on its approval socket
// itself, checks mounts itself (see WithMountCheck) and is armed by
// `hostrunner up`. It relays nothing, so it never moves, and joins no
// session to serve a request.
type daemonRole struct{ s *Server }

// setUp sets the mount check WithMountCheck asks for, if it does.
func (d daemonRole) setUp() {
	s := d.s
	if s.mountOffHint != nil {
		s.mount = &mountState{
			log: s.log, approvals: s.approvals, offHint: *s.mountOffHint, warnings: s.warnings, liveCheck: s.mountLiveCheck,
		}
	}
}

// arm arms the daemon (see Server.armDaemon).
func (d daemonRole) arm(out *frameWriter, a protocol.Arm) { d.s.armDaemon(out, a) }

// takeRelay takes no relay: only a hub does.
func (daemonRole) takeRelay(context.Context, *sessionConn, protocol.Frame) bool { return false }

// isHub reports false.
func (daemonRole) isHub() bool { return false }

// takeOver leaves every FrameServe to serveSession.
func (daemonRole) takeOver(*sessionConn, bool) bool { return false }

// lockStop takes nothing: a daemon moves nothing on a take over, so a stop
// waits for none.
func (daemonRole) lockStop() func() { return func() {} }

// moved reports false: a daemon never moves.
func (daemonRole) moved() bool { return false }

// awaitMoved returns at once: a daemon never moves.
func (daemonRole) awaitMoved() {}

// tellRevoked tells nobody: a daemon has no relays.
func (daemonRole) tellRevoked(uint64) {}

// joinSession joins nothing: a daemon's session is its own.
func (daemonRole) joinSession(context.Context) func() { return func() {} }

// rereadAdded does nothing: a daemon rereads the rule as its session adds
// it (see reread).
func (daemonRole) rereadAdded() {}

// requestProcessRole is the role of a Server that is a request process's
// (see WithSessionSocket): a daemon serving one request, whose approvals
// the hub on socket, if one listens there, relays to its session.
type requestProcessRole struct {
	daemonRole
	socket string
}

// joinSession joins the approval session of the hub on the session socket
// (see Server.joinSession).
func (p requestProcessRole) joinSession(ctx context.Context) func() {
	return p.s.joinSession(ctx, p.socket)
}

// rereadAdded rereads the rules file, which the hub reread as the session
// added the rule (see Server.rereadAdded).
func (p requestProcessRole) rereadAdded() { p.s.rereadAdded() }

// Compile-time checks that each role is one.
var (
	_ role = daemonRole{}
	_ role = requestProcessRole{}
	_ role = (*hub)(nil)
)
