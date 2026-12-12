package client_test

import (
	"log/slog"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/kravlab/hostrunner/internal/daemon"
	"github.com/kravlab/hostrunner/internal/rules"
)

// A Server told that the rules file holds content not allowed, as a
// request process serving the copy of the last allowed rules tells it,
// keeps serving its rules as a daemon whose watcher refused that content
// does: it logs the refusal, records the allow request once, and warns
// hostrun of the change.
func TestRulesNotAllowedKeepsTheRulesServedAndWarns(t *testing.T) {
	var (
		log      lockedBuffer
		requests atomic.Int32
	)
	a := newAllowStore(t)
	h := startRulesDaemon(t, slog.New(slog.NewTextHandler(&log, nil)), echoRules, false,
		daemon.WithSettings(allowSettings),
		daemon.WithAllowed(a.check),
		daemon.WithAllowRequest(func(string) error {
			requests.Add(1)
			return nil
		}))
	digest := rules.ContentDigest([]byte(touchRules))
	h.srv.RulesNotAllowed(digest)
	h.srv.RulesNotAllowed(digest)

	if got := h.run(t, containerRoot, "", "echo", "old"); got != (result{stdout: "old\n", stderr: notAllowedWarningLine(digest)}) {
		t.Fatalf("a command of the rules served: got %+v, want it to run, with the warning", got)
	}
	if got := h.run(t, containerRoot, "", "touch", "x"); got.code != 126 {
		t.Fatalf("a command only the content not allowed allows: got %+v, want 126", got)
	}
	if n := requests.Load(); n != 1 {
		t.Errorf("the allow request was recorded %d times, want once", n)
	}
	if !strings.Contains(log.String(), notAllowedLog+h.rulesFile+" digest="+digest) {
		t.Errorf("the daemon log lacks the refusal of %s:\n%s", digest, log.String())
	}
}
