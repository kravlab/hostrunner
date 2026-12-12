package launch

import (
	"context"
	"encoding/json"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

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
		t.Errorf("socket unit:\n%s\nwant:\n%s", socketUnit, wantSocket)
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
		setup func(t *testing.T, s *activationtest.Systemctl, unitDir string)
		calls int      // how many systemctl calls up made
		want  []string // what the error says
	}{
		{"the unit directory cannot be written", func(t *testing.T, _ *activationtest.Systemctl, unitDir string) {
			if err := os.MkdirAll(filepath.Dir(unitDir), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(unitDir, nil, 0o600); err != nil { // a file where the directory belongs
				t.Fatal(err)
			}
		}, 0, []string{"write the units into " + "UNITDIR", "create the unit directory"}},
		{"XDG_RUNTIME_DIR is unset", func(t *testing.T, _ *activationtest.Systemctl, _ string) {
			t.Setenv("XDG_RUNTIME_DIR", "")
		}, 0, []string{"write the units", "XDG_RUNTIME_DIR is not set"}},
		{"the reload fails", func(t *testing.T, s *activationtest.Systemctl, _ string) {
			s.FailReload("Failed to connect to bus: No medium found")
		}, 1, []string{"reload the user service manager", "systemctl --user daemon-reload", "Failed to connect to bus: No medium found"}},
		{"the start fails", func(t *testing.T, s *activationtest.Systemctl, _ string) {
			s.FailStart("Job failed. See journalctl --user -xe for details.")
		}, 2, []string{"start the activation socket", "systemctl --user start hostrunner-", "Job failed. See journalctl --user -xe for details."}},
		{"the socket never appears", func(t *testing.T, s *activationtest.Systemctl, _ string) {
			s.NeverListen()
		}, 2, []string{"the activation socket " + "SOCKET" + " did not appear within the ready timeout 500ms"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			cfg, systemctl, unitDir := perRequestConfig(t)
			cfg.ReadyTimeout = 500 * time.Millisecond
			c.setup(t, systemctl, unitDir)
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
