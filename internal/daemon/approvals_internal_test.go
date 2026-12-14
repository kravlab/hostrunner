package daemon

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"path/filepath"
	"reflect"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kravlab/hostrunner/internal/protocol"
	"github.com/kravlab/hostrunner/internal/rules"
	"github.com/kravlab/hostrunner/internal/transport"
	"github.com/kravlab/hostrunner/internal/workspace"
)

// fakeHub listens, on a socket in a directory of its own that it returns,
// as the hub of an approval session that a session serves: it answers
// each relay a request process opens there with FrameHeld, holding no
// approval, and passes the connection on through the channel it returns,
// for the test to play the hub on. Everything closes when the test ends.
func fakeHub(t *testing.T) (string, <-chan net.Conn) {
	t.Helper()
	return fakeHubServing(t, func(int) bool { return true })
}

// fakeHubServing is fakeHub telling the relay it takes nth, counted from
// 0, whether a session serves it (protocol.Held.Served) as served(nth)
// says.
func fakeHubServing(t *testing.T, served func(nth int) bool) (string, <-chan net.Conn) {
	t.Helper()
	return fakeHubHolding(t, func(nth int) protocol.Held { return protocol.Held{Served: served(nth)} })
}

// fakeHubHolding is fakeHub answering the relay it takes nth, counted from
// 0, with held(nth) (protocol.Held), as a hub that takes mount checks
// (protocol.Held.MountChecks) does; it passes the connection on only if
// the answer says a session serves it.
func fakeHubHolding(t *testing.T, held func(nth int) protocol.Held) (string, <-chan net.Conn) {
	t.Helper()
	socket := filepath.Join(t.TempDir(), "approval.sock")
	l, err := transport.Unix{Path: socket}.Listen()
	if err != nil {
		t.Fatal(err)
	}
	relays := make(chan net.Conn, 4)
	t.Cleanup(func() { l.Close() })
	go func() {
		for nth := 0; ; nth++ {
			conn, err := l.Accept()
			if err != nil {
				return
			}
			t.Cleanup(func() { conn.Close() })
			if f, err := protocol.ReadFrame(conn); err != nil || f.Type != protocol.FrameRelay {
				conn.Close()
				continue
			}
			answer := held(nth)
			if err := protocol.WriteJSON(conn, protocol.FrameHeld, answer); err != nil {
				conn.Close()
				continue
			}
			// A relay no session serves the request process closes itself.
			if answer.Served {
				relays <- conn
			}
		}
	}()
	return socket, relays
}

// nextRelay returns the next relay a request process opened on the fake
// hub of relays (see fakeHub), its frames read within a few seconds.
func nextRelay(t *testing.T, relays <-chan net.Conn) net.Conn {
	t.Helper()
	select {
	case conn := <-relays:
		_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
		return conn
	case <-time.After(5 * time.Second):
		t.Fatal("no request process opened a relay on the hub")
		return nil
	}
}

// readFrom reads the next frame on conn, which must be of type typ, and
// returns its payload decoded.
func readFrom[T any](t *testing.T, conn net.Conn, typ protocol.FrameType) T {
	t.Helper()
	f, err := protocol.ReadFrame(conn)
	if err != nil {
		t.Fatalf("reading frame type %d: %v", typ, err)
	}
	return decoded[T](t, f, typ)
}

// requestProcess returns a request process's Server, which relays its
// approvals through the hub on socket (WithSessionSocket), its standing
// file in a directory of its own; its rules allow echo with no arguments,
// so `echo hi` needs an approval. opts come after the options it sets.
func requestProcess(t *testing.T, socket string, opts ...Option) *Server {
	t.Helper()
	mapper, err := workspace.NewMapper(t.TempDir(), "/workspaces/app")
	if err != nil {
		t.Fatal(err)
	}
	p, err := rules.Parse([]byte("rules:\n  - command: echo\n    args: none\n"))
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	standing := StandingFiles{Path: filepath.Join(dir, "standing"), Lock: filepath.Join(dir, "standing.lock")}
	return New(mapper, p, slog.New(slog.DiscardHandler), append([]Option{WithSessionSocket(socket, standing)}, opts...)...)
}

// receivedWithin returns the frames of frames (see served) once they
// came, failing the test if they do not within a few seconds.
func receivedWithin(t *testing.T, frames <-chan []protocol.Frame) []protocol.Frame {
	t.Helper()
	select {
	case got := <-frames:
		return got
	case <-time.After(5 * time.Second):
		t.Fatal("the request did not end")
		return nil
	}
}

