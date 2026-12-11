# Spec: the container selector

Spec: [#200](https://github.com/kravlab/hostrunner/issues/200)
(Container selector). Tickets:
[#201](https://github.com/kravlab/hostrunner/issues/201) (`id_label`,
`config_file` and `devcontainer_id` pick the daemon's containers),
[#202](https://github.com/kravlab/hostrunner/issues/202) (warnings and
mount-check refusals name the container),
[#203](https://github.com/kravlab/hostrunner/issues/203) (restart keeps
the container selector; e2e with two configs).
Decision record: [ADR 0013](../adr/0013-container-selector.md).
Changes the watcher of [watch-armed-container.md](watch-armed-container.md);
vocabulary in [CONTEXT.md](../../CONTEXT.md) (container selector, id label,
devcontainer id, armed container, mount check).

## Goal

The daemon picked the workspace's containers by the
`devcontainer.local_folder` label alone. With two devcontainer configs of
one workspace the daemon of one followed, and mount-checked, the other's
container too, so a container of the other config that can write
`.devcontainer/` made the mount check refuse every command
([#199](https://github.com/kravlab/hostrunner/issues/199)). A daemon now
has a container selector: it follows, and mount-checks, only the
containers the selector picks. Without a selector, selection is as before.

## Settings

Three daemon settings, all optional. Each comes from a flag, a
`HOSTRUNNER_*` variable, the workspace settings file and the host
settings file, as every daemon setting does: the most specific source
gives the whole value.

| Key | Flag | Variable | Kind |
|---|---|---|---|
| `id_label` | `--id-label <name=value>`, repeatable | `HOSTRUNNER_ID_LABEL` | list of strings |
| `config_file` | `--config-file` | `HOSTRUNNER_CONFIG_FILE` | path |
| `devcontainer_id` | `--devcontainer-id` | `HOSTRUNNER_DEVCONTAINER_ID` | string |

- `id_label` is a list: each use of the flag adds one entry; in a
  settings file it is a YAML sequence of strings; in the variable it is a
  YAML flow sequence (`HOSTRUNNER_ID_LABEL='[example.app=agent, "a=b,c"]'`).
  Every entry must be a YAML string, so an entry YAML would read as
  something else (one containing `: `, or starting with `@`, `[`, `{`, `*`,
  `&` or `!`) is quoted; otherwise it is refused. An empty sequence
  (`id_label: []`) counts as unset.
- `config_file` is a path read against the workspace from every source,
  the flag included (unlike `rules_file`, whose flag is read against the
  current directory).
- `devcontainer_id` is a string and must be a YAML string: an id of digits
  alone is quoted in a settings file.

## Selection

A container is picked when it meets every condition that is set:

- With `id_label` entries, the container must carry every one of them
  (`name=value`, matched literally). They replace the default
  `devcontainer.local_folder=<workspace>` label, as the devcontainer
  tooling's `--id-label` replaces its default id labels: a container
  without a `devcontainer.local_folder` label can be picked.
- Without `id_label`, the container must carry
  `devcontainer.local_folder=<workspace>`.
- `config_file` adds the requirement `devcontainer.config_file=<path>`;
  it does not replace the local folder label. The label matches the path
  literally, or when both resolve, symlinks followed, to the same real
  path (the devcontainer tooling writes the label without resolving
  links). A path that does not exist compares literally only.
- `devcontainer_id` adds the requirement that the devcontainer id of the
  container equals it; it does not replace the local folder label.

The same `id_label` entry twice is accepted. An `id_label` entry splits at
its first `=`: the value may be empty and may hold `=`.

### Devcontainer id

Computed as the devcontainer tooling does (`${devcontainerId}`): the id
labels of the container as the JSON text of JavaScript's
`JSON.stringify` with sorted keys, hashed with sha256, the digest written
in base 32 (`0-9a-v`) and padded with `0` to 52 characters
(`internal/selector`, which follows `@devcontainers/cli` 0.89.0; a tooling
that changes the algorithm makes `devcontainer_id` pick nothing, see
ADR 0013). Which labels are hashed:

- the `id_label` names, when given;
- otherwise `devcontainer.local_folder` and, when the container has it,
  `devcontainer.config_file`;
- otherwise (no config file label) `devcontainer.local_folder` alone.

A label named by `id_label` that the container lacks is left out of the
hashed labels.

## Runtime adapter

The listing keeps one label filter: `Runtime.Containers(ctx, filter)` is
asked for the first required label of the selector that is not
`devcontainer.config_file` (`name=value`), because that label matches by
real path and not literally; when the config file label is the only one
required, the filter is its bare name. The CLI runtime runs
`<rt> ps -aq --filter label=<filter>` and one `<rt> inspect` that returns
each container's labels and name beside the fields it returned before
(see [watch-armed-container.md](watch-armed-container.md)). The rest of
the selector is applied in hostrunner, to the labels of each listed
container, before the watcher sees it: containers the selector does not
pick are never armed, joined, counted for absence or returned by `Live`
(so never mount-checked). A container removed between the listing and the
inspection is absent, as before; the containers of every answering runtime
are merged.

A selected container that starts after the arm joins the armed
containers (a recreated Compose container).

## Validation

Refused when the settings are resolved, by `up` and by the daemon when
it loads them; the error names the source (flag, variable, settings
file) of what it refuses:

- an `id_label` entry with no `=`, with an empty name, or that is not
  valid UTF-8;
- two values for one `id_label` name;
- an `id_label` entry or `devcontainer_id` that is not a YAML string;
- `devcontainer_id` that is not 52 characters of `0-9a-v`;
- `config_file` together with an `id_label` entry of
  `devcontainer.config_file` that names another config (same-file as
  above); the error names the source of both. It is a flag error only
  when both come from flags.

## Arm, allow and step aside

- A key no source sets is omitted from the arm settings, from the allowed
  settings and from the arguments `up` gives `serve` (one `--id-label` per
  entry, `--config-file`, `--devcontainer-id`), so the arms of older `up`s
  and existing allows still match. A `serve` whose flags give every other
  daemon setting reads no variable or file, so its selector is unset unless
  a flag sets it.
- In the arm settings `id_label` is a JSON array of its entries, sorted
  and without repeats: the same labels in another order are the same
  selector. The characters YAML reads only escaped (DEL, the C1 controls,
  U+FFFE and U+FFFF) are written as `\u` escapes, so that restart reads
  the array the running daemon reports back as a YAML flow sequence, as
  it reads `HOSTRUNNER_ID_LABEL` (see [Restart](#restart)).
- A daemon steps aside for a new one when the selector changes, and when
  an arm that carries settings lacks a selector key the daemon has (the
  selector was dropped). An arm without settings, from an `up` that
  predates them, compares nothing. The log of the step aside prints
  `(none)` for the side that lacks a key.
- The allow covers the three keys: `hostrunner allow` prints each one
  the pending request sets, and marks it ` (default none)` (the defaults
  have none; any other key is marked with its default only when it
  differs). Decision: the allow store keeps `config_file` canonical, with
  links followed, as it keeps `rules_file`, so the same config reached
  through a link needs no new allow; a path that does not exist is held
  by its cleaned absolute path.
- `stop` of a daemon from before `Stops` asks the runtimes whether its
  container runs: it counts the running containers the
  runtime lists with the default label filter
  `devcontainer.local_folder=<workspace>`, with no further selection.

## Diagnostics

Ticket #202. Two warnings of the watcher (`internal/watch/warning.go`),
each raised once per arm, logged in `daemon.log` and shown to the approval
session as a notice (also at its hello, from `DaemonInfo.Warnings`). A
warning is identified by its arm and kind (`Warning.sameAs`), whatever
its text; each session records the warnings it was told of (hello, start
of serving, `Server.Warned`) under `warnMu`, so it is told of each
warning of an arm exactly once, and a warning of a later arm with the
same text is told again (`internal/daemon/warning.go`):

- Several configs: no selector setting is set and the armed containers
  belong to more than one devcontainer config. Config files are compared
  as the same file (`selector.SameConfigFile`); a container without a
  config file label counts as a config of its own. Text:
  `the armed containers belong to more than one devcontainer config and no
  container selector is set: <containers>; --config-file or
  --devcontainer-id on hostrunner up selects one config`.
- Picks nothing: a selector setting is set, `Grace` has passed since the
  arm and the selector picks none of the containers, while the workspace
  has containers, listed by the label
  `devcontainer.local_folder=<workspace>` with the selector not applied.
  The daemon keeps waiting. Text: `the container selector picks none of
  the workspace's containers: <containers>; the daemon keeps waiting for a
  container it picks`, each container followed by
  `with devcontainer id <id>`.

A container is named `container <id> "<name>" (config file <path>)`
(`watch.DescribeContainer`), without the name when the runtime reports
none, with `(no config file label)` for no config file label.

The refusals of a failed mount check, both stages, name the failing
container (`the container "<name>"`, by its ID when it has no name; exit
code 126; `the container` when the failure names none), never its config
file, as the message holds no host path. The
log, the approval session's notice and `DaemonInfo.MountCheckFailed` carry
the error's text, which names ID, name and config file
(`internal/mountcheck`).

- The refusal says `another container ("<name>")` when the request is
  identified as coming from a different armed container than the failing
  one. The requester is identified from the connection's `SO_PEERCRED` pid
  and a comparison of its mount namespace with that of each armed
  container's init process (`cmd/hostrunner` `identifyRequester` and
  `armedContainerOf`, `internal/mountns`).
- An unreadable or unresolvable mount of a container in the requirements
  stage names it too: `the daemon cannot check the mounts of the
  container "<name>" that rule "<rule>" requires: the command is
  refused`, worded `another container (…)` like the others; without a
  container, `… of the container that rule "<rule>" requires …`
  (`failureKey`, `mountRequirementUncheckableMessageForm`).
- When no armed container matches the client as last inspected, the
  daemon re-inspects the armed containers whose init process is gone
  (recorded running without a pid, or its pid no longer exists), reading
  no mount table, and compares again (`identifyPeer`,
  `Watcher.ArmedWithCurrentProcesses`, `Runtime.ProcessExists`). Known
  limit: a recorded pid reused by another live process counts as alive,
  so that container is not re-inspected.
- While the several-configs warning holds, the refusals of a failed mount
  check carry, before the way to turn the check off:
  `; another devcontainer config's container is armed: --config-file or
  --devcontainer-id on hostrunner up selects one config`.
- The dry run gets the same message as a run.

Decisions:

- The ticket said `SO_PEERCRED` plus a mount-namespace comparison. The
  namespaces are compared by the `/proc/<pid>/ns/mnt` links first
  (`os.SameFile`) and, when a link cannot be read, by the mount ID of the
  root mount in `/proc/<pid>/mountinfo`: an unprivileged daemon cannot
  read the ns link of a root-owned container process (as with rootful
  docker).
- A request that is not identified (any failure, or no armed container
  matches) is worded as from the failing container: the refusal does not
  say "another".
- The several-configs line is added to the refusals of a failed mount
  check only, not to other refusals.
- Config files are compared as the same file, as `config_file` is.
- A restarted container is found by a light re-inspection of the armed
  containers whose process is gone, not by `Watcher.Live`, which would
  read every mount table.
- The refusals for asks a failing check withdraws (`mountCheckFailed`) are
  one refusal for all of them and carry no requester, so none says
  "another".

## Restart

Ticket #203. `hostrunner restart` starts the new daemon with the settings
it resolves as `up` does, except that the container selector is the
running daemon's: its values come from what the daemon reports
(`DaemonInfo.Settings`, `stop.Restart.Settings` called with it), not from
the settings files or the variables (`settings.Flags.ResolveRestart`;
the running daemon is a source above the variables and below the flags,
and the selector keys of every other source are dropped, `resolve`,
`reportedLayer`).

- `--id-label` (repeatable), `--config-file` and `--devcontainer-id` are
  restart's flags (`restartKeys`). Each replaces only the key it names;
  the other keys stay the running daemon's.
- A selector key the running daemon does not report stays unset, whatever
  the settings files and the variables say: they do not set the selector
  on restart, only restart's flags do. This covers a daemon of an older
  hostrunner, which reports no settings. Decision: the selector is always
  the running daemon's, as #203 and ADR 0013 say, a missing key being
  unset as `OmittedWhenUnset` has it.
- Restart warns of each selector value it ignores, once per run per
  value (`settings.Resolved.IgnoredSelector`, `hostterm.WarnIgnoredSelector`):
  `hostrunner: warning: <value> is ignored: restart keeps the running
  daemon's container selector; restart's --id-label, --config-file or
  --devcontainer-id changes it`. A key a restart flag sets is not listed.
- The flags are allowed with `--all`: each replaces its key for every
  daemon restarted; a relative `--config-file` is read against each
  daemon's workspace. Decision: allowed rather than refused, though a
  `--devcontainer-id` names one config, so the daemons of other configs
  pick nothing and warn so (see [Diagnostics](#diagnostics)).
- An invalid selector value in a settings file or a variable still fails
  the restart, though restart does not use it: every source is read, as
  for `up`. Decision: as `Resolve` reads every source even when flags set
  every key; the same value fails the next `up` anyway, so the error
  shows at once.
- The values the running daemon reports are read and checked as a
  variable's, with the source name `the running daemon`
  (`the running daemon: devcontainer_id: …`). A selector that can pick
  nothing, such as a `--config-file` and the daemon's `id_label` that name
  different configs, fails the restart before anything stops, naming its
  sources (`--config-file and the running daemon: id_label: config file
  … and id label … name different devcontainer configs; the daemon keeps
  running`).
- The allow check sees the resulting selector: a changed selector needs a
  `hostrunner allow`, as on `up`, and without it the daemon keeps
  running (see [Arm, allow and step aside](#arm-allow-and-step-aside)).

## End-to-end test

`TestDevcontainerTwoConfigs` (`e2e/devcontainer_test.go`, Docker; podman
opt-in with `HOSTRUNNER_E2E_PODMAN=1`) brings up one workspace with two
configs: the everyday config `.devcontainer/devcontainer.json`, without
hostrunner and with the default read-write workspace mount, and the agent
config `.devcontainer/agent/devcontainer.json`, the example's `hostrunner
up`, with the selector flags added by the case. Three cases, run per
runtime:

- No selector: `hostrun pwd` exits 126 with `another container ("<name>")`
  naming the everyday container, and the daemon log names it. That the
  refusal says "another" confirms that `SO_PEERCRED` gives the daemon the
  client's PID in the host's PID namespace.
- `--config-file .devcontainer/agent/devcontainer.json`, and separately
  `--devcontainer-id ${devcontainerId}`: `hostrun pwd` succeeds while the
  everyday container runs, and the daemon log never names it; so it stays
  after `hostrunner restart`, which starts a new daemon keeping the
  selector. In these cases the daemon polls every 500 ms
  (`HOSTRUNNER_POLL_INTERVAL`, which up, allow and restart all read, as
  `poll_interval` is in the allow and restart does not take it from the
  running daemon), and the test gives it a dozen polls to notice the
  everyday container before each check.

Deviation: the agent's container is brought up first and the everyday one
after the daemon's arm. The watcher arms a container that started after
the arm, and a container that already runs is armed only when no such
container is found a grace after the arm (see
[watch-armed-container.md](watch-armed-container.md), Watcher); an
everyday container running before the arm would not be armed, so the case
without a selector would show nothing. One that starts after the arm joins
the armed containers, as a recreated Compose container does.

## Tests

Seams:

1. `internal/selector`: `New`, `Picks`, `Filter`, `ParseIDLabel`,
   `CheckDevcontainerID`, `SameConfigFile`, `DevcontainerID`.
   Tests: selection without settings, with id labels, with `config_file`,
   with `devcontainer_id` (default labels, id labels, local folder only),
   with all three; `config_file` matching by real path (label or path
   through a symlink, a config file id label, a path that does not
   exist); the filter; entry and id checks; the devcontainer id against
   reference ids obtained from the devcontainer tooling.
2. `watch.Watcher` through `watchtest.Runtime` (which honours the filter
   and gives containers labels): only the own config's container is armed
   and followed; without a selector every config's container is armed; an
   `id_label` replaces the local folder label; only a selected container
   joins the arm; the selector applies to the containers of every
   runtime; `config_file` and `devcontainer_id` keep the local folder
   label; the devcontainer id picks its config's container.
3. `watch.CLI` through a fake docker/podman binary: one label filter,
   labels and names parsed from the inspection (and a container without
   labels), a container gone before the inspection absent, the other
   existing listing and inspection cases.
4. `settings.Flags` and `settings.Resolve`: each key from every source,
   whole-value layering, each validation error naming its sources, the
   keys in the arm and allowed settings when set and omitted when not,
   `OmittedWhenUnset`, `ResolveAsGiven`, restart's resolution.
5. `launch.serveArgs` (the set parts of the selector given to `serve`) and
   `armHandler` in `cmd/hostrunner` (step aside on a changed or dropped
   selector, the same labels in another order, an arm without settings);
   `watcherConfig` (the watcher's selector from the serve config);
   `allowMessage` (`(default none)`, no mark on an unknown key) and
   `allow.CanonicalSettings` (links of `config_file` followed).
6. Restart: `settings.Flags.ResolveRestart` and `RegisterRestart` (the
   daemon's selector kept, a key it lacks unset whatever a file or a
   variable sets, each flag replacing only its key, an invalid reported
   value naming `the running daemon`, `RestartUsage`); `stop.Run` with a
   `Restart` (selector kept, each flag replaces its key, an invalid
   selector leaves the daemon running, the allow check sees the
   selector); `parseStop` in `cmd/hostrunner` (the running daemon's
   selector reaches the resolution); the e2e test above.
