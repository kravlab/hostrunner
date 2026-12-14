// Package daemon runs host commands on behalf of hostrun clients.
//
// Each connection carries exactly one command. The daemon maps the
// client's current directory onto the host workspace (the mirrored
// directory), starts the command there, or in the fixed directory its
// rule names, with the host's environment, streams its stdio over the
// connection and finishes with the exit code. If the client disconnects,
// the command's process group is killed.
//
// With an approval socket (WithApprovals), a command the rules refuse can
// be approved by a human: the client asks with FrameAsk, and the request
// waits for the answer of the approval session that serves the daemon
// (see approvals.go). The approval socket lies outside what the container
// mounts, and takes no frames from the container's socket, nor that
// socket any of its frames; `hostrunner up` arms the daemon (FrameArm) on
// the approval socket too, so only the host arms it. A session that adds
// a rule to the rules file makes the daemon reread it (WithReread), and
// with WithRereadEvery the daemon rereads it by itself once it changes
// (see reread.go). The session that asks for them learns how the runs a
// human approved go (see runs.go). With an activation socket, a request
// process's approvals go through the hub of the approval session, which
// listens on the approval socket in a daemon's place (see hub.go).
//
// # Approval hub
//
// With an activation socket there is no daemon to listen on the approval
// socket: the approval session does, through its hub, a Server that
// serves the session's approvals and no container (WithHub,
// ServeApprovals).
//
// Each request process dials the approval socket as it starts serving its
// connection (WithSessionSocket) and, finding a hub there, relays its
// approvals through it: to the request process, the hub's connection is
// the session that serves it, so it sends the hub what a daemon sends its
// session, with the code a daemon uses; the hub forwards each request to
// its own session as one of its own, and sends the answer back. A request
// process that finds nothing listening serves as before, with no session.
//
// A session that takes over the hub's session gets the approval socket
// instead, unless a stop request reached the hub (see takeOverHub): the
// hub stops accepting and tells it and every request process relayed that
// it moved (moveHub), handing the session the socket itself, still
// listening, so that the socket never leaves its path and a request
// process that dials it meanwhile waits in its backlog rather than finding
// no session.
//
// The session serves the socket with a hub of its own (or, should the
// hand-over fail, listens there anew), and each request process follows it
// there with its waiting requests and approved run (hubLink.rejoin).
package daemon

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"maps"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime/debug"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/kravlab/hostrunner/internal/allow"
	"github.com/kravlab/hostrunner/internal/contain"
	"github.com/kravlab/hostrunner/internal/procgroup"
	"github.com/kravlab/hostrunner/internal/protocol"
	"github.com/kravlab/hostrunner/internal/rules"
	"github.com/kravlab/hostrunner/internal/settings"
	"github.com/kravlab/hostrunner/internal/transport"
	"github.com/kravlab/hostrunner/internal/workspace"
)

// defaultRequestTimeout bounds how long a new connection may take to send
// its request, so idle connections cannot pile up and exhaust descriptors.
const defaultRequestTimeout = 10 * time.Second

// Server accepts client connections and runs their commands. A
// connection that sends no request within requestTimeout is rejected; an
// approval request whose client sets no limit waits askTimeout.
type Server struct {
	mapper           *workspace.Mapper
	log              *slog.Logger
	requestTimeout   time.Duration
	askTimeout       time.Duration
	onArm            func(a protocol.Arm, digest string) (stepAside bool)     // nil: arming changes nothing
	rereadFile       func() (Policy, string, error)                           // nil: the rules are never reread
	approvals        *approvals                                               // nil: no approval socket, so nothing is approved
	containerStopped func() bool                                              // nil: the armed container is not known to have stopped
	rereadEvery      time.Duration                                            // 0: the rules file is not watched; see WithRereadEvery
	allowed          func(allow.Scope) (bool, error)                          // nil: every content of the rules file is allowed; see WithAllowed
	allowRequest     func(digest string) error                                // nil: no allow request is recorded; see WithAllowRequest
	allowRecorder    func(writtenOver allow.Scope, digest string) error       // nil: no allow is recorded; see WithAllowRecorder
	buildVersion     string                                                   // "": unknown; see WithBuildVersion
	settings         map[string]string                                        // nil: none reported; see WithSettings
	process          string                                                   // "": none reported; see WithProcess
	warnings         func() []Warning                                         // nil: no warning holds; see WithWarnings
	identify         func(ctx context.Context, conn net.Conn) (string, error) // nil: no request is identified; see WithRequester
	mount            mountChecker                                             // the mount check: noMountCheck unless WithMountCheck; see MountChecked
	mountOffHint     *string                                                  // nil: the mount check is off; see WithMountCheck
	mountLiveCheck   MountCheck                                               // the mount check made before every request; see WithMountCheck
	environment      *Environment                                             // what commands and secret sources run with; never nil, see WithEnvironment
	hubAfter         uint64                                                   // the request number a hub numbers its requests after; see WithHub
	moves            *hubMoves                                                // a hub's relays, told when its session is taken over; nil for no hub, see isHub, moveHub
	hubMount         *mountState                                              // a hub's mount check, which keeps what its request processes forward; nil for no hub; see WithHub
	sessionSocket    string                                                   // "": a request is served by no approval session through a hub; see WithSessionSocket
	standingFiles    *StandingFiles                                           // nil: standing approvals live in memory; see WithHub, WithSessionSocket

	// The order of the locks: a goroutine takes one only while it holds
	// none listed after it, so they never wait for each other in a cycle.
	// approvals.takeovers, then the mount check's hold (see serveSession),
	// and a hub's stop takes takeovers, then mu, with nothing else held
	// (see markStopping);
	// rereading; noticing; warnMu; then notAllowedMu, armMu and mu, each
	// held alone; then the locks of the approvals and of the sessions'
	// frameWriters, which take none of these. A hub's relay.mu and
	// hubMoves.mu are held alone (see relay, hubMoves), and a relay's
	// sending only around its frameWriter's lock. refuseNotAllowed and
	// endNotAllowed release notAllowedMu before they take noticing (see
	// noticeChanges), and a reread holding rereading may take noticing
	// (see rereadRules).

	// rereading makes rereads one at a time, so a slower one never
	// replaces the rules a later one served.
	rereading    sync.Mutex
	notAllowedMu sync.Mutex       // guards notAllowed; held across an allow check, so each refusal is reported once
	notAllowed   notAllowedReport // the refusal pending; see refuseNotAllowed
	// noticing guards noticed, and is held while the session serving is told
	// of a change not allowed (see noticeChanges) and while a session starts
	// serving (see serveSession), so a session is told of each change once.
	noticing       sync.Mutex
	noticed        []protocol.RulesNotAllowed // the changes not allowed pending, as the session serving was last told of them; see noticeChanges
	mu             sync.Mutex
	stopServe      context.CancelFunc                 // stops the running Serve, or a hub's ServeApprovals; nil when not serving
	closeListeners func()                             // closes the sockets of the running Serve, or a hub's ServeApprovals; nil when not serving
	policy         Policy                             // the rules served; see rules
	digest         string                             // their digest; see rulesDigest
	running        map[uint64]protocol.RunningCommand // the commands started and not yet finished; see track
	lastRunning    uint64                             // the last key track gave
	stopping       bool                               // a stop request came
	confirming     bool                               // a drain began and is not confirmed yet; see drain
	draining       chan struct{}                      // closed once a stop drains the daemon
	armMu          sync.Mutex                         // guards armNotAllowed
	armNotAllowed  *protocol.ArmNotAllowed            // the change the last arm reported not allowed; nil for none; see pendingChanges
	// warnMu is held while the session serving is told of a warning (see
	// Warned), while a session says Hello (see helloWarnings) and while a
	// session starts serving (see serveSession), so a session is never
	// left without a warning of the latest arm, and never told of one
	// twice. It guards each sessionConn.told.
	warnMu sync.Mutex
}

