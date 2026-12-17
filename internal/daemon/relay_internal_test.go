package daemon

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/kravlab/hostrunner/internal/protocol"
	"github.com/kravlab/hostrunner/internal/rules"
	"github.com/kravlab/hostrunner/internal/transport"
	"github.com/kravlab/hostrunner/internal/workspace"
)

// A Server that is no hub keeps no record of relays (daemonRole): it takes
// no relay, never moves, so awaits no move, and tells no relay of a revoke.
func TestADaemonTakesNoRelayAndNeverMoves(t *testing.T) {
	s := newApprovalsServer(t)
	if s.role.takeRelay(context.Background(), nil, protocol.Frame{Type: protocol.FrameRelay}) {
		t.Fatal("a Server that is no hub took a relay")
	}
	s.role.tellRevoked(1)
	s.role.awaitMoved()
	if s.role.moved() {
		t.Fatal("a Server that is no hub moved")
	}
}

// hubOf returns the role of s, a hub (WithHub).
func hubOf(s *Server) *hub { return s.role.(*hub) }

// unclosedListener is the approval socket of a hub that a test serves
// without accepting: Close, which a move calls, does nothing.
type unclosedListener struct{ net.Listener }

// Close does nothing and reports no error.
func (unclosedListener) Close() error { return nil }

// hubServer returns a hub (WithHub) whose requests are numbered after
// after, its standing file in a directory of its own, served by no
// session.
func hubServer(t *testing.T, after uint64) *Server {
	t.Helper()
	return hubServerLogging(t, after, io.Discard)
}

// hubServerLogging is hubServer logging to log.
func hubServerLogging(t *testing.T, after uint64, log io.Writer) *Server {
	t.Helper()
	mapper, err := workspace.NewMapper(t.TempDir(), "/workspaces/app")
	if err != nil {
		t.Fatal(err)
	}
	p, err := rules.Parse([]byte("rules:\n  - command: echo\n    args: any\n"))
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	standing := StandingFiles{Path: filepath.Join(dir, "standing"), Lock: filepath.Join(dir, "standing.lock")}
	return New(
		mapper,
		p,
		slog.New(slog.NewTextHandler(log, nil)),
		WithApprovals(unclosedListener{}, ""),
		WithHub(standing, after),
	)
}

// A Serve that reaches a hub once its session was taken over, the hub
// moved, is answered as the take over was, FrameMoved with the hub's last
// request number, and nothing else: the session is to listen on the
// approval socket with a hub of its own.
func TestAServeReachingAHubThatMovedIsToldItMoved(t *testing.T) {
	s := hubServer(t, 4)
	old, oldPeer := newSession(t, false)
	collectFrames(oldPeer)
	if why := s.serveSession(old, false); why != "" {
		t.Fatalf("the first session was not served: %s", why)
	}
	taking, takingPeer := newSession(t, false)
	collectFrames(takingPeer)
	if why := s.serveSession(taking, true); why != "" {
		t.Fatalf("the take over was refused: %s", why)
	}

	late, latePeer := newSession(t, false)
	frames := collectFrames(latePeer)
	if why := s.serveSession(late, false); why != "" {
		t.Fatalf("the late Serve was refused: %s", why)
	}
	late.conn.Close()

	got := <-frames
	if len(got) != 1 {
		t.Fatalf("the late session got frames %v, want FrameMoved alone", frameTypes(got))
	}
	if moved := decoded[protocol.Moved](t, got[0], protocol.FrameMoved); moved.LastRequest != 4 {
		t.Fatalf("FrameMoved carried last request %d, want 4", moved.LastRequest)
	}
}

// A take over that reaches a hub once it confirmed a stop does not move
// the hub: the session taking over is answered as a stopping daemon
// answers it, FrameServing, so that it learns the daemon ended as the
// stop closes its connection and waits for the next one, rather than
// FrameMoved for a socket nothing is to listen on; the session taken over
// is told so, as by a daemon.
func TestATakeOverReachingAStoppingHubDoesNotMoveIt(t *testing.T) {
	s := hubServer(t, 4)
	old, oldPeer := newSession(t, false)
	oldFrames := collectFrames(oldPeer)
	if why := s.serveSession(old, false); why != "" {
		t.Fatalf("the first session was not served: %s", why)
	}
	stopper, stopperPeer := newSession(t, false)
	stopped := collectFrames(stopperPeer)
	s.stop(stopper.out, 0, protocol.Stop{})
	stopper.conn.Close()
	if got := frameTypes(<-stopped); len(got) != 1 || got[0] != protocol.FrameStopping {
		t.Fatalf("the stop got frames %v, want FrameStopping alone", got)
	}

	taking, takingPeer := newSession(t, false)
	frames := collectFrames(takingPeer)
	if why := s.serveSession(taking, true); why != "" {
		t.Fatalf("the take over was refused: %s", why)
	}
	taking.conn.Close()
	old.conn.Close()

	if got := frameTypes(<-frames); len(got) == 0 || got[0] != protocol.FrameServing ||
		slices.Contains(got, protocol.FrameMoved) {
		t.Fatalf("the session taking over got frames %v, want FrameServing first and no FrameMoved", got)
	}
	if s.role.moved() {
		t.Fatal("the stopping hub moved")
	}
	if got := frameTypes(<-oldFrames); !slices.Contains(got, protocol.FrameTakenOver) {
		t.Fatalf("the session taken over got frames %v, want FrameTakenOver", got)
	}
}

