package settings_test

import (
	"errors"
	"flag"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kravlab/hostrunner/internal/settings"
)

// restart takes the flags of stop, the paths of the new daemon's
// settings files, --workspace-settings and --rules-file with --config,
// the new daemon's --mount-check, --no-mount-check and --process, and the
// flags of its container selector, --id-label, --config-file and
// --devcontainer-id.
func TestRegisterRestartAddsTheFlagsOfStopAndTheDaemonsPaths(t *testing.T) {
	var f settings.Flags
	fs := flag.NewFlagSet("restart", flag.ContinueOnError)
	f.RegisterRestart(fs)
	var got []string
	fs.VisitAll(func(fl *flag.Flag) { got = append(got, fl.Name) })
	if want := []string{"config", "config-file", "devcontainer-id", "id-label", "mount-check", "no-mount-check", "process", "rules-file", "runtime-root", "settings", "stop-timeout", "workspace-settings"}; !slices.Equal(got, want) {
		t.Fatalf("got %q, want %q", got, want)
	}
	if got, want := settings.RestartUsage(), "[--settings <path>] [--workspace-settings <path>] "+
		"[--rules-file <path>] [--mount-check | --no-mount-check] [--process <own|shared|per-request>] "+
		"[--id-label <name=value>]... [--config-file <path>] [--devcontainer-id <id>] "+
		"[--runtime-root <path>] [--stop-timeout <duration>]"; got != want {
		t.Fatalf("RestartUsage: got %q, want %q", got, want)
	}
}

// restart resolves its own settings with ResolveHost and the new
// daemon's, for the old daemon's workspace, with Resolve: each reads
// the keys and the flags of its own alone, but the stop timeout, which
// the new daemon's up takes as restart does.
func TestRestartResolvesItsSettingsAndTheNewDaemonsApart(t *testing.T) {
	ws := t.TempDir()
	host := writeFile(t, "stop_timeout: 1m\ngrace: 2m\n"+section(ws, "poll_interval: 3s"))
	wsFile := writeFile(t, "ask_timeout: 4m\n")
	f := parseWith(t, (*settings.Flags).RegisterRestart,
		"--settings", host, "--workspace-settings", wsFile, "--rules-file", "/r/hostrun.yaml", "--runtime-root", "/root")
	vars := env(withXDG(map[string]string{"HOSTRUNNER_READY_TIMEOUT": "5s"}))

	own, err := f.ResolveHost(vars)
	if want := (settings.Settings{RuntimeRoot: "/root", StopTimeout: time.Minute}); err != nil || !reflect.DeepEqual(own, want) {
		t.Fatalf("ResolveHost: got %+v, %v; want %+v", own, err, want)
	}
	got, err := f.Resolve(vars, ws)
	want := defaults
	want.RulesFile, want.Grace, want.PollInterval, want.AskTimeout, want.ReadyTimeout = "/r/hostrun.yaml", 2*time.Minute, 3*time.Second, 4*time.Minute, 5*time.Second
	want.StopTimeout = time.Minute
	if err != nil || !reflect.DeepEqual(got.Settings, want) {
		t.Fatalf("Resolve: got %+v, %v; want %+v", got, err, want)
	}
}

// A relative --rules-file or --config of restart is read against the
// current directory, as for up.
func TestRestartRulesFileFlagIsReadAgainstTheCurrentDirectory(t *testing.T) {
	got, err := parseWith(t, (*settings.Flags).RegisterRestart, "--config", "rules.yaml").Resolve(env(nil), noWorkspace)
	if abs, _ := filepath.Abs("rules.yaml"); err != nil || got.RulesFile != abs {
		t.Fatalf("got %q, %v; want %q", got.RulesFile, err, abs)
	}
}

// A relative --workspace-settings of restart is read against the current
// directory, not the old daemon's workspace, as for up.
func TestRestartWorkspaceSettingsFlagIsReadAgainstTheCurrentDirectory(t *testing.T) {
	file := writeFile(t, "grace: 7m\n")
	t.Chdir(filepath.Dir(file))
	got, err := parseWith(t, (*settings.Flags).RegisterRestart, "--workspace-settings", filepath.Base(file)).Resolve(env(nil), t.TempDir())
	if err != nil || got.Grace != 7*time.Minute {
		t.Fatalf("got grace %v, %v; want 7m0s from the file beside", got.Grace, err)
	}
}

