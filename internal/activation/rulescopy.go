package activation

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/kravlab/hostrunner/internal/hostterm"
	"github.com/kravlab/hostrunner/internal/rules"
)

// RulesCopyFile is the copy of the last allowed rules of the runtime
// directory dir, beside dir as EnvFile is: the rules a request process
// serves when the rules file holds content not allowed (ADR 0014), which
// `up` and `hostrunner allow` keep.
func RulesCopyFile(dir string) string { return filepath.Clean(dir) + ".rules.yaml" }

// WriteRulesCopy makes the copy at path hold data, the content of a rules
// file allowed, of digest (rules.Policy.Digest), replacing the file
// atomically, owner-only (see writeFile). The copy of a missing rules
// file, of rules.MissingDigest, is no file: it removes the one there is.
func WriteRulesCopy(path, digest string, data []byte) error {
	if digest == rules.MissingDigest {
		if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("remove %s: %w", hostterm.Display(path), err)
		}
		return nil
	}
	return writeFile(path, data)
}

// ReadRulesCopy returns the Policy of the copy at path, as WriteRulesCopy
// wrote it, with its digest (see rules.FromContent): no file there is the
// copy of a missing rules file, which denies every command.
func ReadRulesCopy(path string) (*rules.Policy, error) {
	data, err := readFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return rules.FromContent(rules.MissingDigest, nil)
	}
	if err != nil {
		return nil, err
	}
	p, err := rules.FromContent(rules.ContentDigest(data), data)
	if err != nil {
		return nil, fmt.Errorf("the copy of the allowed rules %s: %w", hostterm.Display(path), err)
	}
	return p, nil
}
