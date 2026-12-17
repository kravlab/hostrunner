// Package settings resolves what tunes a daemon besides its rules: its
// rules file, its timeouts, whether it rereads the rules file, whether
// it checks its container's mounts and its container selector (id_label,
// config_file and devcontainer_id, each optional, checked as package
// selector checks them); and what tunes stop, restart and
// approve: where they look for daemons, how long they wait for one to
// stop (as up does), and how many tail lines approve shows.
//
// Each key comes from the highest source that sets it (ADR 0008): the
// command's flags (Flags), the HOSTRUNNER_* variables, the workspace
// settings file, the workspace's section of the host settings file, the
// host settings file's common, top-level part, then the built-in
// default. Every source is read into a layer, a partial set of values,
// and resolve stacks the layers; a new source is one more layer, a new
// key one more entry of keys and one more field of Settings. Some keys
// are refused in some parts of the settings files (see key.allowedIn):
// a key the container must not set, such as mount_check, only the host
// settings file may set (see key.hostOnly). An unknown key or an invalid
// value in any source is an error naming the source and the key, and
// keys that contradict each other (config_file and an id label of the
// config file) an error naming the source of each: a daemon must not
// start with settings nobody chose.
package settings

import (
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/kravlab/hostrunner/internal/rulesfile"
	"github.com/kravlab/hostrunner/internal/selector"
)

// Settings are the resolved settings of a daemon, of the up that starts
// it, and of stop, restart and approve; a command's settings hold the
// keys it takes, the others zero.
type Settings struct {
	// RulesFile (rules_file) is the rules file, absolute when the
	// workspace path is.
	RulesFile string
	// StartupTimeout (startup_timeout) is, with --watch, how long to wait
	// for the container to start.
	StartupTimeout time.Duration
	// Grace (grace) is, with --watch, how long the container may be gone.
	Grace time.Duration
	// Reread (reread) is whether to reread the rules file by itself once
	// it changes.
	Reread bool
	// PollInterval (poll_interval) is how often the runtimes are asked
	// (with --watch) and the rules file is looked at.
	PollInterval time.Duration
	// StoppedInspectionMaxAge (stopped_inspection_max_age) is, with
	// --watch, how old an inspection that found an armed container stopped
	// may be before the check of a request inspects it again; zero (the
	// default) means PollInterval.
	StoppedInspectionMaxAge time.Duration
	// AskTimeout (ask_timeout) is how long an approval request waits when
	// its client sets no limit.
	AskTimeout time.Duration
	// RequestTimeout (request_timeout) is how long a new connection may
	// take to send its request.
	RequestTimeout time.Duration
	// ReadyTimeout (ready_timeout) is how long up waits for the daemon it
	// starts to listen; with ProcessShared, for the whole add of the daemon
	// to the shared process, the lock, the start of the process and the
	// add included; a shared process up starts waits for its first daemon
	// for what remains of it then. Up's own, not passed to the daemon.
	ReadyTimeout time.Duration
	// Process (process) is whether up starts the daemon in a process of its
	// own (ProcessOwn), adds it to the shared process of its build
	// (ProcessShared, the default) or keeps no daemon (ProcessPerRequest);
	// the daemon takes it too, to compare it with the one the arm carries.
	Process Process
	// RuntimeRoot (runtime_root) is where stop, restart and approve look
	// for daemons' runtime directories; empty when no source gives one
	// and XDG_RUNTIME_DIR is unset.
	RuntimeRoot string
	// StopTimeout (stop_timeout) is how long stop, restart and up wait for
	// a daemon to close its sockets once it has stopped; up also bounds
	// the stop and removal of an activation socket it installed with it.
	StopTimeout time.Duration
	// ApproveTailLines (approve_tail_lines) is how many of an approved
	// run's last lines of output approve shows under its summary; 0 shows
	// the summary alone. It is 0 for the commands that do not take it.
	ApproveTailLines int
	// MountCheck (mount_check) is whether, with --watch, the daemon checks
	// that its armed container cannot write its configuration (the mount
	// check); only a human on the host may turn it off.
	MountCheck bool
	// IDLabels (id_label) are the id labels of the container selector,
	// `name=value` labels a container must all carry, in the order their
	// source gives them; nil when no source sets any.
	IDLabels []string
	// ConfigFile (config_file) is the devcontainer config whose containers
	// the container selector picks, absolute when the workspace path is;
	// empty when no source sets it.
	ConfigFile string
	// DevcontainerID (devcontainer_id) is the devcontainer id the
	// container selector requires, the `${devcontainerId}` of the
	// devcontainer config; empty when no source sets it.
	DevcontainerID string
}

// Process is the value of the setting process: where up runs the daemon,
// or that no daemon is kept and each request gets a process of its own.
type Process string

