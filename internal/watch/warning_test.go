package watch_test

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/kravlab/hostrunner/internal/watch"
	"github.com/kravlab/hostrunner/internal/watch/watchtest"
)

func TestDescribeContainerNamesIDNameAndConfigFile(t *testing.T) {
	for _, tc := range []struct {
		name, containerName, configFile, want string
	}{
		{"name and config file", "app-1", "/w/.devcontainer/devcontainer.json", `container c1 "app-1" (config file /w/.devcontainer/devcontainer.json)`},
		{"no config file label", "app-1", "", `container c1 "app-1" (no config file label)`},
		{"no name", "", "/w/.devcontainer/devcontainer.json", `container c1 (config file /w/.devcontainer/devcontainer.json)`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := watch.DescribeContainer("c1", tc.containerName, tc.configFile); got != tc.want {
				t.Fatalf("got %q; want %q", got, tc.want)
			}
		})
	}
}

func TestSeveralConfigsWarningTextNamesEachContainer(t *testing.T) {
	w := watch.Warning{Kind: watch.WarningSeveralConfigs, Containers: []watch.WarnedContainer{
		{ID: "c1", Name: "app-1", ConfigFile: "/w/.devcontainer/devcontainer.json"},
		{ID: "c2"},
	}}
	want := `the armed containers belong to more than one devcontainer config and no container selector is set: ` +
		`container c1 "app-1" (config file /w/.devcontainer/devcontainer.json), container c2 (no config file label); ` +
		`--config-file or --devcontainer-id on hostrunner up selects one config`
	if got := w.Text(); got != want {
		t.Fatalf("got %q;\nwant %q", got, want)
	}
}

func TestPicksNothingWarningTextNamesEachContainerWithItsDevcontainerID(t *testing.T) {
	w := watch.Warning{Kind: watch.WarningPicksNothing, Containers: []watch.WarnedContainer{
		{ID: "c1", Name: "app-1", ConfigFile: "/w/.devcontainer/devcontainer.json", DevcontainerID: "id1"},
		{ID: "c2", DevcontainerID: "id2"},
	}}
	want := `the container selector picks none of the workspace's containers: ` +
		`container c1 "app-1" (config file /w/.devcontainer/devcontainer.json) with devcontainer id id1, ` +
		`container c2 (no config file label) with devcontainer id id2; ` +
		`the daemon keeps waiting for a container it picks`
	if got := w.Text(); got != want {
		t.Fatalf("got %q;\nwant %q", got, want)
	}
}

// warnRecorder collects what Config.Warned is called with.
type warnRecorder struct {
	mu       sync.Mutex
	warnings []watch.Warning
	armedAt  []time.Time // the arm of each call
}

func (r *warnRecorder) warned(armedAt time.Time, w watch.Warning) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.warnings = append(r.warnings, w)
	r.armedAt = append(r.armedAt, armedAt)
}

func (r *warnRecorder) snapshot() []watch.Warning {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.warnings)
}

// loggedWarning is one warning a warnLog recorded.
type loggedWarning struct {
	msg, workspace string
}

// warnLog is a slog handler that records the warnings logged through it.
type warnLog struct {
	mu       sync.Mutex
	warnings []loggedWarning
}

func (h *warnLog) Enabled(context.Context, slog.Level) bool { return true }

func (h *warnLog) Handle(_ context.Context, r slog.Record) error {
	if r.Level != slog.LevelWarn {
		return nil
	}
	lw := loggedWarning{msg: r.Message}
	r.Attrs(func(a slog.Attr) bool {
		if a.Key == "workspace" {
			lw.workspace = a.Value.String()
		}
		return true
	})
	h.mu.Lock()
	defer h.mu.Unlock()
	h.warnings = append(h.warnings, lw)
	return nil
}

func (h *warnLog) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h *warnLog) WithGroup(string) slog.Handler      { return h }

func (h *warnLog) snapshot() []loggedWarning {
	h.mu.Lock()
	defer h.mu.Unlock()
	return slices.Clone(h.warnings)
}

