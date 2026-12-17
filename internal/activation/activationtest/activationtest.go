// Package activationtest is for tests only: a fake `systemctl --user`
// that stands in for the user service manager `hostrunner up` drives with
// process: per-request, and the activator it starts for an activation socket.
// It starts and stops activation sockets, tells whether one is active, lists
// and stops the instances
// (request processes) they started, and keeps, in a state directory the
// fake and its activators share, which activator serves which socket and
// which instances are live. As systemd does for Accept=yes, a stop of a
// socket leaves its running instances running; its activator exits once
// they have all exited. As systemd does, an instance whose request process
// exited with a non-zero status is not live any more but stays listed, as
// failed, by list-units.
//
// The fake is the test binary itself, reached through a symbolic link
// named systemctl that Install puts first on PATH: a test binary that uses
// it calls Main first in its TestMain, which runs the fake (or its
// activator) when the binary was started as one and returns otherwise.
package activationtest

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

// Names the test binary runs as: systemctlName is the fake systemctl,
// activatorName the activator its start leaves running.
const (
	systemctlName = "systemctl"
	activatorName = "hostrunner-fake-activator"
)

// The environment of the fake, which Install and the methods of Systemctl
// set for the test and every process it starts.
const (
	logEnv         = "HOSTRUNNER_FAKE_SYSTEMCTL_LOG"          // the file each invocation appends its argv to
	pidsEnv        = "HOSTRUNNER_FAKE_SYSTEMCTL_PIDS"         // the file each activator's pid is appended to
	failReloadEnv  = "HOSTRUNNER_FAKE_SYSTEMCTL_FAIL_RELOAD"  // daemon-reload writes it to stderr and exits 1
	failStartEnv   = "HOSTRUNNER_FAKE_SYSTEMCTL_FAIL_START"   // start writes it to stderr and exits 1
	failStopEnv    = "HOSTRUNNER_FAKE_SYSTEMCTL_FAIL_STOP"    // stop writes it to stderr and exits 1
	hangStartEnv   = "HOSTRUNNER_FAKE_SYSTEMCTL_HANG_START"   // start never returns
	neverListenEnv = "HOSTRUNNER_FAKE_SYSTEMCTL_NEVER_LISTEN" // start succeeds and nothing listens
	requestLogEnv  = "HOSTRUNNER_FAKE_SYSTEMCTL_REQUEST_LOG"  // the file every request process appends its stderr to

	// managerEnvEnv holds a JSON object of the variables the activator sets
	// for itself, as the service manager's own.
	managerEnvEnv = "HOSTRUNNER_FAKE_SYSTEMCTL_MANAGER_ENV"
	// stateEnv names the directory of the unit state the fake and its
	// activators share (see instancesDir).
	stateEnv = "HOSTRUNNER_FAKE_SYSTEMCTL_STATE"
)

// maxLifetime bounds an activator a test failed to kill, and a hanging
// start, so neither outlives the test run for long.
const maxLifetime = 10 * time.Minute

// Main runs the fake systemctl, or the activator, and exits, when the
// test binary was started as one (by the name in its argv[0]); otherwise
// it returns at once. Call it first in TestMain.
func Main() {
	switch filepath.Base(os.Args[0]) {
	case systemctlName:
		os.Exit(runSystemctl(os.Args[1:]))
	case activatorName:
		os.Exit(runActivator(os.Args[1:]))
	}
}

// Systemctl is the fake systemctl Install put first on PATH for one test.
type Systemctl struct {
	t                            testing.TB
	log, pids, requestLog, state string
	managerEnv                   map[string]string // see SetManagerEnv
}

