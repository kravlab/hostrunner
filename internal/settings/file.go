package settings

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"

	"go.yaml.in/yaml/v3"
)

// readHostFile reads the host settings file hostFile names: its common
// part and its section for workspace (see workspaceSection), empty when
// it has none. A missing default file sets nothing, a missing named one
// is an error.
func readHostFile(in scopes, named, workspace string, getenv func(string) string) (common, section sourced, err error) {
	path, required := hostFile(named, getenv)
	if path == "" {
		return sourced{}, sourced{}, nil
	}
	l, sections, err := readNamed(in, path, required, commonPart)
	if err != nil {
		return sourced{}, sourced{}, err
	}
	match, err := workspaceSection(sections, path, workspace, getenv)
	if err != nil {
		return sourced{}, sourced{}, err
	}
	common = sourced{l, inFile(path, "")}
	if match != "" {
		section = sourced{sections[match], inFile(path, "workspaces."+match+": ")}
	}
	return common, section, nil
}

// inFile names a key of the settings file at path, within the part of it
// where says (empty for its top level) in errors:
// `settings file <path>: workspaces.<section>: grace`.
func inFile(path, where string) func(key) string {
	return func(k key) string { return "settings file " + path + ": " + where + k.name }
}

// part is the part of a settings file a mapping of settings is, which
// says what it may hold.
type part int

const (
	commonPart    part = iota // the common, top-level part of the host settings file
	sectionPart               // a workspace section of the host settings file
	workspacePart             // the workspace settings file, which the container could write
)

// allowedIn says whether the part p of a settings file may set k: a key
// only the common part may set (see scope.commonOnly) no other part, and
// a key only the host settings file may set (see key.hostOnly) not the
// workspace settings file; every other key every part.
func (k key) allowedIn(p part) bool {
	switch {
	case k.scope.commonOnly():
		return p == commonPart
	case k.hostOnly:
		return p != workspacePart
	}
	return true
}

// onlyAllowed is the problem with k in a part that may not set it (see
// allowedIn), naming the parts that may: `only allowed in the common part
// of the host settings file`.
func (k key) onlyAllowed() string {
	if k.scope.commonOnly() {
		return "only allowed in the common part of the host settings file"
	}
	return "only allowed in the host settings file"
}

// readNamed reads the settings file at path as readFile does, except
// that a missing file sets nothing unless it is required.
func readNamed(in scopes, path string, required bool, p part) (layer, map[string]layer, error) {
	l, sections, err := readFile(in, path, p)
	if !required && errors.Is(err, fs.ErrNotExist) {
		return nil, nil, nil
	}
	return l, sections, err
}

// hostFile is the host settings file: named (the --settings flag) when
// given, else $HOSTRUNNER_SETTINGS, both of which must exist (required),
// else $XDG_CONFIG_HOME/hostrunner/settings.yaml, or
// $HOME/.config/hostrunner/settings.yaml when XDG_CONFIG_HOME is empty,
// which may be missing. With neither variable set there is no default
// file: path is empty.
func hostFile(named string, getenv func(string) string) (path string, required bool) {
	if named != "" {
		return named, true
	}
	if p := getenv("HOSTRUNNER_SETTINGS"); p != "" {
		return p, true
	}
	dir := getenv("XDG_CONFIG_HOME")
	if dir == "" {
		home := getenv("HOME")
		if home == "" {
			return "", false
		}
		dir = filepath.Join(home, ".config")
	}
	return filepath.Join(dir, "hostrunner", "settings.yaml"), false
}

// readFile reads the settings file at path: a YAML mapping of snake_case
// keys, durations as strings with a unit (`grace: 1m30s`), bools as YAML
// bools, integers as YAML integers; only the keys of in are read, the
// others must be known keys. p is the part the file's top level is: the
// common part of the host settings file may also hold `workspaces`, a
// mapping from a workspace path to a mapping of settings, returned as
// sections by path as written. An empty file sets nothing. A file that
// cannot be read keeps its error (fs.ErrNotExist for a missing one); an
// unknown key, a key given twice or an invalid value is an error naming
// the file, the section if any, and the key: `settings file
// /p/settings.yaml: workspaces./home/u/app: grase: unknown key`.
func readFile(in scopes, path string, p part) (layer, map[string]layer, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, nil, fmt.Errorf("settings file: %w", err)
	}
	where := "settings file " + path + ": "
	var doc yaml.Node
	if err := yaml.Unmarshal(data, &doc); err != nil {
		return nil, nil, fmt.Errorf("%s%v", where, err)
	}
	if len(doc.Content) == 0 { // empty, or comments only
		return layer{}, nil, nil
	}
	return readSettings(in, doc.Content[0], where, p)
}

