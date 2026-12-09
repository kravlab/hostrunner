package daemon_test

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/kravlab/hostrunner/internal/daemon"
	"github.com/kravlab/hostrunner/internal/protocol"
	"github.com/kravlab/hostrunner/internal/transport"
)

// helloOn says Hello on the approval socket at path, as a session does,
// and returns the daemon's answer.
func helloOn(t *testing.T, path string) protocol.DaemonInfo {
	t.Helper()
	c, err := transport.Unix{Path: path}.Dial(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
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
	return info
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
		{Text: "the armed containers belong to more than one devcontainer config", SeveralConfigs: true},
		{Text: "the container selector picks none of the workspace's containers"},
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