// startWarnWatcher runs a watcher with cfg over rt whose warnings it
// records, through Config.Warned and its log.
func startWarnWatcher(ctx context.Context, cfg watch.Config, rt watch.Runtime) (*watch.Watcher, <-chan error, *warnRecorder, *warnLog) {
	rec, log := &warnRecorder{}, &warnLog{}
	cfg.Warned = rec.warned
	w, done := startWatcherWith(ctx, cfg, slog.New(log), rt)
	return w, done, rec, log
}

// expectOneWarning fails unless rec and log hold exactly want, once, after
// a few more polls, and Warnings returns it.
func expectOneWarning(t *testing.T, w *watch.Watcher, rec *warnRecorder, log *warnLog, want watch.Warning) {
	t.Helper()
	eventually(t, func() bool { return len(rec.snapshot()) > 0 }, "Config.Warned was not called")
	time.Sleep(5 * testConfig.PollInterval)
	if got := rec.snapshot(); len(got) != 1 || !sameWarning(got[0], want) {
		t.Fatalf("Config.Warned got %+v; want once %+v", got, want)
	}
	wantLog := loggedWarning{msg: want.Text(), workspace: testConfig.Workspace}
	if got := log.snapshot(); !slices.Equal(got, []loggedWarning{wantLog}) {
		t.Fatalf("logged warnings %+v; want once %+v", got, wantLog)
	}
	if got := w.Warnings(); len(got) != 1 || !sameWarning(got[0], want) {
		t.Fatalf("Warnings got %+v; want %+v", got, want)
	}
}

func sameWarning(a, b watch.Warning) bool {
	return a.Kind == b.Kind && slices.Equal(a.Containers, b.Containers)
}

// Without a selector, containers of two configs started after the arm are
// warned of once, by Config.Warned and the log, and Warnings returns it.
func TestTwoConfigsWithoutSelectorAreWarnedOfOnce(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	rt := &watchtest.Runtime{}
	rt.SetLabels("own", configLabels("/home/u/app", appConfig))
	rt.SetName("own", "app-own-1")
	rt.SetLabels("other", configLabels("/home/u/app", otherConfig))
	rt.SetName("other", "app-other-1")
	w, _, rec, log := startWarnWatcher(ctx, testConfig, rt)
	rt.Start("own")
	rt.Start("other")
	expectOneWarning(t, w, rec, log, watch.Warning{Kind: watch.WarningSeveralConfigs, Containers: []watch.WarnedContainer{
		{ID: "own", Name: "app-own-1", ConfigFile: appConfig},
		{ID: "other", Name: "app-other-1", ConfigFile: otherConfig},
	}})
}

// A warning carries the time of the arm it was given for, both as
// Config.Warned gets it and as Warnings returns it.
func TestWarningCarriesTheArmTimeItWasWarnedFor(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	rt := &watchtest.Runtime{}
	rt.SetLabels("own", configLabels("/home/u/app", appConfig))
	rt.SetLabels("other", configLabels("/home/u/app", otherConfig))
	w, _, rec, _ := startWarnWatcher(ctx, testConfig, rt)
	rt.Start("own")
	rt.Start("other")
	eventually(t, func() bool { return len(rec.snapshot()) > 0 }, "Config.Warned was not called")

	rec.mu.Lock()
	armedAt, warned := rec.armedAt[0], rec.warnings[0]
	rec.mu.Unlock()
	if armedAt.IsZero() {
		t.Fatal("Config.Warned got a zero arm time")
	}
	if !warned.ArmedAt.Equal(armedAt) {
		t.Fatalf("Config.Warned warning ArmedAt = %v; want the arm time %v", warned.ArmedAt, armedAt)
	}
	got := w.Warnings()
	if len(got) != 1 || !got[0].ArmedAt.Equal(armedAt) {
		t.Fatalf("Warnings = %+v; want one with ArmedAt %v", got, armedAt)
	}
}

