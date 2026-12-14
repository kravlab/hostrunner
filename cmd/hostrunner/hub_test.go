package main

import (
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kravlab/hostrunner/internal/allow"
	"github.com/kravlab/hostrunner/internal/daemon"
	"github.com/kravlab/hostrunner/internal/launch"
	"github.com/kravlab/hostrunner/internal/protocol"
	"github.com/kravlab/hostrunner/internal/rules"
)

// approveSession is a `hostrunner approve --dir` of the runtime directory
// of a perRequest, run as a process of its own as a human on the host runs
// it: the test types on its stdin and reads what it prints.
type approveSession struct {
	t     *testing.T
	in    io.WriteCloser
	out   *lockedBuffer
	seen  int           // how much of out the test has read
	ended chan struct{} // closed once the process has exited, err set
	err   error         // what waiting for the process returned
}

// approvePrompt ends the block of an approval request the session shows.
const approvePrompt = "answer [r]efuse [o]nce [s]ession stan[d]ing [a]dd rule [c]md [h]elp ? "

// approve starts an approval session for the runtime directory of p (see
// startApprove) and waits until it serves it.
func (p *perRequest) approve() *approveSession {
	p.t.Helper()
	s := p.startApprove()
	s.waitFor("waiting for requests")
	return s
}

// startApprove starts an approval session for the runtime directory of p,
// with the environment of up, and returns at once. The session ends once
// its input does, which the end of the test closes.
func (p *perRequest) startApprove() *approveSession {
	p.t.Helper()
	cmd := exec.Command(filepath.Join(p.bin, "hostrunner"), "approve", "--dir", p.dir)
	cmd.Dir, cmd.Env = p.workspace, append(os.Environ(), p.upEnv...)
	in, err := cmd.StdinPipe()
	if err != nil {
		p.t.Fatal(err)
	}
	s := &approveSession{t: p.t, in: in, out: &lockedBuffer{}, ended: make(chan struct{})}
	cmd.Stdout, cmd.Stderr = s.out, s.out
	if err := cmd.Start(); err != nil {
		p.t.Fatal(err)
	}
	go func() {
		defer close(s.ended)
		s.err = cmd.Wait()
	}()
	p.t.Cleanup(func() {
		in.Close()
		select {
		case <-s.ended:
		case <-time.After(requestStepTimeout):
			_ = cmd.Process.Kill()
			<-s.ended
			p.t.Errorf("the approval session did not end once its input did; it printed %q", s.out.String())
		}
	})
	return s
}

// waitFor waits until the session prints text after what the test has
// read, and returns what it printed up to the end of text; a session that
// exits without printing it fails the test at once.
func (s *approveSession) waitFor(text string) string {
	s.t.Helper()
	for deadline := time.Now().Add(requestStepTimeout); ; time.Sleep(10 * time.Millisecond) {
		select {
		case <-s.ended:
			deadline = time.Time{} // all it printed is in out
		default:
		}
		out := s.out.String()
		if i := strings.Index(out[s.seen:], text); i >= 0 {
			got := out[s.seen : s.seen+i+len(text)]
			s.seen += i + len(text)
			return got
		}
		if time.Now().After(deadline) {
			s.t.Fatalf("the approval session did not print %q; it printed %q", text, out[s.seen:])
		}
	}
}

// answer types line, and Enter, in the session.
func (s *approveSession) answer(line string) {
	s.t.Helper()
	if _, err := io.WriteString(s.in, line+"\n"); err != nil {
		s.t.Fatal(err)
	}
}

// quit ends the session, typing quit, and waits until it has exited.
func (s *approveSession) quit() {
	s.t.Helper()
	s.answer("quit")
	s.waitEnded()
}

// waitEnded waits until the session has exited.
func (s *approveSession) waitEnded() {
	s.t.Helper()
	select {
	case <-s.ended:
	case <-time.After(requestStepTimeout):
		s.t.Fatalf("the approval session did not end; it printed %q", s.out.String())
	}
}

