// Package testbin is for tests only: it builds commands of this module
// into binaries that the tests of other packages run as real processes.
package testbin

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// Build builds the main packages pkgs of this module statically
// (CGO_ENABLED=0) into dir, one binary per package. pkgs are import paths
// or patterns relative to the module root, such as ./cmd/..., or the
// absolute paths of the .go files of one main package, also outside the
// module, which build into one binary named after the first file; flags are
// extra go build flags, such as -trimpath. It works from any package
// directory of the module. On failure the error carries the output of
// go build.
func Build(dir string, pkgs []string, flags ...string) error {
	root, err := moduleRoot()
	if err != nil {
		return err
	}
	args := append([]string{"build"}, flags...)
	args = append(args, "-o", dir+string(os.PathSeparator))
	cmd := exec.Command("go", append(args, pkgs...)...)
	cmd.Dir = root
	cmd.Env = append(os.Environ(), "CGO_ENABLED=0")
	if out, err := cmd.CombinedOutput(); err != nil {
		return errors.New(string(out))
	}
	return nil
}

// moduleRoot returns the directory of the module that holds the current
// directory.
func moduleRoot() (string, error) {
	out, err := exec.Command("go", "env", "GOMOD").Output()
	if err != nil {
		return "", err
	}
	gomod := strings.TrimSpace(string(out))
	if gomod == "" || gomod == os.DevNull {
		return "", errors.New("testbin: not inside a Go module")
	}
	return filepath.Dir(gomod), nil
}