// The values of the setting process: ProcessOwn starts a daemon in a
// process of its own, ProcessShared adds it to the shared process of its
// build, ProcessPerRequest keeps no daemon: each request runs in a process
// of its own.
const (
	ProcessOwn        Process = "own"
	ProcessShared     Process = "shared"
	ProcessPerRequest Process = "per-request"
)

// Resolved is what resolving settings found: the Settings and, besides
// them, what no key holds, which a daemon is not passed and an arm does
// not compare.
type Resolved struct {
	Settings
	// IgnoredRules is the older rules file left unread because the default
	// RulesFile exists beside it, else empty.
	IgnoredRules string
	// IgnoredSelector names each value of a container selector key
	// (id_label, config_file, devcontainer_id) that restart ignored, one
	// entry per source and key, in source order, as the validation errors
	// name that value (`HOSTRUNNER_CONFIG_FILE`, `settings file <path>:
	// devcontainer_id`); a key a restart flag sets is not listed. Empty
	// unless the resolving was ResolveRestart.
	IgnoredSelector []string
}

// RulesFileKey is the name of the key rules_file, which resolve treats
// apart from the others: only it has a default that depends on files.
const RulesFileKey = "rules_file"

// RereadKey is the name of the key reread.
const RereadKey = "reread"

// mountCheckKey is the name of the key mount_check, which restart also
// takes and the refusals of a failed mount check name (see
// MountCheckOffHint).
const mountCheckKey = "mount_check"

// idLabelKey is the name of the key id_label, which must agree with
// config_file (see checkConfigFile).
const idLabelKey = "id_label"

// ConfigFileKey is the name of the key config_file, a path the allow store
// holds with links followed, as it holds rules_file, and which must agree
// with id_label (see checkConfigFile).
const ConfigFileKey = "config_file"

// devcontainerIDKey is the name of the key devcontainer_id, which restart
// also takes a flag for, as it does id_label and config_file.
const devcontainerIDKey = "devcontainer_id"

// processKey is the name of the key process, which restart also takes a
// flag for: it starts the new daemon in the process kind it names.
const processKey = "process"

// defaults are the settings no source sets, for the workspace at the
// host path workspace. Its rules file is the default name, which looks at
// no file: the value where nothing chooses (flagDefaults, and
// ResolveAsGiven, which reads no file). Only resolve chooses the file (see
// rulesfile.Choose).
func defaults(workspace string) Settings {
	return Settings{
		RulesFile:      filepath.Join(workspace, rulesfile.Dir, rulesfile.Name),
		StartupTimeout: 30 * time.Minute, // covers image builds, also after a rebuild's arm
		Grace:          15 * time.Second, // how long a stopped container is tolerated
		Reread:         true,
		PollInterval:   2 * time.Second,  // how soon a stopped container or a changed rules file is seen
		AskTimeout:     10 * time.Minute, // time for a human to come to the host and answer
		RequestTimeout: 10 * time.Second, // so idle connections cannot pile up
		ReadyTimeout:   DefaultReadyTimeout,
		Process:        ProcessShared, // fewer host processes; own is the opt-out
		MountCheck:     true,
	}
}

// DefaultReadyTimeout is the ready_timeout no source sets: a daemon
// listens at once, unless something is wrong.
const DefaultReadyTimeout = 10 * time.Second

// DefaultStopTimeout is the stop_timeout no source sets: as long as a
// daemon takes to close its sockets, unless something is wrong.
const DefaultStopTimeout = 10 * time.Second

// DefaultApproveTailLines is the approve_tail_lines no source sets: enough
// lines to see how a run ended, few enough to keep the session readable.
const DefaultApproveTailLines = 3

// flagDefaults are the defaults the flags' help shows, those of
// defaults and the keys' own (def): --runtime-root, whose default
// depends on XDG_RUNTIME_DIR, and --rules-file, whose default depends on
// the workspace, name theirs in their usage instead.
func flagDefaults() Settings {
	s := defaults("")
	applyDefs(&s, keys)
	return s
}

// applyDefs sets in s the field of each of ks that has a default of its
// own (def).
func applyDefs(s *Settings, ks []key) {
	for _, k := range ks {
		if k.def != nil {
			k.set(s, k.def)
		}
	}
}

// ArmSettings returns the settings serve takes, keyed by their names, each
// value written as a settings file writes it (`1m30s`, `true`, a path)
// and id_label as a JSON array of its entries, sorted (see kind.format):
// what an arm of up carries to the daemon and the daemon compares, every
// daemon setting, the process included, but a key of the container
// selector that no source sets, which is left out. The allow takes
// AllowedSettings instead.
func (s Settings) ArmSettings() map[string]string {
	daemonKeys := keysOf(scopeDaemon)
	out := make(map[string]string, len(daemonKeys))
	for _, k := range daemonKeys {
		v := k.get(&s)
		if k.selector && isUnset(v) {
			continue
		}
		out[k.name] = k.kind.format(v)
	}
	return out
}