// A stop reaching a hub while a take over is in progress, which holds
// approvals.takeovers, waits for it: the hub is not stopping and nothing
// is confirmed until the take over is over, so that the hub never moves
// after the stop is confirmed (see hub.takeOver).
func TestAStopReachingAHubWaitsForATakeOverInProgress(t *testing.T) {
	s := hubServer(t, 4)
	stopper, stopperPeer := newSession(t, false)
	stopped := collectFrames(stopperPeer)
	s.approvals.takeovers.Lock()
	returned := make(chan struct{})
	go func() {
		defer close(returned)
		s.stop(stopper.out, 0, protocol.Stop{})
	}()
	select {
	case <-returned:
		s.approvals.takeovers.Unlock()
		t.Fatal("the stop returned while a take over was in progress")
	case <-time.After(100 * time.Millisecond):
	}
	if s.isStopping() {
		s.approvals.takeovers.Unlock()
		t.Fatal("the hub was stopping while a take over was in progress")
	}
	s.approvals.takeovers.Unlock()
	<-returned
	stopper.conn.Close()
	if got := frameTypes(<-stopped); len(got) != 1 || got[0] != protocol.FrameStopping {
		t.Fatalf("the stop got frames %v, want FrameStopping alone", got)
	}
	if !s.isStopping() {
		t.Fatal("the hub was not stopping once the stop was confirmed")
	}
}

// listeningHub returns a hub (WithHub) listening on an approval socket in
// a directory of its own, logging to log, which no ServeApprovals serves,
// and the socket's path; the socket is closed when the test ends.
func listeningHub(t *testing.T, log *bytes.Buffer) (*Server, string) {
	t.Helper()
	socket := filepath.Join(t.TempDir(), "approval.sock")
	l, err := transport.Unix{Path: socket}.Listen()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	mapper, err := workspace.NewMapper(t.TempDir(), "/workspaces/app")
	if err != nil {
		t.Fatal(err)
	}
	p, err := rules.Parse([]byte("rules:\n  - command: echo\n    args: any\n"))
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	standing := StandingFiles{Path: filepath.Join(dir, "standing"), Lock: filepath.Join(dir, "standing.lock")}
	return New(mapper, p, slog.New(slog.NewTextHandler(log, nil)), WithApprovals(l, ""), WithHub(standing, 0)), socket
}

// unixSession returns a session on one end of a connected pair of Unix
// stream sockets, as one the approval socket accepts, and the other end,
// the session's; both are closed when the test ends.
func unixSession(t *testing.T) (*sessionConn, *net.UnixConn) {
	t.Helper()
	fds, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_STREAM|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	var conns [2]*net.UnixConn
	for i, fd := range fds {
		f := os.NewFile(uintptr(fd), "session")
		c, err := net.FileConn(f)
		f.Close()
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { c.Close() })
		conns[i] = c.(*net.UnixConn)
	}
	return &sessionConn{conn: conns[0], out: &frameWriter{conn: conns[0], timeout: sessionWriteTimeout}}, conns[1]
}

// A hub whose session is taken over hands its approval socket to the
// session taking over rather than closing it: FrameMoved says the socket
// follows (protocol.Moved.Listener), and the session receives it, still
// listening at its path, which never lost its socket file; a connection
// dialled before the session takes it up waits and is accepted there.
func TestAHubTakenOverHandsItsApprovalSocketOver(t *testing.T) {
	var log bytes.Buffer
	s, socket := listeningHub(t, &log)
	old, oldPeer := newSession(t, false)
	collectFrames(oldPeer)
	if why := s.serveSession(old, false); why != "" {
		t.Fatalf("the first session was not served: %s", why)
	}
	taking, peer := unixSession(t)
	if why := s.serveSession(taking, true); why != "" {
		t.Fatalf("the take over was refused: %s", why)
	}
	_ = peer.SetDeadline(time.Now().Add(5 * time.Second))
	f, err := protocol.ReadFrame(peer)
	if err != nil {
		t.Fatal(err)
	}
	if moved := decoded[protocol.Moved](t, f, protocol.FrameMoved); !moved.Listener {
		t.Fatalf("FrameMoved %+v does not say the socket follows", moved)
	}
	if _, err := os.Lstat(socket); err != nil {
		t.Fatalf("the approval socket after the take over: %v", err)
	}
	waiting, err := transport.Unix{Path: socket}.Dial(context.Background())
	if err != nil {
		t.Fatalf("dial before the session takes the socket up: %v", err)
	}
	defer waiting.Close()
	l, err := transport.ReceiveListener(peer, socket)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	accepted, err := l.Accept()
	if err != nil {
		t.Fatal(err)
	}
	accepted.Close()
	if bytes.Contains(log.Bytes(), []byte("not handed over")) {
		t.Fatalf("the hub logged a failed hand-over:\n%s", log.String())
	}
}

