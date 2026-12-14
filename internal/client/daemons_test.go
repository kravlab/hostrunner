package client_test

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kravlab/hostrunner/internal/activation"
	"github.com/kravlab/hostrunner/internal/approval"
	"github.com/kravlab/hostrunner/internal/daemon"
	"github.com/kravlab/hostrunner/internal/launch"
	"github.com/kravlab/hostrunner/internal/protocol"
	"github.com/kravlab/hostrunner/internal/transport"
)

// listWait is how long a test waits for the session to notice a daemon,
// which it looks for every 2 seconds.
const listWait = 5 * time.Second

// startEchoDaemon starts a daemon with the echoOnly rules logging to log,
// its runtime directory at base.
func startEchoDaemon(t *testing.T, log *slog.Logger, base string) harness {
	t.Helper()
	return daemonMode.startHarnessAt(t, log, base, func(string) (daemon.Policy, []daemon.Option) {
		return policy(t, echoOnly), nil
	})
}

// startEcho is startEchoDaemon in mode m.
func (m mode) startEcho(t *testing.T, log *slog.Logger, base string) harness {
	t.Helper()
	return m.startHarnessAt(t, log, base, func(string) (daemon.Policy, []daemon.Option) {
		return policy(t, echoOnly), nil
	})
}

// newBase returns a fresh runtime directory beside the others of the test,
// in its root, where a listing session looks for approval sockets.
func newBase(t *testing.T) (base, root string) {
	t.Helper()
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return base, filepath.Dir(base)
}

// waitForListed waits until the session lists daemons and prompts for a
// choice; it returns what it printed.
func (s *session) waitForListed(t *testing.T) string {
	t.Helper()
	return s.waitForWithin(t, "q quit] ? ", listWait)
}

