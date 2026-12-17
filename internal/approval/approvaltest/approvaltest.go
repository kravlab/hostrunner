// Package approvaltest is for tests only: it drives a `hostrunner approve`
// process as a human on the host does. The test types on the process's
// stdin and reads what it prints, so a test can answer the approval
// requests of the commands it runs, and end the session as a human does.
package approvaltest

import (
	"bytes"
	"io"
	"os/exec"
	"strings"
	"sync"
	"testing"
	"time"
)

// Prompt ends the block of an approval request the approval session shows.
// It must stay equal to the answerPrompt of internal/approval, whose text
// it mirrors; it is not imported from there so that tests need not depend
// on an unexported constant.
const Prompt = "answer [r]efuse [o]nce [s]ession stan[d]ing [a]dd rule [c]md [h]elp ? "

// LockedBuffer is a bytes.Buffer that a process writes and a test reads at
// the same time. The zero value is ready to use.
type LockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

// Write appends p, for the stdout and stderr of a process.
func (b *LockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

// String returns all written so far.
func (b *LockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// Session is a running `hostrunner approve` process: the test types on its
// stdin and reads what it prints. Its methods fail the test they were
// started for, so they must be called from the goroutine that runs it.
type Session struct {
	t       testing.TB
	cmd     *exec.Cmd
	in      io.WriteCloser
	out     *LockedBuffer
	seen    int           // how much of out the test has read
	ended   chan struct{} // closed once the process has exited, err set
	err     error         // what waiting for the process returned
	timeout time.Duration // bounds each wait for the process
}

// Start starts cmd, which the caller has given its path, arguments,
// directory and environment, as an approval session of t and returns at
// once. The end of the test closes the session's input, which ends it, and
// kills it, reporting an error, if it has not ended within timeout; timeout
// also bounds each wait of the session's methods.
func Start(t testing.TB, cmd *exec.Cmd, timeout time.Duration) *Session {
	t.Helper()
	in, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	s := &Session{t: t, cmd: cmd, in: in, out: &LockedBuffer{}, ended: make(chan struct{}), timeout: timeout}
	cmd.Stdout, cmd.Stderr = s.out, s.out
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	go func() {
		defer close(s.ended)
		s.err = cmd.Wait()
	}()
	t.Cleanup(func() {
		in.Close()
		select {
		case <-s.ended:
		case <-time.After(timeout):
			_ = cmd.Process.Kill()
			<-s.ended
			t.Errorf("the approval session did not end once its input did; it printed %q", s.out.String())
		}
	})
	return s
}

// WaitFor waits up to the session's timeout until the process prints text
// after what the test has read, and returns what it printed up to the end
// of text, marking it read; a process that exits without printing it fails
// the test at once.
func (s *Session) WaitFor(text string) string {
	s.t.Helper()
	for deadline := time.Now().Add(s.timeout); ; time.Sleep(10 * time.Millisecond) {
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

// Answer types line, and Enter, in the session.
func (s *Session) Answer(line string) {
	s.t.Helper()
	if _, err := io.WriteString(s.in, line+"\n"); err != nil {
		s.t.Fatal(err)
	}
}

// Quit ends the session, typing quit, and waits until it has exited.
func (s *Session) Quit() {
	s.t.Helper()
	s.Answer("quit")
	s.WaitEnded()
}

// WaitEnded waits up to the session's timeout until the process has exited.
func (s *Session) WaitEnded() {
	s.t.Helper()
	select {
	case <-s.ended:
	case <-time.After(s.timeout):
		s.t.Fatalf("the approval session did not end; it printed %q", s.out.String())
	}
}

// Output returns everything the process has printed so far, read or not.
func (s *Session) Output() string {
	return s.out.String()
}

// Pid returns the process id of the session's process.
func (s *Session) Pid() int {
	return s.cmd.Process.Pid
}
