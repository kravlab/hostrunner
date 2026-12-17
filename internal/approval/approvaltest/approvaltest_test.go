package approvaltest_test

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/kravlab/hostrunner/internal/approval/approvaltest"
)

// fakeApprove is a stand-in for `hostrunner approve`: it announces that it
// waits, shows the prompt, echoes each line it reads and exits on quit or
// when its input ends.
const fakeApprove = `echo "waiting for requests"
printf '%s' "$1"
while read -r line; do
  echo "got $line"
  [ "$line" = quit ] && exit 0
done
exit 0
`

// startScript runs the shell script body, with the prompt as its first
// argument, as an approval session of t with the given timeout.
func startScript(t testing.TB, dir, body string, timeout time.Duration) *approvaltest.Session {
	t.Helper()
	script := filepath.Join(dir, "approve.sh")
	if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	return approvaltest.Start(t, exec.Command("sh", script, approvaltest.Prompt), timeout)
}

// startFake starts fakeApprove under a session with the given timeout.
func startFake(t *testing.T, timeout time.Duration) *approvaltest.Session {
	t.Helper()
	return startScript(t, t.TempDir(), fakeApprove, timeout)
}

// recordingTB is a testing.TB that records the failures the code under test
// reports instead of failing the real test; a fatal one ends the goroutine
// it was reported in, as the real one does.
type recordingTB struct {
	testing.TB
	mu       sync.Mutex
	failures []string
	cleanups []func()
}

// Cleanup keeps f for runCleanups, so a test can run the cleanup of the
// code under test before it ends.
func (r *recordingTB) Cleanup(f func()) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.cleanups = append(r.cleanups, f)
}

// runCleanups runs the kept cleanups, last first, as a test's end does.
func (r *recordingTB) runCleanups() {
	r.mu.Lock()
	cleanups := slices.Clone(r.cleanups)
	r.mu.Unlock()
	for _, f := range slices.Backward(cleanups) {
		f()
	}
}

// Fatalf records the failure and ends the calling goroutine.
func (r *recordingTB) Fatalf(format string, args ...any) {
	r.Errorf(format, args...)
	runtime.Goexit()
}

// Fatal records the failure and ends the calling goroutine.
func (r *recordingTB) Fatal(args ...any) {
	r.Fatalf("%s", fmt.Sprint(args...))
}

// Errorf records the failure.
func (r *recordingTB) Errorf(format string, args ...any) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.failures = append(r.failures, fmt.Sprintf(format, args...))
}

// failed returns the failures recorded so far.
func (r *recordingTB) failed() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.failures)
}

// inGoroutine runs f in a goroutine of its own, so that a fatal failure it
// reports ends only that goroutine, and waits for it.
func inGoroutine(f func()) {
	done := make(chan struct{})
	go func() {
		defer close(done)
		f()
	}()
	<-done
}

// WaitFor returns what the process printed up to the end of the awaited
// text, and a later WaitFor sees only what follows.
func TestWaitForReturnsTheOutputUpToTheAwaitedTextAndMarksItRead(t *testing.T) {
	s := startFake(t, 10*time.Second)

	got := s.WaitFor("waiting for requests")
	if got != "waiting for requests" {
		t.Errorf("first WaitFor = %q", got)
	}
	got = s.WaitFor(approvaltest.Prompt)
	if got != "\n"+approvaltest.Prompt {
		t.Errorf("second WaitFor = %q, want the newline and the prompt only", got)
	}
	if strings.Contains(got, "waiting") {
		t.Errorf("second WaitFor saw output already read: %q", got)
	}
}

// A process that exits without printing the awaited text fails the test at
// once, naming what it did print, instead of waiting out the timeout.
func TestWaitForFailsAtOnceWhenTheProcessExitsWithoutPrintingTheText(t *testing.T) {
	rec := &recordingTB{TB: t}
	start := time.Now()

	inGoroutine(func() {
		s := startScript(rec, t.TempDir(), "echo goodbye\n", time.Minute)
		s.WaitFor("never printed")
	})

	failures := rec.failed()
	if len(failures) != 1 || !strings.Contains(failures[0], `"never printed"`) ||
		!strings.Contains(failures[0], "goodbye") {
		t.Errorf("failures = %q, want one naming the awaited text and the output", failures)
	}
	if elapsed := time.Since(start); elapsed > 10*time.Second {
		t.Errorf("the failure took %v, want it at once", elapsed)
	}
}

// What a test answers reaches the process on its input, a line at a time.
func TestAnswerReachesTheProcess(t *testing.T) {
	s := startFake(t, 10*time.Second)
	s.WaitFor(approvaltest.Prompt)

	s.Answer("o")

	if got := s.WaitFor("got o"); !strings.HasSuffix(got, "got o") {
		t.Errorf("WaitFor = %q, want it to end with the echo of the answer", got)
	}
}

// Quit types quit, which ends the process, and returns once it has exited.
func TestQuitEndsTheProcessAndReturns(t *testing.T) {
	s := startFake(t, 10*time.Second)
	s.WaitFor(approvaltest.Prompt)

	s.Quit()

	if out := s.Output(); !strings.Contains(out, "got quit") {
		t.Errorf("output = %q, want the process to have read quit", out)
	}
}

// Pid names the running process, so a test can tell it from the others.
func TestPidIsTheProcessOfTheSession(t *testing.T) {
	script := filepath.Join(t.TempDir(), "pid.sh")
	if err := os.WriteFile(script, []byte("echo $$\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	s := approvaltest.Start(t, exec.Command("sh", script), 10*time.Second)

	got := strings.TrimSpace(s.WaitFor("\n"))

	if want := strconv.Itoa(s.Pid()); got != want {
		t.Errorf("the process printed its pid %q, Pid = %q", got, want)
	}
}

// At the end of the test, a process that ignores the end of its input is
// killed once the timeout has passed, and the test is told.
func TestCleanupKillsAProcessThatDoesNotEndWithItsInput(t *testing.T) {
	rec := &recordingTB{TB: t}
	s := startScript(rec, t.TempDir(), "trap '' TERM\nwhile :; do sleep 1; done\n", 200*time.Millisecond)

	rec.runCleanups()

	failures := rec.failed()
	if len(failures) != 1 || !strings.Contains(failures[0], "did not end once its input did") {
		t.Errorf("failures = %q, want one saying the session did not end with its input", failures)
	}
	if err := syscall.Kill(s.Pid(), 0); !errors.Is(err, syscall.ESRCH) {
		t.Errorf("signalling the process after the cleanup = %v, want it gone", err)
	}
}

// A LockedBuffer takes writes and reads at the same time without losing a
// byte; the race detector checks the lock.
func TestLockedBufferKeepsEveryByteOfConcurrentWrites(t *testing.T) {
	const writers, writes = 8, 200
	var b approvaltest.LockedBuffer
	var wg sync.WaitGroup
	for range writers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range writes {
				if _, err := b.Write([]byte("x")); err != nil {
					t.Error(err)
				}
				_ = b.String()
			}
		}()
	}
	wg.Wait()

	if got, want := len(b.String()), writers*writes; got != want {
		t.Errorf("the buffer holds %d bytes, want %d", got, want)
	}
}