// waitForWithin is waitFor with a deadline of d.
func (s *session) waitForWithin(t *testing.T, text string, d time.Duration) string {
	t.Helper()
	deadline := time.Now().Add(d)
	for {
		out := s.out.String()
		if i := strings.Index(out[s.seen:], text); i >= 0 {
			got := out[s.seen : s.seen+i+len(text)]
			s.seen += i + len(text)
			return got
		}
		if time.Now().After(deadline) {
			t.Fatalf("the session did not print %q; it printed %q", text, out[s.seen:])
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// Without a socket, the session lists the daemons under its root: the one
// whose workspace holds its directory marked and chosen by default.
func TestSessionListsTheDaemons(t *testing.T) {
	base1, root := newBase(t)
	base2, _ := newBase(t)
	h1 := startEchoDaemon(t, slog.New(slog.DiscardHandler), base1)
	h2 := startEchoDaemon(t, slog.New(slog.DiscardHandler), base2)
	s := startSessionWith(t, approval.Config{Root: root, Cwd: filepath.Join(h2.hostRoot, "sub")})
	list := s.waitForListed(t)
	for _, want := range []string{"daemons:\n", "  1   " + h1.hostRoot, "  2 * " + h2.hostRoot, "(container " + containerRoot + ")", "← current directory", "choose [1-2, Enter = 2, q quit] ? "} {
		if !strings.Contains(list, want) {
			t.Errorf("the list %q lacks %q", list, want)
		}
	}
	s.answer(t, "")
	s.waitFor(t, "serving "+h2.hostRoot)
	ch := h2.ask(t, "touch", "marker")
	s.waitFor(t, answerPromptText)
	s.answer(t, "o")
	if got := awaitResult(t, ch); got.code != 0 {
		t.Fatalf("got %+v, want it approved by the listing session", got)
	}
}

// The session lists an activation socket nothing listens for yet beside
// the daemons, as per-request; chosen, the session serves a hub of its own
// there, which takes the requests of its request processes.
func TestSessionListsAnActivationSocketBesideTheDaemons(t *testing.T) {
	base1, root := newBase(t)
	base2, _ := newBase(t)
	d := startEchoDaemon(t, slog.New(slog.DiscardHandler), base1)
	a := perRequestMode.startEcho(t, slog.New(slog.DiscardHandler), base2)
	s := startSessionWith(t, approval.Config{Root: root, Hub: a.hub, UnitDir: a.unitDir})
	list := s.waitForListed(t)
	for _, want := range []string{"  1   " + d.hostRoot, "  2   " + a.hostRoot, "per-request", "choose [1-2, q quit] ? "} {
		if !strings.Contains(list, want) {
			t.Errorf("the list %q lacks %q", list, want)
		}
	}
	s.answer(t, "2")
	s.waitFor(t, "serving "+a.hostRoot)
	ch := a.ask(t, "touch", "marker")
	s.waitFor(t, answerPromptText)
	s.answer(t, "o")
	if got := awaitResult(t, ch); got.code != 0 {
		t.Fatalf("got %+v, want it approved by the listing session", got)
	}
}

// A daemon another session serves is marked, and one of another approval
// protocol version is marked and cannot be chosen.
func TestSessionListMarksServedDaemonsAndOtherVersions(t *testing.T) {
	base, root := newBase(t)
	h := startEchoDaemon(t, slog.New(slog.DiscardHandler), base)
	startSessionOn(t, h.approvalSocket)
	other, _ := newBase(t)
	fakeOldDaemon(t, launch.ApprovalSocket(other))
	s := startSessionWith(t, approval.Config{Root: root})
	list := s.waitForListed(t)
	for _, want := range []string{h.hostRoot, "served by another session", "another version: restart its container", "choose [1-2, q quit] ? "} {
		if !strings.Contains(list, want) {
			t.Errorf("the list %q lacks %q", list, want)
		}
	}
	s.answer(t, "2")
	s.waitFor(t, "daemon 2 speaks another approval protocol version: restart its container\n")
	s.waitForListed(t)
	s.answer(t, "q")
	waitEnded(t, s)
}

// fakeOldDaemon answers every hello on socket as a daemon of another
// approval protocol version.
func fakeOldDaemon(t *testing.T, socket string) {
	t.Helper()
	l, err := transport.Unix{Path: socket}.Listen()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				if f, err := protocol.ReadFrame(c); err == nil && f.Type == protocol.FrameHello {
					_ = protocol.WriteJSON(c, protocol.FrameDaemonInfo, protocol.DaemonInfo{Version: protocol.ApprovalVersion + 1, Workspace: "/old/workspace"})
				}
			}(c)
		}
	}()
}

// waitEnded waits until the session has ended.
func waitEnded(t *testing.T, s *session) {
	t.Helper()
	select {
	case <-s.ended:
	case <-time.After(5 * time.Second):
		t.Fatal("the session did not end")
	}
}

// With no daemon yet, the session waits for one.
func TestSessionWaitsForADaemon(t *testing.T) {
	_, root := newBase(t)
	s := startSessionWith(t, approval.Config{Root: root})
	s.waitFor(t, "no daemons yet: waiting for one")
	base, _ := newBase(t)
	h := startEchoDaemon(t, slog.New(slog.DiscardHandler), base)
	list := s.waitForListed(t)
	if !strings.Contains(list, "  1   "+h.hostRoot) || !strings.Contains(list, "choose [1-1, q quit] ? ") {
		t.Fatalf("the list %q, want the new daemon and no default", list)
	}
	s.answer(t, "1")
	s.waitFor(t, "serving "+h.hostRoot)
}

// Choosing a daemon another session serves asks to take it over: declined,
// the list comes back; accepted, the other session is told and ends, and
// the requests waiting pass to this one with the rest of their limit. In
// perRequestMode the list shows the first session's hub, which moves to
// the second.
func TestSessionTakesOverADaemon(t *testing.T) {
	forEachMode(t, func(t *testing.T, m mode) { testSessionTakesOverADaemon(t, m) })
}