// restart's --process chooses the process of the new daemon, over the
// host settings file.
func TestRestartProcessFlagChoosesTheNewDaemonsProcess(t *testing.T) {
	file := writeFile(t, "process: own\n")
	got, err := parseWith(t, (*settings.Flags).RegisterRestart, "--settings", file, "--process", "shared").Resolve(env(nil), noWorkspace)
	if err != nil || got.Process != settings.ProcessShared {
		t.Fatalf("got process %q, %v; want %q", got.Process, err, settings.ProcessShared)
	}
}

// restart's new daemon keeps the container selector of the running
// daemon, as it reports it; every other setting resolves as Resolve
// resolves it.
func TestResolveRestartKeepsTheRunningDaemonsSelector(t *testing.T) {
	host := writeFile(t, "grace: 2m\n")
	f := parseWith(t, (*settings.Flags).RegisterRestart, "--settings", host)
	running := map[string]string{
		"id_label":        `["a=b","c=d"]`,
		"config_file":     "/w/devcontainer.json",
		"devcontainer_id": devcontainerID,
	}
	got, err := f.ResolveRestart(env(nil), noWorkspace, running)
	want := defaults
	want.Grace, want.StopTimeout = 2*time.Minute, settings.DefaultStopTimeout
	want.IDLabels, want.ConfigFile, want.DevcontainerID = []string{"a=b", "c=d"}, "/w/devcontainer.json", devcontainerID
	if err != nil || !reflect.DeepEqual(got.Settings, want) {
		t.Fatalf("got %+v, %v; want %+v", got.Settings, err, want)
	}
}

// A selector key the running daemon lacks stays unset in the new daemon,
// even when the host settings file, its section for the workspace, the
// workspace settings file or a variable sets it; so it does when the
// running daemon reports no settings at all (an older daemon).
func TestResolveRestartLeavesUnsetASelectorKeyTheRunningDaemonLacks(t *testing.T) {
	ws := t.TempDir()
	host := writeFile(t, "devcontainer_id: "+devcontainerID+"\n"+section(ws, "id_label: [a=b]"))
	wsFile := writeFile(t, "config_file: /w/devcontainer.json\n")
	vars := map[string]string{
		"HOSTRUNNER_ID_LABEL":        "[c=d]",
		"HOSTRUNNER_CONFIG_FILE":     "/v/devcontainer.json",
		"HOSTRUNNER_DEVCONTAINER_ID": strings.Repeat("v", 52),
	}
	tests := []struct {
		name    string
		running map[string]string
	}{
		{"no settings reported", nil},
		{"no selector reported", map[string]string{"grace": "1m0s"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := parseWith(t, (*settings.Flags).RegisterRestart, "--settings", host, "--workspace-settings", wsFile)
			got, err := f.ResolveRestart(env(vars), ws, tt.running)
			if err != nil || got.IDLabels != nil || got.ConfigFile != "" || got.DevcontainerID != "" {
				t.Fatalf("got %q, %q, %q, %v; want no selector", got.IDLabels, got.ConfigFile, got.DevcontainerID, err)
			}
		})
	}
}

// Each selector flag of restart replaces the value of its key alone; the
// other keys stay those of the running daemon.
func TestResolveRestartSelectorFlagReplacesOnlyItsKey(t *testing.T) {
	running := map[string]string{
		"id_label":        `["a=b"]`,
		"config_file":     "/w/devcontainer.json",
		"devcontainer_id": devcontainerID,
	}
	otherID := strings.Repeat("v", 52)
	tests := []struct {
		name       string
		flags      []string
		wantLabels []string
		wantConfig string
		wantID     string
	}{
		{"--id-label", []string{"--id-label", "x=y", "--id-label", "z=1"}, []string{"x=y", "z=1"}, "/w/devcontainer.json", devcontainerID},
		{"--config-file", []string{"--config-file", "/other/devcontainer.json"}, []string{"a=b"}, "/other/devcontainer.json", devcontainerID},
		{"--devcontainer-id", []string{"--devcontainer-id", otherID}, []string{"a=b"}, "/w/devcontainer.json", otherID},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := parseWith(t, (*settings.Flags).RegisterRestart, tt.flags...)
			got, err := f.ResolveRestart(env(nil), noWorkspace, running)
			if err != nil || !slices.Equal(got.IDLabels, tt.wantLabels) || got.ConfigFile != tt.wantConfig || got.DevcontainerID != tt.wantID {
				t.Fatalf("got %q, %q, %q, %v; want %q, %q, %q", got.IDLabels, got.ConfigFile, got.DevcontainerID, err, tt.wantLabels, tt.wantConfig, tt.wantID)
			}
		})
	}
}

