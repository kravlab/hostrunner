package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/kravlab/hostrunner/internal/daemon"
	"github.com/kravlab/hostrunner/internal/mountns"
	"github.com/kravlab/hostrunner/internal/protocol"
	"github.com/kravlab/hostrunner/internal/selector"
	"github.com/kravlab/hostrunner/internal/watch"
	"github.com/kravlab/hostrunner/internal/watch/watchtest"
)

// sameAlways is a mount namespace comparison that says every two processes
// share one.
func sameAlways(int, int) (bool, error) { return true, nil }

// sameNever is a mount namespace comparison that says no two processes
// share one.
func sameNever(int, int) (bool, error) { return false, nil }

// TestArmedContainerOf checks that armedContainerOf returns the ID of the
// first armed container whose init process shares the mount namespace of
// a process, skipping those without one.
func TestArmedContainerOf(t *testing.T) {
	self := os.Getpid()
	tests := []struct {
		name   string
		armed  []watch.Container
		same   func(a, b int) (bool, error)
		wantID string
	}{
		{
			name:   "the process's own on the real proc",
			armed:  []watch.Container{{ID: "self", Pid: self}},
			same:   mountns.Same,
			wantID: "self",
		},
		{
			name:   "a container without an init process skipped",
			armed:  []watch.Container{{ID: "stopped"}, {ID: "self", Pid: self}},
			same:   sameAlways,
			wantID: "self",
		},
		{
			name:   "the first match",
			armed:  []watch.Container{{ID: "first", Pid: self}, {ID: "second", Pid: self}},
			same:   sameAlways,
			wantID: "first",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			id, err := armedContainerOf(self, tt.armed, tt.same)
			if err != nil || id != tt.wantID {
				t.Fatalf("got %q, %v; want %s", id, err, tt.wantID)
			}
		})
	}
}

// TestArmedContainerOfFailsWithoutAMatch checks that armedContainerOf
// fails when it finds no armed container the process shares the mount
// namespace of.
func TestArmedContainerOfFailsWithoutAMatch(t *testing.T) {
	self := os.Getpid()
	errCompare := errors.New("cannot compare")
	tests := []struct {
		name  string
		armed []watch.Container
		same  func(a, b int) (bool, error)
		cause error // what the error wraps; nil: anything
	}{
		{
			name: "no armed container",
			same: sameAlways,
		},
		{
			name:  "no container shares it",
			armed: []watch.Container{{ID: "a", Pid: self}, {ID: "b", Pid: self}},
			same:  sameNever,
		},
		{
			name:  "every comparison failing",
			armed: []watch.Container{{ID: "a", Pid: self}, {ID: "b", Pid: self}},
			same:  func(int, int) (bool, error) { return false, errCompare },
			cause: errCompare,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			id, err := armedContainerOf(self, tt.armed, tt.same)
			if err == nil {
				t.Fatalf("got %q, nil; want an error", id)
			}
			if tt.cause != nil && !errors.Is(err, tt.cause) {
				t.Fatalf("got %v; want it to wrap %v", err, tt.cause)
			}
		})
	}
}

// TestDaemonWarning checks that daemonWarning gives the daemon a watcher's
// warning with its text, marked as the several-configs warning when it is
// one.
func TestDaemonWarning(t *testing.T) {
	containers := []watch.WarnedContainer{
		{ID: "a", Name: "app", ConfigFile: "/srv/app/.devcontainer/a.json", DevcontainerID: "x"},
		{ID: "b"},
	}
	tests := []struct {
		name    string
		warning watch.Warning
		want    daemon.Warning
	}{
		{
			name:    "several configs",
			warning: watch.Warning{Kind: watch.WarningSeveralConfigs, Containers: containers},
			want: daemon.Warning{
				Text: `the armed containers belong to more than one devcontainer config and no container selector is set: ` +
					`container a "app" (config file /srv/app/.devcontainer/a.json), container b (no config file label); ` +
					`--config-file or --devcontainer-id on hostrunner up selects one config`,
				SeveralConfigs: true,
			},
		},
		{
			name:    "picks nothing",
			warning: watch.Warning{Kind: watch.WarningPicksNothing, Containers: containers[:1]},
			want: daemon.Warning{
				Text: `the container selector picks none of the workspace's containers: ` +
					`container a "app" (config file /srv/app/.devcontainer/a.json) with devcontainer id x; ` +
					`the daemon keeps waiting for a container it picks`,
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := daemonWarning(tt.warning); got != tt.want {
				t.Fatalf("got %+v, want %+v", got, tt.want)
			}
		})
	}
}

// TestWireDiagnosticsSetsTheWarnedCallbackAndItsOptions checks that
// wireDiagnostics sets the watcher's Warned callback, and only it, and
// returns the options of the warnings and of the requester.
func TestWireDiagnosticsSetsTheWarnedCallbackAndItsOptions(t *testing.T) {
	var wc watch.Config
	opts, bind := wireDiagnostics(&wc)
	if len(opts) != 2 {
		t.Fatalf("got %d options, want the warnings' and the requester's", len(opts))
	}
	if wc.Warned == nil {
		t.Fatal("the watcher's Warned callback is unset, want it set")
	}
	if wc.Attached != nil || wc.Armed != nil {
		t.Fatal("the mount check's callbacks are set, want them unset")
	}
	if bind == nil {
		t.Fatal("bind is nil")
	}
}