// testSessionTakesOverADaemon is TestSessionTakesOverADaemon in mode m.
func testSessionTakesOverADaemon(t *testing.T, m mode) {
	var log lockedBuffer
	base, root := newBase(t)
	h := m.startEcho(t, slog.New(slog.NewTextHandler(&log, nil)), base)
	first := h.startSession(t)
	ch := h.askFor(t, "10m", "touch", "marker")
	first.waitFor(t, answerPromptText)
	// Past a second, the rest of the limit shows under 10:00.
	time.Sleep(1100 * time.Millisecond)
	second := startSessionWith(t, approval.Config{Root: root, Hub: h.hub, UnitDir: h.unitDir})
	second.waitForListed(t)
	second.answer(t, "1")
	second.waitFor(t, "Take over? [y/N] ")
	second.answer(t, "")
	second.waitForListed(t)
	second.answer(t, "1")
	second.waitFor(t, "Take over? [y/N] ")
	second.answer(t, "y")
	first.waitFor(t, "taken over by another session\n")
	waitEnded(t, first)
	block := second.waitFor(t, answerPromptText)
	if !strings.Contains(block, "── request 1 ── 9:5") {
		t.Fatalf("the moved request %q, want it with the rest of its limit", block)
	}
	second.answer(t, "o")
	if got := awaitResult(t, ch); got.code != 0 {
		t.Fatalf("got %+v, want it approved by the new session", got)
	}
	waitForLog(t, &log, `msg="approval session taken over"`)
}

// When its daemon ends, the session says so and serves the next daemon in
// the same runtime directory.
func TestSessionServesTheNextDaemon(t *testing.T) {
	base, _ := newBase(t)
	h := startEchoDaemon(t, slog.New(slog.DiscardHandler), base)
	s := startSessionOn(t, h.approvalSocket)
	h.stop()
	s.waitFor(t, "the daemon ended: waiting for the next one\n")
	s.answer(t, "x")
	s.waitFor(t, "waiting for the next daemon: q quits\n")
	next := startEchoDaemon(t, slog.New(slog.DiscardHandler), base)
	s.waitForWithin(t, "serving "+next.hostRoot, listWait)
	ch := next.ask(t, "touch", "marker")
	s.waitFor(t, answerPromptText)
	s.answer(t, "o")
	if got := awaitResult(t, ch); got.code != 0 {
		t.Fatalf("got %+v, want it approved", got)
	}
}

// When its daemon ends and `up` leaves an activation socket in the same
// runtime directory instead, the session waiting serves a hub of its own
// there, which takes the requests of its request processes.
func TestSessionServesTheNextActivationSocket(t *testing.T) {
	base, _ := newBase(t)
	h := startEchoDaemon(t, slog.New(slog.DiscardHandler), base)
	var (
		mu   sync.Mutex
		next harness // the activation socket, once it comes
	)
	hub := func(ctx context.Context, socket string, after uint64, inherited net.Listener) (func(context.Context) error, bool, error) {
		mu.Lock()
		defer mu.Unlock()
		if next.hub == nil {
			return nil, false, nil
		}
		return next.hub(ctx, socket, after, inherited)
	}
	s := startSessionWith(t, approval.Config{Socket: h.approvalSocket, Hub: hub, UnitDir: h.unitDir})
	h.stop()
	s.waitFor(t, "the daemon ended: waiting for the next one\n")
	a := perRequestMode.startEcho(t, slog.New(slog.DiscardHandler), base)
	mu.Lock()
	next = a
	mu.Unlock()
	s.waitForWithin(t, "serving "+a.hostRoot, listWait)
	ch := a.ask(t, "touch", "marker")
	s.waitFor(t, answerPromptText)
	s.answer(t, "o")
	if got := awaitResult(t, ch); got.code != 0 {
		t.Fatalf("got %+v, want it approved by the hub of the session", got)
	}
}

