# Handoff: feat/container-selector

- Branch: `feat/container-selector`
- Fixed point: `2094ea3` (feat(inject): add ${host.workspace} to inject
  templates). The commit of this implementation also carries the
  container selector's glossary entries in `CONTEXT.md` and
  `docs/adr/0013-container-selector.md`, written before the
  implementation.
- Spec: #200 (Container selector). Ticket: #201 (id_label, config_file
  and devcontainer_id pick the daemon's containers). Sibling tickets
  left out: #202 (warnings and mount-check messages naming the
  container, SO_PEERCRED), #203 (restart keeps the selector, e2e test).

## What was built

- `internal/selector` (new):
  - `DevcontainerID` computes the devcontainer id the way
    @devcontainers/cli 0.89.0 does: JS-compatible `JSON.stringify` with
    sorted keys, sha256, base 32, padded to 52 characters.
  - `Selector`: `New`, `Picks`, `Filter`.
  - `ParseIDLabel`, `CheckDevcontainerID`, `SameConfigFile`.
  - The exported label names `LocalFolderLabel` and `ConfigFileLabel`.
- `internal/watch`:
  - `Container` carries `Name` and `Labels`.
  - `Runtime.Containers(ctx, filter)` lists by one label filter.
  - `Config.Selector` decides which containers count; nil means the
    default workspace label.
  - The CLI adapter lists with one `--filter label=…`, inspects with
    one JSON object per line (labels and name included), and applies
    `Picks` in hostrunner.
  - `watchtest` honours the filter.
- `internal/settings`: the daemon settings `id_label`, `config_file`
  and `devcontainer_id`.
  - `id_label` is a new list kind: a repeatable flag, a YAML sequence,
    and `HOSTRUNNER_ID_LABEL` as a YAML flow sequence.
  - `config_file` is a path, read relative to the workspace from every
    source.
  - `devcontainer_id` is a string.
  - Validation names every source. A `config_file` that conflicts with
    an `id_label` naming another config is refused, naming both
    sources.
  - Unset keys are left out of `ArmSettings`, `AllowedSettings` and
    the serve args.
  - `OmittedWhenUnset(name)` and `ConfigFileKey` are exported.
- Wiring:
  - `watcherConfig` builds the selector from the serve config.
  - `launch.serveArgs` passes the parts that are set.
  - `changedSettings` makes a daemon step aside when the arm drops a
    selector key the daemon has.
  - `allowMessage` marks an allowed key that has no default with
    `(default none)`.
  - `allow.CanonicalSettings` follows the links of `config_file` like
    `rules_file`.
  - `stop` counts only the containers the default selector picks.
- README:
  - settings table rows;
  - a "Container selector" section;
  - a two-config example in three variants: `--config-file`,
    `--devcontainer-id ${devcontainerId}`, and `--id-label` with
    `runArgs`.

## Decisions (asked and answered during the session)

- Unset selector keys are omitted from arm, allowed settings and serve
  args. The arms of older `up`s and existing allows still match.
- `HOSTRUNNER_ID_LABEL` is a YAML flow sequence.
- In `ArmSettings`, `id_label` is a sorted, deduplicated JSON array.
- A relative `config_file` is read against the workspace from every
  source, the flag included.
- Test seams:
  1. `internal/selector`;
  2. `watch.Watcher` via `watchtest`;
  3. `watch.CLI` via a fake binary;
  4. `settings.Flags`;
  5. `launch.serveArgs` and step-aside in `armHandler`.
- Accepted at checkpoints:
  - an empty `id_label: []` counts as unset;
  - list entries and `devcontainer_id` must be YAML strings (an
    all-digit id needs quotes);
  - the conflict error is a `*FlagError` only when both values came
    from flags;
  - `Settings` holds a slice, so comparisons use `reflect.DeepEqual`
    (29 test comparisons were rewritten);
  - step-aside on a dropped selector (`settings.OmittedWhenUnset`);
  - `(default none)` in `hostrunner allow`;
  - links in `config_file` are followed for the allow;
  - the label names are exported from `selector`;
  - `settings.ConfigFileKey` is exported;
  - the step-aside log prints `(none)` on either side.

