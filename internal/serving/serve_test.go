package serving

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"maps"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/kravlab/hostrunner/internal/allow"
	"github.com/kravlab/hostrunner/internal/allow/allowtest"
	"github.com/kravlab/hostrunner/internal/atomicfile"
	"github.com/kravlab/hostrunner/internal/client"
	"github.com/kravlab/hostrunner/internal/daemon"
	"github.com/kravlab/hostrunner/internal/launch"
	"github.com/kravlab/hostrunner/internal/protocol"
	"github.com/kravlab/hostrunner/internal/rules"
	"github.com/kravlab/hostrunner/internal/selector"
	"github.com/kravlab/hostrunner/internal/serving/servingtest"
	"github.com/kravlab/hostrunner/internal/settings"
	"github.com/kravlab/hostrunner/internal/transport"
	"github.com/kravlab/hostrunner/internal/watch"
	"github.com/kravlab/hostrunner/internal/watch/watchtest"
)

// The watcher of a serve --watch is configured with the workspace and the
// settings that tune it, among them the age at which the check of a
// request inspects a stopped armed container again.
func TestWatcherConfigTakesTheWatchSettingsOfTheServeConfig(t *testing.T) {
	cfg := Config{Settings: settings.Settings{
		StartupTimeout: time.Hour, Grace: time.Minute, PollInterval: 2 * time.Second,
		StoppedInspectionMaxAge: 7 * time.Second,
	}}
	cfg.Workspace = "/w"
	got, err := watcherConfig(cfg)
	if err != nil {
		t.Fatal(err)
	}
	for _, tt := range []struct {
		name      string
		got, want any
	}{
		{"Workspace", got.Workspace, "/w"},
		{"Selector's filter", got.Selector.Filter(), selector.LabelFilter{Name: selector.LocalFolderLabel, Value: "/w"}},
		{"PollInterval", got.PollInterval, 2 * time.Second},
		{"StoppedInspectionMaxAge", got.StoppedInspectionMaxAge, 7 * time.Second},
		{"QueryTimeout", got.QueryTimeout, queryTimeout},
		{"StartupTimeout", got.StartupTimeout, time.Hour},
		{"Grace", got.Grace, time.Minute},
	} {
		if tt.got != tt.want {
			t.Errorf("%s: got %v, want %v", tt.name, tt.got, tt.want)
		}
	}
}

// The watcher's container selector is the one the serve config's
// settings give: id labels in place of the workspace's local folder
// label, and a config file that leaves out the containers of the
// workspace's other configs.
func TestWatcherConfigTakesTheContainerSelectorOfTheServeConfig(t *testing.T) {
	cfg := Config{Settings: settings.Settings{IDLabels: []string{"app=agent"}}}
	cfg.Workspace = "/w"
	got, err := watcherConfig(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if f, want := got.Selector.Filter(), (selector.LabelFilter{Name: "app", Value: "agent"}); f != want {
		t.Errorf("with an id label: filter %+v, want %+v", f, want)
	}

	cfg = Config{Settings: settings.Settings{ConfigFile: "/w/.devcontainer/a/devcontainer.json"}}
	cfg.Workspace = "/w"
	if got, err = watcherConfig(cfg); err != nil {
		t.Fatal(err)
	}
	own := map[string]string{
		"devcontainer.local_folder": "/w",
		"devcontainer.config_file":  "/w/.devcontainer/a/devcontainer.json",
	}
	other := map[string]string{
		"devcontainer.local_folder": "/w",
		"devcontainer.config_file":  "/w/.devcontainer/b/devcontainer.json",
	}
	if !got.Selector.Picks(own) {
		t.Error("with a config file: the container of that config is not picked")
	}
	if got.Selector.Picks(other) {
		t.Error("with a config file: the container of another config is picked")
	}
}

// watchConfig is a `serve --watch` over a temporary workspace with short
// timings.
func watchConfig(t *testing.T) Config {
	t.Helper()
	base, err := os.MkdirTemp("", "hrs")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(base) })
	return Config{
		socket:         filepath.Join(base, "h.sock"),
		runsIn:         settings.ProcessOwn,
		environment:    daemon.ProcessEnvironment(),
		WorkspaceFlags: WorkspaceFlags{Workspace: base, ContainerWorkspace: "/workspaces/app"},
		watch:          true,
		Settings: settings.Settings{
			StartupTimeout: 400 * time.Millisecond,
			Grace:          100 * time.Millisecond,
			Reread:         true,
			PollInterval:   5 * time.Millisecond,
			AskTimeout:     10 * time.Minute,
			RequestTimeout: 10 * time.Second,
			MountCheck:     true,
		},
	}
}

