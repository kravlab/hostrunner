//go:build linux

package procgrouptest_test

import (
	"bufio"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/kravlab/hostrunner/internal/procgroup/procgrouptest"
)

// leaderExitsEnv makes the test binary run runLeaderExits instead of the
// tests.
const leaderExitsEnv = "HOSTRUNNER_PROCGROUPTEST_LEADER_EXITS"

// TestMain runs runLeaderExits when the test binary was started as that
// helper, and otherwise the tests.
func TestMain(m *testing.M) {
	if os.Getenv(leaderExitsEnv) != "" {
		runLeaderExits()
		return
	}
	os.Exit(m.Run())
}

// runLeaderExits is the helper process of
// TestGoneWaitsForEveryThreadOfAProcess. Another thread opens a TCP
// listener and keeps it open until stdin closes, then ends the process with
// os.Exit; the main thread prints the listener's address and exits alone,
// so the thread-group leader is a zombie while the process still runs.
func runLeaderExits() {
	// A collection would stop the world and wait forever for the exited
	// thread, which still holds the main goroutine.
	debug.SetGCPercent(-1)
	runtime.LockOSThread()
	addr := make(chan string)
	go func() {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			os.Exit(2)
		}
		addr <- ln.Addr().String()
		_, _ = io.Copy(io.Discard, os.Stdin)
		os.Exit(0)
	}()
	os.Stdout.WriteString(<-addr + "\n")
	syscall.RawSyscall(syscall.SYS_EXIT, 0, 0, 0)
}

func TestReadPID(t *testing.T) {
	dir := t.TempDir()
	write := func(name, content string) string {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	tests := []struct {
		name string
		path string
		pid  int
		ok   bool
	}{
		{"missing file", filepath.Join(dir, "missing"), 0, false},
		{"empty file", write("empty", ""), 0, false},
		{"not a number", write("garbage", "soon\n"), 0, false},
		{"a process ID", write("pid", "4242\n"), 4242, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			pid, ok := procgrouptest.ReadPID(tt.path)
			if pid != tt.pid || ok != tt.ok {
				t.Fatalf("got %d, %v; want %d, %v", pid, ok, tt.pid, tt.ok)
			}
		})
	}
}

func TestWaitPIDWaitsForTheFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "child.pid")
	go func() {
		time.Sleep(100 * time.Millisecond)
		_ = os.WriteFile(path, []byte("4242\n"), 0o600)
	}()
	if got := procgrouptest.WaitPID(t, path); got != 4242 {
		t.Fatalf("got %d, want 4242", got)
	}
}

// startZombie starts a command whose child ends at once and stays a zombie,
// as the command does not reap it, while the command runs for three more
// seconds. It returns the child's process ID.
func startZombie(t *testing.T) int {
	t.Helper()
	pidFile := filepath.Join(t.TempDir(), "child.pid")
	cmd := exec.Command("sh", "-c", `sleep 0 & echo $! >"$1"; exec sleep 3`, "sh", pidFile)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	})
	return procgrouptest.WaitPID(t, pidFile)
}

func TestGoneCountsAZombieAsEnded(t *testing.T) {
	zombie := startZombie(t)
	start := time.Now()
	if !procgrouptest.Gone(zombie) {
		t.Fatalf("the zombie %d did not count as ended", zombie)
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("the zombie counted as ended after %v, only when its parent ended", elapsed)
	}
}

// procState returns the state field of /proc/<pid>/stat, the field after
// the last ')' (the command name, in parentheses, may itself hold one), or
// "" when it cannot be read.
func procState(pid int) string {
	raw, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	if err != nil {
		return ""
	}
	stat := string(raw)
	fields := strings.Fields(stat[strings.LastIndexByte(stat, ')')+1:])
	if len(fields) == 0 {
		return ""
	}
	return fields[0]
}

func TestGoneWaitsForEveryThreadOfAProcess(t *testing.T) {
	cmd := exec.Command(os.Args[0])
	cmd.Env = append(os.Environ(), leaderExitsEnv+"=1")
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	pid := cmd.Process.Pid
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	})
	addr, err := bufio.NewReader(stdout).ReadString('\n')
	if err != nil {
		t.Fatalf("the helper %d did not report its listener: %v", pid, err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for procState(pid) != "Z" {
		if time.Now().After(deadline) {
			t.Fatalf("the leader of the helper %d is in state %q, not a zombie", pid, procState(pid))
		}
		time.Sleep(time.Millisecond)
	}
	conn, err := net.Dial("tcp", strings.TrimSpace(addr))
	if err != nil {
		t.Fatalf("the listener of the helper %d is gone while its leader is a zombie: %v", pid, err)
	}
	conn.Close()

	gone := make(chan bool, 1)
	go func() { gone <- procgrouptest.Gone(pid) }()
	select {
	case g := <-gone:
		t.Fatalf("Gone reported %v while a thread of the helper %d still runs", g, pid)
	case <-time.After(500 * time.Millisecond):
	}
	stdin.Close()
	if !<-gone {
		t.Fatalf("Gone did not report the helper %d ended after it exited", pid)
	}
	if err := cmd.Wait(); err != nil {
		t.Fatalf("the helper %d: %v", pid, err)
	}
}

func TestGoneCountsAProcessThatIsGoneAsEnded(t *testing.T) {
	cmd := exec.Command("true")
	if err := cmd.Run(); err != nil {
		t.Fatal(err)
	}
	if !procgrouptest.Gone(cmd.Process.Pid) {
		t.Fatalf("the reaped process %d did not count as ended", cmd.Process.Pid)
	}
}

func TestLeakyCommandPrintsStdoutLeavesALiveChildAndKillsItOnCleanup(t *testing.T) {
	lines := []string{"plain", "it's $HOME `x` \"q\""}
	var child int
	t.Run("run", func(t *testing.T) {
		binary, pidFile := procgrouptest.LeakyCommand(t, lines, "exit 0")
		// The child holds the command's output open, so write to a file
		// instead of a pipe that would not close.
		out, err := os.Create(filepath.Join(t.TempDir(), "stdout"))
		if err != nil {
			t.Fatal(err)
		}
		defer out.Close()
		cmd := exec.Command(binary)
		cmd.Stdout = out
		if err := cmd.Run(); err != nil {
			t.Fatal(err)
		}
		got, err := os.ReadFile(out.Name())
		if err != nil {
			t.Fatal(err)
		}
		if want := "plain\nit's $HOME `x` \"q\"\n"; string(got) != want {
			t.Fatalf("got stdout %q, want %q", got, want)
		}
		child = procgrouptest.WaitPID(t, pidFile)
		if err := syscall.Kill(child, 0); err != nil {
			t.Fatalf("the child %d is not alive: %v", child, err)
		}
	})
	if !procgrouptest.Gone(child) {
		t.Fatalf("the child %d still runs after the test's cleanup", child)
	}
}
