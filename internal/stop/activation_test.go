package stop_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kravlab/hostrunner/internal/activation"
	"github.com/kravlab/hostrunner/internal/activation/activationtest"
	"github.com/kravlab/hostrunner/internal/launch"
	"github.com/kravlab/hostrunner/internal/settings"
	"github.com/kravlab/hostrunner/internal/stop"
	"github.com/kravlab/hostrunner/internal/transport"
)

// requestEnv makes the test binary, started by an activator of the fake
// systemctl as `<it> request --runtime-dir <dir>`, act as a request
// process: it holds the connection it gets as fd 3 until that closes.
const requestEnv = "HOSTRUNNER_STOP_TEST_REQUEST"

// requestLifetime bounds a fake request process a test failed to end.
const requestLifetime = 2 * time.Minute

// requestFailEnv, set to a non-empty value, makes a fake request process
// exit with status 1 instead of 0 once its connection closes.
const requestFailEnv = "HOSTRUNNER_STOP_TEST_REQUEST_FAIL"

// requestsFileEnv names a file every fake request process appends a line
// to as it starts, so that a test sees how many were started.
const requestsFileEnv = "HOSTRUNNER_STOP_TEST_REQUESTS"

// runFakeRequest is the process a requestEnv test binary runs: it records
// its start (see requestsFileEnv), then exits once its connection, fd 3,
// closes (with status 1 under requestFailEnv), or after requestLifetime.
func runFakeRequest() {
	if file := os.Getenv(requestsFileEnv); file != "" {
		if f, err := os.OpenFile(file, os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o600); err == nil {
			fmt.Fprintln(f, os.Getpid())
			f.Close()
		}
	}
	conn := os.NewFile(3, "connection")
	closed := make(chan struct{})
	go func() {
		_, _ = io.Copy(io.Discard, conn)
		close(closed)
	}()
	select {
	case <-closed:
		if os.Getenv(requestFailEnv) != "" {
			os.Exit(1)
		}
		os.Exit(0)
	case <-time.After(requestLifetime):
		os.Exit(1)
	}
}

// activationSocket is the activation socket a real `up` with process:
// per-request left for a runtime directory of a test, behind the fake
// systemctl, its request processes the test binary (see requestEnv).
type activationSocket struct {
	dir, workspace string
	unitDir        string // the unit directory of the user service manager
	systemctl      *activationtest.Systemctl
}

// startActivationSocket points XDG_RUNTIME_DIR at a short directory of
// its own, installs the fake systemctl and runs a per-request `up` for
// the runtime directory id under the runtime root <XDG_RUNTIME_DIR>/hr,
// its rules file hostrun.yaml in a new workspace, allowed.
func startActivationSocket(t *testing.T) *activationSocket {
	t.Helper()
	runtime, err := os.MkdirTemp("", "hr")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(runtime) })
	if runtime, err = filepath.EvalSymlinks(runtime); err != nil {
		t.Fatal(err)
	}
	t.Setenv("XDG_RUNTIME_DIR", runtime)
	t.Setenv(requestEnv, "1")
	t.Setenv(requestsFileEnv, filepath.Join(runtime, "requests"))
	systemctl := activationtest.Install(t)
	return startActivationSocketAt(t, systemctl, filepath.Join(runtime, "hr", "id"))
}

