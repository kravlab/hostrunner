package stop_test

import (
	"context"
	"errors"
	"flag"
	"io"
	"log/slog"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kravlab/hostrunner/internal/allow"
	"github.com/kravlab/hostrunner/internal/allow/allowtest"
	"github.com/kravlab/hostrunner/internal/daemon"
	"github.com/kravlab/hostrunner/internal/daemonlist"
	"github.com/kravlab/hostrunner/internal/launch"
	"github.com/kravlab/hostrunner/internal/procgroup"
	"github.com/kravlab/hostrunner/internal/procgroup/procgrouptest"
	"github.com/kravlab/hostrunner/internal/protocol"
	"github.com/kravlab/hostrunner/internal/rules"
	"github.com/kravlab/hostrunner/internal/selector"
	"github.com/kravlab/hostrunner/internal/settings"
	"github.com/kravlab/hostrunner/internal/shared"
	"github.com/kravlab/hostrunner/internal/stop"
	"github.com/kravlab/hostrunner/internal/transport"
	"github.com/kravlab/hostrunner/internal/watch"
	"github.com/kravlab/hostrunner/internal/workspace"
	"golang.org/x/sys/unix"
)

// newDaemonEnv makes the test binary, started by a restart as
// `<it> serve …`, act as the new daemon: it records its arguments in
// new.args beside its socket, listens on the socket, and answers every
// arm request on its approval socket, where `up` arms it. Started as
// `<it> shared --socket …`, it acts as the shared process: it takes the
// daemon an AddDaemon request asks for, and acts as that daemon, recording
// the arguments of the request. Either way, the variable names a
// directory of the test that started it, where it records its pid in a
// file named after it, for the test to kill it when it ends (see
// restartConfig): neither a fake daemon nor its shared process ends by
// itself, as nothing stops the daemon and it watches no container.
const newDaemonEnv = "HOSTRUNNER_STOP_TEST_NEW_DAEMON"

// runNewDaemon is the process a newDaemonEnv test binary runs, once it has
// recorded its pid in the directory the variable names.
func runNewDaemon() {
	pid := strconv.Itoa(os.Getpid())
	if err := os.WriteFile(filepath.Join(os.Getenv(newDaemonEnv), pid), []byte(pid), 0o600); err != nil {
		os.Exit(3)
	}
	if os.Args[1] == "shared" {
		runSharedProcess()
		return
	}
	serveNewDaemon(context.Background(), os.Args[1:])
}

// runSharedProcess is the shared process a newDaemonEnv test binary runs,
// listening on the control socket of its --socket argument.
func runSharedProcess() {
	var control string
	for i, a := range os.Args {
		if a == "--socket" && i+1 < len(os.Args) {
			control = os.Args[i+1]
		}
	}
	l, err := transport.Unix{Path: control}.Listen()
	if err != nil {
		os.Exit(3)
	}
	prepare := func(args, _ []string) (shared.Daemon, error) {
		return shared.Daemon{
			Socket: "",
			Log:    nopWriteCloser{io.Discard},
			Serve: func(ctx context.Context) error {
				serveNewDaemon(ctx, args)
				return nil
			},
		}, nil
	}
	_ = shared.Serve(context.Background(), l, prepare, time.Minute, slog.New(slog.DiscardHandler))
}

// nopWriteCloser is a WriteCloser whose Close does nothing.
type nopWriteCloser struct{ io.Writer }

func (nopWriteCloser) Close() error { return nil }

// serveNewDaemon acts as the new daemon started with args, the arguments
// of `hostrunner serve` as a restart gives them, until ctx ends.
func serveNewDaemon(ctx context.Context, args []string) {
	socket := ""
	for i, a := range args {
		if a == "--socket" && i+1 < len(args) {
			socket = args[i+1]
		}
	}
	dir := filepath.Dir(socket)
	_ = os.WriteFile(filepath.Join(dir, "new.args"), []byte(strings.Join(args, "\n")), 0o600)
	l, err := transport.Unix{Path: socket}.Listen()
	if err != nil {
		os.Exit(3)
	}
	defer l.Close() // listening until the process exits; nothing on it is answered
	al, err := transport.Unix{Path: launch.ApprovalSocket(dir)}.Listen()
	if err != nil {
		os.Exit(3)
	}
	defer context.AfterFunc(ctx, func() { al.Close() })()
	for {
		c, err := al.Accept()
		if err != nil {
			return
		}
		go func(c net.Conn) {
			defer c.Close()
			if f, err := protocol.ReadFrame(c); err == nil && f.Type == protocol.FrameArm {
				_ = protocol.WriteJSON(c, protocol.FrameArmed, protocol.Armed{})
			}
		}(c)
	}
}

// staticClientDir holds the static client; TestMain removes it.
var staticClientDir string

// staticClient builds, once per test run, a CGO-free program for a
// restart to install as the hostrun client.
var staticClient = sync.OnceValues(func() (string, error) {
	dir, err := os.MkdirTemp("", "hr-stop-static")
	if err != nil {
		return "", err
	}
	staticClientDir = dir
	src := filepath.Join(dir, "main.go")
	if err := os.WriteFile(src, []byte("package main\nfunc main() {}\n"), 0o600); err != nil {
		return "", err
	}
	bin := filepath.Join(dir, "hostrun")
	cmd := exec.Command("go", "build", "-o", bin, src)
	cmd.Env = append(os.Environ(), "CGO_ENABLED=0")
	if out, err := cmd.CombinedOutput(); err != nil {
		return "", &exec.ExitError{Stderr: out}
	}
	return bin, nil
})

// resolving returns how a test's restart resolves the new daemon's
// settings: from restart's flags args and the variables vars alone, as
// the terminal running restart would give them, and the container
// selector the running daemon reports.
func resolving(t *testing.T, vars map[string]string, args ...string) func(workspace string, running map[string]string) (settings.Resolved, error) {
	t.Helper()
	var f settings.Flags
	fs := flag.NewFlagSet("restart", flag.ContinueOnError)
	f.RegisterRestart(fs)
	if err := fs.Parse(args); err != nil {
		t.Fatal(err)
	}
	return func(workspace string, running map[string]string) (settings.Resolved, error) {
		return f.ResolveRestart(func(name string) string { return vars[name] }, workspace, running)
	}
}

