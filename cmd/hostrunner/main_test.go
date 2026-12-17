package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"runtime/debug"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kravlab/hostrunner/internal/activation/activationtest"
	"github.com/kravlab/hostrunner/internal/allow"
	"github.com/kravlab/hostrunner/internal/allow/allowtest"
	"github.com/kravlab/hostrunner/internal/client"
	"github.com/kravlab/hostrunner/internal/daemon"
	"github.com/kravlab/hostrunner/internal/fakedaemon"
	"github.com/kravlab/hostrunner/internal/instructions"
	"github.com/kravlab/hostrunner/internal/launch"
	"github.com/kravlab/hostrunner/internal/protocol"
	"github.com/kravlab/hostrunner/internal/rules"
	"github.com/kravlab/hostrunner/internal/serving"
	"github.com/kravlab/hostrunner/internal/serving/servingtest"
	"github.com/kravlab/hostrunner/internal/settings"
	"github.com/kravlab/hostrunner/internal/settings/settingstest"
	"github.com/kravlab/hostrunner/internal/stop"
	"github.com/kravlab/hostrunner/internal/transport"
	"github.com/kravlab/hostrunner/internal/update"
)

// TestMain runs the fake systemctl, or its activator, when the test binary
// was started as one (see activationtest.Main), and otherwise the tests,
// removing the binaries the tests of a request process built (see
// binaries) once they have run.
func TestMain(m *testing.M) {
	activationtest.Main()
	code := m.Run()
	removeBinaries()
	os.Exit(code)
}

func TestBuildVersionReportsTheModuleVersion(t *testing.T) {
	tests := []struct {
		name string
		info *debug.BuildInfo
		ok   bool
		want string
	}{
		{"release tag", &debug.BuildInfo{Main: debug.Module{Version: "v0.1.0"}}, true, "v0.1.0"},
		{"pseudo-version", &debug.BuildInfo{Main: debug.Module{Version: "v0.1.1-0.20261001120000-abcdef123456+dirty"}}, true, "v0.1.1-0.20261001120000-abcdef123456+dirty"},
		{"no VCS data", &debug.BuildInfo{Main: debug.Module{Version: "(devel)"}}, true, "dev"},
		{"empty version", &debug.BuildInfo{}, true, "dev"},
		{"no build info", nil, false, "dev"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := buildVersion(tt.info, tt.ok); got != tt.want {
				t.Fatalf("got %q, want %q", got, tt.want)
			}
		})
	}
}

// A test binary carries no VCS data, so its version is "dev".
func TestRunVersionPrintsTheVersion(t *testing.T) {
	var out strings.Builder
	if err := run([]string{"version"}, &out, io.Discard); err != nil {
		t.Fatal(err)
	}
	if got := out.String(); got != "dev\n" {
		t.Fatalf("got %q, want %q", got, "dev\n")
	}
}

// emptyStdin makes os.Stdin, which run reads the human from, an input
// that ends at once, until the test ends.
func emptyStdin(t *testing.T) {
	t.Helper()
	f, err := os.Open(os.DevNull)
	if err != nil {
		t.Fatal(err)
	}
	stdin := os.Stdin
	os.Stdin = f
	t.Cleanup(func() {
		os.Stdin = stdin
		f.Close()
	})
}

// fakeVersionedDaemon answers every hello on the approval socket of the
// runtime directory dir, under a runtime root, as a daemon serving
// workspace of the build version version.
func fakeVersionedDaemon(t *testing.T, dir, workspace, version string) {
	t.Helper()
	fakedaemon.Serve(t, dir, func() protocol.DaemonInfo {
		return protocol.DaemonInfo{Version: protocol.ApprovalVersion, Workspace: workspace, Stops: true, BuildVersion: version}
	})
}

// approve and stop --choose get the build version version prints, "dev"
// in a test binary: approve says it as it starts, and the list of stop
// --choose marks a daemon of another version but not one of dev.
func TestRunPassesTheBuildVersion(t *testing.T) {
	t.Setenv("HOSTRUNNER_SETTINGS", "")
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	emptyStdin(t)
	var out strings.Builder
	if err := run([]string{"approve", "--dir", filepath.Join(t.TempDir(), "none")}, &out, io.Discard); err == nil {
		t.Fatal("approve served a runtime directory without a daemon")
	}
	if got := out.String(); !strings.HasPrefix(got, "hostrunner approve dev\n") {
		t.Errorf("approve printed %q, want it to start with its version", got)
	}

	root := t.TempDir()
	t.Setenv("HOSTRUNNER_RUNTIME_ROOT", root)
	fakeVersionedDaemon(t, filepath.Join(root, "a"), "/home/u/dev", "dev")
	fakeVersionedDaemon(t, filepath.Join(root, "b"), "/home/u/other", "v1.2.0")
	var list strings.Builder
	if err := run([]string{"stop", "--choose"}, io.Discard, &list); err == nil {
		t.Fatal("stop --choose stopped without a choice")
	}
	for _, want := range []string{"/home/u/dev     dev        ", "/home/u/other   v1.2.0 ⚠   "} {
		if !strings.Contains(list.String(), want) {
			t.Errorf("stop --choose printed %q, lacking %q", list.String(), want)
		}
	}
}

func TestRunVersionRejectsArguments(t *testing.T) {
	var out strings.Builder
	if err := run([]string{"version", "extra"}, &out, io.Discard); err == nil {
		t.Fatal("expected an error for an unexpected argument")
	}
	if out.Len() != 0 {
		t.Fatalf("printed %q despite the error", out.String())
	}
}

func TestParseVersionHelpIsTheFlagHelp(t *testing.T) {
	if err := parseVersion([]string{"-h"}, io.Discard); !errors.Is(err, flag.ErrHelp) {
		t.Fatalf("got %v, want flag.ErrHelp", err)
	}
}

// up tells the human, on its output, what it says besides an error (see
// launch.Config.Stderr).
func TestParseUpBuildsLaunchConfig(t *testing.T) {
	exe := "/home/u/.local/bin/hostrunner"
	var output strings.Builder
	got, err := parseUp(
		[]string{
			"--dir", "/run/user/1000/hostrunner/abc",
			"--workspace", "/home/u/app",
			"--container-workspace", "/workspaces/app",
		},
		exe,
		servingtest.WithDataHome(servingtest.NoEnv),
		&output,
	)
	if err != nil {
		t.Fatal(err)
	}
	tuned := servingtest.Tuned(
		"/home/u/app/.devcontainer/hostrunner-rules.yaml",
		30*time.Minute,
		15*time.Second,
		true,
	)
	want := launch.Config{
		Dir:                "/run/user/1000/hostrunner/abc",
		Workspace:          "/home/u/app",
		ContainerWorkspace: "/workspaces/app",
		Daemon:             exe,
		Client:             filepath.Join("/home/u/.local/bin", "hostrun"),
		Allows:             allow.Store{Dir: "/data/hostrunner/allow"},
		Stderr:             &output,
		WorkspaceSettings:  "/home/u/app/.devcontainer/hostrunner.yaml",
		Settings:           tuned,
	}
	want.Settings.StopTimeout = settings.DefaultStopTimeout
	// up reads XDG_RUNTIME_DIR from the environment it was parsed with; a
	// function is not comparable, so it is checked by what it reads.
	if got.launch.Getenv == nil || got.launch.Getenv("XDG_DATA_HOME") != "/data" {
		t.Error("Getenv is not set to read the environment up was parsed with")
	}
	got.launch.Getenv = nil
	if !reflect.DeepEqual(got.launch, want) || got.restart || got.answer != stop.Ask {
		t.Fatalf("got %+v, want %+v without --restart", got, want)
	}
}

// up passes its stop timeout, the default unless --stop-timeout gives
// one, in the launch config: what it stops before it starts a daemon
// (an activation socket, the daemon of --restart) has as long to end.
func TestParseUpTakesTheStopTimeout(t *testing.T) {
	for _, tt := range []struct {
		name  string
		flags []string
		want  time.Duration
	}{
		{"default", nil, settings.DefaultStopTimeout},
		{"--stop-timeout", []string{"--stop-timeout", "3m"}, 3 * time.Minute},
	} {
		got, err := resolveUp(tt.flags, servingtest.NoEnv)
		if err != nil || got.StopTimeout != tt.want {
			t.Errorf("%s: got %v, %v; want %v", tt.name, got.StopTimeout, err, tt.want)
		}
	}
}

// The allow store up checks is the one allow.Open opens; with no place to
// keep an allow there is nothing to check against, which is an error.
func TestParseUpFindsTheAllowStore(t *testing.T) {
	args := []string{"--dir", "/d", "--workspace", "/w", "--container-workspace", "/c"}
	got, err := parseUp(args, "/bin/hostrunner", servingtest.EnvOf(map[string]string{"HOME": "/home/u"}), io.Discard)
	if want := "/home/u/.local/share/hostrunner/allow"; err != nil || got.launch.Allows.Dir != want {
		t.Fatalf("got %q, %v; want %q", got.launch.Allows.Dir, err, want)
	}
	if _, err := parseUp(args, "/bin/hostrunner", servingtest.NoEnv, io.Discard); err == nil ||
		!strings.Contains(err.Error(), "XDG_DATA_HOME") {
		t.Fatalf("got %v, want an error naming XDG_DATA_HOME", err)
	}
}

// up and serve make a relative --workspace absolute against the current
// directory, so both resolve the same rules file, and their settings
// match on every arm.
func TestUpAndServeMakeTheWorkspaceAbsolute(t *testing.T) {
	cwd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	ws := filepath.Join(cwd, "app")
	up, err := parseUp(
		[]string{"--dir", "/d", "--workspace", "app", "--container-workspace", "/c"},
		"/bin/hostrunner",
		servingtest.WithDataHome(servingtest.NoEnv),
		io.Discard,
	)
	if err != nil || up.launch.Workspace != ws || up.launch.RulesFile != filepath.Join(ws, ".devcontainer", "hostrunner-rules.yaml") {
		t.Fatalf("up: got %q and %q, %v; want %q", up.launch.Workspace, up.launch.RulesFile, err, ws)
	}
	serve, err := prepareServe([]string{"--socket", "/run/h.sock", "--workspace", "app", "--container-workspace", "/c"},
		servingtest.WithDataHome(servingtest.NoEnv))
	if err != nil || serve.Workspace != ws ||
		serve.RulesFile != filepath.Join(ws, ".devcontainer", "hostrunner-rules.yaml") {
		t.Fatalf("serve: got %q and %q, %v; want %q", serve.Workspace, serve.RulesFile, err, ws)
	}
}

