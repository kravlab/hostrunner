package serving

import (
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/kravlab/hostrunner/internal/allow"
	"github.com/kravlab/hostrunner/internal/daemon"
	"github.com/kravlab/hostrunner/internal/serving/servingtest"
	"github.com/kravlab/hostrunner/internal/settings"
)

func TestParseServeAcceptsAllFlags(t *testing.T) {
	got, err := parseServe(
		[]string{"--socket", "/run/h.sock", "--workspace", "/home/u/app", "--container-workspace", "/workspaces/app"},
		servingtest.WithDataHome(servingtest.NoEnv),
		io.Discard,
	)
	if err != nil {
		t.Fatal(err)
	}
	want := Config{
		socket:            "/run/h.sock",
		WorkspaceFlags:    WorkspaceFlags{Workspace: "/home/u/app", ContainerWorkspace: "/workspaces/app"},
		workspaceSettings: "/home/u/app/.devcontainer/hostrunner.yaml",
		allows:            allow.Store{Dir: "/data/hostrunner/allow"},
		runsIn:            settings.ProcessOwn,
		environment:       daemon.ProcessEnvironment(),
		Settings: servingtest.Tuned(
			"/home/u/app/.devcontainer/hostrunner-rules.yaml",
			30*time.Minute,
			15*time.Second,
			true,
		),
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v, want %+v", got, want)
	}
}

func TestParseServeAcceptsWatchSettings(t *testing.T) {
	got, err := parseServe([]string{
		"--socket", "/run/h.sock", "--workspace", "/w", "--container-workspace", "/c",
		"--watch", "--startup-timeout", "5m", "--grace", "3s",
	}, servingtest.WithDataHome(servingtest.NoEnv), io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if !got.watch || got.StartupTimeout != 5*time.Minute || got.Grace != 3*time.Second {
		t.Fatalf("got %+v, want watch with 5m startup timeout and 3s grace", got)
	}
}

func TestParseServeRequiresEveryFlag(t *testing.T) {
	full := map[string]string{
		"--socket":              "/run/h.sock",
		"--workspace":           "/home/u/app",
		"--container-workspace": "/workspaces/app",
	}
	for missing := range full {
		var args []string
		for flag, value := range full {
			if flag != missing {
				args = append(args, flag, value)
			}
		}
		if _, err := parseServe(args, servingtest.NoEnv, io.Discard); err == nil {
			t.Errorf("expected an error when %s is missing", missing)
		}
	}
}

func TestParseServeRejectsPositionalArguments(t *testing.T) {
	args := []string{"--socket", "/run/h.sock", "--workspace", "/w", "--container-workspace", "/c", "extra"}
	if _, err := parseServe(args, servingtest.NoEnv, io.Discard); err == nil {
		t.Fatal("expected an error for an unexpected positional argument")
	}
}

// The allow store serve checks a hand edit in is the one allow.Open
// opens; with no place to keep an allow there is nothing to check
// against, which is an error.
func TestParseServeFindsTheAllowStore(t *testing.T) {
	args := []string{"--socket", "/run/h.sock", "--workspace", "/w", "--container-workspace", "/c"}
	got, err := parseServe(args, servingtest.EnvOf(map[string]string{"HOME": "/home/u"}), io.Discard)
	if want := "/home/u/.local/share/hostrunner/allow"; err != nil || got.allows.Dir != want {
		t.Fatalf("got %q, %v; want %q", got.allows.Dir, err, want)
	}
	if _, err := parseServe(args, servingtest.NoEnv, io.Discard); err == nil ||
		!strings.Contains(err.Error(), "XDG_DATA_HOME") {
		t.Fatalf("got %v, want an error naming XDG_DATA_HOME", err)
	}
}

func TestParseServeAcceptsConfigPath(t *testing.T) {
	for _, name := range []string{"--rules-file", "--config"} {
		got, err := parseServe(
			[]string{"--socket", "/s", "--workspace", "/w", "--container-workspace", "/c", name, "/etc/rules.yaml"},
			servingtest.WithDataHome(servingtest.NoEnv),
			io.Discard,
		)
		if err != nil {
			t.Fatal(err)
		}
		if got.RulesFile != "/etc/rules.yaml" {
			t.Fatalf("%s: rules file %q, want /etc/rules.yaml", name, got.RulesFile)
		}
	}
}

// serve names the workspace settings file it reads, absolute, the same
// one up names (see TestUpNamesTheWorkspaceSettingsFile in cmd/hostrunner),
// and protects it in its mount check, whether or not it exists.
func TestServeNamesTheWorkspaceSettingsFile(t *testing.T) {
	ws, cwd := t.TempDir(), t.TempDir()
	t.Chdir(cwd)
	tests := []struct {
		name  string
		flags []string
		vars  map[string]string
		want  string
	}{
		{"default", nil, nil, filepath.Join(ws, ".devcontainer", "hostrunner.yaml")},
		{"HOSTRUNNER_WORKSPACE_SETTINGS", nil, map[string]string{"HOSTRUNNER_WORKSPACE_SETTINGS": "var.yaml"},
			filepath.Join(ws, "var.yaml")},
		{"--workspace-settings", []string{"--workspace-settings", "flag.yaml"},
			map[string]string{"HOSTRUNNER_WORKSPACE_SETTINGS": "var.yaml"}, filepath.Join(cwd, "flag.yaml")},
	}
	for _, named := range []string{filepath.Join(ws, "var.yaml"), filepath.Join(cwd, "flag.yaml")} {
		if err := os.WriteFile(named, nil, 0o600); err != nil { // a named file must exist
			t.Fatal(err)
		}
	}
	for _, tt := range tests {
		args := append([]string{"--socket", "/run/h.sock", "--workspace", ws, "--container-workspace", "/c"}, tt.flags...)
		sv, err := parseServe(args, servingtest.WithDataHome(servingtest.EnvOf(tt.vars)), io.Discard)
		if err != nil || sv.workspaceSettings != tt.want {
			t.Errorf("serve, %s: got %q, %v; want %q", tt.name, sv.workspaceSettings, err, tt.want)
		}
	}
}
