// Package fakedaemon is for tests: it stands in for a daemon on its
// approval socket, answering each hello with the daemon information a
// test gives and nothing else (Serve), or confirming a stop it never
// carries out (ServeStuck).
package fakedaemon

import (
	"net"
	"testing"

	"github.com/kravlab/hostrunner/internal/launch"
	"github.com/kravlab/hostrunner/internal/protocol"
	"github.com/kravlab/hostrunner/internal/transport"
)

// Serve listens on the approval socket of the runtime directory dir until
// the test ends, and answers a connection that opens with FrameHello with
// FrameDaemonInfo carrying what info returns, called anew for each hello.
// It reads nothing more from a connection and then closes it.
func Serve(t testing.TB, dir string, info func() protocol.DaemonInfo) {
	t.Helper()
	l, err := transport.Unix{Path: launch.ApprovalSocket(dir)}.Listen()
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
					_ = protocol.WriteJSON(c, protocol.FrameDaemonInfo, info())
				}
			}(c)
		}
	}()
}

// ServeStuck listens on the approval socket of the runtime directory dir
// until the test ends as a daemon that runs no command and confirms a
// stop (FrameStopping) but closes neither the socket nor the connection:
// a stop of it waits its whole stop timeout, then fails. It answers
// FrameHello with a DaemonInfo that says it stops, FrameRunning with an
// empty list and FrameStop with FrameStopping; any other frame ends the
// connection.
func ServeStuck(t testing.TB, dir string) {
	t.Helper()
	l, err := transport.Unix{Path: launch.ApprovalSocket(dir)}.Listen()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	serve := func(c net.Conn) { // until the stop hangs up
		defer c.Close()
		answers := map[protocol.FrameType]func() error{
			protocol.FrameHello: func() error {
				info := protocol.DaemonInfo{Version: protocol.ApprovalVersion, Stops: true}
				return protocol.WriteJSON(c, protocol.FrameDaemonInfo, info)
			},
			protocol.FrameRunning: func() error {
				return protocol.WriteJSON(c, protocol.FrameRunningList, protocol.RunningList{})
			},
			protocol.FrameStop: func() error { return protocol.WriteJSON(c, protocol.FrameStopping, struct{}{}) },
		}
		for {
			f, err := protocol.ReadFrame(c)
			if err != nil {
				return
			}
			if answer := answers[f.Type]; answer == nil || answer() != nil {
				return
			}
		}
	}
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			go serve(c)
		}
	}()
}