// A container without the devcontainer.config_file label belongs to a
// config other than a labelled container's.
func TestUnlabelledAndLabelledConfigsAreWarnedOf(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	rt := &watchtest.Runtime{}
	rt.SetLabels("unlabelled", map[string]string{"devcontainer.local_folder": "/home/u/app"})
	rt.SetLabels("own", configLabels("/home/u/app", appConfig))
	w, _, rec, log := startWarnWatcher(ctx, testConfig, rt)
	rt.Start("unlabelled")
	rt.Start("own")
	expectOneWarning(t, w, rec, log, watch.Warning{Kind: watch.WarningSeveralConfigs, Containers: []watch.WarnedContainer{
		{ID: "unlabelled"},
		{ID: "own", ConfigFile: appConfig},
	}})
}

// expectNoWarning fails if rec, log or Warnings hold any warning after a
// few more polls.
func expectNoWarning(t *testing.T, w *watch.Watcher, rec *warnRecorder, log *warnLog) {
	t.Helper()
	time.Sleep(5 * testConfig.PollInterval)
	if got := rec.snapshot(); len(got) != 0 {
		t.Fatalf("Config.Warned got %+v; want no call", got)
	}
	if got := log.snapshot(); len(got) != 0 {
		t.Fatalf("logged warnings %+v; want none", got)
	}
	if got := w.Warnings(); got != nil {
		t.Fatalf("Warnings got %+v; want nil", got)
	}
}

// Containers of one config are not warned of.
func TestContainersOfOneConfigAreNotWarnedOf(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	rt := &watchtest.Runtime{}
	rt.SetLabels("app", configLabels("/home/u/app", appConfig))
	rt.SetLabels("sidecar", configLabels("/home/u/app", appConfig))
	attached := &attachRecorder{}
	cfg := testConfig
	cfg.Attached = attached.attached
	w, _, rec, log := startWarnWatcher(ctx, cfg, rt)
	rt.Start("app")
	rt.Start("sidecar")
	eventually(t, func() bool { return lastArmed(attached, "app", "sidecar") }, "app and sidecar were not both armed")
	expectNoWarning(t, w, rec, log)
}

// With a selector setting, armed containers of two configs are not warned
// of: the setting chose them. An id label of the local folder alone picks
// both configs' containers.
func TestTwoConfigsWithASelectorAreNotWarnedOf(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	rt := &watchtest.Runtime{}
	rt.SetLabels("own", configLabels("/home/u/app", appConfig))
	rt.SetLabels("other", configLabels("/home/u/app", otherConfig))
	attached := &attachRecorder{}
	cfg := testConfig
	cfg.Selector = newSelector(t, "/home/u/app", []string{"devcontainer.local_folder=/home/u/app"}, "", "")
	cfg.Attached = attached.attached
	w, _, rec, log := startWarnWatcher(ctx, cfg, rt)
	rt.Start("own")
	rt.Start("other")
	eventually(t, func() bool { return lastArmed(attached, "own", "other") }, "own and other were not both armed")
	expectNoWarning(t, w, rec, log)
}

// The warning comes once per arm: a third config's container that joins
// the arm brings no other; a new arm clears Warnings, and its attach to
// containers of two configs warns again.
func TestSeveralConfigsAreWarnedOfOncePerArm(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	rt := &watchtest.Runtime{}
	rt.SetLabels("own", configLabels("/home/u/app", appConfig))
	rt.SetLabels("other", configLabels("/home/u/app", otherConfig))
	rt.SetLabels("third", configLabels("/home/u/app", "/home/u/app/.devcontainer/third/devcontainer.json"))
	rt.SetLabels("own2", configLabels("/home/u/app", appConfig))
	rt.SetLabels("other2", configLabels("/home/u/app", otherConfig))
	attached := &attachRecorder{}
	cfg := testConfig
	cfg.Attached = attached.attached
	w, _, rec, log := startWarnWatcher(ctx, cfg, rt)
	rt.Start("own")
	rt.Start("other")
	eventually(t, func() bool { return len(rec.snapshot()) == 1 }, "the two configs were not warned of")

	rt.Start("third")
	eventually(t, func() bool { return lastArmed(attached, "own", "other", "third") }, "third did not join the arm")
	time.Sleep(5 * testConfig.PollInterval)
	if n := len(rec.snapshot()); n != 1 {
		t.Fatalf("Config.Warned called %d times; want once: a join in the same arm does not warn again", n)
	}
	if n := len(log.snapshot()); n != 1 {
		t.Fatalf("%d warnings logged; want one: a join in the same arm does not warn again", n)
	}

	if err := w.Arm(); err != nil {
		t.Fatal(err)
	}
	if got := w.Warnings(); got != nil {
		t.Fatalf("Warnings right after an arm got %+v; want nil", got)
	}
	rt.Start("own2")
	rt.Start("other2")
	eventually(t, func() bool { return len(rec.snapshot()) == 2 }, "the new arm's two configs were not warned of")
	want := watch.Warning{Kind: watch.WarningSeveralConfigs, Containers: []watch.WarnedContainer{
		{ID: "own2", ConfigFile: appConfig},
		{ID: "other2", ConfigFile: otherConfig},
	}}
	if got := rec.snapshot()[1]; !sameWarning(got, want) {
		t.Fatalf("Config.Warned for the new arm got %+v; want %+v", got, want)
	}
	if got := w.Warnings(); len(got) != 1 || !sameWarning(got[0], want) {
		t.Fatalf("Warnings after the new arm got %+v; want only %+v", got, want)
	}
}

