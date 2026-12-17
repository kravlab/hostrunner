package daemon_test

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kravlab/hostrunner/internal/daemon"
	"github.com/kravlab/hostrunner/internal/daemonlist"
	"github.com/kravlab/hostrunner/internal/mountcheck"
	"github.com/kravlab/hostrunner/internal/protocol"
	"github.com/kravlab/hostrunner/internal/rules"
	"github.com/kravlab/hostrunner/internal/transport"
)

// A hub answers an arm from `hostrunner up` marked as a hub's answer
// (protocol.Armed.Hub), not stepping aside, so that up tells it from a
// daemon; a daemon's answer is not marked.
func TestAHubMarksItsAnswerToAnArm(t *testing.T) {
	for _, tt := range []struct {
		name string
		hub  bool
	}{
		{name: "hub", hub: true},
		{name: "daemon", hub: false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			al, socket := approvalListener(t)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if tt.hub {
				dir := t.TempDir()
				standing := daemon.StandingFiles{Path: filepath.Join(dir, "standing"), Lock: filepath.Join(dir, "standing.lock")}
				hub := newServer(t, daemon.WithApprovals(al, ""), daemon.WithHub(standing, 0))
				go hub.ServeApprovals(ctx)
			} else {
				srv := newServer(t, daemon.WithApprovals(al, ""))
				go srv.Serve(ctx, newChanListener())
			}

			f := sendArm(t, socket, protocol.Arm{ConfigDigest: "abc"})
			var reply protocol.Armed
			if f.Type != protocol.FrameArmed || protocol.DecodeJSON(f, &reply) != nil {
				t.Fatalf("got frame %v %+v; want Armed", f.Type, reply)
			}
			if want := (protocol.Armed{Version: protocol.Version, Hub: tt.hub}); reply != want {
				t.Fatalf("got %+v, want %+v", reply, want)
			}
		})
	}
}

// serveAsHubOrDaemon serves a Server with an approval socket as a hub
// (ServeApprovals) or as a daemon (Serve) until the test ends, with opts,
// and returns the path of its approval socket.
func serveAsHubOrDaemon(t *testing.T, hub bool, opts ...daemon.Option) string {
	t.Helper()
	al, socket := approvalListener(t)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	opts = append([]daemon.Option{daemon.WithApprovals(al, "")}, opts...)
	if hub {
		dir := t.TempDir()
		standing := daemon.StandingFiles{Path: filepath.Join(dir, "standing"), Lock: filepath.Join(dir, "standing.lock")}
		srv := newServer(t, append(opts, daemon.WithHub(standing, 0))...)
		go srv.ServeApprovals(ctx)
	} else {
		srv := newServer(t, opts...)
		go srv.Serve(ctx, newChanListener())
	}
	return socket
}

// serveReadingNotAllowed makes the session on c, which said Hello, serve
// the daemon as one that reads the notice of a change not allowed
// (protocol.Serve.RulesNotAllowed), and waits for the daemon to confirm.
func serveReadingNotAllowed(t *testing.T, c net.Conn) {
	t.Helper()
	if err := protocol.WriteJSON(c, protocol.FrameServe, protocol.Serve{RulesNotAllowed: true}); err != nil {
		t.Fatal(err)
	}
	if f, err := protocol.ReadFrame(c); err != nil || f.Type != protocol.FrameServing {
		t.Fatalf("frame %v, err %v; want the daemon to confirm the session serves", f.Type, err)
	}
}

// wantNoticeOf checks that the session on c is told of the change of the
// given digest not allowed, as told, or, as not told, that it is told
// nothing for a while.
func wantNoticeOf(t *testing.T, c net.Conn, digest string, told bool) {
	t.Helper()
	wait := 200 * time.Millisecond
	if told {
		wait = 5 * time.Second
	}
	_ = c.SetReadDeadline(time.Now().Add(wait))
	f, err := protocol.ReadFrame(c)
	if !told {
		if !errors.Is(err, os.ErrDeadlineExceeded) {
			t.Fatalf("the session was told: frame %v, err %v; want nothing", f.Type, err)
		}
		return
	}
	var n protocol.RulesNotAllowed
	if err != nil || f.Type != protocol.FrameRulesNotAllowed || protocol.DecodeJSON(f, &n) != nil || n.Digest != digest {
		t.Fatalf("got frame %v %+v, err %v; want the notice of the change %q", f.Type, n, err, digest)
	}
}