// A standing approval granted in the approval session of an activation
// socket lets the same argv from the same container directory through in
// later request processes, while the session serves and once it has quit,
// and is gone after a stop: once up armed the activation socket again,
// the argv is refused as no rule allows it.
func TestStandingApprovalLetsTheSameCommandThroughInLaterRequestProcessesUntilAStop(t *testing.T) {
	p := newPerRequest(t, requestRules)
	p.runContainer(p.safeMount())
	p.up()
	s := p.approve()
	asked := p.runInBackground("--ask", "touch", "marker")
	s.waitFor(approvePrompt)
	s.answer("d")
	if r := <-asked; r.code != 0 {
		t.Fatalf("the request approved as standing: got %d, %q, %q; want 0", r.code, r.stdout, r.stderr)
	}
	marker := filepath.Join(p.workspace, "marker")
	ranAgain := func(when string) {
		t.Helper()
		if err := os.Remove(marker); err != nil {
			t.Fatalf("%s: %v", when, err)
		}
		if code, stdout, stderr := p.run("touch", "marker"); code != 0 || stdout != "" || stderr != "" {
			t.Errorf("%s: got %d, %q, %q; want it to run silently", when, code, stdout, stderr)
		}
		if _, err := os.Stat(marker); err != nil {
			t.Errorf("%s: the command did not run: %v", when, err)
		}
	}
	ranAgain("while the session serves")
	s.quit()
	ranAgain("once the session quit")

	p.stop()
	p.checkRemoved()
	p.up()

	if code, _, stderr := p.run("touch", "marker"); code != 126 || !strings.Contains(stderr, `no rule allows "touch marker"`) {
		t.Errorf("after the stop: got %d, %q; want 126, no rule allowing it", code, stderr)
	}
}

// A second approval session of an activation socket takes over from the
// first, which says so and ends: the requests of the request processes go
// to the second.
func TestASecondApprovalSessionTakesOverAndGetsTheRequests(t *testing.T) {
	p := newPerRequest(t, requestRules)
	p.runContainer(p.safeMount())
	p.up()
	first := p.approve()
	second := p.approveTakingOver()

	first.waitFor("taken over by another session\n")
	first.waitEnded()
	asked := p.runInBackground("--ask", "touch", "marker")
	second.waitFor(approvePrompt)
	second.answer("o")
	if r := <-asked; r.code != 0 {
		t.Fatalf("the request: got %d, %q, %q; want it approved by the second session", r.code, r.stdout, r.stderr)
	}
	if _, err := os.Stat(filepath.Join(p.workspace, "marker")); err != nil {
		t.Errorf("the command did not run: %v", err)
	}
}

// A rule added from the approval session of an activation socket is
// allowed and reread by the session's hub, and the request it answers runs
// under it in its request process; the copy of the allowed rules follows
// it, so that once the rules file holds a further edit not allowed, later
// request processes serve the rules with the rule added over it, as a
// daemon keeps serving the rules it reread.
func TestARuleAddedFromTheSessionIsServedByLaterRequestProcesses(t *testing.T) {
	p := newPerRequest(t, requestRules)
	p.runContainer(p.safeMount())
	p.up()
	s := p.approve()
	asked := p.runInBackground("--ask", "touch", "marker")
	s.waitFor(approvePrompt)
	s.answer("a")
	s.waitFor("[w]rite [e]dit in $EDITOR [c]ancel ? ")
	s.answer("w")
	if r := <-asked; r.code != 0 || !strings.Contains(r.stderr, "hostrun: approved on the host: rule added\n") {
		t.Fatalf("the request answered by adding a rule: got %d, %q, %q; want it run under the rule added", r.code, r.stdout, r.stderr)
	}
	added, err := os.ReadFile(p.rulesFile)
	if err != nil {
		t.Fatal(err)
	}
	p.writeRules(string(added) + "  - command: date\n    args: none\n")

	if code, _, stderr := p.run("touch", "marker"); code != 0 || !strings.Contains(stderr, "the change is not allowed") {
		t.Errorf("the command of the rule added, over an edit not allowed: got %d, %q; want it to run, with the warning of a change not allowed", code, stderr)
	}
}