// startServe runs serve in the background and returns its result channel
// once its socket and its approval socket accept connections. A serve
// still running when the test ends is stopped then.
func startServe(t *testing.T, cfg Config, runtimes ...*watchtest.Runtime) <-chan error {
	t.Helper()
	return startLoggingServe(t, cfg, slog.New(slog.DiscardHandler), runtimes...)
}

// startLoggingServe is startServe for a serve that logs to log.
func startLoggingServe(t *testing.T, cfg Config, log *slog.Logger, runtimes ...*watchtest.Runtime) <-chan error {
	t.Helper()
	rts := make([]watch.Runtime, len(runtimes))
	for i, rt := range runtimes {
		rts[i] = rt
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	exited := make(chan struct{})
	go func() {
		done <- Serve(ctx, cfg, log, rts)
		close(exited)
	}()
	t.Cleanup(func() {
		cancel()
		<-exited
	})
	waitListening(t, cfg.socket)
	waitListening(t, launch.ApprovalSocket(filepath.Dir(cfg.socket)))
	return done
}

// waitListening waits until the Unix socket at path accepts connections.
func waitListening(t *testing.T, path string) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		if c, err := net.Dial("unix", path); err == nil {
			c.Close()
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("nothing listens on %s", path)
		}
	}
}

// expectServeExit waits for serve to return nil and checks the socket is gone.
func expectServeExit(t *testing.T, done <-chan error, socket string) {
	t.Helper()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("serve: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("serve --watch did not exit")
	}
	if _, err := os.Stat(socket); !os.IsNotExist(err) {
		t.Fatalf("socket left behind: %v", err)
	}
}

func TestServeWatchExitsWhenContainerStops(t *testing.T) {
	cfg := watchConfig(t)
	rt := &watchtest.Runtime{}
	done := startServe(t, cfg, rt)
	rt.Start("c")
	time.Sleep(50 * time.Millisecond)
	rt.Stop("c")
	expectServeExit(t, done, cfg.socket)
}

func TestServeWatchExitsWhenContainerNeverStarts(t *testing.T) {
	cfg := watchConfig(t)
	expectServeExit(t, startServe(t, cfg, &watchtest.Runtime{}), cfg.socket)
}

func TestServeWatchWaitsAgainWhenArmed(t *testing.T) {
	cfg := watchConfig(t)
	rt := &watchtest.Runtime{}
	rt.Start("c")
	done := startServe(t, cfg, rt)
	time.Sleep(50 * time.Millisecond)

	rt.Stop("c") // rebuild: old container removed, image building
	if stepAside := armServe(t, cfg, rulesDigest(t, cfg)); stepAside {
		t.Fatal("serve stepped aside although the rules did not change")
	}

	select {
	case err := <-done:
		t.Fatalf("serve exited (%v) within the grace period after being armed", err)
	case <-time.After(3 * cfg.Grace):
	}
	rt.Start("c") // the rebuilt container starts
	time.Sleep(cfg.StartupTimeout)
	select {
	case err := <-done:
		t.Fatalf("serve exited (%v) while the rebuilt container runs", err)
	default:
	}
	rt.Stop("c")
	expectServeExit(t, done, cfg.socket)
}

