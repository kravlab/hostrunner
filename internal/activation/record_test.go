package activation_test

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/kravlab/hostrunner/internal/activation"
)

func TestWriteRecordWritesVersionedJSONOwnerOnly(t *testing.T) {
	path := filepath.Join(t.TempDir(), "id.arm.json")
	r := activation.Record{
		ArmedAt:     time.Date(2026, 12, 12, 10, 11, 12, 123456789, time.UTC),
		RulesDigest: "abc",
		Settings:    map[string]string{"reread": "true", "process": "per-request"},
		ServeArgs:   []string{"--socket", "/run/d/hostrunner.sock", "--watch"},
	}
	if err := activation.WriteRecord(path, r); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	want := `{"version":1,"armed_at":"2026-12-12T10:11:12.123456789Z","rules_digest":"abc",` +
		`"settings":{"process":"per-request","reread":"true"},"serve_args":["--socket","/run/d/hostrunner.sock","--watch"]}` + "\n"
	if string(data) != want {
		t.Fatalf("arm record:\n%s\nwant:\n%s", data, want)
	}
	if info, _ := os.Stat(path); info.Mode().Perm() != 0o600 {
		t.Fatalf("arm record mode %v, want 0600", info.Mode().Perm())
	}
	got, err := activation.ReadRecord(path)
	r.Version = 1
	if err != nil || !reflect.DeepEqual(got, r) || !got.ArmedAt.Equal(r.ArmedAt) {
		t.Fatalf("ReadRecord = %+v, %v; want %+v", got, err, r)
	}
}

func TestReadRecordRefusesAnotherVersion(t *testing.T) {
	path := filepath.Join(t.TempDir(), "id.arm.json")
	if err := os.WriteFile(path, []byte(`{"version":2,"rules_digest":"abc"}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got, err := activation.ReadRecord(path); err == nil {
		t.Fatalf("ReadRecord of version 2 = %+v, want an error", got)
	}
}

// The arm record keeps the content of the rules up armed with, beside
// their digest, so request processes that do not reread the rules file
// serve those rules; it reads back as written.
func TestRecordKeepsTheContentOfTheRulesArmedWith(t *testing.T) {
	path := filepath.Join(t.TempDir(), "id.arm.json")
	content := []byte("rules:\n  - command: date\n    args: none\n")
	r := activation.Record{RulesDigest: "abc", Rules: content}
	if err := activation.WriteRecord(path, r); err != nil {
		t.Fatal(err)
	}
	got, err := activation.ReadRecord(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(got.Rules) != string(content) || got.RulesDigest != "abc" {
		t.Fatalf("ReadRecord = rules %q, digest %q; want %q, abc", got.Rules, got.RulesDigest, content)
	}
}
