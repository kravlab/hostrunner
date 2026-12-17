package client_test

import (
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kravlab/hostrunner/internal/approval"
	"github.com/kravlab/hostrunner/internal/daemon"
	"github.com/kravlab/hostrunner/internal/protocol"
)

// grantAnswer is an answer that grants an approval held for later runs:
// the key typed, the guarded confirmation the session asks, and the
// outcome it says, which then names the run approved.
type grantAnswer struct{ key, confirm, outcome string }

// The answers granting a standing approval and a session approval.
var (
	standingAnswer = grantAnswer{
		"d",
		`Type "yes" to approve it as standing (until hostrunner stops for this devcontainer): `,
		"approved as standing (until hostrunner stops for this devcontainer) · run ",
	}
	sessionAnswer = grantAnswer{
		"s",
		`Type "yes" to approve it for this session: `,
		"approved for this session (until it ends) · run ",
	}
)

// grantAs asks for argv with --ask and gives answer a, typing "yes" when
// the request is guarded, and waits for the run's summary, so that what
// the session prints next answers what the test types then; it returns
// what hostrun printed.
func (h harness) grantAs(t *testing.T, s *session, a grantAnswer, guarded bool, argv ...string) result {
	t.Helper()
	ch := h.ask(t, argv...)
	prompt := answerPromptText
	if guarded {
		prompt = guardedPromptText
	}
	s.waitFor(t, prompt)
	s.answer(t, a.key)
	if guarded {
		s.waitFor(t, a.confirm)
		s.answer(t, "yes")
	}
	got := awaitResult(t, ch)
	s.waitFor(t, a.outcome)
	s.waitFor(t, "── run ")
	s.waitFor(t, " ──\n")
	return got
}

// grantStanding grants argv a standing approval (see grantAs).
func (h harness) grantStanding(t *testing.T, s *session, guarded bool, argv ...string) result {
	t.Helper()
	return h.grantAs(t, s, standingAnswer, guarded, argv...)
}

// A standing approval lets the same argv from the same container
// directory through, with or without --ask and printing nothing of
// hostrun's own; another argv or directory is refused as before.
func TestStandingApprovalLetsTheSameCommandThrough(t *testing.T) {
	forEachMode(t, func(t *testing.T, m mode) {
		var log lockedBuffer
		h := m.startLoggingDaemon(t, slog.New(slog.NewTextHandler(&log, nil)), policy(t, echoOnly))
		s := h.startSession(t)
		got := h.grantStanding(t, s, false, "touch", "marker")
		want := result{stderr: waitingNoRule +
			"hostrun: approved on the host: standing (until hostrunner stops for this devcontainer)\n"}
		if got != want {
			t.Fatalf("got %+v, want %+v", got, want)
		}
		waitForLog(t, h.logs(&log), `msg="standing approval granted" approval=1 argv="[touch marker]"`)
		waitForLog(t, &log, `approved=standing approval_id=1`)
		marker := filepath.Join(h.hostRoot, "marker")
		for _, argv := range [][]string{{"touch", "marker"}, {"--ask", "touch", "marker"}} {
			if err := os.Remove(marker); err != nil {
				t.Fatal(err)
			}
			if got := h.run(t, containerRoot, "", argv...); got != (result{}) {
				t.Fatalf("%v: got %+v, want it to run silently", argv, got)
			}
			if _, err := os.Stat(marker); err != nil {
				t.Fatalf("%v did not run: %v", argv, err)
			}
		}
		waitForLog(t, &log, `approved=standing code=0`)
		for _, tt := range []struct {
			cwd  string
			argv []string
		}{
			{containerRoot + "/sub", []string{"touch", "marker"}},
			{containerRoot, []string{"touch", "other"}},
		} {
			if got := h.run(t, tt.cwd, "", tt.argv...); got.code != protocol.ExitRejected {
				t.Errorf("%s %v: got %+v, want it refused", tt.cwd, tt.argv, got)
			}
		}
		assertNotRun(t, h, "sub/marker")
		assertNotRun(t, h, "other")
	})
}

