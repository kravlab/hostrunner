package settings_test

import (
	"errors"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/kravlab/hostrunner/internal/settings"
)

// Each --id-label adds one entry, in the order given.
func TestResolveTakesTheIDLabelsFromRepeatedFlags(t *testing.T) {
	got, err := parse(t, "--id-label", "a=b", "--id-label", "c=d,e").Resolve(env(nil), noWorkspace)
	want := []string{"a=b", "c=d,e"}
	if err != nil || !slices.Equal(got.IDLabels, want) {
		t.Fatalf("got %q, %v; want %q", got.IDLabels, err, want)
	}
}

// HOSTRUNNER_ID_LABEL is a YAML flow sequence, as in a settings file, so a
// quoted entry may hold a comma.
func TestResolveTakesTheIDLabelsFromAFlowSequenceVariable(t *testing.T) {
	got, err := parse(t).Resolve(env(map[string]string{"HOSTRUNNER_ID_LABEL": `[a=b, "c=d,e"]`}), noWorkspace)
	want := []string{"a=b", "c=d,e"}
	if err != nil || !slices.Equal(got.IDLabels, want) {
		t.Fatalf("got %q, %v; want %q", got.IDLabels, err, want)
	}
}

// A settings file gives id_label as a YAML sequence: the workspace
// settings file, the workspace's section of the host settings file and
// its common part.
func TestResolveTakesTheIDLabelsFromEverySettingsFile(t *testing.T) {
	ws := t.TempDir()
	const list = "id_label: [a=b, \"c=d,e\"]"
	tests := []struct {
		name         string
		host, wsFile string
	}{
		{"common part", list + "\n", ""},
		{"section", section(ws, list), ""},
		{"workspace file", "", "id_label:\n  - a=b\n  - c=d,e\n"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			vars := map[string]string{"HOSTRUNNER_SETTINGS": writeFile(t, tt.host)}
			if tt.wsFile != "" {
				vars["HOSTRUNNER_WORKSPACE_SETTINGS"] = writeFile(t, tt.wsFile)
			}
			got, err := parse(t).Resolve(env(vars), ws)
			want := []string{"a=b", "c=d,e"}
			if err != nil || !slices.Equal(got.IDLabels, want) {
				t.Fatalf("got %q, %v; want %q", got.IDLabels, err, want)
			}
		})
	}
}

// The most specific source that sets id_label gives its whole list: the
// lists of different sources are never merged.
func TestResolveTakesTheIDLabelsWholeFromTheHighestSource(t *testing.T) {
	ws := t.TempDir()
	vars := map[string]string{
		"HOSTRUNNER_SETTINGS":           writeFile(t, "id_label: [common=1]\n"+section(ws, "id_label: [section=2]")),
		"HOSTRUNNER_WORKSPACE_SETTINGS": writeFile(t, "id_label: [file=3, more=3]\n"),
	}
	got, err := parse(t).Resolve(env(vars), ws)
	if want := []string{"file=3", "more=3"}; err != nil || !slices.Equal(got.IDLabels, want) {
		t.Fatalf("files: got %q, %v; want %q", got.IDLabels, err, want)
	}
	vars["HOSTRUNNER_ID_LABEL"] = "[var=4]"
	got, err = parse(t).Resolve(env(vars), ws)
	if want := []string{"var=4"}; err != nil || !slices.Equal(got.IDLabels, want) {
		t.Fatalf("variable: got %q, %v; want %q", got.IDLabels, err, want)
	}
	got, err = parse(t, "--id-label", "flag=5").Resolve(env(vars), ws)
	if want := []string{"flag=5"}; err != nil || !slices.Equal(got.IDLabels, want) {
		t.Fatalf("flag: got %q, %v; want %q", got.IDLabels, err, want)
	}
}

