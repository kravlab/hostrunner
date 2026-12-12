package activationtest

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/kravlab/hostrunner/internal/activation"
)

// The activator runs the ExecStart= of the template service as systemd
// would: the program and each argument unquoted, with their escapes, %%
// and $$ undone, so a path with a space, a quote, a backslash, a % or a $
// reaches the request process as up gave it.
func TestReadServiceUnitParsesExecStartAsSystemdDoes(t *testing.T) {
	const exe = "/opt/host runner/50%/hostrunner"
	const dir = `/run/user/1000/hostrunner/a "b" \c $HOME %n`
	text, err := activation.RenderService(exe, dir)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "hostrunner-0123456789abcdef@.service")
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}

	got, err := readServiceUnit(path)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{exe, "request", "--runtime-dir", dir}; !slices.Equal(got, want) {
		t.Fatalf("got %q, want %q", got, want)
	}
}