// Install puts the fake systemctl first on PATH for the test t and
// returns it. Every activator a start of it leaves running is killed when
// the test ends. It sets GORACE for the processes the test starts so that
// a race-enabled fake exits at once. It uses t.Setenv, so the test cannot
// be parallel.
func Install(t testing.TB) *Systemctl {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	if err := os.Symlink(exe, filepath.Join(dir, systemctlName)); err != nil {
		t.Fatal(err)
	}
	s := &Systemctl{
		t:          t,
		log:        filepath.Join(dir, "calls.jsonl"),
		pids:       filepath.Join(dir, "activators.pids"),
		requestLog: filepath.Join(dir, "requests.log"),
		state:      filepath.Join(dir, "state"),
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv(logEnv, s.log)
	t.Setenv(pidsEnv, s.pids)
	t.Setenv(requestLogEnv, s.requestLog)
	t.Setenv(stateEnv, s.state)
	// A test binary built with -race sleeps 1 s on exit by default, which
	// every systemctl call would add to the ready timeout it runs within.
	t.Setenv("GORACE", strings.TrimSpace(os.Getenv("GORACE")+" atexit_sleep_ms=0"))
	t.Cleanup(s.killActivators)
	return s
}

// Calls returns the argv, without the program, of every invocation of the
// fake so far, in their order.
func (s *Systemctl) Calls() [][]string {
	s.t.Helper()
	data, err := os.ReadFile(s.log)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		s.t.Fatal(err)
	}
	var calls [][]string
	for line := range strings.Lines(string(data)) {
		var argv []string
		if err := json.Unmarshal([]byte(line), &argv); err != nil {
			s.t.Fatalf("fake systemctl log line %q: %v", line, err)
		}
		calls = append(calls, argv)
	}
	return calls
}

// RequestLog is the file the stderr of every request process an activator
// started is appended to, for a test to show when it fails; it does not
// exist before one wrote to it.
func (s *Systemctl) RequestLog() string { return s.requestLog }

// SetManagerEnv sets the variable name to value in the environment of the
// activators the fake starts from now on, which stands for the service
// manager's own and which the request processes they start inherit, and
// not in the environment of the test or of up: a variable only the
// service manager has, or one it has with another value.
func (s *Systemctl) SetManagerEnv(name, value string) {
	s.t.Helper()
	if s.managerEnv == nil {
		s.managerEnv = map[string]string{}
	}
	s.managerEnv[name] = value
	data, err := json.Marshal(s.managerEnv)
	if err != nil {
		s.t.Fatal(err)
	}
	s.t.Setenv(managerEnvEnv, string(data))
}

// Instances returns the unit names of the live instances (request
// processes) the activator of the .socket unit named socketUnit started,
// sorted: <name>@<n>.service for <name>.socket. An instance is live from
// its start until the activator has reaped it; one whose request process
// exited with a non-zero status is failed, not live.
func (s *Systemctl) Instances(socketUnit string) []string {
	s.t.Helper()
	names, err := liveInstances(s.state, socketUnit)
	if err != nil {
		s.t.Fatal(err)
	}
	return names
}

// ActivatorRunning reports whether an activator a start of the .socket
// unit named socketUnit left running still runs: it listens, or a stop
// closed its listener and it waits for the instances it started to exit.
func (s *Systemctl) ActivatorRunning(socketUnit string) bool {
	s.t.Helper()
	_, err := os.Lstat(activatorFile(s.state, socketUnit))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		s.t.Fatal(err)
	}
	return err == nil
}

// activatorFile is the file, in the state directory state, that holds the
// pid of the activator of the .socket unit named socketUnit while it runs:
// the activator writes it before it says it listens and removes it right
// before it exits after a stop (not when killed).
func activatorFile(state, socketUnit string) string {
	return filepath.Join(state, socketUnit, "activator")
}

// instancesDir is the directory, in the state directory state, of the
// records of the live instances of the .socket unit named socketUnit: a
// file named after each instance unit, holding its instance record as
// JSON, which the activator writes (see writeRecord) once it started the
// instance and removes once it reaped it.
func instancesDir(state, socketUnit string) string {
	return filepath.Join(state, socketUnit, "instances")
}

// failedDir is the directory, in the state directory state, of the records
// of the failed instances of the .socket unit named socketUnit: those whose
// request process exited with a non-zero status, in the form of the
// records of instancesDir. The activator writes one before it removes the
// instance's live record.
func failedDir(state, socketUnit string) string {
	return filepath.Join(state, socketUnit, "failed")
}