// A list that is not a YAML sequence of strings is an error naming its
// source: invalid YAML or a single value in HOSTRUNNER_ID_LABEL, a single
// value or a mapping in a file.
func TestResolveRefusesAnIDLabelThatIsNotASequence(t *testing.T) {
	notList, mapping := writeFile(t, "id_label: a=b\n"), writeFile(t, "id_label:\n  a: b\n")
	tests := []struct {
		name string
		vars map[string]string
		want string
	}{
		{"invalid yaml variable", map[string]string{"HOSTRUNNER_ID_LABEL": "[a=b"}, "HOSTRUNNER_ID_LABEL: invalid list: yaml: "},
		{"single value variable", map[string]string{"HOSTRUNNER_ID_LABEL": "a=b"}, "HOSTRUNNER_ID_LABEL: invalid list: not a sequence (line 1)"},
		{"single value in a file", map[string]string{"HOSTRUNNER_SETTINGS": notList}, "settings file " + notList + ": id_label: invalid list: not a sequence (line 1)"},
		{"mapping in a file", map[string]string{"HOSTRUNNER_SETTINGS": mapping}, "settings file " + mapping + ": id_label: invalid list: not a sequence (line 2)"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := parse(t).Resolve(env(tt.vars), noWorkspace)
			if err == nil || !strings.HasPrefix(err.Error(), tt.want) {
				t.Fatalf("got %v, want an error starting with %q", err, tt.want)
			}
			if _, ok := errors.AsType[*settings.FlagError](err); ok {
				t.Fatalf("got %v as a flag error", err)
			}
		})
	}
}

// An id_label entry without `=` or with an empty name, or two entries of
// one name with different values, is an error naming the source, the
// flag's a *FlagError; the same entry twice is accepted.
func TestResolveRefusesInvalidIDLabels(t *testing.T) {
	tests := []struct {
		name    string
		entries []string
		problem string
	}{
		{"no =", []string{"ab"}, `id label "ab": no '=' between name and value`},
		{"empty name", []string{"=b"}, `id label "=b": empty name`},
		{"two values", []string{"a=b", "a=c"}, `id label "a": two values, "b" and "c"`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var flags []string
			for _, e := range tt.entries {
				flags = append(flags, "--id-label", e)
			}
			_, err := parse(t, flags...).Resolve(env(nil), noWorkspace)
			if _, ok := errors.AsType[*settings.FlagError](err); !ok || err.Error() != "--id-label: "+tt.problem {
				t.Errorf("flag: got %v, want a flag error --id-label: %s", err, tt.problem)
			}
			list := `["` + strings.Join(tt.entries, `", "`) + `"]`
			_, err = parse(t).Resolve(env(map[string]string{"HOSTRUNNER_ID_LABEL": list}), noWorkspace)
			if err == nil || err.Error() != "HOSTRUNNER_ID_LABEL: "+tt.problem {
				t.Errorf("variable: got %v, want HOSTRUNNER_ID_LABEL: %s", err, tt.problem)
			}
			path := writeFile(t, "id_label: "+list+"\n")
			_, err = parse(t).Resolve(env(map[string]string{"HOSTRUNNER_WORKSPACE_SETTINGS": path}), noWorkspace)
			if want := "settings file " + path + ": id_label: " + tt.problem; err == nil || err.Error() != want {
				t.Errorf("file: got %v, want %s", err, want)
			}
		})
	}
	got, err := parse(t, "--id-label", "a=b", "--id-label", "a=b").Resolve(env(nil), noWorkspace)
	if want := []string{"a=b", "a=b"}; err != nil || !slices.Equal(got.IDLabels, want) {
		t.Errorf("the same entry twice: got %q, %v; want %q", got.IDLabels, err, want)
	}
}

// An --id-label entry that is not valid UTF-8 is a flag error: the
// settings could not keep it unchanged (the arm settings are JSON). Only
// the flag is tested, as YAML sources refuse invalid UTF-8 themselves.
func TestResolveRefusesAnIDLabelFlagThatIsNotValidUTF8(t *testing.T) {
	_, err := parse(t, "--id-label", "a=\xff").Resolve(env(nil), noWorkspace)
	if _, ok := errors.AsType[*settings.FlagError](err); !ok || err.Error() != `--id-label: id label "a=\xff": not valid UTF-8` {
		t.Errorf("got %v, want a flag error --id-label: id label \"a=\\xff\": not valid UTF-8", err)
	}
}

// devcontainerID is a devcontainer id of the right form: 52 characters of
// 0-9a-v.
const devcontainerID = "0123456789abcdefghijklmnopqrstuv0123456789abcdefghij"