// Without reread the hub of an approval session does not reread the rules
// file a rule was added to, as a Server that does not reread: the session
// says so, and the request it answered runs once, under the rules up
// armed with, which the request processes go on serving.
func TestARuleAddedWithoutRereadIsNotReread(t *testing.T) {
	p := newPerRequest(t, requestRules, "HOSTRUNNER_REREAD=false")
	p.runContainer(p.safeMount())
	p.up()
	s := p.approve()
	asked := p.runInBackground("--ask", "touch", "marker")
	s.waitFor(approvePrompt)
	s.answer("a")
	s.waitFor("[w]rite [e]dit in $EDITOR [c]ancel ? ")
	s.answer("w")
	s.waitFor("rule added, but the daemon kept its old rules: this daemon does not reread its rules")
	if r := <-asked; r.code != 0 || !strings.Contains(r.stderr, "hostrun: approved on the host: this request only\n") {
		t.Fatalf("the request answered by adding a rule: got %d, %q, %q; want it run once", r.code, r.stdout, r.stderr)
	}
	if code, _, _ := p.run("touch", "marker"); code != 126 {
		t.Errorf("the command of the rule added, in a later request: got %d, want 126, under the rules up armed with", code)
	}
}

// The hub of an approval session rereads the rules file by itself, as a
// daemon does: an edit not allowed that a request process found before the
// session started is shown as the session starts, and not logged again; a
// later edit not allowed is shown, and logged, once it is made.
func TestTheApprovalSessionIsToldOfEditsNotAllowed(t *testing.T) {
	p := newPerRequest(t, requestRules, "HOSTRUNNER_POLL_INTERVAL=20ms")
	p.runContainer(p.safeMount())
	p.up()
	first := requestRules + "  - command: date\n    args: none\n"
	p.writeRules(first)
	if code, _, stderr := p.run("sh", "-c", "true"); code != 0 || !strings.Contains(stderr, "the change is not allowed") {
		t.Fatalf("a request over the edit not allowed: got %d, %q; want it to run, with the warning of a change not allowed", code, stderr)
	}
	s := p.approve()
	s.waitFor("the rules file changed (digest " + rules.ContentDigest([]byte(first)) + "), but the change is not allowed")
	second := first + "  - command: id\n    args: none\n"
	p.writeRules(second)
	s.waitFor("the rules file changed (digest " + rules.ContentDigest([]byte(second)) + "), but the change is not allowed")
	data, err := os.ReadFile(filepath.Join(p.dir, launch.LogName))
	if err != nil {
		t.Fatal(err)
	}
	if n := strings.Count(string(data), daemon.RulesNotAllowedLog); n != 2 {
		t.Errorf("the daemon log holds %d refusals of an edit, want 2, one per edit:\n%s", n, data)
	}
}

// An approval session that starts over an edit not allowed, before any
// request process ran, records the allow request of the edit as a request
// process does, once: a request process that runs later, over the same
// edit, does not record it again.
func TestTheApprovalSessionRecordsTheAllowRequestOfAnEditNotAllowed(t *testing.T) {
	p := newPerRequest(t, requestRules)
	p.runContainer(p.safeMount())
	p.up()
	edited := requestRules + "  - command: date\n    args: none\n"
	p.writeRules(edited)
	p.approve()
	store := allow.Store{Dir: filepath.Join(p.base, "data", "hostrunner", "allow")}
	digest := rules.ContentDigest([]byte(edited))
	pending, err := store.PendingAll(p.workspace)
	if err != nil {
		t.Fatal(err)
	}
	if len(pending) != 1 || pending[0].Digest != digest {
		t.Fatalf("pending requests %+v once the session serves, want one for the digest %s of the edit", pending, digest)
	}

	if code, _, stderr := p.run("sh", "-c", "true"); code != 0 || !strings.Contains(stderr, "the change is not allowed") {
		t.Fatalf("a request over the edit not allowed: got %d, %q; want it to run, with the warning of a change not allowed", code, stderr)
	}
	data, err := os.ReadFile(filepath.Join(p.dir, launch.LogName))
	if err != nil {
		t.Fatal(err)
	}
	if n := strings.Count(string(data), daemon.RulesNotAllowedLog); n != 1 {
		t.Errorf("the daemon log holds %d reports of the edit, want 1, the session's:\n%s", n, data)
	}
}