// isUnset says whether v, the value of a key of the container selector,
// is the one no source sets: an empty string or list.
func isUnset(v any) bool {
	switch v := v.(type) {
	case string:
		return v == ""
	case []string:
		return len(v) == 0
	}
	return false
}

// OmittedWhenUnset says whether the daemon setting named name is one
// ArmSettings and AllowedSettings leave out when no source sets it: a key
// of the container selector (id_label, config_file, devcontainer_id). Such
// a key missing from an arm or an allow is unset, not unknown; false for
// every other name, including one that names no key.
func OmittedWhenUnset(name string) bool {
	k, ok := lookup(name)
	return ok && k.selector
}

// AllowedSettings returns the daemon settings the allow covers, written as
// ArmSettings writes them: ArmSettings without the keys marked
// outsideAllow, which `hostrunner allow` neither records nor compares.
func (s Settings) AllowedSettings() map[string]string {
	out := s.ArmSettings()
	for _, k := range keysOf(scopeDaemon) {
		if k.outsideAllow {
			delete(out, k.name)
		}
	}
	return out
}

// DaemonDefaults returns the defaults of the daemon settings the allow
// covers (see AllowedSettings) for the workspace at the host path
// workspace, written as AllowedSettings writes them: what up without
// settings flags, files or variables resolves there, its rules file
// chosen as resolve chooses it (see rulesfile.Choose). `hostrunner allow`
// marks the settings it allows that differ from them. The rules file is a
// path under workspace as given, links not followed: the allow store keeps
// it canonical, so a caller compares the two through
// allow.CanonicalSettings.
func DaemonDefaults(workspace string) map[string]string {
	s := defaults(workspace)
	// Choose's second result is the older rules file it leaves unread,
	// not an error, and says nothing of the default.
	s.RulesFile, _ = rulesfile.Choose(filepath.Join(workspace, rulesfile.Dir))
	return s.AllowedSettings()
}

// layer is what one source sets: values by key name (as in a settings
// file), each a string, a time.Duration, a bool or an int as its key's
// kind says. A key the source does not set is absent.
type layer map[string]any

// scope is the commands that take a key's flag.
type scope int

const (
	scopeDaemon      scope = iota // serve, and up, which resolves it and passes it to serve
	scopeUp                       // up alone: it tunes up, not the daemon
	scopeRuntimeRoot              // stop, restart and approve
	scopeStop                     // stop, restart and up
	scopeApprove                  // approve alone
)

// commonOnly says whether only the common part of the host settings file
// may set the keys of s: their commands (stop, restart, approve) know no
// workspace when they read them (ADR 0008), so the workspace settings file
// and a workspace section refuse them, also to up, which takes
// stop_timeout too.
func (s scope) commonOnly() bool {
	return s == scopeRuntimeRoot || s == scopeStop || s == scopeApprove
}

// key is one setting: its name in a settings file, from which its
// variable and flag are named, the commands that take its flag, whether
// only the host settings file may set it, the field of Settings it sets
// and, for some, its default.
type key struct {
	name  string
	kind  kind
	scope scope
	// hostOnly keeps the key out of the workspace settings file, which the
	// container could write: only the host settings file, its common part
	// or a workspace section, may set it, besides the flags and variables.
	hostOnly bool
	// outsideAllow marks a daemon key the arm carries and the daemon
	// compares, but the allow neither records nor compares: changing it
	// never needs a new `hostrunner allow`.
	outsideAllow bool
	// selector marks a key of the container selector, a daemon key with no
	// value when no source sets it: unset, it is left out of ArmSettings
	// and AllowedSettings, so that arms and allows without it stay as they
	// were; restart takes it from the running daemon, not from the files
	// or the variables (see Flags.ResolveRestart).
	selector bool
	// arg names the flag's argument in usages, instead of the kind: the
	// <name=value> of [--id-label <name=value>]...; empty for the kind.
	arg string
	// valid is the key's own check of a value of its kind, beyond the
	// kind's, whatever its source; nil when it has none.
	valid func(v any) error
	// flagInWorkspace reads a relative path its flag gives against the
	// workspace, as a file's or a variable's, not against the current
	// directory.
	flagInWorkspace bool
	// values are the strings a kindChoice key takes, in the order errors and
	// usages list them; nil for the other kinds.
	values []string
	usage  string                // the flag's help
	field  func(s *Settings) any // a *string, *Process, *time.Duration, *bool, *int or *[]string into s
	def    any                   // the value no source sets, of the kind; nil when defaults or hostDefaults give it
}