// Policy decides whether a command may run; rules.Policy implements it. A
// non-nil error denies the command, and its message is shown to the client,
// so it must not reveal host paths. For an allowed command it returns the
// allowing rule and the arguments the daemon still has to check as
// workspace files.
type Policy interface {
	Check(argv []string) (rules.Allowed, error)
}

// Option customizes a Server.
type Option func(*Server)

// WithRequestTimeout sets how long a connection may take to send its
// request before it is rejected (default 10 seconds).
func WithRequestTimeout(d time.Duration) Option {
	return func(s *Server) { s.requestTimeout = d }
}

// WithAskTimeout sets how long an approval request waits for an answer
// when its client sets no limit (default 10 minutes). Unlike a client's
// limit, it may exceed an hour: the host chose it.
func WithAskTimeout(d time.Duration) Option {
	return func(s *Server) { s.askTimeout = d }
}

// WithBuildVersion sets the build version of the hostrunner the Server
// runs in, as `hostrunner version` prints it, which it tells approval
// sessions and stops (protocol.DaemonInfo.BuildVersion); without it the
// Server reports none, as a daemon older than the field does.
func WithBuildVersion(v string) Option {
	return func(s *Server) { s.buildVersion = v }
}

// WithSettings sets the daemon settings the Server runs with that the allow
// covers, keyed by their names (settings.Settings.AllowedSettings), which
// it tells approval sessions and `hostrunner up`
// (protocol.DaemonInfo.Settings); without it the Server reports none, as a
// daemon older than the field does.
func WithSettings(daemonSettings map[string]string) Option {
	return func(s *Server) { s.settings = daemonSettings }
}

// WithProcess sets the kind of process the Server actually runs in, own or
// shared (not the process setting, which may name another), which it tells
// approval sessions and `hostrunner restart` (protocol.DaemonInfo.Process);
// without it the Server reports none, as a daemon older than the field does.
func WithProcess(process settings.Process) Option {
	return func(s *Server) { s.process = string(process) }
}

// WithReread lets an approval session make the Server reread its rules
// file, once it has added a rule to it. digest identifies the rules the
// Server starts with (rules.Policy.Digest); reread returns the rules as
// `hostrunner up` would load them, and their digest, or why they are not
// valid, in which case the Server keeps the rules it has. Running
// commands are untouched; new requests are checked against the new rules.
func WithReread(digest string, reread func() (Policy, string, error)) Option {
	return func(s *Server) { s.digest, s.rereadFile = digest, reread }
}

// WithEnvironment sets the environment the Server's commands and secret
// sources run with, and where their programs and env secrets are looked
// up; env is never read from the process. Without it the Server uses the
// environment of its process, as it is when a command starts: right for a
// daemon alone in its process, wrong for one that shares it with others,
// which has to be given its own. The entries of a rule's injected variables
// go over env's, and PWD is the command's working directory. A nil env
// panics, as a nil Policy does for New.
func WithEnvironment(env *Environment) Option {
	if env == nil {
		panic("daemon: nil Environment")
	}
	return func(s *Server) { s.environment = env }
}

// rulesDigest returns the digest of the rules the Server serves, as
// WithReread gave it or a reread changed it; "" without WithReread.
func (s *Server) rulesDigest() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.digest
}

// WithArmHandler sets what the Server does when `hostrunner up` arms it on
// a devcontainer start (e.g. arm the container watcher); f gets the arm
// and the digest of the rules the Server serves at that moment
// (WithReread's, or a reread's). If f returns true, the Server steps
// aside: it answers so and then stops Serve, so `up` can start a new
// daemon. f is called from connection goroutines, so it must be safe for
// concurrent use. A hub (see WithHub) never calls it.
func WithArmHandler(f func(a protocol.Arm, digest string) (stepAside bool)) Option {
	return func(s *Server) { s.onArm = f }
}

// rules returns the rules the Server serves: policy, or what a reread
// replaced it with.
func (s *Server) rules() Policy {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.policy
}

// rereadRules rereads the rules file (see WithReread) and serves the new
// rules from then on, provided the file has the digest want, the one the
// session left it with or the watcher read; it returns their digest, or
// why it keeps the old rules: errChangedMeanwhile for another digest.
// Rules of digest want already served, as a reread just before this one
// left them, are not reread again, and record is not called for them: they
// are served already, so an allow of them changes nothing the Server
// serves; changed reports whether the rules served changed. record, when
// not nil, records an allow of the content (see allowAddedRule): it is
// called once the file is read, parsed and has the digest want, and
// before the new rules are served, and if it fails the old rules stay and
// its error is returned. New rules served end a pending refusal of
// content not allowed (see refuseNotAllowed and endNotAllowed), which
// takes noticing while rereading is held.
func (s *Server) rereadRules(want string, record func(digest string) error) (digest string, changed bool, err error) {
	if s.rereadFile == nil {
		return "", false, errors.New("this daemon does not reread its rules")
	}
	s.rereading.Lock()
	defer s.rereading.Unlock()
	if s.rulesDigest() == want {
		return want, false, nil
	}
	p, digest, err := s.rereadFile()
	if err != nil {
		return "", false, err
	}
	if digest != want {
		return "", false, errChangedMeanwhile
	}
	if record != nil {
		if err := record(digest); err != nil {
			return "", false, err
		}
	}
	s.mu.Lock()
	s.policy, s.digest = p, digest
	s.mu.Unlock()
	s.endNotAllowed()
	return digest, true, nil
}

// New returns a Server that runs the commands policy allows, confined to
// mapper's workspace. The policy is required so that no Server can run
// commands unchecked by accident.
func New(mapper *workspace.Mapper, policy Policy, log *slog.Logger, opts ...Option) *Server {
	if policy == nil {
		panic("daemon: nil Policy")
	}
	// No Option reads or sets mapper or policy, so they may be set after
	// the options are applied.
	s := newServer(log, opts)
	s.mapper, s.policy = mapper, policy
	// After the options, so that WithMountCheck, WithApprovals and
	// WithWarnings work in any order. A hub checks no mounts itself: its
	// mount check keeps the results its request processes forward (see
	// handleRelay).
	if s.isHub() {
		s.hubMount = &mountState{log: s.log, approvals: s.approvals, warnings: s.warnings}
		s.mount = s.hubMount
	} else if s.mountOffHint != nil {
		s.mount = &mountState{log: s.log, approvals: s.approvals, offHint: *s.mountOffHint, warnings: s.warnings, liveCheck: s.mountLiveCheck}
	}
	// After the options too, so that WithHub works before WithApprovals.
	if s.standingFiles != nil && s.approvals != nil {
		s.approvals.standing = s.standingFiles
	}
	if s.isHub() && s.approvals != nil {
		s.approvals.lastID = s.hubAfter
	}
	return s
}

// newServer returns a Server that logs to log, with the defaults every
// Server starts with (timeouts, no running commands, not draining, no mount
// check, the process environment), and applies opts to it. It sets neither
// the mapper nor the policy: New requires them, RefuseRequest serves none.
func newServer(log *slog.Logger, opts []Option) *Server {
	s := &Server{
		log:            log,
		requestTimeout: defaultRequestTimeout, askTimeout: defaultAskTimeout,
		running: map[uint64]protocol.RunningCommand{}, draining: make(chan struct{}),
		mount: noMountCheck{}, environment: ProcessEnvironment(),
	}
	for _, opt := range opts {
		opt(s)
	}
	return s
}