func TestServeRefusesInvalidConfig(t *testing.T) {
	cfg := watchConfig(t)
	cfg.watch = false
	cfg.RulesFile = filepath.Join(cfg.Workspace, "hostrun.yaml")
	if err := os.WriteFile(cfg.RulesFile, []byte("rules:\n  - command: git\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	err := Serve(context.Background(), cfg, slog.New(slog.DiscardHandler), nil)
	if err == nil || !strings.Contains(err.Error(), cfg.RulesFile) {
		t.Fatalf("got %v, want an error naming the config", err)
	}
	if _, err := os.Stat(cfg.socket); !os.IsNotExist(err) {
		t.Fatal("serve listened despite an invalid config")
	}
}

func TestServeEnforcesConfig(t *testing.T) {
	cfg := watchConfig(t)
	cfg.watch = false
	cfg.RulesFile = filepath.Join(cfg.Workspace, "hostrun.yaml")
	if err := os.WriteFile(cfg.RulesFile, []byte("rules:\n  - command: true\n    args: none\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	startServe(t, cfg)
	tr := transport.Unix{Path: cfg.socket}
	run := func(argv ...string) int {
		return client.Run(
			context.Background(),
			tr,
			argv,
			cfg.ContainerWorkspace,
			strings.NewReader(""),
			io.Discard,
			io.Discard,
		)
	}
	if code := run("true"); code != 0 {
		t.Errorf("allowed command exited %d", code)
	}
	if code := run("false"); code != protocol.ExitRejected {
		t.Errorf("unlisted command exited %d, want %d", code, protocol.ExitRejected)
	}
}

// rulesDigest is the digest of the rules serve loaded for cfg.
func rulesDigest(t *testing.T, cfg Config) string {
	t.Helper()
	p, err := rules.Load(cfg.RulesFile)
	if err != nil {
		t.Fatal(err)
	}
	return p.Digest()
}

// armServe arms the daemon as `hostrunner up` would, on its approval
// socket, and returns whether it stepped aside.
func armServe(t *testing.T, cfg Config, digest string) bool {
	t.Helper()
	return armServeWith(t, cfg, digest, nil)
}

// armServeWith is armServe for an arm that carries the given daemon
// settings.
func armServeWith(t *testing.T, cfg Config, digest string, carried map[string]string) bool {
	t.Helper()
	c, err := transport.Unix{Path: launch.ApprovalSocket(filepath.Dir(cfg.socket))}.Dial(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if err := protocol.WriteJSON(
		c,
		protocol.FrameArm,
		protocol.Arm{Version: protocol.Version, ConfigDigest: digest, Settings: carried},
	); err != nil {
		t.Fatal(err)
	}
	f, err := protocol.ReadFrame(c)
	var reply protocol.Armed
	if err != nil || f.Type != protocol.FrameArmed || protocol.DecodeJSON(f, &reply) != nil {
		t.Fatalf("arm: frame %v, err %v", f.Type, err)
	}
	return reply.Restart
}

func TestArmHandlerStepsAsideOnceTheWatchEnded(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		discard := slog.New(slog.DiscardHandler)
		w := watch.New([]watch.Runtime{&watchtest.Runtime{}}, watch.Config{
			PollInterval: time.Second, QueryTimeout: time.Second, StartupTimeout: time.Hour, Grace: time.Second,
		}, discard)
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() { done <- w.Run(ctx) }()
		synctest.Wait() // the watch runs, waiting for its next poll

		onArm := armHandler("rules.yaml", true, noSettings, w, discard)
		if onArm(protocol.Arm{ConfigDigest: "digest"}, "digest") {
			t.Fatal("stepped aside while the watch runs")
		}
		cancel()
		if err := <-done; !errors.Is(err, context.Canceled) {
			t.Fatalf("watch ended with %v, want context.Canceled", err)
		}
		if !onArm(protocol.Arm{ConfigDigest: "digest"}, "digest") {
			t.Fatal("did not step aside after the watch ended")
		}
	})
}

// An arm from an up whose --no-reread differs from the daemon's makes it
// step aside, so the new setting takes effect.
func TestArmHandlerStepsAsideWhenRereadingDiffers(t *testing.T) {
	for _, noReread := range []bool{false, true} {
		onArm := armHandler("rules.yaml", !noReread, noSettings, nil, slog.New(slog.DiscardHandler))
		if !onArm(protocol.Arm{ConfigDigest: "digest", NoReread: !noReread}, "digest") {
			t.Errorf("daemon noReread=%v kept running for an arm with the other setting", noReread)
		}
		if onArm(protocol.Arm{ConfigDigest: "digest", NoReread: noReread}, "digest") {
			t.Errorf("daemon noReread=%v stepped aside for an arm with its own setting", noReread)
		}
	}
}

// serve rereads its rules file by itself unless --no-reread, and its
// hello says so.
func TestServeSaysWhetherItRereads(t *testing.T) {
	for _, noReread := range []bool{false, true} {
		cfg := watchConfig(t)
		cfg.Reread = !noReread
		startServe(t, cfg, &watchtest.Runtime{})
		c, err := transport.Unix{Path: launch.ApprovalSocket(filepath.Dir(cfg.socket))}.Dial(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		if err := protocol.WriteJSON(c, protocol.FrameHello, protocol.Hello{Version: protocol.ApprovalVersion}); err != nil {
			t.Fatal(err)
		}
		f, err := protocol.ReadFrame(c)
		var info protocol.DaemonInfo
		if err != nil || f.Type != protocol.FrameDaemonInfo || protocol.DecodeJSON(f, &info) != nil {
			t.Fatalf("hello: frame %v, err %v", f.Type, err)
		}
		if info.Rereads == noReread || info.NoReread != noReread {
			t.Errorf("--no-reread %v: got Rereads=%v NoReread=%v", noReread, info.Rereads, info.NoReread)
		}
	}
}

// noSettings are the daemon settings of an armHandler whose tests carry
// none in their arms.
var noSettings map[string]string

// with is m with key set to value, m unchanged.
func with(m map[string]string, key, value string) map[string]string {
	out := maps.Clone(m)
	out[key] = value
	return out
}

// An arm carrying daemon settings other than the daemon's makes it step
// aside, so a settings edit applies on the next container start; the
// daemon compares only the settings the arm carries (but the container
// selector's, see TestArmHandlerStepsAsideWhenTheContainerSelectorChanges),
// and an arm with none, from an up that predates them, compares nothing.
func TestArmHandlerStepsAsideWhenSettingsDiffer(t *testing.T) {
	own := map[string]string{"rules_file": "/w/rules.yaml", "grace": "15s", "reread": "true"}
	onArm := armHandler("rules.yaml", true, own, nil, slog.New(slog.DiscardHandler))
	for _, tt := range []struct {
		name      string
		carried   map[string]string
		stepAside bool
	}{
		{"same settings", own, false},
		{"a subset of the same", map[string]string{"rules_file": "/w/rules.yaml"}, false},
		{"none", nil, false},
		{"another duration", with(own, "grace", "1m0s"), true},
		{"another path", with(own, "rules_file", "/w/other.yaml"), true},
		{"another bool", with(own, "reread", "false"), true},
		{"an unknown key", with(own, "new_key", "x"), true},
		{"an empty unknown key", with(own, "new_key", ""), true},
	} {
		if got := onArm(protocol.Arm{ConfigDigest: "digest", Settings: tt.carried}, "digest"); got != tt.stepAside {
			t.Errorf("%s: stepped aside %v, want %v", tt.name, got, tt.stepAside)
		}
	}
}

// A change of the container selector makes the daemon step aside, also
// when the arm drops it: an arm carrying settings but no selector key is
// an arm without that key, not one from an older up, though a subset of
// the other keys still compares nothing more. The same id labels in
// another order are the same selector, and an arm from an up that
// predates the settings compares nothing. The log names the side that
// lacks a key as (none).
func TestArmHandlerStepsAsideWhenTheContainerSelectorChanges(t *testing.T) {
	plain := settings.Settings{RulesFile: "/w/rules.yaml", Grace: 15 * time.Second, Reread: true}
	selected := plain
	selected.IDLabels = []string{"app=agent", "role=dev"}
	selected.ConfigFile = "/w/.devcontainer/a/devcontainer.json"
	reordered := selected
	reordered.IDLabels = []string{"role=dev", "app=agent"}
	other := selected
	other.IDLabels = []string{"app=other"}
	for _, tt := range []struct {
		name      string
		own       settings.Settings
		carried   map[string]string
		stepAside bool
		logged    []string
	}{
		{name: "the same selector", own: selected, carried: selected.ArmSettings()},
		{name: "the id labels in another order", own: selected, carried: reordered.ArmSettings()},
		{name: "an arm from an older up", own: selected, carried: nil},
		{name: "another selector", own: selected, carried: other.ArmSettings(), stepAside: true,
			logged: []string{`id_label="[\"app=agent\",\"role=dev\"] → [\"app=other\"]"`}},
		{name: "an arm without a selector", own: selected, carried: plain.ArmSettings(), stepAside: true,
			logged: []string{
				`config_file="/w/.devcontainer/a/devcontainer.json → (none)"`,
				`id_label="[\"app=agent\",\"role=dev\"] → (none)"`,
			}},
		{name: "a daemon without a selector", own: plain, carried: selected.ArmSettings(), stepAside: true,
			logged: []string{
				`config_file="(none) → /w/.devcontainer/a/devcontainer.json"`,
				`id_label="(none) → [\"app=agent\",\"role=dev\"]"`,
			}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var logged bytes.Buffer
			onArm := armHandler("rules.yaml", true, tt.own.ArmSettings(), nil, slog.New(slog.NewTextHandler(&logged, nil)))
			if got := onArm(protocol.Arm{ConfigDigest: "digest", Settings: tt.carried}, "digest"); got != tt.stepAside {
				t.Errorf("stepped aside %v, want %v", got, tt.stepAside)
			}
			for _, want := range tt.logged {
				if !strings.Contains(logged.String(), want) {
					t.Errorf("logged %q, want %s", logged.String(), want)
				}
			}
		})
	}
}

// An arm carrying settings has the daemon compare its rereading with
// them, so a change of it is logged as the other settings' are; only an
// arm from an up that predates them is compared by its no_reread.
func TestArmHandlerComparesRereadingAmongTheSettings(t *testing.T) {
	var logged bytes.Buffer
	onArm := armHandler(
		"rules.yaml",
		true,
		map[string]string{"reread": "true"},
		nil,
		slog.New(slog.NewTextHandler(&logged, nil)),
	)
	if !onArm(
		protocol.Arm{ConfigDigest: "digest", NoReread: true, Settings: map[string]string{"reread": "false"}},
		"digest",
	) {
		t.Fatal("kept running for an arm that does not reread")
	}
	if got := logged.String(); !strings.Contains(got, "stepping aside: the settings changed") ||
		!strings.Contains(got, `reread="true → false"`) {
		t.Fatalf("logged %q, want the change of reread among the settings", got)
	}
}

// An arm whose mount check differs from the daemon's makes it step aside,
// so turning the check off or on on the host applies on the next `up`.
func TestArmHandlerStepsAsideWhenTheMountCheckDiffers(t *testing.T) {
	var logged bytes.Buffer
	own := map[string]string{"reread": "true", "mount_check": "true"}
	onArm := armHandler("rules.yaml", true, own, nil, slog.New(slog.NewTextHandler(&logged, nil)))
	if onArm(protocol.Arm{ConfigDigest: "digest", Settings: own}, "digest") {
		t.Fatal("stepped aside for an arm with the daemon's mount check")
	}
	if !onArm(protocol.Arm{ConfigDigest: "digest", Settings: with(own, "mount_check", "false")}, "digest") {
		t.Fatal("kept running for an arm with the mount check off")
	}
	if got := logged.String(); !strings.Contains(got, `mount_check="true → false"`) {
		t.Fatalf("logged %q, want the change of mount_check", got)
	}
}

func TestArmHandlerStepsAsideWhenRulesChanged(t *testing.T) {
	onArm := armHandler("rules.yaml", true, noSettings, nil, slog.New(slog.DiscardHandler))
	if !onArm(protocol.Arm{ConfigDigest: "other"}, "digest") {
		t.Fatal("kept running with other rules")
	}
	if onArm(protocol.Arm{ConfigDigest: "digest"}, "digest") {
		t.Fatal("stepped aside with the same rules and no watch")
	}
}

func TestServeStepsAsideWhenRulesChanged(t *testing.T) {
	cfg := watchConfig(t)
	rt := &watchtest.Runtime{}
	rt.Start("c")
	done := startServe(t, cfg, rt)
	if stepAside := armServe(t, cfg, "some other digest"); !stepAside {
		t.Fatal("serve kept running with stale rules")
	}
	expectServeExit(t, done, cfg.socket)
}

// serve keeps running for an arm carrying its own settings and steps
// aside for one carrying another duration, path or bool.
func TestServeStepsAsideWhenSettingsDiffer(t *testing.T) {
	for _, tt := range []struct {
		name   string
		change func(*settings.Settings)
	}{
		{"another duration", func(s *settings.Settings) { s.Grace += time.Second }},
		{"another path", func(s *settings.Settings) { s.RulesFile += ".other" }},
		{"another bool", func(s *settings.Settings) { s.Reread = !s.Reread }},
	} {
		cfg := watchConfig(t)
		rt := &watchtest.Runtime{}
		rt.Start("c")
		done := startServe(t, cfg, rt)
		if stepAside := armServeWith(t, cfg, rulesDigest(t, cfg), cfg.Settings.ArmSettings()); stepAside {
			t.Fatalf("%s: serve stepped aside for its own settings", tt.name)
		}
		other := cfg.Settings
		tt.change(&other)
		if stepAside := armServeWith(t, cfg, rulesDigest(t, cfg), other.ArmSettings()); !stepAside {
			t.Fatalf("%s: serve kept running with other settings", tt.name)
		}
		expectServeExit(t, done, cfg.socket)
	}
}

// serve keeps running for an arm carrying its own process and steps aside
// for one carrying the other, whichever it runs in: the process is a
// daemon setting the arm carries and the daemon compares, though the allow
// does not cover it.
func TestServeStepsAsideWhenTheProcessDiffers(t *testing.T) {
	for _, tt := range []struct {
		name       string
		own, other settings.Process
	}{
		{"own to shared", settings.ProcessOwn, settings.ProcessShared},
		{"shared to own", settings.ProcessShared, settings.ProcessOwn},
	} {
		t.Run(tt.name, func(t *testing.T) {
			cfg := watchConfig(t)
			cfg.Process = tt.own
			rt := &watchtest.Runtime{}
			rt.Start("c")
			done := startServe(t, cfg, rt)
			if stepAside := armServeWith(t, cfg, rulesDigest(t, cfg), cfg.Settings.ArmSettings()); stepAside {
				t.Fatalf("serve stepped aside for an arm with its own process %q", tt.own)
			}
			other := cfg.Settings
			other.Process = tt.other
			if stepAside := armServeWith(t, cfg, rulesDigest(t, cfg), other.ArmSettings()); !stepAside {
				t.Fatalf("serve in process %q kept running for an arm with %q", tt.own, tt.other)
			}
			expectServeExit(t, done, cfg.socket)
		})
	}
}

// serve listens for approval sessions beside its socket's directory, the
// runtime directory, which the container mounts, so the container cannot
// reach it; it removes the socket when it stops. Its hello reports the
// build version it is given and the settings it runs with that the allow
// covers (settings.Settings.AllowedSettings: not its process).
func TestServeListensOnTheApprovalSocket(t *testing.T) {
	cfg := watchConfig(t)
	cfg.Process = settings.ProcessShared
	cfg.watch = false
	cfg.RulesFile = filepath.Join(cfg.Workspace, "hostrun.yaml")
	cfg.version = "v1.2.0"
	approvalSocket := launch.ApprovalSocket(filepath.Dir(cfg.socket))
	t.Cleanup(func() { os.Remove(approvalSocket) })
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- Serve(ctx, cfg, slog.New(slog.DiscardHandler), nil) }()
	// Stopped here as the test ends, should it fail before it stops serve.
	t.Cleanup(cancel)
	waitListening(t, approvalSocket)
	c, err := net.Dial("unix", approvalSocket)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	info, err := os.Stat(approvalSocket)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("approval socket mode %v, want 0600", info.Mode().Perm())
	}
	if err := protocol.WriteJSON(c, protocol.FrameHello, protocol.Hello{Version: protocol.ApprovalVersion}); err != nil {
		t.Fatal(err)
	}
	f, err := protocol.ReadFrame(c)
	var got protocol.DaemonInfo
	if err != nil || f.Type != protocol.FrameDaemonInfo || protocol.DecodeJSON(f, &got) != nil {
		t.Fatalf("hello: frame %v, err %v", f.Type, err)
	}
	want := protocol.DaemonInfo{
		Version:            protocol.ApprovalVersion,
		Workspace:          cfg.Workspace,
		ContainerWorkspace: cfg.ContainerWorkspace,
		RulesFile:          cfg.RulesFile,
		RulesDigest:        "missing",
		Stops:              true,
		Rereads:            true,
		BuildVersion:       "v1.2.0",
		Runs:               true,
		Settings:           cfg.Settings.AllowedSettings(),
		Process:            "own",
	}
	if real, err := filepath.EvalSymlinks(cfg.Workspace); err == nil {
		want.Workspace = real
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("hello: got %+v, want %+v", got, want)
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("serve: %v", err)
	}
	if _, err := os.Stat(approvalSocket); !os.IsNotExist(err) {
		t.Fatalf("approval socket left behind: %v", err)
	}
}

// An approval socket inside the workspace, which the container mounts,
// would let the container answer its own requests: serve refuses it.
func TestServeRefusesAnApprovalSocketInsideTheWorkspace(t *testing.T) {
	cfg := watchConfig(t)
	cfg.watch = false
	runtimeDir := filepath.Join(cfg.Workspace, "rt")
	if err := os.Mkdir(runtimeDir, 0o700); err != nil {
		t.Fatal(err)
	}
	cfg.socket = filepath.Join(runtimeDir, "h.sock")
	err := Serve(context.Background(), cfg, slog.New(slog.DiscardHandler), nil)
	if err == nil || !strings.Contains(err.Error(), "inside the workspace") {
		t.Fatalf("got %v, want the approval socket inside the workspace refused", err)
	}
	if _, err := os.Stat(launch.ApprovalSocket(runtimeDir)); !os.IsNotExist(err) {
		t.Fatalf("approval socket created: %v", err)
	}
}

// A daemon stepping aside closes its approval socket before its socket, so
// once `up` sees the socket closed, the new daemon can take the approval
// socket.
func TestServeClosesTheApprovalSocketFirstWhenSteppingAside(t *testing.T) {
	cfg := watchConfig(t)
	approvalSocket := launch.ApprovalSocket(filepath.Dir(cfg.socket))
	t.Cleanup(func() { os.Remove(approvalSocket) })
	rt := &watchtest.Runtime{}
	rt.Start("c")
	done := startServe(t, cfg, rt)
	if stepAside := armServe(t, cfg, "some other digest"); !stepAside {
		t.Fatal("serve kept running with stale rules")
	}
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(time.Millisecond) {
		c, err := net.Dial("unix", cfg.socket)
		if err != nil {
			break
		}
		c.Close()
		if time.Now().After(deadline) {
			t.Fatal("the socket stayed open")
		}
	}
	if c, err := net.Dial("unix", approvalSocket); err == nil {
		c.Close()
		t.Fatal("the approval socket still listens after the socket closed")
	}
	expectServeExit(t, done, cfg.socket)
}

// logBuffer collects a serve's log for a test to wait on.
type logBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *logBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

// String returns what the log holds so far.
func (b *logBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// waitFor waits until the log holds text, for 5 s at most.
func (b *logBuffer) waitFor(t *testing.T, text string) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		b.mu.Lock()
		got := b.buf.String()
		b.mu.Unlock()
		if strings.Contains(got, text) {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("the log lacks %q:\n%s", text, got)
		}
	}
}

