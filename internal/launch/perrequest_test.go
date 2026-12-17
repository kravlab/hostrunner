package launch

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kravlab/hostrunner/internal/activation"
	"github.com/kravlab/hostrunner/internal/activation/activationtest"
	"github.com/kravlab/hostrunner/internal/allow"
	"github.com/kravlab/hostrunner/internal/protocol"
	"github.com/kravlab/hostrunner/internal/settings"
	"github.com/kravlab/hostrunner/internal/transport"
)

// perRequestConfig is fakeConfig with process: per-request and the default
// stop timeout, the fake
// systemctl first on PATH and XDG_RUNTIME_DIR a directory of its own, whose
// systemd/user is the unit directory, returned too.
func perRequestConfig(t *testing.T) (Config, *activationtest.Systemctl, string) {
	t.Helper()
	cfg := fakeConfig(t, "serve")
	cfg.Process = settings.ProcessPerRequest
	cfg.StopTimeout = settings.DefaultStopTimeout
	runtime := shortDir(t)
	t.Setenv("XDG_RUNTIME_DIR", runtime)
	return cfg, activationtest.Install(t), filepath.Join(runtime, "systemd", "user")
}

// requestEnv, set to a file, makes the test binary, started by an activator
// of the fake systemctl as `<it> request --runtime-dir <dir>`, act as a
// request process (see runFakeRequest), which appends its pid to that file.
const requestEnv = "HOSTRUNNER_LAUNCH_TEST_REQUEST"

// requestLifetime bounds a fake request process a test failed to end.
const requestLifetime = 2 * time.Minute

// runFakeRequest is the process a requestEnv test binary runs: it appends
// its pid to the file requestEnv names, then exits once its connection,
// fd 3, closes, or after requestLifetime.
func runFakeRequest() {
	appendLine(os.Getenv(requestEnv), strconv.Itoa(os.Getpid()))
	closed := make(chan struct{})
	go func() {
		_, _ = io.Copy(io.Discard, os.NewFile(3, "connection"))
		close(closed)
	}()
	select {
	case <-closed:
	case <-time.After(requestLifetime):
	}
	os.Exit(0)
}

// startedRequests makes every request process started from now on record
// its pid (see requestEnv) and returns the file it records it in.
func startedRequests(t *testing.T) string {
	t.Helper()
	file := filepath.Join(t.TempDir(), "requests")
	t.Setenv(requestEnv, file)
	return file
}