// devcontainer_id comes from every source, the highest winning.
func TestResolveTakesTheDevcontainerIDFromEverySource(t *testing.T) {
	ws := t.TempDir()
	idOf := func(c byte) string { return strings.Repeat(string(c), 52) }
	tests := []struct {
		name         string
		host, wsFile string
		vars         map[string]string
		flags        []string
		want         string
	}{
		{"none", "", "", nil, nil, ""},
		{"common part", "devcontainer_id: " + idOf('a') + "\n", "", nil, nil, idOf('a')},
		{"section", "devcontainer_id: " + idOf('a') + "\n" + section(ws, "devcontainer_id: "+idOf('b')), "", nil, nil, idOf('b')},
		{"workspace file", section(ws, "devcontainer_id: "+idOf('b')), "devcontainer_id: " + idOf('c') + "\n", nil, nil, idOf('c')},
		{"variable", "", "devcontainer_id: " + idOf('c') + "\n", map[string]string{"HOSTRUNNER_DEVCONTAINER_ID": idOf('d')}, nil, idOf('d')},
		{"flag", "", "", map[string]string{"HOSTRUNNER_DEVCONTAINER_ID": idOf('d')}, []string{"--devcontainer-id", devcontainerID}, devcontainerID},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			vars := map[string]string{"HOSTRUNNER_SETTINGS": writeFile(t, tt.host)}
			if tt.wsFile != "" {
				vars["HOSTRUNNER_WORKSPACE_SETTINGS"] = writeFile(t, tt.wsFile)
			}
			maps.Copy(vars, tt.vars)
			got, err := parse(t, tt.flags...).Resolve(env(vars), ws)
			if err != nil || got.DevcontainerID != tt.want {
				t.Fatalf("got %q, %v; want %q", got.DevcontainerID, err, tt.want)
			}
		})
	}
}

// A devcontainer_id that is not 52 characters of 0-9a-v is an error naming
// its source, the flag's a *FlagError.
func TestResolveRefusesAnInvalidDevcontainerID(t *testing.T) {
	ws := t.TempDir()
	const (
		short   = "abc"
		problem = `devcontainer id "abc": 3 characters, want 52`
	)
	wide := strings.Repeat("w", 52)
	wsFile, host := writeFile(t, "devcontainer_id: "+short+"\n"), writeFile(t, "devcontainer_id: "+wide+"\n")
	withSection := writeFile(t, section(ws, "devcontainer_id: "+short))
	tests := []struct {
		name  string
		vars  map[string]string
		flags []string
		want  string
	}{
		{"flag", nil, []string{"--devcontainer-id", short}, "--devcontainer-id: " + problem},
		{"variable", map[string]string{"HOSTRUNNER_DEVCONTAINER_ID": short}, nil, "HOSTRUNNER_DEVCONTAINER_ID: " + problem},
		{"workspace file", map[string]string{"HOSTRUNNER_WORKSPACE_SETTINGS": wsFile}, nil, "settings file " + wsFile + ": devcontainer_id: " + problem},
		{"section", map[string]string{"HOSTRUNNER_SETTINGS": withSection}, nil, "settings file " + withSection + ": workspaces." + ws + ": devcontainer_id: " + problem},
		{"common part, outside 0-9a-v", map[string]string{"HOSTRUNNER_SETTINGS": host}, nil, "settings file " + host + ": devcontainer_id: devcontainer id \"" + wide + "\": character 'w' outside 0-9a-v"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := parse(t, tt.flags...).Resolve(env(tt.vars), ws)
			if err == nil || err.Error() != tt.want {
				t.Fatalf("got %v, want %q", err, tt.want)
			}
			if _, isFlag := errors.AsType[*settings.FlagError](err); isFlag != (tt.name == "flag") {
				t.Fatalf("got %v, flag error: %v", err, isFlag)
			}
		})
	}
}

// config_file comes from every source, the highest winning. A relative
// path is read against the workspace from every source, the flag
// included, unlike --rules-file's; a ~ from a file or a variable is $HOME.
func TestResolveTakesTheConfigFileFromEverySource(t *testing.T) {
	ws, cwd := t.TempDir(), t.TempDir()
	t.Chdir(cwd)
	tests := []struct {
		name         string
		host, wsFile string
		vars         map[string]string
		flags        []string
		want         string
	}{
		{"none", "", "", nil, nil, ""},
		{"common part, relative", "config_file: .devcontainer/a/devcontainer.json\n", "", nil, nil, filepath.Join(ws, ".devcontainer/a/devcontainer.json")},
		{"common part, ~", "config_file: ~/c.json\n", "", map[string]string{"HOME": "/home/u"}, nil, "/home/u/c.json"},
		{"section, relative", "config_file: common.json\n" + section(ws, "config_file: section.json"), "", nil, nil, filepath.Join(ws, "section.json")},
		{"workspace file, relative", section(ws, "config_file: section.json"), "config_file: ws.json\n", nil, nil, filepath.Join(ws, "ws.json")},
		{"variable, relative", "", "config_file: ws.json\n", map[string]string{"HOSTRUNNER_CONFIG_FILE": "var.json"}, nil, filepath.Join(ws, "var.json")},
		{"variable, absolute", "", "", map[string]string{"HOSTRUNNER_CONFIG_FILE": "/etc/var.json"}, nil, "/etc/var.json"},
		{"flag, relative", "", "", map[string]string{"HOSTRUNNER_CONFIG_FILE": "var.json"}, []string{"--config-file", "b/flag.json"}, filepath.Join(ws, "b/flag.json")},
		{"flag, absolute", "", "", nil, []string{"--config-file", "/etc/flag.json"}, "/etc/flag.json"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			vars := map[string]string{"HOSTRUNNER_SETTINGS": writeFile(t, tt.host)}
			if tt.wsFile != "" {
				vars["HOSTRUNNER_WORKSPACE_SETTINGS"] = writeFile(t, tt.wsFile)
			}
			maps.Copy(vars, tt.vars)
			got, err := parse(t, tt.flags...).Resolve(env(vars), ws)
			if err != nil || got.ConfigFile != tt.want {
				t.Fatalf("got %q, %v; want %q", got.ConfigFile, err, tt.want)
			}
		})
	}
}

