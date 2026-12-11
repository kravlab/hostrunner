package daemon

import (
	"log/slog"
	"net"
	"slices"
	"testing"

	"github.com/kravlab/hostrunner/internal/protocol"
	"github.com/kravlab/hostrunner/internal/rules"
	"github.com/kravlab/hostrunner/internal/watch"
	"github.com/kravlab/hostrunner/internal/workspace"
)

// severalConfigs is a warning of armed containers of several devcontainer
// configs, as the watcher gives it.
var severalConfigs = Warning{
	Text: `the armed containers belong to more than one devcontainer config and no container selector is set: container c1 "app-1" (config file /w/.devcontainer/devcontainer.json), container c2 "app-agent-1" (config file /w/.devcontainer/agent/devcontainer.json); --config-file or --devcontainer-id on hostrunner up selects one config`,
	Kind: watch.WarningSeveralConfigs,
}

// pickingNothing is a warning of a container selector that picks none of
// the workspace's containers, as the watcher gives it.
var pickingNothing = Warning{
	Text: `the container selector picks none of the workspace's containers: container c1 "app-1" (config file /w/.devcontainer/devcontainer.json) with devcontainer id x; the daemon keeps waiting for a container it picks`,
	Kind: watch.WarningPicksNothing,
}

// warnedServer returns a Server with approvals served by a session that
// reads the frame of a warning when reads is set, its frames going to the
// peer it returns.
func warnedServer(t *testing.T, reads bool) (*Server, net.Conn) {
	t.Helper()
	s := newApprovalsServer(t)
	c, peer := newSession(t, false)
	c.readsWarnings.Store(reads)
	s.approvals.serving = c
	return s, peer
}

// noticedWarnings closes the session of s and returns the texts of the
// warnings it was told of, in order.
func noticedWarnings(t *testing.T, s *Server, frames <-chan []protocol.Frame) []string {
	t.Helper()
	s.approvals.serving.conn.Close()
	var texts []string
	for _, f := range <-frames {
		texts = append(texts, decoded[protocol.DaemonWarning](t, f, protocol.FrameDaemonWarning).Text)
	}
	return texts
}

// A warning reaches the session serving the daemon that reads the frame,
// with its text.
func TestWarnedTellsTheSessionServingThatReadsIt(t *testing.T) {
	s, peer := warnedServer(t, true)
	frames := collectFrames(peer)
	s.Warned(severalConfigs)
	if got, want := noticedWarnings(t, s, frames), []string{severalConfigs.Text}; !slices.Equal(got, want) {
		t.Fatalf("the session was told of %q, want %q", got, want)
	}
}

// A session that does not read the frame of a warning, an older one, is
// sent none: it would take the frame for an error.
func TestWarnedTellsNoSessionThatDoesNotReadIt(t *testing.T) {
	s, peer := warnedServer(t, false)
	frames := collectFrames(peer)
	s.Warned(severalConfigs)
	if got := noticedWarnings(t, s, frames); len(got) != 0 {
		t.Fatalf("the session was told of %q, want of none", got)
	}
}

// Without a session serving the daemon, or without approvals, a warning
// goes nowhere.
func TestWarnedWithoutASessionTellsNobody(t *testing.T) {
	newApprovalsServer(t).Warned(severalConfigs)
	mapper, err := workspace.NewMapper(t.TempDir(), "/workspaces/app")
	if err != nil {
		t.Fatal(err)
	}
	p, err := rules.Parse([]byte("rules: []\n"))
	if err != nil {
		t.Fatal(err)
	}
	New(mapper, p, slog.New(slog.DiscardHandler)).Warned(severalConfigs)
}