// get returns the value of k in s: a string, a time.Duration, a bool, an
// int or a []string, as k's kind says; a Process is returned as its
// string.
func (k key) get(s *Settings) any {
	switch p := k.field(s).(type) {
	case *string:
		return *p
	case *Process:
		return string(*p)
	case *time.Duration:
		return *p
	case *bool:
		return *p
	case *int:
		return *p
	case *[]string:
		return *p
	default:
		panic(fmt.Sprintf("settings: key %s has a field of type %T", k.name, p))
	}
}

// set sets the value of k in s to v, a value of k's kind; a Process is
// set from its string.
func (k key) set(s *Settings, v any) {
	switch p := k.field(s).(type) {
	case *string:
		*p = v.(string)
	case *Process:
		*p = Process(v.(string))
	case *time.Duration:
		*p = v.(time.Duration)
	case *bool:
		*p = v.(bool)
	case *int:
		*p = v.(int)
	case *[]string:
		*p = v.([]string)
	default:
		panic(fmt.Sprintf("settings: key %s has a field of type %T", k.name, p))
	}
}

// keys are every setting, in the order errors and flags follow.
var keys = []key{
	{
		name: RulesFileKey, kind: kindPath, scope: scopeDaemon,
		usage: "rules file (default <workspace>/.devcontainer/hostrunner-rules.yaml, else hostrun.yaml there)",
		field: func(s *Settings) any { return &s.RulesFile },
	},
	{
		name: "startup_timeout", kind: kindDuration, scope: scopeDaemon,
		usage: "with --watch: how long to wait for the container to start",
		field: func(s *Settings) any { return &s.StartupTimeout },
	},
	{
		name: "grace", kind: kindDuration, scope: scopeDaemon,
		usage: "with --watch: how long the container may be gone before exiting",
		field: func(s *Settings) any { return &s.Grace },
	},
	{
		name: RereadKey, kind: kindBool, scope: scopeDaemon,
		usage: "reread the rules file by itself once it changes",
		field: func(s *Settings) any { return &s.Reread },
	},
	{
		name: "poll_interval", kind: kindDuration, scope: scopeDaemon,
		usage: "how often to ask the runtimes (with --watch) and look at the rules file",
		field: func(s *Settings) any { return &s.PollInterval },
	},
	{
		name: "stopped_inspection_max_age", kind: kindOptionalDuration, scope: scopeDaemon,
		usage: "with --watch: how old a stopped container's inspection may be before a request repeats it (0: poll_interval)",
		field: func(s *Settings) any { return &s.StoppedInspectionMaxAge },
	},
	{
		name: "ask_timeout", kind: kindDuration, scope: scopeDaemon,
		usage: "how long an approval request waits when the client sets no limit",
		field: func(s *Settings) any { return &s.AskTimeout },
	},
	{
		name: "request_timeout", kind: kindDuration, scope: scopeDaemon,
		usage: "how long a new connection may take to send its request",
		field: func(s *Settings) any { return &s.RequestTimeout },
	},
	{
		name: mountCheckKey, kind: kindBool, scope: scopeDaemon, hostOnly: true,
		usage: "check, with --watch, that the container cannot write its configuration",
		field: func(s *Settings) any { return &s.MountCheck },
	},
	{
		name: idLabelKey, kind: kindList, scope: scopeDaemon, selector: true, arg: "name=value",
		usage: "an id label the containers must carry, as the devcontainer tooling's --id-label; repeat for each (HOSTRUNNER_ID_LABEL: a YAML list, [a=b, c=d])",
		field: func(s *Settings) any { return &s.IDLabels },
		valid: checkIDLabels,
	},
	{
		name: ConfigFileKey, kind: kindPath, scope: scopeDaemon, selector: true, flagInWorkspace: true,
		usage: "the devcontainer config whose containers to pick, relative to the workspace",
		field: func(s *Settings) any { return &s.ConfigFile },
	},
	{
		name: devcontainerIDKey, kind: kindString, scope: scopeDaemon, selector: true, arg: "id",
		usage: "the devcontainer id, ${devcontainerId}, the containers must have",
		field: func(s *Settings) any { return &s.DevcontainerID },
		valid: func(v any) error { return selector.CheckDevcontainerID(v.(string)) },
	},
	{
		name: "ready_timeout", kind: kindDuration, scope: scopeUp,
		usage: "how long to wait for the daemon to listen",
		field: func(s *Settings) any { return &s.ReadyTimeout },
	},
	{
		name: processKey, kind: kindChoice, scope: scopeDaemon, outsideAllow: true,
		values: []string{string(ProcessOwn), string(ProcessShared), string(ProcessPerRequest)},
		usage: "whether the daemon runs in a process of its own or in the shared process of its build, " +
			"or no daemon is kept and each request runs in a process of its own",
		field: func(s *Settings) any { return &s.Process },
	},
	{
		name: "runtime_root", kind: kindAbsPath, scope: scopeRuntimeRoot,
		usage: "where to look for daemons (default $XDG_RUNTIME_DIR/hostrunner)",
		field: func(s *Settings) any { return &s.RuntimeRoot },
	},
	{
		name: "stop_timeout", kind: kindDuration, scope: scopeStop,
		usage: "how long to wait for a stopped daemon to close its sockets",
		field: func(s *Settings) any { return &s.StopTimeout },
		def:   DefaultStopTimeout,
	},
	{
		name: "approve_tail_lines", kind: kindCount, scope: scopeApprove,
		usage: "how many of an approved run's last lines of output to show under its summary (0: the summary alone)",
		field: func(s *Settings) any { return &s.ApproveTailLines },
		def:   DefaultApproveTailLines,
	},
}