## Deviations

- The inspect format uses `{{json .ID}}`, not `.Id`, because podman
  rewrites only a bare `{{.Id}}`. Checked by hand against docker and
  podman.
- `watchtest`: a container without labels set belongs to every
  workspace (it carries only the filter's label), so existing
  scenarios keep working.
- `stop` applies `Picks` with the default selector. Apart from the
  label filter this changes nothing observable, so no test tells the
  two apart there.
- The README leaves out the warnings that ADR 0013 describes (no
  selector, and no container passing it). They belong to #202 and are
  not implemented.

## Risks and what the reviewer should check

- The devcontainer id follows the tooling's algorithm at 0.89.0. A
  later tooling that changes it makes `devcontainer_id` pick nothing,
  silently until #202 adds the warning. The reference ids in
  `internal/selector/selector_test.go` come from the real CLI.
- `Filter()` sends one label to the runtime and `Picks` does the rest
  in hostrunner. Check that no container the selector picks can miss
  the server-side filter. This matters most for `config_file`: its
  label can differ by links, so it is never the filter.
- `changedSettings` now treats a non-nil but empty arm `Settings` as
  carrying settings. Older `up`s send nil.
- `(default none)` applies to any allowed key missing from the
  defaults, not only the selector keys.
- The README section, `CONTEXT.md` and ADR 0013 against the code.

## Checks

Changed against the fixed point:
- the Go files under `cmd/hostrunner` and
  `internal/{selector,settings,watch,launch,allow,stop}`;
- `README.md`, `CONTEXT.md` and ADR 0013.

Results:
- `go build ./...`, `go vet ./...` and `gofmt -l`: clean after every
  step.
- Change-scoped tests after each step:
  - in the sandbox: `internal/selector`, `internal/settings/...`,
    `internal/allow/...`, `internal/watch/...`;
  - outside it, because they need unix sockets: `cmd/hostrunner`,
    `internal/launch`, `internal/stop`.

  All passed.
- Full suite once at the end: `go test -race -count=1 ./...` gave 26
  packages ok, exit 0. `go vet -tags e2e ./...` was ok.
- No warnings.

Left out:
- e2e tests (`mise run e2e`): they need a real devcontainer runtime,
  and the selector e2e test belongs to #203.
- Markdown lint: none is configured.
- `bats scripts/`: no script changed.

## Process notes

- Subagents wrote outside the repository without a brief that allowed
  it:
  - a test log in the system temporary directory;
  - the Docker Engine API `swagger.yaml`, fetched to check field names.
- A rate-limited subagent was resumed rather than restarted.

## Suggested skills for the next session

`code-review`, `review-feedback`, `code-quality`, `investigation`,
`golang-testing`, `golang-error-handling`, `golang-naming`.

## Review (code-review, Standards and Spec axes)

Fixed point `2094ea3`, reviewed commit `721ac0c`. Fix decision: "Fix
all confirmed findings".

Confirmed and fixed:
- S1/P1: no spec under `docs/specs/`, two stale ones. Added
  `docs/specs/container-selector.md`; updated
  `docs/specs/watch-armed-container.md` and
  `docs/specs/devcontainer-integration.md`.
- S3: the `Filter` doc comment rewrapped.
- S4: `id_label` entries parsed in several places, `checkIDLabels` built
  a throwaway selector. Added `selector.CheckIDLabels`, shared with
  `New`; settings call it (test `TestCheckIDLabels`).
- S5: the repeated switches on a setting's kind became one table,
  `kindSpecs` in `internal/settings/kind.go` (name, check, parse,
  format, YAML tag, flag registration). `key.get`/`key.set` keep their
  switches on the field type.
- S7: the config file label special case lives in `label.literal()`,
  used by `Picks` and `Filter`.
- S8a: `unset` renamed `isUnset`.
- P2: the format of `HOSTRUNNER_ID_LABEL` (a YAML flow sequence)
  documented in the README table, the paragraph on value kinds, and the
  `--id-label` usage.
- P3: the README says an `id_label` entry must be a YAML string.
- P4: `stop.containerRuns` no longer applies `Picks`, which changed
  nothing over the default label filter.
- P5: following links in `config_file` for the allow recorded as a
  decision in the new spec (code unchanged).
- P6: `(default none)` marks only the keys of the container selector
  (`settings.OmittedWhenUnset`); test
  `TestAllowDoesNotMarkAnUnknownSettingAsHavingNoDefault`.

Rejected as erroneous, not fixed:
- S2: `Filter()` against the glossary's _Avoid_ "filter": the _Avoid_
  line is about naming the container selector; `Filter()` returns the
  runtime's `--filter label=` argument, which #200 itself calls the
  label filter.
- S6: speculative generality of the new `key` fields and `kindString`:
  each serves a requirement of #200/#201.
- S8b: `OmittedWhenUnset` says what its doc comment says.

Checks of the fixes:
- `gofmt -l` (selector, settings, stop, cmd/hostrunner): clean;
  `go vet` on those packages and `go build ./...`: ok.
- `go test -count=1` of every package depending on `selector`,
  `settings` or `stop` (cmd/hostrunner, allow, client, daemon,
  hostterm, launch, mountcheck, selector, settings, stop, watch,
  watchtest): all ok, run outside the sandbox for the unix sockets.
- Left out: e2e (needs a real devcontainer runtime; unchanged scope),
  Markdown lint (none configured), `bats scripts/` (no script changed).

# Implementation of #202: diagnostics naming the container

- Branch: `feat/container-selector`.
- Fixed point: `b1a8186` (fix: apply container selector review fixes).
- Spec: #200 (Container selector). Ticket: #202 (Diagnostics: warnings
  and mount-check refusals name the container). Status: done; it
  closes through `Closes #202` when the branch merges into `main`.
  Left out: #203 (restart keeps the selector, e2e test).