// When `hostrunner stop` removes the activation socket and stops the
// session's hub, and `up` leaves an activation socket in the same runtime
// directory again, the session serves a new hub of its own there, which
// takes the requests of its request processes.
func TestSessionServesANewHubOnceItsHubStopped(t *testing.T) {
	base, _ := newBase(t)
	h := perRequestMode.startEcho(t, slog.New(slog.DiscardHandler), base)
	s := startSessionWith(t, approval.Config{Socket: h.approvalSocket, Hub: h.hub, UnitDir: h.unitDir})
	if err := activation.RemoveUnits(h.unitDir, base); err != nil {
		t.Fatal(err)
	}
	if err := activation.RemoveFiles(base); err != nil {
		t.Fatal(err)
	}
	c, _ := h.stopper(t, protocol.ApprovalVersion)
	c.stop(t, false, true)
	c.expectClosed(t)
	s.waitFor(t, "the daemon ended: waiting for the next one\n")
	arm(t, base, h.hostRoot, h.unitDir)
	s.waitForWithin(t, "serving "+h.hostRoot, listWait)
	ch := h.ask(t, "touch", "marker")
	s.waitFor(t, answerPromptText)
	s.answer(t, "o")
	if got := awaitResult(t, ch); got.code != 0 {
		t.Fatalf("got %+v, want it approved by the session's new hub", got)
	}
}

// failingFirstHub returns a Hub factory for approval.Config.Hub that wraps
// the harness's factory h.hub. The first hub it makes successfully (ok and
// no error) returns errors.Join(serve(ctx), err) from its serve function,
// so err comes back once the hub stops; every later hub, and every call
// that makes no hub, is passed through unchanged.
func failingFirstHub(h harness, err error) func(ctx context.Context, socket string, after uint64, inherited net.Listener) (func(context.Context) error, bool, error) {
	var once sync.Once
	return func(ctx context.Context, socket string, after uint64, inherited net.Listener) (func(context.Context) error, bool, error) {
		serve, ok, hubErr := h.hub(ctx, socket, after, inherited)
		failing := false
		once.Do(func() { failing = ok && hubErr == nil })
		if !failing {
			return serve, ok, hubErr
		}
		return func(ctx context.Context) error { return errors.Join(serve(ctx), err) }, true, nil
	}
}

// A session whose hub `hostrunner stop` stopped, and which then serves a
// new hub of its own, ends with the error of the hub stopped.
func TestSessionEndsWithTheErrorOfAHubThatStopped(t *testing.T) {
	base, _ := newBase(t)
	h := perRequestMode.startEcho(t, slog.New(slog.DiscardHandler), base)
	errHub := errors.New("the hub failed as it stopped")
	hub := failingFirstHub(h, errHub)
	s := startSessionWith(t, approval.Config{Socket: h.approvalSocket, Hub: hub, UnitDir: h.unitDir})
	if err := activation.RemoveUnits(h.unitDir, base); err != nil {
		t.Fatal(err)
	}
	if err := activation.RemoveFiles(base); err != nil {
		t.Fatal(err)
	}
	c, _ := h.stopper(t, protocol.ApprovalVersion)
	c.stop(t, false, true)
	c.expectClosed(t)
	s.waitFor(t, "the daemon ended: waiting for the next one\n")
	arm(t, base, h.hostRoot, h.unitDir)
	s.waitForWithin(t, "serving "+h.hostRoot, listWait)
	s.waitFor(t, "> ")
	s.answer(t, "quit")
	waitEnded(t, s)
	if !errors.Is(s.err, errHub) {
		t.Fatalf("the session ended with %v, want the error of the hub that stopped", s.err)
	}
}

// A session that takes over its own hub, which another session served
// once it left it for the list, stops that hub before it listens with a
// new one: when the hub stopped returns an error, the session ends with
// it, once.
func TestATakeOverOfItsOwnHubEndsWithTheHubsErrorOnce(t *testing.T) {
	base, root := newBase(t)
	h := perRequestMode.startEcho(t, slog.New(slog.DiscardHandler), base)
	errHub := errors.New("the hub failed as it stopped")
	hub := failingFirstHub(h, errHub)
	s := startSessionWith(t, approval.Config{Root: root, Hub: hub, UnitDir: h.unitDir})
	s.waitForListed(t)
	s.answer(t, "1")
	s.waitFor(t, "serving "+h.hostRoot)
	s.waitFor(t, "> ")
	s.answer(t, "daemons")
	s.waitForListed(t)
	startSessionOn(t, h.approvalSocket) // serves the session's hub
	s.waitForWithin(t, "served by another session", listWait)
	s.waitForListed(t)
	s.answer(t, "1")
	s.waitFor(t, "Take over? [y/N] ")
	s.answer(t, "y")
	select {
	case <-s.ended:
	case <-time.After(5 * time.Second):
		t.Fatal("the session did not end once the hub it stopped failed")
	}
	if !errors.Is(s.err, errHub) || strings.Count(s.err.Error(), errHub.Error()) != 1 {
		t.Fatalf("the session ended with %v, want the hub's error once", s.err)
	}
}