// A hub whose session taking over went before the hub could hand it the
// approval socket logs it and closes the socket as it did before it
// handed sockets over: the socket file is removed, nothing listens there,
// and the session's own hub listens there anew.
func TestAHubThatCannotHandItsApprovalSocketOverRemovesIt(t *testing.T) {
	var log bytes.Buffer
	s, socket := listeningHub(t, &log)
	old, oldPeer := newSession(t, false)
	collectFrames(oldPeer)
	if why := s.serveSession(old, false); why != "" {
		t.Fatalf("the first session was not served: %s", why)
	}
	taking, peer := unixSession(t)
	peer.Close()
	if why := s.serveSession(taking, true); why != "" {
		t.Fatalf("the take over was refused: %s", why)
	}
	if _, err := os.Lstat(socket); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the approval socket after a failed hand-over: %v, want it removed", err)
	}
	if c, err := (transport.Unix{Path: socket}).Dial(context.Background()); !transport.NothingListens(err) {
		if err == nil {
			c.Close()
		}
		t.Fatalf("dial after a failed hand-over: %v, want nothing listening", err)
	}
	if !bytes.Contains(log.Bytes(), []byte(`msg="approval socket not handed over"`)) {
		t.Fatalf("the hub did not log the failed hand-over:\n%s", log.String())
	}
}

// startRelay has a hub role over a new Server with approvals serve a relay
// from a request process, as a hub serves a connection that opened with
// FrameRelay (see handleRelay), and returns the request process's end of the connection,
// past the FrameHeld that answers it, and a channel closed once the
// relay ends.
func startRelay(t *testing.T) (net.Conn, <-chan struct{}) {
	t.Helper()
	s := newApprovalsServer(t)
	hubEnd, peer := net.Pipe()
	t.Cleanup(func() {
		hubEnd.Close()
		peer.Close()
	})
	opening, err := protocol.ReadFrame(bytes.NewReader(
		encoded(t, protocol.FrameRelay, protocol.Relay{Version: protocol.ApprovalVersion}),
	))
	if err != nil {
		t.Fatal(err)
	}
	c := &sessionConn{conn: hubEnd, out: &frameWriter{conn: hubEnd, timeout: sessionWriteTimeout}}
	ended := make(chan struct{})
	go func() {
		defer close(ended)
		newHub(s, 0).handleRelay(context.Background(), c, opening)
	}()
	_ = peer.SetDeadline(time.Now().Add(5 * time.Second))
	if f, err := protocol.ReadFrame(peer); err != nil || f.Type != protocol.FrameHeld {
		t.Fatalf("the relay's first frame: %v, %v; want FrameHeld", f.Type, err)
	}
	return peer, ended
}

// A frame of a run the hub was not told of (no FrameRunStarted for it) is
// refused, and the relay ends, as other bad input of a request process.
func TestARelayRefusesAFrameOfAnUnknownRun(t *testing.T) {
	tests := []struct {
		name  string
		frame []byte
	}{
		{"its output", encoded(t, protocol.FrameRunOutput, protocol.RunOutput{Run: 7, Data: []byte("x")})},
		{"its end", encoded(t, protocol.FrameRunEnded, protocol.RunEnded{Run: 7})},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			peer, ended := startRelay(t)
			if _, err := peer.Write(tt.frame); err != nil {
				t.Fatal(err)
			}
			f, err := protocol.ReadFrame(peer)
			if err != nil {
				t.Fatalf("the hub's answer: %v; want FrameError", err)
			}
			decoded[protocol.Error](t, f, protocol.FrameError)
			select {
			case <-ended:
			case <-time.After(5 * time.Second):
				t.Fatal("the relay did not end")
			}
		})
	}
}

// servedHub serves a hub (WithHub) on an approval socket in a directory of
// its own until the test ends, and returns it and the socket's path.
func servedHub(t *testing.T) (*Server, string) {
	t.Helper()
	return servedHubLogging(t, io.Discard)
}

// servedHubLogging is servedHub logging to log.
func servedHubLogging(t *testing.T, log io.Writer) (*Server, string) {
	t.Helper()
	socket := filepath.Join(t.TempDir(), "approval.sock")
	l, err := transport.Unix{Path: socket}.Listen()
	if err != nil {
		t.Fatal(err)
	}
	mapper, err := workspace.NewMapper(t.TempDir(), "/workspaces/app")
	if err != nil {
		t.Fatal(err)
	}
	p, err := rules.Parse([]byte("rules:\n  - command: echo\n    args: any\n"))
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	standing := StandingFiles{Path: filepath.Join(dir, "standing"), Lock: filepath.Join(dir, "standing.lock")}
	hub := New(mapper, p, slog.New(slog.NewTextHandler(log, nil)), WithApprovals(l, ""), WithHub(standing, 0))
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = hub.ServeApprovals(ctx)
	}()
	t.Cleanup(func() {
		cancel()
		<-done
	})
	return hub, socket
}