// startActivationSocketAt runs a per-request `up` for the runtime
// directory dir, under the XDG_RUNTIME_DIR and the fake systemctl
// startActivationSocket set up, for a new workspace.
func startActivationSocketAt(t *testing.T, systemctl *activationtest.Systemctl, dir string) *activationSocket {
	t.Helper()
	ws, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	rulesFile := filepath.Join(ws, "hostrun.yaml")
	if err := os.WriteFile(rulesFile, []byte(validRules), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := allowedUpConfig(t, dir, ws, rulesFile)
	cfg.Process = settings.ProcessPerRequest
	cfg.BuildVersion = "v9.9.9"
	if err := launch.Up(context.Background(), cfg); err != nil {
		t.Fatalf("up: %v; request log %s", err, systemctl.RequestLog())
	}
	unitDir, err := activation.UnitDir(os.Getenv("XDG_RUNTIME_DIR"))
	if err != nil {
		t.Fatal(err)
	}
	return &activationSocket{dir: dir, workspace: ws, unitDir: unitDir, systemctl: systemctl}
}

// socketUnit is the name of the .socket unit of a.
func (a *activationSocket) socketUnit() string { return activation.SocketUnit(a.dir) }

// startedRequests returns how many request processes of the activation
// sockets of the test have started so far (see requestsFileEnv).
func (a *activationSocket) startedRequests(t *testing.T) int {
	t.Helper()
	b, err := os.ReadFile(os.Getenv(requestsFileEnv))
	if os.IsNotExist(err) {
		return 0
	}
	if err != nil {
		t.Fatal(err)
	}
	return strings.Count(string(b), "\n")
}

// upConfig is the allowed `up` of a's runtime directory and workspace, its
// rules file hostrun.yaml there as startActivationSocket's, with process.
func (a *activationSocket) upConfig(t *testing.T, process settings.Process) launch.Config {
	t.Helper()
	cfg := allowedUpConfig(t, a.dir, a.workspace, filepath.Join(a.workspace, "hostrun.yaml"))
	cfg.Process = process
	return cfg
}

// listens reports whether something accepts connections on the socket
// of a. A connection it makes starts a request process, which ends with
// it.
func (a *activationSocket) listens() bool {
	c, err := transport.Unix{Path: launch.Socket(a.dir)}.Dial(context.Background())
	if err != nil {
		return false
	}
	c.Close()
	return true
}

// assertRemoved fails the test unless nothing of a is left: its socket
// file, its unit files and the files beside its runtime directory gone,
// and a daemon-reload after the stop of its socket.
func (a *activationSocket) assertRemoved(t *testing.T) {
	t.Helper()
	for _, path := range []string{
		launch.Socket(a.dir),
		filepath.Join(a.unitDir, activation.SocketUnit(a.dir)),
		filepath.Join(a.unitDir, activation.ServiceUnit(a.dir)),
		activation.EnvFile(a.dir), activation.RecordFile(a.dir), activation.RulesCopyFile(a.dir),
	} {
		if _, err := os.Lstat(path); !os.IsNotExist(err) {
			t.Errorf("%s is left (%v)", path, err)
		}
	}
	calls := a.systemctl.Calls()
	stopped := slices.IndexFunc(calls, func(c []string) bool { return slices.Equal(c, []string{"--user", "stop", a.socketUnit()}) })
	reloaded := slices.IndexFunc(calls[stopped+1:], func(c []string) bool { return slices.Equal(c, []string{"--user", "daemon-reload"}) })
	if stopped < 0 || reloaded < 0 {
		t.Errorf("systemctl calls %q, want a stop of %s, then a daemon-reload", calls, a.socketUnit())
	}
}

// assertKept fails the test unless a is left as it was: listening, its
// unit files and the files beside its runtime directory there.
func (a *activationSocket) assertKept(t *testing.T) {
	t.Helper()
	for _, path := range []string{
		filepath.Join(a.unitDir, activation.SocketUnit(a.dir)),
		filepath.Join(a.unitDir, activation.ServiceUnit(a.dir)),
		activation.EnvFile(a.dir), activation.RecordFile(a.dir), activation.RulesCopyFile(a.dir),
	} {
		if _, err := os.Lstat(path); err != nil {
			t.Errorf("%s is gone: %v", path, err)
		}
	}
	if !a.listens() {
		t.Error("the activation socket no longer listens")
	}
}

// startRequest connects to a, which starts a request process, and waits
// until it is live; closing the connection ends it, which the test's end
// does.
func (a *activationSocket) startRequest(t *testing.T) net.Conn {
	t.Helper()
	before := len(a.systemctl.Instances(a.socketUnit()))
	c, err := transport.Unix{Path: launch.Socket(a.dir)}.Dial(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	waitFor(t, "the request process to start", func() bool { return len(a.systemctl.Instances(a.socketUnit())) > before })
	return c
}

// waitFor fails the test unless cond holds within 5 s, polling it.
func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); !cond(); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
	}
}

func TestStopOfAnIdleActivationSocketRemovesIt(t *testing.T) {
	a := startActivationSocket(t)
	out, err := runStop(t, stop.Config{Dir: a.dir, UnitDir: a.unitDir})
	if err != nil {
		t.Fatalf("stop: %v; printed %q", err, out)
	}
	if out != "hostrunner: stopped "+a.dir+"\n" {
		t.Errorf("printed %q", out)
	}
	if a.listens() {
		t.Error("the activation socket still listens")
	}
	a.assertRemoved(t)
}

