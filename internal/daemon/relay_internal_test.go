package daemon

import (
	"bytes"
	"context"
	"log/slog"
	"net"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/kravlab/hostrunner/internal/protocol"
	"github.com/kravlab/hostrunner/internal/rules"
	"github.com/kravlab/hostrunner/internal/transport"
	"github.com/kravlab/hostrunner/internal/workspace"
)

// A Server that is no hub keeps no record of relays (nil hubMoves): it
// records a relay that starts, never moving, and forgets one that ends.
func TestHubMovesOfNoHubRecordEveryRelay(t *testing.T) {
	var m *hubMoves
	r := &relay{}
	if !m.add(r) {
		t.Fatal("add reported the relay not recorded, want it recorded")
	}
	m.remove(r)
	if m.moved() {
		t.Fatal("a Server that is no hub moved")
	}
}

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
	return New(mapper, p, slog.New(slog.DiscardHandler), WithApprovals(unclosedListener{}, ""), WithHub(standing, after))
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

	if got := frameTypes(<-frames); len(got) == 0 || got[0] != protocol.FrameServing || slices.Contains(got, protocol.FrameMoved) {
		t.Fatalf("the session taking over got frames %v, want FrameServing first and no FrameMoved", got)
	}
	if s.moves.moved() {
		t.Fatal("the stopping hub moved")
	}
	if got := frameTypes(<-oldFrames); !slices.Contains(got, protocol.FrameTakenOver) {
		t.Fatalf("the session taken over got frames %v, want FrameTakenOver", got)
	}
}

// A stop reaching a hub while a take over is in progress, which holds
// approvals.takeovers, waits for it: the hub is not stopping and nothing
// is confirmed until the take over is over, so that the hub never moves
// after the stop is confirmed (see takeOverHub).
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

// startRelay has a new Server with approvals serve a relay from a request
// process, as a hub serves a connection that opened with FrameRelay (see
// handleRelay), and returns the request process's end of the connection,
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
	opening, err := protocol.ReadFrame(bytes.NewReader(encoded(t, protocol.FrameRelay, protocol.Relay{Version: protocol.ApprovalVersion})))
	if err != nil {
		t.Fatal(err)
	}
	c := &sessionConn{conn: hubEnd, out: &frameWriter{conn: hubEnd, timeout: sessionWriteTimeout}}
	ended := make(chan struct{})
	go func() {
		defer close(ended)
		s.handleRelay(context.Background(), c, opening)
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
	hub := New(mapper, p, slog.New(slog.DiscardHandler), WithApprovals(l, ""), WithHub(standing, 0))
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
	if err := protocol.WriteJSON(conn, protocol.FrameHello, protocol.Hello{Version: protocol.ApprovalVersion}); err != nil {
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
	before := hub.hubMount.requestsStarted.Load()
	client, server := net.Pipe()
	defer client.Close()
	served := make(chan struct{})
	go func() {
		defer close(served)
		srv.ServeConn(context.Background(), server)
	}()
	_ = client.SetDeadline(time.Now().Add(5 * time.Second))
	if err := protocol.WriteJSON(client, protocol.FrameRequest, protocol.Request{Version: protocol.Version, Argv: []string{"echo"}, Cwd: "/workspaces/app"}); err != nil {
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
		hub.moves.mu.Lock()
		defer hub.moves.mu.Unlock()
		return len(hub.moves.relays)
	}
	for hub.hubMount.requestsStarted.Load() == before || relaysOpen() > 0 {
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