// workspaceFile returns how a test's restart names the new daemon's
// workspace settings file: from restart's flags args and the variables
// vars alone, as the terminal running restart would give them.
func workspaceFile(t *testing.T, vars map[string]string, args ...string) func(workspace string) (string, error) {
	t.Helper()
	var f settings.Flags
	fs := flag.NewFlagSet("restart", flag.ContinueOnError)
	f.RegisterRestart(fs)
	if err := fs.Parse(args); err != nil {
		t.Fatal(err)
	}
	return func(workspace string) (string, error) {
		return f.WorkspaceFile(func(name string) string { return vars[name] }, workspace)
	}
}

// besideRules are the variables of a restart whose new daemon takes the
// rules file hostrun.yaml in its workspace, as a current daemon of the
// tests does.
var besideRules = map[string]string{"HOSTRUNNER_RULES_FILE": "hostrun.yaml"}

// restartConfig is how a test restarts: the test binary as the new
// daemon, a static client, the settings resolved from besideRules,
// runtimes asked for an older daemon's container, and an allow store of
// the test's own, which allows nothing (see allowRestart). Every process
// of the test binary its restarts start, the new daemon or the shared
// process that holds it, is killed when the test ends, before its
// directories are removed, whether the test looks at it or not; the test
// fails if one does not end.
func restartConfig(t *testing.T, runtimes ...watch.Runtime) *stop.Restart {
	t.Helper()
	client, err := staticClient()
	if err != nil {
		t.Fatalf("build static client: %v", err)
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	pids := t.TempDir()
	t.Setenv(newDaemonEnv, pids)
	t.Cleanup(func() { killNewDaemons(t, pids) })
	return &stop.Restart{Daemon: exe, Client: client, Settings: resolving(t, besideRules), WorkspaceSettings: workspaceFile(t, besideRules), Runtimes: runtimes, Allows: allow.Store{Dir: filepath.Join(t.TempDir(), "allow")}}
}

// allowRestart allows, as a human running `hostrunner allow` would, what
// a restart with r starts for the host workspace workspace in each of the
// runtime directories dirs, those of the daemons it replaces, which report
// no settings: its rules file as it is now, with the daemon settings r
// resolves for it.
func allowRestart(t *testing.T, r *stop.Restart, workspace string, dirs ...string) {
	t.Helper()
	allowRestartOf(t, r, workspace, nil, dirs...)
}

// allowRestartOf is allowRestart for daemons that report the settings
// running (see daemon.WithSettings): the daemon settings r resolves for the
// restart are resolved with the container selector in running.
func allowRestartOf(t *testing.T, r *stop.Restart, workspace string, running map[string]string, dirs ...string) {
	t.Helper()
	s, err := r.Settings(workspace, running)
	if err != nil {
		t.Fatal(err)
	}
	policy, err := rules.Load(s.RulesFile)
	if err != nil {
		t.Fatal(err)
	}
	for _, dir := range dirs {
		allowtest.Allow(t, r.Allows, allow.Place{Workspace: workspace, RuntimeDir: dir}, allow.NewTarget(s.RulesFile, policy.Digest(), s.Settings.AllowedSettings()))
	}
}

// killNewDaemons kills each process of the test binary that recorded its
// pid in the directory pids (see runNewDaemon), as killNewDaemon does.
func killNewDaemons(t *testing.T, pids string) {
	t.Helper()
	entries, err := os.ReadDir(pids)
	if err != nil {
		t.Errorf("the pids of the new daemons: %v", err)
		return
	}
	for _, e := range entries {
		pid, ok := procgrouptest.ReadPID(filepath.Join(pids, e.Name()))
		if !ok {
			t.Errorf("no pid in %s", filepath.Join(pids, e.Name()))
			continue
		}
		killNewDaemon(t, pid)
	}
}

// killNewDaemon kills the process pid of the test binary with SIGKILL and
// waits, five seconds at most, until every thread of it has exited,
// failing the test otherwise. It waits on a pidfd, which turns readable
// only then, and so only once the process has closed its sockets: a zombie
// pid is no such sign, as the main thread of a Go process can be one while
// its other threads still exit. A process already gone is not waited for.
func killNewDaemon(t *testing.T, pid int) {
	t.Helper()
	fd, err := unix.PidfdOpen(pid, 0)
	if errors.Is(err, unix.ESRCH) {
		return
	}
	if err != nil {
		t.Errorf("pidfd of the new daemon %d: %v", pid, err)
		return
	}
	defer unix.Close(fd)
	if err := unix.PidfdSendSignal(fd, unix.SIGKILL, nil, 0); err != nil && !errors.Is(err, unix.ESRCH) {
		t.Errorf("kill the new daemon %d: %v", pid, err)
		return
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		timeoutMs := int(max(time.Until(deadline), 0).Milliseconds())
		n, err := unix.Poll([]unix.PollFd{{Fd: int32(fd), Events: unix.POLLIN}}, timeoutMs)
		switch {
		case errors.Is(err, unix.EINTR):
			continue
		case err != nil:
			t.Errorf("wait for the new daemon %d: %v", pid, err)
		case n == 0:
			t.Errorf("the new daemon %d did not end on SIGKILL", pid)
		}
		return
	}
}

// newDaemonArgs returns the arguments the new daemon of dir started
// with, or nil if none started; restartConfig kills it when the test ends.
func newDaemonArgs(t *testing.T, dir string) []string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(dir, "new.args"))
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	return strings.Split(string(b), "\n")
}

// currentDaemon is a daemon of this hostrunner serving a runtime
// directory in the test, which saw its armed container stopped as
// containerStopped says.
type currentDaemon struct {
	dir, workspace, rulesFile string
	served                    chan error // receives what Serve returned
}

// startCurrentDaemon starts a daemon of this hostrunner for a new runtime
// directory, with the rules in rulesText and the Server options opts
// besides its approval socket; it stops when the test ends.
func startCurrentDaemon(t *testing.T, rulesText string, containerStopped bool, opts ...daemon.Option) *currentDaemon {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	ws, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return startCurrentDaemonAt(t, dir, ws, rulesText, containerStopped, opts...)
}