// A guarded refusal gets a standing approval after one "yes", when it is
// granted; a dry run reports what lets it through.
func TestStandingApprovalForAGuardedRefusalConfirmsOnce(t *testing.T) {
	t.Setenv("TOKEN", testToken)
	forEachMode(t, func(t *testing.T, m mode) {
		h := m.startDaemon(t, policy(t, guardedRules))
		s := h.startSession(t)
		if got := h.grantStanding(t, s, true, "printf", "other"); got.code != 0 || got.stdout != "other" {
			t.Fatalf("got %+v, want printf's output", got)
		}
		if got := h.run(t, containerRoot, "", "printf", "other"); got != (result{stdout: "other"}) {
			t.Fatalf("got %+v, want it to run without asking", got)
		}
		wantDry := result{stderr: "hostrun: dry run: allowed by a standing approval, injects secrets: token\n"}
		if got := h.run(t, containerRoot, "", "--dry-run", "printf", "other"); got != wantDry {
			t.Fatalf("dry run: got %+v", got)
		}
	})
}

// A standing approval lives in the daemon: it works with no session and
// survives an arm that keeps the daemon.
// Daemon mode only: it is about arming a daemon.
func TestStandingApprovalWorksWithoutASessionAndSurvivesAnArm(t *testing.T) {
	h := daemonMode.startDaemonWith(t, slog.New(slog.DiscardHandler), policy(t, echoOnly),
		daemon.WithArmHandler(func(protocol.Arm, string) bool { return false }))
	s := h.startSession(t)
	h.grantStanding(t, s, false, "touch", "marker")
	s.cancel()
	<-s.ended
	h.arm(t, protocol.Arm{})
	if err := os.Remove(filepath.Join(h.hostRoot, "marker")); err != nil {
		t.Fatal(err)
	}
	if got := h.run(t, containerRoot, "", "touch", "marker"); got != (result{}) {
		t.Fatalf("got %+v, want it to run", got)
	}
}

// The session lists the standing approvals and revokes one by its number;
// the log records the revocation.
func TestStandingApprovalsAreListedAndRevoked(t *testing.T) {
	forEachMode(t, func(t *testing.T, m mode) {
		var log lockedBuffer
		h := m.startLoggingDaemon(t, slog.New(slog.NewTextHandler(&log, nil)), policy(t, guardedRules))
		s := h.startSession(t)
		h.grantStanding(t, s, true, "touch", "+marker")
		s.waitFor(t, "> ")
		s.answer(t, "standing")
		s.waitFor(t, `  1  touch +marker   in `+containerRoot+"   guarded\n")
		s.waitFor(t, "> ")
		s.answer(t, "revoke 2")
		s.waitFor(t, "revoke 2: no approval 2\n")
		s.waitFor(t, "> ")
		s.answer(t, "revoke 1")
		s.waitFor(t, "revoked 1\n")
		waitForLog(t, h.logs(&log), `msg="standing approval revoked" approval=1`)
		s.waitFor(t, "> ")
		s.answer(t, "standing")
		s.waitFor(t, "no approvals\n")
		if got := h.run(t, containerRoot, "", "touch", "+marker"); got.code != protocol.ExitRejected {
			t.Fatalf("got %+v, want it refused once revoked", got)
		}
	})
}

// pathRules allow cat no flags, and check its arguments as workspace
// files.
const pathRules = `
rules:
  - command: cat
    flags:
      allow: []
    positional:
      path: open
`