// Serve accepts connections on l until ctx is cancelled, an arm handler
// steps aside, a stop request stops it, or l fails; then it closes l,
// kills running commands and returns once every connection is finished.
// Temporary accept errors (e.g. out of file descriptors) are retried with
// backoff. It returns nil when stopped by cancellation, a step aside or a
// stop request, and the accept error otherwise. A stop request closes l at
// once, before it is confirmed (see Server.stop), and one that drains
// stops Serve once no command runs; a Server stopped by a
// stop request does not Serve again. With WithApprovals it accepts
// approval sessions on the approval socket meanwhile, and closes that
// socket when it stops too; with WithRereadEvery it rereads the rules file
// once it changes meanwhile.
func (s *Server) Serve(ctx context.Context, l net.Listener) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	// The approval socket closes first: `hostrunner up` starts the next
	// daemon once the socket is closed, and that daemon takes the approval
	// socket too.
	closeListeners := func() {
		if s.approvals != nil {
			s.approvals.listener.Close()
		}
		l.Close()
	}
	s.mu.Lock()
	s.stopServe, s.closeListeners = cancel, closeListeners
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		s.stopServe, s.closeListeners = nil, nil
		s.mu.Unlock()
	}()
	stop := contain.AfterFunc(ctx, closeListeners)
	defer stop()

	var (
		wg      sync.WaitGroup
		backoff time.Duration
	)
	if s.approvals != nil {
		contain.GoIn(ctx, &wg, func() {
			if err := s.serveApprovals(ctx, &wg); err != nil {
				s.log.Warn("approval socket failed", "error", err)
			}
		})
	}
	if s.rereadsByItself() {
		contain.GoIn(ctx, &wg, func() { s.watchRules(ctx) })
	}
	for {
		conn, err := l.Accept()
		if err != nil {
			if transport.IsTemporary(err) && ctx.Err() == nil {
				backoff = min(max(2*backoff, 5*time.Millisecond), time.Second)
				s.log.Warn("accept failed, retrying", "error", err, "backoff", backoff)
				select {
				case <-time.After(backoff):
					continue
				case <-ctx.Done():
				}
			}
			if s.isStopping() {
				// The stop closed l before it was confirmed (see
				// Server.stop): it stops Serve once confirmed, a drain
				// once the running commands finish.
				<-ctx.Done()
			}
			stopped := ctx.Err() != nil // cancelled by the caller, a step aside or a stop
			cancel()
			wg.Wait()
			if stopped {
				return nil
			}
			return err
		}
		backoff = 0
		contain.GoIn(ctx, &wg, func() { s.ServeConn(ctx, conn) })
	}
}

// ServeConn serves conn, one connection accepted on the container's
// socket: its opening frame, then a dry run, an approval request (see
// ask) or one command; an arm is refused (see readOpening): only the
// approval socket takes it (see handleSession). It closes conn and
// returns once the request is done, its command finished and the
// goroutines it started for it ended. Serve serves each connection it
// accepts with it; a request process, which serves the one connection its
// activation socket handed it, calls ServeConn on a Server it builds with
// New for that connection. ctx is the
// daemon's: cancelling it, or the client going away, kills the command
// without reporting a result. A panic in the calling goroutine is
// recovered and reported to the client as an internal error; one in a
// goroutine started for the request is contained by ctx's containment, if
// any (see contain.Within). ServeConn serves no
// approval socket, does not reread the rules file by itself and is not
// stopped by a stop request: those come with Serve. With
// WithSessionSocket it first joins the approval session whose hub
// listens on that socket, if one does, which then serves the request
// (see joinSession).
func (s *Server) ServeConn(ctx context.Context, conn net.Conn) {
	daemon := ctx // the daemon's context, which the request's is derived from
	// The goroutines reading conn (see readFrames) end once it is closed
	// and ctx cancelled, below: ServeConn returns after them.
	var reads sync.WaitGroup
	defer reads.Wait()
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	defer conn.Close()
	stop := contain.AfterFunc(ctx, func() { conn.Close() })
	defer stop()

	out := &frameWriter{conn: conn}
	// The cause tells an approved run cancelled for its client from one
	// cancelled for the daemon stopping (see cancelReason).
	x := exchange{daemon: daemon, cancel: func() { cancel(errClientGone) }, conn: conn, out: out, reads: &reads, requester: s.requesterOf(ctx, conn)}
	// logArgs mark in the log every refusal of this connection's request,
	// once its kind is known (a dry run).
	var logArgs []any
	// A bug triggered by one request (e.g. in the policy) must not take the
	// whole daemon down with every other container's session.
	defer func() {
		if r := recover(); r != nil {
			s.reject(out, protocol.ExitHostrunError, "internal error in the hostrunner daemon", fmt.Errorf("panic: %v\n%s", r, debug.Stack()), logArgs...)
		}
	}()
	if s.sessionSocket != "" {
		defer s.joinSession(daemon)()
	}
	_ = conn.SetReadDeadline(time.Now().Add(s.requestTimeout))
	f, err := readOpening(conn)
	_ = conn.SetReadDeadline(time.Time{})
	if err != nil {
		s.reject(out, protocol.ExitHostrunError, err.Error(), err)
		return
	}
	if f.Type == protocol.FrameAsk {
		// A request waiting for an answer is told that the daemon stops
		// before its connection closes: ask closes it itself.
		stop()
		s.ask(ctx, x, f)
		return
	}
	if f.Type == protocol.FrameDryRun {
		logArgs = dryRunLogArgs
	}
	req, err := decodeRequest(f)
	if err != nil {
		s.reject(out, protocol.ExitHostrunError, err.Error(), err, logArgs...)
		return
	}
	if f.Type == protocol.FrameDryRun {
		s.dryRun(daemon, out, x.requester, req)
		return
	}
	s.run(ctx, x, req)
}

// Refusal is how RefuseRequest refuses a request: the client is told Code
// and Message, the log is told Err.
type Refusal struct {
	// Code is the exit code the client gets (see protocol.Error).
	Code int
	// Message is the reason the client is told, which must not reveal
	// host paths.
	Message string
	// Err is the cause, which goes to the log only; it may be nil.
	Err error
}

// RefuseRequest answers conn, the one connection an activation socket
// handed a request process that cannot serve it, with a refusal, as
// ServeConn refuses a request: it reads the opening frame within the
// request timeout (see WithRequestTimeout; the other options, those of
// New, change nothing here), and answers one it cannot take with why, as
// ServeConn does; otherwise it refuses the run, dry run or --ask with the
// Code and Message of r and logs its Err to log, a dry run marked. It
// closes conn before it returns.
func RefuseRequest(conn net.Conn, log *slog.Logger, r Refusal, opts ...Option) {
	s := newServer(log, opts)
	defer conn.Close()
	out := &frameWriter{conn: conn}
	_ = conn.SetReadDeadline(time.Now().Add(s.requestTimeout))
	f, openErr := readOpening(conn)
	_ = conn.SetReadDeadline(time.Time{})
	if openErr != nil {
		s.reject(out, protocol.ExitHostrunError, openErr.Error(), openErr)
		return
	}
	var logArgs []any
	if f.Type == protocol.FrameDryRun {
		logArgs = dryRunLogArgs
	}
	s.reject(out, r.Code, r.Message, r.Err, logArgs...)
}

// dryRunLogArgs mark a dry run's lines in the daemon log.
var dryRunLogArgs = []any{"dry_run", true}