// waitRequests waits, for 5 s at most, until n request processes recorded
// their pid in file (see startedRequests), and returns their pids.
func waitRequests(t *testing.T, file string, n int) []int {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		if got := lines(t, file); len(got) >= n {
			pids := make([]int, len(got))
			for i, l := range got {
				pids[i], _ = strconv.Atoi(l)
			}
			return pids
		}
		if time.Now().After(deadline) {
			t.Fatalf("request processes %q, want %d", lines(t, file), n)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// assertNoDaemon fails unless no daemon was started for cfg: none recorded
// its pid and nothing listens on the approval socket.
func assertNoDaemon(t *testing.T, cfg Config) {
	t.Helper()
	if pids := lines(t, filepath.Join(cfg.Dir, "fake.pids")); len(pids) != 0 {
		t.Errorf("daemons started: %v, want none", pids)
	}
	if listening(context.Background(), ApprovalSocket(cfg.Dir)) {
		t.Error("something listens on the approval socket")
	}
}

func TestUpWithProcessPerRequestStartsTheActivationSocketAndNoDaemon(t *testing.T) {
	cfg, systemctl, unitDir := perRequestConfig(t)
	if err := Up(context.Background(), cfg); err != nil {
		t.Fatalf("Up: %v", err)
	}
	units, err := os.ReadDir(unitDir)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, u := range units {
		names = append(names, u.Name())
	}
	if len(names) != 2 || !regexp.MustCompile(`^hostrunner-[0-9a-f]{16}\.socket$`).MatchString(names[0]) ||
		names[1] != names[0][:len("hostrunner-")+16]+"@.service" {
		t.Fatalf("unit files %q, want hostrunner-<hash>.socket and hostrunner-<hash>@.service", names)
	}
	want := [][]string{{"--user", "daemon-reload"}, {"--user", "is-active", names[0]}, {"--user", "start", names[0]}}
	if got := systemctl.Calls(); !reflect.DeepEqual(got, want) {
		t.Fatalf("systemctl calls %q, want %q", got, want)
	}
	if info, err := os.Lstat(Socket(cfg.Dir)); err != nil || info.Mode().Type() != os.ModeSocket {
		t.Fatalf("socket %s: %v, %v; want a socket", Socket(cfg.Dir), info, err)
	}
	assertNoDaemon(t, cfg)
}

func TestUpWithProcessPerRequestWritesTheEnvironmentAndTheArmRecordBesideTheRuntimeDir(t *testing.T) {
	cfg, _, _ := perRequestConfig(t)
	cfg.Environ = []string{"A=1", "MULTI=x\ny=z", "EQ=a=b"}
	before := time.Now()
	if err := Up(context.Background(), cfg); err != nil {
		t.Fatalf("Up: %v", err)
	}
	after := time.Now()

	env, err := os.ReadFile(cfg.Dir + ".env")
	if err != nil {
		t.Fatal(err)
	}
	if want := "A=1\x00MULTI=x\ny=z\x00EQ=a=b\x00"; string(env) != want {
		t.Fatalf("environment file %q, want %q", env, want)
	}
	data, err := os.ReadFile(cfg.Dir + ".arm.json")
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{cfg.Dir + ".env", cfg.Dir + ".arm.json"} {
		if info, _ := os.Lstat(path); info.Mode() != 0o600 {
			t.Errorf("%s mode %v, want a regular file of mode 0600", path, info.Mode())
		}
	}
	var record struct {
		Version     int               `json:"version"`
		ArmedAt     string            `json:"armed_at"`
		RulesDigest string            `json:"rules_digest"`
		Settings    map[string]string `json:"settings"`
		ServeArgs   []string          `json:"serve_args"`
	}
	if err := json.Unmarshal(data, &record); err != nil {
		t.Fatalf("arm record %s: %v", data, err)
	}
	armedAt, err := time.Parse(time.RFC3339Nano, record.ArmedAt)
	if err != nil || armedAt.Before(before) || armedAt.After(after) {
		t.Errorf("armed_at %q (%v), want an RFC 3339 time during Up", record.ArmedAt, err)
	}
	// The rules file of fakeConfig is missing, whose digest is "missing".
	if record.Version != 1 || record.RulesDigest != "missing" {
		t.Errorf("version %d, rules_digest %q; want 1, missing", record.Version, record.RulesDigest)
	}
	if record.Settings["process"] != "per-request" || !maps.Equal(record.Settings, cfg.Settings.ArmSettings()) {
		t.Errorf("settings %v, want the arm settings of up %v", record.Settings, cfg.Settings.ArmSettings())
	}
	if want := ServeArgs(cfg, Socket(cfg.Dir))[1:]; !slices.Equal(record.ServeArgs, want) ||
		!slices.Contains(record.ServeArgs, "--watch") || record.ServeArgs[0] != "--socket" ||
		record.ServeArgs[1] != filepath.Join(cfg.Dir, "hostrunner.sock") {
		t.Errorf("serve_args %q, want the arguments of serve %q", record.ServeArgs, want)
	}
}

// The arm record names the workspace and the container workspace of the up
// and the build version of its hostrunner, which stop reads to find what
// belongs to a workspace.
func TestUpWithProcessPerRequestRecordsTheWorkspacesAndTheBuildVersion(t *testing.T) {
	cfg, _, _ := perRequestConfig(t)
	cfg.BuildVersion = "v1.2.3"
	if err := Up(context.Background(), cfg); err != nil {
		t.Fatalf("Up: %v", err)
	}
	record, err := activation.ReadRecord(activation.RecordFile(cfg.Dir))
	if err != nil {
		t.Fatal(err)
	}
	if record.Workspace != "/home/u/app" || record.ContainerWorkspace != "/workspaces/app" ||
		record.BuildVersion != "v1.2.3" {
		t.Errorf("arm record workspace %q, container workspace %q, build version %q; "+
			"want /home/u/app, /workspaces/app, v1.2.3",
			record.Workspace, record.ContainerWorkspace, record.BuildVersion)
	}
}

// A runtime directory reached through a symbolic link has its environment
// file, arm record and copy of the allowed rules beside its target, where
// the allow store keys it, so that the request processes and hostrunner
// allow, which name the directory so, find them; none lies beside the link.
func TestUpWithProcessPerRequestWritesTheFilesBesideTheTargetOfALinkedRuntimeDir(t *testing.T) {
	cfg, _, _ := perRequestConfig(t)
	target, link := cfg.Dir, cfg.Dir+"-link"
	if err := os.MkdirAll(target, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	real, err := filepath.EvalSymlinks(target)
	if err != nil {
		t.Fatal(err)
	}
	cfg.Dir = link
	if err := os.WriteFile(cfg.RulesFile, []byte("rules:\n  - command: date\n    args: none\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	allowCurrent(t, cfg)
	if err := Up(context.Background(), cfg); err != nil {
		t.Fatalf("Up: %v", err)
	}

	for _, name := range []string{activation.EnvFile(real), activation.RecordFile(real), activation.RulesCopyFile(real)} {
		if _, err := os.Lstat(name); err != nil {
			t.Errorf("beside the target of the runtime directory: %v", err)
		}
	}
	for _, name := range []string{activation.EnvFile(link), activation.RecordFile(link), activation.RulesCopyFile(link)} {
		if _, err := os.Lstat(name); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("beside the link of the runtime directory, %s: %v; want it missing", name, err)
		}
	}
}

// Every spelling of a runtime directory names the same units, so a runtime
// directory reached through a symbolic link has the units, and the start of
// its activation socket, named by its target; the socket listens where up
// was given it.
func TestUpWithProcessPerRequestNamesTheUnitsByTheTargetOfALinkedRuntimeDir(t *testing.T) {
	cfg, systemctl, unitDir := perRequestConfig(t)
	target, link := cfg.Dir, cfg.Dir+"-link"
	if err := os.MkdirAll(target, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	real, err := filepath.EvalSymlinks(target)
	if err != nil {
		t.Fatal(err)
	}
	cfg.Dir = link
	if err := Up(context.Background(), cfg); err != nil {
		t.Fatalf("Up: %v", err)
	}

	wantSocket, wantService := activation.SocketUnit(real), activation.ServiceUnit(real)
	units, err := os.ReadDir(unitDir)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, u := range units {
		names = append(names, u.Name())
	}
	if want := []string{wantSocket, wantService}; !slices.Equal(names, want) {
		t.Errorf("unit files %q, want %q", names, want)
	}
	if got, want := systemctl.Calls(), [][]string{
		{"--user", "daemon-reload"},
		{"--user", "is-active", wantSocket},
		{"--user", "start", wantSocket},
	}; !reflect.DeepEqual(got, want) {
		t.Errorf("systemctl calls %q, want %q", got, want)
	}
	socketUnit, err := os.ReadFile(filepath.Join(unitDir, wantSocket))
	if err != nil {
		t.Fatal(err)
	}
	if want := "ListenStream=" + Socket(link) + "\n"; !strings.Contains(string(socketUnit), want) {
		t.Errorf(".socket unit file:\n%s\nwant it to hold %q", socketUnit, want)
	}
}

func TestUpWithProcessPerRequestWritesTheUnitsOfTheRuntimeDir(t *testing.T) {
	cfg, systemctl, unitDir := perRequestConfig(t)
	if err := Up(context.Background(), cfg); err != nil {
		t.Fatalf("Up: %v", err)
	}
	start := systemctl.Calls()[1][2]
	socketUnit, err := os.ReadFile(filepath.Join(unitDir, start))
	if err != nil {
		t.Fatal(err)
	}
	wantSocket := "[Unit]\n" +
		"Description=hostrunner activation socket of the runtime directory " + cfg.Dir + "\n" +
		"\n" +
		"[Socket]\n" +
		"ListenStream=" + cfg.Dir + "/hostrunner.sock\n" +
		"Accept=yes\n" +
		"SocketMode=0600\n" +
		"RemoveOnStop=yes\n"
	if string(socketUnit) != wantSocket {
		t.Errorf(".socket unit file:\n%s\nwant:\n%s", socketUnit, wantSocket)
	}
	service, err := os.ReadFile(filepath.Join(unitDir, strings.TrimSuffix(start, ".socket")+"@.service"))
	if err != nil {
		t.Fatal(err)
	}
	wantService := "[Unit]\n" +
		"Description=hostrunner request process of the runtime directory " + cfg.Dir + "\n" +
		"\n" +
		"[Service]\n" +
		`ExecStart="` + cfg.Daemon + `" request --runtime-dir "` + cfg.Dir + `"` + "\n" +
		"StandardInput=null\n" +
		"StandardOutput=journal\n" +
		"StandardError=journal\n"
	if string(service) != wantService {
		t.Errorf("service:\n%s\nwant:\n%s", service, wantService)
	}
	if info, err := os.Stat(unitDir); err != nil || info.Mode().Perm() != 0o700 {
		t.Errorf("unit directory: %v, %v; want mode 0700", info, err)
	}
}

func TestUpWithProcessPerRequestFailsWithinTheReadyTimeoutWhenTheStartHangs(t *testing.T) {
	cfg, systemctl, _ := perRequestConfig(t)
	systemctl.HangStart()
	cfg.ReadyTimeout = time.Second
	began := time.Now()
	err := Up(context.Background(), cfg)
	if elapsed := time.Since(began); elapsed > cfg.ReadyTimeout+time.Second {
		t.Errorf("Up took %v, want at most the ready timeout 1s and a margin", elapsed)
	}
	if err == nil || !strings.Contains(err.Error(), "start the activation socket") ||
		!strings.Contains(err.Error(), "within the ready timeout 1s") {
		t.Fatalf("Up: %v, want the start not finishing within the ready timeout 1s", err)
	}
	assertNoDaemon(t, cfg)
}

func TestUpWithProcessPerRequestReportsEachFailingStepAndStartsNoDaemon(t *testing.T) {
	for _, c := range []struct {
		name  string
		setup func(t *testing.T, s *activationtest.Systemctl, unitDir string, cfg Config)
		calls int      // how many systemctl calls up made
		want  []string // what the error says
	}{
		{"the client cannot be installed", func(t *testing.T, _ *activationtest.Systemctl, _ string, cfg Config) {
			// A directory where the client belongs.
			if err := os.MkdirAll(filepath.Join(cfg.Dir, ClientName), 0o700); err != nil {
				t.Fatal(err)
			}
		}, 0, []string{"install client"}},
		{"the environment file cannot be written", func(t *testing.T, _ *activationtest.Systemctl, _ string, cfg Config) {
			if err := os.MkdirAll(activation.EnvFile(cfg.Dir), 0o700); err != nil { // a directory where the file belongs
				t.Fatal(err)
			}
		}, 0, []string{"write the environment file"}},
		// The directory where the arm record belongs is found first, by the
		// look for an installed activation socket (see stepAsideDaemon), as a
		// record that cannot be read.
		{"the arm record cannot be written", func(t *testing.T, _ *activationtest.Systemctl, _ string, cfg Config) {
			if err := os.MkdirAll(activation.RecordFile(cfg.Dir), 0o700); err != nil { // a directory where the file belongs
				t.Fatal(err)
			}
		}, 0, []string{"look for the activation socket", "not a regular file"}},
		{"the unit directory cannot be written", func(t *testing.T, _ *activationtest.Systemctl, unitDir string, _ Config) {
			if err := os.MkdirAll(filepath.Dir(unitDir), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(unitDir, nil, 0o600); err != nil { // a file where the directory belongs
				t.Fatal(err)
			}
		}, 0, []string{"write the units into " + "UNITDIR", "create the unit directory"}},
		{"XDG_RUNTIME_DIR is unset", func(t *testing.T, _ *activationtest.Systemctl, _ string, _ Config) {
			t.Setenv("XDG_RUNTIME_DIR", "")
		}, 0, []string{"write the units", "XDG_RUNTIME_DIR is not set"}},
		{"the reload fails", func(t *testing.T, s *activationtest.Systemctl, _ string, _ Config) {
			s.FailReload("Failed to connect to bus: No medium found")
		}, 1, []string{
			"reload the user service manager",
			"systemctl --user daemon-reload",
			"Failed to connect to bus: No medium found",
		}},
		{"the start fails", func(t *testing.T, s *activationtest.Systemctl, _ string, _ Config) {
			s.FailStart("Job failed. See journalctl --user -xe for details.")
		}, 3, []string{
			"start the activation socket",
			"systemctl --user start hostrunner-",
			"Job failed. See journalctl --user -xe for details.",
		}},
		{"the socket never appears", func(t *testing.T, s *activationtest.Systemctl, _ string, _ Config) {
			s.NeverListen()
		}, 3, []string{"the activation socket " + "SOCKET" + " did not appear within the ready timeout 500ms"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			cfg, systemctl, unitDir := perRequestConfig(t)
			cfg.ReadyTimeout = 500 * time.Millisecond
			c.setup(t, systemctl, unitDir, cfg)
			err := Up(context.Background(), cfg)
			if err == nil {
				t.Fatal("Up succeeded")
			}
			for _, w := range c.want {
				w = strings.ReplaceAll(strings.ReplaceAll(w, "UNITDIR", unitDir), "SOCKET", Socket(cfg.Dir))
				if !strings.Contains(err.Error(), w) {
					t.Errorf("Up: %v; want it to say %q", err, w)
				}
			}
			if got := len(systemctl.Calls()); got != c.calls {
				t.Errorf("systemctl called %d times (%q), want %d", got, systemctl.Calls(), c.calls)
			}
			assertNoDaemon(t, cfg)
		})
	}
}

func TestUpWithProcessPerRequestKeepsTheExitErrorOfAFailingSystemctlInspectable(t *testing.T) {
	cfg, systemctl, _ := perRequestConfig(t)
	systemctl.FailReload("Failed to connect to bus: No medium found")
	err := Up(context.Background(), cfg)
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) {
		t.Fatalf("Up: %v, want an error wrapping the *exec.ExitError of systemctl", err)
	}
}

// assertActivationSocketServes fails unless the activation socket of cfg,
// alone, serves its runtime directory: its units and arm record are there,
// its activator listens on the socket, and no daemon answers on the
// approval socket.
func assertActivationSocketServes(t *testing.T, cfg Config, systemctl *activationtest.Systemctl, unitDir string) {
	t.Helper()
	base, err := allow.Canonical(cfg.Dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, found, err := activation.Lookup(base, unitDir); err != nil || !found {
		t.Errorf("activation.Lookup: found %v, %v; want the units and the arm record", found, err)
	}
	if !systemctl.ActivatorRunning(activation.SocketUnit(base)) {
		t.Error("no activator runs for the activation socket")
	}
	if info, err := os.Lstat(Socket(cfg.Dir)); err != nil || info.Mode().Type() != os.ModeSocket {
		t.Errorf("socket %s: %v, %v; want a socket", Socket(cfg.Dir), info, err)
	}
	if listening(context.Background(), ApprovalSocket(cfg.Dir)) {
		t.Error("a daemon still answers on the approval socket")
	}
}

// With allowed rules, a daemon serving the runtime directory is armed with
// process: per-request, steps aside for it, and the activation socket
// replaces it, without a human.
func TestUpWithProcessPerRequestReplacesADaemonServingTheRuntimeDir(t *testing.T) {
	cfg, systemctl, unitDir := perRequestConfig(t)
	own := cfg
	own.Process = settings.ProcessOwn
	if err := Up(context.Background(), own); err != nil {
		t.Fatalf("Up with process own: %v", err)
	}
	pid := onlyPid(t, cfg.Dir)

	if err := Up(context.Background(), cfg); err != nil {
		t.Fatalf("Up: %v", err)
	}
	if got, _ := os.ReadFile(filepath.Join(cfg.Dir, "fake.armed")); string(got) != "armed\nstep aside\n" {
		t.Errorf("arms %q, want the arm of own, then the step aside for per-request", got)
	}
	waitGone(t, pid)
	assertActivationSocketServes(t, cfg, systemctl, unitDir)
}

// With rules not allowed, a daemon serving allowed rules keeps serving them,
// as with process own or shared: it is armed with what it serves, which
// holds no process, up says so and records the pending request, and no
// activation socket is installed.
func TestUpWithProcessPerRequestKeepsADaemonServingAllowedRulesForRulesNotAllowed(t *testing.T) {
	cfg, systemctl, unitDir := perRequestConfig(t)
	own := cfg
	own.Process = settings.ProcessOwn
	if err := Up(context.Background(), own); err != nil {
		t.Fatalf("Up with process own: %v", err)
	}
	pid := onlyPid(t, cfg.Dir)
	if err := os.WriteFile(cfg.RulesFile, []byte(gitStatusRules), 0o644); err != nil {
		t.Fatal(err)
	}
	var stderr strings.Builder
	cfg.Stderr = &stderr

	if err := Up(context.Background(), cfg); err != nil {
		t.Fatalf("Up of rules not allowed: %v", err)
	}
	if got, _ := os.ReadFile(filepath.Join(cfg.Dir, "fake.armed")); string(got) != "armed\narmed\n" {
		t.Errorf("arms %q, want the running daemon armed again", got)
	}
	wantSuffix := "; the daemon keeps serving the allowed rules (digest missing)\n"
	if !strings.HasSuffix(stderr.String(), wantSuffix) {
		t.Errorf("stderr %q, want it to end with %q", stderr.String(), wantSuffix)
	}
	if _, ok, err := pendingOf(t, cfg); err != nil || !ok {
		t.Errorf("Pending = %v, %v, want the request recorded", ok, err)
	}
	if calls := systemctl.Calls(); len(calls) != 0 {
		t.Errorf("systemctl calls %q, want none", calls)
	}
	if _, err := os.Lstat(unitDir); !os.IsNotExist(err) {
		t.Errorf("unit directory: %v, want none written", err)
	}
	if onlyPid(t, cfg.Dir) != pid || !alivePid(pid) {
		t.Error("the daemon did not keep running")
	}
}

// With allowed rules, up with process own stops the activation socket of
// the runtime directory as a drain and removes it before it starts the
// daemon: its units and the files beside the runtime directory are gone,
// the daemon serves, and the request process running meanwhile is not
// killed; up itself starts none.
func TestUpWithProcessOwnReplacesTheActivationSocketOfTheRuntimeDir(t *testing.T) {
	cfg, systemctl, unitDir := perRequestConfig(t)
	requests := startedRequests(t)
	if err := Up(context.Background(), cfg); err != nil {
		t.Fatalf("Up with process per-request: %v", err)
	}
	conn, err := transport.Unix{Path: Socket(cfg.Dir)}.Dial(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	request := waitRequests(t, requests, 1)[0]
	own := cfg
	own.Process = settings.ProcessOwn

	if err := Up(context.Background(), own); err != nil {
		t.Fatalf("Up with process own: %v; request log %s", err, systemctl.RequestLog())
	}
	if units, err := os.ReadDir(unitDir); err != nil || len(units) != 0 {
		t.Errorf("unit files %v, %v; want none", units, err)
	}
	for _, path := range []string{
		activation.EnvFile(cfg.Dir),
		activation.RecordFile(cfg.Dir),
		activation.RulesCopyFile(cfg.Dir),
	} {
		if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s: %v, want it removed", path, err)
		}
	}
	onlyPid(t, cfg.Dir)
	if !listening(context.Background(), ApprovalSocket(cfg.Dir)) {
		t.Error("no daemon answers on the approval socket")
	}
	if !alivePid(request) {
		t.Error("the running request process was killed")
	}
	if got := lines(t, requests); len(got) != 1 {
		t.Errorf("request processes %q, want only the one of the test", got)
	}
}

// With rules not allowed, up with process own leaves the activation socket
// of the runtime directory as it is and fails with a *NotAllowedError.
func TestUpWithProcessOwnOfRulesNotAllowedKeepsTheActivationSocketOfTheRuntimeDir(t *testing.T) {
	cfg, systemctl, unitDir := perRequestConfig(t)
	if err := Up(context.Background(), cfg); err != nil {
		t.Fatalf("Up with process per-request: %v", err)
	}
	callsBefore := systemctl.Calls()
	own := cfg
	own.Process = settings.ProcessOwn
	if err := os.WriteFile(own.RulesFile, []byte(gitStatusRules), 0o644); err != nil {
		t.Fatal(err)
	}

	err := Up(context.Background(), own)
	if _, ok := errors.AsType[*NotAllowedError](err); !ok {
		t.Fatalf("Up with process own: %v, want a *NotAllowedError", err)
	}
	if got := systemctl.Calls(); !reflect.DeepEqual(got, callsBefore) {
		t.Errorf("systemctl calls %q, want only those of the per-request up %q", got, callsBefore)
	}
	assertNoDaemon(t, cfg)
	assertActivationSocketServes(t, cfg, systemctl, unitDir)
	if _, err := os.Lstat(activation.EnvFile(cfg.Dir)); err != nil {
		t.Errorf("environment file: %v, want it kept", err)
	}
}

// up with process: per-request makes no connection to the socket of the
// activation socket an earlier up installed, which would start a request
// process.
func TestUpWithProcessPerRequestStartsNoRequestProcessOfTheActivationSocketOfTheRuntimeDir(t *testing.T) {
	cfg, systemctl, _ := perRequestConfig(t)
	requests := startedRequests(t)
	if err := Up(context.Background(), cfg); err != nil {
		t.Fatalf("first Up: %v", err)
	}

	if err := Up(context.Background(), cfg); err != nil {
		t.Fatalf("second Up: %v; request log %s", err, systemctl.RequestLog())
	}
	// A request process starts once the activator accepted the connection,
	// which may be after up returned.
	time.Sleep(500 * time.Millisecond)
	if got := lines(t, requests); len(got) != 0 {
		t.Errorf("request processes %q started, want none", got)
	}
}

// A daemon older than approval sockets listens on the socket and has no
// approval socket: with no activation socket installed, up with process:
// per-request fails as own and shared do, naming the socket to free, and
// installs no unit and calls no systemctl.
func TestUpWithProcessPerRequestFailsForADaemonWithoutAnApprovalSocket(t *testing.T) {
	cfg, systemctl, unitDir := perRequestConfig(t)
	if err := os.MkdirAll(cfg.Dir, 0o700); err != nil {
		t.Fatal(err)
	}
	listenClosing(t, Socket(cfg.Dir))

	err := Up(context.Background(), cfg)
	if err == nil || !strings.Contains(err.Error(), "does not take arms on its approval socket") ||
		!strings.Contains(err.Error(), "stop the process serving") {
		t.Fatalf("Up: %v, want the error of a daemon that does not take arms, naming the socket to free", err)
	}
	if units, err := os.ReadDir(unitDir); err != nil && !errors.Is(err, os.ErrNotExist) || len(units) != 0 {
		t.Errorf("unit files %v, %v; want none", units, err)
	}
	if calls := systemctl.Calls(); len(calls) != 0 {
		t.Errorf("systemctl calls %q, want none", calls)
	}
}

// ups that change process from shared to per-request and back, with the
// real hostrunner, leave exactly one of a daemon and an activation socket
// serving the runtime directory each time, without a human.
func TestUpsChangingProcessBetweenSharedAndPerRequestLeaveOneServing(t *testing.T) {
	cfg := sharedConfigs(t, mustHostrunner(t), sharedRules)[0]
	cfg.StopTimeout = settings.DefaultStopTimeout
	runtime := shortDir(t)
	t.Setenv("XDG_RUNTIME_DIR", runtime)
	systemctl, unitDir := activationtest.Install(t), filepath.Join(runtime, "systemd", "user")
	perRequest := cfg
	perRequest.Process = settings.ProcessPerRequest
	assertDaemonServes := func(t *testing.T) {
		t.Helper()
		if units, err := os.ReadDir(unitDir); err != nil && !errors.Is(err, os.ErrNotExist) || len(units) != 0 {
			t.Errorf("unit files %v, %v; want none", units, err)
		}
		if base, err := allow.Canonical(cfg.Dir); err != nil || systemctl.ActivatorRunning(activation.SocketUnit(base)) {
			t.Errorf("an activator still runs for the activation socket (%v)", err)
		}
		if !listening(context.Background(), ApprovalSocket(cfg.Dir)) {
			t.Error("no daemon answers on the approval socket")
		}
		if got, code := runIn(t, cfg, "pwd"); got != cfg.Workspace+"\n" || code != 0 {
			t.Errorf("pwd: got %q, exit %d; want %q, exit 0", got, code, cfg.Workspace+"\n")
		}
	}

	if err := Up(context.Background(), cfg); err != nil {
		t.Fatalf("Up with process shared: %v", err)
	}
	assertDaemonServes(t)
	shared := servingPid(t, cfg)
	if err := Up(context.Background(), perRequest); err != nil {
		t.Fatalf("Up with process per-request: %v", err)
	}
	waitGone(t, shared)
	assertActivationSocketServes(t, perRequest, systemctl, unitDir)
	if err := Up(context.Background(), cfg); err != nil {
		t.Fatalf("Up with process shared again: %v; request log %s", err, systemctl.RequestLog())
	}
	assertDaemonServes(t)
}

// fakeHub is a hub listenHub runs: stopped is closed once it got the stop,
// and arms counts the arms it answered.
type fakeHub struct {
	stopped <-chan struct{}
	arms    *atomic.Int32
}

// listenHub listens on the approval socket of dir as the hub of an
// approval session does: it answers an arm marked as a hub's
// (protocol.Armed.Hub), a hello with info as a hub that stops, marked as a
// hub's (protocol.DaemonInfo.Hub), and a stop with FrameStopping; it then
// accepts lingers more connections, closing each, before it stops
// listening, which removes the socket. A hub of this build closes its
// socket before it answers the stop (see daemon.Server.stop); the
// lingering lets a test show that a stop waits for the socket to close
// rather than trusting FrameStopping.
func listenHub(t *testing.T, dir string, info protocol.DaemonInfo, lingers int) fakeHub {
	t.Helper()
	l, err := net.Listen("unix", ApprovalSocket(dir))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	info.Version, info.Stops, info.Hub = protocol.ApprovalVersion, true, true
	stopped := make(chan struct{})
	hub := fakeHub{stopped: stopped, arms: new(atomic.Int32)}
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			f, err := protocol.ReadFrame(c)
			switch {
			case err != nil:
			case f.Type == protocol.FrameArm:
				hub.arms.Add(1)
				_ = protocol.WriteJSON(c, protocol.FrameArmed, protocol.Armed{Version: protocol.Version, Hub: true})
			case f.Type == protocol.FrameHello:
				_ = protocol.WriteJSON(c, protocol.FrameDaemonInfo, info)
				if f, err := protocol.ReadFrame(c); err == nil && f.Type == protocol.FrameStop {
					_ = protocol.WriteFrame(c, protocol.Frame{Type: protocol.FrameStopping})
					c.Close()
					close(stopped)
					for range lingers {
						if c, err := l.Accept(); err == nil {
							c.Close()
						}
					}
					l.Close()
					return
				}
			}
			c.Close()
		}
	}()
	return hub
}

// up with process shared over an activation socket while the hub of an
// approval session listens on its approval socket stops the hub, as a stop
// does, and starts the daemon, which then serves the runtime directory.
func TestUpWithProcessSharedOverAnActivationSocketStopsTheHubAndStartsTheDaemon(t *testing.T) {
	cfg := sharedConfigs(t, mustHostrunner(t), sharedRules)[0]
	cfg.StopTimeout = settings.DefaultStopTimeout
	runtime := shortDir(t)
	t.Setenv("XDG_RUNTIME_DIR", runtime)
	activationtest.Install(t)
	perRequest := cfg
	perRequest.Process = settings.ProcessPerRequest
	if err := Up(context.Background(), perRequest); err != nil {
		t.Fatalf("Up with process per-request: %v", err)
	}
	hub := listenHub(t, cfg.Dir, protocol.DaemonInfo{}, 0)

	if err := Up(context.Background(), cfg); err != nil {
		t.Fatalf("Up with process shared: %v", err)
	}

	select {
	case <-hub.stopped:
	default:
		t.Error("the hub was not stopped")
	}
	if got, code := runIn(t, cfg, "pwd"); got != cfg.Workspace+"\n" || code != 0 {
		t.Errorf("pwd: got %q, exit %d; want %q, exit 0, from the daemon", got, code, cfg.Workspace+"\n")
	}
}

// With rules not allowed, up does not take the hub of an approval session
// listening on the approval socket for a daemon serving allowed rules,
// though its hello says the allowed rules and settings of the workspace:
// marked as a hub's (protocol.DaemonInfo.Hub), it is no daemon, so up
// fails with a *NotAllowedError, as with nothing listening there, arms
// nothing and leaves the hub listening.
func TestUpOfRulesNotAllowedDoesNotTakeTheHubForADaemonServingAllowedRules(t *testing.T) {
	cfg, systemctl, _ := perRequestConfig(t)
	allowed, err := Prepare(cfg)
	if err != nil {
		t.Fatal(err)
	}
	hub := listenHub(t, cfg.Dir, protocol.DaemonInfo{
		Workspace: cfg.Workspace, ContainerWorkspace: cfg.ContainerWorkspace, RulesFile: cfg.RulesFile,
		RulesDigest: allowed.digest, Settings: cfg.Settings.AllowedSettings(),
	}, 0)
	if err := os.WriteFile(cfg.RulesFile, []byte(gitStatusRules), 0o644); err != nil {
		t.Fatal(err)
	}

	err = Up(context.Background(), cfg)
	if _, ok := errors.AsType[*NotAllowedError](err); !ok {
		t.Fatalf("Up of rules not allowed: %v, want a *NotAllowedError", err)
	}
	if n := hub.arms.Load(); n != 0 {
		t.Errorf("the hub was armed %d times, want none", n)
	}
	select {
	case <-hub.stopped:
		t.Error("the hub was stopped")
	default:
	}
	if !listening(context.Background(), ApprovalSocket(cfg.Dir)) {
		t.Error("the hub does not listen on the approval socket")
	}
	if calls := systemctl.Calls(); len(calls) != 0 {
		t.Errorf("systemctl calls %q, want none", calls)
	}
}

// stopHub waits for the hub it stopped to close its approval socket within
// cfg.StopTimeout, as a stop waits for a daemon, not cfg.ReadyTimeout,
// and does not take FrameStopping for the end: a hub that still accepts
// a connection after it answered the stop (a fake one: see listenHub),
// past a ready timeout of a nanosecond, and closes its socket well within
// the stop timeout, has stopped.
func TestStopHubWaitsTheStopTimeout(t *testing.T) {
	cfg, _, _ := perRequestConfig(t)
	cfg.ReadyTimeout = time.Nanosecond
	p, err := Prepare(cfg)
	if err != nil {
		t.Fatal(err)
	}
	hub := listenHub(t, cfg.Dir, protocol.DaemonInfo{}, 1)

	if err := p.stopHub(context.Background()); err != nil {
		t.Fatalf("stopHub: %v", err)
	}
	select {
	case <-hub.stopped:
	default:
		t.Error("the hub was not stopped")
	}
	if listening(context.Background(), ApprovalSocket(cfg.Dir)) {
		t.Error("something still listens on the approval socket")
	}
}

// up with process: per-request keeps the rules it armed with twice, both
// beside the runtime directory: in the arm record, for request processes
// that do not reread the rules file, and as the copy of the last allowed
// rules, which request processes serve when the rules file holds content
// not allowed.
func TestUpWithProcessPerRequestKeepsTheRulesItArmedWith(t *testing.T) {
	cfg, _, _ := perRequestConfig(t)
	content := "rules:\n  - command: date\n    args: none\n"
	if err := os.WriteFile(cfg.RulesFile, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	allowCurrent(t, cfg)
	if err := Up(context.Background(), cfg); err != nil {
		t.Fatalf("Up: %v", err)
	}
	record, err := activation.ReadRecord(activation.RecordFile(cfg.Dir))
	if err != nil {
		t.Fatal(err)
	}
	if string(record.Rules) != content {
		t.Errorf("the rules of the arm record %q, want %q", record.Rules, content)
	}
	copied, err := os.ReadFile(activation.RulesCopyFile(cfg.Dir))
	if err != nil {
		t.Fatal(err)
	}
	if string(copied) != content {
		t.Errorf("the copy of the allowed rules %q, want %q", copied, content)
	}
}

// grantStanding gives the runtime directory base one standing approval, as
// the hub of an approval session or a request process does, which leaves the
// standing approvals file and its lock file beside it.
func grantStanding(t *testing.T, base string) {
	t.Helper()
	lockFile, standingFile := activation.StandingLockFile(base), activation.StandingFile(base)
	err := activation.UpdateStanding(lockFile, standingFile, func(s *activation.Standing) error {
		s.Last++
		s.Approvals = append(s.Approvals, protocol.HeldApproval{
			Standing: protocol.Standing{N: s.Last, Argv: []string{"touch", "a"}, Cwd: "/workspaces/new"},
		})
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

// assertStandingFiles fails unless the standing approvals file and its lock
// file of the runtime directory base are both there (present) or both gone.
func assertStandingFiles(t *testing.T, base string, present bool) {
	t.Helper()
	for _, path := range []string{activation.StandingFile(base), activation.StandingLockFile(base)} {
		if _, err := os.Lstat(path); present != (err == nil) {
			t.Errorf("%s: %v; want it present: %t", path, err, present)
		}
	}
}

// An activation socket stopped outside hostrunner (a `systemctl --user stop`
// of its unit, no stop of hostrunner, which removes the files) leaves its
// standing approvals behind. They end with the activation socket (ADR 0014),
// so the next up, which starts it again, does not bring them back.
func TestUpWithProcessPerRequestClearsTheStandingApprovalsOfAnActivationSocketStoppedOutsideHostrunner(t *testing.T) {
	cfg, _, _ := perRequestConfig(t)
	if err := Up(context.Background(), cfg); err != nil {
		t.Fatalf("Up: %v", err)
	}
	base, err := allow.Canonical(cfg.Dir)
	if err != nil {
		t.Fatal(err)
	}
	grantStanding(t, base)
	if out, err := exec.Command("systemctl", "--user", "stop", activation.SocketUnit(base)).CombinedOutput(); err != nil {
		t.Fatalf("stop the activation socket outside hostrunner: %v: %s", err, out)
	}

	if err := Up(context.Background(), cfg); err != nil {
		t.Fatalf("Up again: %v", err)
	}

	assertStandingFiles(t, base, false)
}

// A second up over an activation socket that still runs does not end it, so
// its standing approvals are kept.
func TestUpWithProcessPerRequestKeepsTheStandingApprovalsOfARunningActivationSocket(t *testing.T) {
	cfg, _, _ := perRequestConfig(t)
	if err := Up(context.Background(), cfg); err != nil {
		t.Fatalf("Up: %v", err)
	}
	base, err := allow.Canonical(cfg.Dir)
	if err != nil {
		t.Fatal(err)
	}
	grantStanding(t, base)

	if err := Up(context.Background(), cfg); err != nil {
		t.Fatalf("Up again: %v", err)
	}

	assertStandingFiles(t, base, true)
}

// KillRequestProcesses stops the request processes a busy activation socket
// runs, whatever they are, and leaves none.
func TestKillRequestProcessesStopsTheRunningRequestProcesses(t *testing.T) {
	cfg, systemctl, unitDir := perRequestConfig(t)
	requests := startedRequests(t)
	if err := Up(context.Background(), cfg); err != nil {
		t.Fatalf("Up: %v", err)
	}
	for range 2 {
		c, err := transport.Unix{Path: Socket(cfg.Dir)}.Dial(context.Background())
		if err != nil {
			t.Fatalf("connect to the activation socket: %v", err)
		}
		t.Cleanup(func() { c.Close() })
	}
	waitRequests(t, requests, 2)
	base, err := allow.Canonical(cfg.Dir)
	if err != nil {
		t.Fatal(err)
	}
	if got := systemctl.Instances(activation.SocketUnit(base)); len(got) != 2 {
		t.Fatalf("request processes %q before the kill, want 2", got)
	}
	a, err := NewActivationSocket(cfg.Dir, unitDir)
	if err != nil {
		t.Fatal(err)
	}

	if err := a.KillRequestProcesses(context.Background(), settings.DefaultStopTimeout); err != nil {
		t.Fatalf("KillRequestProcesses: %v", err)
	}

	if got := systemctl.Instances(activation.SocketUnit(base)); len(got) != 0 {
		t.Errorf("request processes %q after the kill, want none", got)
	}
}

// With no request process running, there is nothing to stop: no `stop` call.
func TestKillRequestProcessesWithNoneRunningMakesNoStopCall(t *testing.T) {
	cfg, systemctl, unitDir := perRequestConfig(t)
	if err := Up(context.Background(), cfg); err != nil {
		t.Fatalf("Up: %v", err)
	}
	a, err := NewActivationSocket(cfg.Dir, unitDir)
	if err != nil {
		t.Fatal(err)
	}

	if err := a.KillRequestProcesses(context.Background(), settings.DefaultStopTimeout); err != nil {
		t.Fatalf("KillRequestProcesses: %v", err)
	}

	for _, call := range systemctl.Calls() {
		if slices.Contains(call, "stop") {
			t.Errorf("systemctl call %q, want no stop call", call)
		}
	}
}