// An arm of `hostrunner up` that reports a change not allowed is told to
// the session serving a daemon, but a hub only answers the arm: it serves
// no container, so it tells its session nothing.
func TestAHubDoesNotTellItsSessionOfAChangeAnArmReportsNotAllowed(t *testing.T) {
	for _, tt := range []struct {
		name string
		hub  bool
	}{
		{name: "hub", hub: true},
		{name: "daemon", hub: false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			socket := serveAsHubOrDaemon(t, tt.hub)
			c, _ := helloKept(t, socket)
			serveReadingNotAllowed(t, c)

			sendArm(t, socket, protocol.Arm{NotAllowed: &protocol.ArmNotAllowed{Digest: "changed"}})

			// The daemon told its session before it answered the arm, so
			// the notice is on c already; a hub's would be too.
			wantNoticeOf(t, c, "changed", !tt.hub)
		})
	}
}

// A change an arm reports not allowed stays pending in a daemon, which
// tells it to a session that starts serving later; a hub keeps none, so
// it tells a session that starts serving after the arm nothing.
func TestAHubKeepsNoChangeAnArmReportsNotAllowed(t *testing.T) {
	for _, tt := range []struct {
		name string
		hub  bool
	}{
		{name: "hub", hub: true},
		{name: "daemon", hub: false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			socket := serveAsHubOrDaemon(t, tt.hub)
			sendArm(t, socket, protocol.Arm{NotAllowed: &protocol.ArmNotAllowed{Digest: "changed"}})
			c, _ := helloKept(t, socket)

			serveReadingNotAllowed(t, c)

			wantNoticeOf(t, c, "changed", !tt.hub)
		})
	}
}

// A hub logs that an arm reached it and that there is nothing to arm, in
// a line of its own: not the line of an armed daemon, and not the warning
// of a change not allowed, even when the arm reports one.
func TestAHubLogsAnArmAsNothingToArm(t *testing.T) {
	var log syncBuffer
	al, socket := approvalListener(t)
	dir := t.TempDir()
	standing := daemon.StandingFiles{Path: filepath.Join(dir, "standing"), Lock: filepath.Join(dir, "standing.lock")}
	hub := newLoggingServer(
		t,
		slog.New(slog.NewTextHandler(&log, nil)),
		allowAll{},
		daemon.WithApprovals(al, ""),
		daemon.WithHub(standing, 0),
	)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go hub.ServeApprovals(ctx)

	sendArm(t, socket, protocol.Arm{NotAllowed: &protocol.ArmNotAllowed{Digest: "changed"}})

	got := log.String()
	if want := `msg="armed by hostrunner up: a hub, nothing to arm"`; !strings.Contains(got, want) {
		t.Fatalf("the hub logged %q, want it to contain %q", got, want)
	}
	for _, unwanted := range []string{"step_aside", "change not allowed"} {
		if strings.Contains(got, unwanted) {
			t.Fatalf("the hub logged %q, want no %q", got, unwanted)
		}
	}
}

// An arm handler (daemon.WithArmHandler) that would make a daemon step
// aside does not stop a hub: the hub does not call it, answers without
// Restart, and keeps serving its approval socket.
func TestAHubDoesNotStepAsideOnAnArm(t *testing.T) {
	var calls atomic.Int32
	al, socket := approvalListener(t)
	dir := t.TempDir()
	standing := daemon.StandingFiles{Path: filepath.Join(dir, "standing"), Lock: filepath.Join(dir, "standing.lock")}
	hub := newServer(t, daemon.WithApprovals(al, ""), daemon.WithHub(standing, 0),
		daemon.WithArmHandler(func(protocol.Arm, string) bool {
			calls.Add(1)
			return true
		}))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	served := make(chan error, 1)
	go func() { served <- hub.ServeApprovals(ctx) }()

	f := sendArm(t, socket, protocol.Arm{ConfigDigest: "abc"})
	var reply protocol.Armed
	if f.Type != protocol.FrameArmed || protocol.DecodeJSON(f, &reply) != nil {
		t.Fatalf("got frame %v %+v; want Armed", f.Type, reply)
	}
	if want := (protocol.Armed{Version: protocol.Version, Hub: true}); reply != want {
		t.Fatalf("got %+v, want %+v", reply, want)
	}
	if n := calls.Load(); n != 0 {
		t.Fatalf("the hub called the arm handler %d times, want none", n)
	}
	select {
	case err := <-served:
		t.Fatalf("ServeApprovals returned (%v) after an arm, want it serving", err)
	case <-time.After(200 * time.Millisecond):
	}
	if !helloOn(t, socket).Hub {
		t.Fatal("the hub does not answer a hello after the arm")
	}
}