// dryRun answers whether req would start: it runs the same checks as run,
// then looks the program up as starting it would, and releases what the
// checks opened, never starting the command or reading stdin. Like run,
// it makes the per-request mount check as it arrives, before the rules are
// consulted, with the mount requirements of every rule that starts its
// argv (see arrivalRequirements), and again as its last check, once the
// others passed, where a run would check right before its start, with the
// mount requirements of the rules it was prepared as (see
// mountChecker.requestRefusal and prepared.startRequirements); who is the
// requester its refusals are worded for, as a run's are. The answer
// carries the warning of the daemon (see pendingAllowWarning).
func (s *Server) dryRun(ctx context.Context, out *frameWriter, who requester, req protocol.Request) {
	if s.mountRefused(ctx, who, s.arrivalRequirements(req.Argv), s.rejecter(out, dryRunLogArgs...)) {
		return
	}
	p, r := s.prepare(ctx, req, true)
	if r == nil {
		r = lookupStart(s.environment, p, req)
	}
	if r != nil {
		r = s.withAskHint(ctx, req, r)
		s.reject(out, r.code, r.message, r.err, dryRunLogArgs...)
		return
	}
	p.close()
	if s.mountRefused(ctx, who, p.startRequirements(), s.rejecter(out, dryRunLogArgs...)) {
		return
	}
	s.log.Info("dry run allowed", append(append(p.logArgs(req), "rule", p.rule), dryRunLogArgs...)...)
	_ = out.writeJSON(protocol.FrameAllowed, protocol.Allowed{Rule: p.rule, Dir: p.fixedDir, Secrets: p.secrets, Mounts: p.mountReport, Approval: p.approval, Warning: s.pendingAllowWarning()})
}

// arm handles FrameArm from `hostrunner up`, which reaches the daemon on
// its approval socket only (see handleSession). When the handler steps
// aside, the answer is written before Serve is stopped, since stopping
// closes every connection. The change the arm reports not allowed
// (protocol.Arm.NotAllowed) replaces the one an earlier arm reported, and
// an arm without one ends it (see pendingChanges); it is logged with its
// digest and whether its settings differ from the daemon's, and the
// session serving the daemon is told of it unless it was told of it
// already, or the allow store allows it by now (see noticeChanges). A hub
// (see WithHub) only answers: it serves no container, so there is nothing
// to arm. It records no change not allowed, tells its session nothing,
// does not call the arm handler and keeps serving; its answer is marked
// as a hub's (protocol.Armed.Hub), so that up does not take it for a
// daemon.
func (s *Server) arm(out *frameWriter, f protocol.Frame) {
	var a protocol.Arm
	if err := protocol.DecodeJSON(f, &a); err != nil {
		s.reject(out, protocol.ExitHostrunError, err.Error(), err)
		return
	}
	if s.isHub() {
		s.log.Info("armed by hostrunner up: a hub, nothing to arm")
		_ = out.writeJSON(protocol.FrameArmed, protocol.Armed{Version: protocol.Version, Hub: true})
		return
	}
	var na *protocol.ArmNotAllowed
	if a.NotAllowed != nil {
		c := *a.NotAllowed
		na = &c
	}
	s.armMu.Lock()
	s.armNotAllowed = na
	s.armMu.Unlock()
	stepAside := s.onArm != nil && s.onArm(a, s.rulesDigest())
	s.log.Info("armed by hostrunner up", "step_aside", stepAside)
	if na != nil {
		s.log.Warn("hostrunner up reported a change not allowed: the daemon keeps the old rules and settings until `"+protocol.AllowCommand+"`",
			"digest", na.Digest, "settings_differ", !maps.Equal(na.Settings, s.settings))
	}
	s.noticeChanges()
	_ = out.writeJSON(protocol.FrameArmed, protocol.Armed{Version: protocol.Version, Restart: stepAside})
	if stepAside {
		s.mu.Lock()
		stop := s.stopServe
		s.stopServe = nil
		s.mu.Unlock()
		if stop != nil {
			stop()
		}
	}
}

// prepared is a command that passed every check before its start: what
// starting it needs. Its owner calls close once it is done with it.
type prepared struct {
	rule     string     // the command of the rule that allowed it
	fixedDir string     // the rule's fixed directory, cleaned; "" if none
	dir      *os.File   // the working directory, opened
	hostPath string     // dir's real path on the host
	argv     []string   // argv to run: path: open arguments replaced, injection placed
	files    []*os.File // path: open, then injected files: the command's descriptors 3, 4, …
	env      []string   // injected NAME=value variables over the daemon's
	secrets  []string   // names of the secrets injected, for the log
	masked   []string   // their values, masked in the command's output
	// mountRequirements are the mount requirements of every rule that starts
	// the command (rules.Allowed.Mounts), which the check right before the
	// start, or a dry run's last check, checks (see startRequirements);
	// mountReport are the same, for a dry run's answer.
	mountRequirements []rules.MountRequirement
	mountReport       []protocol.MountRequirement
	// pathFailures are the arguments that failed their path checks and are
	// passed as given, as the passes allowed (see prepareAllowed).
	pathFailures []pathFailure
	// approval is the kind of approval that lets the command through,
	// ScopeStanding or ScopeSession; "" when the rules do.
	approval protocol.Scope
}

// close releases the daemon's copies of the directory and of the files
// the command has not inherited yet.
func (p *prepared) close() {
	p.dir.Close()
	closeAll(p.files)
}

// startRequirements returns the mount requirements of every rule that
// started the command p, the rule that allowed or approved it and the
// shorter rules it inherits them from, grouped by the rule that declares
// them, all from the rules.Allowed p was prepared from: a reread since
// cannot pair a rule with requirements of another policy. It is for the
// check right before the start and a dry run's last check (see
// arrivalRequirements for the check as a request arrives).
func (p *prepared) startRequirements() []ruleRequirements {
	return requirementsByRule(p.mountRequirements)
}

// logArgs describe the command p prepared for req in the daemon log: the
// argv the container sent, never the argv run, which holds the secrets'
// values, and the names of the secrets injected.
func (p *prepared) logArgs(req protocol.Request) []any {
	args := []any{"argv", req.Argv, "dir", p.hostPath}
	if len(p.secrets) > 0 {
		args = append(args, "secrets", p.secrets)
	}
	if p.approval != "" {
		args = append(args, "approved", string(p.approval))
	}
	return args
}

// refusal is why a command may not start: the exit code and message for
// the client, which must not reveal host paths, and the error, with host
// paths, for the daemon log.
type refusal struct {
	code    int
	message string
	err     error
}

// prepare runs the checks req has to pass before its command may start.
// The rules are checked first, so a denied command is reported as such
// whatever its directories; the path checks they ask for come after the
// mirrored directory is open, since paths are resolved from it. The
// mirrored directory has to be inside the workspace even for a rule with a
// fixed directory, which is opened last and replaces it as the working
// directory. The secrets are obtained once every check has passed, and the
// rule's injection is placed in the argv to run; for a dry run they are
// only checked (see secretSources.check), and the argv is the container's. On
// refusal nothing is left open. A secret's command source runs under ctx,
// which is the daemon's context (see exchange), not a request's.
//
// A standing or session approval for req lets it through what the rules
// refuse, as the rule that refused it would run it, and passes as given
// the path failures the human saw when granting it.
func (s *Server) prepare(ctx context.Context, req protocol.Request, dryRun bool) (*prepared, *refusal) {
	allowed, err := s.rules().Check(req.Argv)
	held := s.approvals.approvalFor(req)
	// byApproval: the rules refuse req, and its approval overrides them.
	byApproval := false
	if err != nil {
		d, ok := rules.ApprovableDenial(err)
		if held == nil || !ok {
			return nil, &refusal{protocol.ExitRejected, err.Error(), err}
		}
		allowed, byApproval = d.Approved, true
	}
	var passes pathPasses
	if held != nil {
		passes = held.passes
	}
	p, r := s.prepareAllowed(ctx, req, allowed, dryRun, passes)
	if p != nil && held != nil && (byApproval || len(p.pathFailures) > 0) {
		p.approval = held.kind()
	}
	return p, r
}

