package activation_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/kravlab/hostrunner/internal/activation"
	"github.com/kravlab/hostrunner/internal/rules"
)

// copiedRules is the content of a rules file the tests of the copy keep.
const copiedRules = "rules:\n  - command: date\n    args: none\n"

// The copy of the allowed rules of a runtime directory lies beside it, out
// of the directory the container mounts, owner-only, and reads back as the
// rules written, with their digest.
func TestRulesCopyReadsBackTheRulesWrittenBesideTheRuntimeDir(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "rt")
	path := activation.RulesCopyFile(dir)
	if rel, err := filepath.Rel(dir, path); err != nil || filepath.IsLocal(rel) {
		t.Fatalf("the copy %s lies inside the runtime directory %s", path, dir)
	}
	if filepath.Dir(path) != filepath.Dir(dir) {
		t.Fatalf("the copy %s does not lie beside the runtime directory %s", path, dir)
	}
	digest := rules.ContentDigest([]byte(copiedRules))
	if err := activation.WriteRulesCopy(path, digest, []byte(copiedRules)); err != nil {
		t.Fatal(err)
	}
	if info, err := os.Stat(path); err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("the copy: %v, %v; want mode 0600", info, err)
	}
	p, err := activation.ReadRulesCopy(path)
	if err != nil {
		t.Fatal(err)
	}
	if p.Digest() != digest {
		t.Errorf("digest %q, want %q", p.Digest(), digest)
	}
	if _, err := p.Check([]string{"date"}); err != nil {
		t.Errorf("the rule of the copy does not allow date: %v", err)
	}
}

// The copy of a missing rules file is no copy: writing it removes the
// copy there was, and a copy that is not there reads as the rules of a
// missing file, which deny every command.
func TestRulesCopyOfAMissingRulesFileIsNoFile(t *testing.T) {
	dir := t.TempDir()
	path := activation.RulesCopyFile(filepath.Join(dir, "rt"))
	missing, err := rules.Load(filepath.Join(dir, "no-rules.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	if err := activation.WriteRulesCopy(path, rules.ContentDigest([]byte(copiedRules)), []byte(copiedRules)); err != nil {
		t.Fatal(err)
	}
	if err := activation.WriteRulesCopy(path, missing.Digest(), nil); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(path); !os.IsNotExist(err) {
		t.Fatalf("the copy of a missing rules file: %v, want no file", err)
	}
	if err := activation.WriteRulesCopy(path, missing.Digest(), nil); err != nil {
		t.Fatalf("a second copy of a missing rules file: %v", err)
	}
	p, err := activation.ReadRulesCopy(path)
	if err != nil {
		t.Fatal(err)
	}
	if p.Digest() != missing.Digest() {
		t.Errorf("digest %q, want that of a missing file, %q", p.Digest(), missing.Digest())
	}
}

// A symbolic link where the copy lies is refused, not followed, so that
// whoever can make a link beside the runtime directory cannot have a
// request process serve rules of their own.
func TestReadRulesCopyRefusesASymbolicLink(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "elsewhere.yaml")
	if err := os.WriteFile(target, []byte(copiedRules), 0o600); err != nil {
		t.Fatal(err)
	}
	path := activation.RulesCopyFile(filepath.Join(dir, "rt"))
	if err := os.Symlink(target, path); err != nil {
		t.Fatal(err)
	}
	if p, err := activation.ReadRulesCopy(path); err == nil {
		t.Fatalf("ReadRulesCopy through a link = the rules %q, want an error", p.Digest())
	}
}