// --wait lets the running requests finish: the activation socket stops
// taking new ones at once, and the stop returns, having removed it, only
// once they have ended.
func TestStopWithWaitOfABusyActivationSocketWaitsForItsRequests(t *testing.T) {
	a := startActivationSocket(t)
	request := a.startRequest(t)
	done := make(chan error, 1)
	var out questionOut
	go func() {
		done <- stop.Run(context.Background(), stop.Config{Dir: a.dir, UnitDir: a.unitDir, Commands: stop.Commands{Answer: stop.Wait}}, strings.NewReader(""), &out)
	}()
	waitFor(t, "the activation socket to stop listening", func() bool { return !a.listens() })
	time.Sleep(300 * time.Millisecond) // a few polls of the stop
	select {
	case err := <-done:
		t.Fatalf("the stop returned (%v) while a request runs; printed %q", err, out.String())
	default:
	}
	if got := a.systemctl.Instances(a.socketUnit()); len(got) != 1 {
		t.Fatalf("request processes %q, want the one running", got)
	}
	request.Close()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("stop: %v; printed %q", err, out.String())
		}
	case <-time.After(stepTimeout):
		t.Fatal("the stop did not end once the request ended")
	}
	if !strings.HasSuffix(out.String(), "hostrunner: stopped "+a.dir+"\n") {
		t.Errorf("printed %q", out.String())
	}
	a.assertRemoved(t)
}

// A request process that failed stays listed by the user service manager
// until reset, but runs no request: --wait does not wait for it.
func TestStopWithWaitOfAnActivationSocketWithAFailedRequestDoesNotWaitForIt(t *testing.T) {
	t.Setenv(requestFailEnv, "1")
	a := startActivationSocket(t)
	request := a.startRequest(t)
	request.Close()
	waitFor(t, "the request process to fail", func() bool { return len(a.systemctl.Instances(a.socketUnit())) == 0 })
	done := make(chan error, 1)
	var out questionOut
	go func() {
		done <- stop.Run(context.Background(), stop.Config{Dir: a.dir, UnitDir: a.unitDir, Commands: stop.Commands{Answer: stop.Wait}}, strings.NewReader(""), &out)
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("stop: %v; printed %q", err, out.String())
		}
	case <-time.After(stepTimeout):
		t.Fatalf("the stop waits for a failed request process; printed %q", out.String())
	}
	if !strings.HasSuffix(out.String(), "hostrunner: stopped "+a.dir+"\n") {
		t.Errorf("printed %q", out.String())
	}
	a.assertRemoved(t)
}

// --kill ends the running requests, then removes the activation socket.
func TestStopWithKillOfABusyActivationSocketEndsItsRequests(t *testing.T) {
	a := startActivationSocket(t)
	a.startRequest(t)
	out, err := runStop(t, stop.Config{Dir: a.dir, UnitDir: a.unitDir, Commands: stop.Commands{Answer: stop.Kill}})
	if err != nil {
		t.Fatalf("stop: %v; printed %q", err, out)
	}
	if got := a.systemctl.Instances(a.socketUnit()); len(got) != 0 {
		t.Errorf("request processes %q still run", got)
	}
	if !strings.HasSuffix(out, "hostrunner: stopped "+a.dir+"\n") {
		t.Errorf("printed %q", out)
	}
	a.assertRemoved(t)
}

// Without --kill or --wait and with no human to ask, a busy activation
// socket is left as it is, the error telling which to give.
func TestStopOfABusyActivationSocketNeedsKillOrWaitWithoutATerminal(t *testing.T) {
	a := startActivationSocket(t)
	a.startRequest(t)
	out, err := runStop(t, stop.Config{Dir: a.dir, UnitDir: a.unitDir})
	if err == nil || err.Error() != a.dir+" runs requests: give --kill or --wait to stop it" {
		t.Fatalf("got %v, want the error naming --kill and --wait; printed %q", err, out)
	}
	if got := a.systemctl.Instances(a.socketUnit()); len(got) != 1 {
		t.Errorf("request processes %q, want the one running", got)
	}
	a.assertKept(t)
}