// Armed is not attached before the attach, and returns the armed
// containers, with the pids the runtime reported, after it.
func TestArmedReturnsTheArmedContainersOfTheAttach(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	rt := &watchtest.Runtime{}
	attached := &attachRecorder{}
	cfg := testConfig
	cfg.Attached = attached.attached
	w, _ := startWatcherWith(ctx, cfg, nil, rt)
	time.Sleep(3 * testConfig.PollInterval) // polls find no armed container
	if got, err := w.Armed(); !errors.Is(err, watch.ErrNotAttached) {
		t.Fatalf("Armed before the attach got %+v, %v; want %v", got, err, watch.ErrNotAttached)
	}

	rt.Start("a")
	rt.Start("b")
	eventually(t, func() bool { return lastArmed(attached, "a", "b") }, "a and b were not both armed")
	reported := attached.snapshot()[attached.count()-1]
	got, err := w.Armed()
	if err != nil {
		t.Fatalf("Armed: %v", err)
	}
	if !slices.Equal(ids(got), []string{"a", "b"}) || got[0].Pid != reported[0].Pid || got[1].Pid != reported[1].Pid || got[0].Pid == 0 {
		t.Fatalf("Armed got %+v; want a and b with the pids Attached got, %d and %d", got, reported[0].Pid, reported[1].Pid)
	}
}

// picksNothingConfig returns testConfig with a selector that picks the
// containers of otherConfig only, and a startup timeout long enough that
// the watcher still waits well after the grace.
func picksNothingConfig(t *testing.T) watch.Config {
	t.Helper()
	cfg := testConfig
	cfg.Selector = newSelector(t, "/home/u/app", nil, otherConfig, "")
	cfg.StartupTimeout = 5 * time.Second
	return cfg
}

// A selector that picks none of the workspace's containers is warned of a
// grace after the arm, naming each with its devcontainer id; the watcher
// keeps waiting and attaches to a container it picks once one starts.
func TestSelectorPickingNothingIsWarnedOfAndTheWatcherKeepsWaiting(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	rt := &watchtest.Runtime{}
	rt.SetLabels("own", configLabels("/home/u/app", appConfig))
	rt.SetName("own", "app-own-1")
	rt.SetLabels("other", configLabels("/home/u/app", otherConfig))
	rt.Start("own")
	w, done, rec, log := startWarnWatcher(ctx, picksNothingConfig(t), rt)
	expectOneWarning(t, w, rec, log, watch.Warning{Kind: watch.WarningPicksNothing, Containers: []watch.WarnedContainer{
		{ID: "own", Name: "app-own-1", ConfigFile: appConfig, DevcontainerID: appFolderConfigID},
	}})
	expectRunning(t, done, 0, "after the warning")
	if got, err := w.Armed(); !errors.Is(err, watch.ErrNotAttached) {
		t.Fatalf("Armed after the warning got %+v, %v; want %v", got, err, watch.ErrNotAttached)
	}

	rt.Start("other")
	eventually(t, func() bool {
		got, err := w.Armed()
		return err == nil && slices.Equal(ids(got), []string{"other"})
	}, "the watcher did not attach to the container its selector picks")
}

