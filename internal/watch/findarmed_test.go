package watch_test

import (
	"context"
	"errors"
	"log/slog"
	"maps"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/kravlab/hostrunner/internal/selector"
	"github.com/kravlab/hostrunner/internal/watch"
	"github.com/kravlab/hostrunner/internal/watch/watchtest"
)

// findConfig is the config of the one-shot lookups: only the fields
// FindArmed reads are set.
var findConfig = watch.Config{Workspace: "/home/u/app", QueryTimeout: 20 * time.Millisecond}

// findArmed runs watch.FindArmed with findConfig over runtimes for the arm
// at armedAt.
func findArmed(armedAt time.Time, runtimes ...watch.Runtime) ([]watch.Container, error) {
	return watch.FindArmed(context.Background(), runtimes, findConfig, armedAt, slog.New(slog.DiscardHandler))
}

// liveOf returns the IDs of containers, in order, each with the paths of its
// live mount table, or with "no live table" when it has none.
func liveOf(containers []watch.Container) map[string][]string {
	out := make(map[string][]string, len(containers))
	for _, c := range containers {
		if c.Live == nil {
			out[c.ID] = []string{"no live table"}
			continue
		}
		var paths []string
		for _, p := range c.Live.Points {
			paths = append(paths, p.Path)
		}
		out[c.ID] = paths
	}
	return out
}

func TestFindArmedReturnsTheRunningContainersStartedAfterTheArmWithTheirLiveMountTables(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		rt := &watchtest.Runtime{}
		rt.Start("old")
		time.Sleep(time.Second)
		armedAt := time.Now()
		time.Sleep(time.Second)
		rt.SetMountTable("new", watch.MountPoint{Path: "/"}, watch.MountPoint{Path: "/workspaces/app"})
		rt.Start("new")

		armed, err := findArmed(armedAt, rt)
		if err != nil {
			t.Fatalf("FindArmed: %v", err)
		}
		want := map[string][]string{"new": {"/", "/workspaces/app"}}
		if got := liveOf(armed); !maps.EqualFunc(got, want, slices.Equal) {
			t.Fatalf("armed = %v, want %v", got, want)
		}
	})
}

func TestFindArmedTakesAStoppedContainerStartedAfterTheArmOverTheOnesFromBefore(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		rt := &watchtest.Runtime{}
		rt.Start("old")
		time.Sleep(time.Second)
		armedAt := time.Now()
		time.Sleep(time.Second)
		rt.Start("rebuilt")
		rt.Stop("rebuilt")

		armed, err := findArmed(armedAt, rt)
		if !errors.Is(err, watch.ErrNoArmedContainer) {
			t.Fatalf("FindArmed = %v, %v; want ErrNoArmedContainer", liveOf(armed), err)
		}
	})
}

func TestFindArmedTakesTheRunningContainersFromBeforeTheArmWhenNoneStartedAfterIt(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		rt := &watchtest.Runtime{}
		rt.SetMountTable("running", watch.MountPoint{Path: "/"})
		rt.Start("running")
		rt.Start("stopped")
		rt.Stop("stopped")
		time.Sleep(time.Second)
		armedAt := time.Now()

		armed, err := findArmed(armedAt, rt)
		if err != nil {
			t.Fatalf("FindArmed: %v", err)
		}
		want := map[string][]string{"running": {"/"}}
		if got := liveOf(armed); !maps.EqualFunc(got, want, slices.Equal) {
			t.Fatalf("armed = %v, want %v", got, want)
		}
	})
}

func TestFindArmedNeverArmsAStoppedContainerFromBeforeTheArm(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		rt := &watchtest.Runtime{}
		rt.Start("stopped")
		rt.Stop("stopped")
		time.Sleep(time.Second)
		armedAt := time.Now()

		armed, err := findArmed(armedAt, rt)
		if !errors.Is(err, watch.ErrNoArmedContainer) {
			t.Fatalf("FindArmed = %v, %v; want ErrNoArmedContainer", liveOf(armed), err)
		}
	})
}