// config_file and an id_label entry devcontainer.config_file=<v> that name
// different configs are an error naming both sources, a *FlagError when
// both are flags; the same config, also through a symlink, is accepted.
func TestResolveRefusesAConfigFileOtherThanTheIDLabels(t *testing.T) {
	ws := t.TempDir()
	const problem = `config file "/a/devcontainer.json" and id label "devcontainer.config_file=/b/devcontainer.json" name different devcontainer configs`
	host := writeFile(t, "config_file: /a/devcontainer.json\n")
	withSection := writeFile(t, section(ws, "id_label: [x=y, devcontainer.config_file=/b/devcontainer.json]"))
	wsFile := writeFile(t, "config_file: /a/devcontainer.json\n")
	tests := []struct {
		name  string
		vars  map[string]string
		flags []string
		want  string
	}{
		{"flags", nil, []string{"--config-file", "/a/devcontainer.json", "--id-label", "devcontainer.config_file=/b/devcontainer.json"}, "--config-file and --id-label: " + problem},
		{"file and variable", map[string]string{"HOSTRUNNER_SETTINGS": host, "HOSTRUNNER_ID_LABEL": "[devcontainer.config_file=/b/devcontainer.json]"}, nil, "settings file " + host + ": config_file and HOSTRUNNER_ID_LABEL: " + problem},
		{"workspace file and section", map[string]string{"HOSTRUNNER_SETTINGS": withSection, "HOSTRUNNER_WORKSPACE_SETTINGS": wsFile}, nil, "settings file " + wsFile + ": config_file and settings file " + withSection + ": workspaces." + ws + ": id_label: " + problem},
		{"flag and file", map[string]string{"HOSTRUNNER_SETTINGS": withSection}, []string{"--config-file", "/a/devcontainer.json"}, "--config-file and settings file " + withSection + ": workspaces." + ws + ": id_label: " + problem},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := parse(t, tt.flags...).Resolve(env(tt.vars), ws)
			if err == nil || err.Error() != tt.want {
				t.Fatalf("got %v, want %q", err, tt.want)
			}
			if _, isFlag := errors.AsType[*settings.FlagError](err); isFlag != (tt.name == "flags") {
				t.Fatalf("got %v, flag error: %v", err, isFlag)
			}
		})
	}
	config := filepath.Join(ws, "devcontainer.json")
	if err := os.WriteFile(config, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(t.TempDir(), "link.json")
	if err := os.Symlink(config, link); err != nil {
		t.Fatal(err)
	}
	for _, label := range []string{config, link} {
		got, err := parse(t, "--config-file", "devcontainer.json", "--id-label", "devcontainer.config_file="+label).Resolve(env(nil), ws)
		if err != nil || got.ConfigFile != config {
			t.Errorf("the same config as %s: got %q, %v; want %q", label, got.ConfigFile, err, config)
		}
	}
}