// prepareAllowed runs the checks after the rules for req, a command the
// rules allowed, or a human approved, as allowed describes: its working
// directory, path checks, fixed directory and secrets (see prepare). A
// path failure that passes.pass lets through does not refuse it: the
// argument is passed as given, and the failure is in pathFailures.
func (s *Server) prepareAllowed(ctx context.Context, req protocol.Request, allowed rules.Allowed, dryRun bool, passes pathPasses) (*prepared, *refusal) {
	var err error
	p := &prepared{rule: allowed.Rule, fixedDir: allowed.Dir, secrets: allowed.SecretNames(),
		mountRequirements: allowed.Mounts, mountReport: allowed.MountRequirementsReport()}
	if p.dir, p.hostPath, err = s.mapper.Open(req.Cwd); err != nil {
		return nil, &refusal{protocol.ExitRejected, cwdMessage(req.Cwd, err), err}
	}
	// From here on, a refusal releases what p holds so far.
	refuse := func(code int, message string, err error) (*prepared, *refusal) {
		p.close()
		return nil, &refusal{code, message, err}
	}
	var message string
	if p.argv, p.files, p.pathFailures, message, err = s.openPaths(req.Argv, allowed.Paths, p.hostPath, passes); err != nil {
		return refuse(protocol.ExitRejected, message, err)
	}
	if allowed.Dir != "" {
		// The mirrored directory was only needed to resolve the paths.
		p.dir.Close()
		if p.dir, p.hostPath, err = s.mapper.OpenFixed(allowed.Dir); err != nil {
			return refuse(protocol.ExitRejected, fixedMessage(allowed.Dir, err), err)
		}
	}
	sources := secretSources{s.environment, p.dir, p.hostPath}
	if dryRun {
		// Nothing is obtained, run or created: the sources are only
		// checked, and the argv is not assembled, which needs the values.
		if r := sources.check(allowed.Secrets); r != nil {
			return refuse(r.code, r.message, r.err)
		}
		return p, nil
	}
	// The workspace's path is plain text, not a secret: secretValues masks
	// the secrets only.
	values := rules.Values{rules.HostWorkspace: s.mapper.HostRoot()}
	if r := sources.obtain(ctx, allowed.Secrets, values); r != nil {
		return refuse(r.code, r.message, r.err)
	}
	if p.files, err = injectFiles(allowed.Inject.Files, values, p.files); err != nil {
		return refuse(protocol.ExitHostrunError, "cannot create the files the rule hands the command", err)
	}
	if p.argv, err = allowed.Assemble(p.argv, values); err != nil {
		return refuse(protocol.ExitHostrunError, err.Error(), err)
	}
	p.env = allowed.Environment(values)
	p.masked = secretValues(allowed.Secrets, values)
	return p, nil
}

// exchange is the connection a request is served on: conn, out, where
// its frames go, and cancel, which ends the request early. daemon is the
// context of the daemon (see Serve), which what runs for the request
// before its command starts, a secret's command source, runs under: it
// ends with the daemon, not with the request. reads counts the
// goroutines reading conn (see readFrames), which ServeConn waits for.
// requester identifies the armed container conn comes from, for the
// refusals of a failed mount check (see WithRequester); nil identifies
// none.
type exchange struct {
	daemon    context.Context
	cancel    context.CancelFunc
	conn      net.Conn
	out       *frameWriter
	reads     *sync.WaitGroup
	requester requester
}

// run executes req on x if it passes prepare; x.cancel stops it early. The
// initial credit it sends once the command started carries the warning of
// the daemon (see pendingAllowWarning).
func (s *Server) run(ctx context.Context, x exchange, req protocol.Request) {
	if s.mountRefused(x.daemon, x.requester, s.arrivalRequirements(req.Argv), s.rejecter(x.out)) {
		return
	}
	p, r := s.prepare(x.daemon, req, false)
	if r != nil {
		r = s.withAskHint(x.daemon, req, r)
		s.reject(x.out, r.code, r.message, r.err)
		return
	}
	s.startUnasked(ctx, x, req, p)
}

// startUnasked starts p, the prepared command of req, on x, reading the
// client's frames from its connection, when no human is asked about it:
// the rules allow it, or a standing or session approval lets it through,
// a repeat, which is an approved run (see approvals.startRepeat).
func (s *Server) startUnasked(ctx context.Context, x exchange, req protocol.Request, p *prepared) {
	s.start(ctx, x, startArgs{
		req:  req,
		p:    p,
		next: func() (protocol.Frame, error) { return protocol.ReadFrame(x.conn) },
		run:  s.approvals.startRepeat(req, p),
	})
}

// frameSource returns the client's next frame, or an error once the
// connection ends.
type frameSource func() (protocol.Frame, error)

// startArgs is the request start runs and how.
type startArgs struct {
	req  protocol.Request
	p    *prepared   // the prepared command of req
	next frameSource // where the client's frames come from
	// run is the approved run req is, whose session start tells the output
	// and how the run ended, also when it does not start; nil for a
	// command the rules allowed.
	run *approvedRun
	// approvalID is the number the log names the request a human just
	// approved by (see approvalRequest.logID); 0 for a command no human
	// was asked about.
	approvalID uint64
	// passed, when not nil, is called once every check has passed, right
	// before the command starts, so that nothing it grants outlives a
	// request refused before then.
	passed  func()
	logArgs []any // slog key-value pairs for its log lines
}

// start runs a.p, the prepared command of a.req, on x: it streams stdio,
// reading the client's frames from a.next, and reports the exit code;
// x.cancel stops it early. Right before the command starts, after every
// other check, it makes the request's per-request mount check with a.p's
// mount requirements (see mountChecker.requestRefusal and
// prepared.startRequirements), refusing it on failure as a request from
// x.requester. For a.run it tells
// the session serving the daemon the output and how the run ended, also
// when it does not start, and it calls a.passed (see startArgs).
func (s *Server) start(ctx context.Context, x exchange, a startArgs) {
	req, p, run := a.req, a.p, a.run
	// The command inherits the files; the daemon's copies go once it has
	// started (p.files is cleared then), or with the request on failure.
	defer p.close()

	// A stop lists it as running, as the human asked it; a draining daemon
	// starts nothing new.
	key, ok := s.track(req)
	if !ok {
		s.rejectRun(x.out, run, *drainingRefusal(), drainingMessage)
		return
	}
	defer s.untrack(key)

	// The mounts are checked again right before the start, after every
	// other check and the secrets, so that what the container could write
	// meanwhile is not missed; with the requirements of the rules p was
	// prepared as, whatever a reread since serves.
	refused := s.mountRefused(x.daemon, x.requester, p.startRequirements(), func(r *refusal) {
		if a.approvalID != 0 {
			// A run a human just approved is refused as a new request
			// would be; a check the daemon's stop cut short did not
			// fail.
			reason := endedMountCheck
			if errors.Is(r.err, errDraining) {
				reason = endedDraining
			}
			s.log.Info("approval not run", "approval_id", a.approvalID, "reason", string(reason))
		}
		s.rejectRun(x.out, run, *r, r.message)
	})
	if refused {
		return
	}

	cmd := s.command(ctx, p, x.out)
	if run != nil {
		// The session gets what the container gets: the masked output.
		cmd.Stdout, cmd.Stderr = runTee{w: cmd.Stdout, run: run}, runTee{w: cmd.Stderr, run: run, stderr: true}
	}
	stdout, stderr := newMaskWriter(cmd.Stdout, p.masked), newMaskWriter(cmd.Stderr, p.masked)
	cmd.Stdout, cmd.Stderr = contain.Writer(ctx, stdout), contain.Writer(ctx, stderr)
	cmd.ExtraFiles = p.files
	stdin, err := cmd.StdinPipe()
	if err != nil {
		r := refusal{protocol.ExitHostrunError, "cannot start the command", err}
		s.rejectRun(x.out, run, r, r.message)
		return
	}
	if a.passed != nil {
		a.passed()
	}
	if err := cmd.Start(); err != nil {
		code, message := startFailure(req.Argv[0], err)
		if ctx.Err() != nil {
			// Cancelled before it could start (cmd.Start fails then): the
			// run was cancelled; the container gets the failure all the
			// same.
			run.cancelled(ctx)
			s.reject(x.out, code, message, err)
			return
		}
		r := refusal{code, message, err}
		s.rejectRun(x.out, run, r, r.message)
		return
	}
	closeAll(p.files)
	p.files = nil

	queue := newStdinQueue(protocol.StdinWindow)
	var streams sync.WaitGroup
	contain.GoIn(ctx, &streams, func() {
		if err := readClient(a.next, queue); err != nil {
			s.reject(x.out, protocol.ExitHostrunError, err.Error(), err)
		}
		// The client is gone or broke the protocol: nobody is left to
		// receive the result, so stop the command.
		x.cancel()
	})
	contain.GoIn(ctx, &streams, func() { feedStdin(queue, stdin, x.out) })
	_ = x.out.writeJSON(protocol.FrameStdinCredit, protocol.Credit{Bytes: protocol.StdinWindow, Warning: s.pendingAllowWarning()})

	waitErr := cmd.Wait()
	// The output is complete: what a mask held back can go now.
	_ = stdout.Flush()
	_ = stderr.Flush()
	if ctx.Err() == nil {
		code := exitCode(cmd.ProcessState)
		s.log.Info("command finished", append(append(p.logArgs(req), a.logArgs...), "code", code, "wait_error", waitErr)...)
		_ = x.out.writeJSON(protocol.FrameExit, protocol.Exit{Code: code})
		run.exited(code)
	} else {
		s.log.Info("command cancelled", append(p.logArgs(req), a.logArgs...)...)
		run.cancelled(ctx)
	}
	x.conn.Close()
	streams.Wait()
}