func TestFindArmedReturnsARestartingArmedContainerWithErrNoProcessID(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		rt := &watchtest.Runtime{}
		armedAt := time.Now()
		time.Sleep(time.Second)
		rt.Start("app")
		rt.Restarting("app")

		armed, err := findArmed(armedAt, rt)
		if err != nil {
			t.Fatalf("FindArmed: %v", err)
		}
		if len(armed) != 1 || armed[0].ID != "app" || armed[0].Live == nil ||
			!errors.Is(armed[0].Live.Err, watch.ErrNoProcessID) {
			t.Fatalf("armed = %+v, want app with ErrNoProcessID as its Live.Err", armed)
		}
	})
}

// stopsOnRead is a watchtest.Runtime whose container id stops just before
// the first read of a mount table, as one that stops between its
// inspection and the read.
type stopsOnRead struct {
	*watchtest.Runtime
	id      string
	stopped bool
}

func (r *stopsOnRead) MountTable(ctx context.Context, pid int) ([]watch.MountPoint, error) {
	if !r.stopped {
		r.stopped = true
		r.Stop(r.id)
	}
	return r.Runtime.MountTable(ctx, pid)
}

func TestFindArmedLeavesOutAnArmedContainerThatStoppedBeforeItsTableWasRead(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		rt := &stopsOnRead{Runtime: &watchtest.Runtime{}, id: "app"}
		armedAt := time.Now()
		time.Sleep(time.Second)
		rt.Start("app")

		armed, err := findArmed(armedAt, rt)
		if !errors.Is(err, watch.ErrNoArmedContainer) {
			t.Fatalf("FindArmed = %v, %v; want ErrNoArmedContainer", liveOf(armed), err)
		}
	})
}

func TestFindArmedFailsWhenNoRuntimeAnswers(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		rt := &watchtest.Runtime{}
		armedAt := time.Now()
		time.Sleep(time.Second)
		rt.Start("app")
		rt.Fail(true)

		armed, err := findArmed(armedAt, rt, hangingRuntime{})
		if err == nil || errors.Is(err, watch.ErrNoArmedContainer) {
			t.Fatalf("FindArmed = %v, %v; want why no runtime answered", liveOf(armed), err)
		}
	})
}

func TestFindArmedReportsNoArmedContainerWhenThereIsNoContainer(t *testing.T) {
	armed, err := findArmed(time.Now(), &watchtest.Runtime{})
	if !errors.Is(err, watch.ErrNoArmedContainer) {
		t.Fatalf("FindArmed = %v, %v; want ErrNoArmedContainer", liveOf(armed), err)
	}
}

func TestFindArmedIgnoresTheContainersOfAnotherWorkspace(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		rt := &watchtest.Runtime{}
		rt.SetLabels("app", map[string]string{selector.LocalFolderLabel: "/home/u/app"})
		rt.SetLabels("other", map[string]string{selector.LocalFolderLabel: "/home/u/other"})
		rt.SetMountTable("app", watch.MountPoint{Path: "/"})
		rt.Start("app")
		time.Sleep(time.Second)
		armedAt := time.Now()
		time.Sleep(time.Second)
		rt.Start("other")

		armed, err := findArmed(armedAt, rt)
		if err != nil {
			t.Fatalf("FindArmed: %v", err)
		}
		want := map[string][]string{"app": {"/"}}
		if got := liveOf(armed); !maps.EqualFunc(got, want, slices.Equal) {
			t.Fatalf("armed = %v, want %v", got, want)
		}
	})
}

func TestFindArmedIgnoresTheContainersTheConfiguredSelectorDoesNotPick(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		rt := &watchtest.Runtime{}
		rt.SetLabels("own", configLabels("/home/u/app", appConfig))
		rt.SetLabels("other", configLabels("/home/u/app", otherConfig))
		rt.SetMountTable("own", watch.MountPoint{Path: "/"})
		rt.Start("own")
		time.Sleep(time.Second)
		armedAt := time.Now()
		time.Sleep(time.Second)
		rt.Start("other")
		cfg := findConfig
		cfg.Selector = newSelector(t, "/home/u/app", nil, appConfig, "")

		armed, err := watch.FindArmed(context.Background(), []watch.Runtime{rt}, cfg, armedAt, slog.New(slog.DiscardHandler))
		if err != nil {
			t.Fatalf("FindArmed: %v", err)
		}
		want := map[string][]string{"own": {"/"}}
		if got := liveOf(armed); !maps.EqualFunc(got, want, slices.Equal) {
			t.Fatalf("armed = %v, want %v", got, want)
		}
	})
}
