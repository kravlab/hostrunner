package stop_test

import (
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kravlab/hostrunner/internal/fakedaemon"
	"github.com/kravlab/hostrunner/internal/stop"
)

// startStuckDaemon creates a new runtime directory, serves a stuck daemon
// on it (fakedaemon.ServeStuck) and returns the directory.
func startStuckDaemon(t *testing.T) string {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	fakedaemon.ServeStuck(t, dir)
	return dir
}

// A daemon that has not closed its sockets once the stop timeout is over
// fails the stop, which waits no longer than the timeout.
func TestStopWaitsTheStopTimeoutForTheDaemonToClose(t *testing.T) {
	dir := startStuckDaemon(t)
	start := time.Now()
	_, err := runStop(t, stop.Config{Dir: dir, Commands: stop.Commands{StopTimeout: 200 * time.Millisecond}})
	if err == nil || !strings.Contains(err.Error(), "the daemon did not stop within 200ms") {
		t.Fatalf("got %v, want the stop timeout's error", err)
	}
	if waited := time.Since(start); waited > 5*time.Second {
		t.Errorf("the stop took %v, far beyond the stop timeout", waited)
	}
}