func TestParseUpRequiresEveryFlag(t *testing.T) {
	full := map[string]string{"--dir": "/d", "--workspace": "/w", "--container-workspace": "/c"}
	for missing := range full {
		var args []string
		for flag, value := range full {
			if flag != missing {
				args = append(args, flag, value)
			}
		}
		if _, err := parseUp(args, "/bin/hostrunner", servingtest.NoEnv, io.Discard); err == nil {
			t.Errorf("expected an error when %s is missing", missing)
		}
	}
}

// --no-reread keeps a daemon from rereading its rules file by itself: up
// passes it on to the daemon it starts.
func TestParseNoReread(t *testing.T) {
	up, err := parseUp(
		[]string{"--dir", "/d", "--workspace", "/w", "--container-workspace", "/c", "--no-reread"},
		"/bin/hostrunner",
		servingtest.WithDataHome(servingtest.NoEnv),
		io.Discard,
	)
	if err != nil || up.launch.Reread {
		t.Fatalf("up: got %+v, %v; want no reread", up.launch, err)
	}
	sv, err := prepareServe([]string{"--socket", "/run/h.sock", "--workspace", "/w", "--container-workspace", "/c",
		"--no-reread"}, servingtest.WithDataHome(servingtest.NoEnv))
	if err != nil || sv.Reread {
		t.Fatalf("serve: got %+v, %v; want no reread", sv, err)
	}
}

// settingsFile writes content to a host settings file in a temporary
// directory and returns its path.
func settingsFile(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "settings.yaml")
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// resolveUp parses `hostrunner up` with flags after the required ones
// and returns the settings it gives the daemon; getenv, besides what the
// test sets, has the data directory of the allow store.
func resolveUp(flags []string, getenv func(string) string) (settings.Settings, error) {
	args := append([]string{"--dir", "/d", "--workspace", "/w", "--container-workspace", "/c"}, flags...)
	cfg, err := parseUp(args, "/bin/hostrunner", servingtest.WithDataHome(getenv), io.Discard)
	return cfg.launch.Settings, err
}

// resolveServe parses `hostrunner serve` with flags after the required
// ones and returns the settings it runs with; getenv, besides what the
// test sets, has the data directory of the allow store.
func resolveServe(flags []string, getenv func(string) string) (settings.Settings, error) {
	args := append([]string{"--socket", "/run/h.sock", "--workspace", "/w", "--container-workspace", "/c"}, flags...)
	cfg, err := prepareServe(args, servingtest.WithDataHome(getenv))
	return cfg.Settings, err
}

// prepareServe prepares `hostrunner serve` with args as serving.Prepare
// does for run, in the environment of this process and with no version.
func prepareServe(args []string, getenv func(string) string) (serving.Config, error) {
	cfg, _, err := serving.Prepare(args, getenv, daemon.ProcessEnvironment(), io.Discard, "")
	return cfg, err
}

// commands are the parsers that resolve the settings, by command name.
var commands = map[string]func([]string, func(string) string) (settings.Settings, error){"up": resolveUp, "serve": resolveServe}

// up and serve take each setting from the highest source that sets it:
// the flag, the HOSTRUNNER_* variable, the host settings file, then the
// default; up also holds the default stop timeout, which serve does not
// take.
func TestUpAndServeResolveEachSettingFromTheHighestSource(t *testing.T) {
	file := "startup_timeout: 1h\ngrace: 1m\nreread: false\n"
	defaultRules := filepath.Join("/w", ".devcontainer", "hostrunner-rules.yaml")
	vars := map[string]string{"HOSTRUNNER_STARTUP_TIMEOUT": "2h", "HOSTRUNNER_GRACE": "2m", "HOSTRUNNER_REREAD": "true"}
	tests := []struct {
		name  string
		file  string
		vars  map[string]string
		flags []string
		want  settings.Settings
	}{
		{"defaults", "", nil, nil, servingtest.Tuned(defaultRules, 30*time.Minute, 15*time.Second, true)},
		{"host settings file", file, nil, nil, servingtest.Tuned(defaultRules, time.Hour, time.Minute, false)},
		{"variables over the file", file, vars, nil, servingtest.Tuned(defaultRules, 2*time.Hour, 2*time.Minute, true)},
		{
			"flags over the variables",
			file,
			vars,
			[]string{"--startup-timeout", "3h", "--grace", "3m", "--no-reread"},
			servingtest.Tuned(defaultRules, 3*time.Hour, 3*time.Minute, false),
		},
		{
			"--reread over the file",
			file,
			nil,
			[]string{"--reread"},
			servingtest.Tuned(defaultRules, time.Hour, time.Minute, true),
		},
	}
	for name, resolve := range commands {
		for _, tt := range tests {
			t.Run(name+"/"+tt.name, func(t *testing.T) {
				env := map[string]string{"HOSTRUNNER_SETTINGS": settingsFile(t, tt.file)}
				maps.Copy(env, tt.vars)
				got, err := resolve(tt.flags, servingtest.EnvOf(env))
				if err != nil {
					t.Fatal(err)
				}
				want := tt.want
				if name == "up" {
					want.StopTimeout = settings.DefaultStopTimeout
				}
				if !reflect.DeepEqual(got, want) {
					t.Fatalf("got %+v, want %+v", got, want)
				}
			})
		}
	}
}

// --settings names the host settings file and beats HOSTRUNNER_SETTINGS;
// without either it is the one under $XDG_CONFIG_HOME, else $HOME/.config.
func TestUpAndServeFindTheHostSettingsFile(t *testing.T) {
	flagFile, varFile := settingsFile(t, "grace: 1m\n"), settingsFile(t, "grace: 2m\n")
	xdg, home := t.TempDir(), t.TempDir()
	for dir, grace := range map[string]string{filepath.Join(xdg, "hostrunner"): "3m", filepath.Join(home, ".config", "hostrunner"): "4m"} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "settings.yaml"), []byte("grace: "+grace+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	tests := []struct {
		name  string
		flags []string
		vars  map[string]string
		want  time.Duration
	}{
		{"--settings", []string{"--settings", flagFile}, nil, time.Minute},
		{"HOSTRUNNER_SETTINGS", nil, map[string]string{"HOSTRUNNER_SETTINGS": varFile}, 2 * time.Minute},
		{"--settings beats HOSTRUNNER_SETTINGS", []string{"--settings", flagFile}, map[string]string{"HOSTRUNNER_SETTINGS": varFile}, time.Minute},
		{"XDG_CONFIG_HOME", nil, map[string]string{"XDG_CONFIG_HOME": xdg, "HOME": home}, 3 * time.Minute},
		{"HOME", nil, map[string]string{"HOME": home}, 4 * time.Minute},
		{"missing default file", nil, map[string]string{"XDG_CONFIG_HOME": t.TempDir()}, 15 * time.Second},
	}
	for name, resolve := range commands {
		for _, tt := range tests {
			got, err := resolve(tt.flags, servingtest.EnvOf(tt.vars))
			if err != nil || got.Grace != tt.want {
				t.Errorf("%s, %s: got grace %v, %v; want %v", name, tt.name, got.Grace, err, tt.want)
			}
		}
	}
}

// An invalid setting fails up (and so `devcontainer up`) and serve, the
// error naming its source and key.
func TestUpAndServeFailOnAnInvalidSetting(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "missing.yaml")
	unknown := settingsFile(t, "grase: 1m\n")
	invalid := settingsFile(t, "grace: soon\n")
	tests := []struct {
		name  string
		flags []string
		vars  map[string]string
		want  string
	}{
		{"missing --settings file", []string{"--settings", missing}, nil, missing},
		{"missing HOSTRUNNER_SETTINGS file", nil, map[string]string{"HOSTRUNNER_SETTINGS": missing}, missing},
		{"unknown key", []string{"--settings", unknown}, nil, "settings file " + unknown + ": grase: unknown key"},
		{"invalid value in the file", []string{"--settings", invalid}, nil, "settings file " + invalid + `: grace: invalid duration "soon"`},
		{"invalid variable", nil, map[string]string{"HOSTRUNNER_GRACE": "abc"}, `HOSTRUNNER_GRACE: invalid duration "abc"`},
		{"zero variable", nil, map[string]string{"HOSTRUNNER_STARTUP_TIMEOUT": "0s"}, "HOSTRUNNER_STARTUP_TIMEOUT: must be positive"},
		{"invalid bool variable", nil, map[string]string{"HOSTRUNNER_REREAD": "maybe"}, `HOSTRUNNER_REREAD: invalid bool "maybe"`},
		{"zero flag", []string{"--grace", "0s"}, nil, "--grace: must be positive"},
		{"negative flag", []string{"--startup-timeout", "-1m"}, nil, "--startup-timeout: must be positive"},
		{"--reread with --no-reread", []string{"--reread", "--no-reread"}, nil, "--reread and --no-reread exclude each other"},
	}
	for name, resolve := range commands {
		for _, tt := range tests {
			if _, err := resolve(tt.flags, servingtest.EnvOf(tt.vars)); err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Errorf("%s, %s: got %v, want an error containing %q", name, tt.name, err, tt.want)
			}
		}
	}
}

// A serve given every setting as a flag, as up starts it, reads neither
// the variables nor any settings file: a broken one is ignored.
func TestServeGivenEverySettingReadsNoOtherSource(t *testing.T) {
	getenv := func(name string) string {
		t.Errorf("read %s", name)
		return ""
	}
	flags := []string{"--settings", settingsFile(t, "grase: [\n"), "--workspace-settings", settingsFile(t, "grase: [\n"), "--rules-file", "/r.yaml", "--startup-timeout", "1h", "--grace", "1m", "--reread", "--poll-interval", "1s", "--stopped-inspection-max-age", "3s", "--ask-timeout", "1m", "--request-timeout", "1s", "--mount-check", "--process", string(settingstest.GivenProcess)}
	got, err := resolveServe(flags, getenv)
	want := servingtest.Tuned("/r.yaml", time.Hour, time.Minute, true)
	want.PollInterval, want.AskTimeout, want.RequestTimeout = time.Second, time.Minute, time.Second
	want.StoppedInspectionMaxAge = 3 * time.Second
	want.Process = settingstest.GivenProcess
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v, %v; want %+v", got, err, want)
	}
}

