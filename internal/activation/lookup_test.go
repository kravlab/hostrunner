package activation_test

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kravlab/hostrunner/internal/activation"
)

// armed leaves what `up` leaves for the runtime directory dir, armed as r,
// when withRecord and withUnits: its arm record beside it and its units in
// unitDir.
func armed(t *testing.T, unitDir, dir string, r activation.Record, withRecord, withUnits bool) {
	t.Helper()
	if withRecord {
		if err := activation.WriteRecord(activation.RecordFile(dir), r); err != nil {
			t.Fatal(err)
		}
	}
	if withUnits {
		if err := activation.InstallUnits(
			unitDir,
			dir,
			filepath.Join(dir, "hostrunner.sock"),
			"/opt/hostrunner",
		); err != nil {
			t.Fatal(err)
		}
	}
}

func TestLookupReturnsTheArmRecordOfAnArmedRuntimeDir(t *testing.T) {
	root, unitDir := t.TempDir(), t.TempDir()
	dir := filepath.Join(root, "a")
	want := activation.Record{
		ArmedAt:     time.Date(2026, 12, 12, 10, 11, 12, 0, time.UTC),
		RulesDigest: "abc",
		Workspace:   "/home/u/app",
	}
	armed(t, unitDir, dir, want, true, true)

	got, ok, err := activation.Lookup(dir, unitDir)
	if err != nil || !ok {
		t.Fatalf("Lookup = %v, %v; want the record", ok, err)
	}
	if got.RulesDigest != "abc" || got.Workspace != "/home/u/app" || !got.ArmedAt.Equal(want.ArmedAt) {
		t.Errorf("Lookup record = %+v, want %+v", got, want)
	}
}

// linkedRoot returns a new runtime root by its allow.Canonical path, real,
// and a symbolic link to it, link.
func linkedRoot(t *testing.T) (real, link string) {
	t.Helper()
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	real, link = filepath.Join(base, "real"), filepath.Join(base, "link")
	if err := os.Mkdir(real, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(real, link); err != nil {
		t.Fatal(err)
	}
	return real, link
}

// `up` names a runtime directory by its allow.Canonical path; Lookup finds
// it by another name too.
func TestLookupFindsARuntimeDirNamedThroughASymbolicLink(t *testing.T) {
	real, link := linkedRoot(t)
	unitDir := t.TempDir()
	dir := filepath.Join(real, "a")
	if err := os.Mkdir(dir, 0o700); err != nil { // as `up` makes it
		t.Fatal(err)
	}
	armed(t, unitDir, dir, activation.Record{RulesDigest: "abc"}, true, true)

	got, ok, err := activation.Lookup(filepath.Join(link, "a"), unitDir)
	if err != nil || !ok || got.RulesDigest != "abc" {
		t.Errorf("Lookup = %+v, %v, %v; want the record", got, ok, err)
	}
}

func TestLookupFindsNothingWhenTheArmRecordOrTheSocketUnitIsMissing(t *testing.T) {
	for _, c := range []struct {
		name                 string
		withRecord, withUnit bool
	}{
		{"neither", false, false},
		{"no socket unit", true, false},
		{"no arm record", false, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			root, unitDir := t.TempDir(), t.TempDir()
			dir := filepath.Join(root, "a")
			armed(t, unitDir, dir, activation.Record{RulesDigest: "abc"}, c.withRecord, c.withUnit)
			if got, ok, err := activation.Lookup(dir, unitDir); ok || err != nil {
				t.Errorf("Lookup = %+v, %v, %v; want none and no error", got, ok, err)
			}
		})
	}
}

func TestLookupFindsNothingForARuntimeDirWithoutArmRecordWhateverTheUnitDirIs(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "a")
	unitDir := filepath.Join(root, "units")
	if err := os.WriteFile(unitDir, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if got, ok, err := activation.Lookup(dir, unitDir); ok || err != nil {
		t.Errorf("Lookup = %+v, %v, %v; want none and no error", got, ok, err)
	}
}