// A value the running daemon reports that its key refuses is an error
// naming the running daemon as its source, as for a variable or a file.
func TestResolveRestartRefusesAnInvalidValueOfTheRunningDaemon(t *testing.T) {
	tests := []struct {
		name    string
		running map[string]string
		want    string
	}{
		{"devcontainer id", map[string]string{"devcontainer_id": "abc"}, `the running daemon: devcontainer_id: devcontainer id "abc": 3 characters, want 52`},
		{"id label", map[string]string{"id_label": `["ab"]`}, `the running daemon: id_label: id label "ab": no '=' between name and value`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := parseWith(t, (*settings.Flags).RegisterRestart).ResolveRestart(env(nil), noWorkspace, tt.running)
			if err == nil || err.Error() != tt.want {
				t.Fatalf("got %v, want %q", err, tt.want)
			}
		})
	}
}

// --config-file naming another devcontainer config than the running
// daemon's id_label entry devcontainer.config_file=... is an error naming
// both sources; it is no *FlagError, as the id label is not a flag.
func TestResolveRestartRefusesAConfigFileOtherThanTheRunningDaemonsIDLabel(t *testing.T) {
	running := map[string]string{"id_label": `["devcontainer.config_file=/b/devcontainer.json"]`}
	f := parseWith(t, (*settings.Flags).RegisterRestart, "--config-file", "/a/devcontainer.json")
	_, err := f.ResolveRestart(env(nil), noWorkspace, running)
	want := `--config-file and the running daemon: id_label: config file "/a/devcontainer.json" and id label "devcontainer.config_file=/b/devcontainer.json" name different devcontainer configs`
	if err == nil || err.Error() != want {
		t.Fatalf("got %v, want %q", err, want)
	}
	if _, isFlag := errors.AsType[*settings.FlagError](err); isFlag {
		t.Fatalf("got %v, a flag error; the id label is not a flag", err)
	}
}

// --id-label with an entry devcontainer.config_file=... naming another
// devcontainer config than the running daemon's config_file is an error
// naming both sources; it is no *FlagError, as the config file is not a
// flag.
func TestResolveRestartRefusesAnIDLabelOtherThanTheRunningDaemonsConfigFile(t *testing.T) {
	running := map[string]string{"config_file": "/a/devcontainer.json"}
	f := parseWith(t, (*settings.Flags).RegisterRestart, "--id-label", "devcontainer.config_file=/b/devcontainer.json")
	_, err := f.ResolveRestart(env(nil), noWorkspace, running)
	want := `the running daemon: config_file and --id-label: config file "/a/devcontainer.json" and id label "devcontainer.config_file=/b/devcontainer.json" name different devcontainer configs`
	if err == nil || err.Error() != want {
		t.Fatalf("got %v, want %q", err, want)
	}
	if _, isFlag := errors.AsType[*settings.FlagError](err); isFlag {
		t.Fatalf("got %v, a flag error; the config file is not a flag", err)
	}
}

// The id labels the running daemon reports, as ArmSettings writes them (a
// JSON array), come back unchanged, whatever characters a YAML flow
// sequence treats specially they hold.
func TestResolveRestartKeepsTheRunningDaemonsIDLabelsAsTheyAre(t *testing.T) {
	tests := []struct {
		name  string
		entry string
	}{
		{"comma", "a=b,c"},
		{"colon and space", "a=b: c"},
		{"hash", "a=#b"},
		{"double quotes", `a="b"`},
		{"html characters JSON escapes", "a=<b&c>"},
		{"backslash", `a=b\c`},
		{"brackets and braces", "a=[b]{c}"},
		{"empty value", "a="},
		{"delete, which YAML allows only escaped", "a=b\x7fc"},
		{"a C1 control, which YAML allows only escaped", "a=b\u0086c"},
		{"next line, a line break to YAML", "a=b\u0085c"},
		{"noncharacters, which YAML allows only escaped", "a=b\ufffec\uffff"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			daemon := defaults
			daemon.IDLabels = []string{tt.entry}
			got, err := parseWith(t, (*settings.Flags).RegisterRestart).ResolveRestart(env(nil), noWorkspace, daemon.ArmSettings())
			if err != nil || !slices.Equal(got.IDLabels, []string{tt.entry}) {
				t.Fatalf("got %q, %v; want %q", got.IDLabels, err, []string{tt.entry})
			}
		})
	}
}