// A session given its socket, whose daemon ended, that finds an activation
// socket there it gets no hub for, says once that the daemon ended and
// keeps waiting, rather than saying so again at every look.
func TestSessionSaysOnceThatTheDaemonEndedBesideAnActivationSocketWithoutAHub(t *testing.T) {
	base, _ := newBase(t)
	h := startEchoDaemon(t, slog.New(slog.DiscardHandler), base)
	noHub := func(context.Context, string, uint64, net.Listener) (func(context.Context) error, bool, error) {
		return nil, false, nil
	}
	s := startSessionWith(t, approval.Config{Socket: h.approvalSocket, Hub: noHub, UnitDir: h.unitDir})
	h.stop()
	s.waitFor(t, "the daemon ended: waiting for the next one\n")
	perRequestMode.startEcho(t, slog.New(slog.DiscardHandler), base)
	time.Sleep(listWait)
	if out := s.out.String()[s.seen:]; strings.Contains(out, "the daemon ended") {
		t.Fatalf("the session said again that the daemon ended: %q", out)
	}
}

// A listing session whose own hub serves one activation socket, chosen
// from the list, serves another activation socket chosen after it, whose
// request processes it then approves.
func TestSessionServesASecondActivationSocketWhileItsHubServesTheFirst(t *testing.T) {
	base1, root := newBase(t)
	base2, _ := newBase(t)
	a := perRequestMode.startEcho(t, slog.New(slog.DiscardHandler), base1)
	b := perRequestMode.startEcho(t, slog.New(slog.DiscardHandler), base2)
	hub := func(ctx context.Context, socket string, after uint64, inherited net.Listener) (func(context.Context) error, bool, error) {
		if socket == b.approvalSocket {
			return b.hub(ctx, socket, after, inherited)
		}
		return a.hub(ctx, socket, after, inherited)
	}
	s := startSessionWith(t, approval.Config{Root: root, Hub: hub, UnitDir: a.unitDir, Cwd: a.hostRoot})
	s.waitForListed(t)
	s.answer(t, "")
	s.waitFor(t, "serving "+a.hostRoot)
	s.waitFor(t, "> ")
	s.answer(t, "daemons")
	list := s.waitForListed(t)
	choice := "1"
	if strings.Contains(list, "  2   "+b.hostRoot) {
		choice = "2"
	}
	s.answer(t, choice)
	s.waitFor(t, "serving "+b.hostRoot)
	ch := b.ask(t, "touch", "marker")
	s.waitFor(t, answerPromptText)
	s.answer(t, "o")
	if got := awaitResult(t, ch); got.code != 0 {
		t.Fatalf("got %+v, want it approved by the session", got)
	}
}

// `daemons` at the idle prompt leaves the daemon and lists them again.
func TestSessionDaemonsCommandReturnsToTheList(t *testing.T) {
	var log lockedBuffer
	base, root := newBase(t)
	h := startEchoDaemon(t, slog.New(slog.NewTextHandler(&log, nil)), base)
	s := startSessionWith(t, approval.Config{Root: root, Cwd: h.hostRoot})
	s.waitForListed(t)
	s.answer(t, "")
	s.waitFor(t, "serving "+h.hostRoot)
	s.waitFor(t, "> ")
	s.answer(t, "daemons")
	list := s.waitForListed(t)
	if strings.Contains(list, "served by another session") {
		t.Fatalf("the session still serves the daemon it left: %q", list)
	}
	waitForLog(t, &log, `msg="approval session left"`)
}

