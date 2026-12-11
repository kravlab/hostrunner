package daemon_test

import (
	"context"
	"net"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/kravlab/hostrunner/internal/daemon"
	"github.com/kravlab/hostrunner/internal/protocol"
	"github.com/kravlab/hostrunner/internal/transport"
	"github.com/kravlab/hostrunner/internal/watch"
)

// helloOn says Hello on the approval socket at path, as a session does,
// and returns the daemon's answer.
func helloOn(t *testing.T, path string) protocol.DaemonInfo {
	t.Helper()
	c, info := helloKept(t, path)
	c.Close()
	return info
}

// helloKept says Hello on the approval socket at path, as a session does,
// and returns the connection, open until the test ends, and the daemon's
// answer.
func helloKept(t *testing.T, path string) (net.Conn, protocol.DaemonInfo) {
	t.Helper()
	c, err := transport.Unix{Path: path}.Dial(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	_ = c.SetDeadline(time.Now().Add(5 * time.Second))
	if err := protocol.WriteJSON(c, protocol.FrameHello, protocol.Hello{Version: protocol.ApprovalVersion}); err != nil {
		t.Fatal(err)
	}
	f, err := protocol.ReadFrame(c)
	if err != nil {
		t.Fatal(err)
	}
	var info protocol.DaemonInfo
	if err := protocol.DecodeJSON(f, &info); err != nil || f.Type != protocol.FrameDaemonInfo {
		t.Fatalf("frame %v, err %v; want the daemon's info", f.Type, err)
	}
	return c, info
}

// serveApprovals serves a Server with approvals and opts until the test
// ends, and returns the path of its approval socket.
func serveApprovals(t *testing.T, opts ...daemon.Option) string {
	t.Helper()
	al, socket := approvalListener(t)
	srv := newServer(t, append([]daemon.Option{daemon.WithApprovals(al, "")}, opts...)...)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		srv.Serve(ctx, newChanListener())
		close(done)
	}()
	t.Cleanup(func() {
		cancel()
		<-done
	})
	return socket
}

// The daemon's hello carries the texts of the warnings that hold now, in
// the order WithWarnings gives them, for a session that starts serving
// after they were sent.
func TestHelloCarriesTheWarningsThatHold(t *testing.T) {
	warnings := []daemon.Warning{
		{Text: "the armed containers belong to more than one devcontainer config", Kind: watch.WarningSeveralConfigs},
		{Text: "the container selector picks none of the workspace's containers", Kind: watch.WarningPicksNothing},
	}
	socket := serveApprovals(t, daemon.WithWarnings(func() []daemon.Warning { return warnings }))
	want := []string{warnings[0].Text, warnings[1].Text}
	if got := helloOn(t, socket).Warnings; !slices.Equal(got, want) {
		t.Fatalf("hello carried warnings %q, want %q", got, want)
	}
}

// Without WithWarnings, the daemon's hello carries no warning.
func TestHelloCarriesNoWarningsWithoutTheOption(t *testing.T) {
	if got := helloOn(t, serveApprovals(t)).Warnings; got != nil {
		t.Fatalf("hello carried warnings %q, want none", got)
	}
}

// heldWarnings stands for the container watcher's warnings of the latest
// arm: what holds now, for daemon.WithWarnings, as a test sets it.
type heldWarnings struct {
	mu       sync.Mutex
	warnings []daemon.Warning
}

// set makes warnings the ones that hold now.
func (h *heldWarnings) set(warnings ...daemon.Warning) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.warnings = warnings
}

// current returns the warnings that hold now.
func (h *heldWarnings) current() []daemon.Warning {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.warnings
}

// serveReadingWarnings makes the session on c, which said Hello, serve the
// daemon as one that reads the frame of a warning (protocol.Serve.Warnings),
// and waits for the daemon to confirm.
func serveReadingWarnings(t *testing.T, c net.Conn) {
	t.Helper()
	if err := protocol.WriteJSON(c, protocol.FrameServe, protocol.Serve{Warnings: true}); err != nil {
		t.Fatal(err)
	}
	if f, err := protocol.ReadFrame(c); err != nil || f.Type != protocol.FrameServing {
		t.Fatalf("frame %v, err %v; want the daemon to confirm the session serves", f.Type, err)
	}
}