// A request whose limit runs out before the hub acknowledges it (no
// FrameEnqueued), the relay to the hub still open, expires as one whose
// limit runs out in the hub: its client is told it waits, as one whose
// request the hub showed is, and then refused as nobody answered, and the
// hub is told it expired, so that its session shows it no more.
func TestARequestWhoseLimitRunsOutBeforeTheHubShowsItExpires(t *testing.T) {
	socket, relays := fakeHub(t)
	s := requestProcess(t, socket)

	frames := served(t, s, protocol.FrameAsk, protocol.Ask{Request: echoRequest("echo", "hi"), TimeoutMs: 100})
	hub := nextRelay(t, relays)
	req := readFrom[protocol.ApprovalRequest](t, hub, protocol.FrameApprovalRequest)

	got := receivedWithin(t, frames)
	if want := []protocol.FrameType{protocol.FrameWaiting, protocol.FrameError}; !slices.Equal(frameTypes(got), want) {
		t.Fatalf("the client got frames %v, want %v", frameTypes(got), want)
	}
	if w, want := decoded[protocol.Waiting](t, got[0], protocol.FrameWaiting), `waiting for approval on the host: denied by rule "echo": arguments are not allowed`; w.String() != want {
		t.Fatalf("the client was told %q, want %q", w, want)
	}
	if e := decoded[protocol.Error](t, got[1], protocol.FrameError); e.Code != protocol.ExitRejected || e.Message != unansweredMessage {
		t.Fatalf("the client was refused with %+v, want %q", e, unansweredMessage)
	}
	if w, want := readFrom[protocol.Withdrawn](t, hub, protocol.FrameWithdrawn), (protocol.Withdrawn{ID: req.ID, Reason: protocol.WithdrawnExpired}); w != want {
		t.Fatalf("the hub was told %+v, want %+v", w, want)
	}
}

// A request's limit runs from the moment it is sent to the hub, not from
// the hub's acknowledgement: one whose hub acknowledges it late, and never
// answers, expires at its limit, not the hub's delay later.
func TestARequestAcknowledgedLateExpiresAtItsLimit(t *testing.T) {
	const (
		limit    = 400 * time.Millisecond
		ackDelay = 300 * time.Millisecond
		// Well above the limit, to absorb scheduling, and well below the
		// limit and the delay together.
		slowest = 550 * time.Millisecond
	)
	socket, relays := fakeHub(t)
	s := requestProcess(t, socket)

	start := time.Now()
	frames := served(t, s, protocol.FrameAsk, protocol.Ask{Request: echoRequest("echo", "hi"), TimeoutMs: limit.Milliseconds()})
	hub := nextRelay(t, relays)
	req := readFrom[protocol.ApprovalRequest](t, hub, protocol.FrameApprovalRequest)
	time.Sleep(ackDelay)
	if err := protocol.WriteJSON(hub, protocol.FrameEnqueued, protocol.Enqueued{ID: req.ID, HubID: 7}); err != nil {
		t.Fatal(err)
	}

	got := receivedWithin(t, frames)
	if took := time.Since(start); took > slowest {
		t.Fatalf("the request expired after %v, want it within %v of its start: its limit is %v", took, slowest, limit)
	}
	if want := []protocol.FrameType{protocol.FrameWaiting, protocol.FrameError}; !slices.Equal(frameTypes(got), want) {
		t.Fatalf("the client got frames %v, want %v", frameTypes(got), want)
	}
}

// A request whose hub closes the relay before it acknowledges it is
// refused at once as with no session serving, well before its limit runs
// out: the hub went away.
func TestARequestWhoseHubGoesAwayBeforeShowingItHasNoSession(t *testing.T) {
	socket, relays := fakeHub(t)
	s := requestProcess(t, socket)

	frames := served(t, s, protocol.FrameAsk, protocol.Ask{Request: echoRequest("echo", "hi"), TimeoutMs: time.Hour.Milliseconds()})
	hub := nextRelay(t, relays)
	readFrom[protocol.ApprovalRequest](t, hub, protocol.FrameApprovalRequest)
	hub.Close()

	got := receivedWithin(t, frames)
	if len(got) != 1 {
		t.Fatalf("the client got frames %v, want its refusal alone", frameTypes(got))
	}
	if e := decoded[protocol.Error](t, got[0], protocol.FrameError); e.Code != protocol.ExitRejected || e.Message != noSessionMessage {
		t.Fatalf("the client was refused with %+v, want %q", e, noSessionMessage)
	}
}

// A request whose hub moves before it acknowledges it, no next hub served
// by a session taking it, is refused at the end of its limit as with no
// session serving: the hub went away, and nothing shows the request.
func TestARequestWhoseHubMovesBeforeShowingItHasNoSession(t *testing.T) {
	socket, relays := fakeHubServing(t, func(nth int) bool { return nth == 0 })
	s := requestProcess(t, socket)

	frames := served(t, s, protocol.FrameAsk, protocol.Ask{Request: echoRequest("echo", "hi"), TimeoutMs: 100})
	hub := nextRelay(t, relays)
	readFrom[protocol.ApprovalRequest](t, hub, protocol.FrameApprovalRequest)
	if err := protocol.WriteFrame(hub, protocol.Frame{Type: protocol.FrameMoved}); err != nil {
		t.Fatal(err)
	}

	got := receivedWithin(t, frames)
	if len(got) != 1 {
		t.Fatalf("the client got frames %v, want its refusal alone", frameTypes(got))
	}
	if e := decoded[protocol.Error](t, got[0], protocol.FrameError); e.Code != protocol.ExitRejected || e.Message != noSessionMessage {
		t.Fatalf("the client was refused with %+v, want %q", e, noSessionMessage)
	}
}