// scopes are the scopes of the keys one command takes.
type scopes []scope

// takes says whether the command takes k.
func (in scopes) takes(k key) bool { return slices.Contains(in, k.scope) }

// knowWorkspace says whether the command knows a workspace: whether it
// takes a key a workspace may set. Only such a command reads the
// workspace settings file and the workspace sections, and takes
// --workspace-settings.
func (in scopes) knowWorkspace() bool {
	return slices.ContainsFunc(in, func(s scope) bool { return !s.commonOnly() })
}

// commonOnly returns the scopes of in whose keys only the common part of
// the host settings file may set, those ResolveHost resolves: restart's
// own.
func (in scopes) commonOnly() scopes {
	return slices.DeleteFunc(slices.Clone(in), func(s scope) bool { return !s.commonOnly() })
}

// workspaceSettable returns the scopes of in whose keys a workspace may
// set: for restart, the new daemon's.
func (in scopes) workspaceSettable() scopes {
	return slices.DeleteFunc(slices.Clone(in), scope.commonOnly)
}

// resolvable returns the scopes of in whose keys Resolve and
// ResolveRestart resolve: those a workspace may set and stop_timeout,
// which up takes too; runtime_root and approve's keys are ResolveHost's
// alone. stop_timeout stays a key only the common part of the host
// settings file may set (see key.allowedIn).
func (in scopes) resolvable() scopes {
	return slices.DeleteFunc(slices.Clone(in), func(s scope) bool { return s == scopeRuntimeRoot || s == scopeApprove })
}

// restartScopes are the scopes of the keys restart takes: those of stop,
// and those of up for the new daemon, which it starts as up does.
var restartScopes = []scope{scopeRuntimeRoot, scopeStop, scopeDaemon, scopeUp}

// restartKeys are the keys restart has flags for: the rules file, the
// mount check, the process and the container selector of the new daemon,
// and the keys of stop.
func restartKeys() []key {
	return append([]key{mustLookup(RulesFileKey), mustLookup(mountCheckKey), mustLookup(processKey),
		mustLookup(idLabelKey), mustLookup(ConfigFileKey), mustLookup(devcontainerIDKey)}, keysOf(scopeRuntimeRoot, scopeStop)...)
}

// MountCheckOffHint is how a human on the host turns the mount check off,
// as the refusals of a failed check name it: `mount_check: false in the
// host settings file, HOSTRUNNER_MOUNT_CHECK=false or --no-mount-check`.
// The workspace settings file, which the container could write, is not
// among them.
func MountCheckOffHint() string {
	k := mustLookup(mountCheckKey)
	return fmt.Sprintf("%s: false in the host settings file, %s=false or --no-%s", k.name, k.variable(), k.flagName())
}

// keysOf returns the keys whose flags the commands of in take.
func keysOf(in ...scope) []key {
	var out []key
	for _, k := range keys {
		if scopes(in).takes(k) {
			out = append(out, k)
		}
	}
	return out
}

// variable is the environment variable that sets k: HOSTRUNNER_GRACE.
func (k key) variable() string { return "HOSTRUNNER_" + strings.ToUpper(k.name) }

// flagName is the flag that sets k, without dashes: startup-timeout.
func (k key) flagName() string { return strings.ReplaceAll(k.name, "_", "-") }

// lookup returns the key named name.
func lookup(name string) (key, bool) {
	for _, k := range keys {
		if k.name == name {
			return k, true
		}
	}
	return key{}, false
}

// mustLookup returns the key named name, one of keys.
func mustLookup(name string) key {
	k, ok := lookup(name)
	if !ok {
		panic("settings: no key " + name)
	}
	return k
}

// Usage is the usage of the settings' flags Register adds, as serve's
// usage line shows them: [--settings <path>] [--workspace-settings
// <path>] [--rules-file <path>] [--grace <duration>] [--reread |
// --no-reread] and so on, one per key; --config, the synonym of
// --rules-file, is left out.
func Usage() string { return usageOf(keysOf(scopeDaemon)) }

