// Package activationtest is for tests only: a fake `systemctl --user`
// that stands in for the user service manager `hostrunner up` drives with
// process: per-request, and the activator it starts for an activation socket.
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
	"path/filepath"
	"strconv"
	"strings"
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
	hangStartEnv   = "HOSTRUNNER_FAKE_SYSTEMCTL_HANG_START"   // start never returns
	neverListenEnv = "HOSTRUNNER_FAKE_SYSTEMCTL_NEVER_LISTEN" // start succeeds and nothing listens
	requestLogEnv  = "HOSTRUNNER_FAKE_SYSTEMCTL_REQUEST_LOG"  // the file the stderr of every request process is appended to
	managerEnvEnv  = "HOSTRUNNER_FAKE_SYSTEMCTL_MANAGER_ENV"  // JSON object of the variables the activator sets for itself, as the service manager's own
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
	t                     testing.TB
	log, pids, requestLog string
	managerEnv            map[string]string // see SetManagerEnv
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
	s := &Systemctl{t: t, log: filepath.Join(dir, "calls.jsonl"), pids: filepath.Join(dir, "activators.pids"), requestLog: filepath.Join(dir, "requests.log")}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv(logEnv, s.log)
	t.Setenv(pidsEnv, s.pids)
	t.Setenv(requestLogEnv, s.requestLog)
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

// FailReload makes daemon-reload write stderr to its stderr and exit 1.
func (s *Systemctl) FailReload(stderr string) { s.t.Setenv(failReloadEnv, stderr) }

// FailStart makes start write stderr to its stderr and exit 1.
func (s *Systemctl) FailStart(stderr string) { s.t.Setenv(failStartEnv, stderr) }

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
// does what `systemctl --user daemon-reload` and `systemctl --user start
// <name>.socket` would, as the environment of the fake says, and returns
// the exit code. Anything else is a usage error, exit 2.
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
	}
	fmt.Fprintf(os.Stderr, "fake systemctl: unsupported arguments %q\n", args)
	return 2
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
// there), says "listening" on stdout and closes it, then accepts
// connections until it is killed, or maxLifetime passes, starting the
// request process of each as its template service would (see
// startRequest).
func runActivator(args []string) int {
	if len(args) != 1 {
		fmt.Fprintln(os.Stderr, "fake activator: want the .socket unit file")
		return 2
	}
	if err := setManagerEnv(os.Getenv(managerEnvEnv)); err != nil {
		fmt.Fprintln(os.Stderr, "fake activator:", err)
		return 1
	}
	listen, mode, err := readSocketUnit(args[0])
	if err != nil {
		fmt.Fprintln(os.Stderr, "fake activator:", err)
		return 1
	}
	_ = os.Remove(listen)
	l, err := net.Listen("unix", listen)
	if err != nil {
		fmt.Fprintln(os.Stderr, "fake activator:", err)
		return 1
	}
	defer l.Close()
	if err := os.Chmod(listen, mode); err != nil {
		fmt.Fprintln(os.Stderr, "fake activator:", err)
		return 1
	}
	os.Stdout.WriteString("listening\n")
	os.Stdout.Close()
	go accept(l, serviceUnitOf(args[0]))
	time.Sleep(maxLifetime)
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

// accept accepts the connections of l until it fails, starting the
// request process of each with the template service unit file service
// (see startRequest); what fails goes to the request log.
func accept(l net.Listener, service string) {
	for {
		conn, err := l.Accept()
		if err != nil {
			logRequest("fake activator: accept: %v\n", err)
			return
		}
		if err := startRequest(conn, service); err != nil {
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
// test to kill it, and returns once it started: each connection runs in a
// process of its own, at once.
func startRequest(conn net.Conn, service string) error {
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
	argv, err := readServiceUnit(service)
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
	go func() { _ = cmd.Wait() }()
	return appendText(os.Getenv(pidsEnv), strconv.Itoa(cmd.Process.Pid)+"\n")
}

// logRequest appends what format and args say to the request log.
func logRequest(format string, args ...any) {
	_ = appendText(os.Getenv(requestLogEnv), fmt.Sprintf(format, args...))
}

// readSocketUnit returns the ListenStream= path and the SocketMode= of the
// .socket unit file at path, %% read as %, the only specifier escape up
// writes.
func readSocketUnit(path string) (listen string, mode os.FileMode, err error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return "", 0, err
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
				return "", 0, fmt.Errorf("%s: SocketMode=%s: %w", path, value, err)
			}
			mode = os.FileMode(m)
		}
	}
	if listen == "" || mode == 0 {
		return "", 0, fmt.Errorf("%s has no ListenStream= or no SocketMode=", path)
	}
	return listen, mode, nil
}

// readServiceUnit returns the command line of the ExecStart= of the
// template service unit file at path, split into the program and its
// arguments as systemd splits it (systemd.service(5)): words separated by
// spaces, each bare or in double quotes, a backslash escaping the
// character after it, then %% read as % and $$ as $, the only specifier
// and variable escapes up writes.
func readServiceUnit(path string) ([]string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	for line := range strings.Lines(string(data)) {
		if value, ok := strings.CutPrefix(strings.TrimSuffix(line, "\n"), "ExecStart="); ok {
			return splitExecStart(value)
		}
	}
	return nil, fmt.Errorf("%s has no ExecStart=", path)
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
