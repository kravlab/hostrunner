package settings

import (
	"errors"
	"flag"
	"fmt"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// Flags are the flags of the settings on one command line. Every command
// has --settings; a command that knows a workspace also has
// --workspace-settings. Each key the command takes has its flag
// (--rules-file, --grace, --stop-timeout and so on); --rules-file also
// has the synonym --config, a bool key both its flag and the flag
// negating it (--reread and --no-reread), and a list key a flag each use
// of which adds one entry (--id-label a=b --id-label c=d). --config-file,
// the devcontainer config, is not --config: unlike --rules-file, its
// relative path is read against the workspace. Register them, parse, then
// resolve.
type Flags struct {
	fs            *flag.FlagSet
	file          string
	workspaceFile string
	paths         map[string]*string        // by key name
	durations     map[string]*time.Duration // by key name
	bools         map[string]*bool          // by key name
	ints          map[string]*int           // by key name
	choices       map[string]*string        // by key name
	lists         map[string]*list          // by key name
	texts         map[string]*string        // the kindString flags, by key name
	negated       map[string]*bool          // the --no- flags, by key name
	scopes        scopes                    // the keys the command takes, which alone are read
}

// FlagError is a settings flag given a value no setting can take
// (`--grace: must be positive`, `--approve-tail-lines: must not be
// negative`), or --reread with --no-reread, or --rules-file with
// --config, or --config-file with an --id-label of another config, as the
// resolving methods of Flags return it, so a caller can tell it from an
// invalid variable or file and add its usage.
type FlagError struct{ err error }

// Error is the problem with the flag, naming it.
func (e *FlagError) Error() string { return e.err.Error() }

// Unwrap returns the problem.
func (e *FlagError) Unwrap() error { return e.err }

// ParseFlags parses args with fs, the flag set of a command, and refuses a
// positional argument, which no command takes: the error names it and
// gives usage.
func ParseFlags(fs *flag.FlagSet, args []string, usage string) error {
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() > 0 {
		return fmt.Errorf("unexpected argument %q; %s", fs.Arg(0), usage)
	}
	return nil
}

// Register adds to fs the flags of the settings serve takes: every key
// a daemon applies.
func (f *Flags) Register(fs *flag.FlagSet) { f.register(fs, keysOf(scopeDaemon), scopeDaemon) }

// RegisterUp adds to fs the flags of the settings up takes: those
// Register adds, --ready-timeout and --stop-timeout, which bounds what up
// stops before it starts a daemon: the daemon --restart replaces, and an
// activation socket up installed.
func (f *Flags) RegisterUp(fs *flag.FlagSet) {
	f.register(fs, keysOf(scopeDaemon, scopeUp, scopeStop), scopeDaemon, scopeUp, scopeStop)
}

// RegisterRulesFile adds to fs only the flags that choose the rules
// file: --settings, --workspace-settings, --rules-file and --config, for
// a command that uses no other setting; the other keys serve takes still
// come from the variables and the files, as for serve.
func (f *Flags) RegisterRulesFile(fs *flag.FlagSet) {
	f.register(fs, []key{mustLookup(RulesFileKey)}, scopeDaemon)
}

// RegisterStop adds to fs the flags of the settings stop and restart
// take: --settings, --runtime-root and --stop-timeout. Resolve them with
// ResolveHost.
func (f *Flags) RegisterStop(fs *flag.FlagSet) {
	f.register(fs, keysOf(scopeRuntimeRoot, scopeStop), scopeRuntimeRoot, scopeStop)
}

// RegisterApprove adds to fs the flags of the settings approve takes:
// --settings, --runtime-root and --approve-tail-lines. Resolve them with
// ResolveHost.
func (f *Flags) RegisterApprove(fs *flag.FlagSet) {
	f.register(fs, keysOf(scopeRuntimeRoot, scopeApprove), scopeRuntimeRoot, scopeApprove)
}

// RegisterRestart adds to fs the flags of the settings restart takes:
// those RegisterStop adds, for restart itself, and --workspace-settings
// and --rules-file (with --config) for the new daemon. Resolve restart's
// with ResolveHost and the new daemon's, for the old daemon's workspace,
// with Resolve, which reads every key up takes from its other sources.
func (f *Flags) RegisterRestart(fs *flag.FlagSet) { f.register(fs, restartKeys(), restartScopes...) }

// configFlag is the synonym of the flag rulesFileFlag: --config sets the
// rules file as --rules-file does.
const configFlag, rulesFileFlag = "config", "rules-file"

// register adds to fs --settings, --workspace-settings for a command
// that knows a workspace, and the flags of flagged; only the keys of in
// are read.
func (f *Flags) register(fs *flag.FlagSet, flagged []key, in ...scope) {
	f.fs, f.scopes = fs, in
	f.paths, f.durations = map[string]*string{}, map[string]*time.Duration{}
	f.bools, f.negated = map[string]*bool{}, map[string]*bool{}
	f.ints = map[string]*int{}
	f.choices = map[string]*string{}
	f.lists = map[string]*list{}
	f.texts = map[string]*string{}
	fs.StringVar(&f.file, "settings", "", "host settings file (default $XDG_CONFIG_HOME/hostrunner/settings.yaml)")
	if f.scopes.knowWorkspace() {
		fs.StringVar(&f.workspaceFile, "workspace-settings", "", "workspace settings file (default <workspace>/.devcontainer/hostrunner.yaml)")
	}
	defaults := flagDefaults()
	for _, k := range flagged {
		k.kind.spec().register(f, fs, k, &defaults)
	}
}

// registerPath adds to fs the flag of the path key k; --rules-file also
// has the synonym --config.
func (f *Flags) registerPath(fs *flag.FlagSet, k key, _ *Settings) {
	f.paths[k.name] = fs.String(k.flagName(), "", k.usage)
	if k.flagName() == rulesFileFlag {
		fs.String(configFlag, "", "synonym of --"+rulesFileFlag)
	}
}

// registerDuration adds to fs the flag of the duration key k, with its
// default shown from defaults.
func (f *Flags) registerDuration(fs *flag.FlagSet, k key, defaults *Settings) {
	f.durations[k.name] = fs.Duration(k.flagName(), k.get(defaults).(time.Duration), k.usage)
}

// registerBool adds to fs the flag of the bool key k and the flag negating
// it.
func (f *Flags) registerBool(fs *flag.FlagSet, k key, _ *Settings) {
	f.bools[k.name] = fs.Bool(k.flagName(), false, k.usage)
	f.negated[k.name] = fs.Bool("no-"+k.flagName(), false, "do not "+k.usage)
}

// registerCount adds to fs the flag of the integer key k, with its
// default shown from defaults.
func (f *Flags) registerCount(fs *flag.FlagSet, k key, defaults *Settings) {
	n := decimal(k.get(defaults).(int))
	fs.Var(&n, k.flagName(), k.usage)
	f.ints[k.name] = (*int)(&n)
}

// registerChoice adds to fs the flag of the choice key k, with its default
// shown from defaults.
func (f *Flags) registerChoice(fs *flag.FlagSet, k key, defaults *Settings) {
	f.choices[k.name] = fs.String(k.flagName(), k.get(defaults).(string), k.usage)
}

// registerList adds to fs the flag of the list key k, each use of which
// adds one entry.
func (f *Flags) registerList(fs *flag.FlagSet, k key, _ *Settings) {
	f.lists[k.name] = &list{}
	fs.Var(f.lists[k.name], k.flagName(), k.usage)
}

// registerString adds to fs the flag of the string key k.
func (f *Flags) registerString(fs *flag.FlagSet, k key, _ *Settings) {
	f.texts[k.name] = fs.String(k.flagName(), "", k.usage)
}

// decimal is the value of an integer flag, written in decimal as a
// variable or a settings file writes it: unlike flag.Int, it refuses
// 0x10 and reads 010 as 10.
type decimal int

// String writes the value in decimal.
func (d *decimal) String() string { return strconv.Itoa(int(*d)) }

// Set reads s in decimal; the error is the one flag.Int gives, which the
// flag package names the flag in (`invalid value "many" for flag
// -approve-tail-lines: parse error`).
func (d *decimal) Set(s string) error {
	n, err := strconv.Atoi(s)
	switch {
	case errors.Is(err, strconv.ErrRange):
		return errors.New("value out of range")
	case err != nil:
		return errors.New("parse error")
	}
	*d = decimal(n)
	return nil
}

// list is the value of a list flag: each use adds one entry.
type list []string

// String writes the entries as Go quotes them: ["a=b" "c=d"].
func (l *list) String() string { return fmt.Sprintf("%q", []string(*l)) }

// Set adds s as an entry.
func (l *list) Set(s string) error {
	*l = append(*l, s)
	return nil
}

// Resolve returns the settings of the parsed command line for the
// workspace at the host path workspace, those ResolveHost does not
// resolve and stop_timeout, which up takes too (see scopes.resolvable),
// each key taken from the highest source that sets it: its
// flag, its HOSTRUNNER_* variable getenv reads, the workspace settings
// file (--workspace-settings, else
// $HOSTRUNNER_WORKSPACE_SETTINGS, else .devcontainer/hostrunner.yaml in
// the workspace), the workspace's section of the host settings file, its
// common part (--settings, else $HOSTRUNNER_SETTINGS, else
// $XDG_CONFIG_HOME/hostrunner/settings.yaml or
// $HOME/.config/hostrunner/settings.yaml), then the default. Every source
// is read, even when the flags set every key. A flag that cannot be
// applied is a *FlagError.
func (f *Flags) Resolve(getenv func(string) string, workspace string) (Resolved, error) {
	in := f.scopes.resolvable()
	flags, err := f.given(in)
	if err != nil {
		return Resolved{}, err
	}
	return resolve(in, flags, f.file, f.workspaceFile, workspace, getenv, nil)
}

// ResolveRestart returns the settings of the new daemon hostrunner restart
// starts for the host workspace workspace. It is Resolve, except for the
// keys of the container selector (id_label, config_file, devcontainer_id):
// their values come from running, the settings the running daemon reports
// (see Settings.AllowedSettings), not from the settings files or the
// variables, so a selector key running lacks, or a nil running, leaves the
// key unset, even when a file or a variable sets it. A flag of a selector
// key replaces that key's value alone. The values a file or a variable
// sets of a selector key, and no flag does, are IgnoredSelector of the
// result. The running daemon's values are
// read and checked as a variable's, an error naming it as the source (`the
// running daemon: id_label: ...`). Every other key resolves as Resolve
// resolves it.
func (f *Flags) ResolveRestart(getenv func(string) string, workspace string, running map[string]string) (Resolved, error) {
	in := f.scopes.resolvable()
	flags, err := f.given(in)
	if err != nil {
		return Resolved{}, err
	}
	reported, err := reportedLayer(in, running)
	if err != nil {
		return Resolved{}, err
	}
	return resolve(in, flags, f.file, f.workspaceFile, workspace, getenv, &reported)
}

// ResolveAsGiven is Resolve, except that when the flags set every key
// serve takes but those of the container selector neither
// the variables nor any file is read: a daemon its `up` started with
// every setting as a flag runs with them as given, its container
// selector unset unless a flag sets it. It returns the Settings alone:
// serve warns of no ignored rules file.
func (f *Flags) ResolveAsGiven(getenv func(string) string, workspace string) (Settings, error) {
	in := f.scopes.workspaceSettable()
	flags, err := f.given(in)
	if err != nil {
		return Settings{}, err
	}
	for _, k := range keysOf(scopeDaemon) {
		if _, given := flags[k.name]; !given && !k.selector {
			r, err := resolve(in, flags, f.file, f.workspaceFile, workspace, getenv, nil)
			return r.Settings, err
		}
	}
	s := defaults(workspace)
	if err := stack(&s, workspace, getenv, flags); err != nil {
		return Settings{}, err
	}
	return s, nil
}

// ResolveHost returns the settings of a parsed command line that stop,
// restart and approve resolve before they know a workspace, each key
// from its flag, its HOSTRUNNER_* variable getenv reads, the common part
// of the host settings file (as for Resolve), then the default: the
// runtime root under $XDG_RUNTIME_DIR, none when it is unset, 10s to
// stop, and 3 tail lines for approve. A runtime root from the file or a
// variable must be absolute after ~ expansion. A flag that cannot be
// applied is a *FlagError.
func (f *Flags) ResolveHost(getenv func(string) string) (Settings, error) {
	in := f.scopes.commonOnly()
	flags, err := f.given(in)
	if err != nil {
		return Settings{}, err
	}
	return resolveHost(in, flags, f.file, getenv)
}

// given returns the keys of in the parsed command line sets (see layer).
func (f *Flags) given(in scopes) (layer, error) {
	l, err := f.layer()
	if err != nil {
		return nil, err
	}
	return l.only(in), nil
}

// layer returns the keys the parsed command line sets: only flags given
// count, even with their default value. A path is made absolute against
// the current directory, but that of a key marked flagInWorkspace, which
// stack reads against the workspace. A duration at or below zero
// (`--grace: must be positive`), an integer below zero
// (`--approve-tail-lines: must not be negative`), an empty path, a value
// a key's own check refuses (see setValidated), --reread with --no-reread
// and a flag with its synonym (--rules-file with --config) are
// *FlagErrors.
func (f *Flags) layer() (layer, error) {
	l := layer{}
	var err error
	f.fs.Visit(func(fl *flag.Flag) {
		if err != nil {
			return
		}
		flagName := fl.Name
		if flagName == configFlag {
			flagName = rulesFileFlag
		}
		name := strings.ReplaceAll(flagName, "-", "_")
		negatedName, negating := strings.CutPrefix(name, "no_")
		switch {
		case f.durations[name] != nil || f.ints[name] != nil:
			err = f.setChecked(l, name, fl.Name)
		case f.paths[name] != nil:
			if _, set := l[name]; set { // given as itself and as its synonym
				err = &FlagError{fmt.Errorf("--%s and --%s exclude each other", rulesFileFlag, configFlag)}
				return
			}
			if fl.Value.String() == "" {
				err = &FlagError{fmt.Errorf("--%s: %w", fl.Name, errEmptyPath)}
				return
			}
			if mustLookup(name).flagInWorkspace { // read against the workspace (see flagPaths)
				l[name] = fl.Value.String()
				return
			}
			p, absErr := filepath.Abs(fl.Value.String())
			if absErr != nil {
				err = &FlagError{fmt.Errorf("--%s: %w", fl.Name, absErr)}
				return
			}
			l[name] = p
		case f.choices[name] != nil:
			err = f.setChoice(l, name, fl.Name)
		case f.lists[name] != nil:
			err = setValidated(l, mustLookup(name), fl.Name, []string(*f.lists[name]))
		case f.texts[name] != nil:
			err = setValidated(l, mustLookup(name), fl.Name, *f.texts[name])
		case f.bools[name] != nil:
			err = setBool(l, name, *f.bools[name]) // --reread=X rereads X
		case negating && f.negated[negatedName] != nil:
			err = setBool(l, negatedName, !*f.negated[negatedName]) // --no-reread=X rereads !X
		}
	})
	return l, err
}

// setChecked sets the duration or integer key named name in l to the
// value of its flag, flagName; a value check refuses (`--grace: must be
// positive`) is a *FlagError.
func (f *Flags) setChecked(l layer, name, flagName string) error {
	k := mustLookup(name)
	var v any
	if d := f.durations[name]; d != nil {
		v = *d
	} else {
		v = *f.ints[name]
	}
	if err := k.kind.check(v); err != nil {
		return &FlagError{fmt.Errorf("--%s: %w", flagName, err)}
	}
	l[name] = v
	return nil
}

// setChoice sets the choice key named name in l to the value of its flag,
// flagName; a value that is none of the key's values (`--process: invalid
// value "x" (want own or shared or per-request)`) is a *FlagError.
func (f *Flags) setChoice(l layer, name, flagName string) error {
	v, err := mustLookup(name).parse(*f.choices[name])
	if err != nil {
		return &FlagError{fmt.Errorf("--%s: %w", flagName, err)}
	}
	l[name] = v
	return nil
}

// setValidated sets the key k in l to v, the value of its flag,
// flagName; a value k's own check (valid) refuses (`--id-label: id label
// "ab": no '=' between name and value`) is a *FlagError.
func setValidated(l layer, k key, flagName string, v any) error {
	v, err := k.validated(v)
	if err != nil {
		return &FlagError{fmt.Errorf("--%s: %w", flagName, err)}
	}
	l[k.name] = v
	return nil
}

// setBool sets the bool key named name in l to v, given by its flag or
// the flag negating it; both given is a *FlagError.
func setBool(l layer, name string, v bool) error {
	if _, set := l[name]; set {
		flagName := strings.ReplaceAll(name, "_", "-")
		return &FlagError{fmt.Errorf("--%s and --no-%s exclude each other", flagName, flagName)}
	}
	l[name] = v
	return nil
}