// mountRefused makes the per-request mount check of a request from who
// under ctx, with rrs, the mount requirements of every rule that starts it
// (see mountChecker.requestRefusal) and, when it refuses the request,
// refuses it through refuse. It reports whether it refused.
func (s *Server) mountRefused(ctx context.Context, who requester, rrs []ruleRequirements, refuse func(r *refusal)) bool {
	r := s.mount.requestRefusal(ctx, who, rrs)
	if r != nil {
		refuse(r)
	}
	return r != nil
}

// arrivalRequirements returns the mount requirements of every rule that
// starts argv in the rules served now, grouped by the rule that declares
// them, for the check of a request as it arrives: those of their Allowed
// when they allow it, or of the Denial's Approved when they refuse it,
// none when no rule starts it (see prepared.startRequirements for the
// check right before the start).
func (s *Server) arrivalRequirements(argv []string) []ruleRequirements {
	allowed, err := s.rules().Check(argv)
	if err != nil {
		d, ok := errors.AsType[*rules.Denial](err)
		if !ok {
			return nil
		}
		allowed = d.Approved
	}
	return requirementsByRule(allowed.Mounts)
}

// rejecter returns the function that rejects a request on out as the
// refusal it is given says, logArgs going to the log (see reject).
func (s *Server) rejecter(out *frameWriter, logArgs ...any) func(r *refusal) {
	return func(r *refusal) { s.reject(out, r.code, r.message, r.err, logArgs...) }
}

// rejectRun rejects the command of run, an approved run (nil for one the
// rules allowed), as r says, and ends run as not started for why, as the
// session shows it.
func (s *Server) rejectRun(out *frameWriter, run *approvedRun, r refusal, why string) {
	run.failed(r.code, why)
	s.reject(out, r.code, r.message, r.err)
}

// reject reports a command that could not run. The client gets message,
// which must not reveal host paths, and the warning of the daemon (see
// pendingAllowWarning); the full err, and logArgs (slog key-value pairs),
// go to the daemon log.
func (s *Server) reject(out *frameWriter, code int, message string, err error, logArgs ...any) {
	s.log.Warn("request rejected", append([]any{"code", code, "error", err}, logArgs...)...)
	_ = out.writeJSON(protocol.FrameError, protocol.Error{Code: code, Message: message, Warning: s.pendingAllowWarning()})
}

// pendingAllowWarning returns the warning the daemon gives a hostrun
// client in the first answer of an exchange (the initial credit, waiting,
// allowed or error frame; see protocol.Credit), computed as the frame is
// written; "" when there is none. It joins, with "; ", the texts of the
// changes not allowed pending (see pendingChanges): of the refusal of the
// rules file's content, then of the change the last arm reported, so it
// names what the session serving the daemon is told of.
func (s *Server) pendingAllowWarning() string {
	var texts []string
	for _, n := range s.pendingChanges() {
		texts = append(texts, n.Text())
	}
	return strings.Join(texts, "; ")
}

// cwdMessage describes a failed cwd mapping in container terms only.
func cwdMessage(cwd string, err error) string {
	if errors.Is(err, workspace.ErrOutsideWorkspace) {
		return fmt.Sprintf("working directory %s is outside the workspace", cwd)
	}
	return fmt.Sprintf("working directory %s is not available on the host", cwd)
}

// fixedMessage describes why the fixed directory dir, the rules file's path
// cleaned, is refused. The container reads the rules file, so naming dir
// reveals nothing; where it leads on the host is left to the daemon log.
func fixedMessage(dir string, err error) string {
	var reason string
	switch {
	case errors.Is(err, fs.ErrNotExist):
		reason = "does not exist"
	case errors.Is(err, syscall.ENOTDIR):
		reason = "is not a directory"
	case errors.Is(err, workspace.ErrInsideWorkspace):
		reason = "is inside the workspace"
	default:
		reason = "cannot be opened on the host"
	}
	return fmt.Sprintf("fixed directory %s %s", dir, reason)
}

// openPaths performs the path checks the policy asked for on argv, whose
// working directory is the host directory dirPath. It returns the argv to
// run and the files to hand to the command as its descriptors 3, 4, …; the
// caller closes the files, which it gets on failure too. A failed check
// returns a message for the client, in container terms only, and an error
// with host paths for the daemon log. A failure that passes.pass lets
// through refuses nothing: the argument is passed as given, and its
// failure returned.
//
// A PathModeCheck argument is opened to check it and closed again; the
// program gets it as given. A PathModeOpen argument stays open and is
// replaced with the /proc/self/fd path of the descriptor the program
// inherits, keeping the part of its token before the path (--file=, -f).
func (s *Server) openPaths(argv []string, paths []rules.PathArg, dirPath string, passes pathPasses) ([]string, []*os.File, []pathFailure, string, error) {
	if len(paths) == 0 {
		return argv, nil, nil, "", nil
	}
	runArgv := slices.Clone(argv)
	var files []*os.File
	var failed []pathFailure
	for _, p := range paths {
		name := argv[p.Index][len(p.Prefix):]
		f, err := s.mapper.OpenFile(dirPath, name)
		if err != nil && passes.pass(p.Index, pathMessage(name, err)) {
			failed = append(failed, pathFailure{p.Index, pathMessage(name, err)})
			continue
		}
		if err != nil {
			return nil, files, nil, pathMessage(name, err), err
		}
		if p.Mode != rules.PathModeOpen {
			f.Close()
			continue
		}
		// ExtraFiles[i] becomes descriptor 3+i in the command.
		runArgv[p.Index] = fmt.Sprintf("%s/proc/self/fd/%d", p.Prefix, 3+len(files))
		files = append(files, f)
	}
	return runArgv, files, failed, "", nil
}

// pathFailure is an argument that failed its path check: its argv index,
// and why, for the client.
type pathFailure struct {
	index   int
	message string
}

