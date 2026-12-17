// Package servingtest is for tests only: the helpers that the tests of
// package serving and of the hostrunner command, which wires it, share:
// fake environments for resolving settings, the settings of a tuned
// daemon, the pending allow request of a workspace, and the rules of a
// hand-edit test of serve.
package servingtest

import (
	"time"

	"github.com/kravlab/hostrunner/internal/allow"
	"github.com/kravlab/hostrunner/internal/settings"
	"github.com/kravlab/hostrunner/internal/settings/settingstest"
)

// HandEditLoaded is the rules a hand-edit test of serve starts with, and
// HandEdited the edit, which adds a rule for `sh -c 'exit 3'`.
const (
	HandEditLoaded = "rules:\n  - command: true\n    args: none\n"
	HandEdited     = HandEditLoaded + "  - command: sh\n    args: any\n"
)

// Tuned is the built-in settings (settingstest.Defaults) with the rules
// file, the startup timeout, the grace and reread given.
func Tuned(rulesFile string, startupTimeout, grace time.Duration, reread bool) settings.Settings {
	s := settingstest.Defaults(rulesFile)
	s.StartupTimeout, s.Grace, s.Reread = startupTimeout, grace, reread
	return s
}

// NoEnv is a getenv for an empty environment: no HOSTRUNNER_* variable,
// and no HOME or XDG_CONFIG_HOME, so no default host settings file.
func NoEnv(string) string { return "" }

// WithDataHome returns getenv with XDG_DATA_HOME set to /data, so the
// allow store of an up or a serve lies in /data/hostrunner/allow.
func WithDataHome(getenv func(string) string) func(string) string {
	return func(name string) string {
		if name == "XDG_DATA_HOME" {
			return "/data"
		}
		return getenv(name)
	}
}

// EnvOf is a getenv over vars; every other variable is empty.
func EnvOf(vars map[string]string) func(string) string {
	return func(name string) string { return vars[name] }
}

// PendingOf returns the pending request of the runtime directory rd of
// ws in store, as PendingAll returns it; ok is false when there is none.
func PendingOf(store allow.Store, ws, rd string) (e allow.Entry, ok bool, err error) {
	requests, err := store.PendingAll(ws)
	if err != nil {
		return allow.Entry{}, false, err
	}
	for _, e := range requests {
		if same, err := allow.SameWorkspace(e.RuntimeDir, rd); err != nil || same {
			return e, err == nil, err
		}
	}
	return allow.Entry{}, false, nil
}