// listeningFile is the file, in the state directory state, that holds the
// pid of the activator of the .socket unit named socketUnit while it
// listens: the activator writes it before it says it listens and removes
// it once a stop closed its listener and removed its socket file.
func listeningFile(state, socketUnit string) string {
	return filepath.Join(state, socketUnit, "listening")
}

// instance is the record of a live instance (see instancesDir).
type instance struct {
	Pid         int    `json:"pid"`         // the pid of its request process
	Description string `json:"description"` // the Description= of its template service
}

// liveInstances returns the unit names of the live instances of the
// .socket unit named socketUnit in the state directory state, sorted;
// none when it never had one.
func liveInstances(state, socketUnit string) ([]string, error) {
	return recordNames(instancesDir(state, socketUnit))
}

// recordNames returns the names of the instance records in the directory
// dir, sorted; none when it does not exist.
func recordNames(dir string) ([]string, error) {
	entries, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var names []string
	for _, e := range entries {
		if !strings.HasPrefix(e.Name(), ".") {
			names = append(names, e.Name())
		}
	}
	return names, nil
}

// readInstance returns the record of the live instance named name of the
// .socket unit named socketUnit in the state directory state; an error
// satisfying errors.Is(err, os.ErrNotExist) when it is not live.
func readInstance(state, socketUnit, name string) (instance, error) {
	return readRecord(filepath.Join(instancesDir(state, socketUnit), name))
}

// readRecord returns the instance record in the file at path.
func readRecord(path string) (instance, error) {
	var rec instance
	data, err := os.ReadFile(path)
	if err != nil {
		return rec, err
	}
	err = json.Unmarshal(data, &rec)
	return rec, err
}

// FailReload makes daemon-reload write stderr to its stderr and exit 1.
func (s *Systemctl) FailReload(stderr string) { s.t.Setenv(failReloadEnv, stderr) }

// FailStart makes start write stderr to its stderr and exit 1.
func (s *Systemctl) FailStart(stderr string) { s.t.Setenv(failStartEnv, stderr) }

// FailStop makes every stop, of a socket or of instances, write stderr to
// its stderr and exit 1 without doing anything.
func (s *Systemctl) FailStop(stderr string) { s.t.Setenv(failStopEnv, stderr) }

// HangStart makes start never return (until maxLifetime).
func (s *Systemctl) HangStart() { s.t.Setenv(hangStartEnv, "1") }

// NeverListen makes start succeed without anything listening on the
// socket of the unit.
func (s *Systemctl) NeverListen() { s.t.Setenv(neverListenEnv, "1") }

// killActivators kills every activator a start recorded in s.pids, and
// every request process an activator recorded there.
func (s *Systemctl) killActivators() {
	data, _ := os.ReadFile(s.pids)
	for line := range strings.Lines(string(data)) {
		if pid, err := strconv.Atoi(strings.TrimSpace(line)); err == nil {
			_ = syscall.Kill(pid, syscall.SIGKILL)
		}
	}
}