// readSettings reads m, a mapping of settings, into a layer; where
// begins its errors (`settings file P: ` or, in a section, `settings
// file P: workspaces./home/u/app: `), and p is the part m is. The common
// part of the host settings file may hold `workspaces`, read into
// sections; every part refuses the keys it may not set (see
// key.allowedIn), and a command that knows no workspace skips the
// sections unread. A key outside in, which the
// command does not take, is neither read nor checked.
func readSettings(in scopes, m *yaml.Node, where string, p part) (layer, map[string]layer, error) {
	if m.Kind != yaml.MappingNode {
		return nil, nil, fmt.Errorf("%snot a mapping of settings (line %d)", where, m.Line)
	}
	fail := func(name, problem string) error { return fmt.Errorf("%s%s: %s", where, name, problem) }
	l := layer{}
	seen := map[string]bool{}
	var sections map[string]layer
	for i := 0; i+1 < len(m.Content); i += 2 {
		name, value := m.Content[i].Value, m.Content[i+1]
		if p == commonPart && name == "workspaces" {
			if seen[name] {
				return nil, nil, fail(name, "given twice")
			}
			seen[name] = true
			if !in.knowWorkspace() { // the sections hold no key the command takes
				continue
			}
			s, err := readSections(in, value, where)
			if err != nil {
				return nil, nil, err
			}
			sections = s
			continue
		}
		k, ok := lookup(name)
		if !ok {
			return nil, nil, fail(name, "unknown key")
		}
		if !k.allowedIn(p) {
			return nil, nil, fail(name, k.onlyAllowed())
		}
		if seen[name] {
			return nil, nil, fail(name, "given twice")
		}
		seen[name] = true
		if !in.takes(k) {
			continue
		}
		v, err := nodeValue(k, value)
		if err != nil {
			return nil, nil, fmt.Errorf("%s%s: %w", where, name, err)
		}
		l[name] = v
	}
	return l, sections, nil
}

// readSections reads m, the `workspaces` of the host settings file whose
// errors begin with where, into a layer per workspace path as written;
// every section is read, whichever workspace it names.
func readSections(in scopes, m *yaml.Node, where string) (map[string]layer, error) {
	if m.Kind != yaml.MappingNode {
		return nil, fmt.Errorf("%sworkspaces: not a mapping of workspaces (line %d)", where, m.Line)
	}
	sections := map[string]layer{}
	for i := 0; i+1 < len(m.Content); i += 2 {
		path := m.Content[i].Value
		if _, dup := sections[path]; dup {
			return nil, fmt.Errorf("%sworkspaces.%s: given twice", where, path)
		}
		l, _, err := readSettings(in, m.Content[i+1], where+"workspaces."+path+": ", sectionPart)
		if err != nil {
			return nil, err
		}
		sections[path] = l
	}
	return sections, nil
}

// nodeValue reads n as a value of the key setting. YAML would read a bare
// number into a time.Duration as nanoseconds and `yes` into a bool, so the
// node's tag must match: a string for a duration, a bool for a bool, an
// integer for an integer. A list is a YAML sequence of strings.
func nodeValue(setting key, n *yaml.Node) (any, error) {
	k := setting.kind
	if k == kindList {
		entries, err := listEntries(n)
		if err != nil {
			return nil, err
		}
		return setting.validated(entries)
	}
	want := "!!str" // a duration, a path, a choice or a string
	switch k {
	case kindBool:
		want = "!!bool"
	case kindCount:
		want = "!!int"
	}
	switch {
	case n.Kind != yaml.ScalarNode:
		return nil, fmt.Errorf("invalid %s: not a single value (line %d)", k, n.Line)
	case n.Tag == want:
		return setting.parse(n.Value)
	case n.Tag == "!!null":
		return nil, fmt.Errorf("invalid %s: no value (line %d)", k, n.Line)
	case (k == kindDuration || k == kindOptionalDuration) && (n.Tag == "!!int" || n.Tag == "!!float"):
		return nil, fmt.Errorf("invalid duration %s: give a unit, e.g. 90s", n.Value)
	case n.Tag == "!!str":
		return nil, fmt.Errorf("invalid %s %q", k, n.Value)
	default:
		return nil, fmt.Errorf("invalid %s %s", k, n.Value)
	}
}

// parseList reads raw, the text of a variable, as a list: a YAML
// sequence, written in flow style ([a=b, "c=d,e"]), of strings.
func parseList(raw string) (any, error) {
	var doc yaml.Node
	if err := yaml.Unmarshal([]byte(raw), &doc); err != nil {
		return nil, fmt.Errorf("invalid list: %w", err)
	}
	if len(doc.Content) == 0 { // comments only
		return nil, fmt.Errorf("invalid list %q: not a sequence", raw)
	}
	return listEntries(doc.Content[0])
}

// listEntries reads n, a YAML sequence of strings, as a list; nil when
// it has no entry.
func listEntries(n *yaml.Node) ([]string, error) {
	if n.Kind != yaml.SequenceNode {
		return nil, fmt.Errorf("invalid list: not a sequence (line %d)", n.Line)
	}
	var entries []string
	for _, e := range n.Content {
		if e.Kind != yaml.ScalarNode || e.Tag != "!!str" {
			return nil, fmt.Errorf("invalid list: an entry is not a string (line %d)", e.Line)
		}
		entries = append(entries, e.Value)
	}
	return entries, nil
}