- Plan: `docs/plans/container-selector-diagnostics.md` (steps 1-9 done).

## What was built

- `internal/selector`: `Selector.Default`, `Selector.DevcontainerIDOf`.
- `internal/mountcheck`: `WritableError`, `UnreadableError`,
  `UnresolvableError` and `RequirementFailure` carry the container's
  name and config file; `Error()` describes the container with
  `watch.DescribeContainer` (`container <ID> "<name>" (config file
  <path>)`).
- `internal/mountns` (new): `Same(a, b)` compares the mount namespaces
  of two processes: the `/proc/<pid>/ns/mnt` links first, then the
  mount ID of the root mount in `/proc/<pid>/mountinfo`.
- `internal/watch`: `Warning` (`WarningSeveralConfigs`,
  `WarningPicksNothing`), `Warning.Text`, `Config.Warned`,
  `Watcher.Warnings`, `Watcher.Armed`. Several configs: once per arm,
  no selector set, armed containers of more than one config. Picks
  nothing: once per arm, a grace after the arm, the selector set and
  picking none; it lists the workspace's containers with their
  computed devcontainer ids; the watcher keeps waiting.
- `internal/protocol`: `FrameDaemonWarning` (wire value 44),
  `DaemonWarning`, `Serve.Warnings`, `DaemonInfo.Warnings`.
- `internal/daemon`: `Warning`, `WithWarnings`, `Server.Warned` (the
  approval session gets the warnings as notices, also at hello);
  `WithRequester`; refusals of a failed mount check name the container
  (`the container "<name>"`, `another container ("<name>")` when the
  request is identified as from another armed container), add the
  several-configs line while that warning holds, carry no host path,
  exit 126; the dry run gets the same message.
- `internal/approval`: shows `FrameDaemonWarning` and
  `DaemonInfo.Warnings` as notices.
- `cmd/hostrunner`: `wireWatch` joins `wireMountCheck` and the new
  `wireDiagnostics` (warnings, `identifyRequester`); `watchBinding`
  holds the Server and the watcher; `armedContainerOf`; `daemonWarning`.
- Docs: README `#### Diagnostics`; `docs/specs/container-selector.md`
  section `## Diagnostics` with its decisions; `CONTEXT.md` Notice
  lists a warning about the armed containers.