// A hub answers the hello of a session or of `hostrunner up` marked as a
// hub's (protocol.DaemonInfo.Hub), so that up does not take it for a
// daemon serving allowed rules; a daemon's answer is not marked.
func TestAHubMarksItsAnswerToAHello(t *testing.T) {
	for _, tt := range []struct {
		name string
		hub  bool
	}{
		{name: "hub", hub: true},
		{name: "daemon", hub: false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			al, socket := approvalListener(t)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if tt.hub {
				dir := t.TempDir()
				standing := daemon.StandingFiles{Path: filepath.Join(dir, "standing"), Lock: filepath.Join(dir, "standing.lock")}
				hub := newServer(t, daemon.WithApprovals(al, ""), daemon.WithHub(standing, 0))
				go hub.ServeApprovals(ctx)
			} else {
				srv := newServer(t, daemon.WithApprovals(al, ""))
				go srv.Serve(ctx, newChanListener())
			}

			if got := helloOn(t, socket).Hub; got != tt.hub {
				t.Fatalf("got Hub %v, want %v", got, tt.hub)
			}
		})
	}
}

// A hub stopped by `hostrunner stop` (FrameStop), draining or not,
// confirms the stop and ends at once, as a stopping daemon does:
// ServeApprovals returns and its approval socket takes no connection.
func TestServeApprovalsEndsOnAStop(t *testing.T) {
	for _, tt := range []struct {
		name  string
		drain bool
	}{
		{name: "kill", drain: false},
		{name: "drain", drain: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			al, socket := approvalListener(t)
			dir := t.TempDir()
			standing := daemon.StandingFiles{Path: filepath.Join(dir, "standing"), Lock: filepath.Join(dir, "standing.lock")}
			hub := newServer(t, daemon.WithApprovals(al, ""), daemon.WithHub(standing, 0))
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			served := make(chan error, 1)
			go func() { served <- hub.ServeApprovals(ctx) }()

			c, err := transport.Unix{Path: socket}.Dial(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			defer c.Close()
			_ = c.SetDeadline(time.Now().Add(5 * time.Second))
			if _, err := daemonlist.Hello(c); err != nil {
				t.Fatal(err)
			}
			if err := protocol.WriteJSON(c, protocol.FrameStop, protocol.Stop{Drain: tt.drain}); err != nil {
				t.Fatal(err)
			}
			if f, err := protocol.ReadFrame(c); err != nil || f.Type != protocol.FrameStopping {
				t.Fatalf("got frame %v, %v; want FrameStopping", f.Type, err)
			}
			select {
			case err := <-served:
				if err != nil {
					t.Fatalf("ServeApprovals returned %v, want nil", err)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("ServeApprovals did not return after the stop")
			}
			if c, err := (transport.Unix{Path: socket}).Dial(context.Background()); err == nil {
				c.Close()
				t.Fatal("the approval socket still takes connections")
			}
		})
	}
}

// serveReadingMountCheck makes the session on c, which said Hello, serve
// the hub or daemon as one that reads the notice of a failed mount check
// (protocol.Serve.MountCheck), and waits for it to confirm.
func serveReadingMountCheck(t *testing.T, c net.Conn) {
	t.Helper()
	if err := protocol.WriteJSON(c, protocol.FrameServe, protocol.Serve{MountCheck: true}); err != nil {
		t.Fatal(err)
	}
	if f, err := protocol.ReadFrame(c); err != nil || f.Type != protocol.FrameServing {
		t.Fatalf("frame %v, err %v; want the hub to confirm the session serves", f.Type, err)
	}
}

// mountCheckPasses is a per-request mount check (daemon.WithMountCheck)
// whose stages both pass.
func mountCheckPasses(context.Context) (daemon.MountRequirementsCheck, error) {
	return func([]rules.MountRequirement) error { return nil }, nil
}

// writableConfigFailure is the failed mount check of a container that can
// write the .devcontainer directory of the workspace at containerPath in
// the container.
func writableConfigFailure(containerPath string) *mountcheck.WritableError {
	return &mountcheck.WritableError{
		Container:     "c0ffee",
		Path:          "/host/app/.devcontainer",
		Source:        "/host/app/.devcontainer",
		ContainerPath: containerPath,
	}
}

// requestProcess returns the Server of a request process that relays its
// approvals through the hub on the approval socket at socket
// (daemon.WithSessionSocket), with its standing file in a directory of its
// own, and opts.
func requestProcess(t *testing.T, socket string, opts ...daemon.Option) *daemon.Server {
	t.Helper()
	dir := t.TempDir()
	standing := daemon.StandingFiles{Path: filepath.Join(dir, "standing"), Lock: filepath.Join(dir, "standing.lock")}
	return newServer(t, append([]daemon.Option{daemon.WithSessionSocket(socket, standing)}, opts...)...)
}

// serveOneRequest has srv serve one connection, as a request process
// does (ServeConn), carrying a run of argv, and returns the status frame
// it answers with once ServeConn returned.
func serveOneRequest(t *testing.T, srv *daemon.Server, argv ...string) protocol.Frame {
	t.Helper()
	client, server := net.Pipe()
	defer client.Close()
	done := make(chan struct{})
	go func() {
		defer close(done)
		srv.ServeConn(context.Background(), server)
	}()
	_ = client.SetDeadline(time.Now().Add(5 * time.Second))
	sendRequest(t, client, argv...)
	f := statusFrame(t, client)
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("ServeConn did not return once its request was done")
	}
	return f
}

