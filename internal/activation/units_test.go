package activation_test

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/kravlab/hostrunner/internal/activation"
)

func TestUnitNamesCarryTheHashOfTheCleanRuntimeDir(t *testing.T) {
	// The hash is the first 16 hex digits of the SHA-256 of
	// "/run/user/1000/hostrunner/abc", computed with sha256sum.
	for _, dir := range []string{"/run/user/1000/hostrunner/abc", "/run/user/1000//hostrunner/abc/"} {
		if got, want := activation.SocketUnit(dir), "hostrunner-d3a4ea5cbd9d1308.socket"; got != want {
			t.Errorf("SocketUnit(%q) = %q, want %q", dir, got, want)
		}
		if got, want := activation.ServiceUnit(dir), "hostrunner-d3a4ea5cbd9d1308@.service"; got != want {
			t.Errorf("ServiceUnit(%q) = %q, want %q", dir, got, want)
		}
	}
}

func TestRenderSocketEscapesTheRuntimeDir(t *testing.T) {
	dir := "/run/user/1000/hostrunner/a b%c"
	got, err := activation.RenderSocket(dir, dir+"/hostrunner.sock")
	if err != nil {
		t.Fatal(err)
	}
	want := `[Unit]
Description=hostrunner activation socket of the runtime directory /run/user/1000/hostrunner/a b%%c

[Socket]
ListenStream=/run/user/1000/hostrunner/a b%%c/hostrunner.sock
Accept=yes
SocketMode=0600
RemoveOnStop=yes
`
	if got != want {
		t.Fatalf("RenderSocket:\n%s\nwant:\n%s", got, want)
	}
}

func TestRenderSocketRejectsARuntimeDirAUnitFileCannotCarry(t *testing.T) {
	for _, dir := range []string{"/run/a\nb", "/run/a\rb", "/run/a\x00b", "/run/a\x7fb", "/run/a\xffb", `/run/a\`} {
		if got, err := activation.RenderSocket(dir, dir+"/hostrunner.sock"); err == nil {
			t.Errorf("RenderSocket(%q) = %q, want an error", dir, got)
		}
	}
}

func TestRenderServiceQuotesTheCommandLine(t *testing.T) {
	got, err := activation.RenderService("/opt/host runner/1.2%x/hostrunner", `/run/user/1000/hostrunner/a b%c$d"e\f'g`)
	if err != nil {
		t.Fatal(err)
	}
	want := `[Unit]
Description=hostrunner request process of the runtime directory /run/user/1000/hostrunner/a b%%c$d"e\f'g

[Service]
ExecStart="/opt/host runner/1.2%%x/hostrunner" request --runtime-dir "/run/user/1000/hostrunner/a b%%c$$d\"e\\f'g"
StandardInput=null
StandardOutput=journal
StandardError=journal
`
	if got != want {
		t.Fatalf("RenderService:\n%s\nwant:\n%s", got, want)
	}
}

func TestRenderServiceRejectsWhatSystemdCannotRun(t *testing.T) {
	for _, c := range []struct{ exe, dir string }{
		{`/opt/a"b/hostrunner`, "/run/d"},
		{`/opt/a'b/hostrunner`, "/run/d"},
		{`/opt/a\b/hostrunner`, "/run/d"},
		{"/opt/a\nb/hostrunner", "/run/d"},
		{"/opt/hostrunner", "/run/a\nb"},
		{"/opt/hostrunner", `/run/a\`},
	} {
		if got, err := activation.RenderService(c.exe, c.dir); err == nil {
			t.Errorf("RenderService(%q, %q) = %q, want an error", c.exe, c.dir, got)
		}
	}
}

func TestInstancePatternGlobsTheInstancesOfTheTemplateServiceOfTheRuntimeDir(t *testing.T) {
	// The hash is the one of TestUnitNamesCarryTheHashOfTheCleanRuntimeDir.
	for _, dir := range []string{"/run/user/1000/hostrunner/abc", "/run/user/1000//hostrunner/abc/"} {
		if got, want := activation.InstancePattern(dir), "hostrunner-d3a4ea5cbd9d1308@*.service"; got != want {
			t.Errorf("InstancePattern(%q) = %q, want %q", dir, got, want)
		}
	}
}

func TestUserUnitDirIsTheUnitDirOfTheEnvironmentsRuntimeDirOrNone(t *testing.T) {
	tests := []struct {
		name   string
		env    map[string]string
		want   string
		wantOK bool
	}{
		{"set", map[string]string{"XDG_RUNTIME_DIR": "/run/user/1000"}, "/run/user/1000/systemd/user", true},
		{"unset", map[string]string{}, "", false},
		{"empty", map[string]string{"XDG_RUNTIME_DIR": ""}, "", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, ok := activation.UserUnitDir(func(key string) string { return tt.env[key] })
			if got != tt.want || ok != tt.wantOK {
				t.Errorf("UserUnitDir = (%q, %v), want (%q, %v)", got, ok, tt.want, tt.wantOK)
			}
		})
	}
}

func TestRemoveUnitsRemovesTheUnitFilesOfTheRuntimeDirOnly(t *testing.T) {
	unitDir := t.TempDir()
	if err := activation.InstallUnits(unitDir, "/run/d/a", "/run/d/a/hostrunner.sock", "/opt/hostrunner"); err != nil {
		t.Fatal(err)
	}
	if err := activation.InstallUnits(unitDir, "/run/d/b", "/run/d/b/hostrunner.sock", "/opt/hostrunner"); err != nil {
		t.Fatal(err)
	}
	if err := activation.RemoveUnits(unitDir, "/run/d/a"); err != nil {
		t.Fatalf("RemoveUnits: %v", err)
	}
	entries, err := os.ReadDir(unitDir)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, e := range entries {
		got = append(got, e.Name())
	}
	want := []string{activation.SocketUnit("/run/d/b"), activation.ServiceUnit("/run/d/b")}
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Errorf("unit files left %q, want %q", got, want)
	}
}

func TestRemoveUnitsIgnoresMissingUnitFiles(t *testing.T) {
	unitDir := t.TempDir()
	if err := activation.RemoveUnits(unitDir, "/run/d/a"); err != nil {
		t.Errorf("RemoveUnits with no unit files: %v", err)
	}
	if err := activation.RemoveUnits(filepath.Join(unitDir, "missing"), "/run/d/a"); err != nil {
		t.Errorf("RemoveUnits in a missing unit directory: %v", err)
	}
}

func TestRemoveUnitsNamesTheUnitFileItCannotRemove(t *testing.T) {
	unitDir := t.TempDir()
	// A directory with a file in it where the service unit file belongs
	// cannot be removed as a file.
	stuck := filepath.Join(unitDir, activation.ServiceUnit("/run/d/a"))
	if err := os.MkdirAll(stuck, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stuck, "x"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	err := activation.RemoveUnits(unitDir, "/run/d/a")
	if err == nil || !strings.Contains(err.Error(), stuck) {
		t.Errorf("RemoveUnits = %v, want an error naming %s", err, stuck)
	}
}