## Decisions (asked and answered during the session)

- Branch: continue in `feat/container-selector`.
- Requester identification: ns/mnt links first, then the root mount ID
  in mountinfo (an unprivileged daemon cannot read the ns link of a
  root-owned container process; checked on a host: readlink of
  `/proc/1/ns/mnt` fails for a user, mountinfo reads).
- The several-configs line goes on refusals of a failed mount check
  only.
- No armed container matching the requester means not identified: the
  refusal says no "another" (the ticket's "(or none of them)" read as
  the fallback).
- CONTEXT.md's Notice entry updated.
- Socket tests and the race run made once at the end, outside the
  sandbox.

## Deviations and decisions on the way

- Config files are compared with `selector.SameConfigFile`, so two
  paths to the same file are one config; a missing config-file label
  counts as its own config.
- The picks-nothing query logs no errors; an empty result retries at
  the next poll.
- A warning may reach a session twice in a narrow race between hello
  and serve (documented in `internal/daemon/warning.go`); duplicates
  are recognised by text.
- Refusals of asks withdrawn by a failing check carry no requester
  (one refusal for all of them).
- The requirement-uncheckable message still names no container; only a
  protected-path `UnresolvableError` with a container gets the named
  form. Two uncheckable failures of different containers are now
  different failures for the notice dedup.
- "Another" is exact equality of the identified ID and the error's
  container ID; an identification error is not logged.
- `identify` is called lazily, at most once per request, only for a
  refusal that names a container.

## Risks and what the reviewer should check

- `internal/daemon/mountcheck.go`: `failureRefusal` reads the warnings
  while `mountState.reporting` may be held; safe only because the
  watcher calls `Warned` outside its own mutex.
- The recheck path (failure between the ask gate and the enqueue)
  passes the requester but has no test of its own (needs a race).
- `warnMu` interleaving between hello and serve is not tested
  deterministically.
- `armedContainerOf` against a real container is not covered (no
  runtime in the tests); the serve tests do not assert "another"
  through a real socket.
- The `!Default()` gate of the picks-nothing warning cannot be observed
  through behaviour.
- README example refusal is shown without the `hostrun:` prefix.

## Checks

- `gofmt -l internal cmd`: clean. `go vet ./...`: ok. `go build ./...`:
  ok.
- `go test -race -count=1 ./...` once at the end, outside the sandbox
  (unix sockets, cgo): exit 0, 27 packages ok, among them
  cmd/hostrunner, client, daemon, mountcheck, mountns, protocol,
  selector, watch.
- During the steps: the touched package's tests per step; step 8's
  socket tests were written in the sandbox and run only in the final
  run.
- Left out: e2e (#203, needs a real devcontainer runtime), Markdown
  lint (none configured), `bats scripts/` (no script changed). No test
  reads the changed Markdown files (grep of `*_test.go`).

## Process notes

- Subagents of steps 6 and 7 wrote backups and a Go cache outside the
  repository, in temporary directories (`/tmp/*.bak`, `/tmp/gc`,
  `$TMPDIR/*.bak`); not deleted.
- Many commands ran outside the sandbox and each asked the user for
  permission; from step 8 on, subagents ran only in the sandbox.

## Suggested skills for the next session

`code-review`, `review-feedback`, `code-quality`, `investigation`,
`golang-testing`, `golang-concurrency`, `golang-error-handling`,
`golang-naming`.

## Review of #202 (code-review, Standards and Spec axes)

Fixed point `b1a8186`, reviewed commit `dc11826`. Fix decision: "Fix
all confirmed findings". Plan: `docs/plans/container-selector-review-fixes.md`.

Confirmed and fixed:
- S2: `lastFrameType` is kept by hand. Guard test
  `TestLastFrameTypeIsTheLastFrameDeclared` parses `protocol.go` and
  checks that it is the last `Frame*` constant declared.
- S3 and P5b: `daemon.Warning` carried `SeveralConfigs bool`, and a
  warning could reach a session twice in the race between its hello and
  the start of its serving. A warning now carries a `WarningKind` (zero
  value unknown) and the `ArmedAt` of its arm (set by the watcher); it
  is identified by arm and kind, not by its text. Each session records
  the warnings it was told of under `warnMu` (hello, start of serving,
  `Warned`), so no warning reaches a session twice, while the same text
  of a later arm still does. Fixed in the daemon, not by dropping
  repeated texts in the client as first proposed.
- S5: one uncheckable message form; a failure without a container is
  worded "the container", never "another".
- P3: in the requirements stage an `UnreadableError` or
  `UnresolvableError` of a container names it, "another container (…)"
  included.
- P6: a restarted container was not identified until the next poll.
  `identifyRequester` gets the request's context, compares with
  `Watcher.Armed` first and, without a match, with
  `Watcher.ArmedWithCurrentProcesses`, which re-inspects only the armed
  containers whose init process is gone (recorded running without a pid,
  or `Runtime.ProcessExists` false) and reads no mount table. On the
  user's answers: a light re-inspection, not `Watcher.Live` (which reads
  every mount table); the liveness check as `ProcessExists` on
  `watch.Runtime`.