// UpUsage is Usage for the flags RegisterUp adds, as up's usage line
// shows them: those of Usage, including [--process <own|shared|per-request>],
// [--ready-timeout <duration>] and [--stop-timeout <duration>].
func UpUsage() string { return usageOf(keysOf(scopeDaemon, scopeUp, scopeStop)) }

// StopUsage is the usage of the flags RegisterStop adds: [--settings
// <path>] [--runtime-root <path>] [--stop-timeout <duration>].
func StopUsage() string { return usageOf(keysOf(scopeRuntimeRoot, scopeStop)) }

// ApproveUsage is the usage of the flags RegisterApprove adds:
// [--settings <path>] [--runtime-root <path>] [--approve-tail-lines
// <integer>].
func ApproveUsage() string { return usageOf(keysOf(scopeRuntimeRoot, scopeApprove)) }

// RestartUsage is the usage of the flags RegisterRestart adds: those of
// StopUsage, [--workspace-settings <path>], [--rules-file <path>] and
// [--mount-check | --no-mount-check].
func RestartUsage() string { return usageOf(restartKeys()) }

// usageOf is the usage of the flags of a command with a flag for each
// key of flagged, and --workspace-settings when one of them is a key a
// workspace may set (see scopes.knowWorkspace).
func usageOf(flagged []key) string {
	parts := []string{settingsFlagUsage}
	if slices.ContainsFunc(flagged, func(k key) bool { return !k.scope.commonOnly() }) {
		parts = append(parts, workspaceFlagUsage)
	}
	for _, k := range flagged {
		parts = append(parts, k.usageOf())
	}
	return strings.Join(parts, " ")
}

// RulesFileUsage is the usage of the flags RegisterRulesFile adds, those
// that choose the rules file.
func RulesFileUsage() string { return usageOf([]key{mustLookup(RulesFileKey)}) }

// settingsFlagUsage and workspaceFlagUsage are the usages of the flags
// that name the host settings file and the workspace settings file.
const (
	settingsFlagUsage  = "[--settings <path>]"
	workspaceFlagUsage = "[--workspace-settings <path>]"
)

// usageOf is k's flag as a usage line shows it: [--grace <duration>]; a
// choice lists its values: [--process <own|shared|per-request>]; a key's own arg
// replaces its kind, and a list's flag repeats: [--id-label
// <name=value>]....
func (k key) usageOf() string {
	if k.kind == kindBool {
		return fmt.Sprintf("[--%s | --no-%[1]s]", k.flagName())
	}
	if k.kind == kindChoice {
		return fmt.Sprintf("[--%s <%s>]", k.flagName(), strings.Join(k.values, "|"))
	}
	arg := k.arg
	if arg == "" {
		arg = k.kind.String()
	}
	usage := fmt.Sprintf("[--%s <%s>]", k.flagName(), arg)
	if k.kind == kindList {
		usage += "..."
	}
	return usage
}

// errNotPositive is the problem with a duration at or below zero, which
// no setting can mean.
var errNotPositive = errors.New("must be positive")

// errEmptyPath is the problem with an empty path, which names no file.
var errEmptyPath = errors.New("empty path")

// errNegative is the problem with an integer or an optional duration below
// zero, which no setting can mean.
var errNegative = errors.New("must not be negative")

// parse reads raw, the text a variable or a file gives, as a value of
// k's kind that k's own check (valid) accepts; the error describes the
// problem without naming the source. A kindChoice value must be one of
// k's values: `invalid value "x" (want own or shared or per-request)`.
func (k key) parse(raw string) (any, error) {
	v, err := k.kind.parse(raw, k.values)
	if err != nil {
		return nil, err
	}
	return k.validated(v)
}

// validated returns v, a value of k's kind, or the problem k's own check
// (valid) finds with it.
func (k key) validated(v any) (any, error) {
	if k.valid != nil {
		if err := k.valid(v); err != nil {
			return nil, err
		}
	}
	return v, nil
}

// checkIDLabels checks v, the entries of id_label, as the container
// selector does (see selector.CheckIDLabels): each `name=value` with a
// name, and no two values for one name.
func checkIDLabels(v any) error {
	return selector.CheckIDLabels(v.([]string))
}

// only is l with the keys in takes alone.
func (l layer) only(in scopes) layer {
	out := layer{}
	for name, v := range l {
		if k, _ := lookup(name); in.takes(k) {
			out[name] = v
		}
	}
	return out
}

// withoutSelector is l without the keys of the container selector.
func (l layer) withoutSelector() layer {
	out := layer{}
	for name, v := range l {
		if k, _ := lookup(name); !k.selector {
			out[name] = v
		}
	}
	return out
}

