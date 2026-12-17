package client_test

import (
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kravlab/hostrunner/internal/daemon"
	"github.com/kravlab/hostrunner/internal/protocol"
	"github.com/kravlab/hostrunner/internal/watch"
)

// The tests of this file run in daemon mode only, or against a fake: a
// session is told the warnings of the server it serves (daemon.WithWarnings),
// which serving gives a daemon and a request process, not the hub of a
// per-request session (serving.ApprovalHub); docs/specs/host-approvals.md
// lists a daemon's warnings as not told.

// The texts of the two warnings the container watcher gives, as it gives
// them: of armed containers of several devcontainer configs, and of a
// container selector that picks none of the workspace's containers.
const (
	severalConfigsText = `the armed containers belong to more than one devcontainer config and no container selector is set: container c1 "app-1" (config file /w/.devcontainer/devcontainer.json), container c2 "app-agent-1" (config file /w/.devcontainer/agent/devcontainer.json); --config-file or --devcontainer-id on hostrunner up selects one config`
	picksNothingText   = `the container selector picks none of the workspace's containers: container c1 "app-1" (config file /w/.devcontainer/devcontainer.json) with devcontainer id 0123456789abcdefghijklmnopqrstuv0123456789abcdefghij; the daemon keeps waiting for a container it picks`
)

// heldWarnings stands for the container watcher's warnings of the latest
// arm: what holds now, for daemon.WithWarnings, as a test sets it.
type heldWarnings struct {
	mu       sync.Mutex
	warnings []daemon.Warning
}

// set makes warnings the ones that hold now.
func (h *heldWarnings) set(warnings ...daemon.Warning) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.warnings = warnings
}

// current returns the warnings that hold now.
func (h *heldWarnings) current() []daemon.Warning {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.warnings
}

// startWarningDaemon starts a daemon serving echoOnly whose warnings that
// hold now are held's.
func startWarningDaemon(t *testing.T, held *heldWarnings) harness {
	t.Helper()
	return daemonMode.startDaemonWith(t, slog.New(slog.DiscardHandler), policy(t, echoOnly),
		daemon.WithWarnings(held.current))
}

// A warning that comes after a session's hello, before it serves the
// daemon, reaches it right after the daemon confirms it serves, when it
// reads the frame.
func TestWarningIsSentAsASessionStartsServing(t *testing.T) {
	var held heldWarnings
	h := startWarningDaemon(t, &held)
	warning := daemon.Warning{Text: severalConfigsText, Kind: watch.WarningSeveralConfigs}
	conn := helloThenServe(t, h, func() {
		held.set(warning)
		h.daemon(t).Warned(warning)
	}, protocol.Serve{Warnings: true})
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	f, err := protocol.ReadFrame(conn)
	var w protocol.DaemonWarning
	if err == nil && f.Type == protocol.FrameDaemonWarning {
		err = protocol.DecodeJSON(f, &w)
	}
	if err != nil || f.Type != protocol.FrameDaemonWarning || w.Text != severalConfigsText {
		t.Fatalf("frame %v %q, err %v; want the warning %q", f.Type, f.Payload, err, severalConfigsText)
	}
	assertNoFrameBeforeStandingList(t, conn)
}

// A session that does not read the frame of a warning is sent none as it
// starts serving the daemon, nor is one whose hello carried the warning.
func TestWarningIsNotSentTwiceOrToAnOlderSession(t *testing.T) {
	var held heldWarnings
	h := startWarningDaemon(t, &held)
	warning := daemon.Warning{Text: severalConfigsText, Kind: watch.WarningSeveralConfigs}
	older := helloThenServe(t, h, func() { held.set(warning) }, protocol.Serve{Notices: true, Runs: true})
	assertNoFrameBeforeStandingList(t, older)
	told := helloThenServe(t, h, func() {}, protocol.Serve{TakeOver: true, Warnings: true})
	assertNoFrameBeforeStandingList(t, told)
}

// A warning about the daemon's containers is shown as a notice with its
// text, of either kind.
func TestDaemonWarningIsShownAsANotice(t *testing.T) {
	for _, tt := range []struct {
		name string
		text string
	}{
		{"several configs", severalConfigsText},
		{"picks nothing", picksNothingText},
	} {
		t.Run(tt.name, func(t *testing.T) {
			s, conn := startRunsFake(t)
			sendFrame(t, conn, protocol.FrameWithdrawn, protocol.Withdrawn{ID: 1, Reason: protocol.WithdrawnByClient})
			s.waitFor(t, "request 1 withdrawn\n"+idlePromptText)
			sendFrame(t, conn, protocol.FrameDaemonWarning, protocol.DaemonWarning{Text: tt.text})
			s.waitFor(t, tt.text+"\n")
		})
	}
}

// The session asks the daemon for its warnings as it starts serving it:
// a warning the daemon is told of then reaches it as a notice.
func TestSessionReadsTheDaemonsWarnings(t *testing.T) {
	var held heldWarnings
	h := startWarningDaemon(t, &held)
	s := h.startSession(t)
	warning := daemon.Warning{Text: picksNothingText, Kind: watch.WarningPicksNothing}
	held.set(warning)
	h.daemon(t).Warned(warning)
	s.waitFor(t, picksNothingText+"\n")
}

// A session that starts serving the daemon shows the warnings that hold
// then, as its hello carried them, before it waits for requests.
func TestWarningsThatHoldAreShownAsTheSessionStarts(t *testing.T) {
	var held heldWarnings
	held.set(daemon.Warning{Text: severalConfigsText, Kind: watch.WarningSeveralConfigs}, daemon.Warning{Text: picksNothingText, Kind: watch.WarningPicksNothing})
	h := startWarningDaemon(t, &held)
	s := h.startSession(t)
	if out, want := s.out.String(), severalConfigsText+"\n"+picksNothingText+"\nwaiting for requests"; !strings.Contains(out, want) {
		t.Fatalf("the session does not show the warnings that hold:\n%s", out)
	}
}