// runServed runs argv in the container workspace of cfg's serve and
// returns its exit code.
func runServed(cfg Config, argv ...string) int {
	return client.Run(
		context.Background(),
		transport.Unix{Path: cfg.socket},
		argv,
		cfg.ContainerWorkspace,
		strings.NewReader(""),
		io.Discard,
		io.Discard,
	)
}

// waitServed runs `sh -c 'exit 3'` on cfg's serve until the edit allowing
// it is served, for 5 s at most.
func waitServed(t *testing.T, cfg Config) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for ; runServed(cfg, "sh", "-c", "exit 3") != 3; time.Sleep(cfg.PollInterval) {
		if time.Now().After(deadline) {
			t.Fatal("the edit allowed is not served")
		}
	}
}

// editRules replaces the rules file at path with content of mode perm in one
// step, so a serve rereading it sees the old content or content, never the
// empty file os.WriteFile leaves between its truncate and its write: a
// refusal logged after editRules is that of content.
func editRules(t *testing.T, path, content string, perm os.FileMode) {
	t.Helper()
	if err := atomicfile.Write(path, perm, func(w io.Writer) error {
		_, err := io.WriteString(w, content)
		return err
	}); err != nil {
		t.Fatal(err)
	}
}

// serve rereads a hand edit of its rules file only once it is allowed in
// its allow store, the one allow.Open opens.
func TestServeRereadsAHandEditOnceAllowed(t *testing.T) {
	cfg := watchConfig(t)
	cfg.watch = false
	cfg.RulesFile = filepath.Join(cfg.Workspace, "hostrun.yaml")
	if err := os.WriteFile(cfg.RulesFile, []byte(servingtest.HandEditLoaded), 0o644); err != nil {
		t.Fatal(err)
	}
	store, err := allow.Open(servingtest.EnvOf(map[string]string{"XDG_DATA_HOME": t.TempDir()}))
	if err != nil {
		t.Fatal(err)
	}
	cfg.allows = store
	var log logBuffer
	startLoggingServe(t, cfg, slog.New(slog.NewTextHandler(&log, nil)))
	editRules(t, cfg.RulesFile, servingtest.HandEdited, 0o644)
	log.waitFor(t, "rules changed but not allowed")
	if code := runServed(cfg, "sh", "-c", "exit 3"); code != protocol.ExitRejected {
		t.Fatalf("a command of the edit not allowed exited %d, want %d", code, protocol.ExitRejected)
	}
	allowtest.Allow(
		t,
		store,
		servePlace(cfg),
		allow.NewTarget(cfg.RulesFile, rules.ContentDigest([]byte(servingtest.HandEdited)), cfg.Settings.AllowedSettings()),
	)
	waitServed(t, cfg)
}

