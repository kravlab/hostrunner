package daemon_test

import (
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/kravlab/hostrunner/internal/activation"
	"github.com/kravlab/hostrunner/internal/daemon"
	"github.com/kravlab/hostrunner/internal/protocol"
	"github.com/kravlab/hostrunner/internal/transport"
)

// serveHubWithStandingFile serves a hub until the test ends, its standing
// file holding the standing approvals of argvs, one each, and returns its
// approval socket and the paths of its standing file and that file's lock.
func serveHubWithStandingFile(
	t *testing.T, log *slog.Logger, argvs ...[]string,
) (socket string, files daemon.StandingFiles) {
	t.Helper()
	al, socket := approvalListener(t)
	dir := t.TempDir()
	files = daemon.StandingFiles{Path: filepath.Join(dir, "standing"), Lock: filepath.Join(dir, "standing.lock")}
	err := activation.UpdateStanding(files.Lock, files.Path, func(st *activation.Standing) error {
		for _, argv := range argvs {
			st.Last++
			st.Approvals = append(st.Approvals, protocol.HeldApproval{
				Standing: protocol.Standing{N: st.Last, Argv: argv, Cwd: containerRoot},
			})
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	hub := newLoggingServer(t, log, allowAll{}, daemon.WithApprovals(al, ""), daemon.WithHub(files, 0))
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go hub.ServeApprovals(ctx)
	return socket, files
}

// running asks the daemon or hub on the approval socket at path what it
// runs and holds, as `hostrunner stop` does.
func running(t *testing.T, path string) protocol.RunningList {
	t.Helper()
	c, _ := helloKept(t, path)
	if err := protocol.WriteFrame(c, protocol.Frame{Type: protocol.FrameRunning}); err != nil {
		t.Fatal(err)
	}
	f, err := protocol.ReadFrame(c)
	var list protocol.RunningList
	if err != nil || f.Type != protocol.FrameRunningList || protocol.DecodeJSON(f, &list) != nil {
		t.Fatalf("got frame %v, err %v; want the running list", f.Type, err)
	}
	return list
}

// A hub keeps the standing approvals in its standing file, so its answer
// to FrameRunning counts them from there, as `hostrunner stop` tells what
// ends with it.
func TestAHubCountsTheStandingApprovalsOfItsFileAsRunning(t *testing.T) {
	socket, _ := serveHubWithStandingFile(t, slog.New(slog.DiscardHandler), []string{"touch", "a"}, []string{"touch", "b"})

	got := running(t, socket)

	if got.Standing != 2 || got.Session != 0 {
		t.Fatalf("got %d standing and %d session approvals, want 2 and 0", got.Standing, got.Session)
	}
}

// A hub that cannot read its standing file still answers FrameRunning, so
// that the file cannot keep `hostrunner stop` from stopping it, and logs
// that it did not count the standing approvals, not claiming none in
// silence.
func TestAHubThatCannotReadItsStandingFileStillAnswersRunningAndSaysSo(t *testing.T) {
	var log syncBuffer
	socket, files := serveHubWithStandingFile(t, slog.New(slog.NewTextHandler(&log, nil)), []string{"touch", "a"})
	if err := os.WriteFile(files.Path, []byte("not json\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	got := running(t, socket)

	if got.Standing != 0 || got.Session != 0 {
		t.Fatalf("got %d standing and %d session approvals, want 0 and 0", got.Standing, got.Session)
	}
	if want := "standing approvals not read"; !strings.Contains(log.String(), want) {
		t.Fatalf("the hub logged %q, want it to contain %q", log.String(), want)
	}
}

// stopOn sends a stop request, draining with drain, on the approval
// socket at socket, as `hostrunner stop` does, and returns once the stop
// is confirmed (FrameStopping).
func stopOn(t *testing.T, socket string, drain bool) {
	t.Helper()
	c, _ := helloKept(t, socket)
	if err := protocol.WriteJSON(c, protocol.FrameStop, protocol.Stop{Drain: drain}); err != nil {
		t.Fatal(err)
	}
	if f, err := protocol.ReadFrame(c); err != nil || f.Type != protocol.FrameStopping {
		t.Fatalf("got frame %v, %v; want FrameStopping", f.Type, err)
	}
}

// Once a daemon or a hub has confirmed a stop, draining or not, nothing
// accepts on its sockets, a daemon's two or a hub's approval socket: a
// session dialling right after `hostrunner stop` returns finds no daemon
// there and waits for the next one, rather than reaching one that drops
// it.
func TestNothingAcceptsOnceAStopIsConfirmed(t *testing.T) {
	for _, tt := range []struct {
		name       string
		hub, drain bool
	}{
		{name: "daemon, kill"},
		{name: "daemon, drain", drain: true},
		{name: "hub, kill", hub: true},
		{name: "hub, drain", hub: true, drain: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			al, socket := approvalListener(t)
			sockets := []string{socket}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if tt.hub {
				dir := t.TempDir()
				standing := daemon.StandingFiles{Path: filepath.Join(dir, "standing"), Lock: filepath.Join(dir, "standing.lock")}
				go newServer(t, daemon.WithApprovals(al, ""), daemon.WithHub(standing, 0)).ServeApprovals(ctx)
			} else {
				container := filepath.Join(filepath.Dir(socket), "c.sock")
				l, err := transport.Unix{Path: container}.Listen()
				if err != nil {
					t.Fatal(err)
				}
				sockets = append(sockets, container)
				go newServer(t, daemon.WithApprovals(al, "")).Serve(ctx, l)
			}

			stopOn(t, socket, tt.drain)

			for _, path := range sockets {
				if c, err := (transport.Unix{Path: path}).Dial(context.Background()); err == nil {
					c.Close()
					t.Fatalf("%s takes a connection after the stop was confirmed", filepath.Base(path))
				}
			}
		})
	}
}