// ignoredSelector names each value of a key of the container selector that
// sources set and restart drops (see layer.withoutSelector), as its source
// names it, in the order of sources; a key flags set is not dropped.
func ignoredSelector(flags layer, sources []sourced) []string {
	var out []string
	for _, src := range sources {
		for _, k := range keys {
			if _, set := src.layer[k.name]; set && k.selector && !sets(k.name, flags) {
				out = append(out, src.name(k))
			}
		}
	}
	return out
}

// apply sets the fields of s that l sets.
func apply(s *Settings, l layer) {
	for _, k := range keys {
		if v, ok := l[k.name]; ok {
			k.set(s, v)
		}
	}
}

// resolve returns the settings of the workspace at the host path
// workspace, each key taken from the highest source that sets it, in the
// order of the package doc; getenv reads the variables, workspaceNamed
// is the --workspace-settings flag (see workspaceFile) and hostNamed the
// --settings flag (see hostFile), each empty when not given. A path a
// file or a variable gives is read against the workspace, after ~
// expansion; flags gives its paths absolute already, but config_file's,
// which stack reads against the workspace too. The default rules
// file is chosen (see rulesfile.Choose) only when no source sets
// rules_file, whatever path it names; the older file it leaves unread is
// IgnoredRules of the result. running, when not nil, is a layer above the
// variables and below the flags. The default of a key is that of
// defaults, else its own (def) when in takes it, so that a command holds
// no own default of a key it does not take.
func resolve(in scopes, flags layer, hostNamed, workspaceNamed, workspace string, getenv func(string) string, running *sourced) (Resolved, error) {
	common, section, err := readHostFile(in, hostNamed, workspace, getenv)
	if err != nil {
		return Resolved{}, err
	}
	wsFile, err := readWorkspaceFile(in, workspaceNamed, workspace, getenv)
	if err != nil {
		return Resolved{}, err
	}
	vars, err := env(in, getenv)
	if err != nil {
		return Resolved{}, err
	}
	s := defaults(workspace)
	applyDefs(&s, keysOf(in...))
	sources := []sourced{common, section, wsFile, {vars, key.variable}}
	var ignored []string
	if running != nil {
		ignored = ignoredSelector(flags, sources)
		for i := range sources {
			sources[i].layer = sources[i].layer.withoutSelector()
		}
		sources = append(sources, *running)
	}
	if err := stack(&s, workspace, getenv, flags, sources...); err != nil {
		return Resolved{}, err
	}
	r := Resolved{Settings: s, IgnoredSelector: ignored}
	if !sets(RulesFileKey, flags, common.layer, section.layer, wsFile.layer, vars) {
		r.RulesFile, r.IgnoredRules = rulesfile.Choose(filepath.Join(workspace, rulesfile.Dir))
	}
	return r, nil
}

// reportedLayer reads the keys of the container selector among those of in
// from reported, the settings a running daemon reports, as the text a
// variable gives; a key reported lacks is unset. An invalid value is an
// error naming the running daemon as its source: `the running daemon:
// devcontainer_id: ...`.
func reportedLayer(in scopes, reported map[string]string) (sourced, error) {
	src := sourced{layer{}, func(k key) string { return "the running daemon: " + k.name }}
	for _, k := range keysOf(in...) {
		raw, ok := reported[k.name]
		if !k.selector || !ok {
			continue
		}
		v, err := k.parse(raw)
		if err != nil {
			return sourced{}, fmt.Errorf("%s: %w", src.name(k), err)
		}
		src.layer[k.name] = v
	}
	return src, nil
}

// sets says whether any of layers sets the key named name.
func sets(name string, layers ...layer) bool {
	return slices.ContainsFunc(layers, func(l layer) bool { _, ok := l[name]; return ok })
}

// sourced is a layer read from one source, with how errors name a key
// of that source (`HOSTRUNNER_GRACE`, `settings file <path>: grace`).
type sourced struct {
	layer
	name func(key) string
}

// stack sets in s, lowest first, what each of sources sets, its paths
// made absolute for the workspace at the host path workspace (see
// hostPaths), then what flags set, whose paths are absolute already but
// those read against the workspace (see flagPaths). It then checks the
// keys that must agree with each other (see checkConfigFile), naming the
// source each value came from.
func stack(s *Settings, workspace string, getenv func(string) string, flags layer, sources ...sourced) error {
	from := map[string]string{} // how errors name the source of each key set, by key name
	for _, src := range sources {
		l, err := hostPaths(src, workspace, getenv)
		if err != nil {
			return err
		}
		apply(s, l)
		for name := range l {
			from[name] = src.name(mustLookup(name))
		}
	}
	apply(s, flagPaths(flags, workspace))
	for name := range flags {
		from[name] = "--" + mustLookup(name).flagName()
	}
	if err := checkConfigFile(*s, from); err != nil {
		if _, given := flags[ConfigFileKey]; given && sets(idLabelKey, flags) {
			return &FlagError{err}
		}
		return err
	}
	return nil
}

