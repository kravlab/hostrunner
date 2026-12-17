package activationtest

import (
	"bytes"
	"context"
	"errors"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"testing"
	"time"

	"github.com/kravlab/hostrunner/internal/activation"
)

// TestMain runs the fake systemctl or its activator when the test binary
// was started as one (see Main), and otherwise the tests.
func TestMain(m *testing.M) {
	Main()
	os.Exit(m.Run())
}

// testSocketUnit is the activation socket the tests start; its template
// service is testServiceUnit.
const (
	testSocketUnit  = "hostrunner-0123456789abcdef.socket"
	testServiceUnit = "hostrunner-0123456789abcdef@.service"
)

// installUnits installs the fake systemctl, points XDG_RUNTIME_DIR at a
// directory of its own (short, for the length limit of a socket path) and
// writes there the unit files of testSocketUnit: the socket, with
// RemoveOnStop=yes when removeOnStop is, and its template service, whose
// ExecStart= is execStart. It returns the fake and the socket's path.
func installUnits(t *testing.T, execStart string, removeOnStop bool) (*Systemctl, string) {
	t.Helper()
	runtime, err := os.MkdirTemp("", "act")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(runtime) })
	t.Setenv("XDG_RUNTIME_DIR", runtime)
	unitDir := filepath.Join(runtime, "systemd", "user")
	if err := os.MkdirAll(unitDir, 0o700); err != nil {
		t.Fatal(err)
	}
	socket := filepath.Join(runtime, "s.sock")
	socketText := "[Socket]\nListenStream=" + socket + "\nAccept=yes\nSocketMode=0600\n"
	if removeOnStop {
		socketText += "RemoveOnStop=yes\n"
	}
	serviceText := "[Unit]\nDescription=test request process\n[Service]\nExecStart=" + execStart + "\n"
	if err := os.WriteFile(filepath.Join(unitDir, testSocketUnit), []byte(socketText), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(unitDir, testServiceUnit), []byte(serviceText), 0o600); err != nil {
		t.Fatal(err)
	}
	return Install(t), socket
}

// startSocket is installUnits, then a start of testSocketUnit.
func startSocket(t *testing.T, execStart string, removeOnStop bool) (*Systemctl, string) {
	t.Helper()
	s, socket := installUnits(t, execStart, removeOnStop)
	mustRun(t, "--user", "start", testSocketUnit)
	return s, socket
}

// run runs the fake systemctl with args and returns its stdout, its
// stderr and its exit code.
func run(t *testing.T, args ...string) (stdout, stderr string, code int) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "systemctl", args...)
	var out, errOut bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errOut
	err := cmd.Run()
	var exit *exec.ExitError
	if err != nil && !errors.As(err, &exit) {
		t.Fatalf("systemctl %q: %v", args, err)
	}
	return out.String(), errOut.String(), cmd.ProcessState.ExitCode()
}

// mustRun runs the fake systemctl with args, fails the test unless it
// exits 0, and returns its stdout.
func mustRun(t *testing.T, args ...string) string {
	t.Helper()
	stdout, stderr, code := run(t, args...)
	if code != 0 {
		t.Fatalf("systemctl %q: exit %d, stderr %q", args, code, stderr)
	}
	return stdout
}

// connect connects to the socket at path, as a client of the activation
// socket does, and closes the connection when the test ends.
func connect(t *testing.T, path string) {
	t.Helper()
	conn, err := net.Dial("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
}

// eventually fails the test unless cond holds within 5 s; what says what
// it waits for.
func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); !cond(); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
	}
}

// instanceName matches the unit name of an instance of testSocketUnit.
var instanceName = regexp.MustCompile(`^hostrunner-0123456789abcdef@[^@/]+\.service$`)

// Each connection to an active socket starts an instance of its template
// service, named <name>@<n>.service for <name>.socket, n unique.
func TestInstancesListsOneInstancePerConnection(t *testing.T) {
	s, socket := startSocket(t, "/bin/sleep 300", true)
	connect(t, socket)
	connect(t, socket)

	var got []string
	eventually(t, "two instances", func() bool { got = s.Instances(testSocketUnit); return len(got) == 2 })
	if got[0] == got[1] || !instanceName.MatchString(got[0]) || !instanceName.MatchString(got[1]) {
		t.Fatalf("instances %q, want two distinct hostrunner-0123456789abcdef@<n>.service", got)
	}
}