// On a terminal the human is asked what becomes of the requests; q leaves
// the activation socket as it is.
func TestStopOfABusyActivationSocketAnsweredQLeavesItRunning(t *testing.T) {
	a := startActivationSocket(t)
	a.startRequest(t)
	out, err := runStop(t, stop.Config{Dir: a.dir, UnitDir: a.unitDir, Commands: stop.Commands{Terminal: true}}, "q")
	if err == nil || err.Error() != a.dir+" left running" {
		t.Fatalf("got %v, want it left running; printed %q", err, out)
	}
	want := a.dir + " runs 1 requests\nk kills them, w waits for them to finish, q leaves the activation socket running [k/w/q] ? "
	if !strings.HasPrefix(out, want) {
		t.Errorf("printed %q, want it to start with %q", out, want)
	}
	if got := a.systemctl.Instances(a.socketUnit()); len(got) != 1 {
		t.Errorf("request processes %q, want the one running", got)
	}
	a.assertKept(t)
}

// On a terminal, w waits for the requests; Ctrl+C then asks again, and k
// ends those still running, after which the activation socket is
// removed.
func TestStopOfABusyActivationSocketAnsweredWAsksAgainOnCtrlC(t *testing.T) {
	a := startActivationSocket(t)
	a.startRequest(t)
	interrupts := make(chan os.Signal, 1)
	go func() {
		for deadline := time.Now().Add(stepTimeout); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
			if _, err := os.Lstat(launch.Socket(a.dir)); os.IsNotExist(err) {
				interrupts <- os.Interrupt
				return
			}
		}
	}()
	out, err := runStop(t, stop.Config{Dir: a.dir, UnitDir: a.unitDir, Commands: stop.Commands{Terminal: true, Interrupts: interrupts}}, "w", "k")
	if err != nil {
		t.Fatalf("stop: %v; printed %q", err, out)
	}
	for _, want := range []string{
		a.dir + ": waiting for the running requests to finish (Ctrl+C asks again)\n",
		"k kills what still runs, w keeps waiting [k/w] ? ",
		"hostrunner: stopped " + a.dir + "\n",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("printed %q, want it to hold %q", out, want)
		}
	}
	if got := a.systemctl.Instances(a.socketUnit()); len(got) != 0 {
		t.Errorf("request processes %q still run", got)
	}
	a.assertRemoved(t)
}

// Ctrl+C without a terminal ends the wait for the requests, which finish
// on their own: the activation socket is removed all the same.
func TestStopWithWaitEndedByCtrlCWithoutATerminalStillRemovesTheActivationSocket(t *testing.T) {
	a := startActivationSocket(t)
	a.startRequest(t)
	interrupts := make(chan os.Signal, 1)
	go func() {
		for deadline := time.Now().Add(stepTimeout); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
			if _, err := os.Lstat(launch.Socket(a.dir)); os.IsNotExist(err) {
				interrupts <- os.Interrupt
				return
			}
		}
	}()
	out, err := runStop(t, stop.Config{Dir: a.dir, UnitDir: a.unitDir, Commands: stop.Commands{Answer: stop.Wait, Interrupts: interrupts}})
	if err == nil || !strings.Contains(err.Error(), "finish on their own") {
		t.Fatalf("got %v, want an error saying the requests finish on their own; printed %q", err, out)
	}
	if got := a.systemctl.Instances(a.socketUnit()); len(got) != 1 {
		t.Errorf("request processes %q, want the one running", got)
	}
	a.assertRemoved(t)
}

// A failing systemctl stop fails the stop, naming the step, and leaves
// the units and the files beside the runtime directory.
func TestStopOfAnActivationSocketWhoseSystemctlStopFailsKeepsItsFiles(t *testing.T) {
	a := startActivationSocket(t)
	a.systemctl.FailStop("Failed to stop: access denied")
	out, err := runStop(t, stop.Config{Dir: a.dir, UnitDir: a.unitDir})
	if err == nil || !strings.Contains(err.Error(), "stop the activation socket") || !strings.Contains(err.Error(), "access denied") {
		t.Fatalf("got %v, want the failing stop named; printed %q", err, out)
	}
	a.assertKept(t)
}

// newDaemonBeside starts a daemon of this hostrunner for a new runtime
// directory, name, under the runtime root of a.
func (a *activationSocket) newDaemonBeside(t *testing.T, name string) *currentDaemon {
	t.Helper()
	dir := filepath.Join(filepath.Dir(a.dir), name)
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	ws, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return startCurrentDaemonAt(t, dir, ws, validRules, false)
}