// serve checks and records the allow of its own runtime directory, the
// one its socket lies in: an allow of the hand edit for another runtime
// directory of the workspace does not let it serve the edit, the request
// it records is that of its own runtime directory, leaving the other's,
// and the allow of its own lets it serve the edit.
func TestServeChecksAndRecordsTheAllowOfItsOwnRuntimeDir(t *testing.T) {
	cfg := watchConfig(t)
	cfg.watch = false
	cfg.RulesFile = filepath.Join(cfg.Workspace, "hostrun.yaml")
	if err := os.WriteFile(cfg.RulesFile, []byte(servingtest.HandEditLoaded), 0o644); err != nil {
		t.Fatal(err)
	}
	store, err := allow.Open(servingtest.EnvOf(map[string]string{"XDG_DATA_HOME": t.TempDir()}))
	if err != nil {
		t.Fatal(err)
	}
	cfg.allows = store
	// The runtime directory, apart from the workspace, as `up` gives it.
	own, err := os.MkdirTemp("", "hrr")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(own) })
	cfg.socket = filepath.Join(own, "h.sock")
	t.Cleanup(func() { os.Remove(launch.ApprovalSocket(own)) })
	other := filepath.Join(t.TempDir(), "other")
	edited := allow.NewTarget(
		cfg.RulesFile,
		rules.ContentDigest([]byte(servingtest.HandEdited)),
		cfg.Settings.AllowedSettings(),
	)
	allowtest.Allow(t, store, allow.Place{Workspace: cfg.Workspace, RuntimeDir: other}, edited)
	if err := store.Request(
		allow.Place{Workspace: cfg.Workspace, RuntimeDir: other},
		allow.NewTarget(cfg.RulesFile, "other request", nil),
	); err != nil {
		t.Fatal(err)
	}
	var log logBuffer
	startLoggingServe(t, cfg, slog.New(slog.NewTextHandler(&log, nil)))
	editRules(t, cfg.RulesFile, servingtest.HandEdited, 0o644)
	log.waitFor(t, "rules changed but not allowed")
	if code := runServed(cfg, "sh", "-c", "exit 3"); code != protocol.ExitRejected {
		t.Fatalf("a command of an edit allowed for another runtime directory exited %d, want %d", code, protocol.ExitRejected)
	}
	got, ok, err := servingtest.PendingOf(store, cfg.Workspace, own)
	if err != nil || !ok || got.Digest != edited.Digest {
		t.Fatalf("Pending of its own runtime directory = %+v, %v, %v; want the request of the edit", got, ok, err)
	}
	if got, ok, err := servingtest.PendingOf(store, cfg.Workspace, other); err != nil || !ok ||
		got.Digest != "other request" {
		t.Fatalf("Pending of the other runtime directory = %+v, %v, %v; want its own request", got, ok, err)
	}
	allowtest.Allow(t, store, servePlace(cfg), edited)
	waitServed(t, cfg)
}