func TestLookupFailsOnAnArmRecordItCannotRead(t *testing.T) {
	root, unitDir := t.TempDir(), t.TempDir()
	dir := filepath.Join(root, "a")
	armed(t, unitDir, dir, activation.Record{}, false, true)
	if err := os.WriteFile(activation.RecordFile(dir), []byte("not json\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, ok, err := activation.Lookup(dir, unitDir)
	if ok || err == nil || !strings.Contains(err.Error(), activation.RecordFile(dir)) {
		t.Errorf("Lookup = %v, %v; want an error naming %s", ok, err, activation.RecordFile(dir))
	}
}

// With no unit directory there are no activation sockets to look for: the
// arm record is not read.
func TestLookupLooksForNothingWithoutAUnitDir(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "a")
	if err := os.WriteFile(activation.RecordFile(dir), []byte("not json\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got, ok, err := activation.Lookup(dir, ""); ok || err != nil {
		t.Errorf("Lookup = %+v, %v, %v; want none and no error", got, ok, err)
	}
}

func TestFindReturnsTheArmedRuntimeDirsUnderTheRootSortedByDirectory(t *testing.T) {
	root, unitDir := t.TempDir(), t.TempDir()
	// "a-b" sorts before "a" by file name ("a-b.arm.json" < "a.arm.json")
	// but after it by directory.
	for _, name := range []string{"b", "a-b", "a"} {
		armed(t, unitDir, filepath.Join(root, name), activation.Record{RulesDigest: name}, true, true)
	}
	// Not armed with process: per-request, or not found by it:
	armed(t, unitDir, filepath.Join(root, "no-unit"), activation.Record{}, true, false)
	armed(t, unitDir, filepath.Join(root, "no-record"), activation.Record{}, false, true)
	armed(t, unitDir, filepath.Join(root, "unreadable"), activation.Record{}, false, true)
	unreadableRecord := activation.RecordFile(filepath.Join(root, "unreadable"))
	if err := os.WriteFile(unreadableRecord, []byte("not json\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	armed(t, unitDir, filepath.Join(t.TempDir(), "elsewhere"), activation.Record{}, true, true)
	for _, name := range []string{"x.env", "y.rules.yaml", ".arm.json", "sub.arm.json.bak"} {
		if err := os.WriteFile(filepath.Join(root, name), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	found, _ := activation.Find(root, unitDir) // the unreadable one's error: see the test below
	var dirs, digests []string
	for _, f := range found {
		dirs = append(dirs, f.Dir)
		digests = append(digests, f.Record.RulesDigest)
	}
	wantDirs := []string{filepath.Join(root, "a"), filepath.Join(root, "a-b"), filepath.Join(root, "b")}
	if !slices.Equal(dirs, wantDirs) || !slices.Equal(digests, []string{"a", "a-b", "b"}) {
		t.Errorf("Find = dirs %q with rules digests %q; want %q with a, a-b, b", dirs, digests, wantDirs)
	}
}

// `up` names a runtime root by its allow.Canonical path; Find finds the
// runtime directories under it by another name too, named under that
// name, also one whose directory is gone.
func TestFindFindsTheRuntimeDirsUnderARootNamedThroughASymbolicLink(t *testing.T) {
	real, link := linkedRoot(t)
	unitDir := t.TempDir()
	armed(t, unitDir, filepath.Join(real, "a"), activation.Record{RulesDigest: "a"}, true, true)

	found, errs := activation.Find(link, unitDir)
	if len(found) != 1 || found[0].Dir != filepath.Join(link, "a") || found[0].Record.RulesDigest != "a" ||
		len(errs) != 0 {
		t.Errorf("Find = %+v, %v; want %s alone", found, errs, filepath.Join(link, "a"))
	}
}

// A runtime directory whose arm record cannot be read is not skipped
// silently: Find still returns the readable ones, and its error names the
// bad directory.
func TestFindReturnsTheReadableRuntimeDirsAndAnErrorNamingTheUnreadableOne(t *testing.T) {
	root, unitDir := t.TempDir(), t.TempDir()
	good, bad := filepath.Join(root, "good"), filepath.Join(root, "bad")
	armed(t, unitDir, good, activation.Record{RulesDigest: "good"}, true, true)
	armed(t, unitDir, bad, activation.Record{}, false, true)
	if err := os.WriteFile(activation.RecordFile(bad), []byte("not json\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	found, errs := activation.Find(root, unitDir)
	if len(found) != 1 || found[0].Dir != good {
		t.Errorf("Find = %+v, want only %s", found, good)
	}
	if len(errs) != 1 || !strings.Contains(errs[0].Error(), bad) {
		t.Errorf("Find errors = %v, want one naming %s", errs, bad)
	}
}

func TestFindFindsNothingUnderARootThatCannotBeRead(t *testing.T) {
	if found, errs := activation.Find(filepath.Join(t.TempDir(), "missing"), t.TempDir()); len(found) != 0 ||
		len(errs) != 0 {
		t.Errorf("Find under a missing root = %+v, %v, want none and no errors", found, errs)
	}
}