// up and serve read the workspace's section of the host settings file
// and the workspace settings file: .devcontainer/hostrunner.yaml in the
// workspace, or the one --workspace-settings (relative to the current
// directory) or HOSTRUNNER_WORKSPACE_SETTINGS (relative to the workspace)
// names, which must exist. Each is over the one before it and under the
// variables.
func TestUpAndServeReadTheWorkspaceSettings(t *testing.T) {
	ws := t.TempDir()
	if err := os.MkdirAll(filepath.Join(ws, ".devcontainer"), 0o700); err != nil {
		t.Fatal(err)
	}
	for name, content := range map[string]string{".devcontainer/hostrunner.yaml": "grace: 3m\n", "var.yaml": "grace: 5m\n", "refused.yaml": "stop_timeout: 1m\n"} {
		if err := os.WriteFile(filepath.Join(ws, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	cwd := t.TempDir()
	if err := os.WriteFile(filepath.Join(cwd, "flag.yaml"), []byte("grace: 4m\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Chdir(cwd)
	host := settingsFile(t, fmt.Sprintf("grace: 1m\nworkspaces:\n  %q:\n    grace: 2m\n", ws))
	sectionOnly := settingsFile(t, fmt.Sprintf("grace: 1m\nworkspaces:\n  %q:\n    grace: 2m\n", filepath.Join(ws, ".devcontainer")))
	tests := []struct {
		name  string
		flags []string
		vars  map[string]string
		want  time.Duration
	}{
		{"default workspace file over the section", nil, map[string]string{"HOSTRUNNER_SETTINGS": host}, 3 * time.Minute},
		{"another workspace's section", []string{"--workspace-settings", filepath.Join(ws, "empty.yaml")}, map[string]string{"HOSTRUNNER_SETTINGS": sectionOnly}, time.Minute},
		{"--workspace-settings", []string{"--workspace-settings", "flag.yaml"}, map[string]string{"HOSTRUNNER_SETTINGS": host}, 4 * time.Minute},
		{"HOSTRUNNER_WORKSPACE_SETTINGS", nil, map[string]string{"HOSTRUNNER_SETTINGS": host, "HOSTRUNNER_WORKSPACE_SETTINGS": "var.yaml"}, 5 * time.Minute},
		{"variable over the workspace file", nil, map[string]string{"HOSTRUNNER_SETTINGS": host, "HOSTRUNNER_GRACE": "6m"}, 6 * time.Minute},
	}
	if err := os.WriteFile(filepath.Join(ws, "empty.yaml"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	for name, resolve := range commands {
		for _, tt := range tests {
			// A later --workspace replaces the /w resolve gives.
			got, err := resolve(append([]string{"--workspace", ws}, tt.flags...), servingtest.EnvOf(tt.vars))
			if err != nil || got.Grace != tt.want {
				t.Errorf("%s, %s: got grace %v, %v; want %v", name, tt.name, got.Grace, err, tt.want)
			}
		}
		without := t.TempDir()
		if got, err := resolve([]string{"--workspace", without, "--settings", host}, servingtest.NoEnv); err != nil ||
			got.Grace != time.Minute {
			t.Errorf("%s, no workspace settings file: got grace %v, %v; want 1m", name, got.Grace, err)
		}
		missing := filepath.Join(without, "missing.yaml")
		for _, args := range [][]string{{"--workspace-settings", missing}, {"--workspace-settings", filepath.Join(ws, "refused.yaml")}} {
			if _, err := resolve(append([]string{"--workspace", ws}, args...), servingtest.NoEnv); err == nil ||
				!strings.Contains(err.Error(), args[1]) {
				t.Errorf("%s, %q: got %v, want an error naming %s", name, args, err, args[1])
			}
		}
		missingEnv := servingtest.EnvOf(map[string]string{"HOSTRUNNER_WORKSPACE_SETTINGS": "missing.yaml"})
		if _, err := resolve([]string{"--workspace", without}, missingEnv); err == nil ||
			!strings.Contains(err.Error(), missing) {
			t.Errorf("%s, missing HOSTRUNNER_WORKSPACE_SETTINGS file: got %v, want an error naming %s", name, err, missing)
		}
	}
}

// up names the workspace settings file it reads, absolute, and passes it
// to the daemon it starts (see launch.Config); serve names the same file
// (see TestServeNamesTheWorkspaceSettingsFile in internal/serving).
func TestUpNamesTheWorkspaceSettingsFile(t *testing.T) {
	ws, cwd := t.TempDir(), t.TempDir()
	t.Chdir(cwd)
	tests := []struct {
		name  string
		flags []string
		vars  map[string]string
		want  string
	}{
		{"default", nil, nil, filepath.Join(ws, ".devcontainer", "hostrunner.yaml")},
		{"HOSTRUNNER_WORKSPACE_SETTINGS", nil, map[string]string{"HOSTRUNNER_WORKSPACE_SETTINGS": "var.yaml"}, filepath.Join(ws, "var.yaml")},
		{"--workspace-settings", []string{"--workspace-settings", "flag.yaml"}, map[string]string{"HOSTRUNNER_WORKSPACE_SETTINGS": "var.yaml"}, filepath.Join(cwd, "flag.yaml")},
	}
	for _, named := range []string{filepath.Join(ws, "var.yaml"), filepath.Join(cwd, "flag.yaml")} {
		if err := os.WriteFile(named, nil, 0o600); err != nil { // a named file must exist
			t.Fatal(err)
		}
	}
	for _, tt := range tests {
		up, err := parseUp(
			append([]string{"--dir", "/d", "--workspace", ws, "--container-workspace", "/c"}, tt.flags...),
			"/bin/hostrunner",
			servingtest.WithDataHome(servingtest.EnvOf(tt.vars)),
			io.Discard,
		)
		if err != nil || up.launch.WorkspaceSettings != tt.want {
			t.Errorf("up, %s: got %q, %v; want %q", tt.name, up.launch.WorkspaceSettings, err, tt.want)
		}
	}
}

// restart names the workspace settings file for the old daemon's
// workspace as up does for the same flag, variable or default, so the
// daemon it starts protects the file its settings were read from.
func TestRestartNamesTheSameWorkspaceSettingsFileAsUp(t *testing.T) {
	ws, cwd := t.TempDir(), t.TempDir()
	t.Chdir(cwd)
	tests := []struct {
		name  string
		flags []string
		vars  map[string]string
		want  string
	}{
		{"default", nil, nil, filepath.Join(ws, ".devcontainer", "hostrunner.yaml")},
		{"HOSTRUNNER_WORKSPACE_SETTINGS", nil, map[string]string{"HOSTRUNNER_WORKSPACE_SETTINGS": "var.yaml"}, filepath.Join(ws, "var.yaml")},
		{"--workspace-settings", []string{"--workspace-settings", "flag.yaml"}, map[string]string{"HOSTRUNNER_WORKSPACE_SETTINGS": "var.yaml"}, filepath.Join(cwd, "flag.yaml")},
	}
	for _, named := range []string{filepath.Join(ws, "var.yaml"), filepath.Join(cwd, "flag.yaml")} {
		if err := os.WriteFile(named, nil, 0o600); err != nil { // a named file must exist
			t.Fatal(err)
		}
	}
	for _, tt := range tests {
		env := servingtest.WithDataHome(servingtest.EnvOf(tt.vars))
		up, err := parseUp(append([]string{"--dir", "/d", "--workspace", ws, "--container-workspace", "/c"}, tt.flags...), "/bin/hostrunner", env, io.Discard)
		if err != nil || up.launch.WorkspaceSettings != tt.want {
			t.Errorf("up, %s: got %q, %v; want %q", tt.name, up.launch.WorkspaceSettings, err, tt.want)
		}
		got, err := parseStop("restart", append([]string{"--dir", "/d"}, tt.flags...), "/bin/hostrunner", env, io.Discard)
		if err != nil || got.Restart == nil || got.Restart.WorkspaceSettings == nil {
			t.Errorf("restart, %s: got %+v, %v; want a restart naming the workspace settings file", tt.name, got.Restart, err)
			continue
		}
		if path, err := got.Restart.WorkspaceSettings(ws); err != nil || path != tt.want {
			t.Errorf("restart, %s: got %q, %v; want %q", tt.name, path, err, tt.want)
		}
	}
}

// An up given every setting as a flag still reads every other source, so
// a missing named file, a broken file or an invalid variable fails it.
func TestUpGivenEverySettingStillReadsEverySource(t *testing.T) {
	all := []string{"--rules-file", "/r.yaml", "--startup-timeout", "1m", "--grace", "1s", "--reread", "--poll-interval", "1s", "--ask-timeout", "1m", "--request-timeout", "1s", "--ready-timeout", "1s"}
	missing := filepath.Join(t.TempDir(), "missing.yaml")
	broken := settingsFile(t, "grase: 1s\n")
	tests := []struct {
		name  string
		flags []string
		vars  map[string]string
		want  string
	}{
		{"missing --settings file", []string{"--settings", missing}, nil, missing},
		{"broken file", []string{"--settings", broken}, nil, "grase: unknown key"},
		{"invalid variable", nil, map[string]string{"HOSTRUNNER_GRACE": "abc"}, "HOSTRUNNER_GRACE"},
	}
	for _, tt := range tests {
		if _, err := resolveUp(append(all, tt.flags...), servingtest.EnvOf(tt.vars)); err == nil ||
			!strings.Contains(err.Error(), tt.want) {
			t.Errorf("%s: got %v, want an error containing %q", tt.name, err, tt.want)
		}
	}
}

// The usages name the settings' flags. serve's is the error it gives
// without its required flags.
func TestUsagesNameTheSettingsFlags(t *testing.T) {
	_, err := prepareServe(nil, servingtest.NoEnv)
	if err == nil {
		t.Fatal("serve without flags gave no usage")
	}
	serveUsage := err.Error()
	for name, u := range map[string]string{"up": upUsage, "serve": serveUsage} {
		for _, f := range []string{"[--settings <path>]", "[--workspace-settings <path>]", "[--startup-timeout <duration>]", "[--grace <duration>]", "[--reread | --no-reread]", "[--poll-interval <duration>]", "[--stopped-inspection-max-age <duration>]", "[--ask-timeout <duration>]", "[--request-timeout <duration>]"} {
			if !strings.Contains(u, f) {
				t.Errorf("%s usage %q lacks %s", name, u, f)
			}
		}
	}
	for name, u := range map[string]string{"stop": stopUsage, "restart": restartUsage, "approve": approveUsage} {
		for _, f := range []string{"[--settings <path>]", "[--runtime-root <path>]"} {
			if !strings.Contains(u, f) {
				t.Errorf("%s usage %q lacks %s", name, u, f)
			}
		}
		if hasStop := strings.Contains(u, "[--stop-timeout <duration>]"); hasStop != (name != "approve") {
			t.Errorf("%s usage %q: --stop-timeout named %v", name, u, hasStop)
		}
	}
	for name, u := range map[string]string{"stop": stopUsage, "restart": restartUsage} {
		for _, f := range []string{"[--workspace-settings <path>]", "[--rules-file <path>]"} {
			if strings.Contains(u, f) != (name == "restart") {
				t.Errorf("%s usage %q: %s named %v", name, u, f, name != "restart")
			}
		}
	}
	if !strings.Contains(upUsage, "[--ready-timeout <duration>]") {
		t.Errorf("up usage %q lacks --ready-timeout", upUsage)
	}
	if strings.Contains(serveUsage, "--ready-timeout") {
		t.Errorf("serve usage %q names --ready-timeout, which serve does not take", serveUsage)
	}
}

// up and serve take the poll interval, the ask timeout and the request
// timeout from the settings file, their variables and their flags; up
// also takes its ready timeout, which serve neither reads nor checks,
// and holds the default stop timeout.
func TestUpAndServeResolveTheTimings(t *testing.T) {
	file := "poll_interval: 3s\nask_timeout: 3m\nrequest_timeout: 3s\nready_timeout: 3s\n"
	vars := map[string]string{"HOSTRUNNER_POLL_INTERVAL": "4s", "HOSTRUNNER_ASK_TIMEOUT": "4m", "HOSTRUNNER_REQUEST_TIMEOUT": "4s", "HOSTRUNNER_READY_TIMEOUT": "4s"}
	flags := []string{"--poll-interval", "5s", "--ask-timeout", "5m", "--request-timeout", "5s"}
	timings := func(d time.Duration) settings.Settings {
		s := servingtest.Tuned(
			filepath.Join("/w", ".devcontainer", "hostrunner-rules.yaml"),
			30*time.Minute,
			15*time.Second,
			true,
		)
		s.PollInterval, s.AskTimeout, s.RequestTimeout, s.ReadyTimeout = d, time.Duration(d.Seconds())*time.Minute, d, d
		return s
	}
	tests := []struct {
		name  string
		vars  map[string]string
		flags []string
		want  settings.Settings
	}{
		{"settings file", nil, nil, timings(3 * time.Second)},
		{"variables over the file", vars, nil, timings(4 * time.Second)},
	}
	for name, resolve := range commands {
		for _, tt := range tests {
			env := map[string]string{"HOSTRUNNER_SETTINGS": settingsFile(t, file)}
			maps.Copy(env, tt.vars)
			want := tt.want
			if name == "serve" {
				want.ReadyTimeout = 10 * time.Second
			} else {
				want.StopTimeout = settings.DefaultStopTimeout
			}
			if got, err := resolve(tt.flags, servingtest.EnvOf(env)); err != nil || !reflect.DeepEqual(got, want) {
				t.Errorf("%s, %s: got %+v, %v; want %+v", name, tt.name, got, err, want)
			}
		}
	}
	env := map[string]string{"HOSTRUNNER_SETTINGS": settingsFile(t, file)}
	maps.Copy(env, vars)
	want := timings(5 * time.Second)
	want.ReadyTimeout = 10 * time.Second
	if got, err := resolveServe(flags, servingtest.EnvOf(env)); err != nil || !reflect.DeepEqual(got, want) {
		t.Errorf("serve, flags over the variables: got %+v, %v; want %+v", got, err, want)
	}
	want.ReadyTimeout, want.StopTimeout = 5*time.Second, settings.DefaultStopTimeout
	if got, err := resolveUp(append(flags, "--ready-timeout", "5s"), servingtest.EnvOf(env)); err != nil ||
		!reflect.DeepEqual(got, want) {
		t.Errorf("up, flags over the variables: got %+v, %v; want %+v", got, err, want)
	}
	if _, err := resolveServe([]string{"--ready-timeout", "5s"}, servingtest.NoEnv); err == nil {
		t.Error("serve: got no error for --ready-timeout")
	}
	if _, err := resolveServe(nil, servingtest.EnvOf(map[string]string{"HOSTRUNNER_READY_TIMEOUT": "soon"})); err != nil {
		t.Errorf("serve: got %v for an invalid HOSTRUNNER_READY_TIMEOUT, which it does not read", err)
	}
	if _, err := resolveUp(nil, servingtest.EnvOf(map[string]string{"HOSTRUNNER_READY_TIMEOUT": "soon"})); err == nil {
		t.Error("up: got no error for an invalid HOSTRUNNER_READY_TIMEOUT")
	}
}

func TestParseUpRejectsPositionalArguments(t *testing.T) {
	if _, err := parseUp(
		[]string{"--dir", "/d", "--workspace", "/w", "--container-workspace", "/c", "extra"},
		"/bin/hostrunner",
		servingtest.NoEnv,
		io.Discard,
	); err == nil {
		t.Fatal("expected an error for an unexpected positional argument")
	}
}

// up and serve take the rules file from rules_file in any source: a
// relative path from a file or a variable against the workspace, from a
// flag against the current directory.
func TestUpAndServeResolveTheRulesFile(t *testing.T) {
	ws, cwd := t.TempDir(), t.TempDir()
	t.Chdir(cwd)
	host := settingsFile(t, "rules_file: common.yaml\n")
	tests := []struct {
		name  string
		vars  map[string]string
		flags []string
		want  string
	}{
		{"default", nil, nil, filepath.Join(ws, ".devcontainer", "hostrunner-rules.yaml")},
		{"host settings file", map[string]string{"HOSTRUNNER_SETTINGS": host}, nil, filepath.Join(ws, "common.yaml")},
		{"variable", map[string]string{"HOSTRUNNER_SETTINGS": host, "HOSTRUNNER_RULES_FILE": "var.yaml"}, nil, filepath.Join(ws, "var.yaml")},
		{"--rules-file", map[string]string{"HOSTRUNNER_RULES_FILE": "var.yaml"}, []string{"--rules-file", "flag.yaml"}, filepath.Join(cwd, "flag.yaml")},
		{"--config", map[string]string{"HOSTRUNNER_RULES_FILE": "var.yaml"}, []string{"--config", "flag.yaml"}, filepath.Join(cwd, "flag.yaml")},
	}
	for name, resolve := range commands {
		for _, tt := range tests {
			got, err := resolve(append([]string{"--workspace", ws}, tt.flags...), servingtest.EnvOf(tt.vars))
			if err != nil || got.RulesFile != tt.want {
				t.Errorf("%s, %s: got rules file %q, %v; want %q", name, tt.name, got.RulesFile, err, tt.want)
			}
		}
	}
}

func TestUpAndServeRejectRulesFileWithConfig(t *testing.T) {
	for name, resolve := range commands {
		_, err := resolve([]string{"--rules-file", "/a.yaml", "--config", "/b.yaml"}, servingtest.NoEnv)
		if err == nil || !strings.HasPrefix(err.Error(), "--rules-file and --config exclude each other; usage: hostrunner "+name) {
			t.Errorf("%s: got %v, want the conflict with the usage", name, err)
		}
	}
}

// TestParseUpdateFlags checks that --check is the only flag of update.
func TestParseUpdateFlags(t *testing.T) {
	for _, tt := range []struct {
		name string
		args []string
		want bool
	}{
		{"no flags", nil, false},
		{"check", []string{"--check"}, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got, err := parseUpdate(tt.args, io.Discard)
			if err != nil {
				t.Fatal(err)
			}
			if got != tt.want {
				t.Fatalf("check: got %v, want %v", got, tt.want)
			}
		})
	}
}

// TestParseUpdateRejectsArguments checks that update takes no version
// or other argument.
func TestParseUpdateRejectsArguments(t *testing.T) {
	if _, err := parseUpdate([]string{"v0.5.0"}, io.Discard); err == nil || !strings.Contains(err.Error(), updateUsage) {
		t.Fatalf("got %v, want an error with the usage", err)
	}
}

// TestParseUpdateHelpIsTheFlagHelp checks that -h is handled like the
// other subcommands' -h.
func TestParseUpdateHelpIsTheFlagHelp(t *testing.T) {
	if _, err := parseUpdate([]string{"-h"}, io.Discard); !errors.Is(err, flag.ErrHelp) {
		t.Fatalf("got %v, want flag.ErrHelp", err)
	}
}

// TestRunUpdateRefusesADevBuild checks that runUpdate passes a dev build's
// refusal on with the "update: " prefix. The version is passed in, so the
// test does not depend on the test binary's build info; that the refusal
// comes before any request is tested in internal/update.
func TestRunUpdateRefusesADevBuild(t *testing.T) {
	var out strings.Builder
	err := runUpdate(context.Background(), false, "dev", &out)
	if !errors.Is(err, update.ErrDevBuild) || !strings.HasPrefix(err.Error(), "update: ") {
		t.Fatalf("got %v, want update.ErrDevBuild prefixed with \"update: \"", err)
	}
	if out.Len() != 0 {
		t.Fatalf("printed %q despite the error", out.String())
	}
}

// TestRunDispatchesUpdate checks that run hands `update` to parseUpdate:
// its errors, not the top-level usage, come back. No case reaches the
// network.
func TestRunDispatchesUpdate(t *testing.T) {
	if err := run([]string{"update", "v0.5.0"}, io.Discard, io.Discard); err == nil || !strings.Contains(err.Error(), updateUsage) {
		t.Fatalf("extra argument: got %v, want an error with %q", err, updateUsage)
	}
	if err := run([]string{"update", "-h"}, io.Discard, io.Discard); !errors.Is(err, flag.ErrHelp) {
		t.Fatalf("-h: got %v, want flag.ErrHelp", err)
	}
}

// TestUsageListsTheSubcommands checks that the top-level usage names
// every subcommand.
func TestUsageListsTheSubcommands(t *testing.T) {
	if err := run(nil, io.Discard, io.Discard); err == nil || !strings.Contains(err.Error(), "up|serve|shared|test|allow|deny|approve|stop|restart|update|instructions|version") {
		t.Fatalf("got %v, want the usage listing every subcommand", err)
	}
}

// TestUpdateMessage checks the line update prints for each outcome.
func TestUpdateMessage(t *testing.T) {
	for _, tt := range []struct {
		name string
		res  update.Result
		want string
	}{
		{"up to date", update.Result{Current: "v0.5.0", Latest: "v0.5.0", Outcome: update.UpToDate}, "hostrunner: already up to date (v0.5.0)"},
		{"available", update.Result{Current: "v0.4.0", Latest: "v0.5.0", Outcome: update.Available}, "hostrunner: v0.5.0 available (current v0.4.0)"},
		{"updated", update.Result{Current: "v0.4.0", Latest: "v0.5.0", Outcome: update.Updated}, "hostrunner: updated v0.4.0 -> v0.5.0"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if got := updateMessage(tt.res); got != tt.want {
				t.Fatalf("got %q, want %q", got, tt.want)
			}
		})
	}
}

// With --dir, the session serves the approval socket beside that runtime
// directory alone.
func TestParseApproveServesTheRuntimeDirectorysApprovalSocket(t *testing.T) {
	got, err := parseApprove([]string{"--dir", "/run/user/1000/hostrunner/abc"}, xdgEnv, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if want := "/run/user/1000/hostrunner/abc.approval.sock"; got.Socket != want {
		t.Fatalf("socket %q, want %q", got.Socket, want)
	}
	if got.Root != "" {
		t.Fatalf("root %q: a session given --dir serves that daemon alone", got.Root)
	}
}

// Without --dir, the session lists the daemons under the runtime root,
// the current directory choosing the default.
func TestParseApproveListsTheDaemonsOfTheRuntimeRootWithoutADirectory(t *testing.T) {
	got, err := parseApprove(nil, xdgEnv, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	cwd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if got.Root != "/run/user/1000/hostrunner" || got.Cwd != cwd || got.Socket != "" {
		t.Fatalf("got %+v, want the runtime root and %s", got, cwd)
	}
	if _, err := parseApprove(nil, servingtest.NoEnv, io.Discard); !errors.Is(err, errNoRuntimeRoot) {
		t.Fatalf("got %v, want it to need a runtime root", err)
	}
	if _, err := parseApprove([]string{"--dir", "/d", "extra"}, xdgEnv, io.Discard); err == nil {
		t.Fatal("expected an error for an unexpected positional argument")
	}
}

// A session that adds a rule makes serve reread its rules file: the next
// arm, carrying the new file's digest, does not make the daemon step aside.
// The file was allowed before the session wrote it, so serve records an
// allow of the content written, with its own settings, in its allow store,
// for every runtime directory of the workspace whose allow covered the file
// written over: the next `up` of another such one, with its own settings,
// is allowed, while that of one allowed other content is not, and one of
// another rules file keeps its allow.
func TestServeRereadsItsRulesOnceARuleIsAdded(t *testing.T) {
	isolate(t)
	base := serveBase(t)
	socket := filepath.Join(base, "h.sock")
	loaded := []byte("rules:\n  - command: echo\n    args: any\n")
	if err := os.WriteFile(filepath.Join(base, "hostrun.yaml"), loaded, 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := prepareServe([]string{
		"--socket", socket, "--workspace", base, "--container-workspace", "/workspaces/app",
		"--rules-file", filepath.Join(base, "hostrun.yaml"), "--startup-timeout", "400ms", "--grace", "100ms",
		"--reread", "--poll-interval", "5ms", "--ask-timeout", "10m", "--request-timeout", "10s", "--mount-check",
	}, os.Getenv)
	if err != nil {
		t.Fatal(err)
	}
	store := allowStore(t)
	place := allow.Place{Workspace: cfg.Workspace, RuntimeDir: base} // the runtime directory serve's socket lies in
	allowed := allow.NewTarget(cfg.RulesFile, rules.ContentDigest(loaded), cfg.Settings.AllowedSettings())
	allowtest.Allow(t, store, place, allowed)
	elsewhereFile := filepath.Join(cfg.Workspace, "other.yaml")
	if err := os.WriteFile(elsewhereFile, loaded, 0o644); err != nil {
		t.Fatal(err)
	}
	// The other runtime directories of the workspace, by the flags their
	// `up` gets, the content their allow covers and whether their next `up`
	// is allowed once the rule is added.
	others := []struct {
		name, dir, rulesFile string
		flags                []string
		allowed              []byte
		upAllowed            bool
	}{
		{"other settings", "o", cfg.RulesFile, []string{"--grace", "1m"}, loaded, true},
		{"other content", "s", cfg.RulesFile, nil, []byte("rules: []\n"), false},
		{"another rules file", "e", elsewhereFile, nil, loaded, true},
	}
	upFlags := func(rulesFile string, flags []string) []string {
		return append([]string{"--rules-file", rulesFile}, flags...)
	}
	for _, o := range others {
		upAllowed := upSettings(t, cfg.Workspace, upFlags(o.rulesFile, o.flags)...)
		tg := allow.NewTarget(o.rulesFile, rules.ContentDigest(o.allowed), upAllowed)
		allowtest.Allow(t, store, allow.Place{Workspace: cfg.Workspace, RuntimeDir: runtimeDir(t, o.dir)}, tg)
	}
	approvalSocket := launch.ApprovalSocket(base)
	t.Cleanup(func() { os.Remove(approvalSocket) })
	startServe(t, cfg, socket)
	c, err := transport.Unix{Path: approvalSocket}.Dial(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if err := protocol.WriteJSON(c, protocol.FrameHello, protocol.Hello{Version: protocol.ApprovalVersion}); err != nil {
		t.Fatal(err)
	}
	if f, err := protocol.ReadFrame(c); err != nil || f.Type != protocol.FrameDaemonInfo {
		t.Fatalf("hello: frame %v, err %v", f.Type, err)
	}
	if err := protocol.WriteFrame(c, protocol.Frame{Type: protocol.FrameServe}); err != nil {
		t.Fatal(err)
	}
	if f, err := protocol.ReadFrame(c); err != nil || f.Type != protocol.FrameServing {
		t.Fatalf("serve: frame %v, err %v", f.Type, err)
	}
	added := []byte("rules:\n  - command: echo\n    args: any\n  - command: date\n    args: none\n")
	if err := os.WriteFile(cfg.RulesFile, added, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := protocol.WriteJSON(c, protocol.FrameReread, protocol.Reread{Rule: "date", Digest: rules.ContentDigest(added), WrittenOver: rules.ContentDigest(loaded)}); err != nil {
		t.Fatal(err)
	}
	f, err := protocol.ReadFrame(c)
	var res protocol.RereadResult
	if err != nil || f.Type != protocol.FrameRereadResult || protocol.DecodeJSON(f, &res) != nil {
		t.Fatalf("reread: frame %v, err %v", f.Type, err)
	}
	p, err := rules.Load(cfg.RulesFile)
	if err != nil {
		t.Fatal(err)
	}
	if res.Error != "" || res.Digest != p.Digest() {
		t.Fatalf("reread: got %+v, want the new file's digest %s", res, p.Digest())
	}
	scope := allow.Scope{Digest: p.Digest(), Settings: cfg.Settings.AllowedSettings()}
	if ok, err := store.Allowed(place, scope); err != nil || !ok {
		t.Fatalf("the store allows the file as written: %v, %v; want it allowed", ok, err)
	}
	for _, o := range others {
		err := upAllowCheckIn(t, runtimeDir(t, o.dir), cfg.Workspace, upFlags(o.rulesFile, o.flags)...)
		if _, notAllowed := errors.AsType[*launch.NotAllowedError](err); (o.upAllowed && err != nil) || (!o.upAllowed && !notAllowed) {
			t.Errorf("%s: the next up returned %v; want it allowed: %v", o.name, err, o.upAllowed)
		}
	}
	if stepAside := armServe(t, socket, p.Digest()); stepAside {
		t.Fatal("stepped aside for the rules it reread")
	}
}

// A hand edit not allowed records an allow request of the daemon's own
// rules file, digest and settings, so `hostrunner allow` allows what the
// daemon checks, though serve was given a setting `up` without flags does
// not resolve; the daemon then serves the edit.
func TestServeRecordsTheAllowRequestOfAHandEdit(t *testing.T) {
	base := serveBase(t)
	socket := filepath.Join(base, "h.sock")
	rulesFile := filepath.Join(base, ".devcontainer", "hostrunner-rules.yaml")
	if err := os.MkdirAll(filepath.Dir(rulesFile), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(rulesFile, []byte(servingtest.HandEditLoaded), 0o644); err != nil {
		t.Fatal(err)
	}
	getenv := servingtest.EnvOf(map[string]string{"XDG_DATA_HOME": t.TempDir()})
	cfg, err := prepareServe([]string{
		"--socket", socket, "--workspace", base, "--container-workspace", "/workspaces/app",
		"--grace", "1m", "--poll-interval", "10ms",
	}, getenv)
	if err != nil {
		t.Fatal(err)
	}
	startServe(t, cfg, socket)
	if err := os.WriteFile(rulesFile, []byte(servingtest.HandEdited), 0o644); err != nil {
		t.Fatal(err)
	}
	ac, err := parseAllow([]string{base}, getenv, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(cfg.PollInterval) {
		if _, ok, err := servingtest.PendingOf(ac.store, base, base); err != nil || ok {
			if err != nil {
				t.Fatal(err)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("no allow request recorded")
		}
	}
	if err := runAllow(ac, io.Discard); err != nil {
		t.Fatal(err)
	}
	waitServed(t, cfg, socket)
}

// serveBase returns a new directory for the workspace and the socket of a
// serve, short for the socket path limit, removed when the test ends.
func serveBase(t *testing.T) string {
	t.Helper()
	base, err := os.MkdirTemp("", "hrs")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(base) })
	return base
}

// startServe runs serving.Serve with cfg, listening on socket, in the
// background, and returns once its socket and its approval socket accept
// connections. The serve is stopped when the test ends.
func startServe(t *testing.T, cfg serving.Config, socket string) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	exited := make(chan struct{})
	go func() {
		defer close(exited)
		_ = serving.Serve(ctx, cfg, slog.New(slog.DiscardHandler), nil)
	}()
	t.Cleanup(func() {
		cancel()
		<-exited
	})
	for _, path := range []string{socket, launch.ApprovalSocket(filepath.Dir(socket))} {
		for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(5 * time.Millisecond) {
			if c, err := net.Dial("unix", path); err == nil {
				c.Close()
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("nothing listens on %s", path)
			}
		}
	}
}

// armServe arms the serve listening on socket with the config digest and
// returns whether it answers that it steps aside.
func armServe(t *testing.T, socket, digest string) bool {
	t.Helper()
	c, err := transport.Unix{Path: launch.ApprovalSocket(filepath.Dir(socket))}.Dial(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	arm := protocol.Arm{Version: protocol.Version, ConfigDigest: digest}
	if err := protocol.WriteJSON(c, protocol.FrameArm, arm); err != nil {
		t.Fatal(err)
	}
	f, err := protocol.ReadFrame(c)
	var reply protocol.Armed
	if err != nil || f.Type != protocol.FrameArmed || protocol.DecodeJSON(f, &reply) != nil {
		t.Fatalf("arm: frame %v, err %v", f.Type, err)
	}
	return reply.Restart
}

// waitServed runs `sh -c 'exit 3'` on the serve of cfg listening on socket
// until the edit allowing it is served, for 5 s at most.
func waitServed(t *testing.T, cfg serving.Config, socket string) {
	t.Helper()
	run := func() int {
		argv := []string{"sh", "-c", "exit 3"}
		return client.Run(context.Background(), transport.Unix{Path: socket}, argv, cfg.ContainerWorkspace,
			strings.NewReader(""), io.Discard, io.Discard)
	}
	for deadline := time.Now().Add(5 * time.Second); run() != 3; time.Sleep(cfg.PollInterval) {
		if time.Now().After(deadline) {
			t.Fatal("the edit allowed is not served")
		}
	}
}

// TestParseInstructions checks that --append takes an optional path,
// AGENTS.md by default, and that a path needs --append.
func TestParseInstructions(t *testing.T) {
	for _, tt := range []struct {
		name string
		args []string
		want instructionsConfig
	}{
		{"no flags", nil, instructionsConfig{}},
		{"append", []string{"--append"}, instructionsConfig{append: true, path: "AGENTS.md"}},
		{"append with path", []string{"--append", "docs/CLAUDE.md"}, instructionsConfig{append: true, path: "docs/CLAUDE.md"}},
		{"append before an end of flags", []string{"--append", "--"}, instructionsConfig{append: true, path: "AGENTS.md"}},
		{"append with a path starting with a dash", []string{"--append", "--", "-x.md"}, instructionsConfig{append: true, path: "-x.md"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got, err := parseInstructions(tt.args, io.Discard)
			if err != nil {
				t.Fatal(err)
			}
			if got != tt.want {
				t.Fatalf("got %+v, want %+v", got, tt.want)
			}
		})
	}
}

// TestParseInstructionsRejectsArguments checks that a path without
// --append and a second path are errors carrying the usage.
func TestParseInstructionsRejectsArguments(t *testing.T) {
	for _, args := range [][]string{
		{"AGENTS.md"},
		{"--append", "AGENTS.md", "CLAUDE.md"},
		{"AGENTS.md", "--append"},
		{"--append=false", "AGENTS.md"},
		{"--append", ""},
	} {
		if _, err := parseInstructions(args, io.Discard); err == nil || !strings.Contains(err.Error(), instructionsUsage) {
			t.Fatalf("%q: got %v, want an error with the usage", args, err)
		}
	}
}

// TestParseInstructionsHelpIsTheFlagHelp checks that -h is handled like
// the other subcommands' -h.
func TestParseInstructionsHelpIsTheFlagHelp(t *testing.T) {
	if _, err := parseInstructions([]string{"-h"}, io.Discard); !errors.Is(err, flag.ErrHelp) {
		t.Fatalf("got %v, want flag.ErrHelp", err)
	}
}

// TestRunInstructionsPrintsTheBlock checks that without --append the
// block is printed as is, so redirecting it equals --append.
func TestRunInstructionsPrintsTheBlock(t *testing.T) {
	var out strings.Builder
	if err := run([]string{"instructions"}, &out, io.Discard); err != nil {
		t.Fatal(err)
	}
	if out.String() != instructions.Block() {
		t.Fatalf("got %q, want the block", out.String())
	}
}

// TestRunInstructionsAppendsToAgentsMD checks that --append without a
// path writes AGENTS.md in the current directory and reports it.
func TestRunInstructionsAppendsToAgentsMD(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	if err := os.WriteFile("AGENTS.md", []byte("# Agents\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	var out strings.Builder
	if err := run([]string{"instructions", "--append"}, &out, io.Discard); err != nil {
		t.Fatal(err)
	}
	if want := "hostrunner: appended instructions to AGENTS.md\n"; out.String() != want {
		t.Fatalf("got %q, want %q", out.String(), want)
	}
	got, err := os.ReadFile(filepath.Join(dir, "AGENTS.md"))
	if err != nil {
		t.Fatal(err)
	}
	if want := string(instructions.Append([]byte("# Agents\n"))); string(got) != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}

// TestRunInstructionsAsksOnStderr checks that the question goes to
// stderr and the outcome line to stdout.
func TestRunInstructionsAsksOnStderr(t *testing.T) {
	path := filepath.Join(t.TempDir(), "AGENTS.md")
	if err := os.WriteFile(path, []byte(instructions.Block()), 0o644); err != nil {
		t.Fatal(err)
	}
	var stdout, stderr strings.Builder
	cfg := instructionsConfig{append: true, path: path}
	if err := runInstructions(cfg, strings.NewReader("c\n"), true, &stdout, &stderr); err != nil {
		t.Fatal(err)
	}
	if want := "hostrunner: " + path + " left unchanged\n"; stdout.String() != want {
		t.Fatalf("stdout: got %q, want %q", stdout.String(), want)
	}
	if !strings.HasPrefix(stderr.String(), path+" already has hostrunner instructions") {
		t.Fatalf("stderr: got %q, want the question", stderr.String())
	}
}

// TestRunInstructionsReportsErrors checks that a refusal comes back as the
// error and prints nothing.
func TestRunInstructionsReportsErrors(t *testing.T) {
	path := filepath.Join(t.TempDir(), "AGENTS.md")
	var stdout, stderr strings.Builder
	cfg := instructionsConfig{append: true, path: path}
	err := runInstructions(cfg, strings.NewReader(""), false, &stdout, &stderr)
	if want := path + " does not exist; run in a terminal to create it"; err == nil || err.Error() != want {
		t.Fatalf("got %v, want %q", err, want)
	}
	if stdout.Len() != 0 || stderr.Len() != 0 {
		t.Fatalf("printed %q and %q despite the error", stdout.String(), stderr.String())
	}
}

// TestInstructionsMessage checks the line --append prints for each
// outcome.
func TestInstructionsMessage(t *testing.T) {
	for _, tt := range []struct {
		outcome instructions.Outcome
		want    string
	}{
		{instructions.Created, "hostrunner: created AGENTS.md"},
		{instructions.Appended, "hostrunner: appended instructions to AGENTS.md"},
		{instructions.Replaced, "hostrunner: replaced instructions in AGENTS.md"},
		{instructions.Unchanged, "hostrunner: AGENTS.md left unchanged"},
	} {
		if got := instructionsMessage(tt.outcome, "AGENTS.md"); got != tt.want {
			t.Fatalf("outcome %v: got %q, want %q", tt.outcome, got, tt.want)
		}
	}
}

// TestIsTerminal checks that a pty is a terminal and that a pipe and a
// regular file, what stdin is when piped or redirected, are not.
func TestIsTerminal(t *testing.T) {
	t.Run("pty", func(t *testing.T) {
		pty, err := os.OpenFile("/dev/ptmx", os.O_RDWR, 0)
		if err != nil {
			t.Skipf("no pty: %v", err)
		}
		defer pty.Close()
		if !isTerminal(pty) {
			t.Fatal("a pty not reported as a terminal")
		}
	})
	t.Run("pipe", func(t *testing.T) {
		r, w, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		defer r.Close()
		defer w.Close()
		if isTerminal(r) {
			t.Fatal("a pipe reported as a terminal")
		}
	})
	t.Run("regular file", func(t *testing.T) {
		f, err := os.Create(filepath.Join(t.TempDir(), "in"))
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		if isTerminal(f) {
			t.Fatal("a regular file reported as a terminal")
		}
	})
}

func TestParseUpRestart(t *testing.T) {
	base := []string{"--dir", "/d", "--workspace", "/w", "--container-workspace", "/c"}
	for _, tt := range []struct {
		flags  []string
		answer stop.Answer
	}{
		{[]string{"--restart"}, stop.Ask},
		{[]string{"--restart", "--kill"}, stop.Kill},
		{[]string{"--restart", "--wait"}, stop.Wait},
	} {
		got, err := parseUp(
			append(base, tt.flags...),
			"/bin/hostrunner",
			servingtest.WithDataHome(servingtest.NoEnv),
			io.Discard,
		)
		if err != nil {
			t.Fatalf("%q: %v", tt.flags, err)
		}
		if !got.restart || got.answer != tt.answer {
			t.Errorf("%q: got restart %v, answer %v", tt.flags, got.restart, got.answer)
		}
	}
	for _, flags := range [][]string{{"--kill"}, {"--wait"}, {"--restart", "--kill", "--wait"}} {
		if _, err := parseUp(append(base, flags...), "/bin/hostrunner", servingtest.NoEnv, io.Discard); err == nil {
			t.Errorf("%q: expected a usage error", flags)
		}
	}
}

// `up --restart` gives the daemon it replaces up's stop timeout to close
// its sockets: one that never does fails the restart once that timeout,
// not the default, is over.
func TestUpRestartWaitsUpsStopTimeout(t *testing.T) {
	isolate(t)
	emptyStdin(t)
	ws, _ := devcontainerWith(t, allowRules, "hostrunner-rules.yaml")
	refuseUp(t, ws)
	if _, _, err := runAllowCmd(t, "allow", ws); err != nil {
		t.Fatal(err)
	}
	rd := runtimeDir(t, "a")
	if err := os.MkdirAll(rd, 0o700); err != nil {
		t.Fatal(err)
	}
	fakedaemon.ServeStuck(t, rd)
	err := run(
		[]string{
			"up", "--restart", "--stop-timeout", "200ms",
			"--dir", rd, "--workspace", ws, "--container-workspace", "/w",
		},
		io.Discard,
		io.Discard,
	)
	if err == nil || !strings.Contains(err.Error(), "the daemon did not stop within 200ms") {
		t.Fatalf("got %v, want the error of up's stop timeout, 200ms", err)
	}
}

// xdgVars are the variables of xdgEnv, a getenv with
// XDG_RUNTIME_DIR=/run/user/1000 alone.
var (
	xdgVars = map[string]string{"XDG_RUNTIME_DIR": "/run/user/1000"}
	xdgEnv  = servingtest.EnvOf(xdgVars)
)

func TestParseStop(t *testing.T) {
	cwd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	const stopTimeout = 10 * time.Second // the default
	// The unit directory of the user service manager, where up puts the
	// units of an activation socket.
	const unitDir = "/run/user/1000/systemd/user"
	for _, tt := range []struct {
		args []string
		want stop.Config
	}{
		{nil, stop.Config{
			Root:     "/run/user/1000/hostrunner",
			Cwd:      cwd,
			UnitDir:  unitDir,
			Commands: stop.Commands{StopTimeout: stopTimeout},
		}},
		{[]string{"--dir", "/run/user/1000/hostrunner/abc"}, stop.Config{
			Dir:      "/run/user/1000/hostrunner/abc",
			Cwd:      cwd,
			UnitDir:  unitDir,
			Commands: stop.Commands{StopTimeout: stopTimeout},
		}},
		{[]string{"--all"}, stop.Config{
			Root:     "/run/user/1000/hostrunner",
			All:      true,
			Cwd:      cwd,
			UnitDir:  unitDir,
			Commands: stop.Commands{StopTimeout: stopTimeout},
		}},
		{[]string{"--choose", "--kill"}, stop.Config{
			Root:     "/run/user/1000/hostrunner",
			Choose:   true,
			Cwd:      cwd,
			UnitDir:  unitDir,
			Commands: stop.Commands{Answer: stop.Kill, StopTimeout: stopTimeout},
		}},
		{[]string{"--wait"}, stop.Config{
			Root:     "/run/user/1000/hostrunner",
			Cwd:      cwd,
			UnitDir:  unitDir,
			Commands: stop.Commands{Answer: stop.Wait, StopTimeout: stopTimeout},
		}},
	} {
		got, err := parseStop("stop", tt.args, "/bin/hostrunner", xdgEnv, io.Discard)
		if err != nil {
			t.Fatalf("%q: %v", tt.args, err)
		}
		if got != tt.want {
			t.Errorf("%q: got %+v, want %+v", tt.args, got, tt.want)
		}
	}
}

func TestParseStopRejectsExclusiveFlags(t *testing.T) {
	t.Setenv("XDG_RUNTIME_DIR", "/run/user/1000") // run below reads the process environment
	for _, args := range [][]string{
		{"--dir", "/d", "--all"},
		{"--dir", "/d", "--choose"},
		{"--all", "--choose"},
		{"--kill", "--wait"},
		{"extra"},
	} {
		if _, err := parseStop("stop", args, "/bin/hostrunner", xdgEnv, io.Discard); err == nil {
			t.Errorf("%q: expected a usage error", args)
		}
	}
	if err := run([]string{"stop", "--all", "--choose"}, io.Discard, io.Discard); exitCode(err) != 1 {
		t.Errorf("a usage error exits %d, want 1", exitCode(err))
	}
}

// Without XDG_RUNTIME_DIR, stop needs a runtime root from a setting or a
// runtime directory.
func TestParseStopNeedsARuntimeRootWithoutDir(t *testing.T) {
	if _, err := parseStop(
		"stop",
		nil,
		"/bin/hostrunner",
		servingtest.NoEnv,
		io.Discard,
	); !errors.Is(err, errNoRuntimeRoot) {
		t.Fatalf("got %v, want it to need a runtime root or --dir", err)
	}
	// Nor is there a unit directory to find activation sockets in.
	if got, err := parseStop(
		"stop",
		[]string{"--dir", "/d"},
		"/bin/hostrunner",
		servingtest.NoEnv,
		io.Discard,
	); err != nil || got.UnitDir != "" {
		t.Fatalf("--dir: got the unit directory %q, %v; want none", got.UnitDir, err)
	}
	if got, err := parseStop(
		"stop",
		[]string{"--runtime-root", "/r"},
		"/bin/hostrunner",
		servingtest.NoEnv,
		io.Discard,
	); err != nil || got.Root != "/r" {
		t.Fatalf("--runtime-root: got %q, %v; want /r", got.Root, err)
	}
}

// stop, restart and approve hand the settings they resolve (the order of
// the sources is internal/settings' to test) to what they run: the
// runtime root to look for daemons under, for stop and restart the stop
// timeout, and for approve the number of tail lines. A flag comes first,
// then the variable, then the common part of the host settings file, by
// default the one under XDG_CONFIG_HOME; the workspace sections are not
// read.
func TestStopRestartAndApproveResolveTheirSettings(t *testing.T) {
	config := t.TempDir()
	if err := os.MkdirAll(filepath.Join(config, "hostrunner"), 0o700); err != nil {
		t.Fatal(err)
	}
	content := "runtime_root: /file/root\nstop_timeout: 1m\napprove_tail_lines: 5\ngrace: soon\nworkspaces:\n  /w:\n    grase: 1m\n"
	if err := os.WriteFile(filepath.Join(config, "hostrunner", "settings.yaml"), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	fromFile := map[string]string{"XDG_CONFIG_HOME": config}
	tests := []struct {
		name        string
		vars        map[string]string
		stopFlags   []string // for stop and restart
		rootFlags   []string // for approve
		root        string
		stopTimeout time.Duration
		tailLines   int
	}{
		{"the default host settings file", fromFile, nil, nil, "/file/root", time.Minute, 5},
		{"variables", map[string]string{"XDG_CONFIG_HOME": config, "HOSTRUNNER_RUNTIME_ROOT": "/var/root", "HOSTRUNNER_STOP_TIMEOUT": "2m", "HOSTRUNNER_APPROVE_TAIL_LINES": "7"}, nil, nil, "/var/root", 2 * time.Minute, 7},
		{"flags", fromFile, []string{"--runtime-root", "/flag/root", "--stop-timeout", "3m"}, []string{"--runtime-root", "/flag/root", "--approve-tail-lines", "0"}, "/flag/root", 3 * time.Minute, 0},
		{"the default", map[string]string{"XDG_RUNTIME_DIR": "/run/user/1000"}, []string{"--runtime-root", "/flag/root"}, []string{"--runtime-root", "/flag/root"}, "/flag/root", 10 * time.Second, 3},
	}
	for _, tt := range tests {
		for _, name := range []string{"stop", "restart"} {
			got, err := parseStop(
				name,
				tt.stopFlags,
				"/bin/hostrunner",
				servingtest.WithDataHome(servingtest.EnvOf(tt.vars)),
				io.Discard,
			)
			if err != nil || got.Root != tt.root || got.StopTimeout != tt.stopTimeout {
				t.Errorf("%s, %s: got %q and %v, %v; want %q and %v", name, tt.name, got.Root, got.StopTimeout, err, tt.root, tt.stopTimeout)
			}
		}
		got, err := parseApprove(tt.rootFlags, servingtest.EnvOf(tt.vars), io.Discard)
		if err != nil || got.Root != tt.root || got.TailLines != tt.tailLines {
			t.Errorf("approve, %s: got %q, tail lines %d, %v; want %q and %d", tt.name, got.Root, got.TailLines, err, tt.root, tt.tailLines)
		}
		withDir, err := parseApprove(append([]string{"--dir", "/d"}, tt.rootFlags...), servingtest.EnvOf(tt.vars), io.Discard)
		if err != nil || withDir.TailLines != tt.tailLines {
			t.Errorf("approve --dir, %s: got tail lines %d, %v; want %d", tt.name, withDir.TailLines, err, tt.tailLines)
		}
	}
	if _, err := parseApprove([]string{"--stop-timeout", "1m"}, xdgEnv, io.Discard); err == nil {
		t.Error("approve: got no error for --stop-timeout")
	}
}

// An invalid setting of stop, restart or approve fails the command, a
// flag's with the command's usage.
func TestStopRestartAndApproveRefuseInvalidSettings(t *testing.T) {
	withFile := func(content string) map[string]string {
		return map[string]string{"XDG_RUNTIME_DIR": "/run/user/1000", "HOSTRUNNER_SETTINGS": settingsFile(t, content)}
	}
	relative := withFile("runtime_root: rel\n")
	for _, tt := range []struct {
		name string
		vars map[string]string
		args []string
		want string
	}{
		{"relative variable", map[string]string{"XDG_RUNTIME_DIR": "/run/user/1000", "HOSTRUNNER_RUNTIME_ROOT": "rel"}, nil, `HOSTRUNNER_RUNTIME_ROOT: must be absolute, got "rel"`},
		{"relative in the file", relative, nil, "settings file " + relative["HOSTRUNNER_SETTINGS"] + `: runtime_root: must be absolute, got "rel"`},
		{"invalid variable", map[string]string{"XDG_RUNTIME_DIR": "/run/user/1000", "HOSTRUNNER_STOP_TIMEOUT": "soon"}, nil, `HOSTRUNNER_STOP_TIMEOUT: invalid duration "soon"`},
		{"invalid in the file", withFile("stop_timeout: soon\n"), nil, `stop_timeout: invalid duration "soon"`},
		{"zero flag", xdgVars, []string{"--stop-timeout", "0s"}, "--stop-timeout: must be positive; usage: hostrunner stop"},
		{"empty flag", xdgVars, []string{"--runtime-root", ""}, "--runtime-root: empty path; usage: hostrunner stop"},
	} {
		if _, err := parseStop("stop", tt.args, "/bin/hostrunner", servingtest.EnvOf(tt.vars), io.Discard); err == nil ||
			!strings.Contains(err.Error(), tt.want) {
			t.Errorf("stop, %s: got %v, want an error containing %q", tt.name, err, tt.want)
		}
	}
	for _, tt := range []struct {
		name string
		vars map[string]string
		args []string
		want string
	}{
		{"relative in the file", relative, nil, `runtime_root: must be absolute, got "rel"`},
		{"empty flag", xdgVars, []string{"--runtime-root", ""}, "--runtime-root: empty path; usage: hostrunner approve"},
		{"negative tail lines variable", map[string]string{"XDG_RUNTIME_DIR": "/run/user/1000", "HOSTRUNNER_APPROVE_TAIL_LINES": "-1"}, nil, "HOSTRUNNER_APPROVE_TAIL_LINES: must not be negative, got -1"},
		{"non-numeric tail lines variable", map[string]string{"XDG_RUNTIME_DIR": "/run/user/1000", "HOSTRUNNER_APPROVE_TAIL_LINES": "many"}, nil, `HOSTRUNNER_APPROVE_TAIL_LINES: invalid integer "many"`},
		{"negative tail lines in the file", withFile("approve_tail_lines: -1\n"), nil, "approve_tail_lines: must not be negative, got -1"},
		{"non-numeric tail lines in the file", withFile("approve_tail_lines: many\n"), nil, `approve_tail_lines: invalid integer "many"`},
		{"negative tail lines flag", xdgVars, []string{"--approve-tail-lines", "-1"}, "--approve-tail-lines: must not be negative; usage: hostrunner approve"},
		{"non-numeric tail lines flag", xdgVars, []string{"--approve-tail-lines", "many"}, `invalid value "many" for flag -approve-tail-lines`},
		{"hex tail lines flag", xdgVars, []string{"--approve-tail-lines", "0x10"}, `invalid value "0x10" for flag -approve-tail-lines: parse error`},
	} {
		if _, err := parseApprove(tt.args, servingtest.EnvOf(tt.vars), io.Discard); err == nil ||
			!strings.Contains(err.Error(), tt.want) {
			t.Errorf("approve, %s: got %v, want an error containing %q", tt.name, err, tt.want)
		}
	}
}

func TestParseRestartStartsTheInstalledHostrunner(t *testing.T) {
	got, err := parseStop(
		"restart",
		[]string{"--all"},
		"/home/u/.local/bin/hostrunner",
		servingtest.WithDataHome(xdgEnv),
		io.Discard,
	)
	if err != nil {
		t.Fatal(err)
	}
	if got.Restart == nil || got.Restart.Daemon != "/home/u/.local/bin/hostrunner" || got.Restart.Client != "/home/u/.local/bin/hostrun" || got.Restart.Settings == nil {
		t.Fatalf("got %+v, want the installed hostrunner and hostrun, and the settings resolved", got.Restart)
	}
	if stopped, _ := parseStop("stop", nil, "/bin/hostrunner", xdgEnv, io.Discard); stopped.Restart != nil {
		t.Fatal("stop restarts")
	}
}

// restart checks the new daemon's rules and settings in the allow store
// up checks, the one allow.Open opens; with no place to keep an allow
// there is nothing to check against, which is an error of restart, not of
// stop.
func TestParseRestartFindsTheAllowStore(t *testing.T) {
	got, err := parseStop(
		"restart",
		[]string{"--all"},
		"/bin/hostrunner",
		servingtest.EnvOf(map[string]string{"XDG_RUNTIME_DIR": "/run/user/1000", "HOME": "/home/u"}),
		io.Discard,
	)
	if want := "/home/u/.local/share/hostrunner/allow"; err != nil || got.Restart == nil || got.Restart.Allows.Dir != want {
		t.Fatalf("got %+v, %v; want the allow store %q", got.Restart, err, want)
	}
	if _, err := parseStop("restart", []string{"--all"}, "/bin/hostrunner", xdgEnv, io.Discard); err == nil || !strings.Contains(err.Error(), "XDG_DATA_HOME") {
		t.Fatalf("got %v, want an error naming XDG_DATA_HOME", err)
	}
	if _, err := parseStop("stop", []string{"--all"}, "/bin/hostrunner", xdgEnv, io.Discard); err != nil {
		t.Fatalf("stop: %v", err)
	}
}

// restart resolves the new daemon's settings for the old daemon's
// workspace as up would, from restart's flags, the environment getenv
// reads and the settings files: their section for that workspace and the
// workspace settings file apply, and ready_timeout too; its own
// settings stay apart.
func TestParseRestartResolvesTheNewDaemonsSettings(t *testing.T) {
	ws := t.TempDir()
	host := settingsFile(t, "stop_timeout: 1m\ngrace: 2m\nworkspaces:\n  "+ws+":\n    poll_interval: 3s\n")
	wsFile := settingsFile(t, "ask_timeout: 4m\n")
	vars := map[string]string{"XDG_RUNTIME_DIR": "/run/user/1000", "HOSTRUNNER_SETTINGS": host, "HOSTRUNNER_READY_TIMEOUT": "5s"}
	got, err := parseStop(
		"restart",
		[]string{"--workspace-settings", wsFile, "--rules-file", "/r/hostrun.yaml"},
		"/bin/hostrunner",
		servingtest.WithDataHome(servingtest.EnvOf(vars)),
		io.Discard,
	)
	if err != nil {
		t.Fatal(err)
	}
	if got.StopTimeout != time.Minute {
		t.Errorf("stop timeout %v, want 1m", got.StopTimeout)
	}
	s, err := got.Restart.Settings(ws, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		name      string
		got, want any
	}{
		{"rules file (flag)", s.RulesFile, "/r/hostrun.yaml"},
		{"ready timeout (variable)", s.ReadyTimeout, 5 * time.Second},
		{"ask timeout (workspace settings file)", s.AskTimeout, 4 * time.Minute},
		{"poll interval (workspace section)", s.PollInterval, 3 * time.Second},
		{"grace (common part)", s.Grace, 2 * time.Minute},
	} {
		if c.got != c.want {
			t.Errorf("%s: got %v, want %v", c.name, c.got, c.want)
		}
	}
}

// restart keeps the container selector the running daemon reports, over
// the settings files and variables, unless its own flag of a selector
// key, which --all allows, replaces that key.
func TestParseRestartKeepsTheRunningDaemonsSelector(t *testing.T) {
	ws := t.TempDir()
	const id = "0123456789abcdefghijklmnopqrstuv0123456789abcdefghij"
	vars := map[string]string{"XDG_RUNTIME_DIR": "/run/user/1000", "HOSTRUNNER_CONFIG_FILE": "/v/devcontainer.json"}
	got, err := parseStop(
		"restart",
		[]string{"--all", "--devcontainer-id", id},
		"/bin/hostrunner",
		servingtest.WithDataHome(servingtest.EnvOf(vars)),
		io.Discard,
	)
	if err != nil {
		t.Fatal(err)
	}
	running := map[string]string{"id_label": `["app=web"]`, "devcontainer_id": strings.Repeat("v", 52)}
	s, err := got.Restart.Settings(ws, running)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(s.IDLabels, []string{"app=web"}) || s.ConfigFile != "" || s.DevcontainerID != id {
		t.Fatalf("got id labels %q, config file %q, devcontainer id %q; want [app=web], none, %s", s.IDLabels, s.ConfigFile, s.DevcontainerID, id)
	}
}

// The path flags of the new daemon name the files of one workspace, so
// restart refuses them with --all, which restarts the daemons of every
// workspace.
func TestParseRestartRefusesTheDaemonsPathFlagsWithAll(t *testing.T) {
	for _, flagName := range []string{"rules-file", "config", "workspace-settings"} {
		_, err := parseStop("restart", []string{"--all", "--" + flagName, "/r/file.yaml"}, "/bin/hostrunner", xdgEnv, io.Discard)
		if want := "--" + flagName + " and --all exclude each other"; err == nil || !strings.Contains(err.Error(), want) || !strings.Contains(err.Error(), "usage: hostrunner restart") {
			t.Errorf("--%s: got %v, want %q with the usage", flagName, err, want)
		}
	}
	if _, err := parseStop(
		"restart",
		[]string{"--choose", "--rules-file", "/r/file.yaml"},
		"/bin/hostrunner",
		servingtest.WithDataHome(xdgEnv),
		io.Discard,
	); err != nil {
		t.Errorf("--choose, which restarts one daemon: %v", err)
	}
}

// stop has no flag of a new daemon's settings.
func TestParseStopRefusesTheRulesFileFlag(t *testing.T) {
	if _, err := parseStop("stop", []string{"--rules-file", "/r/hostrun.yaml"}, "/bin/hostrunner", xdgEnv, io.Discard); err == nil {
		t.Fatal("got no error for --rules-file")
	}
}

// A path flag of the new daemon that cannot be applied is a usage error
// of restart.
func TestParseRestartRefusesAnEmptyConfig(t *testing.T) {
	_, err := parseStop("restart", []string{"--config", ""}, "/bin/hostrunner", xdgEnv, io.Discard)
	if err == nil || !strings.Contains(err.Error(), "--config: empty path; usage: hostrunner restart") {
		t.Fatalf("got %v, want the flag error with the usage", err)
	}
}

// An invalid daemon setting does not fail restart's own parsing: it is
// found when the new daemon's settings are resolved, named with its
// source.
func TestParseRestartFindsAnInvalidDaemonSettingForTheNewDaemon(t *testing.T) {
	bad := settingsFile(t, "grace: soon\n")
	badEnv := servingtest.EnvOf(map[string]string{"XDG_RUNTIME_DIR": "/run/user/1000", "HOSTRUNNER_SETTINGS": bad})
	got, err := parseStop("restart", nil, "/bin/hostrunner", servingtest.WithDataHome(badEnv), io.Discard)
	if err != nil {
		t.Fatalf("parse: %v; want the setting found only for the new daemon", err)
	}
	if _, err := got.Restart.Settings(t.TempDir(), nil); err == nil || !strings.Contains(err.Error(), "settings file "+bad+`: grace: invalid duration "soon"`) {
		t.Fatalf("got %v, want the invalid setting named with its source", err)
	}
}

func TestParseStopHelpIsTheFlagHelp(t *testing.T) {
	for _, name := range []string{"stop", "restart"} {
		if _, err := parseStop(name, []string{"-h"}, "/bin/hostrunner", xdgEnv, io.Discard); !errors.Is(err, flag.ErrHelp) {
			t.Errorf("%s: got %v, want flag.ErrHelp", name, err)
		}
	}
}