// The activator runs the ExecStart= of the template service as systemd
// would: the program and each argument unquoted, with their escapes, %%
// and $$ undone, so a path with a space, a quote, a backslash, a % or a $
// reaches the request process as up gave it.
func TestReadServiceUnitParsesExecStartAsSystemdDoes(t *testing.T) {
	const exe = "/opt/host runner/50%/hostrunner"
	const dir = `/run/user/1000/hostrunner/a "b" \c $HOME %n`
	text, err := activation.RenderService(exe, dir)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "hostrunner-0123456789abcdef@.service")
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}

	got, _, err := readServiceUnit(path)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{exe, "request", "--runtime-dir", dir}; !slices.Equal(got, want) {
		t.Fatalf("got %q, want %q", got, want)
	}
}

// An instance is live only until its request process exits.
func TestInstancesDropsAnInstanceOnceItsRequestProcessExits(t *testing.T) {
	s, socket := startSocket(t, "/bin/sleep 1", true)
	connect(t, socket)

	eventually(t, "the instance to start", func() bool { return len(s.Instances(testSocketUnit)) == 1 })
	eventually(t, "the instance to exit", func() bool { return len(s.Instances(testSocketUnit)) == 0 })
}

// list-units prints a line per live instance matching a pattern, as
// systemctl --plain --no-legend --full does: unit, load, active and sub
// state, description.
func TestListUnitsPrintsTheMatchingInstances(t *testing.T) {
	s, socket := startSocket(t, "/bin/sleep 300", true)
	connect(t, socket)
	connect(t, socket)
	var instances []string
	eventually(t, "two instances", func() bool { instances = s.Instances(testSocketUnit); return len(instances) == 2 })

	got := mustRun(
		t,
		"--user", "list-units", "--plain", "--no-legend", "--full",
		"other-*.service", "hostrunner-0123456789abcdef@*.service",
	)
	want := instances[0] + " loaded active running test request process\n" +
		instances[1] + " loaded active running test request process\n"
	if got != want {
		t.Fatalf("list-units printed %q, want %q", got, want)
	}
}

// A request process that exits with a non-zero status leaves its instance
// failed, as systemd does: list-units still prints it, as `loaded failed
// failed`, but it is no live instance.
func TestListUnitsPrintsAnInstanceWhoseRequestProcessFailedAsFailed(t *testing.T) {
	s, socket := startSocket(t, `/bin/sh -c "sleep 0.3; exit 3"`, true)
	connect(t, socket)
	var instances []string
	eventually(t, "the instance to start", func() bool {
		instances = s.Instances(testSocketUnit)
		return len(instances) == 1
	})
	eventually(t, "the instance to exit", func() bool { return len(s.Instances(testSocketUnit)) == 0 })

	got := mustRun(t, "--user", "list-units", "--plain", "--no-legend", "--full", "hostrunner-0123456789abcdef@*.service")
	if want := instances[0] + " loaded failed failed test request process\n"; got != want {
		t.Fatalf("list-units printed %q, want %q", got, want)
	}
}

// list-units prints nothing, and succeeds, when no live instance matches;
// its flags may come in any order.
func TestListUnitsPrintsNothingWhenNoInstanceMatches(t *testing.T) {
	s, socket := startSocket(t, "/bin/sleep 300", true)
	connect(t, socket)
	eventually(t, "an instance", func() bool { return len(s.Instances(testSocketUnit)) == 1 })

	if got := mustRun(t, "--user", "list-units", "--full", "--plain", "--no-legend", "other@*.service"); got != "" {
		t.Fatalf("list-units printed %q, want nothing", got)
	}
}

// list-units takes exactly --plain, --no-legend and --full: anything else
// is a usage error.
func TestListUnitsRejectsOtherFlags(t *testing.T) {
	installUnits(t, "/bin/sleep 300", true)

	if _, stderr, code := run(t, "--user", "list-units", "--plain", "--no-legend", "--all", "x@*.service"); code != 2 {
		t.Fatalf("list-units with --all: exit %d, stderr %q; want 2", code, stderr)
	}
}