- P7: tests of `identifyRequester` over a real unix socket (the test
  process as an armed container; before the attach; a process that does
  not exist) and of `mountState.recheck` with a requester (`the
  container` / `another container` wording, a passed check).
- P1, P2, P4: the three decisions of `docs/specs/container-selector.md`
  (`## Diagnostics`) recorded in a comment on #202.

Rejected as erroneous, not fixed:
- S1: the handoff and plan files are required by the workflow, not
  speculative generality.
- S4: `tell` takes three arguments, each predicate reads its own field.
- S6: `ctx, who, rrs` travel together only into `requestRefusal`.
- S7, S8: no defect named; `DevcontainerIDOf` has an outside caller.
- P5a: a new frame for the warning notice follows the protocol's one
  frame per notice, as `Serve.MountCheck` does.

Risks and what to check:
- A recorded pid reused by another live process counts as alive, so
  that container is not re-inspected and the request may not be
  identified (no "another"); recorded in the spec.
- `ProcessExists` widens `watch.Runtime`: every runtime implements it.

Found on the way: `TestRereadKeepsTheOldRulesOfAnEditNotAllowed`
(`internal/client`) is flaky, as `writeRules` truncates before it
writes; filed as #204, not fixed here.

Process notes: a subagent was first briefed for P6 with a design wider
than the user's answer (a re-inspection of all armed containers); it
was stopped on the user's confirmation and its stub replaced. The
`ProcessExists` interface choice was made by a subagent and accepted by
the user afterwards. RED of three tests added by a subagent was shown
afterwards by a temporary mutation.

Checks of the fixes:
- `gofmt -l cmd internal`: clean; `go vet -tags e2e` and `go test
  -count=1` of cmd/hostrunner, client, daemon, launch, mountcheck,
  protocol, stop, watch, watchtest (the changed packages and those whose
  tests import daemon, watch or watchtest): ok, outside the sandbox for
  the unix sockets; `go build ./...`: ok.
- Left out: e2e (needs a real devcontainer runtime), Markdown lint (none
  configured), `bats scripts/` (no script changed), the other packages
  (no changed input).

# Implementation of #203: restart keeps the container selector; e2e

- Branch: `feat/container-selector`.
- Fixed point: `53499c4` (fix(daemon): apply #202 review fixes).
- Spec: #200 (Container selector), `docs/specs/container-selector.md`.
  Ticket: #203 (Restart keeps the container selector; e2e with two
  devcontainer configs). Status: done; it closes through `Closes #203`
  when the branch merges into `main`. #201, #202 and #203 are all the
  sub-issues of #200.
- Plan: `docs/plans/container-selector-restart.md` (steps 1-7 done).

## What was built

- `internal/settings`: `RegisterRestart` registers `--id-label`,
  `--config-file`, `--devcontainer-id` (`restartKeys`,
  `devcontainerIDKey`); `Flags.ResolveRestart(getenv, workspace,
  running)`: `Resolve` with the selector keys taken from the running
  daemon's `DaemonInfo.Settings` (a source named `the running daemon`,
  above the variables, below the flags; the selector keys of the files
  and variables dropped after they are read: `resolve`'s `running`
  argument, `reportedLayer`, `layer.withoutOptional`).