// runSystemctl is the fake systemctl run with args: it records them, then
// does what `systemctl --user daemon-reload`, `systemctl --user start
// <name>.socket`, `systemctl --user stop <name>.socket`, `systemctl --user
// stop <name>@<n>.service...`, `systemctl --user is-active <name>.socket`
// and `systemctl --user list-units --plain --no-legend --full <pattern>...`
// (the three flags in any order) would, as the environment of the fake
// says, and returns the exit code.
// Anything else is a usage error, exit 2.
func runSystemctl(args []string) int {
	if err := appendLine(os.Getenv(logEnv), args); err != nil {
		fmt.Fprintln(os.Stderr, "fake systemctl:", err)
		return 1
	}
	switch {
	case len(args) == 2 && args[0] == "--user" && args[1] == "daemon-reload":
		return fail(os.Getenv(failReloadEnv))
	case len(args) == 3 && args[0] == "--user" && args[1] == "start" && strings.HasSuffix(args[2], ".socket"):
		if code := fail(os.Getenv(failStartEnv)); code != 0 {
			return code
		}
		if os.Getenv(hangStartEnv) != "" {
			time.Sleep(maxLifetime)
			return 1
		}
		if os.Getenv(neverListenEnv) != "" {
			return 0
		}
		if err := startActivator(args[2]); err != nil {
			fmt.Fprintln(os.Stderr, "fake systemctl:", err)
			return 1
		}
		return 0
	case len(args) >= 3 && args[0] == "--user" && args[1] == "stop" &&
		(len(args) == 3 && strings.HasSuffix(args[2], ".socket") || allServices(args[2:])):
		if code := fail(os.Getenv(failStopEnv)); code != 0 {
			return code
		}
		if strings.HasSuffix(args[2], ".socket") {
			return stopSocket(args[2])
		}
		return stopInstances(args[2:])
	case len(args) > 5 && args[0] == "--user" && args[1] == "list-units" &&
		slices.Equal(slices.Sorted(slices.Values(args[2:5])), []string{"--full", "--no-legend", "--plain"}):
		if err := listUnits(os.Getenv(stateEnv), args[5:]); err != nil {
			fmt.Fprintln(os.Stderr, "fake systemctl:", err)
			return 1
		}
		return 0
	case len(args) == 3 && args[0] == "--user" && args[1] == "is-active" && strings.HasSuffix(args[2], ".socket"):
		return isActive(args[2])
	}
	fmt.Fprintf(os.Stderr, "fake systemctl: unsupported arguments %q\n", args)
	return 2
}

// isActive says whether the .socket unit named unit is active, as
// `systemctl --user is-active` does, and returns the exit code: it prints
// active and returns 0 while an activator listens for the unit; otherwise,
// also for a unit never started, or stopped while an instance it started
// still runs, it prints inactive and returns 3.
func isActive(unit string) int {
	_, err := os.Lstat(listeningFile(os.Getenv(stateEnv), unit))
	if errors.Is(err, os.ErrNotExist) {
		fmt.Println("inactive")
		return 3
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "fake systemctl:", err)
		return 1
	}
	fmt.Println("active")
	return 0
}

// allServices reports whether every one of units names a .service unit.
func allServices(units []string) bool {
	return !slices.ContainsFunc(units, func(unit string) bool { return !strings.HasSuffix(unit, ".service") })
}

// stopSocket stops the .socket unit named unit, as `systemctl --user stop`
// does, and returns the exit code: 5, as for a unit not loaded, when its
// unit file is not in $XDG_RUNTIME_DIR/systemd/user; 0 at once when no
// activator listens for it; otherwise it sends the activator SIGTERM (see
// runActivator) and returns 0 once the activator stopped listening, 1
// when that does not happen within stopTimeout. The instances the
// activator started keep running, as an Accept=yes instance is bound to
// its socket only by After= and TriggeredBy=.
func stopSocket(unit string) int {
	if _, err := os.Stat(filepath.Join(os.Getenv("XDG_RUNTIME_DIR"), "systemd", "user", unit)); err != nil {
		fmt.Fprintf(os.Stderr, "Unit %s not loaded.\n", unit)
		return 5
	}
	listening := listeningFile(os.Getenv(stateEnv), unit)
	data, err := os.ReadFile(listening)
	if errors.Is(err, os.ErrNotExist) {
		return 0
	}
	pid, err := strconv.Atoi(string(data))
	if err == nil {
		err = syscall.Kill(pid, syscall.SIGTERM)
	}
	if err == nil && !waitGone(listening, stopTimeout) {
		err = fmt.Errorf("the activator of %s did not stop listening within %v", unit, stopTimeout)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "fake systemctl:", err)
		return 1
	}
	return 0
}