// TestWireWatchWiresTheDiagnosticsWhateverTheMountCheck checks that
// wireWatch sets the watcher's Warned callback and returns the options of
// the diagnostics with the mount check on and off, and the mount check's
// callbacks and option only with it on.
func TestWireWatchWiresTheDiagnosticsWhateverTheMountCheck(t *testing.T) {
	for _, mountCheck := range []bool{false, true} {
		t.Run(fmt.Sprintf("mount check %v", mountCheck), func(t *testing.T) {
			cfg := mountCheckConfig(t)
			cfg.MountCheck = mountCheck
			var wc watch.Config
			opts, bind := wireWatch(cfg, &wc)
			wantOpts := 2 // the warnings' and the requester's
			if mountCheck {
				wantOpts++ // the live check's
			}
			if len(opts) != wantOpts {
				t.Fatalf("got %d options, want %d", len(opts), wantOpts)
			}
			if wc.Warned == nil {
				t.Fatal("the watcher's Warned callback is unset, want it set")
			}
			if gotSet := wc.Attached != nil && wc.Armed != nil; gotSet != mountCheck {
				t.Fatalf("the mount check's callbacks set: %v, want %v", gotSet, mountCheck)
			}
			if bind == nil {
				t.Fatal("bind is nil")
			}
		})
	}
}

// The start of the several-configs warning, as an approval session shows
// it.
const severalConfigsWarning = "the armed containers belong to more than one devcontainer config and no container selector is set: "

// startTwoConfigs runs serve --watch of cfg over a runtime whose workspace
// has the containers of two devcontainer configs, no container selector
// set: "one", named app-one, which mounts the workspace's .devcontainer
// writable, and "two", named app-two, which mounts it read-only. An
// approval session serves the daemon before they start; startTwoConfigs
// returns it once it has been shown the several-configs warning.
func startTwoConfigs(t *testing.T, cfg serveConfig) *humanSession {
	t.Helper()
	rt := &watchtest.Runtime{}
	startServe(t, cfg, rt)
	s := startHumanSession(t, cfg)
	containers := []struct {
		id, name string
		mounts   []watch.Mount
	}{
		{"one", "app-one", []watch.Mount{workspaceMount(cfg)}},
		{"two", "app-two", []watch.Mount{workspaceMount(cfg), readOnlyDevcontainer(cfg)}},
	}
	for _, c := range containers {
		rt.SetName(c.id, c.name)
		rt.SetLabels(c.id, map[string]string{
			selector.LocalFolderLabel: cfg.workspace,
			selector.ConfigFileLabel:  filepath.Join(cfg.workspace, ".devcontainer", c.id, "devcontainer.json"),
		})
		rt.SetMounts(c.id, c.mounts...)
		rt.Start(c.id)
	}
	s.waitFor(t, severalConfigsWarning)
	return s
}

// With watch, the approval session serving the daemon is shown the warning
// that the armed containers belong to two devcontainer configs while no
// container selector is set, naming each, whether or not the mount check
// is on.
func TestServeWatchShowsTheSessionTheSeveralConfigsWarning(t *testing.T) {
	for _, mountCheck := range []bool{true, false} {
		t.Run(fmt.Sprintf("mount check %v", mountCheck), func(t *testing.T) {
			cfg := mountCheckConfig(t)
			cfg.MountCheck = mountCheck
			s := startTwoConfigs(t, cfg)
			out := s.out.String()
			for _, want := range []string{`container one "app-one"`, `container two "app-two"`} {
				if !strings.Contains(out, want) {
					t.Errorf("the session's warning does not name %s:\n%s", want, out)
				}
			}
		})
	}
}

// While the several-configs warning holds, a request refused because an
// armed container can write the config is refused with 126 naming that
// container by name, not by a host path, and saying that another
// devcontainer config's container is armed and how to select one.
func TestServeWatchRefusalSaysAnotherConfigsContainerIsArmed(t *testing.T) {
	cfg := mountCheckConfig(t)
	startTwoConfigs(t, cfg)
	code, stderr := runOnceChecked(t, cfg, "true")
	if code != protocol.ExitRejected || !strings.Contains(stderr, `"app-one"`) {
		t.Fatalf("got %d, %q; want %d naming app-one", code, stderr, protocol.ExitRejected)
	}
	if want := "another devcontainer config's container is armed: --config-file or --devcontainer-id on hostrunner up selects one config"; !strings.Contains(stderr, want) {
		t.Errorf("the refusal %q does not say %q", stderr, want)
	}
	if strings.Contains(stderr, cfg.workspace) {
		t.Errorf("the refusal %q names the host workspace %s", stderr, cfg.workspace)
	}
}