// checkConfigFile checks that config_file and an id_label entry of the
// label devcontainer.config_file, both of which the container selector
// requires, name one devcontainer config (see selector.SameConfigFile):
// otherwise it would pick no container. The error names the source of
// each, as from has it by key name.
func checkConfigFile(s Settings, from map[string]string) error {
	if s.ConfigFile == "" {
		return nil
	}
	for _, entry := range s.IDLabels {
		// The entries are checked already (see checkIDLabels).
		name, value, _ := selector.ParseIDLabel(entry)
		if name == selector.ConfigFileLabel && !selector.SameConfigFile(s.ConfigFile, value) {
			return fmt.Errorf("%s and %s: config file %q and id label %q name different devcontainer configs",
				from[ConfigFileKey], from[idLabelKey], s.ConfigFile, entry)
		}
	}
	return nil
}

// flagPaths is flags with the path of each key marked flagInWorkspace
// read against the workspace at the host path workspace when relative,
// and cleaned.
func flagPaths(flags layer, workspace string) layer {
	out := maps.Clone(flags)
	for name, v := range flags {
		if k, _ := lookup(name); k.flagInWorkspace {
			if p := v.(string); filepath.IsAbs(p) {
				out[name] = filepath.Clean(p)
			} else {
				out[name] = filepath.Join(workspace, p)
			}
		}
	}
	return out
}

// hostPaths is the layer of src with each path ~ expanded (with $HOME
// getenv reads) and cleaned, as filepath.Abs cleans a flag's: a relative
// path joined to the workspace. A relative absPath, and a ~ with HOME
// unset, are errors naming the key's source.
func hostPaths(src sourced, workspace string, getenv func(string) string) (layer, error) {
	out := layer{}
	for name, v := range src.layer {
		k, _ := lookup(name)
		if k.kind == kindPath || k.kind == kindAbsPath {
			p, ok := expandHome(v.(string), getenv)
			switch {
			case !ok:
				return nil, fmt.Errorf("%s: ~ needs HOME, which is not set", src.name(k))
			case filepath.IsAbs(p):
				p = filepath.Clean(p)
			case k.kind == kindPath:
				p = filepath.Join(workspace, p)
			default:
				return nil, fmt.Errorf("%s: must be absolute, got %q", src.name(k), v)
			}
			v = p
		}
		out[name] = v
	}
	return out, nil
}

// env reads the HOSTRUNNER_* variables of the keys of in through getenv;
// an empty variable is unset. An invalid value is an error naming the
// variable: `HOSTRUNNER_GRACE: invalid duration "abc"`.
func env(in scopes, getenv func(string) string) (layer, error) {
	l := layer{}
	for _, k := range keysOf(in...) {
		raw := getenv(k.variable())
		if raw == "" {
			continue
		}
		v, err := k.parse(raw)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", k.variable(), err)
		}
		l[k.name] = v
	}
	return l, nil
}

// hostDefaults are the settings of stop, restart and approve, which take
// the keys of in, that no source sets: the runtime root under
// $XDG_RUNTIME_DIR, which getenv reads (none when it is unset),
// DefaultStopTimeout, and the own default (def) of each key of in, so
// that a command holds no default of a key it does not take.
func hostDefaults(in scopes, getenv func(string) string) Settings {
	s := Settings{StopTimeout: DefaultStopTimeout}
	if xdg := getenv("XDG_RUNTIME_DIR"); xdg != "" {
		s.RuntimeRoot = filepath.Join(xdg, "hostrunner")
	}
	applyDefs(&s, keysOf(in...))
	return s
}

// resolveHost returns the settings of a command that knows no workspace
// and takes the keys of in, each from the highest source that sets it:
// flags, the variables getenv reads, the common part of the host
// settings file hostNamed or the defaults name (see hostFile), then
// hostDefaults. No workspace section and no workspace settings file is
// read. A runtime root from the file or a variable must be absolute after
// ~ expansion. It mirrors resolve, less the workspace's sources.
func resolveHost(in scopes, flags layer, hostNamed string, getenv func(string) string) (Settings, error) {
	var common sourced
	if file, required := hostFile(hostNamed, getenv); file != "" {
		l, _, err := readNamed(in, file, required, commonPart)
		if err != nil {
			return Settings{}, err
		}
		common = sourced{l, inFile(file, "")}
	}
	vars, err := env(in, getenv)
	if err != nil {
		return Settings{}, err
	}
	s := hostDefaults(in, getenv)
	if err := stack(&s, "", getenv, flags, common, sourced{vars, key.variable}); err != nil {
		return Settings{}, err
	}
	return s, nil
}