// ArmSettings and AllowedSettings carry each key of the container selector
// that is set: id_label as a JSON array of its entries sorted without
// repeats, so that the same selector in any order writes the same string,
// the characters YAML reads only escaped written as \u escapes,
// config_file as its absolute path and devcontainer_id as given. A key
// that is not set is left out.
func TestArmAndAllowedSettingsCarryTheSelectorWhenSet(t *testing.T) {
	const ws = "/w"
	for _, tt := range []struct {
		name  string
		flags []string
		want  map[string]string
	}{
		{"unset", nil, map[string]string{}},
		{"id labels", []string{"--id-label", "b=2", "--id-label", "a=1,x", "--id-label", "b=2"}, map[string]string{"id_label": `["a=1,x","b=2"]`}},
		{"id labels in another order", []string{"--id-label", "a=1,x", "--id-label", "b=2"}, map[string]string{"id_label": `["a=1,x","b=2"]`}},
		{"id label YAML reads only escaped", []string{"--id-label", "a=\x7f\u0085\ufffe"}, map[string]string{"id_label": `["a=\u007f\u0085\ufffe"]`}},
		{"config file", []string{"--config-file", "c/devcontainer.json"}, map[string]string{"config_file": "/w/c/devcontainer.json"}},
		{"devcontainer id", []string{"--devcontainer-id", devcontainerID}, map[string]string{"devcontainer_id": devcontainerID}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got, err := parse(t, tt.flags...).Resolve(env(nil), ws)
			if err != nil {
				t.Fatal(err)
			}
			for name, m := range map[string]map[string]string{"ArmSettings": got.ArmSettings(), "AllowedSettings": got.AllowedSettings()} {
				for _, key := range []string{"id_label", "config_file", "devcontainer_id"} {
					if v, ok := m[key]; v != tt.want[key] || ok != (tt.want[key] != "") {
						t.Errorf("%s: got %s %q (present %v), want %q", name, key, v, ok, tt.want[key])
					}
				}
			}
		})
	}
}

// The keys of the container selector, and they alone, are left out of the
// arm and allowed settings when unset.
func TestOmittedWhenUnsetNamesTheSelectorKeys(t *testing.T) {
	for _, tt := range []struct {
		name string
		want bool
	}{
		{"id_label", true},
		{"config_file", true},
		{"devcontainer_id", true},
		{"rules_file", false},
		{"grace", false},
		{"stopped_inspection_max_age", false},
		{"process", false},
		{"no_such_key", false},
	} {
		if got := settings.OmittedWhenUnset(tt.name); got != tt.want {
			t.Errorf("OmittedWhenUnset(%q) = %v, want %v", tt.name, got, tt.want)
		}
	}
}

// ResolveAsGiven needs no selector flag to read nothing else, as
// TestResolveAsGivenReadsNoOtherSourceWhenFlagsSetEveryKey shows; with
// them it reads nothing else either, reads a relative --config-file
// against the workspace and refuses a config file other than the id
// labels' as a *FlagError.
func TestResolveAsGivenTakesTheSelectorFlagsAsGiven(t *testing.T) {
	getenv := func(name string) string {
		t.Errorf("read %s", name)
		return ""
	}
	broken := writeFile(t, "grase: [\n")
	selectorFlags := []string{"--id-label", "a=b", "--config-file", "c/devcontainer.json", "--devcontainer-id", devcontainerID}
	got, err := parse(t, slices.Concat(everyKey, []string{"--settings", broken}, selectorFlags)...).ResolveAsGiven(getenv, "/w")
	want := givenTimings(givenRules)
	want.IDLabels, want.ConfigFile, want.DevcontainerID = []string{"a=b"}, "/w/c/devcontainer.json", devcontainerID
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v, %v; want %+v", got, err, want)
	}
	conflict := []string{"--config-file", "/a.json", "--id-label", "devcontainer.config_file=/b.json"}
	_, err = parse(t, slices.Concat(everyKey, conflict)...).ResolveAsGiven(getenv, "/w")
	if _, ok := errors.AsType[*settings.FlagError](err); !ok || !strings.HasPrefix(err.Error(), "--config-file and --id-label: ") {
		t.Fatalf("got %v, want a flag error naming --config-file and --id-label", err)
	}
}

// restart has no selector flag, but resolves the new daemon's selector
// from the other sources, checked as up's.
func TestRestartResolvesTheNewDaemonsSelector(t *testing.T) {
	ws := t.TempDir()
	f := parseWith(t, (*settings.Flags).RegisterRestart)
	got, err := f.Resolve(env(map[string]string{"HOSTRUNNER_ID_LABEL": "[a=b]"}), ws)
	if want := []string{"a=b"}; err != nil || !slices.Equal(got.IDLabels, want) {
		t.Fatalf("got %q, %v; want %q", got.IDLabels, err, want)
	}
	_, err = f.Resolve(env(map[string]string{"HOSTRUNNER_ID_LABEL": "[ab]"}), ws)
	if want := `HOSTRUNNER_ID_LABEL: id label "ab": no '=' between name and value`; err == nil || err.Error() != want {
		t.Fatalf("got %v, want %q", err, want)
	}
}