- `internal/stop`: `Restart.Settings(workspace, running)`; `ending`
  passes `info.Settings`, so the allow check sees the resulting selector.
- `cmd/hostrunner`: `parseStop` resolves restart with `ResolveRestart`.
- `e2e`: `TestDevcontainerTwoConfigs` (no selector; `--config-file`;
  `--devcontainer-id ${devcontainerId}`), `env.config` and
  `configFlags()` for `--config`, `newTwoConfigsWorkspace`,
  `withSelectorFlags`, `containerName`, `expectRunning`.
- Docs: README (Container selector end to end with restart, Settings
  table and the restart exception, Stop and restart);
  `docs/specs/container-selector.md` (`## Restart`, `## End-to-end
  test`, seam 6 in `## Tests`, `## Out of scope` removed).

## Decisions (asked and answered during the session)

- Branch: continue in `feat/container-selector`.
- A selector key the running daemon does not report (unset, or a daemon
  that reports no settings) stays unset: files and variables do not set
  the selector on restart, only restart's flags do.
- The three flags are allowed with `--all`.
- An invalid selector value in a settings file or variable still fails
  the restart, though restart does not use it.
- Test seams: `settings.Flags`, `stop.Run` with a `Restart`, the e2e
  test; plus `parseStop` for the wiring.
- The full test suite ran once at the end (the repository's
  `/implement` rule, chosen over change-scoped tests).

## Deviations and decisions on the way

- e2e order: the agent's container is brought up first and the everyday
  one after the arm. A container already running at the arm is armed
  only as a fallback a grace after the arm when none started after it
  (`docs/specs/watch-armed-container.md`, Watcher), so an everyday
  container started first is not followed and the no-selector case
  showed nothing. Recorded in the spec's `## End-to-end test`.
- The spec's rationales for the three decisions were first written by a
  subagent in its own words; replaced by the reasons given when the
  questions were asked.

## Risks and what the reviewer should check

- `resolve` gained a `running *sourced` argument; with nil, `Resolve`
  and `ResolveAsGiven` must behave as before.
- `reportedLayer` parses the reported `id_label` (a JSON array) as a YAML
  flow sequence (`key.parse`); an entry with characters YAML treats
  specially inside a JSON string must round-trip.
- Restart of a daemon that reports a selector while the settings files
  set another: the restart keeps the daemon's silently (no message
  names the ignored file value).
- The `restarted` line (`changes`) does not name selector changes (not
  asked for).
- e2e `settle` (6 s) before asserting success in the selector cases;
  the no-selector case waits for the daemon log to name the everyday
  container.
- README and spec wording against the code.

## Checks

Changed against the fixed point: `internal/settings/{flags,settings,
restart_test}.go`, `internal/stop/{stop,restart_test}.go`,
`cmd/hostrunner/{main,main_test}.go`, `e2e/devcontainer_test.go`,
`README.md`, `docs/specs/container-selector.md`, the plan and this file.

- `gofmt -l cmd internal e2e`: clean. `go build ./...`, `go vet ./...`,
  `go vet -tags e2e ./...`: ok.
- During the steps: the tests of `internal/settings`, `internal/stop`
  and the restart/parseStop tests of `cmd/hostrunner`; every new test
  RED then GREEN (RED by a temporary mutation where the behaviour
  existed already).
- `go test -race -count=1 ./...` once at the end, outside the sandbox
  (unix sockets): exit 0, 27 packages ok.
- e2e `go test -tags e2e -count=1 -run TestDevcontainerTwoConfigs
  ./e2e/` on docker, outside the sandbox: PASS (89.5 s; no selector,
  config file, devcontainer id); podman skipped (opt-in). No container
  of the test left.
- Left out: the other e2e tests (`mise run e2e`; their inputs changed
  only through the new `env.config`, empty for them, which leaves their
  `up`/`exec` arguments as before); Markdown lint (none configured); `bats scripts/` (no
  script changed).

## Process notes