// pathPasses says which failed path checks are passed as given rather than
// refusing the command. The zero value passes none.
type pathPasses struct {
	// all passes every failure: they are collected to ask a human about.
	all bool
	// seen passes, by argv index, the failure a human saw and approved,
	// for that reason only: the same argument failing otherwise (a file
	// swapped for a symlink since) is refused.
	seen map[int]string
}

// pass reports whether the failure of the argument at argv index i, for
// message, is passed as given.
func (pp pathPasses) pass(i int, message string) bool {
	return pp.all || pp.seen[i] != "" && pp.seen[i] == message
}

// seenPaths passes the failures a human saw and approved.
func seenPaths(failures []pathFailure) pathPasses {
	seen := make(map[int]string, len(failures))
	for _, f := range failures {
		seen[f.index] = f.message
	}
	return pathPasses{seen: seen}
}

// closeAll closes the daemon's copies of the files openPaths opened. Close
// errors are ignored: the files were opened read-only, so nothing is lost.
func closeAll(files []*os.File) {
	for _, f := range files {
		f.Close()
	}
}

// pathMessage describes why the argument name is not a workspace file, in
// container terms only.
func pathMessage(name string, err error) string {
	var reason string
	switch {
	case errors.Is(err, workspace.ErrEmptyPath):
		reason = "it is empty"
	case errors.Is(err, workspace.ErrAbsolutePath):
		reason = "it is an absolute path"
	case errors.Is(err, fs.ErrNotExist):
		reason = "it does not exist"
	case errors.Is(err, workspace.ErrNotRegularFile):
		reason = "it is not a regular file"
	case errors.Is(err, workspace.ErrOutsideWorkspace):
		reason = "it leads outside the workspace"
	default:
		reason = "it cannot be opened on the host"
	}
	return fmt.Sprintf("argument %q is not a workspace file: %s", name, reason)
}

// readOpening reads the opening frame of a connection to the container's
// socket (FrameRequest, FrameDryRun or FrameAsk) and checks its protocol
// version before anything else (see checkVersion). A request whose JSON
// would decode with U+FFFD in place of what its client wrote is refused
// next (errNotUTF8). FrameArm is refused (errArmOnContainerSocket): the
// container reaches this socket, and an arm from it could forge or end
// the warning of a change not allowed, put the mount check back to
// pending or make the daemon step aside. Every other frame, the approval
// socket's included, is refused.
func readOpening(conn net.Conn) (protocol.Frame, error) {
	f, err := protocol.ReadFrame(conn)
	if err != nil {
		return f, fmt.Errorf("read request: %w", err)
	}
	switch f.Type {
	case protocol.FrameRequest, protocol.FrameDryRun, protocol.FrameAsk:
	case protocol.FrameArm:
		return f, errArmOnContainerSocket
	default:
		return f, fmt.Errorf("expected a request frame, got type %d", f.Type)
	}
	if err := checkVersion(f); err != nil {
		return f, err
	}
	if !protocol.DecodesLosslessly(f.Payload) {
		return f, errNotUTF8
	}
	return f, nil
}

// errArmOnContainerSocket refuses an arm on the container's socket: only
// the approval socket, which only the host reaches, takes one.
var errArmOnContainerSocket = errors.New("an arm is taken on the approval socket only, from hostrunner up on the host")

// checkVersion checks the protocol version of f, a request or an arm,
// before anything else is decoded, so a frame shaped by a newer protocol
// is reported as a version mismatch rather than a decoding error.
func checkVersion(f protocol.Frame) error {
	var header struct {
		Version int `json:"version"`
	}
	if err := protocol.DecodeJSON(f, &header); err != nil {
		return err
	}
	if header.Version != protocol.Version {
		return fmt.Errorf("protocol version mismatch: client %d, daemon %d", header.Version, protocol.Version)
	}
	return nil
}

// errNotUTF8 refuses a request that would decode to another argv or
// current directory than its client wrote (see protocol.DecodesLosslessly).
var errNotUTF8 = errors.New("the request is not valid UTF-8: arguments and the current directory must be valid UTF-8")

// decodeRequest decodes and validates a FrameRequest or FrameDryRun.
func decodeRequest(f protocol.Frame) (protocol.Request, error) {
	var req protocol.Request
	if err := protocol.DecodeJSON(f, &req); err != nil {
		return req, err
	}
	if len(req.Argv) == 0 {
		return req, errors.New("empty command")
	}
	return req, nil
}

// fdPath names the open directory dir in the daemon's /proc, so a
// command started in it, or a path resolved from it, gets that directory
// even if the container swaps a symlink into its path later. A child keeps
// the path valid only until exec, as it inherits the descriptor until then.
func fdPath(dir *os.File) string {
	return fmt.Sprintf("/proc/self/fd/%d", dir.Fd())
}

// command prepares p's argv to run in the daemon's environment, which
// finds its program in its PATH (see Environment.command), with the rule's
// injected variables over the environment (see Environment.with), its
// output streamed to out.
func (s *Server) command(ctx context.Context, p *prepared, out *frameWriter) *exec.Cmd {
	cmd := inDirectory(s.environment.command(ctx, p.argv), p.dir, p.hostPath, s.environment.with(p.env...))
	return streamTo(cmd, out)
}

// inDirectory makes cmd run in the open directory dir, whose real path is
// hostPath, with the environment env, which is complete: nothing comes from
// the container. The child changes into the directory through
// /proc/self/fd (it inherits the descriptor until exec), so a symlink the
// container swaps into the path after the check cannot redirect it; PWD is
// set to hostPath because the /proc path is meaningless once the child
// runs. The command gets its own process group so cancellation also kills
// whatever it spawned (e.g. git's ssh).
func inDirectory(cmd *exec.Cmd, dir *os.File, hostPath string, env []string) *exec.Cmd {
	cmd.Dir = fdPath(dir)
	cmd.Env = commandEnv(env, hostPath)
	procgroup.InOwnGroup(cmd)
	return cmd
}

// streamTo has the output of cmd streamed to out, as frames.
func streamTo(cmd *exec.Cmd, out *frameWriter) *exec.Cmd {
	cmd.Stdout = streamWriter{out: out, frame: protocol.FrameStdout}
	cmd.Stderr = streamWriter{out: out, frame: protocol.FrameStderr}
	return cmd
}

// commandEnv is env, the environment of a command, or of a secret's
// command source, with PWD set to hostPath, the real path of the directory
// it runs in.
func commandEnv(env []string, hostPath string) []string {
	return withEntries(env, "PWD="+hostPath)
}

// xOK is access(2)'s X_OK, which package syscall does not export.
const xOK = 0x1

// lookupStart looks the program of p, prepared for req, up as starting it
// would (see lookupProgram). On failure it releases p and returns the
// refusal starting it would get.
func lookupStart(env *Environment, p *prepared, req protocol.Request) *refusal {
	err := lookupProgram(env, p.argv[0], p.dir)
	if err == nil {
		return nil
	}
	p.close()
	code, message := startFailure(req.Argv[0], err)
	return &refusal{code, message, err}
}

// lookupProgram returns the error starting program in the working
// directory dir would fail with, as far as it can be told without
// starting it, so that startFailure classifies both alike. A name is
// looked up in the PATH of env, as Server.command does; a path
// is resolved from dir, as execve does after the child changed into it,
// and must be an executable file: execve refuses a directory with EACCES.
func lookupProgram(env *Environment, program string, dir *os.File) error {
	if !strings.Contains(program, "/") {
		_, err := env.LookPath(program)
		return err
	}
	path := program
	if !filepath.IsAbs(path) {
		path = filepath.Join(fdPath(dir), path)
	}
	return checkExecutable(path)
}

