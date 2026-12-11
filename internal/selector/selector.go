// Package selector is the home of the container selector: how a daemon
// tells its devcontainer's containers from the workspace's other
// containers (see CONTEXT.md).
//
// DevcontainerID follows the devcontainer tooling's algorithm, which no
// spec documents; ADR 0013 records that dependence.
package selector

import (
	"crypto/sha256"
	"fmt"
	"maps"
	"math/big"
	"path/filepath"
	"slices"
	"strings"
	"unicode/utf16"
	"unicode/utf8"
)

// LocalFolderLabel is the label the devcontainer tooling sets to the
// workspace folder; without id labels it is the one a container must
// carry.
const LocalFolderLabel = "devcontainer.local_folder"

// ConfigFileLabel is the label the devcontainer tooling sets to the path
// of the devcontainer config a container was made from, which config_file
// requires; its values match as SameConfigFile compares them.
const ConfigFileLabel = "devcontainer.config_file"

// Selector is a container selector: it picks the containers of one
// devcontainer among the containers of a workspace. Build one with New.
type Selector struct {
	// required are the labels a container must all carry, in the order
	// the settings give them.
	required []label
	// idLabelNames are the names of the id_label entries, nil when the
	// setting is not given.
	idLabelNames []string
	// devcontainerID is the devcontainer id a container must have, empty
	// when any id passes.
	devcontainerID string
}

// label is one required container label.
type label struct {
	name, value string
}

// literal reports whether a container's value of the label must equal
// l.value; false for the config file label, whose values match by real
// path (see SameConfigFile).
func (l label) literal() bool {
	return l.name != ConfigFileLabel
}

// New builds the container selector of a daemon of workspace from its
// settings: idLabels are the id_label entries (`name=value`), configFile
// the absolute path of a devcontainer config, devcontainerID the
// config's devcontainer id; each is unset when empty.
//
// The selector requires every id label; without them it requires
// `devcontainer.local_folder=<workspace>` instead, as the devcontainer
// tooling's `--id-label` replaces its default labels. configFile adds
// the required label `devcontainer.config_file=<configFile>` and
// devcontainerID requires that id; neither replaces the other labels.
//
// It fails on an id label ParseIDLabel rejects, on two id labels of one
// name with different values (no container carries both), and on a
// devcontainer id CheckDevcontainerID rejects. The same entry twice is
// accepted.
func New(workspace string, idLabels []string, configFile, devcontainerID string) (*Selector, error) {
	if devcontainerID != "" {
		if err := CheckDevcontainerID(devcontainerID); err != nil {
			return nil, err
		}
	}
	s := &Selector{devcontainerID: devcontainerID}
	ids, err := parseIDLabels(idLabels)
	if err != nil {
		return nil, err
	}
	for _, l := range ids {
		s.required = append(s.required, l)
		s.idLabelNames = append(s.idLabelNames, l.name)
	}
	if len(s.required) == 0 {
		s.required = append(s.required, label{name: LocalFolderLabel, value: workspace})
	}
	if configFile != "" {
		s.required = append(s.required, label{name: ConfigFileLabel, value: configFile})
	}
	return s, nil
}

// CheckIDLabels fails when New would reject the id_label entries: an
// entry ParseIDLabel rejects, or two entries of one name with different
// values (no container carries both). The same entry twice and an empty
// list are accepted.
func CheckIDLabels(entries []string) error {
	_, err := parseIDLabels(entries)
	return err
}

// parseIDLabels parses the id_label entries into labels, in order and
// one per name; it fails as CheckIDLabels describes. It is the one place
// the rule on id labels lives.
func parseIDLabels(entries []string) ([]label, error) {
	var labels []label
	values := make(map[string]string, len(entries))
	for _, entry := range entries {
		name, value, err := ParseIDLabel(entry)
		if err != nil {
			return nil, err
		}
		if seen, ok := values[name]; ok {
			if seen != value {
				return nil, fmt.Errorf("id label %q: two values, %q and %q", name, seen, value)
			}
			continue
		}
		values[name] = value
		labels = append(labels, label{name: name, value: value})
	}
	return labels, nil
}