// startCurrentDaemonAt is startCurrentDaemon for the existing runtime
// directory dir and the host workspace ws, which another daemon may
// serve too.
func startCurrentDaemonAt(t *testing.T, dir, ws, rulesText string, containerStopped bool, opts ...daemon.Option) *currentDaemon {
	t.Helper()
	rulesFile := filepath.Join(ws, "hostrun.yaml")
	if err := os.WriteFile(rulesFile, []byte(rulesText), 0o600); err != nil {
		t.Fatal(err)
	}
	policy, err := rules.Load(rulesFile)
	if err != nil {
		t.Fatal(err)
	}
	mapper, err := workspace.NewMapper(ws, "/workspaces/app")
	if err != nil {
		t.Fatal(err)
	}
	l, err := transport.Unix{Path: filepath.Join(dir, launch.SocketName)}.Listen()
	if err != nil {
		t.Fatal(err)
	}
	al, err := transport.Unix{Path: launch.ApprovalSocket(dir)}.Listen()
	if err != nil {
		t.Fatal(err)
	}
	srv := daemon.New(mapper, policy, slog.New(slog.DiscardHandler), append([]daemon.Option{
		daemon.WithApprovals(al, rulesFile), daemon.WithContainerStopped(func() bool { return containerStopped }),
	}, opts...)...)
	ctx, cancel := context.WithCancel(context.Background())
	d := &currentDaemon{dir: dir, workspace: ws, rulesFile: rulesFile, served: make(chan error, 1)}
	go func() { d.served <- srv.Serve(ctx, l) }()
	t.Cleanup(cancel)
	return d
}