- Go's default build cache is read-only in the sandbox: `GOCACHE` in
  the session's temporary directory.
- One test run used `GOFLAGS=-mod=mod` needlessly (go.mod and go.sum
  unchanged), and one `go run … -h` ran outside the plan (failed on the
  cache, changed nothing).
- Subagents ran the `internal/stop` socket tests and the e2e test
  outside the sandbox, as the briefs allowed; one also ran vet, gofmt
  and build there.
- A PreToolUse hook denied the step 5 launch on a stale view of step 3;
  relaunched after stating its state.

## Suggested skills for the next session

`code-review`, `review-feedback`, `code-quality`, `investigation`,
`golang-testing`, `golang-cli`, `golang-error-handling`.

## Review of #203 (code-review, Standards and Spec axes)

Fixed point `53499c4`, reviewed commit `65beb19`. Fix decision: "Fix
all confirmed findings". Plan:
`docs/plans/container-selector-restart-review-fixes.md`.

Confirmed and fixed:
- S1 and S2: `withoutOptional` and `reportedLayer` picked the selector
  keys by `key.optional`, one rule in five places under a name that did
  not say so. The field is now `key.selector`, the method
  `withoutSelector`.
- P1: `--id-label devcontainer.config_file=<b>` against the running
  daemon's `config_file` was untested; test
  `TestResolveRestartRefusesAnIDLabelOtherThanTheRunningDaemonsConfigFile`
  (RED by a temporary mutation).
- P8: the round trip of a reported `id_label` was untested; test
  `TestResolveRestartKeepsTheRunningDaemonsIDLabelsAsTheyAre`. It found a
  defect: DEL, the C1 controls and U+FFFE/U+FFFF failed the restart
  (`yaml: control characters are not allowed`) and U+0085 became a space,
  as `formatList` wrote JSON its kind's `parse` (YAML) cannot read back.
  On the user's answer (option A, over decoding JSON in `reportedLayer`
  or accepting JSON in `parseList`) `formatList` writes those characters
  as `\u` escapes (`escapeForYAML`); a case of
  `TestArmAndAllowedSettingsCarryTheSelectorWhenSet` checks the text. An
  allow recorded for such a label no longer matches and needs a new
  `hostrunner allow`.
- P2: the selector cases of the e2e test waited a fixed 6 s of default
  polls. The agent's daemon now polls every 500 ms and `settle` is 12
  polls. On the user's answer the interval is `HOSTRUNNER_POLL_INTERVAL`
  (`env.extra`), not an up flag: `poll_interval` is in the allow and
  restart does not take it from the running daemon.
- P3: the selector cases now run `hostrunner restart` and check again
  that hostrun works and the log does not name the everyday container.
  RED by a mutation that drops the reported selector: the restart fails
  (exit 1, the allow check seeing the changed selector), so the restart
  step, not the log check after it, catches a lost selector.
- P4, P5, P7: the three restart decisions recorded in a comment on #203.
- Docs: `docs/specs/container-selector.md` (`## End-to-end test`, the
  `id_label` format), doc comments of `kind.format`, `formatList`.

Rejected as erroneous, not fixed:
- S3: the handoff file is a log of phases, each section with its fixed
  point; it was created by `721ac0c`, not by `65beb19`.
- P6: the plan and handoff files are required by the workflow; the
  removed `## Out of scope` held only #203 itself.

Found on the way, not fixed: an `id_label` entry with invalid UTF-8 is
accepted by `up` (a flag), but `json.Marshal` writes it as U+FFFD, so
restart keeps a different label without an error (shown by a temporary
test case).

Process notes: the suggested skills `golang-testing`, `golang-cli` and
`golang-error-handling` were loaded after the first edits of step 1;
the Edit tool wrote U+FFFE as raw bytes into a raw string literal, found
by the failing test and replaced by its escape.

Checks of the fixes:
- `gofmt -l cmd internal e2e`: clean; `go vet ./...` and `go vet -tags
  e2e ./...`: ok.
- `go test -count=1` of `internal/settings` and the packages that import
  it (cmd/hostrunner, allow, client, daemon, hostterm, launch, stop):
  ok, outside the sandbox for the unix sockets.