// A request process whose attach-time mount check failed tells each hub it
// joins, the next one after a take over moved the hub as the first: the
// new hub starts with no mount state, so its session would not learn of
// the failure until another request process came.
func TestARequestProcessTellsTheHubItMovesToOfItsAttachFailure(t *testing.T) {
	socket, relays := fakeHubHolding(t, func(int) protocol.Held { return protocol.Held{Served: true, MountChecks: true} })
	s := requestProcess(t, socket, WithMountCheck("turn it off", protectedStage(func(context.Context) error { return nil })))
	failure := errors.New("the attach check failed")
	s.MountChecked(time.Time{}, failure)
	want := protocol.MountCheckFailed{Error: failure.Error(), Key: failureKey(failure, stageProtected, "").wire(), Attach: true}

	// A request process that has not got its request yet stays joined.
	daemonEnd, client := net.Pipe()
	t.Cleanup(func() { client.Close() })
	go s.ServeConn(context.Background(), daemonEnd)
	first := nextRelay(t, relays)
	if got := readFrom[protocol.MountCheckFailed](t, first, protocol.FrameMountCheckFailed); !reflect.DeepEqual(got, want) {
		t.Fatalf("the first hub was told %+v, want %+v", got, want)
	}
	if err := protocol.WriteFrame(first, protocol.Frame{Type: protocol.FrameMoved}); err != nil {
		t.Fatal(err)
	}

	next := nextRelay(t, relays)
	if got := readFrom[protocol.MountCheckFailed](t, next, protocol.FrameMountCheckFailed); !reflect.DeepEqual(got, want) {
		t.Fatalf("the next hub was told %+v, want %+v", got, want)
	}
}

// A session approval given through a hub that moved before the approved
// command started belongs to the session taken over: the next hub, which
// the request process moved to as the command's last mount check ran, is
// not asked to grant it (no FrameGrant), and the command runs all the
// same.
func TestASessionApprovalGivenThroughAHubThatMovedIsNotGranted(t *testing.T) {
	socket, relays := fakeHub(t)
	var answered atomic.Bool
	checking, checked := make(chan struct{}), make(chan struct{})
	var once sync.Once
	s := requestProcess(t, socket, WithMountCheck("turn it off", protectedStage(func(context.Context) error {
		if answered.Load() {
			// The check right before the approved command starts.
			once.Do(func() {
				close(checking)
				<-checked
			})
		}
		return nil
	})))
	s.MountChecked(time.Time{}, nil)

	frames := served(t, s, protocol.FrameAsk, protocol.Ask{Request: echoRequest("echo", "hi")})
	first := nextRelay(t, relays)
	req := readFrom[protocol.ApprovalRequest](t, first, protocol.FrameApprovalRequest)
	collectFrames(first)
	answered.Store(true)
	for _, f := range []struct {
		typ protocol.FrameType
		v   any
	}{
		{protocol.FrameEnqueued, protocol.Enqueued{ID: req.ID, HubID: 7}},
		{protocol.FrameAnswer, protocol.Answer{ID: req.ID, Scope: protocol.ScopeSession}},
	} {
		if err := protocol.WriteJSON(first, f.typ, f.v); err != nil {
			t.Fatal(err)
		}
	}
	select {
	case <-checking:
	case <-time.After(5 * time.Second):
		t.Fatal("the approved command's last mount check did not run")
	}
	if err := protocol.WriteFrame(first, protocol.Frame{Type: protocol.FrameMoved}); err != nil {
		t.Fatal(err)
	}
	next := nextRelay(t, relays)
	// The run going, announced to the next hub once it serves the request
	// process.
	if m := readFrom[protocol.RunStarted](t, next, protocol.FrameRunStarted); !m.Earlier {
		t.Fatalf("the next hub was told of run %+v, want it as started earlier", m)
	}
	close(checked)

	if got := receivedWithin(t, frames); len(got) == 0 || got[len(got)-1].Type != protocol.FrameExit {
		t.Fatalf("the client got frames %v, want them to end with its exit", frameTypes(got))
	}
	rest := receivedWithin(t, collectFrames(next))
	if slices.ContainsFunc(rest, func(f protocol.Frame) bool { return f.Type == protocol.FrameGrant }) {
		t.Fatalf("the next hub got frames %v, want no FrameGrant", frameTypes(rest))
	}
}