// A second `up` of an activation socket while an approval session's hub
// listens on its approval socket succeeds, as the hub holds no socket of
// the container's to step aside from, and the session keeps serving: the
// request of a later request process reaches it.
func TestUpPerRequestAgainWhileAnApprovalSessionServesSucceeds(t *testing.T) {
	p := newPerRequest(t, requestRules)
	p.runContainer(p.safeMount())
	p.up()
	s := p.approve()
	args := []string{"up", "--process", "per-request", "--dir", p.dir, "--workspace", p.workspace, "--container-workspace", requestContainerWorkspace}
	if _, stderr, ok := p.hostrunner(args...); !ok {
		t.Fatalf("up: %s", stderr)
	}

	asked := p.runInBackground("--ask", "touch", "marker")
	s.waitFor(approvePrompt)
	s.answer("o")
	if r := <-asked; r.code != 0 {
		t.Fatalf("the request after the second up: got %d, %q, %q; want it approved by the session", r.code, r.stdout, r.stderr)
	}
}

// An `up` with process own over an activation socket while an approval
// session's hub listens on its approval socket stops the hub, as a stop
// does, and starts the daemon: the session sees its hub end and serves the
// daemon, whose request reaches it.
func TestUpOwnOverAnActivationSocketWhileAnApprovalSessionServesStartsTheDaemon(t *testing.T) {
	p := newPerRequest(t, requestRules)
	p.runContainer(p.safeMount())
	p.up()
	s := p.approve()
	args := []string{"up", "--process", "own", "--dir", p.dir, "--workspace", p.workspace, "--container-workspace", requestContainerWorkspace}
	if _, stderr, ok := p.hostrunner(args...); !ok {
		t.Fatalf("up: %s", stderr)
	}
	t.Cleanup(func() { p.stop() })
	// The container starts after the arm, as in the real flow, so that the
	// daemon's watcher attaches within a poll instead of after the grace.
	p.runContainer(p.safeMount())
	p.waitMountChecked()
	// The session finds the daemon on its next poll; a request before that
	// is refused for want of a session serving it.
	s.waitFor("the daemon ended: waiting for the next one")
	s.waitFor("serving " + p.workspace)

	asked := p.runInBackground("--ask", "touch", "marker")
	s.waitFor(approvePrompt)
	s.answer("o")
	if r := <-asked; r.code != 0 {
		t.Fatalf("the request to the daemon: got %d, %q, %q; want it approved by the session", r.code, r.stdout, r.stderr)
	}
}

// waitMountChecked retries an allowed request to the daemon of p while it is
// refused as a hostrun failure (125) because the daemon's mount check has
// not run yet, for 5 s at most, and fails the test if it is still pending.
func (p *perRequest) waitMountChecked() {
	p.t.Helper()
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(100 * time.Millisecond) {
		code, _, stderr := p.run("sh", "-c", "true")
		if code != protocol.ExitHostrunError {
			return
		}
		if time.Now().After(deadline) {
			p.t.Fatalf("the mount check is still pending: %s", stderr)
		}
	}
}

// approveTakingOver starts an approval session for the runtime directory
// of p, which another session serves, as approve does, answers yes to
// taking it over, and waits until it serves it.
func (p *perRequest) approveTakingOver() *approveSession {
	p.t.Helper()
	s := p.startApprove()
	s.waitFor("Take over? [y/N] ")
	s.answer("y")
	s.waitFor("waiting for requests")
	return s
}
