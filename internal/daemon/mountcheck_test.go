package daemon_test

import (
	"context"
	"testing"
	"time"

	"github.com/kravlab/hostrunner/internal/daemon"
	"github.com/kravlab/hostrunner/internal/mountcheck"
	"github.com/kravlab/hostrunner/internal/rules"
)

// The daemon's hello names the failing container of a failed mount check
// by its ID, name and config file (protocol.DaemonInfo.MountCheckFailed).
func TestDaemonInfoNamesTheContainerOfAFailedMountCheck(t *testing.T) {
	var srv *daemon.Server
	passes := func(context.Context) (daemon.MountRequirementsCheck, error) {
		return func([]rules.MountRequirement) error { return nil }, nil
	}
	socket := serveApprovals(t, daemon.WithMountCheck("turn it off", passes), func(s *daemon.Server) { srv = s })
	srv.MountChecked(time.Time{}, &mountcheck.WritableError{
		Container: "c0ffee", Name: "app-1", ConfigFile: "/host/app/.devcontainer/devcontainer.json",
		Path: "/host/app/.devcontainer", Source: "/host/app", ContainerPath: "/workspaces/app/.devcontainer",
	})

	got := helloOn(t, socket).MountCheckFailed

	const want = `container c0ffee "app-1" (config file /host/app/.devcontainer/devcontainer.json) can write /host/app/.devcontainer: host /host/app is mounted writable at /workspaces/app/.devcontainer`
	if got != want {
		t.Fatalf("hello carried mount check failure %q, want %q", got, want)
	}
}