// The selector picking nothing is not warned of before Grace has passed
// since the arm, only after.
func TestSelectorPickingNothingIsNotWarnedOfBeforeTheGrace(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	rt := &watchtest.Runtime{}
	rt.SetLabels("own", configLabels("/home/u/app", appConfig))
	rt.Start("own")
	cfg := picksNothingConfig(t)
	cfg.Grace = 400 * time.Millisecond // 80 polls
	start := time.Now()                // the arm comes later
	_, _, rec, _ := startWarnWatcher(ctx, cfg, rt)
	for time.Since(start) < cfg.Grace*3/4 {
		if got := rec.snapshot(); len(got) != 0 {
			t.Fatalf("Config.Warned got %+v %v after the arm; want no call before the grace of %v", got, time.Since(start), cfg.Grace)
		}
		time.Sleep(time.Millisecond)
	}
	eventually(t, func() bool { return len(rec.snapshot()) == 1 }, "the selector picking nothing was not warned of after the grace")
}

// While the workspace has no container, the selector picking nothing is
// not warned of, past the grace too; a workspace container that appears
// later in the arm is warned of, once.
func TestSelectorPickingNothingIsWarnedOfOnlyOnceTheWorkspaceHasAContainer(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	rt := &watchtest.Runtime{}
	rt.SetLabels("own", configLabels("/home/u/app", appConfig))
	cfg := picksNothingConfig(t)
	start := time.Now()
	w, _, rec, log := startWarnWatcher(ctx, cfg, rt)
	time.Sleep(cfg.Grace - time.Since(start))
	expectNoWarning(t, w, rec, log)

	rt.Start("own")
	expectOneWarning(t, w, rec, log, watch.Warning{Kind: watch.WarningPicksNothing, Containers: []watch.WarnedContainer{
		{ID: "own", ConfigFile: appConfig, DevcontainerID: appFolderConfigID},
	}})
}

// Without a selector setting, nothing being picked is not warned of: the
// default selector picks every container of the workspace.
func TestDefaultSelectorPickingNothingIsNotWarnedOf(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	rt := &watchtest.Runtime{}
	cfg := testConfig
	cfg.StartupTimeout = 5 * time.Second
	start := time.Now()
	w, _, rec, log := startWarnWatcher(ctx, cfg, rt)
	time.Sleep(cfg.Grace - time.Since(start))
	expectNoWarning(t, w, rec, log)
}

// The selector picking nothing is warned of once per arm, however many
// polls find it so; a new arm clears Warnings and warns again after its
// own grace.
func TestSelectorPickingNothingIsWarnedOfOncePerArm(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	rt := &watchtest.Runtime{}
	rt.SetLabels("own", configLabels("/home/u/app", appConfig))
	rt.Start("own")
	w, _, rec, log := startWarnWatcher(ctx, picksNothingConfig(t), rt)
	want := watch.Warning{Kind: watch.WarningPicksNothing, Containers: []watch.WarnedContainer{
		{ID: "own", ConfigFile: appConfig, DevcontainerID: appFolderConfigID},
	}}
	expectOneWarning(t, w, rec, log, want)

	if err := w.Arm(); err != nil {
		t.Fatal(err)
	}
	if got := w.Warnings(); got != nil {
		t.Fatalf("Warnings right after an arm got %+v; want nil", got)
	}
	eventually(t, func() bool { return len(rec.snapshot()) == 2 }, "the new arm did not warn again")
	time.Sleep(5 * testConfig.PollInterval)
	if got := rec.snapshot(); len(got) != 2 || !sameWarning(got[1], want) {
		t.Fatalf("Config.Warned got %+v; want %+v once more for the new arm", got, want)
	}
	if got := w.Warnings(); len(got) != 1 || !sameWarning(got[0], want) {
		t.Fatalf("Warnings after the new arm got %+v; want only %+v", got, want)
	}
}
