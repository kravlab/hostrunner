package launch

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kravlab/hostrunner/internal/activation"
	"github.com/kravlab/hostrunner/internal/activation/activationtest"
	"github.com/kravlab/hostrunner/internal/settings"
)

// perRequestConfig is fakeConfig with process: per-request, the fake
// systemctl first on PATH and XDG_RUNTIME_DIR a directory of its own, whose
// systemd/user is the unit directory, returned too.
func perRequestConfig(t *testing.T) (Config, *activationtest.Systemctl, string) {
	t.Helper()
	cfg := fakeConfig(t, "serve")
	cfg.Process = settings.ProcessPerRequest
	runtime := shortDir(t)
	t.Setenv("XDG_RUNTIME_DIR", runtime)
	return cfg, activationtest.Install(t), filepath.Join(runtime, "systemd", "user")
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
	want := [][]string{{"--user", "daemon-reload"}, {"--user", "start", names[0]}}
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
	if want := serveArgs(cfg, Socket(cfg.Dir))[1:]; !slices.Equal(record.ServeArgs, want) ||
		!slices.Contains(record.ServeArgs, "--watch") || record.ServeArgs[0] != "--socket" || record.ServeArgs[1] != filepath.Join(cfg.Dir, "hostrunner.sock") {
		t.Errorf("serve_args %q, want the arguments of serve %q", record.ServeArgs, want)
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
	if err == nil || !strings.Contains(err.Error(), "start the activation socket") || !strings.Contains(err.Error(), "within the ready timeout 1s") {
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
			if err := os.MkdirAll(filepath.Join(cfg.Dir, ClientName), 0o700); err != nil { // a directory where the client belongs
				t.Fatal(err)
			}
		}, 0, []string{"install client"}},
		{"the environment file cannot be written", func(t *testing.T, _ *activationtest.Systemctl, _ string, cfg Config) {
			if err := os.MkdirAll(activation.EnvFile(cfg.Dir), 0o700); err != nil { // a directory where the file belongs
				t.Fatal(err)
			}
		}, 0, []string{"write the environment file"}},
		{"the arm record cannot be written", func(t *testing.T, _ *activationtest.Systemctl, _ string, cfg Config) {
			if err := os.MkdirAll(activation.RecordFile(cfg.Dir), 0o700); err != nil { // a directory where the file belongs
				t.Fatal(err)
			}
		}, 0, []string{"write the arm record"}},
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
		}, 1, []string{"reload the user service manager", "systemctl --user daemon-reload", "Failed to connect to bus: No medium found"}},
		{"the start fails", func(t *testing.T, s *activationtest.Systemctl, _ string, _ Config) {
			s.FailStart("Job failed. See journalctl --user -xe for details.")
		}, 2, []string{"start the activation socket", "systemctl --user start hostrunner-", "Job failed. See journalctl --user -xe for details."}},
		{"the socket never appears", func(t *testing.T, s *activationtest.Systemctl, _ string, _ Config) {
			s.NeverListen()
		}, 2, []string{"the activation socket " + "SOCKET" + " did not appear within the ready timeout 500ms"}},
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

func TestUpWithProcessPerRequestFailsWhileADaemonServesTheRuntimeDir(t *testing.T) {
	cfg, systemctl, unitDir := perRequestConfig(t)
	own := cfg
	own.Process = settings.ProcessOwn
	if err := Up(context.Background(), own); err != nil {
		t.Fatalf("Up with process own: %v", err)
	}
	pid := onlyPid(t, cfg.Dir)

	err := Up(context.Background(), cfg)
	want := "a daemon serves the runtime directory " + cfg.Dir + ": stop it first (hostrunner stop --dir " + cfg.Dir + ")"
	if err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("Up: %v, want it to say %q", err, want)
	}
	if _, err := os.Lstat(unitDir); !os.IsNotExist(err) {
		t.Errorf("unit directory: %v, want none written", err)
	}
	for _, path := range []string{cfg.Dir + ".env", cfg.Dir + ".arm.json"} {
		if _, err := os.Lstat(path); !os.IsNotExist(err) {
			t.Errorf("%s: %v, want none written", path, err)
		}
	}
	if calls := systemctl.Calls(); len(calls) != 0 {
		t.Errorf("systemctl calls %q, want none", calls)
	}
	if onlyPid(t, cfg.Dir) != pid || !alivePid(pid) {
		t.Error("the daemon did not keep running")
	}
}

// The refusal does not depend on the allow: with rules not allowed, a daemon
// serving allowed rules is neither armed (and so kept) nor does the up
// succeed; it fails as with allowed rules.
func TestUpWithProcessPerRequestFailsWhileADaemonServesTheRuntimeDirAlsoForRulesNotAllowed(t *testing.T) {
	cfg, systemctl, unitDir := perRequestConfig(t)
	own := cfg
	own.Process = settings.ProcessOwn
	if err := Up(context.Background(), own); err != nil {
		t.Fatalf("Up with process own: %v", err)
	}
	pid := onlyPid(t, cfg.Dir)
	armsBefore := lines(t, filepath.Join(cfg.Dir, "fake.armed"))
	if err := os.WriteFile(cfg.RulesFile, []byte(gitStatusRules), 0o644); err != nil {
		t.Fatal(err)
	}

	err := Up(context.Background(), cfg)
	want := "a daemon serves the runtime directory " + cfg.Dir + ": stop it first (hostrunner stop --dir " + cfg.Dir + ")"
	if err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("Up: %v, want it to say %q", err, want)
	}
	if got := lines(t, filepath.Join(cfg.Dir, "fake.armed")); !slices.Equal(got, armsBefore) {
		t.Errorf("arms %q, want %q: the daemon must not be armed", got, armsBefore)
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