// Picks reports whether the container with the given labels (name to
// value) is one the selector picks: it carries every required label and,
// when a devcontainer id is set, its devcontainer id equals it. A
// `devcontainer.config_file` label matches as SameConfigFile compares;
// every other label matches literally.
func (s *Selector) Picks(labels map[string]string) bool {
	for _, l := range s.required {
		value, ok := labels[l.name]
		if !ok {
			return false
		}
		if l.literal() {
			if value != l.value {
				return false
			}
		} else if !SameConfigFile(value, l.value) {
			return false
		}
	}
	return s.devcontainerID == "" || s.devcontainerID == s.DevcontainerIDOf(labels)
}

// LabelFilter is a label filter of the container runtime: the containers
// carrying the label Name, with the value Value unless AnyValue is set.
type LabelFilter struct {
	// Name is the label's name.
	Name string
	// Value is the value the label must have; unused when AnyValue is set.
	Value string
	// AnyValue selects the containers carrying the label with any value.
	AnyValue bool
}

// String returns the filter as the runtime's `--filter label=...` takes
// it, the text after `label=`: Name when AnyValue is set, else
// Name=Value.
func (f LabelFilter) String() string {
	if f.AnyValue {
		return f.Name
	}
	return f.Name + "=" + f.Value
}

// Filter returns the label filter for listing the candidate containers
// at the container runtime. The listing takes this one filter only, so it
// is the first required label, and the caller applies Picks to the
// containers it lists. A config file label is skipped, as its value
// matches by real path and not literally; when it is the only required
// label, the filter selects the containers carrying it with any value.
func (s *Selector) Filter() LabelFilter {
	for _, l := range s.required {
		if l.literal() {
			return LabelFilter{Name: l.name, Value: l.value}
		}
	}
	return LabelFilter{Name: ConfigFileLabel, AnyValue: true}
}

// Default reports whether the selector was built without any selector
// setting (no id labels, config file or devcontainer id), so it picks
// every container of the workspace.
func (s *Selector) Default() bool {
	return s.idLabelNames == nil && s.devcontainerID == "" &&
		!slices.ContainsFunc(s.required, func(l label) bool { return !l.literal() })
}

// DevcontainerIDOf returns the devcontainer id of a container with the
// given labels (name to value), as Picks compares it with the
// configured one: the hash of the container's id labels (see
// idLabelsOf), whether or not the selector picks the container.
func (s *Selector) DevcontainerIDOf(labels map[string]string) string {
	return DevcontainerID(s.idLabelsOf(labels))
}

// idLabelsOf returns the id labels of a container with the given labels,
// the ones the devcontainer tooling hashed into its devcontainer id: the
// id_label names when given; otherwise the default id labels, the local
// folder and, when the container carries it, the config file (older
// tooling set the local folder label alone).
func (s *Selector) idLabelsOf(labels map[string]string) map[string]string {
	names := s.idLabelNames
	if names == nil {
		names = []string{LocalFolderLabel, ConfigFileLabel}
	}
	idLabels := make(map[string]string, len(names))
	for _, name := range names {
		if value, ok := labels[name]; ok {
			idLabels[name] = value
		}
	}
	return idLabels
}

// ParseIDLabel splits an id label entry, `name=value` as the devcontainer
// tooling's `--id-label` takes it, at its first `=`: the value may be
// empty and may hold `=`. It fails when there is no `=` or the name is
// empty, as such an entry names no label a container could carry, and
// when the entry is not valid UTF-8, as the settings could not keep it
// unchanged (JSON replaces invalid bytes).
func ParseIDLabel(entry string) (name, value string, err error) {
	if !utf8.ValidString(entry) {
		return "", "", fmt.Errorf("id label %q: not valid UTF-8", entry)
	}
	name, value, ok := strings.Cut(entry, "=")
	if !ok {
		return "", "", fmt.Errorf("id label %q: no '=' between name and value", entry)
	}
	if name == "" {
		return "", "", fmt.Errorf("id label %q: empty name", entry)
	}
	return name, value, nil
}

// devcontainerIDLength is the length of every devcontainer id:
// DevcontainerID pads its base-32 digits to it.
const devcontainerIDLength = 52