// stopInstances stops the instances named names, as `systemctl --user
// stop` does, and returns the exit code: it sends SIGTERM to the request
// process of each live one, SIGKILL to one that has not exited within
// stopTimeout, and returns once each has exited (its record is gone),
// with 0; with 5, as for a unit not loaded, when one of names is not a
// live instance, the others stopped all the same; with 1 when one did
// not exit within stopTimeout of SIGKILL.
func stopInstances(names []string) int {
	state := os.Getenv(stateEnv)
	code := 0
	type signalled struct {
		record string // the path of its instance record
		pid    int
	}
	var pending []signalled
	for _, name := range names {
		template, _, ok := strings.Cut(name, "@")
		socketUnit := template + ".socket"
		rec, err := readInstance(state, socketUnit, name)
		if !ok || errors.Is(err, os.ErrNotExist) {
			fmt.Fprintf(os.Stderr, "Unit %s not loaded.\n", name)
			code = 5
			continue
		}
		if err != nil {
			fmt.Fprintln(os.Stderr, "fake systemctl:", err)
			return 1
		}
		// An error is a process that is gone, whose record goes with it.
		_ = syscall.Kill(rec.Pid, syscall.SIGTERM)
		pending = append(pending, signalled{filepath.Join(instancesDir(state, socketUnit), name), rec.Pid})
	}
	grace := time.Now().Add(stopTimeout)
	for _, p := range pending {
		if waitGone(p.record, time.Until(grace)) {
			continue
		}
		_ = syscall.Kill(p.pid, syscall.SIGKILL)
		if !waitGone(p.record, stopTimeout) {
			fmt.Fprintf(
				os.Stderr,
				"fake systemctl: %s did not exit within %v of SIGKILL\n",
				filepath.Base(p.record),
				stopTimeout,
			)
			return 1
		}
	}
	return code
}

// stopTimeout bounds how long a stop waits for an activator to stop
// listening, or for an instance to exit after a signal.
const stopTimeout = 5 * time.Second

// waitGone reports whether the file at path is gone, polling it until
// timeout passes.
func waitGone(path string, timeout time.Duration) bool {
	for deadline := time.Now().Add(timeout); ; time.Sleep(10 * time.Millisecond) {
		if _, err := os.Lstat(path); errors.Is(err, os.ErrNotExist) {
			return true
		}
		if time.Now().After(deadline) {
			return false
		}
	}
}

// listUnits prints, sorted, a line `<unit> loaded active running
// <description>` for each live instance, and a line `<unit> loaded failed
// failed <description>` for each failed one, of any .socket unit in the
// state directory state, whose unit name matches one of patterns
// (path.Match), as list-units --plain --no-legend --full prints a running
// and a failed unit.
func listUnits(state string, patterns []string) error {
	sockets, err := os.ReadDir(state)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	var lines []string
	for _, socket := range sockets {
		for _, kind := range []struct{ dir, status string }{
			{instancesDir(state, socket.Name()), " loaded active running "},
			{failedDir(state, socket.Name()), " loaded failed failed "},
		} {
			names, err := recordNames(kind.dir)
			if err != nil {
				return err
			}
			for _, name := range names {
				matched, err := matchAny(patterns, name)
				if err != nil {
					return err
				}
				if !matched {
					continue
				}
				rec, err := readRecord(filepath.Join(kind.dir, name))
				if errors.Is(err, os.ErrNotExist) {
					continue // it exited since
				}
				if err != nil {
					return err
				}
				lines = append(lines, name+kind.status+rec.Description+"\n")
			}
		}
	}
	slices.Sort(lines)
	_, err = os.Stdout.WriteString(strings.Join(lines, ""))
	return err
}

// matchAny reports whether name matches one of the path.Match patterns.
func matchAny(patterns []string, name string) (bool, error) {
	for _, p := range patterns {
		if ok, err := path.Match(p, name); ok || err != nil {
			return ok, err
		}
	}
	return false, nil
}

// fail writes stderr, when it is not empty, to the standard error and
// returns 1; it returns 0 for an empty stderr.
func fail(stderr string) int {
	if stderr == "" {
		return 0
	}
	fmt.Fprintln(os.Stderr, stderr)
	return 1
}

// appendLine appends v as one line of JSON to the file at path.
func appendLine(path string, v any) error {
	line, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return appendText(path, string(line)+"\n")
}

