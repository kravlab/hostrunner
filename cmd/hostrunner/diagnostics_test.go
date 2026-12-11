package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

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

// samePid is a mount namespace comparison that says two processes share
// one when they are the same.
func samePid(a, b int) (bool, error) { return a == b, nil }

// TestIdentifyPeerAsksForTheCurrentProcessesWhenTheArmedPidIsStale checks
// that identifyPeer identifies a peer whose container's recorded process is
// gone, as the watcher's inspection of the armed containers again reports
// it, and that it does not call it when the recorded containers already
// match.
func TestIdentifyPeerAsksForTheCurrentProcessesWhenTheArmedPidIsStale(t *testing.T) {
	const peer = 222
	tests := []struct {
		name        string
		armed       []watch.Container
		wantID      string
		wantCurrent int
	}{
		{
			name:        "a recorded pid that is stale",
			armed:       []watch.Container{{ID: "restarted", Pid: 111}},
			wantID:      "restarted",
			wantCurrent: 1,
		},
		{
			name:        "a recorded container without a pid",
			armed:       []watch.Container{{ID: "restarted"}},
			wantID:      "restarted",
			wantCurrent: 1,
		},
		{
			name:        "a recorded pid that matches",
			armed:       []watch.Container{{ID: "restarted", Pid: peer}},
			wantID:      "restarted",
			wantCurrent: 0,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var asked int
			armed := func() ([]watch.Container, error) { return tt.armed, nil }
			current := func(context.Context) ([]watch.Container, error) {
				asked++
				return []watch.Container{{ID: "restarted", Pid: peer}}, nil
			}
			id, err := identifyPeer(t.Context(), peer, armed, current, samePid)
			if err != nil || id != tt.wantID {
				t.Fatalf("got %q, %v; want %s", id, err, tt.wantID)
			}
			if asked != tt.wantCurrent {
				t.Fatalf("the inspection again called %d times, want %d", asked, tt.wantCurrent)
			}
		})
	}
}

// TestIdentifyPeerFails checks that identifyPeer fails when the recorded
// containers and the current ones both share no mount namespace with the peer
// (asking for the current ones once), when the containers are not attached
// (without asking), and when the inspection again fails, wrapping its error.
func TestIdentifyPeerFails(t *testing.T) {
	const peer = 222
	errCurrent := errors.New("no runtime answers")
	stale := []watch.Container{{ID: "other", Pid: 111}}
	tests := []struct {
		name        string
		armed       func() ([]watch.Container, error)
		current     func(context.Context) ([]watch.Container, error)
		cause       error  // what the error wraps; nil: anything
		wantText    string // what the error says; "": anything
		wantCurrent int
	}{
		{
			name:        "no container shares it",
			armed:       func() ([]watch.Container, error) { return stale, nil },
			current:     func(context.Context) ([]watch.Container, error) { return stale, nil },
			wantText:    "shares the mount namespace of no armed container",
			wantCurrent: 1,
		},
		{
			name:        "the inspection again failing",
			armed:       func() ([]watch.Container, error) { return stale, nil },
			current:     func(context.Context) ([]watch.Container, error) { return nil, errCurrent },
			cause:       errCurrent,
			wantCurrent: 1,
		},
		{
			name:    "not attached",
			armed:   func() ([]watch.Container, error) { return nil, watch.ErrNotAttached },
			current: func(context.Context) ([]watch.Container, error) { return nil, watch.ErrNotAttached },
			cause:   watch.ErrNotAttached,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var asked int
			current := func(ctx context.Context) ([]watch.Container, error) {
				asked++
				return tt.current(ctx)
			}
			id, err := identifyPeer(t.Context(), peer, tt.armed, current, samePid)
			if err == nil {
				t.Fatalf("got %q, nil; want an error", id)
			}
			if tt.cause != nil && !errors.Is(err, tt.cause) {
				t.Fatalf("got %v; want it to wrap %v", err, tt.cause)
			}
			if !strings.Contains(err.Error(), tt.wantText) {
				t.Fatalf("got %v; want it to say %q", err, tt.wantText)
			}
			if asked != tt.wantCurrent {
				t.Fatalf("the inspection again called %d times, want %d", asked, tt.wantCurrent)
			}
		})
	}
}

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

// pidRuntime is a fake runtime whose running containers all have the init
// process pid, whatever pid the fake gave them, so that a test can make an
// armed container's process one that really exists, or one that cannot.
// Its mount tables are empty.
type pidRuntime struct {
	*watchtest.Runtime
	pid int
}

// Containers lists the containers of the embedded runtime, each running
// one with the init process pid.
func (r pidRuntime) Containers(ctx context.Context, filter selector.LabelFilter) ([]watch.Container, error) {
	containers, err := r.Runtime.Containers(ctx, filter)
	for i := range containers {
		if containers[i].Running {
			containers[i].Pid = r.pid
		}
	}
	return containers, err
}