// CheckDevcontainerID fails unless id has the form of a devcontainer id,
// exactly 52 characters of 0-9a-v, as DevcontainerID writes it. An id of
// another form could never equal a computed one, so the selector would
// pick no container.
func CheckDevcontainerID(id string) error {
	if len(id) != devcontainerIDLength {
		return fmt.Errorf("devcontainer id %q: %d characters, want %d", id, len(id), devcontainerIDLength)
	}
	for _, c := range id {
		if !('0' <= c && c <= '9' || 'a' <= c && c <= 'v') {
			return fmt.Errorf("devcontainer id %q: character %q outside 0-9a-v", id, c)
		}
	}
	return nil
}

// SameConfigFile reports whether two values of the
// `devcontainer.config_file` label name one devcontainer config: they
// are equal, or both resolve, symlinks followed, to the same real path.
// The devcontainer tooling writes the label without resolving symlinks,
// so a config reached through a symlink would otherwise never match. A
// path that does not exist compares literally only.
func SameConfigFile(a, b string) bool {
	if a == b {
		return true
	}
	realA, err := filepath.EvalSymlinks(a)
	if err != nil {
		return false
	}
	realB, err := filepath.EvalSymlinks(b)
	if err != nil {
		return false
	}
	return realA == realB
}

// DevcontainerID returns the devcontainer id, the `${devcontainerId}` of a
// devcontainer config, of a container that carries the given id labels
// (name to value). The caller picks which labels are id labels; this
// function only hashes them.
//
// It reproduces @devcontainers/cli 0.89.0: the labels as the JSON text of
// JavaScript's JSON.stringify with sorted keys, hashed with sha256, the
// digest as a number written in base 32 (0-9a-v) and left-padded with 0
// to 52 digits. A tooling that changes any step yields other ids, which
// then match no container.
func DevcontainerID(labels map[string]string) string {
	sum := sha256.Sum256([]byte(stringify(labels)))
	return fmt.Sprintf("%052s", new(big.Int).SetBytes(sum[:]).Text(32))
}

// stringify writes labels as JSON.stringify(labels,
// Object.keys(labels).sort()) does. encoding/json is not used: it sorts
// keys by bytes and escapes <, >, &, U+2028 and U+2029, where JavaScript
// sorts by UTF-16 code units and leaves those characters as they are, and
// any difference changes the hash.
func stringify(labels map[string]string) string {
	var b strings.Builder
	b.WriteByte('{')
	for i, k := range slices.SortedFunc(maps.Keys(labels), compareUTF16) {
		if i > 0 {
			b.WriteByte(',')
		}
		writeString(&b, k)
		b.WriteByte(':')
		writeString(&b, labels[k])
	}
	b.WriteByte('}')
	return b.String()
}

// compareUTF16 orders strings as JavaScript's default Array.prototype.sort
// does, by UTF-16 code units. It differs from byte order only where a
// character above U+FFFF (a surrogate pair, 0xD800-0xDFFF) meets one of
// U+E000-U+FFFF.
func compareUTF16(a, b string) int {
	return slices.Compare(utf16.Encode([]rune(a)), utf16.Encode([]rune(b)))
}

// writeString writes s as a JSON string literal the way JSON.stringify
// does: only the quote, the backslash and control characters below U+0020
// are escaped, the latter with the short forms where JSON has them and
// lowercase \u00xx otherwise.
func writeString(b *strings.Builder, s string) {
	b.WriteByte('"')
	for _, r := range s {
		switch r {
		case '"':
			b.WriteString(`\"`)
		case '\\':
			b.WriteString(`\\`)
		case '\b':
			b.WriteString(`\b`)
		case '\f':
			b.WriteString(`\f`)
		case '\n':
			b.WriteString(`\n`)
		case '\r':
			b.WriteString(`\r`)
		case '\t':
			b.WriteString(`\t`)
		default:
			if r < 0x20 {
				fmt.Fprintf(b, `\u%04x`, r)
			} else {
				b.WriteRune(r)
			}
		}
	}
	b.WriteByte('"')
}