// waitStopped fails the test unless the daemon stops within 5 s.
func (d *currentDaemon) waitStopped(t *testing.T) {
	t.Helper()
	select {
	case err := <-d.served:
		if err != nil {
			t.Fatalf("Serve: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the daemon did not stop")
	}
}

// running fails the test unless the daemon still serves.
func (d *currentDaemon) stillServes(t *testing.T) {
	t.Helper()
	select {
	case err := <-d.served:
		t.Fatalf("the daemon stopped: %v", err)
	default:
	}
}

// startBareHub starts, for a new runtime directory, the hub of an approval
// session with no activation record: it is what keeps running when a
// stop of its activation socket is interrupted while the requests drain
// (see stopActivation). It ends when the test does; served receives what
// it returned once it has ended.
func startBareHub(t *testing.T) *currentDaemon {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	ws, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return startBareHubAt(t, dir, ws)
}

// startBareHubAt is startBareHub for the existing runtime directory dir
// and the host workspace ws.
func startBareHubAt(t *testing.T, dir, ws string) *currentDaemon {
	t.Helper()
	rulesFile := filepath.Join(ws, "hostrun.yaml")
	if err := os.WriteFile(rulesFile, []byte(validRules), 0o600); err != nil {
		t.Fatal(err)
	}
	return &currentDaemon{dir: dir, workspace: ws, rulesFile: rulesFile, served: startHubAt(t, dir, ws)}
}

// answersAsAHub fails the test unless the hub of d still answers a hello
// on its approval socket as a hub.
func (d *currentDaemon) answersAsAHub(t *testing.T) {
	t.Helper()
	d.stillServes(t)
	info, err := daemonlist.Probe(context.Background(), launch.ApprovalSocket(d.dir))
	if err != nil || !info.Hub {
		t.Fatalf("hello to %s: %+v, %v; want the answer of a hub", d.dir, info, err)
	}
}

// fakeRuntime reports one container for every label filter, running as
// running says. It carries the filter's label, as a container a runtime
// lists by that filter does; a filter with any value gets an empty value.
type fakeRuntime struct{ running bool }

func (r fakeRuntime) Containers(_ context.Context, filter selector.LabelFilter) ([]watch.Container, error) {
	value := filter.Value
	if filter.AnyValue {
		value = ""
	}
	return []watch.Container{{ID: "c", Labels: map[string]string{filter.Name: value}, Running: r.running, StartedAt: time.Now()}}, nil
}

func (r fakeRuntime) MountTable(context.Context, int) ([]watch.MountPoint, error) {
	return nil, nil
}

func (r fakeRuntime) ProcessExists(int) bool { return false }

const validRules = "rules:\n  - command: echo\n    args: any\n"

// rereading makes a current daemon one that rereads its rules file by
// itself, as `serve` without --no-reread does, though not before the
// test is over.
var rereading = []daemon.Option{
	daemon.WithReread("", func() (daemon.Policy, string, error) { return nil, "", errors.New("not reread in this test") }),
	daemon.WithRereadEvery(time.Hour),
}

func TestRestartReplacesTheDaemon(t *testing.T) {
	d := startCurrentDaemon(t, validRules, false, rereading...)
	r := restartConfig(t)
	allowRestart(t, r, d.workspace, d.dir)
	out, err := runStop(t, stop.Config{Dir: d.dir, Restart: r})
	if err != nil {
		t.Fatalf("restart: %v; printed %q", err, out)
	}
	if out != "hostrunner: restarted "+d.dir+"\n" {
		t.Fatalf("printed %q", out)
	}
	d.waitStopped(t)
	args := newDaemonArgs(t, d.dir)
	// Added to the shared process, the default: the arguments are the add
	// request's, which carry no subcommand.
	want := []string{"--socket", filepath.Join(d.dir, launch.SocketName), "--workspace", d.workspace, "--container-workspace", "/workspaces/app", "--workspace-settings", filepath.Join(d.workspace, ".devcontainer", "hostrunner.yaml"), "--rules-file", d.rulesFile, "--watch",
		"--startup-timeout", "30m0s", "--grace", "15s", "--poll-interval", "2s", "--stopped-inspection-max-age", "0s",
		"--ask-timeout", "10m0s", "--request-timeout", "10s", "--process", "shared", "--reread", "--mount-check"}
	if strings.Join(args, " ") != strings.Join(want, " ") {
		t.Fatalf("the new daemon runs %q, want %q", args, want)
	}
	if _, err := os.Stat(filepath.Join(d.dir, launch.ClientName)); err != nil {
		t.Fatalf("the client was not installed: %v", err)
	}
}

// The shared process of the test binary that a test's restart starts for
// its new daemon ends with the test, though the test never looks at the
// new daemon: no process of the test binary outlives the test that
// started it. The runtime root is the parent test's, so that its control
// socket is still there to dial once the test that restarted has ended.
func TestRestartConfigEndsTheNewDaemonWithTheTest(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	ws, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(root, "daemon")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	control, _, err := shared.Files(root, exe)
	if err != nil {
		t.Fatal(err)
	}
	dial := func() (net.Conn, error) {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		return transport.Unix{Path: control}.Dial(ctx)
	}
	t.Run("restart", func(t *testing.T) {
		d := startCurrentDaemonAt(t, dir, ws, validRules, false, rereading...)
		r := restartConfig(t)
		allowRestart(t, r, d.workspace, d.dir)
		if out, err := runStop(t, stop.Config{Dir: d.dir, Restart: r}); err != nil {
			t.Fatalf("restart: %v; printed %q", err, out)
		}
		d.waitStopped(t)
		c, err := dial()
		if err != nil {
			t.Fatalf("no shared process listens on %s after the restart: %v", control, err)
		}
		c.Close()
	})
	c, err := dial()
	if err != nil {
		return
	}
	defer c.Close()
	_, pid, err := transport.PeerCred(c)
	if err != nil {
		t.Fatalf("a shared process still listens on %s; its pid: %v", control, err)
	}
	killNewDaemon(t, pid)
	t.Errorf("the shared process %d outlived the test that started it", pid)
}

// A restart of the hub of an approval session that has no activation
// record, as one is left when a stop of its activation socket is
// interrupted, is refused before the hub is asked to stop: it is no
// daemon, so there is nothing to restart, and it keeps serving its
// session.
func TestRestartOfAHubWithoutARecordIsRefusedAndLeavesItRunning(t *testing.T) {
	h := startBareHub(t)
	r := restartConfig(t)
	allowRestart(t, r, h.workspace, h.dir)
	out, err := runStop(t, stop.Config{Dir: h.dir, Restart: r})
	want := h.dir + ": the hub of an approval session answers there, not a daemon: " +
		"nothing to restart; hostrunner up serves it"
	if err == nil || err.Error() != want {
		t.Fatalf("got %v, want %q; printed %q", err, want, out)
	}
	h.answersAsAHub(t)
	if args := newDaemonArgs(t, h.dir); args != nil {
		t.Errorf("a new daemon started with %q", args)
	}
}

// A restart --all that finds the hub of an approval session beside a
// daemon restarts the daemon and refuses the hub, which keeps serving:
// the refusal is printed, counts as not restarted, and does not keep the
// daemon from being restarted.
func TestRestartAllRestartsTheDaemonAndRefusesTheHubBesideIt(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	dirs := map[string]string{}
	for _, name := range []string{"daemon", "hub"} {
		dirs[name] = filepath.Join(root, name)
		if err := os.Mkdir(dirs[name], 0o700); err != nil {
			t.Fatal(err)
		}
	}
	ws, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	d := startCurrentDaemonAt(t, dirs["daemon"], ws, validRules, false, rereading...)
	hubWs, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	h := startBareHubAt(t, dirs["hub"], hubWs)
	r := restartConfig(t)
	allowRestart(t, r, d.workspace, d.dir)
	allowRestart(t, r, h.workspace, h.dir)
	out, err := runStop(t, stop.Config{Root: root, All: true, Restart: r})
	if err == nil || err.Error() != "1 of 2 not stopped" {
		t.Errorf("got %v, want 1 of 2 not stopped; printed %q", err, out)
	}
	refusal := "hostrunner: " + h.dir + ": the hub of an approval session answers there, not a daemon: " +
		"nothing to restart; hostrunner up serves it\n"
	if !strings.Contains(out, refusal) {
		t.Errorf("printed %q, want the refusal %q", out, refusal)
	}
	if !strings.Contains(out, "hostrunner: restarted "+d.dir) {
		t.Errorf("printed %q, want the daemon restarted", out)
	}
	d.waitStopped(t)
	if args := newDaemonArgs(t, d.dir); args == nil {
		t.Error("no new daemon started for the daemon")
	}
	h.answersAsAHub(t)
	if args := newDaemonArgs(t, h.dir); args != nil {
		t.Errorf("a new daemon started for the hub with %q", args)
	}
}

// The new daemon is given the workspace settings file the restart
// resolves for the old daemon's workspace, as up gives its daemon the
// one it resolved, so that it protects, and reads, the named file and
// not the default one.
func TestRestartGivesTheNewDaemonTheWorkspaceSettingsFile(t *testing.T) {
	d := startCurrentDaemon(t, validRules, false, rereading...)
	named := filepath.Join(t.TempDir(), "named.yaml")
	if err := os.WriteFile(named, []byte("ask_timeout: 4m\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	r := restartConfig(t)
	r.Settings = resolving(t, besideRules, "--workspace-settings", named)
	r.WorkspaceSettings = workspaceFile(t, besideRules, "--workspace-settings", named)
	allowRestart(t, r, d.workspace, d.dir)
	if out, err := runStop(t, stop.Config{Dir: d.dir, Restart: r}); err != nil {
		t.Fatalf("restart: %v; printed %q", err, out)
	}
	d.waitStopped(t)
	args := newDaemonArgs(t, d.dir)
	i := slices.Index(args, "--workspace-settings")
	if i < 0 || i+1 >= len(args) || args[i+1] != named {
		t.Fatalf("the new daemon runs %q, want --workspace-settings %s", args, named)
	}
}

// A workspace settings file that cannot be named leaves the old daemon
// running, the error naming the source.
func TestRestartWithUnnamableWorkspaceSettingsLeavesTheDaemonRunning(t *testing.T) {
	d := startCurrentDaemon(t, validRules, false)
	r := restartConfig(t)
	r.WorkspaceSettings = func(string) (string, error) { return "", errors.New("workspace settings source is broken") }
	_, err := runStop(t, stop.Config{Dir: d.dir, Restart: r})
	if err == nil || !strings.Contains(err.Error(), "workspace settings source is broken") || !strings.Contains(err.Error(), "keeps running") {
		t.Fatalf("got %v, want the source named and the daemon kept running", err)
	}
	d.stillServes(t)
	if args := newDaemonArgs(t, d.dir); args != nil {
		t.Fatalf("a new daemon started: %q", args)
	}
}

func TestRestartWithInvalidRulesLeavesTheDaemonRunning(t *testing.T) {
	d := startCurrentDaemon(t, validRules, false)
	if err := os.WriteFile(d.rulesFile, []byte("rules:\n  - command: git\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := runStop(t, stop.Config{Dir: d.dir, Restart: restartConfig(t)})
	if err == nil || !strings.Contains(err.Error(), "rules file") || !strings.Contains(err.Error(), "keeps running") {
		t.Fatalf("got %v, want the rules file refused", err)
	}
	d.stillServes(t)
	if args := newDaemonArgs(t, d.dir); args != nil {
		t.Fatalf("a new daemon started: %q", args)
	}
}

// Rules or settings not allowed fail the restart before the old daemon
// stops, which keeps running; the restart records its request, as up
// does, for `hostrunner allow` to allow.
func TestRestartOfRulesNotAllowedLeavesTheDaemonRunning(t *testing.T) {
	d := startCurrentDaemon(t, validRules, false, rereading...)
	r := restartConfig(t)
	out, err := runStop(t, stop.Config{Dir: d.dir, Restart: r})
	na, ok := errors.AsType[*launch.NotAllowedError](err)
	if !ok || na.Workspace != d.workspace || na.RulesFile != d.rulesFile {
		t.Fatalf("got %v, want a *launch.NotAllowedError for %s; printed %q", err, d.rulesFile, out)
	}
	if !strings.Contains(err.Error(), "keeps running") {
		t.Errorf("error %q does not say the daemon keeps running", err)
	}
	d.stillServes(t)
	if args := newDaemonArgs(t, d.dir); args != nil {
		t.Fatalf("a new daemon started: %q", args)
	}
	requests, err := r.Allows.PendingAll(d.workspace)
	if err != nil || len(requests) != 1 {
		t.Fatalf("PendingAll = %+v, %v, want the request recorded", requests, err)
	}
	if same, err := allow.SameWorkspace(requests[0].RuntimeDir, d.dir); err != nil || !same {
		t.Errorf("request of the runtime directory %s, want %s (%v)", requests[0].RuntimeDir, d.dir, err)
	}
}

func TestRestartOfADaemonWhoseContainerStoppedOnlyStopsIt(t *testing.T) {
	d := startCurrentDaemon(t, validRules, true)
	out, err := runStop(t, stop.Config{Dir: d.dir, Restart: restartConfig(t)})
	if err != nil {
		t.Fatalf("restart: %v; printed %q", err, out)
	}
	if out != "hostrunner: stopped "+d.dir+"; its container is not running\n" {
		t.Fatalf("printed %q", out)
	}
	d.waitStopped(t)
	if args := newDaemonArgs(t, d.dir); args != nil {
		t.Fatalf("a new daemon started: %q", args)
	}
}

// A daemon that saw its container stop is only stopped, so neither its
// settings nor its rules file, which no new daemon would use, keep a
// restart from stopping it.
func TestRestartOfADaemonWhoseContainerStoppedChecksNothingItWouldStart(t *testing.T) {
	for _, tt := range []struct {
		name  string
		spoil func(t *testing.T, d *currentDaemon, r *stop.Restart)
	}{
		{"invalid settings", func(t *testing.T, _ *currentDaemon, r *stop.Restart) {
			host := filepath.Join(t.TempDir(), "settings.yaml")
			if err := os.WriteFile(host, []byte("grace: soon\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			r.Settings = resolving(t, map[string]string{"HOSTRUNNER_SETTINGS": host})
		}},
		{"invalid rules", func(t *testing.T, d *currentDaemon, _ *stop.Restart) {
			if err := os.WriteFile(d.rulesFile, []byte("rules:\n  - command: git\n"), 0o600); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			d := startCurrentDaemon(t, validRules, true)
			r := restartConfig(t)
			tt.spoil(t, d, r)
			out, err := runStop(t, stop.Config{Dir: d.dir, Restart: r})
			if err != nil || out != "hostrunner: stopped "+d.dir+"; its container is not running\n" {
				t.Fatalf("restart: %v; printed %q", err, out)
			}
			d.waitStopped(t)
		})
	}
}

func TestRestartOfAnOlderDaemonAsksTheContainerRuntime(t *testing.T) {
	for _, running := range []bool{true, false} {
		t.Run(strconv.FormatBool(running), func(t *testing.T) {
			d := startOlderDaemon(t, false, "")
			r := restartConfig(t, fakeRuntime{running})
			allowRestart(t, r, "/home/u/app", d.dir)
			out, err := runStop(t, stop.Config{Dir: d.dir, Restart: r, Commands: stop.Commands{Answer: stop.Kill}})
			if err != nil {
				t.Fatalf("restart: %v; printed %q", err, out)
			}
			d.waitTerminated(t)
			args := newDaemonArgs(t, d.dir)
			if running != (args != nil) {
				t.Fatalf("container running %v, new daemon %q; printed %q", running, args, out)
			}
		})
	}
}

func TestRestartOfAnOlderDaemonNeedsAContainerRuntime(t *testing.T) {
	d := startOlderDaemon(t, false, "")
	_, err := runStop(t, stop.Config{Dir: d.dir, Restart: restartConfig(t), Commands: stop.Commands{Answer: stop.Kill}})
	if err == nil || !strings.Contains(err.Error(), "docker or podman") {
		t.Fatalf("got %v, want a container runtime asked for", err)
	}
	if !d.running() {
		t.Fatal("the older daemon was stopped")
	}
}

// A container runtime that hangs, with a child holding its output open,
// fails the check of an older daemon's container when the query times out,
// instead of keeping the restart waiting for the child.
func TestRestartOfAnOlderDaemonDoesNotWaitForAHungContainerRuntime(t *testing.T) {
	d := startOlderDaemon(t, false, "")
	binary, _ := procgrouptest.LeakyCommand(t, nil, "wait")
	runtime := watch.CLI{Binary: binary}
	start := time.Now()
	_, err := runStop(t, stop.Config{Dir: d.dir, Restart: restartConfig(t, runtime), Commands: stop.Commands{Answer: stop.Kill}})
	if err == nil || !strings.Contains(err.Error(), "the daemon keeps running") {
		t.Fatalf("got %v, want the restart to fail and keep the daemon", err)
	}
	if elapsed, limit := time.Since(start), stop.RuntimeTimeout+procgroup.WaitDelay+procgrouptest.Margin; elapsed > limit {
		t.Fatalf("the restart took %v, want at most %v", elapsed, limit)
	}
	if !d.running() {
		t.Fatal("the older daemon was stopped")
	}
}

// A restart says which of what the old daemon said of itself, its rules
// file and whether it rereads, the new daemon's settings change.
func TestRestartSaysWhatTheSettingsChange(t *testing.T) {
	d := startCurrentDaemon(t, validRules, false, rereading...)
	other := filepath.Join(d.workspace, "other.yaml")
	if err := os.WriteFile(other, []byte(validRules), 0o600); err != nil {
		t.Fatal(err)
	}
	r := restartConfig(t)
	r.Settings = resolving(t, map[string]string{"HOSTRUNNER_RULES_FILE": "other.yaml", "HOSTRUNNER_REREAD": "false"})
	allowRestart(t, r, d.workspace, d.dir)
	out, err := runStop(t, stop.Config{Dir: d.dir, Restart: r})
	if want := "hostrunner: restarted " + d.dir + "; rules_file " + d.rulesFile + " → " + other + ", reread true → false\n"; err != nil || out != want {
		t.Fatalf("restart: %v; printed %q, want %q", err, out, want)
	}
	d.waitStopped(t)
}

// A restart into the other kind of process says so, and starts the new
// daemon there: added to the shared process of the installed hostrunner,
// with --process shared.
func TestRestartSaysAndStartsAProcessChange(t *testing.T) {
	d := startCurrentDaemon(t, validRules, false, append([]daemon.Option{daemon.WithProcess(settings.ProcessOwn)}, rereading...)...)
	r := restartConfig(t)
	r.Settings = resolving(t, besideRules, "--process", "shared")
	allowRestart(t, r, d.workspace, d.dir)
	out, err := runStop(t, stop.Config{Dir: d.dir, Restart: r})
	if want := "hostrunner: restarted " + d.dir + "; process own → shared\n"; err != nil || out != want {
		t.Fatalf("restart: %v; printed %q, want %q", err, out, want)
	}
	d.waitStopped(t)
	args := newDaemonArgs(t, d.dir)
	if i := slices.Index(args, "--process"); i < 0 || i+1 >= len(args) || args[i+1] != "shared" {
		t.Fatalf("the new daemon runs %q, want --process shared", args)
	}
}

// The new daemon rereads its rules file by itself as its settings say,
// whether the old one did or not.
func TestRestartTakesRereadingFromTheSettings(t *testing.T) {
	for _, tt := range []struct {
		name string
		opts []daemon.Option
		vars map[string]string
		want string
	}{
		{"by default", nil, besideRules, "--reread"},
		{"with reread false", rereading, map[string]string{"HOSTRUNNER_RULES_FILE": "hostrun.yaml", "HOSTRUNNER_REREAD": "false"}, "--no-reread"},
	} {
		d := startCurrentDaemon(t, validRules, false, tt.opts...)
		r := restartConfig(t)
		r.Settings = resolving(t, tt.vars)
		allowRestart(t, r, d.workspace, d.dir)
		if out, err := runStop(t, stop.Config{Dir: d.dir, Restart: r}); err != nil {
			t.Fatalf("%s: restart: %v; printed %q", tt.name, err, out)
		}
		d.waitStopped(t)
		if args := newDaemonArgs(t, d.dir); !slices.Contains(args, tt.want) {
			t.Errorf("%s: the new daemon runs %q, want %s", tt.name, args, tt.want)
		}
	}
}

// A restart resolves the new daemon's settings from the settings files
// as they are when it runs, for the old daemon's workspace: the common
// part of the host settings file, the workspace's section and the
// workspace settings file all apply.
func TestRestartPicksUpTheSettingsFilesAsTheyAreNow(t *testing.T) {
	d := startCurrentDaemon(t, validRules, false, rereading...)
	host := filepath.Join(t.TempDir(), "settings.yaml")
	content := "grace: 1m\nworkspaces:\n  " + d.workspace + ":\n    poll_interval: 3s\n"
	if err := os.WriteFile(host, []byte(content), 0o600); err != nil { // edited after the daemon started
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(d.workspace, ".devcontainer"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(d.workspace, ".devcontainer", "hostrunner.yaml"), []byte("ask_timeout: 4m\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	r := restartConfig(t)
	r.Settings = resolving(t, map[string]string{"HOSTRUNNER_RULES_FILE": "hostrun.yaml", "HOSTRUNNER_SETTINGS": host})
	allowRestart(t, r, d.workspace, d.dir)
	if out, err := runStop(t, stop.Config{Dir: d.dir, Restart: r}); err != nil {
		t.Fatalf("restart: %v; printed %q", err, out)
	}
	d.waitStopped(t)
	args := strings.Join(newDaemonArgs(t, d.dir), " ")
	for _, want := range []string{"--grace 1m0s", "--poll-interval 3s", "--ask-timeout 4m0s"} {
		if !strings.Contains(args, want) {
			t.Errorf("the new daemon runs %q, want %s", args, want)
		}
	}
}

// Invalid settings leave the old daemon running, the error naming their
// source.
func TestRestartWithInvalidSettingsLeavesTheDaemonRunning(t *testing.T) {
	d := startCurrentDaemon(t, validRules, false)
	host := filepath.Join(t.TempDir(), "settings.yaml")
	if err := os.WriteFile(host, []byte("grace: soon\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	r := restartConfig(t)
	r.Settings = resolving(t, map[string]string{"HOSTRUNNER_SETTINGS": host})
	_, err := runStop(t, stop.Config{Dir: d.dir, Restart: r})
	want := "settings file " + host + `: grace: invalid duration "soon"; the daemon keeps running`
	if err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("got %v, want an error containing %q", err, want)
	}
	d.stillServes(t)
	if args := newDaemonArgs(t, d.dir); args != nil {
		t.Fatalf("a new daemon started: %q", args)
	}
}

// devcontainerID is a devcontainer id of the right form: 52 characters of
// 0-9a-v.
const devcontainerID = "0123456789abcdefghijklmnopqrstuv0123456789abcdefghij"

// runningSelector is the container selector a current daemon of the tests
// reports, as settings.Settings.AllowedSettings writes it.
var runningSelector = map[string]string{
	"id_label":        `["app=web","team=x"]`,
	"config_file":     "/work/app/.devcontainer/devcontainer.json",
	"devcontainer_id": devcontainerID,
}

// A restart starts the new daemon with the container selector the old one
// reports, which no file or variable of the restart gives, and so the
// allow it needs is the one of that selector.
func TestRestartKeepsTheContainerSelectorOfTheDaemon(t *testing.T) {
	d := startCurrentDaemon(t, validRules, false, append([]daemon.Option{daemon.WithSettings(runningSelector)}, rereading...)...)
	r := restartConfig(t)
	allowRestartOf(t, r, d.workspace, runningSelector, d.dir)
	if out, err := runStop(t, stop.Config{Dir: d.dir, Restart: r}); err != nil {
		t.Fatalf("restart: %v; printed %q", err, out)
	}
	d.waitStopped(t)
	args := strings.Join(newDaemonArgs(t, d.dir), " ")
	for _, want := range []string{"--id-label app=web", "--id-label team=x", "--config-file " + runningSelector["config_file"], "--devcontainer-id " + devcontainerID} {
		if !strings.Contains(args, want) {
			t.Errorf("the new daemon runs %q, want %s", args, want)
		}
	}
}

// A variable that sets a key of the container selector has no effect on a
// restart, which keeps the running daemon's selector: it warns, naming the
// variable, that restart keeps that selector and which of its flags change
// it, and goes on.
func TestRestartWarnsOfASelectorValueItIgnores(t *testing.T) {
	d := startCurrentDaemon(t, validRules, false, append([]daemon.Option{daemon.WithSettings(runningSelector)}, rereading...)...)
	r := restartConfig(t)
	r.Settings = resolving(t, map[string]string{"HOSTRUNNER_RULES_FILE": "hostrun.yaml", "HOSTRUNNER_CONFIG_FILE": "/v/devcontainer.json"})
	allowRestartOf(t, r, d.workspace, runningSelector, d.dir)
	out, err := runStop(t, stop.Config{Dir: d.dir, Restart: r})
	if err != nil {
		t.Fatalf("restart: %v; printed %q", err, out)
	}
	for _, want := range []string{"hostrunner: warning: ", "HOSTRUNNER_CONFIG_FILE", "restart keeps the running daemon's container selector", "--id-label", "--config-file", "--devcontainer-id"} {
		if !strings.Contains(out, want) {
			t.Errorf("printed %q, want it to contain %q", out, want)
		}
	}
	if !strings.Contains(out, "hostrunner: restarted "+d.dir) {
		t.Errorf("the restart did not go on: %q", out)
	}
	d.waitStopped(t)
	if args := strings.Join(newDaemonArgs(t, d.dir), " "); !strings.Contains(args, "--config-file "+runningSelector["config_file"]) {
		t.Errorf("the new daemon runs %q, want the running daemon's --config-file", args)
	}
}

// Each flag of the container selector restart takes replaces its key of the
// running daemon's selector, and leaves the others as that daemon has them.
func TestRestartFlagReplacesItsKeyOfTheContainerSelector(t *testing.T) {
	const otherConfig = "/other/app/.devcontainer/devcontainer.json"
	otherID := strings.Repeat("a", 52)
	kept := []string{"--id-label app=web", "--id-label team=x", "--config-file " + runningSelector["config_file"], "--devcontainer-id " + devcontainerID}
	tests := []struct {
		name     string
		flags    []string
		replaces string // the kept argument the flag replaces
		want     string // the argument that replaces it
	}{
		{"id label", []string{"--id-label", "other=y"}, "--id-label app=web --id-label team=x", "--id-label other=y"},
		{"config file", []string{"--config-file", otherConfig}, "--config-file " + runningSelector["config_file"], "--config-file " + otherConfig},
		{"devcontainer id", []string{"--devcontainer-id", otherID}, "--devcontainer-id " + devcontainerID, "--devcontainer-id " + otherID},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			d := startCurrentDaemon(t, validRules, false, append([]daemon.Option{daemon.WithSettings(runningSelector)}, rereading...)...)
			r := restartConfig(t)
			r.Settings = resolving(t, besideRules, tt.flags...)
			allowRestartOf(t, r, d.workspace, runningSelector, d.dir)
			if out, err := runStop(t, stop.Config{Dir: d.dir, Restart: r}); err != nil {
				t.Fatalf("restart: %v; printed %q", err, out)
			}
			d.waitStopped(t)
			args := strings.Join(newDaemonArgs(t, d.dir), " ")
			if !strings.Contains(args, tt.want) {
				t.Errorf("the new daemon runs %q, want %s", args, tt.want)
			}
			for _, k := range kept {
				if strings.Contains(tt.replaces, k) {
					if strings.Contains(args, k) {
						t.Errorf("the new daemon runs %q, want %s replaced", args, k)
					}
				} else if !strings.Contains(args, k) {
					t.Errorf("the new daemon runs %q, want %s kept", args, k)
				}
			}
		})
	}
}

// A selector that restart's flag and the running daemon's selector make
// invalid leaves the old daemon running, the error naming both sources.
func TestRestartWithAnInvalidContainerSelectorLeavesTheDaemonRunning(t *testing.T) {
	running := map[string]string{"id_label": `["devcontainer.config_file=/a/devcontainer.json"]`}
	d := startCurrentDaemon(t, validRules, false, daemon.WithSettings(running))
	r := restartConfig(t)
	r.Settings = resolving(t, besideRules, "--config-file", "/b/devcontainer.json")
	_, err := runStop(t, stop.Config{Dir: d.dir, Restart: r})
	want := "--config-file and the running daemon: id_label"
	if err == nil || !strings.Contains(err.Error(), want) || !strings.Contains(err.Error(), "; the daemon keeps running") {
		t.Fatalf("got %v, want an error containing %q and the daemon kept running", err, want)
	}
	d.stillServes(t)
	if args := newDaemonArgs(t, d.dir); args != nil {
		t.Fatalf("a new daemon started: %q", args)
	}
}

// The allow a restart needs is that of the container selector it ends up
// with: what is allowed for the running daemon's selector does not cover
// one a flag of restart changes, which leaves the old daemon running.
func TestRestartWithAChangedContainerSelectorNotAllowedLeavesTheDaemonRunning(t *testing.T) {
	d := startCurrentDaemon(t, validRules, false, append([]daemon.Option{daemon.WithSettings(runningSelector)}, rereading...)...)
	r := restartConfig(t)
	allowRestartOf(t, r, d.workspace, runningSelector, d.dir)
	r.Settings = resolving(t, besideRules, "--devcontainer-id", strings.Repeat("a", 52))
	_, err := runStop(t, stop.Config{Dir: d.dir, Restart: r})
	var notAllowed *launch.NotAllowedError
	if !errors.As(err, &notAllowed) || !strings.Contains(err.Error(), "; the daemon keeps running") {
		t.Fatalf("got %v, want the settings not allowed and the daemon kept running", err)
	}
	d.stillServes(t)
	if args := newDaemonArgs(t, d.dir); args != nil {
		t.Fatalf("a new daemon started: %q", args)
	}
}

// An older daemon, which does not say whether it rereads, is restarted
// as one that does when the settings say nothing, the default.
func TestRestartOfAnOlderDaemonStartsOneThatRereads(t *testing.T) {
	d := startOlderDaemon(t, false, "")
	r := restartConfig(t, fakeRuntime{true})
	allowRestart(t, r, "/home/u/app", d.dir)
	out, err := runStop(t, stop.Config{Dir: d.dir, Restart: r, Commands: stop.Commands{Answer: stop.Kill}})
	if err != nil {
		t.Fatalf("restart: %v; printed %q", err, out)
	}
	d.waitTerminated(t)
	args := newDaemonArgs(t, d.dir)
	if args == nil || slices.Contains(args, "--no-reread") {
		t.Fatalf("the new daemon runs %q, want it without --no-reread", args)
	}
	if strings.Contains(out, "reread") {
		t.Fatalf("printed %q, a change of rereading the older daemon did not say", out)
	}
}

func TestRestartOfADaemonFromBeforeApprovalsFails(t *testing.T) {
	d := startOlderDaemon(t, true, "")
	_, err := runStop(t, stop.Config{Dir: d.dir, Restart: restartConfig(t, fakeRuntime{true}), Commands: stop.Commands{Answer: stop.Kill}})
	if err == nil || !strings.Contains(err.Error(), "cannot be restarted") {
		t.Fatalf("got %v, want the restart refused", err)
	}
	if !d.running() {
		t.Fatal("the daemon was stopped")
	}
}

// devcontainerWith puts hostrunner-rules.yaml and, with older, hostrun.yaml
// into .devcontainer of the daemon's workspace and returns its path.
func (d *currentDaemon) devcontainerWith(t *testing.T, older bool) string {
	t.Helper()
	dir := filepath.Join(d.workspace, ".devcontainer")
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	names := []string{"hostrunner-rules.yaml"}
	if older {
		names = append(names, "hostrun.yaml")
	}
	for _, n := range names {
		if err := os.WriteFile(filepath.Join(dir, n), []byte(validRules), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

// A restart whose new daemon takes the default rules file warns, once, when
// the older name lies beside it, and goes on; it is silent without it.
func TestRestartWarnsOfAnIgnoredRulesFile(t *testing.T) {
	for _, older := range []bool{true, false} {
		d := startCurrentDaemon(t, validRules, false, rereading...)
		dir := d.devcontainerWith(t, older)
		r := restartConfig(t)
		r.Settings = resolving(t, nil)
		allowRestart(t, r, d.workspace, d.dir)
		out, err := runStop(t, stop.Config{Dir: d.dir, Restart: r})
		if err != nil {
			t.Fatalf("restart: %v; printed %q", err, out)
		}
		warning := "hostrunner: warning: " + filepath.Join(dir, "hostrun.yaml") + " is ignored: " + filepath.Join(dir, "hostrunner-rules.yaml") + " is used; remove it\n"
		want := 0
		if older {
			want = 1
		}
		if got := strings.Count(out, warning); got != want || strings.Count(out, "warning") != want {
			t.Errorf("older file %t: printed %q, want the warning %d times", older, out, want)
		}
		if !strings.Contains(out, "hostrunner: restarted "+d.dir) {
			t.Errorf("older file %t: the restart did not go on: %q", older, out)
		}
		d.waitStopped(t)
	}
}

// A restart --all warns once per ignored file within one run, also when
// several daemons serve the workspace that holds it.
func TestRestartAllWarnsOnceForDaemonsOfOneWorkspace(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	ws, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	var daemons []*currentDaemon
	for _, name := range []string{"a", "b"} {
		dir := filepath.Join(root, name)
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		daemons = append(daemons, startCurrentDaemonAt(t, dir, ws, validRules, false, rereading...))
	}
	devcontainer := daemons[0].devcontainerWith(t, true)
	r := restartConfig(t)
	r.Settings = resolving(t, nil)
	for _, d := range daemons {
		allowRestart(t, r, ws, d.dir)
	}
	out, err := runStop(t, stop.Config{Root: root, All: true, Restart: r})
	if err != nil {
		t.Fatalf("restart --all: %v; printed %q", err, out)
	}
	warning := "hostrunner: warning: " + filepath.Join(devcontainer, "hostrun.yaml") + " is ignored: " + filepath.Join(devcontainer, "hostrunner-rules.yaml") + " is used; remove it\n"
	if got := strings.Count(out, warning); got != 1 || strings.Count(out, "warning") != 1 {
		t.Errorf("printed %q, want the warning once", out)
	}
	for _, d := range daemons {
		if !strings.Contains(out, "hostrunner: restarted "+d.dir) {
			t.Errorf("the restart of %s did not go on: %q", d.dir, out)
		}
		d.waitStopped(t)
	}
}

// An explicit rules_file is used as given: no warning, whatever lies
// beside the default.
func TestRestartWithAGivenRulesFileDoesNotWarn(t *testing.T) {
	d := startCurrentDaemon(t, validRules, false, rereading...)
	dir := d.devcontainerWith(t, true)
	r := restartConfig(t)
	r.Settings = resolving(t, map[string]string{"HOSTRUNNER_RULES_FILE": filepath.Join(dir, "hostrunner-rules.yaml")})
	allowRestart(t, r, d.workspace, d.dir)
	out, err := runStop(t, stop.Config{Dir: d.dir, Restart: r})
	if err != nil || strings.Contains(out, "warning") {
		t.Fatalf("restart: %v; printed %q", err, out)
	}
	d.waitStopped(t)
}