// wantMountCheckNotice checks that the next frame the session on c reads
// is the notice of a failed mount check want.
func wantMountCheckNotice(t *testing.T, c net.Conn, want protocol.MountCheckFailed) {
	t.Helper()
	_ = c.SetReadDeadline(time.Now().Add(5 * time.Second))
	f, err := protocol.ReadFrame(c)
	var got protocol.MountCheckFailed
	if err == nil && f.Type == protocol.FrameMountCheckFailed {
		err = protocol.DecodeJSON(f, &got)
	}
	if err != nil || f.Type != protocol.FrameMountCheckFailed || got != want {
		t.Fatalf("frame %v %s, err %v; want the notice %+v", f.Type, f.Payload, err, want)
	}
}

// A request process whose attach-time mount check failed tells its hub
// once it joins it, before its request is refused: the hub tells its
// session as a daemon tells it of a failed attach, and keeps the failure
// as its own, which its DaemonInfo carries to a session that says Hello
// later.
func TestAHubTellsItsSessionOfAnAttachFailureARequestProcessForwards(t *testing.T) {
	socket := serveAsHubOrDaemon(t, true)
	c, _ := helloKept(t, socket)
	serveReadingMountCheck(t, c)
	failure := writableConfigFailure(containerRoot + "/.devcontainer")
	srv := requestProcess(t, socket, daemon.WithMountCheck("off", mountCheckPasses))
	srv.MountChecked(time.Time{}, failure)

	if f := serveOneRequest(t, srv, "true"); f.Type != protocol.FrameError {
		t.Fatalf("the request got frame %v, want it refused", f.Type)
	}

	wantMountCheckNotice(t, c, protocol.MountCheckFailed{Error: failure.Error()})
	if got := helloOn(t, socket).MountCheckFailed; got != failure.Error() {
		t.Fatalf("the hub's DaemonInfo carries the failure %q, want %q", got, failure.Error())
	}
}

// olderHub listens on a new approval socket as the hub of a build that
// predates the mount check frames on a relay (protocol.Held.MountChecks):
// it takes one relay, answering FrameHeld as such a hub does, and sends
// on the returned channel the type of each frame the request process sends
// it then, until the connection ends. It returns the socket's path.
func olderHub(t *testing.T) (string, <-chan protocol.FrameType) {
	t.Helper()
	l, socket := approvalListener(t)
	t.Cleanup(func() { l.Close() })
	frames := make(chan protocol.FrameType, 16)
	go func() {
		defer close(frames)
		c, err := l.Accept()
		if err != nil {
			return
		}
		defer c.Close()
		if f, err := protocol.ReadFrame(c); err != nil || f.Type != protocol.FrameRelay {
			return
		}
		if err := protocol.WriteFrame(c, protocol.Frame{
			Type:    protocol.FrameHeld,
			Payload: []byte(`{"approvals":[],"served":true}`),
		}); err != nil {
			return
		}
		for {
			f, err := protocol.ReadFrame(c)
			if err != nil {
				return
			}
			frames <- f.Type
		}
	}()
	return socket, frames
}