// A session interrupted (Ctrl+C) lets the daemon drop it before it ends:
// a session listing the daemons right after sees it unserved.
func TestInterruptedSessionLeavesTheDaemonUnserved(t *testing.T) {
	base, root := newBase(t)
	h := startEchoDaemon(t, slog.New(slog.DiscardHandler), base)
	s := h.startSession(t)
	s.waitFor(t, "> ")
	s.cancel()
	<-s.ended
	next := startSessionWith(t, approval.Config{Root: root, Cwd: h.hostRoot})
	if list := next.waitForListed(t); strings.Contains(list, "served by another session") {
		t.Fatalf("the interrupted session still serves the daemon: %q", list)
	}
}

// A runtime directory without an approval socket has no approvals: the
// session says so.
func TestSessionWithoutAnApprovalSocketSaysSo(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "runtime")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	err := approval.Run(context.Background(), approval.Config{Socket: launch.ApprovalSocket(dir)}, strings.NewReader(""), &lockedBuffer{})
	if err == nil || !strings.Contains(err.Error(), "has no approvals") {
		t.Fatalf("got %v, want it to say the daemon has no approvals", err)
	}
}

// The default daemon another session serves is marked both ways.
func TestSessionListMarksTheDefaultDaemonServed(t *testing.T) {
	base, root := newBase(t)
	h := startEchoDaemon(t, slog.New(slog.DiscardHandler), base)
	startSessionOn(t, h.approvalSocket)
	s := startSessionWith(t, approval.Config{Root: root, Cwd: h.hostRoot})
	list := s.waitForListed(t)
	if !strings.Contains(list, "← current directory, served by another session") {
		t.Fatalf("the list %q does not mark the default daemon served", list)
	}
}

// A socket nobody answers on is left out of the list.
func TestSessionListSkipsDeadSockets(t *testing.T) {
	base, root := newBase(t)
	h := startEchoDaemon(t, slog.New(slog.DiscardHandler), base)
	dead, _ := newBase(t)
	l, err := net.ListenUnix("unix", &net.UnixAddr{Name: launch.ApprovalSocket(dead), Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	l.SetUnlinkOnClose(false)
	l.Close()
	s := startSessionWith(t, approval.Config{Root: root})
	list := s.waitForListed(t)
	if !strings.Contains(list, "  1   "+h.hostRoot) || !strings.Contains(list, "choose [1-1, q quit] ? ") {
		t.Fatalf("the list %q, want the live daemon alone", list)
	}
}

// Take-overs one after the other: the last wins, and each session replaced
// is told. In perRequestMode the hub moves from session to session.
func TestSessionTakeOversLastWins(t *testing.T) {
	forEachMode(t, func(t *testing.T, m mode) { testSessionTakeOversLastWins(t, m) })
}

// testSessionTakeOversLastWins is TestSessionTakeOversLastWins in mode m.
func testSessionTakeOversLastWins(t *testing.T, m mode) {
	base, root := newBase(t)
	h := m.startEcho(t, slog.New(slog.DiscardHandler), base)
	h.startSession(t)
	takeOver := func() *session {
		s := startSessionWith(t, approval.Config{Root: root, Hub: h.hub, UnitDir: h.unitDir})
		s.waitForListed(t)
		s.answer(t, "1")
		s.waitFor(t, "Take over? [y/N] ")
		s.answer(t, "y")
		s.waitFor(t, "serving "+h.hostRoot)
		return s
	}
	second := takeOver()
	third := takeOver()
	second.waitFor(t, "taken over by another session\n")
	waitEnded(t, second)
	ch := h.ask(t, "touch", "marker")
	third.waitFor(t, answerPromptText)
	third.answer(t, "o")
	if got := awaitResult(t, ch); got.code != 0 {
		t.Fatalf("got %+v, want it approved by the last session", got)
	}
}