// --all stops the daemons and the activation sockets under the runtime
// root alike.
func TestStopAllStopsADaemonAndAnActivationSocket(t *testing.T) {
	a := startActivationSocket(t)
	d := a.newDaemonBeside(t, "daemon")
	out, err := runStop(t, stop.Config{Root: filepath.Dir(a.dir), All: true, UnitDir: a.unitDir})
	if err != nil {
		t.Fatalf("stop: %v; printed %q", err, out)
	}
	if want := "hostrunner: stopped " + d.dir + "\nhostrunner: stopped " + a.dir + "\n"; out != want {
		t.Errorf("printed %q, want %q", out, want)
	}
	d.waitStopped(t)
	a.assertRemoved(t)
}

// lockWaitOut is the output of a stop that tells when the stop says it
// waits for the lock of a runtime directory.
type lockWaitOut struct {
	mu      sync.Mutex
	buf     bytes.Buffer
	waiting chan struct{} // closed once the stop says it waits
	said    bool
}

// Write records p, and closes waiting the first time p says the stop
// waits for another hostrunner up or stop.
func (o *lockWaitOut) Write(p []byte) (int, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if !o.said && bytes.Contains(p, []byte("waiting for another hostrunner up or stop")) {
		o.said = true
		close(o.waiting)
	}
	return o.buf.Write(p)
}

// String returns what the stop printed so far.
func (o *lockWaitOut) String() string {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.buf.String()
}

// A stop that chose the activation socket of a runtime directory, and
// waits for its lock, finds a daemon there once it holds it, a concurrent
// `up` having replaced the activation socket: it stops that daemon and
// leaves the user service manager alone, whose socket unit is gone.
func TestStopOfAnActivationSocketReplacedByADaemonWhileItWaitsForTheLockStopsTheDaemon(t *testing.T) {
	a := startActivationSocket(t)
	unlock, err := launch.LockDir(a.dir)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	out := &lockWaitOut{waiting: make(chan struct{})}
	done := make(chan error, 1)
	go func() { done <- stop.Run(ctx, stop.Config{Dir: a.dir, UnitDir: a.unitDir}, strings.NewReader(""), out) }()
	var released, ended bool
	release := func() {
		if !released {
			released = true
			unlock()
		}
	}
	t.Cleanup(func() {
		release()
		cancel()
		if !ended {
			<-done
		}
	})
	select {
	case <-out.waiting:
	case err := <-done:
		ended = true
		t.Fatalf("the stop ended (%v) before it waited for the lock; printed %q", err, out.String())
	case <-time.After(stepTimeout):
		t.Fatalf("the stop did not wait for the lock; printed %q", out.String())
	}

	// What a concurrent `up` does under the lock: it ends the activation
	// socket (see launch.Prepared.UpLocked), then starts a daemon.
	socket, err := launch.NewActivationSocket(a.dir, a.unitDir)
	if err != nil {
		t.Fatal(err)
	}
	if err := socket.Stop(ctx, 5*time.Second); err != nil {
		t.Fatal(err)
	}
	if err := socket.Remove(ctx, 5*time.Second); err != nil {
		t.Fatal(err)
	}
	d := startCurrentDaemonAt(t, a.dir, a.workspace, validRules, false)
	swapped := len(a.systemctl.Calls())
	release()

	select {
	case err := <-done:
		ended = true
		if err != nil {
			t.Fatalf("stop: %v; printed %q", err, out.String())
		}
	case <-time.After(stepTimeout):
		t.Fatalf("the stop did not end; printed %q", out.String())
	}
	d.waitStopped(t)
	for _, call := range a.systemctl.Calls()[swapped:] {
		if slices.Contains(call, "stop") {
			t.Errorf("systemctl call %q after the activation socket was replaced, want none that stops", call)
		}
	}
}