// nextWarning returns the text of the next frame of a warning that c
// gets.
func nextWarning(t *testing.T, c net.Conn) string {
	t.Helper()
	f, err := protocol.ReadFrame(c)
	if err != nil {
		t.Fatal(err)
	}
	if f.Type != protocol.FrameDaemonWarning {
		t.Fatalf("got frame type %d, want a warning", f.Type)
	}
	var w protocol.DaemonWarning
	if err := protocol.DecodeJSON(f, &w); err != nil {
		t.Fatal(err)
	}
	return w.Text
}

// A warning that holds when a session says Hello reaches it in its
// DaemonInfo: once the session serves the daemon, Warned does not tell it
// of that warning of that arm again, however late the call comes. The
// next warning it is told of, to show it would be told, comes first.
func TestAWarningTheHelloCarriedIsNotToldAgainOnceTheSessionServes(t *testing.T) {
	armedAt := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	carried := daemon.Warning{Text: "the armed containers belong to more than one devcontainer config", Kind: watch.WarningSeveralConfigs, ArmedAt: armedAt}
	next := daemon.Warning{Text: "the container selector picks none of the workspace's containers", Kind: watch.WarningPicksNothing, ArmedAt: armedAt}
	var held heldWarnings
	held.set(carried)
	var srv *daemon.Server
	socket := serveApprovals(t, daemon.WithWarnings(held.current), func(s *daemon.Server) { srv = s })
	c, info := helloKept(t, socket)
	if !slices.Equal(info.Warnings, []string{carried.Text}) {
		t.Fatalf("hello carried warnings %q, want %q", info.Warnings, []string{carried.Text})
	}
	serveReadingWarnings(t, c)

	srv.Warned(carried)
	held.set(carried, next)
	srv.Warned(next)

	if got := nextWarning(t, c); got != next.Text {
		t.Fatalf("the session was told of %q first, want only of %q", got, next.Text)
	}
}

// The text of a warning of an arm before is not that of a warning of a
// later arm: a session whose hello carried the first is told of the second
// as it starts serving, if it holds then.
func TestTheSameTextOfALaterArmIsToldAsTheSessionStartsServing(t *testing.T) {
	const text = "the armed containers belong to more than one devcontainer config"
	armedAt := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	first := daemon.Warning{Text: text, Kind: watch.WarningSeveralConfigs, ArmedAt: armedAt}
	later := daemon.Warning{Text: text, Kind: watch.WarningSeveralConfigs, ArmedAt: armedAt.Add(time.Minute)}
	var held heldWarnings
	held.set(first)
	socket := serveApprovals(t, daemon.WithWarnings(held.current))
	c, _ := helloKept(t, socket)
	held.set(later)

	serveReadingWarnings(t, c)

	if got := nextWarning(t, c); got != text {
		t.Fatalf("the session was told of %q, want of %q", got, text)
	}
}

// A warning of a later arm with the text of one the session was told of
// is told to it by Warned as it serves.
func TestTheSameTextOfALaterArmIsToldToTheSessionServing(t *testing.T) {
	const text = "the armed containers belong to more than one devcontainer config"
	armedAt := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	first := daemon.Warning{Text: text, Kind: watch.WarningSeveralConfigs, ArmedAt: armedAt}
	later := daemon.Warning{Text: text, Kind: watch.WarningSeveralConfigs, ArmedAt: armedAt.Add(time.Minute)}
	var held heldWarnings
	held.set(first)
	var srv *daemon.Server
	socket := serveApprovals(t, daemon.WithWarnings(held.current), func(s *daemon.Server) { srv = s })
	c, _ := helloKept(t, socket)
	serveReadingWarnings(t, c)
	held.set(later)

	srv.Warned(later)

	if got := nextWarning(t, c); got != text {
		t.Fatalf("the session was told of %q, want of %q", got, text)
	}
}
