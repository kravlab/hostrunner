package mountns

import (
	"os"
	"path/filepath"
	"strconv"
	"testing"
)

func TestSame_ownProcess(t *testing.T) {
	pid := os.Getpid()
	got, err := Same(pid, pid)
	if err != nil {
		t.Fatalf("Same(%d, %d) error: %v", pid, pid, err)
	}
	if !got {
		t.Errorf("Same(%d, %d) = false, want true", pid, pid)
	}
}

// fakeProc builds a fake proc root under a temporary directory.
type fakeProc struct {
	t    *testing.T
	root string
}

func newFakeProc(t *testing.T) fakeProc {
	t.Helper()
	return fakeProc{t: t, root: t.TempDir()}
}

func (f fakeProc) procDir(pid int) string {
	f.t.Helper()
	dir := filepath.Join(f.root, strconv.Itoa(pid))
	if err := os.MkdirAll(filepath.Join(dir, "ns"), 0o755); err != nil {
		f.t.Fatal(err)
	}
	return dir
}

// nsTarget makes /<pid>/ns/mnt a symlink to the file named target.
func (f fakeProc) nsTarget(pid int, target string) {
	f.t.Helper()
	path := filepath.Join(f.root, "targets", target)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		f.t.Fatal(err)
	}
	if err := os.WriteFile(path, nil, 0o644); err != nil {
		f.t.Fatal(err)
	}
	link := filepath.Join(f.procDir(pid), "ns", "mnt")
	if err := os.Symlink(path, link); err != nil {
		f.t.Fatal(err)
	}
}

// mountinfo writes /<pid>/mountinfo with the given content.
func (f fakeProc) mountinfo(pid int, content string) {
	f.t.Helper()
	path := filepath.Join(f.procDir(pid), "mountinfo")
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		f.t.Fatal(err)
	}
}

func TestProcFS_same_nsLinks(t *testing.T) {
	tests := []struct {
		name         string
		targetA      string
		targetB      string
		expectedSame bool
	}{
		{name: "same target", targetA: "mnt:[1]", targetB: "mnt:[1]", expectedSame: true},
		{name: "different targets", targetA: "mnt:[1]", targetB: "mnt:[2]", expectedSame: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newFakeProc(t)
			f.nsTarget(10, tt.targetA)
			f.nsTarget(20, tt.targetB)
			got, err := procFS{root: f.root}.same(10, 20)
			if err != nil {
				t.Fatalf("same error: %v", err)
			}
			if got != tt.expectedSame {
				t.Errorf("same = %v, want %v", got, tt.expectedSame)
			}
		})
	}
}

const (
	rootLine36 = "36 1 8:1 / / rw - ext4 /dev/sda1 rw\n"
	rootLine99 = "99 1 8:1 / / rw - ext4 /dev/sda1 rw\n"
)

func TestProcFS_same_mountinfoFallback(t *testing.T) {
	tests := []struct {
		name         string
		infoA        string
		infoB        string
		expectedSame bool
	}{
		{name: "same root mount id", infoA: rootLine36, infoB: rootLine36, expectedSame: true},
		{name: "different root mount ids", infoA: rootLine36, infoB: rootLine99, expectedSame: false},
		{
			name:         "last root line wins",
			infoA:        rootLine36 + "40 36 0:5 / /proc rw - proc proc rw\n" + rootLine99,
			infoB:        rootLine99,
			expectedSame: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newFakeProc(t)
			f.nsTarget(10, "mnt:[1]") // only one link readable
			f.mountinfo(10, tt.infoA)
			f.mountinfo(20, tt.infoB)
			got, err := procFS{root: f.root}.same(10, 20)
			if err != nil {
				t.Fatalf("same error: %v", err)
			}
			if got != tt.expectedSame {
				t.Errorf("same = %v, want %v", got, tt.expectedSame)
			}
		})
	}
}

func TestProcFS_same_errors(t *testing.T) {
	tests := []struct {
		name  string
		setup func(f fakeProc)
	}{
		{name: "no ns link and no mountinfo", setup: func(f fakeProc) {}},
		{name: "mountinfo of one process missing", setup: func(f fakeProc) {
			f.mountinfo(10, rootLine36)
		}},
		{name: "mountinfo without root line", setup: func(f fakeProc) {
			f.mountinfo(10, rootLine36)
			f.mountinfo(20, "40 36 0:5 / /proc rw - proc proc rw\n")
		}},
		{name: "malformed mountinfo line", setup: func(f fakeProc) {
			f.mountinfo(10, rootLine36)
			f.mountinfo(20, rootLine36+"garbage\n")
		}},
		{name: "non numeric mount id", setup: func(f fakeProc) {
			f.mountinfo(10, rootLine36)
			f.mountinfo(20, "x 1 8:1 / / rw - ext4 /dev/sda1 rw\n")
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newFakeProc(t)
			tt.setup(f)
			got, err := procFS{root: f.root}.same(10, 20)
			if err == nil {
				t.Fatalf("same = %v, want an error", got)
			}
		})
	}
}
