package activation_test

import (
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