// startFailure classifies why program could not start and describes it
// without host paths.
func startFailure(program string, err error) (int, string) {
	if errors.Is(err, exec.ErrNotFound) || errors.Is(err, fs.ErrNotExist) {
		return protocol.ExitNotFound, fmt.Sprintf("command %s not found on the host", program)
	}
	var errno syscall.Errno
	if errors.As(err, &errno) {
		return protocol.ExitRejected, fmt.Sprintf("cannot run %s: %v", program, errno)
	}
	return protocol.ExitRejected, fmt.Sprintf("cannot run %s", program)
}

// exitCode converts a finished process state to a shell-style exit code:
// 128+N when killed by signal N, the exit status otherwise.
func exitCode(state *os.ProcessState) int {
	if state == nil {
		return protocol.ExitHostrunError
	}
	if ws, ok := state.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
		return 128 + int(ws.Signal())
	}
	return state.ExitCode()
}

// readClient reads the client→daemon stream after the request and queues
// stdin for feedStdin. It never blocks on the command, so a disconnect is
// always noticed. It returns nil when the connection ends and an error when
// the client breaks the protocol. The queue is closed either way.
func readClient(next frameSource, queue *stdinQueue) error {
	defer queue.close()
	for {
		f, err := next()
		if err != nil {
			return nil
		}
		switch f.Type {
		case protocol.FrameStdin:
			if err := queue.push(f.Payload); err != nil {
				return err
			}
		case protocol.FrameStdinClose:
			queue.close()
		default:
			return fmt.Errorf("unexpected frame type %d from the client", f.Type)
		}
	}
}

// feedStdin writes queued stdin to the command and grants the client credit
// for every byte taken off the queue. Bytes the command does not accept
// (it closed stdin or exited) are dropped but still credited, so the client
// is never left waiting. Closing the drained queue closes the command's stdin.
func feedStdin(queue *stdinQueue, stdin io.WriteCloser, out *frameWriter) {
	defer stdin.Close()
	for {
		data, ok := queue.pop()
		if !ok {
			return
		}
		_, _ = stdin.Write(data)
		queue.release(len(data))
		_ = out.writeJSON(protocol.FrameStdinCredit, protocol.Credit{Bytes: len(data)})
	}
}

// Errors a client causes by misusing stdin.
var (
	errStdinOverflow = errors.New("client sent more stdin than it was granted")
	errStdinClosed   = errors.New("client sent stdin after closing it")
)

// stdinQueue buffers stdin between readClient and feedStdin and mirrors the
// client's credit: outstanding counts bytes received but not yet credited
// back. A client that respects its credit never pushes outstanding past
// limit, so doing so is a protocol violation rather than a reason to block.
type stdinQueue struct {
	mu          sync.Mutex
	ready       sync.Cond
	buf         []byte
	outstanding int
	limit       int
	closed      bool
}

// newStdinQueue returns an empty queue that allows limit outstanding bytes.
func newStdinQueue(limit int) *stdinQueue {
	q := &stdinQueue{limit: limit}
	q.ready.L = &q.mu
	return q
}

// push appends p, failing if the queue is closed or p exceeds the credit.
func (q *stdinQueue) push(p []byte) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	switch {
	case q.closed:
		return errStdinClosed
	case q.outstanding+len(p) > q.limit:
		return errStdinOverflow
	}
	q.outstanding += len(p)
	q.buf = append(q.buf, p...)
	q.ready.Signal()
	return nil
}

// pop blocks until data is queued or the queue is closed, and takes all
// queued data. It reports false once the queue is closed and drained.
func (q *stdinQueue) pop() ([]byte, bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	for len(q.buf) == 0 && !q.closed {
		q.ready.Wait()
	}
	if len(q.buf) == 0 {
		return nil, false
	}
	data := q.buf
	q.buf = nil
	return data, true
}

// release returns n bytes of credit once feedStdin has handled them.
func (q *stdinQueue) release(n int) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.outstanding -= n
}

// close marks the end of stdin; queued data is still delivered by pop.
func (q *stdinQueue) close() {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.closed = true
	q.ready.Broadcast()
}

// frameWriter serializes frame writes from the stdout and stderr copiers and
// the final status frame onto one connection. With a timeout, a write the
// peer does not take within it fails instead of blocking the writer;
// tryWrite, for frames a peer may take late or never (an approval
// session's run frames), gives up without failing.
type frameWriter struct {
	mu      sync.Mutex
	conn    net.Conn
	timeout time.Duration // 0: writes may block as long as the peer lets them
	// rest is the end of a frame tryWrite began but the peer did not take
	// in time: it goes out before any other frame, which the stream needs.
	rest []byte
}

// write sends one frame.
func (w *frameWriter) write(f protocol.Frame) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.setDeadline()
	if err := w.finishRest(); err != nil {
		return err
	}
	return protocol.WriteFrame(w.conn, f)
}

// writeJSON sends v as a JSON frame of type t.
func (w *frameWriter) writeJSON(t protocol.FrameType, v any) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.setDeadline()
	if err := w.finishRest(); err != nil {
		return err
	}
	return protocol.WriteJSON(w.conn, t, v)
}

// tryWrite sends buf, one encoded frame, giving the peer d to take it
// instead of w's timeout. A peer that takes none of it in time leaves it
// unsent: sent is false, and err nil. One that takes part of it gets the
// rest before any other frame (see finishRest): that counts as sent. Any
// other error means the connection is gone.
func (w *frameWriter) tryWrite(buf []byte, d time.Duration) (sent bool, err error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	_ = w.conn.SetWriteDeadline(time.Now().Add(d))
	if err := w.finishRest(); err != nil {
		return false, ignoreTimeout(err)
	}
	n, err := w.conn.Write(buf)
	if n > 0 && n < len(buf) {
		w.rest = buf[n:]
	}
	if err != nil {
		return n > 0, ignoreTimeout(err)
	}
	return true, nil
}

// ignoreTimeout returns nil for a write that ran out of time, err
// otherwise.
func ignoreTimeout(err error) error {
	if errors.Is(err, os.ErrDeadlineExceeded) {
		return nil
	}
	return err
}

// finishRest writes the rest of a frame tryWrite left cut short, if any.
// The caller holds w.mu and has set the deadline.
func (w *frameWriter) finishRest() error {
	if len(w.rest) == 0 {
		return nil
	}
	n, err := w.conn.Write(w.rest)
	w.rest = w.rest[n:]
	return err
}

// batch calls f holding w: the frames f sends, a JSON frame of type t
// with v or, for a nil v, one without payload, go out with no other frame
// between them, and frames others write wait until f returns.
func (w *frameWriter) batch(f func(send func(t protocol.FrameType, v any) error) error) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	return f(func(t protocol.FrameType, v any) error {
		w.setDeadline()
		if err := w.finishRest(); err != nil {
			return err
		}
		if v == nil {
			return protocol.WriteFrame(w.conn, protocol.Frame{Type: t})
		}
		return protocol.WriteJSON(w.conn, t, v)
	})
}

// setDeadline bounds the next write by w's timeout or, when w has none,
// lifts any deadline a tryWrite left.
func (w *frameWriter) setDeadline() {
	var deadline time.Time
	if w.timeout > 0 {
		deadline = time.Now().Add(w.timeout)
	}
	_ = w.conn.SetWriteDeadline(deadline)
}

// streamWriter turns a command's output stream into frames of one type,
// splitting writes that exceed protocol.MaxPayload.
type streamWriter struct {
	out   *frameWriter
	frame protocol.FrameType
}

// Write sends p as one or more frames; it fails once the connection is gone.
func (w streamWriter) Write(p []byte) (int, error) {
	for sent := 0; sent < len(p); {
		n := min(len(p)-sent, protocol.MaxPayload)
		if err := w.out.write(protocol.Frame{Type: w.frame, Payload: p[sent : sent+n]}); err != nil {
			return sent, err
		}
		sent += n
	}
	return len(p), nil
}