// A stop of a .socket unit with no unit file fails as systemctl does.
func TestStopOfASocketWithNoUnitFileFailsAsNotLoaded(t *testing.T) {
	installUnits(t, "/bin/sleep 300", true)

	_, stderr, code := run(t, "--user", "stop", "hostrunner-ffffffffffffffff.socket")
	if want := "Unit hostrunner-ffffffffffffffff.socket not loaded.\n"; code != 5 || stderr != want {
		t.Fatalf("stop: exit %d, stderr %q; want 5, %q", code, stderr, want)
	}
}

// A stop of a socket that is not active succeeds and does nothing.
func TestStopOfAnInactiveSocketSucceeds(t *testing.T) {
	installUnits(t, "/bin/sleep 300", true)

	mustRun(t, "--user", "stop", testSocketUnit)
}

// A stop of an active socket with RemoveOnStop=yes returns once its
// socket file is gone.
func TestStopOfAnActiveSocketRemovesItsSocketFile(t *testing.T) {
	_, socket := startSocket(t, "/bin/sleep 300", true)

	mustRun(t, "--user", "stop", testSocketUnit)

	if _, err := os.Lstat(socket); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("socket file %s after the stop: %v, want it gone", socket, err)
	}
}

// A stop of an active socket without RemoveOnStop=yes leaves its socket
// file, on which nothing listens any more.
func TestStopOfAnActiveSocketClosesItsListener(t *testing.T) {
	_, socket := startSocket(t, "/bin/sleep 300", false)

	mustRun(t, "--user", "stop", testSocketUnit)

	if info, err := os.Lstat(socket); err != nil || info.Mode().Type() != os.ModeSocket {
		t.Fatalf("socket file %s after the stop: %v, %v; want it left", socket, info, err)
	}
	if conn, err := net.Dial("unix", socket); err == nil {
		conn.Close()
		t.Fatal("a connection after the stop was accepted, want it refused")
	}
}

// A stop of a socket leaves its running instances running, and its
// activator with them.
func TestStopOfASocketKeepsItsRunningInstancesRunning(t *testing.T) {
	s, socket := startSocket(t, "/bin/sleep 300", true)
	connect(t, socket)
	var instances []string
	eventually(t, "an instance", func() bool { instances = s.Instances(testSocketUnit); return len(instances) == 1 })

	mustRun(t, "--user", "stop", testSocketUnit)

	// An instance the stop ended would be reaped well within this.
	time.Sleep(200 * time.Millisecond)
	if got := s.Instances(testSocketUnit); !slices.Equal(got, instances) {
		t.Fatalf("instances after the stop %q, want %q still running", got, instances)
	}
	if !s.ActivatorRunning(testSocketUnit) {
		t.Fatal("the activator exited while an instance runs")
	}
}

// The activator of a stopped socket exits once the last instance it
// started has exited.
func TestActivatorOfAStoppedSocketExitsWithItsLastInstance(t *testing.T) {
	s, socket := startSocket(t, "/bin/sleep 1", true)
	connect(t, socket)
	eventually(t, "an instance", func() bool { return len(s.Instances(testSocketUnit)) == 1 })
	mustRun(t, "--user", "stop", testSocketUnit)

	eventually(t, "the activator to exit", func() bool { return !s.ActivatorRunning(testSocketUnit) })
	if got := s.Instances(testSocketUnit); len(got) != 0 {
		t.Fatalf("instances %q when the activator exited, want none", got)
	}
}

// A stop of instances ends each and returns once each has exited.
func TestStopOfInstancesEndsThem(t *testing.T) {
	s, socket := startSocket(t, "/bin/sleep 300", true)
	connect(t, socket)
	connect(t, socket)
	var instances []string
	eventually(t, "two instances", func() bool { instances = s.Instances(testSocketUnit); return len(instances) == 2 })

	mustRun(t, append([]string{"--user", "stop"}, instances...)...)

	if got := s.Instances(testSocketUnit); len(got) != 0 {
		t.Fatalf("instances after their stop %q, want none", got)
	}
}

