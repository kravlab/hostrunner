package watch

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/kravlab/hostrunner/internal/selector"
)

// DescribeContainer returns how a message names a container:
// `container <id> "<name>" (config file <path>)`, with `(no config file
// label)` for an empty configFile and without the quoted name for an empty
// name. Logs, warnings and refusals all name a container this way.
func DescribeContainer(id, name, configFile string) string {
	s := "container " + id
	if name != "" {
		s += fmt.Sprintf(" %q", name)
	}
	if configFile == "" {
		return s + " (no config file label)"
	}
	return s + " (config file " + configFile + ")"
}

// WarningKind tells what a Warning is about.
type WarningKind int

// The kinds of Warning. WarningUnknown, the zero value, is that of a
// Warning whose kind was never set: it is about nothing the daemon acts on.
const (
	WarningUnknown WarningKind = iota
	// WarningSeveralConfigs: no container selector setting is set and the
	// armed containers belong to more than one devcontainer config.
	WarningSeveralConfigs
	// WarningPicksNothing: a container selector setting is set, Grace has
	// passed since the arm, the selector picks none of the containers the
	// runtimes report, and the workspace has containers
	// (selector.LocalFolderLabel); the watcher keeps waiting.
	WarningPicksNothing
)

// WarnedContainer is a container a Warning names.
type WarnedContainer struct {
	ID   string
	Name string // empty when the runtime reported none
	// ConfigFile is the container's devcontainer.config_file label
	// (selector.ConfigFileLabel); empty when it carries none.
	ConfigFile     string
	DevcontainerID string // empty for a WarningSeveralConfigs
}

// Warning is something about an arm's containers the watcher warns of,
// once per arm (see Config.Warned and Watcher.Warnings). ArmedAt is the
// time of the arm it is for, which the watcher sets as it records the
// warning: with Kind it identifies the warning, since no kind is warned of
// twice in an arm.
type Warning struct {
	Kind       WarningKind
	ArmedAt    time.Time
	Containers []WarnedContainer
}

// Text returns the warning's message, the one text both the log and the
// approval session show. A WarningPicksNothing names each container's
// devcontainer id too.
func (w Warning) Text() string {
	described := make([]string, 0, len(w.Containers))
	for _, c := range w.Containers {
		d := DescribeContainer(c.ID, c.Name, c.ConfigFile)
		if w.Kind == WarningPicksNothing {
			d += " with devcontainer id " + c.DevcontainerID
		}
		described = append(described, d)
	}
	switch w.Kind {
	case WarningPicksNothing:
		return "the container selector picks none of the workspace's containers: " +
			strings.Join(described, ", ") + "; the daemon keeps waiting for a container it picks"
	default:
		return "the armed containers belong to more than one devcontainer config and no container selector is set: " +
			strings.Join(described, ", ") + "; --config-file or --devcontainer-id on hostrunner up selects one config"
	}
}

// Warnings returns copies of the warnings of the latest arm, each with the
// ArmedAt of that arm, in the order they came; nil from an arm until its
// first warning. A warning for an arm
// before the latest, from a poll in flight during an arm, is not among
// them. It is safe for concurrent use with Run.
func (w *Watcher) Warnings() []Warning {
	w.mu.Lock()
	defer w.mu.Unlock()
	var out []Warning
	for _, warning := range w.warnings {
		warning.Containers = slices.Clone(warning.Containers)
		out = append(out, warning)
	}
	return out
}

// warnOfArmed warns, once per arm, of armed, the armed containers of the
// arm a after its armed set changed: when the container selector is the
// default one and they belong to more than one devcontainer config.
func (w *Watcher) warnOfArmed(a *arming, armed []tracked) {
	if a.warned {
		return
	}
	warning, ok := severalConfigsWarning(w.cfg.Selector, containersOf(armed))
	if !ok {
		return
	}
	a.warned = true
	w.warn(a.at, warning)
}

// ArmedWarnings returns the warnings that hold for armed, the armed
// containers of the arm at armedAt that a one-shot lookup (see FindArmed)
// found, as a Watcher attached to them would hold them (see
// Watcher.Warnings), each with ArmedAt armedAt; nil when none does. It
// reads only Selector of cfg and queries no runtime, so it gives only the
// warning that rests on the armed containers alone, WarningSeveralConfigs:
// WarningPicksNothing is about the containers an arm is still waiting for
// (see warnOfPickingNothing), which a lookup that does not wait has none of.
func ArmedWarnings(cfg Config, armed []Container, armedAt time.Time) []Warning {
	warning, ok := severalConfigsWarning(cfg.withDefaultSelector().Selector, armed)
	if !ok {
		return nil
	}
	warning.ArmedAt = armedAt
	return []Warning{warning}
}