// startActivator starts the activator of the .socket unit file named unit, in
// $XDG_RUNTIME_DIR/systemd/user, detached in its own session, records its
// pid in the pids file of the fake, and returns once it listens, as
// `systemctl start` returns once the activation socket is active.
func startActivator(unit string) error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	path := filepath.Join(os.Getenv("XDG_RUNTIME_DIR"), "systemd", "user", unit)
	cmd := exec.Command(exe, path)
	cmd.Args[0] = activatorName
	// Its stdin and stderr are null: one inherited from this systemctl
	// would hold the pipe of the caller open, which waits for it to close.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	out, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	if err := appendText(os.Getenv(pidsEnv), strconv.Itoa(cmd.Process.Pid)+"\n"); err != nil {
		_ = cmd.Process.Kill()
		return err
	}
	if line, err := bufio.NewReader(out).ReadString('\n'); err != nil || line != "listening\n" {
		return fmt.Errorf("activator of %s did not listen: %q, %v", unit, line, err)
	}
	return nil
}

// writeInstance writes rec, as JSON, to the instance record at path (see
// writeRecord).
func writeInstance(path string, rec instance) error {
	data, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	return writeRecord(path, string(data))
}

// writeRecord writes text to the file at path atomically, through a
// temporary file in its directory whose name starts with a dot, which
// readers skip, creating the directory when it is missing.
func writeRecord(path, text string) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, ".tmp-*")
	if err != nil {
		return err
	}
	_, err = f.WriteString(text)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(f.Name(), path)
	}
	if err != nil {
		_ = os.Remove(f.Name())
	}
	return err
}

// appendText appends text to the file at path.
func appendText(path, text string) error {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	defer f.Close()
	_, err = f.WriteString(text)
	return err
}

// runActivator is the activator of the .socket unit file args[0]: it
// sets the variables of SetManagerEnv in its own environment, listens on
// the unit's ListenStream= path with its SocketMode=, as the service
// manager does for an active activation socket (replacing a stale socket file
// there), records that it listens (see listeningFile), says "listening"
// on stdout and closes it, then accepts connections, starting the
// request process of each as its template service would (see
// startRequest), until it is killed, or maxLifetime passes, or SIGTERM
// (from a stop) comes. It records that it runs (see activatorFile) too.
// On SIGTERM it closes its listener, removes the socket file when the
// unit says RemoveOnStop=yes, removes its listening record, and exits,
// removing its running record, once every request process it started
// has exited.
func runActivator(args []string) int {
	if len(args) != 1 {
		fmt.Fprintln(os.Stderr, "fake activator: want the .socket unit file")
		return 2
	}
	if err := setManagerEnv(os.Getenv(managerEnvEnv)); err != nil {
		fmt.Fprintln(os.Stderr, "fake activator:", err)
		return 1
	}
	listen, mode, removeOnStop, err := readSocketUnit(args[0])
	if err != nil {
		fmt.Fprintln(os.Stderr, "fake activator:", err)
		return 1
	}
	_ = os.Remove(listen)
	l, err := net.ListenUnix("unix", &net.UnixAddr{Name: listen, Net: "unix"})
	if err != nil {
		fmt.Fprintln(os.Stderr, "fake activator:", err)
		return 1
	}
	defer l.Close()
	// The socket file stays, as with RemoveOnStop=no, unless removed below.
	l.SetUnlinkOnClose(false)
	if err := os.Chmod(listen, mode); err != nil {
		fmt.Fprintln(os.Stderr, "fake activator:", err)
		return 1
	}
	stop := make(chan os.Signal, 1)
	signal.Notify(stop, syscall.SIGTERM)
	state, unit, pid := os.Getenv(stateEnv), filepath.Base(args[0]), strconv.Itoa(os.Getpid())
	running, listening := activatorFile(state, unit), listeningFile(state, unit)
	if err := errors.Join(writeRecord(running, pid), writeRecord(listening, pid)); err != nil {
		fmt.Fprintln(os.Stderr, "fake activator:", err)
		return 1
	}
	os.Stdout.WriteString("listening\n")
	os.Stdout.Close()
	var requests sync.WaitGroup
	accepted := make(chan struct{})
	go func() {
		accept(l, args[0], &requests)
		close(accepted)
	}()
	select {
	case <-stop:
	case <-time.After(maxLifetime):
		return 0
	}
	_ = l.Close()
	<-accepted // no request process starts any more
	if removeOnStop {
		_ = os.Remove(listen)
	}
	_ = os.Remove(listening)
	requests.Wait()
	_ = os.Remove(running)
	return 0
}