// serve without reread leaves an allowed hand edit to the next up: it
// goes on serving the rules it loaded, and the next arm makes it step
// aside. With no watcher there is no log to wait on, so the test waits
// many of its polls.
func TestServeWithoutRereadLeavesAnAllowedHandEditToTheNextUp(t *testing.T) {
	cfg := watchConfig(t)
	cfg.watch = false
	cfg.Reread = false
	cfg.RulesFile = filepath.Join(cfg.Workspace, "hostrun.yaml")
	if err := os.WriteFile(cfg.RulesFile, []byte(servingtest.HandEditLoaded), 0o644); err != nil {
		t.Fatal(err)
	}
	store, err := allow.Open(servingtest.EnvOf(map[string]string{"XDG_DATA_HOME": t.TempDir()}))
	if err != nil {
		t.Fatal(err)
	}
	cfg.allows = store
	startServe(t, cfg)
	if err := os.WriteFile(cfg.RulesFile, []byte(servingtest.HandEdited), 0o644); err != nil {
		t.Fatal(err)
	}
	digest := rules.ContentDigest([]byte(servingtest.HandEdited))
	allowtest.Allow(t, store, servePlace(cfg), allow.NewTarget(cfg.RulesFile, digest, cfg.Settings.AllowedSettings()))
	time.Sleep(20 * cfg.PollInterval)
	if code := runServed(cfg, "sh", "-c", "exit 3"); code != protocol.ExitRejected {
		t.Fatalf("a command of the edit exited %d, want %d", code, protocol.ExitRejected)
	}
	if stepAside := armServe(t, cfg, digest); !stepAside {
		t.Fatal("kept running for an arm with the edit")
	}
}