// MountTable returns an empty table: the process pid is not a container's
// init process in the fake.
func (pidRuntime) MountTable(context.Context, int) ([]watch.MountPoint, error) { return nil, nil }

// ProcessExists reports whether pid is the init process of the runtime.
func (r pidRuntime) ProcessExists(pid int) bool { return pid == r.pid }

// unattachedWatcher returns a watcher over a runtime with the running
// container "app" whose init process is pid. Nothing arms it yet, so it
// has not attached.
func unattachedWatcher(t *testing.T, pid int) *watch.Watcher {
	t.Helper()
	rt := &watchtest.Runtime{}
	rt.Start("app")
	return watch.New([]watch.Runtime{pidRuntime{rt, pid}}, watch.Config{
		PollInterval: 10 * time.Millisecond, QueryTimeout: time.Second, StartupTimeout: time.Hour, Grace: time.Second,
	}, slog.New(slog.DiscardHandler))
}

// attachedWatcher returns the watcher of unattachedWatcher, armed and run
// until it has attached the container "app". It runs until the test ends.
func attachedWatcher(t *testing.T, pid int) *watch.Watcher {
	t.Helper()
	w := unattachedWatcher(t, pid)
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = w.Run(ctx)
	}()
	t.Cleanup(func() {
		cancel()
		<-done
	})
	if err := w.Arm(); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(10 * time.Second)
	for {
		if _, err := w.Armed(); err == nil {
			return w
		}
		if time.Now().After(deadline) {
			t.Fatal("the watcher did not attach the container")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// acceptedConn returns the server side of a connection that this process
// makes to a unix socket it listens on, whose peer, as the kernel tells it,
// is this process.
func acceptedConn(t *testing.T) net.Conn {
	t.Helper()
	l, err := net.Listen("unix", filepath.Join(t.TempDir(), "s.sock"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	client, err := net.Dial("unix", l.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { client.Close() })
	conn, err := l.Accept()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	return conn
}

// TestIdentifyRequesterIdentifiesThePeerOfARealSocket checks that
// identifyRequester returns the ID of the armed container whose init
// process is the peer of a real unix socket connection, which the kernel
// tells it is this process, on the real /proc.
func TestIdentifyRequesterIdentifiesThePeerOfARealSocket(t *testing.T) {
	w := attachedWatcher(t, os.Getpid())

	id, err := identifyRequester(t.Context(), acceptedConn(t), w)

	if err != nil || id != "app" {
		t.Fatalf("got %q, %v; want app", id, err)
	}
}

// TestIdentifyRequesterFails checks that identifyRequester identifies no
// requester, with an error, when the watcher has not attached (the error
// is watch.ErrNotAttached) and when the armed container's init process
// does not exist, so that no process shares the peer's mount namespace.
func TestIdentifyRequesterFails(t *testing.T) {
	const noSuchPid = 1 << 30 // above any pid_max
	tests := []struct {
		name    string
		watcher *watch.Watcher
		wantErr error // nil: any error
	}{
		{"before the latest arm attached", unattachedWatcher(t, os.Getpid()), watch.ErrNotAttached},
		{"an init process that does not exist", attachedWatcher(t, noSuchPid), nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			id, err := identifyRequester(t.Context(), acceptedConn(t), tt.watcher)

			if err == nil || id != "" {
				t.Fatalf("got %q, %v; want no ID and an error", id, err)
			}
			if tt.wantErr != nil && !errors.Is(err, tt.wantErr) {
				t.Fatalf("got error %v, want %v", err, tt.wantErr)
			}
		})
	}
}

// TestDaemonWarning checks that daemonWarning gives the daemon a watcher's
// warning with its text, the kind the daemon knows it by and the time of
// the arm it is for.
func TestDaemonWarning(t *testing.T) {
	armedAt := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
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
			warning: watch.Warning{Kind: watch.WarningSeveralConfigs, ArmedAt: armedAt, Containers: containers},
			want: daemon.Warning{
				Text: `the armed containers belong to more than one devcontainer config and no container selector is set: ` +
					`container a "app" (config file /srv/app/.devcontainer/a.json), container b (no config file label); ` +
					`--config-file or --devcontainer-id on hostrunner up selects one config`,
				Kind:    watch.WarningSeveralConfigs,
				ArmedAt: armedAt,
			},
		},
		{
			name:    "picks nothing",
			warning: watch.Warning{Kind: watch.WarningPicksNothing, ArmedAt: armedAt, Containers: containers[:1]},
			want: daemon.Warning{
				Text: `the container selector picks none of the workspace's containers: ` +
					`container a "app" (config file /srv/app/.devcontainer/a.json) with devcontainer id x; ` +
					`the daemon keeps waiting for a container it picks`,
				Kind:    watch.WarningPicksNothing,
				ArmedAt: armedAt,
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
