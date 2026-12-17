package stop_test

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kravlab/hostrunner/internal/activation"
	"github.com/kravlab/hostrunner/internal/allow"
	"github.com/kravlab/hostrunner/internal/allow/allowtest"
	"github.com/kravlab/hostrunner/internal/client"
	"github.com/kravlab/hostrunner/internal/launch"
	"github.com/kravlab/hostrunner/internal/protocol"
	"github.com/kravlab/hostrunner/internal/rules"
	"github.com/kravlab/hostrunner/internal/settings"
	"github.com/kravlab/hostrunner/internal/stop"
	"github.com/kravlab/hostrunner/internal/transport"
)

// busyRules allow the sleep a test keeps a daemon busy with.
const busyRules = validRules + "  - command: sleep\n    args: any\n"

// upConfig is the `up` of a test for the runtime directory dir, serving
// workspace with rulesFile; its new daemon is the test binary. Its allow
// store is empty: nothing is allowed.
func upConfig(t *testing.T, dir, workspace, rulesFile string) launch.Config {
	t.Helper()
	r := restartConfig(t)
	return launch.Config{
		Dir: dir, Workspace: workspace, ContainerWorkspace: "/workspaces/new",
		Daemon: r.Daemon, Client: r.Client,
		Allows:   allow.Store{Dir: filepath.Join(t.TempDir(), "allow")},
		Settings: settings.Settings{RulesFile: rulesFile, Reread: true, ReadyTimeout: 5 * time.Second},
	}
}

// allowedUpConfig is upConfig with the rules file as it is now, and the
// daemon settings, allowed, as a human running `hostrunner allow` would.
func allowedUpConfig(t *testing.T, dir, workspace, rulesFile string) launch.Config {
	t.Helper()
	cfg := upConfig(t, dir, workspace, rulesFile)
	policy, err := rules.Load(rulesFile)
	if err != nil {
		t.Fatal(err)
	}
	allowtest.Allow(t, cfg.Allows, allow.Place{Workspace: workspace, RuntimeDir: dir}, allow.NewTarget(rulesFile, policy.Digest(), cfg.Settings.AllowedSettings()))
	return cfg
}

// runUpRestart runs `up --restart` for up, its commands treated as
// commands says, and returns what it printed and returned.
func runUpRestart(t *testing.T, up launch.Config, commands stop.Commands) (string, error) {
	t.Helper()
	var out strings.Builder
	done := make(chan error, 1)
	go func() { done <- stop.UpRestart(context.Background(), up, commands, strings.NewReader(""), &out) }()
	select {
	case err := <-done:
		return out.String(), err
	case <-time.After(15 * time.Second):
		t.Fatal("up --restart did not end")
		return "", nil
	}
}