// helloInfo opens the approval socket of the serve on socket and returns
// the daemon's hello.
func helloInfo(t *testing.T, socket string) protocol.DaemonInfo {
	t.Helper()
	c, err := net.Dial("unix", launch.ApprovalSocket(filepath.Dir(socket)))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(5 * time.Second))
	if err := protocol.WriteJSON(c, protocol.FrameHello, protocol.Hello{Version: protocol.ApprovalVersion}); err != nil {
		t.Fatal(err)
	}
	f, err := protocol.ReadFrame(c)
	var info protocol.DaemonInfo
	if err != nil || f.Type != protocol.FrameDaemonInfo || protocol.DecodeJSON(f, &info) != nil {
		t.Fatalf("hello: frame %v, err %v", f.Type, err)
	}
	return info
}

// serve --watch reports its armed container stopped once the watcher sees
// it stop, while it counts the grace; not while waiting for it or while it
// runs.
func TestServeReportsTheArmedContainerStopped(t *testing.T) {
	cfg := watchConfig(t)
	cfg.Grace = 2 * time.Second // long enough to ask while it counts
	rt := &watchtest.Runtime{}
	startServe(t, cfg, rt)
	if helloInfo(t, cfg.socket).ContainerStopped {
		t.Fatal("the hello reported the container stopped while waiting for it")
	}
	rt.Start("c")
	for until := time.Now().Add(20 * cfg.PollInterval); time.Now().Before(until); time.Sleep(cfg.PollInterval) {
		if helloInfo(t, cfg.socket).ContainerStopped {
			t.Fatal("the hello reported the armed container stopped while it runs")
		}
	}
	rt.Stop("c")
	deadline := time.Now().Add(5 * time.Second)
	for ; !helloInfo(t, cfg.socket).ContainerStopped; time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the hello never reported the armed container stopped")
		}
	}
}
