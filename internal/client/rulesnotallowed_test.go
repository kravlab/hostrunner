package client_test

import (
	"log/slog"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/kravlab/hostrunner/internal/daemon"
	"github.com/kravlab/hostrunner/internal/rules"
)

// A Server made with WithRulesNotAllowed, as a request process serving the
// copy of the last allowed rules makes it, keeps serving its rules and
// warns hostrun of the content not allowed in every exchange, as a daemon
// whose watcher refused that content does; it logs nothing of it and
// records no allow request, which the request process that found the
// content not allowed does once. It tests the Server option alone, so in
// perRequestMode each connection goes to a Server of these options in
// place of a request process (see mode.startDaemonInjected), which would
// record and log the content it finds not allowed.
func TestWithRulesNotAllowedKeepsTheRulesServedAndWarns(t *testing.T) {
	forEachMode(t, func(t *testing.T, m mode) {
		var (
			log      lockedBuffer
			requests atomic.Int32
		)
		a := newAllowStore(t)
		digest := rules.ContentDigest([]byte(touchRules))
		h := m.startDaemonInjected(t, slog.New(slog.NewTextHandler(&log, nil)), policy(t, echoRules),
			daemon.WithSettings(a.settings),
			daemon.WithAllowed(a.check),
			daemon.WithAllowRequest(func(string) error {
				requests.Add(1)
				return nil
			}),
			daemon.WithRulesNotAllowed(digest))

		for range 2 {
			wantOld := result{stdout: "old\n", stderr: notAllowedWarningLine(digest)}
			if got := h.run(t, containerRoot, "", "echo", "old"); got != wantOld {
				t.Fatalf("a command of the rules served: got %+v, want it to run, with the warning", got)
			}
		}
		if got := h.run(t, containerRoot, "", "touch", "x"); got.code != 126 {
			t.Fatalf("a command only the content not allowed allows: got %+v, want 126", got)
		}
		if n := requests.Load(); n != 0 {
			t.Errorf("the allow request was recorded %d times, want none", n)
		}
		if strings.Contains(log.String(), notAllowedLog) {
			t.Errorf("the daemon log holds the refusal of %s, want none:\n%s", digest, log.String())
		}
	})
}