// A request process whose hub does not say it takes mount checks
// (protocol.Held.MountChecks), an older hub that would refuse the frame
// and end the relay, sends it no failed attach-time check: its request is
// refused for the failure as before, and the hub gets nothing.
func TestARequestProcessSendsAnOlderHubNoMountCheck(t *testing.T) {
	socket, frames := olderHub(t)
	failure := writableConfigFailure(containerRoot + "/.devcontainer")
	srv := requestProcess(t, socket, daemon.WithMountCheck("off", mountCheckPasses))
	srv.MountChecked(time.Time{}, failure)

	f := serveOneRequest(t, srv, "true")
	var e protocol.Error
	if f.Type != protocol.FrameError || protocol.DecodeJSON(f, &e) != nil || e.Code != protocol.ExitRejected {
		t.Fatalf("the request got frame %v %s, want it refused for the failed check", f.Type, f.Payload)
	}
	var got []protocol.FrameType
	for typ := range frames {
		got = append(got, typ)
	}
	if len(got) != 0 {
		t.Fatalf("the older hub got frames %v, want none", got)
	}
}

// attachedRequestProcess returns the Server of a request process relaying
// through the hub on socket whose attach-time mount check failed with
// failure, or passed for nil, and whose per-request check passes.
func attachedRequestProcess(t *testing.T, socket string, failure error) *daemon.Server {
	t.Helper()
	srv := requestProcess(t, socket, daemon.WithMountCheck("off", mountCheckPasses))
	srv.MountChecked(time.Time{}, failure)
	return srv
}

// waitForHubMountFailure waits until the DaemonInfo of the hub on socket
// carries the failed mount check want, "" for none.
func waitForHubMountFailure(t *testing.T, socket, want string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		got := helloOn(t, socket).MountCheckFailed
		if got == want {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("the hub's DaemonInfo carries the failure %q, want %q", got, want)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// An attach-time check that passes in a later request process reaches the
// hub too, as a daemon's later attach that passes: the hub's DaemonInfo
// carries no failure any more. A session serves the hub, as one does once
// it starts: until then the hub holds its answer to a relay.
func TestAHubForgetsAnAttachFailureOnceALaterAttachPasses(t *testing.T) {
	socket := serveAsHubOrDaemon(t, true)
	c, _ := helloKept(t, socket)
	serveReadingMountCheck(t, c)
	failure := writableConfigFailure(containerRoot + "/.devcontainer")
	serveOneRequest(t, attachedRequestProcess(t, socket, failure), "true")
	waitForHubMountFailure(t, socket, failure.Error())

	if f := serveOneRequest(t, attachedRequestProcess(t, socket, nil), "true"); f.Type != protocol.FrameExit {
		t.Fatalf("the request got frame %v, want it to run", f.Type)
	}

	waitForHubMountFailure(t, socket, "")
}

// Every request process makes the attach-time check, so the hub tells its
// session of its failure once per path and reason, whatever else the
// error says, as of a per-request one, not once per request process, and
// again for another path.
func TestAHubTellsItsSessionOfAnAttachFailureOncePerPathAndReason(t *testing.T) {
	socket := serveAsHubOrDaemon(t, true)
	c, _ := helloKept(t, socket)
	serveReadingMountCheck(t, c)
	first := writableConfigFailure(containerRoot + "/.devcontainer")
	same := writableConfigFailure(containerRoot + "/.devcontainer")
	same.Source += "-elsewhere"
	other := writableConfigFailure(containerRoot + "/.devcontainer/other")

	for _, failure := range []*mountcheck.WritableError{first, same, other} {
		serveOneRequest(t, attachedRequestProcess(t, socket, failure), "true")
		// The hub took the failure, the latest, before the next request
		// process forwards one.
		waitForHubMountFailure(t, socket, failure.Error())
	}

	wantMountCheckNotice(t, c, protocol.MountCheckFailed{Error: first.Error()})
	wantMountCheckNotice(t, c, protocol.MountCheckFailed{Error: other.Error()})
}
