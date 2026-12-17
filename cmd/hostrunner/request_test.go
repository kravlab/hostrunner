package main

import (
	"io"
	"os"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/kravlab/hostrunner/internal/serving/servingtest"
)

// A request process serves only the one connection socket activation
// handed it, for it: LISTEN_PID must be its own pid and LISTEN_FDS 1, or
// it serves nothing and says why.
func TestCheckActivationNeedsOneDescriptorForThisProcess(t *testing.T) {
	const pid = 4242
	tests := []struct {
		name string
		env  map[string]string
		want string // a part of the error; "" for none
	}{
		{"passed", map[string]string{"LISTEN_PID": "4242", "LISTEN_FDS": "1"}, ""},
		{"no LISTEN_PID", map[string]string{"LISTEN_FDS": "1"}, "LISTEN_PID is not set"},
		{
			"another process's",
			map[string]string{"LISTEN_PID": "4243", "LISTEN_FDS": "1"},
			`LISTEN_PID is "4243", not this process (4242)`,
		},
		{"no number", map[string]string{"LISTEN_PID": "x", "LISTEN_FDS": "1"}, `LISTEN_PID is "x", not this process (4242)`},
		{"no LISTEN_FDS", map[string]string{"LISTEN_PID": "4242"}, "LISTEN_FDS is not set"},
		{"two descriptors", map[string]string{"LISTEN_PID": "4242", "LISTEN_FDS": "2"}, `LISTEN_FDS is "2", want 1`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := checkActivation(servingtest.EnvOf(tt.env), pid)
			if tt.want == "" {
				if err != nil {
					t.Fatalf("got %v, want none", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("got %v, want an error containing %q", err, tt.want)
			}
			if !strings.Contains(err.Error(), "socket activation") {
				t.Errorf("the error %q does not say a request process is started by socket activation", err)
			}
		})
	}
}

// activatedConn makes the descriptor socket activation handed the process
// its connection, closing the descriptor itself, and unsets the variables
// of the activation, so that no command the request runs inherits them.
func TestActivatedConnTakesTheDescriptorAndTheVariables(t *testing.T) {
	fds, err := syscall.Socketpair(syscall.AF_UNIX, syscall.SOCK_STREAM, 0)
	if err != nil {
		t.Fatal(err)
	}
	// Non-blocking, so that the peer's reads take a deadline.
	if err := syscall.SetNonblock(fds[1], true); err != nil {
		t.Fatal(err)
	}
	peer := os.NewFile(uintptr(fds[1]), "peer")
	defer peer.Close()
	for _, name := range []string{"LISTEN_PID", "LISTEN_FDS", "LISTEN_FDNAMES"} {
		t.Setenv(name, "set")
	}

	conn, err := activatedConn(uintptr(fds[0]))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if _, err := peer.WriteString("ping"); err != nil {
		t.Fatal(err)
	}
	got := make([]byte, 4)
	if _, err := io.ReadFull(conn, got); err != nil || string(got) != "ping" {
		t.Errorf("read %q, %v from the connection; want what the peer wrote", got, err)
	}
	// The peer sees the end of the stream once conn is closed only if no
	// other descriptor of the socket stays open: the handed one is closed.
	// Unlike a check of the descriptor number, which another descriptor may
	// reuse, this cannot pass by chance.
	conn.Close()
	if err := peer.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatal(err)
	}
	if n, err := peer.Read(make([]byte, 1)); n != 0 || err != io.EOF {
		t.Errorf(
			"the peer read %d bytes, %v after the connection was closed; "+
				"want the end of the stream, the handed descriptor closed",
			n,
			err,
		)
	}
	for _, name := range []string{"LISTEN_PID", "LISTEN_FDS", "LISTEN_FDNAMES"} {
		if v, ok := os.LookupEnv(name); ok {
			t.Errorf("%s is still set to %q", name, v)
		}
	}
}

// request takes the runtime directory it serves, which it needs.
func TestParseRequestNeedsTheRuntimeDirectory(t *testing.T) {
	if dir, err := parseRequest([]string{"--runtime-dir", "/run/user/1000/hostrunner/id"}, io.Discard); err != nil ||
		dir != "/run/user/1000/hostrunner/id" {
		t.Errorf("got %q, %v; want the runtime directory", dir, err)
	}
	for _, args := range [][]string{nil, {"--runtime-dir", ""}, {"--runtime-dir", "/d", "extra"}} {
		if _, err := parseRequest(args, io.Discard); err == nil ||
			!strings.Contains(err.Error(), "usage: hostrunner request --runtime-dir <dir>") {
			t.Errorf("args %q: got %v, want the usage", args, err)
		}
	}
}