// An activation socket whose arm record cannot be read does not keep --all
// from stopping the others: it is reported, and counts as not stopped.
func TestStopAllReportsAnActivationSocketWithAnUnreadableRecordAndStopsTheOthers(t *testing.T) {
	a := startActivationSocket(t)
	bad := filepath.Join(filepath.Dir(a.dir), "bad")
	if err := activation.InstallUnits(a.unitDir, bad, launch.Socket(bad), "/opt/hostrunner"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(activation.RecordFile(bad), []byte("not json\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	out, err := runStop(t, stop.Config{Root: filepath.Dir(a.dir), All: true, UnitDir: a.unitDir})
	if err == nil || err.Error() != "1 of 2 not stopped" {
		t.Errorf("got %v, want an error saying 1 of 2 were not stopped; printed %q", err, out)
	}
	if !strings.Contains(out, "hostrunner: stopped "+a.dir+"\n") {
		t.Errorf("printed %q, want the good activation socket stopped", out)
	}
	if !strings.Contains(out, "hostrunner: "+bad+": ") || !strings.Contains(out, activation.RecordFile(bad)) {
		t.Errorf("printed %q, want the unreadable record of %s reported", out, bad)
	}
	a.assertRemoved(t)
}

// --choose lists the daemons and the activation sockets together, by
// runtime directory, an activation socket with what its arm record says,
// and stops the one chosen.
func TestStopChooseListsAnActivationSocketBesideADaemon(t *testing.T) {
	a := startActivationSocket(t)
	d := a.newDaemonBeside(t, "daemon")
	out, err := runStop(t, stop.Config{Root: filepath.Dir(a.dir), Choose: true, UnitDir: a.unitDir, BuildVersion: "v9.9.9"}, "2")
	if err != nil {
		t.Fatalf("stop: %v; printed %q", err, out)
	}
	lines := strings.Split(out, "\n")
	if len(lines) < 3 || lines[0] != "daemons:" || !strings.Contains(lines[1], d.workspace) {
		t.Fatalf("printed %q, want the daemon listed first", out)
	}
	for _, want := range []string{"2   " + a.workspace + "   v9.9.9 ", "   per-request   (container /workspaces/new)"} {
		if !strings.Contains(lines[2], want) {
			t.Errorf("listed the activation socket as %q, want it to hold %q", lines[2], want)
		}
	}
	if !strings.HasSuffix(out, "hostrunner: stopped "+a.dir+"\n") {
		t.Errorf("printed %q", out)
	}
	a.assertRemoved(t)
	d.stillServes(t)
}

// Without --dir, --all or --choose, the activation socket whose workspace
// holds the current directory is stopped, not a daemon beside it.
func TestStopPicksTheActivationSocketServingTheCurrentDirectory(t *testing.T) {
	a := startActivationSocket(t)
	d := a.newDaemonBeside(t, "daemon")
	out, err := runStop(t, stop.Config{Root: filepath.Dir(a.dir), Cwd: filepath.Join(a.workspace, "sub"), UnitDir: a.unitDir})
	if err != nil {
		t.Fatalf("stop: %v; printed %q", err, out)
	}
	if out != "hostrunner: stopped "+a.dir+"\n" {
		t.Errorf("printed %q", out)
	}
	a.assertRemoved(t)
	d.stillServes(t)
}

// perRequestRules are the variables of a restart whose new up takes the
// rules file hostrun.yaml in its workspace, as startActivationSocket's
// does, with process: per-request.
var perRequestRules = map[string]string{"HOSTRUNNER_RULES_FILE": "hostrun.yaml", "HOSTRUNNER_PROCESS": "per-request"}

// perRequestRestart is restartConfig with the settings resolved from
// perRequestRules.
func perRequestRestart(t *testing.T) *stop.Restart {
	t.Helper()
	r := restartConfig(t)
	r.Settings = resolving(t, perRequestRules)
	r.WorkspaceSettings = workspaceFile(t, perRequestRules)
	return r
}

// A restart of an activation socket installs a new one in its place, armed
// anew.
func TestRestartRecreatesTheActivationSocket(t *testing.T) {
	a := startActivationSocket(t)
	before, err := activation.ReadRecord(activation.RecordFile(a.dir))
	if err != nil {
		t.Fatal(err)
	}
	r := perRequestRestart(t)
	allowRestart(t, r, a.workspace, a.dir)
	out, err := runStop(t, stop.Config{Dir: a.dir, UnitDir: a.unitDir, Restart: r, BuildVersion: "v9.9.10"})
	if err != nil {
		t.Fatalf("restart: %v; printed %q", err, out)
	}
	if out != "hostrunner: restarted "+a.dir+"\n" {
		t.Errorf("printed %q", out)
	}
	calls := a.systemctl.Calls()
	if starts := slices.IndexFunc(calls[2:], func(c []string) bool { return slices.Equal(c, []string{"--user", "start", a.socketUnit()}) }); starts < 0 {
		t.Errorf("systemctl calls %q, want a new start of %s", calls, a.socketUnit())
	}
	after, err := activation.ReadRecord(activation.RecordFile(a.dir))
	if err != nil {
		t.Fatal(err)
	}
	if !after.ArmedAt.After(before.ArmedAt) || after.Workspace != a.workspace || after.ContainerWorkspace != before.ContainerWorkspace || after.BuildVersion != "v9.9.10" {
		t.Errorf("arm record %+v after the restart, want one armed later for %s, %s, build v9.9.10 (was %+v)", after, a.workspace, before.ContainerWorkspace, before)
	}
	if !a.listens() {
		t.Error("the new activation socket does not listen")
	}
}

// Rules not allowed fail the restart before the activation socket stops:
// it keeps listening, its record and units untouched.
func TestRestartOfAnActivationSocketWithRulesNotAllowedLeavesItRunning(t *testing.T) {
	a := startActivationSocket(t)
	record, err := os.ReadFile(activation.RecordFile(a.dir))
	if err != nil {
		t.Fatal(err)
	}
	out, err := runStop(t, stop.Config{Dir: a.dir, UnitDir: a.unitDir, Restart: perRequestRestart(t)})
	if _, ok := errors.AsType[*launch.NotAllowedError](err); !ok || !strings.Contains(err.Error(), "the activation socket keeps running") {
		t.Fatalf("got %v, want a *launch.NotAllowedError saying the activation socket keeps running; printed %q", err, out)
	}
	if after, err := os.ReadFile(activation.RecordFile(a.dir)); err != nil || string(after) != string(record) {
		t.Errorf("arm record %q (%v) after the restart, want it untouched: %q", after, err, record)
	}
	a.assertKept(t)
	if calls := a.systemctl.Calls(); len(calls) != 2 {
		t.Errorf("systemctl calls %q, want only those of the up", calls)
	}
}

// An arm record naming no workspace (written by an older `up`) fails the
// restart before any settings are resolved: the activation socket keeps
// running, nothing of it stopped.
func TestRestartOfAnActivationSocketWhoseArmRecordNamesNoWorkspaceLeavesItRunning(t *testing.T) {
	a := startActivationSocket(t)
	record, err := activation.ReadRecord(activation.RecordFile(a.dir))
	if err != nil {
		t.Fatal(err)
	}
	record.Workspace = ""
	if err := activation.WriteRecord(activation.RecordFile(a.dir), record); err != nil {
		t.Fatal(err)
	}
	out, err := runStop(t, stop.Config{Dir: a.dir, UnitDir: a.unitDir, Restart: perRequestRestart(t)})
	if err == nil || !strings.Contains(err.Error(), a.dir) || !strings.Contains(err.Error(), "names no workspace") {
		t.Fatalf("got %v, want an error naming %s and saying its arm record names no workspace; printed %q", err, a.dir, out)
	}
	a.assertKept(t)
	if calls := a.systemctl.Calls(); len(calls) != 2 {
		t.Errorf("systemctl calls %q, want only those of the up", calls)
	}
}

// A restart whose settings now say own replaces the activation socket with
// a daemon, saying what the settings change of what its arm record holds.
func TestRestartOfAnActivationSocketSaysAndStartsAProcessChange(t *testing.T) {
	a := startActivationSocket(t)
	vars := map[string]string{"HOSTRUNNER_RULES_FILE": "hostrun.yaml", "HOSTRUNNER_PROCESS": "own"}
	r := restartConfig(t)
	r.Settings = resolving(t, vars)
	r.WorkspaceSettings = workspaceFile(t, vars)
	allowRestart(t, r, a.workspace, a.dir)
	out, err := runStop(t, stop.Config{Dir: a.dir, UnitDir: a.unitDir, Restart: r})
	if err != nil {
		t.Fatalf("restart: %v; printed %q", err, out)
	}
	if want := "hostrunner: restarted " + a.dir + "; process per-request → own\n"; out != want {
		t.Errorf("printed %q, want %q", out, want)
	}
	if args := newDaemonArgs(t, a.dir); !slices.Contains(args, "own") {
		t.Errorf("the new daemon runs %q, want process own", args)
	}
	for _, path := range []string{filepath.Join(a.unitDir, activation.SocketUnit(a.dir)), activation.RecordFile(a.dir)} {
		if _, err := os.Lstat(path); !os.IsNotExist(err) {
			t.Errorf("%s of the activation socket is left (%v)", path, err)
		}
	}
}