// keepBusy runs sleep 60 on d until the test ends or the daemon kills it,
// and waits until d lists it running; the returned channel receives its
// exit code.
func (d *currentDaemon) keepBusy(t *testing.T) <-chan int {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	code := make(chan int, 1)
	tr := transport.Unix{Path: filepath.Join(d.dir, launch.SocketName)}
	go func() {
		code <- client.Run(ctx, tr, []string{"sleep", "60"}, "/workspaces/app", strings.NewReader(""), io.Discard, io.Discard)
	}()
	deadline := time.Now().Add(5 * time.Second)
	for {
		c, err := transport.Unix{Path: launch.ApprovalSocket(d.dir)}.Dial(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		var list protocol.RunningList
		_ = protocol.WriteJSON(c, protocol.FrameHello, protocol.Hello{Version: protocol.ApprovalVersion})
		_, _ = protocol.ReadFrame(c)
		_ = protocol.WriteFrame(c, protocol.Frame{Type: protocol.FrameRunning})
		if f, err := protocol.ReadFrame(c); err == nil {
			_ = protocol.DecodeJSON(f, &list)
		}
		c.Close()
		if len(list.Commands) > 0 {
			return code
		}
		if time.Now().After(deadline) {
			t.Fatal("the command did not start")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestUpRestartWithoutADaemonStartsOne(t *testing.T) {
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	ws := t.TempDir()
	if _, err := runUpRestart(t, allowedUpConfig(t, dir, ws, filepath.Join(ws, "missing.yaml")), stop.Commands{}); err != nil {
		t.Fatalf("up --restart: %v", err)
	}
	if args := newDaemonArgs(t, dir); args == nil {
		t.Fatal("no daemon started")
	}
}

// The new daemon serves what `up` names, its container about to start.
func TestUpRestartReplacesAnIdleDaemon(t *testing.T) {
	d := startCurrentDaemon(t, validRules, true)
	ws := t.TempDir()
	rulesFile := filepath.Join(ws, "hostrun.yaml")
	if err := os.WriteFile(rulesFile, []byte(validRules), 0o600); err != nil {
		t.Fatal(err)
	}
	out, err := runUpRestart(t, allowedUpConfig(t, d.dir, ws, rulesFile), stop.Commands{})
	if err != nil {
		t.Fatalf("up --restart: %v; printed %q", err, out)
	}
	if out != "hostrunner: restarted "+d.dir+"\n" {
		t.Fatalf("printed %q", out)
	}
	d.waitStopped(t)
	args := strings.Join(newDaemonArgs(t, d.dir), " ")
	if !strings.Contains(args, "--workspace "+ws+" --container-workspace /workspaces/new --rules-file "+rulesFile) {
		t.Fatalf("the new daemon runs %q", args)
	}
}

func TestUpRestartOfABusyDaemonWithoutKillFailsAndLeavesIt(t *testing.T) {
	d := startCurrentDaemon(t, busyRules, false)
	code := d.keepBusy(t)
	_, err := runUpRestart(t, allowedUpConfig(t, d.dir, d.workspace, d.rulesFile), stop.Commands{})
	if err == nil || !strings.Contains(err.Error(), "--kill or --wait") {
		t.Fatalf("got %v, want an error naming --kill and --wait", err)
	}
	d.stillServes(t)
	select {
	case c := <-code:
		t.Fatalf("the command ended with %d", c)
	default:
	}
	if args := newDaemonArgs(t, d.dir); args != nil {
		t.Fatalf("a new daemon started: %q", args)
	}
}

func TestUpRestartWithKillReplacesABusyDaemon(t *testing.T) {
	d := startCurrentDaemon(t, busyRules, false)
	code := d.keepBusy(t)
	if out, err := runUpRestart(t, allowedUpConfig(t, d.dir, d.workspace, d.rulesFile), stop.Commands{Answer: stop.Kill}); err != nil {
		t.Fatalf("up --restart --kill: %v; printed %q", err, out)
	}
	d.waitStopped(t)
	select {
	case <-code:
	case <-time.After(5 * time.Second):
		t.Fatal("the running command was not killed")
	}
	if args := newDaemonArgs(t, d.dir); args == nil {
		t.Fatal("no new daemon started")
	}
}

func TestUpRestartWithInvalidRulesLeavesTheDaemon(t *testing.T) {
	d := startCurrentDaemon(t, validRules, false)
	if err := os.WriteFile(d.rulesFile, []byte("rules:\n  - command: git\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := runUpRestart(t, upConfig(t, d.dir, d.workspace, d.rulesFile), stop.Commands{}); err == nil || !strings.Contains(err.Error(), "rules file") {
		t.Fatalf("got %v, want the rules file refused", err)
	}
	d.stillServes(t)
}

// Rules or settings nobody allowed fail the restart before it stops
// anything: the old daemon keeps serving and no new one starts.
func TestUpRestartWithContentNotAllowedLeavesTheDaemon(t *testing.T) {
	d := startCurrentDaemon(t, validRules, false)
	out, err := runUpRestart(t, upConfig(t, d.dir, d.workspace, d.rulesFile), stop.Commands{})
	var na *launch.NotAllowedError
	if !errors.As(err, &na) || !strings.Contains(err.Error(), "hostrunner allow") {
		t.Fatalf("got %v, want a launch.NotAllowedError naming hostrunner allow", err)
	}
	if out != "" {
		t.Fatalf("printed %q, want nothing: no daemon was stopped", out)
	}
	d.stillServes(t)
	if args := newDaemonArgs(t, d.dir); args != nil {
		t.Fatalf("a new daemon started: %q", args)
	}
}

// up --restart with process: per-request installs a new activation socket
// in place of the one `up` installed, armed anew, and starts no request
// process itself, as a connection to its socket would.
func TestUpRestartRecreatesAnIdleActivationSocket(t *testing.T) {
	a := startActivationSocket(t)
	before, err := activation.ReadRecord(activation.RecordFile(a.dir))
	if err != nil {
		t.Fatal(err)
	}
	out, err := runUpRestart(t, a.upConfig(t, settings.ProcessPerRequest), stop.Commands{})
	if err != nil {
		t.Fatalf("up --restart: %v; printed %q", err, out)
	}
	if out != "hostrunner: restarted "+a.dir+"\n" {
		t.Errorf("printed %q", out)
	}
	calls := a.systemctl.Calls()
	stopped := slices.IndexFunc(calls, func(c []string) bool {
		return slices.Equal(c, []string{"--user", "stop", a.socketUnit()})
	})
	if stopped < 0 || !slices.ContainsFunc(calls[stopped+1:], func(c []string) bool {
		return slices.Equal(c, []string{"--user", "start", a.socketUnit()})
	}) {
		t.Errorf("systemctl calls %q, want a stop of %s, then a new start", calls, a.socketUnit())
	}
	after, err := activation.ReadRecord(activation.RecordFile(a.dir))
	if err != nil {
		t.Fatal(err)
	}
	if !after.ArmedAt.After(before.ArmedAt) {
		t.Errorf("arm record armed at %v, want later than %v", after.ArmedAt, before.ArmedAt)
	}
	a.assertKept(t)
	// A request process starts once the activator accepted the connection,
	// which may be after up --restart returned; the one assertKept's check
	// of the socket starts is the only one.
	time.Sleep(500 * time.Millisecond)
	if n := a.startedRequests(t); n != 1 {
		t.Errorf("%d request processes started, want only the one of the check", n)
	}
}

// up --restart with process own over an activation socket removes it and
// starts a daemon in its place, which alone serves the runtime directory.
func TestUpRestartOfAnActivationSocketWithProcessOwnStartsADaemon(t *testing.T) {
	a := startActivationSocket(t)
	out, err := runUpRestart(t, a.upConfig(t, settings.ProcessOwn), stop.Commands{})
	if err != nil {
		t.Fatalf("up --restart: %v; printed %q", err, out)
	}
	if out != "hostrunner: restarted "+a.dir+"\n" {
		t.Errorf("printed %q", out)
	}
	if args := newDaemonArgs(t, a.dir); !slices.Contains(args, "own") {
		t.Errorf("the new daemon runs %q, want process own", args)
	}
	for _, path := range []string{
		filepath.Join(a.unitDir, activation.SocketUnit(a.dir)),
		filepath.Join(a.unitDir, activation.ServiceUnit(a.dir)),
		activation.EnvFile(a.dir), activation.RecordFile(a.dir), activation.RulesCopyFile(a.dir),
	} {
		if _, err := os.Lstat(path); !os.IsNotExist(err) {
			t.Errorf("%s of the activation socket is left (%v)", path, err)
		}
	}
	if a.systemctl.ActivatorRunning(a.socketUnit()) {
		t.Error("the activator of the activation socket still runs")
	}
	if n := a.startedRequests(t); n != 0 {
		t.Errorf("%d request processes started, want none", n)
	}
}

// Without --kill or --wait and with no human to ask, up --restart leaves
// a busy activation socket as it is, as stop does.
func TestUpRestartOfABusyActivationSocketWithoutKillFailsAndLeavesIt(t *testing.T) {
	a := startActivationSocket(t)
	a.startRequest(t)
	out, err := runUpRestart(t, a.upConfig(t, settings.ProcessPerRequest), stop.Commands{})
	if err == nil || err.Error() != a.dir+" runs requests: give --kill or --wait to stop it" {
		t.Fatalf("got %v, want the error naming --kill and --wait; printed %q", err, out)
	}
	if got := a.systemctl.Instances(a.socketUnit()); len(got) != 1 {
		t.Errorf("request processes %q, want the one running", got)
	}
	a.assertKept(t)
}

// up --restart --kill ends the running requests of an activation socket,
// then installs a new one in its place.
func TestUpRestartWithKillRecreatesABusyActivationSocket(t *testing.T) {
	a := startActivationSocket(t)
	a.startRequest(t)
	out, err := runUpRestart(t, a.upConfig(t, settings.ProcessPerRequest), stop.Commands{Answer: stop.Kill})
	if err != nil {
		t.Fatalf("up --restart --kill: %v; printed %q", err, out)
	}
	if got := a.systemctl.Instances(a.socketUnit()); len(got) != 0 {
		t.Errorf("request processes %q still run", got)
	}
	if out != "hostrunner: restarted "+a.dir+"\n" {
		t.Errorf("printed %q", out)
	}
	a.assertKept(t)
}

// up --restart --wait lets the running requests of an activation socket
// finish, and installs the new one only once they have ended.
func TestUpRestartWithWaitRecreatesABusyActivationSocketOnceItsRequestsEnd(t *testing.T) {
	a := startActivationSocket(t)
	request := a.startRequest(t)
	done := make(chan error, 1)
	var out questionOut
	go func() {
		done <- stop.UpRestart(
			context.Background(),
			a.upConfig(t, settings.ProcessPerRequest),
			stop.Commands{Answer: stop.Wait},
			strings.NewReader(""),
			&out,
		)
	}()
	waitFor(t, "the activation socket to stop listening", func() bool { return !a.listens() })
	time.Sleep(300 * time.Millisecond) // a few polls of the wait
	select {
	case err := <-done:
		t.Fatalf("up --restart returned (%v) while a request runs; printed %q", err, out.String())
	default:
	}
	request.Close()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("up --restart --wait: %v; printed %q", err, out.String())
		}
	case <-time.After(stepTimeout):
		t.Fatal("up --restart did not end once the request ended")
	}
	if !strings.HasSuffix(out.String(), "hostrunner: restarted "+a.dir+"\n") {
		t.Errorf("printed %q", out.String())
	}
	a.assertKept(t)
}

// Rules or settings nobody allowed fail up --restart before it stops an
// activation socket: it keeps listening, its record and units untouched,
// and no request process was started.
func TestUpRestartWithContentNotAllowedLeavesTheActivationSocket(t *testing.T) {
	a := startActivationSocket(t)
	record, err := os.ReadFile(activation.RecordFile(a.dir))
	if err != nil {
		t.Fatal(err)
	}
	up := upConfig(t, a.dir, a.workspace, filepath.Join(a.workspace, "hostrun.yaml"))
	up.Process = settings.ProcessPerRequest
	out, err := runUpRestart(t, up, stop.Commands{})
	if _, ok := errors.AsType[*launch.NotAllowedError](err); !ok {
		t.Fatalf("got %v, want a *launch.NotAllowedError; printed %q", err, out)
	}
	if out != "" {
		t.Errorf("printed %q, want nothing: nothing was stopped", out)
	}
	if calls := a.systemctl.Calls(); len(calls) != 3 {
		t.Errorf("systemctl calls %q, want only those of the up", calls)
	}
	if after, err := os.ReadFile(activation.RecordFile(a.dir)); err != nil || string(after) != string(record) {
		t.Errorf("arm record %q (%v) after up --restart, want it untouched: %q", after, err, record)
	}
	if n := a.startedRequests(t); n != 0 {
		t.Errorf("%d request processes started, want none", n)
	}
	a.assertKept(t)
}

// up --restart of a runtime directory without an activation socket
// replaces its daemon as before, leaving the activation socket of another
// runtime directory beside it alone.
func TestUpRestartReplacesADaemonBesideAnActivationSocket(t *testing.T) {
	a := startActivationSocket(t)
	d := a.newDaemonBeside(t, "daemon")
	out, err := runUpRestart(t, allowedUpConfig(t, d.dir, d.workspace, d.rulesFile), stop.Commands{})
	if err != nil {
		t.Fatalf("up --restart: %v; printed %q", err, out)
	}
	if out != "hostrunner: restarted "+d.dir+"\n" {
		t.Errorf("printed %q", out)
	}
	d.waitStopped(t)
	if args := newDaemonArgs(t, d.dir); args == nil {
		t.Fatal("no new daemon started")
	}
	if calls := a.systemctl.Calls(); len(calls) != 3 {
		t.Errorf("systemctl calls %q, want only those of the up of the activation socket", calls)
	}
	a.assertKept(t)
}

// up --restart of a runtime directory where the hub of an approval session
// answers and no activation record is left behaves as up does: with
// process: per-request, the hub is not stopped but keeps serving its
// session, and the activation socket is installed beside it.
func TestUpRestartOfAHubWithoutARecordWithProcessPerRequestLeavesItServing(t *testing.T) {
	systemctl, runtime := installFakeSystemctl(t)
	dir := filepath.Join(runtime, "hr", "id")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	ws, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	h := startBareHubAt(t, dir, ws)
	cfg := allowedUpConfig(t, dir, ws, h.rulesFile)
	cfg.Process = settings.ProcessPerRequest
	out, err := runUpRestart(t, cfg, stop.Commands{})
	if err != nil || out != "" {
		t.Fatalf("up --restart: %v; printed %q, want nothing, as up prints", err, out)
	}
	h.answersAsAHub(t)
	unitDir, ok := activation.UserUnitDir(os.Getenv)
	if !ok {
		t.Fatal("no unit directory")
	}
	if _, found, err := activation.Lookup(dir, unitDir); err != nil || !found {
		t.Errorf("activation socket found %v, %v; want it installed", found, err)
	}
	if calls := systemctl.Calls(); !slices.ContainsFunc(calls, func(c []string) bool {
		return slices.Equal(c, []string{"--user", "start", activation.SocketUnit(dir)})
	}) {
		t.Errorf("systemctl calls %q, want a start of %s", calls, activation.SocketUnit(dir))
	}
}

// up --restart of the hub of an approval session with no activation
// record, with process own, behaves as up does: up itself stops the hub
// and starts the daemon in its place, and nothing is printed.
func TestUpRestartOfAHubWithoutARecordWithProcessOwnStartsADaemon(t *testing.T) {
	h := startBareHub(t)
	cfg := allowedUpConfig(t, h.dir, h.workspace, h.rulesFile)
	cfg.Process = settings.ProcessOwn
	cfg.StopTimeout = 5 * time.Second // what up waits for the hub it stops
	out, err := runUpRestart(t, cfg, stop.Commands{})
	if err != nil || out != "" {
		t.Fatalf("up --restart: %v; printed %q, want nothing, as up prints", err, out)
	}
	h.waitStopped(t)
	if args := newDaemonArgs(t, h.dir); !slices.Contains(args, "own") {
		t.Errorf("the new daemon runs %q, want process own", args)
	}
}