// setManagerEnv sets in the process's environment the variables of vars,
// the JSON object SetManagerEnv wrote; "" sets none.
func setManagerEnv(vars string) error {
	if vars == "" {
		return nil
	}
	var m map[string]string
	if err := json.Unmarshal([]byte(vars), &m); err != nil {
		return fmt.Errorf("%s: %w", managerEnvEnv, err)
	}
	for name, value := range m {
		if err := os.Setenv(name, value); err != nil {
			return err
		}
	}
	return nil
}

// serviceUnitOf is the template service unit file beside the .socket unit file
// file socketUnit: <name>@.service for <name>.socket.
func serviceUnitOf(socketUnit string) string {
	return strings.TrimSuffix(socketUnit, ".socket") + "@.service"
}

// accept accepts the connections of l, the listener of the .socket unit
// file socketUnit, until it fails or is closed, starting the request
// process of each as an instance of its template service (see
// startRequest, which counts it in requests), named <name>@<n>-<pid>.service
// for <name>.socket, n counting from 0 and pid the activator's; what
// fails goes to the request log.
func accept(l net.Listener, socketUnit string, requests *sync.WaitGroup) {
	unit := filepath.Base(socketUnit)
	service := serviceUnitOf(socketUnit)
	instances, failed := instancesDir(os.Getenv(stateEnv), unit), failedDir(os.Getenv(stateEnv), unit)
	for n := 0; ; n++ {
		conn, err := l.Accept()
		if errors.Is(err, net.ErrClosed) {
			return
		}
		if err != nil {
			logRequest("fake activator: accept: %v\n", err)
			return
		}
		instance := fmt.Sprintf("%s@%d-%d.service", strings.TrimSuffix(unit, ".socket"), n, os.Getpid())
		instanceDir, failedDir := filepath.Join(instances, instance), filepath.Join(failed, instance)
		if err := startRequest(conn, service, instanceDir, failedDir, requests); err != nil {
			logRequest("fake activator: %v\n", err)
		}
	}
}