// A standing approval passes as given only the path failure the human saw:
// the same argument failing for another reason is refused.
func TestStandingApprovalPassesOnlyThePathFailureSeen(t *testing.T) {
	forEachMode(t, func(t *testing.T, m mode) {
		h := m.startDaemon(t, policy(t, pathRules))
		s := h.startSession(t)
		if got := h.grantStanding(t, s, true, "cat", "-n", "missing"); got.code == 0 {
			t.Fatalf("got %+v, want cat to fail on the missing file", got)
		}
		outside := filepath.Join(t.TempDir(), "outside")
		if err := os.WriteFile(outside, []byte("secret\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(outside, filepath.Join(h.hostRoot, "missing")); err != nil {
			t.Fatal(err)
		}
		got := h.run(t, containerRoot, "", "cat", "-n", "missing")
		if got.code != protocol.ExitRejected ||
			!strings.Contains(got.stderr, `argument "missing" is not a workspace file: it leads outside the workspace`) ||
			strings.Contains(got.stdout, "secret") {
			t.Fatalf("got %+v, want the new path failure refused", got)
		}
	})
}

// A command with a standing approval whose path check fails only later is
// refused with a hint, and --ask asks the human again.
func TestStandingApprovalWithANewPathFailureIsAskedAgain(t *testing.T) {
	forEachMode(t, func(t *testing.T, m mode) {
		h := m.startDaemon(t, policy(t, pathRules))
		inside := filepath.Join(h.hostRoot, "inside")
		if err := os.WriteFile(inside, []byte("inside\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		s := h.startSession(t)
		h.grantStanding(t, s, false, "cat", "-n", "inside")
		if err := os.Remove(inside); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(filepath.Join(t.TempDir(), "outside"), inside); err != nil {
			t.Fatal(err)
		}
		if got := h.run(t, containerRoot, "", "cat", "-n", "inside"); got.code != protocol.ExitRejected ||
			!strings.Contains(got.stderr, "(ask for an approval: hostrun --ask …; guarded") {
			t.Fatalf("got %+v, want a refusal hinting at --ask", got)
		}
		ch := h.ask(t, "cat", "-n", "inside")
		block := s.waitFor(t, guardedPromptText)
		if !strings.Contains(block, `⚠ guarded: path check: argument "inside"`) {
			t.Fatalf("the block %q lacks the new path failure", block)
		}
		s.answer(t, "r")
		s.waitFor(t, notePromptText)
		s.answer(t, "")
		if got := awaitResult(t, ch); got.code != protocol.ExitRejected {
			t.Fatalf("got %+v, want the human's refusal", got)
		}
	})
}

// Granting a standing approval the daemon holds already keeps the one it
// has, so revoking it ends it.
func TestStandingApprovalIsGrantedOnce(t *testing.T) {
	forEachMode(t, func(t *testing.T, m mode) {
		h := m.startDaemon(t, policy(t, echoOnly))
		s := h.startSession(t)
		first := h.ask(t, "touch", "marker")
		s.waitFor(t, answerPromptText)
		second := h.ask(t, "touch", "marker")
		s.waitFor(t, "\a")
		s.answer(t, "d")
		awaitResult(t, first)
		s.waitFor(t, answerPromptText)
		s.answer(t, "d")
		awaitResult(t, second)
		s.waitForSummaries(t, 2)
		s.waitFor(t, "> ")
		s.answer(t, "standing")
		list := s.waitFor(t, "> ")
		if !strings.Contains(list, `  1  touch marker`) || strings.Contains(list, "  2  ") {
			t.Fatalf("the list %q, want approval 1 alone", list)
		}
	})
}

// Revoking a standing approval leaves the command it let through running.
func TestStandingRevokeLeavesARunningCommand(t *testing.T) {
	forEachMode(t, func(t *testing.T, m mode) {
		h := m.startDaemon(t, policy(t, echoOnly))
		s := h.startSession(t)
		argv := []string{"sh", "-x", "-c", "sleep 0.5; echo done"}
		h.grantStanding(t, s, false, argv...)
		ch := make(chan result, 1)
		go func() { ch <- h.run(t, containerRoot, "", argv...) }()
		time.Sleep(100 * time.Millisecond)
		s.waitFor(t, "> ")
		s.answer(t, "revoke 1")
		s.waitFor(t, "revoked 1\n")
		if got := awaitResult(t, ch); got.code != 0 || got.stdout != "done\n" {
			t.Fatalf("got %+v, want the command to finish", got)
		}
	})
}

// A command's outcome that arrives while a request is shown is held as a
// notice is: nothing of it is printed until the request is answered, and
// then it is printed in the order it arrived, before the idle prompt. A
// refused list does not end the session.
func TestACommandsOutcomeWaitsForTheRequestShown(t *testing.T) {
	socket, served := fakeDaemon(t)
	s := startSessionOn(t, socket)
	conn := <-served
	s.waitFor(t, answerPromptText)
	sendFrame(t, conn, protocol.FrameStandingList, protocol.StandingList{Approvals: []protocol.Standing{{N: 3, Argv: []string{"touch", "x"}, Cwd: containerRoot}}})
	sendFrame(t, conn, protocol.FrameStandingList, protocol.StandingList{Error: "not now"})
	syncOnFake(t, s, conn)
	if out := s.out.String(); strings.Contains(out, "touch x") || strings.Contains(out, "not now") {
		t.Fatalf("the session printed an outcome while the request was shown:\n%s", out)
	}
	answerOnFake(t, s, conn, "o")
	sendFrame(t, conn, protocol.FrameAnswered, protocol.Answered{ID: 1})
	s.waitFor(t, "approved once\n  3  touch x   in "+containerRoot+"\nstanding: not now\n"+idlePromptText)
}

// A standing approval goes with the daemon: once it steps aside, the next
// daemon for the devcontainer refuses the command again.
// Daemon mode only: it is about arming a daemon that steps aside.
func TestStandingApprovalIsGoneAfterTheDaemonStepsAside(t *testing.T) {
	h := daemonMode.startDaemonWith(t, slog.New(slog.DiscardHandler), policy(t, echoOnly),
		daemon.WithArmHandler(func(protocol.Arm, string) bool { return true }))
	s := h.startSession(t)
	h.grantStanding(t, s, false, "touch", "marker")
	if err := os.Remove(filepath.Join(h.hostRoot, "marker")); err != nil {
		t.Fatal(err)
	}
	if armed := h.arm(t, protocol.Arm{}); !armed.Restart {
		t.Fatalf("armed %+v; want the daemon to step aside", armed)
	}
	// Stepping aside, the daemon stops; stop waits for it.
	h.stop()
	next := daemonMode.startHarnessAt(t, slog.New(slog.DiscardHandler), h.runtimeDir,
		func(string) (daemon.Policy, []daemon.Option) {
			return policy(t, echoOnly), nil
		})
	want := result{code: protocol.ExitRejected, stderr: "hostrun: no rule allows \"touch marker\"\n"}
	if got := next.run(t, containerRoot, "", "touch", "marker"); got != want {
		t.Fatalf("got %+v, want %+v", got, want)
	}
	assertNotRun(t, next, "marker")
}

// A session that takes the daemon over sees the standing approvals the
// one before it granted: they live in the daemon, or in perRequestMode in
// the standing file.
func TestStandingApprovalsAreListedAfterATakeOver(t *testing.T) {
	forEachMode(t, func(t *testing.T, m mode) {
		h := m.startDaemon(t, policy(t, echoOnly))
		first := h.startSession(t)
		h.grantStanding(t, first, false, "touch", "marker")
		second := launchSession(t, approval.Config{Socket: h.approvalSocket, Hub: h.hub()})
		second.waitFor(t, takeOverPromptText)
		second.answer(t, "y")
		first.waitFor(t, "taken over by another session\n")
		second.waitFor(t, "> ")
		second.answer(t, "standing")
		second.waitFor(t, `  1  touch marker   in `+containerRoot+"\n")
	})
}
