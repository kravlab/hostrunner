package testbin_test

import (
	"debug/elf"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/kravlab/hostrunner/internal/testbin"
)

// It builds a given command into the directory, as an executable that is
// statically linked.
func TestBuildBuildsCommandStaticallyIntoDirectory(t *testing.T) {
	dir := t.TempDir()
	if err := testbin.Build(dir, []string{"github.com/kravlab/hostrunner/cmd/hostrun"}); err != nil {
		t.Fatalf("Build: %v", err)
	}
	bin := filepath.Join(dir, "hostrun")
	info, err := os.Stat(bin)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode()&0o111 == 0 {
		t.Errorf("%s is not executable: %v", bin, info.Mode())
	}
	f, err := elf.Open(bin)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	for _, p := range f.Progs {
		if p.Type == elf.PT_INTERP {
			t.Errorf("%s has an interpreter: it is linked dynamically", bin)
		}
	}
}

// A package that does not exist fails with an error that carries the build
// output.
func TestBuildFailsWithBuildOutputForMissingPackage(t *testing.T) {
	err := testbin.Build(t.TempDir(), []string{"github.com/kravlab/hostrunner/cmd/nosuchcommand"})
	if err == nil {
		t.Fatal("Build succeeded for a package that does not exist")
	}
	if !strings.Contains(err.Error(), "nosuchcommand") {
		t.Errorf("error does not carry the build output: %v", err)
	}
}