// startRequest starts the request process of conn as the service manager
// starts an instance of the template service unit file service for a
// connection with Accept=yes: it runs the service's ExecStart= (see
// readServiceUnit), read now, with conn as fd 3, LISTEN_FDS=1 and
// LISTEN_PID its own pid (set by the shell it execs from), in the
// activator's environment, its stdin and stdout null and its stderr the
// request log. It records the pid in the pids file of the fake, for the
// test to kill it, and in the instance record at record, which it removes
// once it reaped the process, and returns once it started: each
// connection runs in a process of its own, at once. The process counts in
// requests from its start until it is reaped; one that exited with a
// non-zero status leaves its instance record at failed first.
func startRequest(conn net.Conn, service, record, failed string, requests *sync.WaitGroup) error {
	defer conn.Close()
	unix, ok := conn.(*net.UnixConn)
	if !ok {
		return fmt.Errorf("connection %T is not a Unix one", conn)
	}
	f, err := unix.File()
	if err != nil {
		return err
	}
	defer f.Close()
	argv, description, err := readServiceUnit(service)
	if err != nil {
		return err
	}
	// $$ is the pid of the shell, which exec keeps for the program.
	cmd := exec.Command("/bin/sh", append([]string{"-c", `LISTEN_PID=$$; export LISTEN_PID; exec "$0" "$@"`}, argv...)...)
	cmd.Env = append(os.Environ(), "LISTEN_FDS=1", "LISTEN_FDNAMES=connection")
	cmd.ExtraFiles = []*os.File{f}
	stderr, err := os.OpenFile(os.Getenv(requestLogEnv), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	defer stderr.Close()
	cmd.Stderr = stderr
	if err := cmd.Start(); err != nil {
		return err
	}
	pid := strconv.Itoa(cmd.Process.Pid)
	err = writeInstance(record, instance{Pid: cmd.Process.Pid, Description: description})
	requests.Add(1)
	go func() {
		defer requests.Done()
		err := cmd.Wait()
		var exit *exec.ExitError
		if errors.As(err, &exit) && exit.ExitCode() > 0 {
			_ = writeInstance(failed, instance{Pid: cmd.Process.Pid, Description: description})
		}
		_ = os.Remove(record)
	}()
	return errors.Join(err, appendText(os.Getenv(pidsEnv), pid+"\n"))
}

// logRequest appends what format and args say to the request log.
func logRequest(format string, args ...any) {
	_ = appendText(os.Getenv(requestLogEnv), fmt.Sprintf(format, args...))
}

// readSocketUnit returns the ListenStream= path, %% read as %, the only
// specifier escape up writes, the SocketMode= and whether RemoveOnStop=
// is yes, of the .socket unit file at path.
func readSocketUnit(path string) (listen string, mode os.FileMode, removeOnStop bool, err error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return "", 0, false, err
	}
	for line := range strings.Lines(string(data)) {
		key, value, _ := strings.Cut(strings.TrimSuffix(line, "\n"), "=")
		value = strings.ReplaceAll(value, "%%", "%")
		switch key {
		case "ListenStream":
			listen = value
		case "SocketMode":
			m, err := strconv.ParseUint(value, 8, 32)
			if err != nil {
				return "", 0, false, fmt.Errorf("%s: SocketMode=%s: %w", path, value, err)
			}
			mode = os.FileMode(m)
		case "RemoveOnStop":
			removeOnStop = value == "yes"
		}
	}
	if listen == "" || mode == 0 {
		return "", 0, false, fmt.Errorf("%s has no ListenStream= or no SocketMode=", path)
	}
	return listen, mode, removeOnStop, nil
}

// readServiceUnit returns the command line of the ExecStart= of the
// template service unit file at path, split into the program and its
// arguments as systemd splits it (systemd.service(5)): words separated by
// spaces, each bare or in double quotes, a backslash escaping the
// character after it, then %% read as % and $$ as $, the only specifier
// and variable escapes up writes; and its Description=, %% read as %.
func readServiceUnit(path string) (argv []string, description string, err error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, "", err
	}
	for line := range strings.Lines(string(data)) {
		key, value, _ := strings.Cut(strings.TrimSuffix(line, "\n"), "=")
		switch key {
		case "ExecStart":
			if argv, err = splitExecStart(value); err != nil {
				return nil, "", err
			}
		case "Description":
			description = strings.ReplaceAll(value, "%%", "%")
		}
	}
	if argv == nil {
		return nil, "", fmt.Errorf("%s has no ExecStart=", path)
	}
	return argv, description, nil
}

// splitExecStart splits line, the value of an ExecStart=, as
// readServiceUnit describes.
func splitExecStart(line string) ([]string, error) {
	unescape := strings.NewReplacer("%%", "%", "$$", "$")
	var (
		argv    []string
		word    strings.Builder
		inWord  bool // a word has begun, so a space ends it
		quoted  bool // within double quotes
		escaped bool // the character before was a backslash
	)
	for _, r := range line {
		switch {
		case escaped:
			word.WriteRune(r)
			escaped = false
		case r == '\\':
			escaped, inWord = true, true
		case r == '"':
			quoted, inWord = !quoted, true
		case r == ' ' && !quoted:
			if inWord {
				argv = append(argv, unescape.Replace(word.String()))
				word.Reset()
				inWord = false
			}
		default:
			word.WriteRune(r)
			inWord = true
		}
	}
	if quoted || escaped {
		return nil, fmt.Errorf("ExecStart=%s ends within a quote or an escape", line)
	}
	if inWord {
		argv = append(argv, unescape.Replace(word.String()))
	}
	if len(argv) == 0 {
		return nil, errors.New("ExecStart= names no program")
	}
	return argv, nil
}