// restart does not take a selector key from a settings file or a
// variable (see ResolveRestart), and tells which values of them it
// ignored, as the errors name their sources, in source order.
func TestResolveRestartReportsTheSelectorValuesItIgnored(t *testing.T) {
	wsFile := writeFile(t, "devcontainer_id: "+devcontainerID+"\n")
	vars := map[string]string{"HOSTRUNNER_CONFIG_FILE": "/v/devcontainer.json"}
	f := parseWith(t, (*settings.Flags).RegisterRestart, "--workspace-settings", wsFile)
	got, err := f.ResolveRestart(env(vars), noWorkspace, nil)
	want := []string{"settings file " + wsFile + ": devcontainer_id", "HOSTRUNNER_CONFIG_FILE"}
	if err != nil || !slices.Equal(got.IgnoredSelector, want) {
		t.Fatalf("got %q, %v; want %q", got.IgnoredSelector, err, want)
	}
}

// restart reports nothing when no source sets a key of the container
// selector, whatever else they set and the running daemon reports.
func TestResolveRestartReportsNoSelectorValueWhenNoSourceSetsOne(t *testing.T) {
	host := writeFile(t, "grace: 2m\n")
	vars := map[string]string{"HOSTRUNNER_POLL_INTERVAL": "3s"}
	f := parseWith(t, (*settings.Flags).RegisterRestart, "--settings", host)
	running := map[string]string{"config_file": "/w/devcontainer.json"}
	got, err := f.ResolveRestart(env(vars), noWorkspace, running)
	if err != nil || len(got.IgnoredSelector) != 0 {
		t.Fatalf("got %q, %v; want none", got.IgnoredSelector, err)
	}
}

// A selector key a restart flag sets is not ignored: the flag wins, as
// for every key, so it is not reported, though a file and a variable set
// it too; a key no flag sets still is.
func TestResolveRestartDoesNotReportASelectorKeyItsFlagSets(t *testing.T) {
	host := writeFile(t, "config_file: /h/devcontainer.json\n")
	vars := map[string]string{
		"HOSTRUNNER_CONFIG_FILE":     "/v/devcontainer.json",
		"HOSTRUNNER_DEVCONTAINER_ID": devcontainerID,
	}
	f := parseWith(t, (*settings.Flags).RegisterRestart, "--settings", host, "--config-file", "/f/devcontainer.json")
	got, err := f.ResolveRestart(env(vars), noWorkspace, nil)
	want := []string{"HOSTRUNNER_DEVCONTAINER_ID"}
	if err != nil || !slices.Equal(got.IgnoredSelector, want) {
		t.Fatalf("got %q, %v; want %q", got.IgnoredSelector, err, want)
	}
}

// The host settings file's common part and its section for the workspace
// are sources of their own, in source order before the workspace settings
// file and the variables.
func TestResolveRestartReportsTheHostFilesSelectorValuesInSourceOrder(t *testing.T) {
	ws := t.TempDir()
	host := writeFile(t, "config_file: /h/devcontainer.json\n"+section(ws, "id_label: [a=b]"))
	wsFile := writeFile(t, "devcontainer_id: "+devcontainerID+"\n")
	f := parseWith(t, (*settings.Flags).RegisterRestart, "--settings", host, "--workspace-settings", wsFile)
	got, err := f.ResolveRestart(env(nil), ws, nil)
	want := []string{
		"settings file " + host + ": config_file",
		"settings file " + host + ": workspaces." + ws + ": id_label",
		"settings file " + wsFile + ": devcontainer_id",
	}
	if err != nil || !slices.Equal(got.IgnoredSelector, want) {
		t.Fatalf("got %q, %v; want %q", got.IgnoredSelector, err, want)
	}
}

// Resolve, which takes the selector from every source, ignores none.
func TestResolveReportsNoIgnoredSelectorValue(t *testing.T) {
	vars := map[string]string{"HOSTRUNNER_CONFIG_FILE": "/v/devcontainer.json"}
	got, err := parseWith(t, (*settings.Flags).RegisterRestart).Resolve(env(vars), noWorkspace)
	if err != nil || len(got.IgnoredSelector) != 0 {
		t.Fatalf("got %q, %v; want none", got.IgnoredSelector, err)
	}
}