// severalConfigsWarning returns the WarningSeveralConfigs, without ArmedAt,
// for armed, the armed containers of an arm, and true when it holds: sel is
// the default container selector (no selector setting) and armed belong to
// more than one devcontainer config.
func severalConfigsWarning(sel *selector.Selector, armed []Container) (Warning, bool) {
	if !sel.Default() || !severalConfigs(armed) {
		return Warning{}, false
	}
	warning := Warning{Kind: WarningSeveralConfigs}
	for _, c := range armed {
		warning.Containers = append(warning.Containers,
			WarnedContainer{ID: c.ID, Name: c.Name, ConfigFile: c.Labels[selector.ConfigFileLabel]})
	}
	return warning, true
}

// warnOfPickingNothing warns, once per arm, that the selector of the arm
// a, waiting since at least Grace and picking none of the containers the
// runtimes reported, picks none of the workspace's containers either:
// when the selector is not the default one and a query of every runtime
// for selector.LocalFolderLabel=Workspace, the selector not applied,
// lists any. If it lists none, or no runtime answers, it does not warn,
// so a later poll of the arm checks again. That query leaves selection,
// attach and absence alone, and its failures are not logged: the poll's
// own query logs a failing runtime.
func (w *Watcher) warnOfPickingNothing(ctx context.Context, a *arming) {
	if a.warnedPicksNothing || w.cfg.Selector.Default() {
		return
	}
	found := w.workspaceContainers(ctx)
	if len(found) == 0 {
		return
	}
	a.warnedPicksNothing = true
	warning := Warning{Kind: WarningPicksNothing}
	for _, c := range found {
		warning.Containers = append(warning.Containers, WarnedContainer{
			ID: c.ID, Name: c.Name, ConfigFile: c.Labels[selector.ConfigFileLabel],
			DevcontainerID: w.cfg.Selector.DevcontainerIDOf(c.Labels),
		})
	}
	w.warn(a.at, warning)
}

// workspaceContainers queries every runtime, each within QueryTimeout, for
// the containers whose selector.LocalFolderLabel is Workspace, in every
// state, and returns those of the runtimes that answered, in the order of
// the runtimes.
func (w *Watcher) workspaceContainers(ctx context.Context) []Container {
	var found []Container
	for _, rt := range w.runtimes {
		qctx, cancel := context.WithTimeout(ctx, w.cfg.QueryTimeout)
		listed, err := rt.Containers(qctx, selector.LabelFilter{Name: selector.LocalFolderLabel, Value: w.cfg.Workspace})
		cancel()
		if err == nil {
			found = append(found, listed...)
		}
	}
	return found
}

// severalConfigs reports whether armed belong to more than one
// devcontainer config: their devcontainer.config_file labels name more
// than one config (see selector.SameConfigFile), a container without the
// label counting as a config of its own, unlike every labelled one.
func severalConfigs(armed []Container) bool {
	if len(armed) == 0 {
		return false
	}
	first, firstLabelled := armed[0].Labels[selector.ConfigFileLabel]
	for _, t := range armed[1:] {
		configFile, labelled := t.Labels[selector.ConfigFileLabel]
		if labelled != firstLabelled || labelled && !selector.SameConfigFile(configFile, first) {
			return true
		}
	}
	return false
}

// warn logs warning, of the arm at armedAt, which it sets as warning's
// ArmedAt, records it for Warnings unless a later arm came meanwhile, and
// calls Config.Warned with it.
func (w *Watcher) warn(armedAt time.Time, warning Warning) {
	warning.ArmedAt = armedAt
	w.log.Warn(warning.Text(), "workspace", w.cfg.Workspace)
	w.addWarning(armedAt, warning)
	// Outside w.mu: the callback must not hold up Arm, Live or Warnings.
	if w.cfg.Warned != nil {
		w.cfg.Warned(armedAt, warning)
	}
}

// addWarning records a copy of warning, of the arm at armedAt, for
// Warnings; a warning for an arm before the latest is dropped.
func (w *Watcher) addWarning(armedAt time.Time, warning Warning) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if armedAt.Equal(w.armedAt) {
		warning.Containers = slices.Clone(warning.Containers)
		w.warnings = append(w.warnings, warning)
	}
}