// A stop kills an instance that does not exit on SIGTERM within its
// grace, and returns once it has exited.
func TestStopOfInstancesKillsOneThatIgnoresSIGTERM(t *testing.T) {
	s, socket := startSocket(t, `/bin/sh -c "trap '' TERM; exec /bin/sleep 300"`, true)
	connect(t, socket)
	var instances []string
	eventually(t, "an instance", func() bool { instances = s.Instances(testSocketUnit); return len(instances) == 1 })
	// Give the shell the time to ignore SIGTERM before the stop sends it.
	time.Sleep(200 * time.Millisecond)

	mustRun(t, "--user", "stop", instances[0])

	if got := s.Instances(testSocketUnit); len(got) != 0 {
		t.Fatalf("instances after their stop %q, want none", got)
	}
}

// A stop naming an instance that is not live fails as systemctl does for
// a unit not loaded, and stops the live ones it names all the same.
func TestStopOfAnUnknownInstanceFailsAsNotLoadedAndStopsTheOthers(t *testing.T) {
	s, socket := startSocket(t, "/bin/sleep 300", true)
	connect(t, socket)
	var instances []string
	eventually(t, "an instance", func() bool { instances = s.Instances(testSocketUnit); return len(instances) == 1 })

	const unknown = "hostrunner-0123456789abcdef@none.service"
	_, stderr, code := run(t, "--user", "stop", unknown, instances[0])

	if want := "Unit " + unknown + " not loaded.\n"; code != 5 || stderr != want {
		t.Errorf("stop: exit %d, stderr %q; want 5, %q", code, stderr, want)
	}
	if got := s.Instances(testSocketUnit); len(got) != 0 {
		t.Errorf("instances after the stop %q, want none", got)
	}
}

// With FailStop, every stop writes its stderr, exits 1 and does nothing.
func TestFailStopMakesEveryStopFailAndDoNothing(t *testing.T) {
	s, socket := startSocket(t, "/bin/sleep 300", true)
	connect(t, socket)
	var instances []string
	eventually(t, "an instance", func() bool { instances = s.Instances(testSocketUnit); return len(instances) == 1 })
	s.FailStop("stop refused")

	for _, unit := range []string{testSocketUnit, instances[0]} {
		if _, stderr, code := run(t, "--user", "stop", unit); code != 1 || stderr != "stop refused\n" {
			t.Errorf("stop %s: exit %d, stderr %q; want 1, %q", unit, code, stderr, "stop refused\n")
		}
	}
	if _, err := os.Lstat(socket); err != nil {
		t.Errorf("socket file after the failed stops: %v, want it left", err)
	}
	if got := s.Instances(testSocketUnit); !slices.Equal(got, instances) {
		t.Errorf("instances after the failed stops %q, want %q", got, instances)
	}
}

// is-active of a socket whose activator listens prints active and exits 0,
// as systemctl does for an active unit.
func TestIsActiveOfARunningSocketPrintsActiveAndSucceeds(t *testing.T) {
	startSocket(t, "/bin/sleep 300", true)

	stdout, stderr, code := run(t, "--user", "is-active", testSocketUnit)
	if want := "active\n"; stdout != want || code != 0 {
		t.Fatalf("is-active: stdout %q, exit %d, stderr %q; want %q, 0", stdout, code, stderr, want)
	}
}

// is-active of a socket that is stopped, even while an instance it started
// still runs, or that never was started prints inactive and exits 3, as
// systemctl does for an inactive unit.
func TestIsActiveOfAStoppedOrNeverStartedSocketPrintsInactiveAndFails(t *testing.T) {
	for _, c := range []struct {
		name  string
		setup func(t *testing.T)
	}{
		{"stopped, an instance still runs", func(t *testing.T) {
			s, socket := startSocket(t, "/bin/sleep 300", true)
			connect(t, socket)
			eventually(t, "an instance", func() bool { return len(s.Instances(testSocketUnit)) == 1 })
			mustRun(t, "--user", "stop", testSocketUnit)
		}},
		{"never started", func(t *testing.T) { installUnits(t, "/bin/sleep 300", true) }},
	} {
		t.Run(c.name, func(t *testing.T) {
			c.setup(t)

			stdout, stderr, code := run(t, "--user", "is-active", testSocketUnit)
			if want := "inactive\n"; stdout != want || code != 3 {
				t.Fatalf("is-active: stdout %q, exit %d, stderr %q; want %q, 3", stdout, code, stderr, want)
			}
		})
	}
}