// mountCheckingSession connects to the hub on socket as a session that
// serves it and reads the notice of a failed mount check
// (protocol.Serve.MountCheck), and returns its connection, past
// FrameServing, its frames read within a few seconds.
func mountCheckingSession(t *testing.T, socket string) net.Conn {
	t.Helper()
	conn, err := transport.Unix{Path: socket}.Dial(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	if err := protocol.WriteJSON(
		conn,
		protocol.FrameHello,
		protocol.Hello{Version: protocol.ApprovalVersion},
	); err != nil {
		t.Fatal(err)
	}
	readFrom[protocol.DaemonInfo](t, conn, protocol.FrameDaemonInfo)
	if err := protocol.WriteJSON(conn, protocol.FrameServe, protocol.Serve{MountCheck: true}); err != nil {
		t.Fatal(err)
	}
	if f, err := protocol.ReadFrame(conn); err != nil || f.Type != protocol.FrameServing {
		t.Fatalf("frame %v, err %v; want FrameServing", f.Type, err)
	}
	return conn
}

// relayCheckedRequest has a new request process relaying through hub, on
// socket, serve a request for `echo`, its attach-time mount check passed
// and its per-request check returning protected, the result of its
// protected-path stage, and, when that passes, required, the result of
// its requirements stage for every rule. It returns once the hub has
// taken every result the request process forwarded: the relay is over and
// the hub counted at least one more result (mountState.requestsStarted),
// so that the next request process's results come after them.
func relayCheckedRequest(t *testing.T, hub *Server, socket string, protected, required error) {
	t.Helper()
	check := func(context.Context) (MountRequirementsCheck, error) {
		if protected != nil {
			return nil, protected
		}
		return func([]rules.MountRequirement) error { return required }, nil
	}
	srv := requestProcess(t, socket, WithMountCheck("off", check))
	srv.MountChecked(time.Time{}, nil)
	before := hubOf(hub).mount.requestsStarted.Load()
	client, server := net.Pipe()
	defer client.Close()
	served := make(chan struct{})
	go func() {
		defer close(served)
		srv.ServeConn(context.Background(), server)
	}()
	_ = client.SetDeadline(time.Now().Add(5 * time.Second))
	if err := protocol.WriteJSON(
		client,
		protocol.FrameRequest,
		protocol.Request{Version: protocol.Version, Argv: []string{"echo"}, Cwd: "/workspaces/app"},
	); err != nil {
		t.Fatal(err)
	}
	for {
		f, err := protocol.ReadFrame(client)
		if err != nil {
			t.Fatalf("no status frame: %v", err)
		}
		if f.Type == protocol.FrameExit || f.Type == protocol.FrameError {
			break
		}
	}
	<-served
	deadline := time.Now().Add(5 * time.Second)
	relaysOpen := func() int {
		moves := hubOf(hub).moves
		moves.mu.Lock()
		defer moves.mu.Unlock()
		return len(moves.relays)
	}
	for hubOf(hub).mount.requestsStarted.Load() == before || relaysOpen() > 0 {
		if time.Now().After(deadline) {
			t.Fatal("the hub did not take the request process's results")
		}
		time.Sleep(time.Millisecond)
	}
}

// nextMountNotice returns the notice of a failed mount check that the
// session on conn reads next.
func nextMountNotice(t *testing.T, conn net.Conn) protocol.MountCheckFailed {
	t.Helper()
	return readFrom[protocol.MountCheckFailed](t, conn, protocol.FrameMountCheckFailed)
}

// The per-request mount checks of the request processes reach the hub,
// which tells its session of a failure as a daemon tells it of its own:
// once per path and reason, however many request processes it refuses,
// whatever else the error says, and again for another path.
func TestAHubTellsItsSessionOfARequestFailureOncePerPathAndReason(t *testing.T) {
	hub, socket := servedHub(t)
	session := mountCheckingSession(t, socket)
	first := writableAt("/host/app/.devcontainer")
	same := writableAt("/host/app/elsewhere")
	other := writableAt("/host/app/.devcontainer")
	other.ContainerPath += "/other"

	for _, failure := range []error{first, same, other} {
		relayCheckedRequest(t, hub, socket, failure, nil)
	}

	if got, want := nextMountNotice(t, session), (protocol.MountCheckFailed{Error: first.Error()}); got != want {
		t.Fatalf("the first notice is %+v, want %+v", got, want)
	}
	if got, want := nextMountNotice(t, session), (protocol.MountCheckFailed{Error: other.Error()}); got != want {
		t.Fatalf("the second notice is %+v, want %+v", got, want)
	}
}

// A per-request check that passes in a later request process reaches the
// hub too: the session is told of the same failure again once a check
// passed in between, as a daemon tells it.
func TestAHubTellsItsSessionOfARequestFailureAgainAfterAPass(t *testing.T) {
	hub, socket := servedHub(t)
	session := mountCheckingSession(t, socket)
	failure := writableAt("/host/app/.devcontainer")

	for _, result := range []error{failure, nil, failure} {
		relayCheckedRequest(t, hub, socket, result, nil)
	}

	want := protocol.MountCheckFailed{Error: failure.Error()}
	for i := range 2 {
		if got := nextMountNotice(t, session); got != want {
			t.Fatalf("notice %d is %+v, want %+v", i+1, got, want)
		}
	}
}

// relayWaitsLine is what a hub logs as a relay waits for the hub's first
// session.
const relayWaitsLine = `msg="relay waits for a session to serve the hub"`

// logSignal is a log destination that closes seen once a line holding
// line is written.
type logSignal struct {
	line []byte
	once sync.Once
	seen chan struct{}
}

// newLogSignal returns a logSignal for line.
func newLogSignal(line string) *logSignal {
	return &logSignal{line: []byte(line), seen: make(chan struct{})}
}

// Write closes seen if p holds the line.
func (l *logSignal) Write(p []byte) (int, error) {
	if bytes.Contains(p, l.line) {
		l.once.Do(func() { close(l.seen) })
	}
	return len(p), nil
}

// waitingRelay has hub serve a relay from a request process that waits
// for FrameHeld until deadline, on one end of a connected pair of Unix
// stream sockets, and returns the request process's end, a channel that
// takes the first frame read on it, or nil once reading fails, and one
// closed once the relay ends.
func waitingRelay(
	t *testing.T, hub *Server, deadline time.Time,
) (*net.UnixConn, <-chan *protocol.Frame, <-chan struct{}) {
	t.Helper()
	c, peer := unixSession(t)
	opening, err := protocol.ReadFrame(bytes.NewReader(
		encoded(t, protocol.FrameRelay, protocol.Relay{Version: protocol.ApprovalVersion, Deadline: deadline}),
	))
	if err != nil {
		t.Fatal(err)
	}
	ended := make(chan struct{})
	go func() {
		defer close(ended)
		hubOf(hub).handleRelay(context.Background(), c, opening)
	}()
	first := make(chan *protocol.Frame, 1)
	go func() {
		f, err := protocol.ReadFrame(peer)
		if err != nil {
			first <- nil
			return
		}
		first <- &f
	}()
	t.Cleanup(func() {
		peer.Close()
		<-ended
	})
	return peer, first, ended
}

// A relay that a hub takes before its first session serves it is answered
// once that session serves: FrameHeld says a session serves the hub, so
// that a request with --ask that reached the hub as it started is shown
// rather than refused as served by no session.
func TestARelayTakenBeforeTheHubIsServedIsAnsweredOnceItIs(t *testing.T) {
	waits := newLogSignal(relayWaitsLine)
	hub := hubServerLogging(t, 0, waits)
	_, first, _ := waitingRelay(t, hub, time.Now().Add(time.Minute))
	select {
	case <-waits.seen:
	case f := <-first:
		t.Fatalf("the relay was answered before a session served the hub: %+v", f)
	case <-time.After(5 * time.Second):
		t.Fatal("the relay neither waited nor was answered")
	}
	session, sessionPeer := newSession(t, false)
	collectFrames(sessionPeer)
	if why := hub.serveSession(session, false); why != "" {
		t.Fatalf("the session was not served: %s", why)
	}
	select {
	case f := <-first:
		if f == nil {
			t.Fatal("the relay ended unanswered")
		}
		if held := decoded[protocol.Held](t, *f, protocol.FrameHeld); !held.Served {
			t.Fatalf("FrameHeld %+v once a session served the hub, want it served", held)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the relay was not answered once a session served the hub")
	}
}

// A hub that no session serves answers a relay that waits for it as one
// served by no session before the request process stops waiting for the
// answer (protocol.Relay.Deadline), sessionWriteTimeout ahead, the time
// it gives itself to write the answer, rather than holding the relay past
// it.
func TestARelayAHubIsNotServedForIsAnsweredBeforeItsDeadline(t *testing.T) {
	hub := hubServer(t, 0)
	deadline := time.Now().Add(sessionWriteTimeout + 200*time.Millisecond)
	_, first, _ := waitingRelay(t, hub, deadline)
	select {
	case f := <-first:
		if f == nil {
			t.Fatal("the relay ended unanswered")
		}
		if held := decoded[protocol.Held](t, *f, protocol.FrameHeld); held.Served {
			t.Fatalf("FrameHeld %+v from a hub no session served, want it not served", held)
		}
		if late := time.Since(deadline); late > -sessionWriteTimeout+time.Second {
			t.Fatalf("the relay was answered %v after its deadline, want it within its write time ahead of it", late)
		}
	case <-time.After(sessionWriteTimeout + 5*time.Second):
		t.Fatal("the relay was not answered by its deadline")
	}
}

// A relay whose request process goes while it waits for the hub's first
// session ends then, unanswered, as one that ends once answered, rather
// than holding the hub until its deadline.
func TestARelayWaitingForTheHubsFirstSessionEndsWithItsConnection(t *testing.T) {
	waits := newLogSignal(relayWaitsLine)
	hub := hubServerLogging(t, 0, waits)
	peer, _, ended := waitingRelay(t, hub, time.Now().Add(time.Minute))
	select {
	case <-waits.seen:
	case <-time.After(5 * time.Second):
		t.Fatal("the relay did not wait for the hub's first session")
	}
	peer.Close()
	select {
	case <-ended:
	case <-time.After(5 * time.Second):
		t.Fatal("the relay did not end with its connection")
	}
}

// A request process tells the hub when it stops waiting for its answer to
// a relay (protocol.Relay.Deadline): its timeout from when it opens it.
func TestARelayTellsTheHubWhenItsRequestProcessStopsWaiting(t *testing.T) {
	requestEnd, hubEnd := net.Pipe()
	t.Cleanup(func() {
		requestEnd.Close()
		hubEnd.Close()
	})
	const timeout = time.Minute
	before := time.Now()
	opened := make(chan error, 1)
	go func() {
		_, err := openRelay(context.Background(), requestEnd, timeout)
		opened <- err
	}()
	_ = hubEnd.SetDeadline(time.Now().Add(5 * time.Second))
	rl := readFrom[protocol.Relay](t, hubEnd, protocol.FrameRelay)
	after := time.Now()
	if rl.Deadline.Before(before.Add(timeout)) || rl.Deadline.After(after.Add(timeout)) {
		t.Fatalf(
			"Relay.Deadline %v, want the timeout from the relay's opening, between %v and %v",
			rl.Deadline,
			before.Add(timeout),
			after.Add(timeout),
		)
	}
	if err := protocol.WriteJSON(hubEnd, protocol.FrameHeld, protocol.Held{}); err != nil {
		t.Fatal(err)
	}
	if err := <-opened; err != nil {
		t.Fatal(err)
	}
}

// revokedByTheHubLine is what a request process logs as the hub tells it
// that its session revoked a standing or session approval, as kind says,
// that the request process holds.
func revokedByTheHubLine(kind protocol.Scope) string {
	return `msg="` + string(kind) + ` approval revoked by the hub"`
}

// revokeThroughSession has the session on conn, which serves a hub,
// revoke approval n, and returns once the hub confirmed it (FrameRevoked),
// skipping the frames that come before.
func revokeThroughSession(t *testing.T, conn net.Conn, n uint64) {
	t.Helper()
	if err := protocol.WriteJSON(conn, protocol.FrameRevoke, protocol.Revoke{N: n}); err != nil {
		t.Fatal(err)
	}
	for {
		f, err := protocol.ReadFrame(conn)
		if err != nil {
			t.Fatalf("the session was not answered its revoke: %v", err)
		}
		if f.Type != protocol.FrameRevoked {
			continue
		}
		if r := decoded[protocol.Revoked](t, f, protocol.FrameRevoked); r.N != n || r.Error != "" {
			t.Fatalf("the revoke was answered %+v, want approval %d revoked", r, n)
		}
		return
	}
}

// A request process relayed through a hub holds the approvals the hub
// held as the relay opened (protocol.Held), standing approvals of the
// standing file included: one the hub's session revokes afterwards, while
// the request process has not read its request yet, lets nothing through
// any more there, as it would not in the hub.
func TestARevokedApprovalLetsNothingThroughInARelayedRequestProcess(t *testing.T) {
	for _, kind := range []protocol.Scope{protocol.ScopeSession, protocol.ScopeStanding} {
		t.Run(string(kind), func(t *testing.T) { testARevokedApprovalLetsNothingThrough(t, kind) })
	}
}

// testARevokedApprovalLetsNothingThrough is
// TestARevokedApprovalLetsNothingThroughInARelayedRequestProcess for an
// approval of kind, standing or session.
func testARevokedApprovalLetsNothingThrough(t *testing.T, kind protocol.Scope) {
	hub, socket := servedHub(t)
	session := mountCheckingSession(t, socket)
	var by *sessionConn
	if kind == protocol.ScopeSession {
		by = hub.approvals.servingConn()
	}
	n, ok, err := hub.approvals.grant(echoRequest("echo", "hi"), false, pathPasses{}, by)
	if err != nil || !ok {
		t.Fatalf("the %s approval was not granted: %v", kind, err)
	}
	revoked := newLogSignal(revokedByTheHubLine(kind))
	srv := requestProcessLogging(t, socket, slog.New(slog.NewTextHandler(revoked, nil)))
	client, server := net.Pipe()
	served := make(chan struct{})
	go func() {
		defer close(served)
		srv.ServeConn(context.Background(), server)
	}()
	// Cleanups run last first: the client goes, then the request ends.
	t.Cleanup(func() { <-served })
	t.Cleanup(func() { client.Close() })
	_ = client.SetDeadline(time.Now().Add(5 * time.Second))
	request, err := protocol.EncodeJSON(protocol.FrameRequest, echoRequest("echo", "hi"))
	if err != nil {
		t.Fatal(err)
	}
	// The request process reads its request only once it joined the hub's
	// session (see joinSession): a write on the pipe returns once read.
	if _, err := client.Write(request[:1]); err != nil {
		t.Fatal(err)
	}

	revokeThroughSession(t, session, n)
	select {
	case <-revoked.seen:
	case <-time.After(5 * time.Second):
		t.Error("the request process was not told of the revoke")
	}
	_ = client.SetDeadline(time.Now().Add(5 * time.Second))
	if _, err := client.Write(request[1:]); err != nil {
		t.Fatal(err)
	}
	var last protocol.Frame
	for {
		f, err := protocol.ReadFrame(client)
		if err != nil {
			break
		}
		last = f
	}
	if last.Type != protocol.FrameError {
		t.Fatalf("the request ended with frame %v, want it refused", last.Type)
	}
	if e := decoded[protocol.Error](t, last, protocol.FrameError); e.Code != protocol.ExitRejected {
		t.Fatalf("the request was refused with %+v, want exit %d", e, protocol.ExitRejected)
	}
}

// takeOverHub connects to the hub on socket as a session that takes its
// session over, and returns the approval socket the hub hands it
// (protocol.Moved.Listener), listening still and accepting nothing until
// the test does; it is closed when the test ends.
func takeOverHub(t *testing.T, socket string) net.Listener {
	t.Helper()
	conn, err := transport.Unix{Path: socket}.Dial(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	if err := protocol.WriteJSON(
		conn,
		protocol.FrameHello,
		protocol.Hello{Version: protocol.ApprovalVersion},
	); err != nil {
		t.Fatal(err)
	}
	readFrom[protocol.DaemonInfo](t, conn, protocol.FrameDaemonInfo)
	if err := protocol.WriteJSON(conn, protocol.FrameServe, protocol.Serve{TakeOver: true, MountCheck: true}); err != nil {
		t.Fatal(err)
	}
	if moved := readFrom[protocol.Moved](t, conn, protocol.FrameMoved); !moved.Listener {
		t.Fatalf("FrameMoved %+v does not say the socket follows", moved)
	}
	l, err := transport.ReceiveListener(conn, socket)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	return l
}

// A request process relayed through a hub holds the session approvals of
// the hub's session as the relay opened (protocol.Held); once that
// session is taken over, the hub moved, they end at the hub, and they let
// nothing through in the request process either, also before it rejoins
// the next hub.
func TestASessionApprovalOfASessionTakenOverLetsNothingThroughInARelayedRequestProcess(t *testing.T) {
	hub, socket := servedHub(t)
	mountCheckingSession(t, socket)
	if _, ok, err := hub.approvals.grant(
		echoRequest("echo", "hi"),
		false,
		pathPasses{},
		hub.approvals.servingConn(),
	); err != nil || !ok {
		t.Fatalf("the session approval was not granted: %v", err)
	}
	srv := requestProcess(t, socket)
	client, server := net.Pipe()
	served := make(chan struct{})
	go func() {
		defer close(served)
		srv.ServeConn(context.Background(), server)
	}()
	// The client goes first, then, as cleanups, the next hub's socket and
	// the relay it took, then the request ends.
	t.Cleanup(func() { <-served })
	defer client.Close()
	_ = client.SetDeadline(time.Now().Add(5 * time.Second))
	request, err := protocol.EncodeJSON(protocol.FrameRequest, echoRequest("echo", "hi"))
	if err != nil {
		t.Fatal(err)
	}
	// The request process reads its request only once it joined the hub's
	// session (see joinSession): a write on the pipe returns once read.
	if _, err := client.Write(request[:1]); err != nil {
		t.Fatal(err)
	}

	next := takeOverHub(t, socket)
	// The request process dials the next hub only once it took the move
	// in (see readHub and hubLink.rejoin); the relay it opens there is
	// left unanswered, so that it has not rejoined as it decides.
	rejoining, err := next.Accept()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { rejoining.Close() })
	_ = rejoining.SetDeadline(time.Now().Add(5 * time.Second))
	if f, err := protocol.ReadFrame(rejoining); err != nil || f.Type != protocol.FrameRelay {
		t.Fatalf("frame %v, err %v; want FrameRelay", f.Type, err)
	}
	if _, err := client.Write(request[1:]); err != nil {
		t.Fatal(err)
	}
	// The request process ends the request only once its relay to the
	// next hub is done with (see joinSession): its last frame is read
	// before then.
	var last protocol.Frame
	for last.Type != protocol.FrameExit && last.Type != protocol.FrameError {
		if last, err = protocol.ReadFrame(client); err != nil {
			t.Fatalf("the request was not answered: %v", err)
		}
	}
	if last.Type != protocol.FrameError {
		t.Fatalf("the request ended with frame %v, want it refused", last.Type)
	}
	if e := decoded[protocol.Error](t, last, protocol.FrameError); e.Code != protocol.ExitRejected {
		t.Fatalf("the request was refused with %+v, want exit %d", e, protocol.ExitRejected)
	}
}

// A request process whose hub moved, redialling a next hub that takes its
// relay but holds the answer (FrameHeld), leaves as its request is done
// without waiting for that answer, which may take its whole request
// timeout (see hubLink.rejoin).
func TestARequestProcessRejoiningAHubThatDoesNotAnswerLeavesPromptly(t *testing.T) {
	_, socket := servedHub(t)
	mountCheckingSession(t, socket)
	srv := requestProcess(t, socket, WithRequestTimeout(time.Hour))
	leave := srv.joinSession(context.Background(), socket)

	next := takeOverHub(t, socket)
	rejoining, err := next.Accept()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { rejoining.Close() })
	_ = rejoining.SetDeadline(time.Now().Add(5 * time.Second))
	if f, err := protocol.ReadFrame(rejoining); err != nil || f.Type != protocol.FrameRelay {
		t.Fatalf("frame %v, err %v; want FrameRelay", f.Type, err)
	}
	left := make(chan struct{})
	go func() {
		defer close(left)
		leave()
	}()
	select {
	case <-left:
	case <-time.After(5 * time.Second):
		t.Fatal("the request process did not leave while its relay to the next hub waited for an answer")
	}
}

// A relay being opened ends, unanswered, as its context ends, well before
// its timeout.
func TestARelayOpeningEndsWithItsContext(t *testing.T) {
	requestEnd, hubEnd := net.Pipe()
	t.Cleanup(func() {
		requestEnd.Close()
		hubEnd.Close()
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	opened := make(chan error, 1)
	go func() {
		_, err := openRelay(ctx, requestEnd, time.Hour)
		opened <- err
	}()
	_ = hubEnd.SetDeadline(time.Now().Add(5 * time.Second))
	readFrom[protocol.Relay](t, hubEnd, protocol.FrameRelay)
	cancel()
	select {
	case err := <-opened:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("the relay ended with %v, want it cancelled", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the relay did not end with its context")
	}
}

// A revoke that lands as a hub opens a relay, the held approvals read
// but FrameHeld not yet taken by the request process, reaches the request
// process all the same: FrameHeld, which holds the approval, is followed by
// FrameHeldRevoked, so that the request process ends up not holding it.
func TestARevokeLandingAsARelayOpensReachesTheRequestProcess(t *testing.T) {
	revoked := newLogSignal(`msg="session approval revoked"`)
	hub, socket := servedHubLogging(t, revoked)
	session := mountCheckingSession(t, socket)
	n, ok, err := hub.approvals.grant(echoRequest("echo", "hi"), false, pathPasses{}, hub.approvals.servingConn())
	if err != nil || !ok {
		t.Fatalf("the session approval was not granted: %v", err)
	}
	hubEnd, peer := net.Pipe()
	opening, err := protocol.ReadFrame(bytes.NewReader(
		encoded(t, protocol.FrameRelay, protocol.Relay{Version: protocol.ApprovalVersion}),
	))
	if err != nil {
		t.Fatal(err)
	}
	c := &sessionConn{conn: hubEnd, out: &frameWriter{conn: hubEnd, timeout: sessionWriteTimeout}}
	ended := make(chan struct{})
	go func() {
		defer close(ended)
		hubOf(hub).handleRelay(context.Background(), c, opening)
	}()
	t.Cleanup(func() {
		peer.Close()
		<-ended
	})
	_ = peer.SetDeadline(time.Now().Add(5 * time.Second))
	// A write on the pipe returns only once all of it is read: with the
	// first byte of FrameHeld read, the hub has read the held approvals and
	// waits for the rest of the frame to be taken.
	var first [1]byte
	if _, err := io.ReadFull(peer, first[:]); err != nil {
		t.Fatal(err)
	}
	if err := protocol.WriteJSON(session, protocol.FrameRevoke, protocol.Revoke{N: n}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-revoked.seen:
	case <-time.After(5 * time.Second):
		t.Fatal("the hub did not revoke the approval")
	}
	f, err := protocol.ReadFrame(io.MultiReader(bytes.NewReader(first[:]), peer))
	if err != nil {
		t.Fatal(err)
	}
	held := decoded[protocol.Held](t, f, protocol.FrameHeld)
	frames := make(chan protocol.Frame)
	go func() {
		defer close(frames)
		for {
			f, err := protocol.ReadFrame(peer)
			if err != nil {
				return
			}
			frames <- f
		}
	}()
	// The session is answered its revoke once the hub told its relays,
	// each write on the pipe taken whole; closing the pipe then ends the
	// frames.
	answered := make(chan struct{})
	go func() {
		defer close(answered)
		for {
			f, err := protocol.ReadFrame(session)
			if err != nil || f.Type == protocol.FrameRevoked {
				return
			}
		}
	}()
	rp := requestProcess(t, socket)
	rc := &sessionConn{conn: peer, relay: true}
	rp.approvals.relayed(rc, held.Approvals)
	for {
		select {
		case f, ok := <-frames:
			if !ok {
				if rp.approvals.approvalFor(echoRequest("echo", "hi")) != nil {
					t.Fatalf("the request process holds approval %d, which its hub's session revoked as the relay opened", n)
				}
				return
			}
			if f.Type == protocol.FrameHeldRevoked {
				rp.approvals.heldRevoked(decoded[protocol.HeldRevoked](t, f, protocol.FrameHeldRevoked).N)
			}
		case <-answered:
			answered = nil
			peer.Close()
		}
	}
}