- `go test -tags e2e -count=1 -run TestDevcontainerTwoConfigs ./e2e/` on
  docker, outside the sandbox: PASS (88.9 s); podman skipped (opt-in).
- Left out: the other e2e tests (their inputs changed only through
  `internal/settings`, whose list format changed for characters they do
  not use); Markdown lint (none configured); `bats scripts/` (no script
  changed).

## Branch review
- Branch: `feat/container-selector`
- Primary branch: `main`
- Fixed point: `2094ea3`
- Reviewed commit: `edcf0fe`
- Fix decision: Fix all confirmed findings
- Fix commits: `87156a0`

Review of the whole branch (code-review, Standards and Spec axes) against
#200 and its sub-issues #201-#203. Plan:
`docs/plans/container-selector-branch-review-fixes.md`.

Confirmed and fixed:
- S1-S5: missing doc comments (`noMountCheck` methods, the `Error`
  methods of the mount check errors, `arming.attached`,
  `Watcher.endLocked`, `main`, `exitError`).
- S6: `WarningKind` was defined in `watch` and `daemon` with a switch
  between them; `daemon.Warning.Kind` is a `watch.WarningKind`, whose
  zero value is `WarningUnknown`.
- S7: `identifyRequester`, `identifyPeer` and `armedContainerOf` moved,
  unchanged, to `cmd/hostrunner/diagnostics.go`.
- S9b: the label filter is `selector.LabelFilter` instead of a string
  that `watchtest` parsed back.
- P1: restart dropped the selector keys of the settings files and the
  variables silently; `settings.Resolved.IgnoredSelector` names them and
  restart warns of each (README, spec `## Restart`).
- P9: an `id_label` entry that is not valid UTF-8 is refused
  (`selector.ParseIDLabel`; README, spec).
- P2-P6: the decisions the spec does not state ("(or none of them)",
  the mountinfo comparison, the re-inspection of restarted containers,
  the `\u` escapes of `id_label`, restart and `--all`) recorded in a
  comment on #200.

Rejected as erroneous, not fixed:
- S8: the parameters of `identifyPeer` are the test seams
  `diagnostics_test.go` uses.
- S9a: `requester` returns the comma-ok pair; container IDs are strings
  throughout.
- P7: `config_file` is an id label (ADR 0013), and the glossary names
  hostrunner's own default; the "by default" of the Id label entry is
  the tooling's.
- P8: the same as the earlier S2, no new evidence.
- S10: the reviewer found no violation.

Checks of the fixes:
- `gofmt -l cmd internal e2e`: clean; `go vet ./...`, `go vet -tags e2e
  ./...`, `go build ./...`: ok.
- `go test -count=1` of the changed packages and those importing them
  (cmd/hostrun, cmd/hostrunner, allow, approval, client, daemon,
  fakedaemon, hostterm, launch, mountcheck, selector, settings, shared,
  stop, watch, watchtest): ok, outside the sandbox for the unix sockets.
- e2e `TestDevcontainerTwoConfigs` on docker, outside the sandbox: ok
  (119.9 s); the CLI adapter changed (S9b).
- New tests RED then GREEN: `TestLabelFilterString`, the UTF-8 cases of
  `TestParseIDLabel`, `TestResolveRefusesAnIDLabelFlagThatIsNotValidUTF8`,
  the `ResolveRestart` ignored-selector tests, `TestWarnIgnoredSelector`,
  `TestRestartWarnsOfASelectorValueItIgnores`.
- Left out: the other e2e tests (their inputs changed only through the
  CLI adapter's argument type, whose argv is unchanged and covered by
  the watch tests); Markdown lint (none configured); `bats scripts/` (no
  script changed).

Process notes: the Go build caches of earlier sessions filled the
temporary directory's quota; two of them were deleted on the user's
answer. Step 6 was split into a settings part and a stop part, as the
stop tests need sockets outside the sandbox. The suggested skills
`golang-testing`, `golang-error-handling`, `golang-naming` and
`golang-concurrency` were loaded after steps 1-4.
