# Handoff: feat/daemonless-mode

- Branch: `feat/daemonless-mode`
- Fixed point: `f5004d5` (docs(adr): renumber the per-request ADR to
  0014). Before it, `98d5b89` merged `origin/main` into the branch,
  resolving a conflict in the CONTEXT.md entry **Mount check**, and
  `83278c1` added the ADR and the terms Activation socket and Request
  process.
- Spec: #174 (`process: per-request`) and
  `docs/adr/0014-per-request-process.md` (status: proposed). Ticket: #175
  (activation socket and request process run a command). Sibling tickets
  left out: #176 (reread, the copy of the allowed rules), #177 (stop,
  restart, mode change), #178 (approvals), #179 (README, e2e, ADR
  accepted).
- Plan: `docs/plans/per-request-activation.md` (decisions, test seams
  S1 to S6, steps 1 to 7).

## What was built

- `internal/daemon`:
  - `(*Server).ServeConn` serves one accepted connection. It was the
    unexported `handle`; `Serve` calls it.
  - `ServeRequest` builds a fresh Server for one connection.
  - `RefuseRequest` answers a connection that a request process cannot
    serve. It reads the opening frame within the request timeout and
    then refuses with the given code and message.
- `internal/settings`: `process` accepts `per-request` from the flag, the
  environment and the host file. It stays in the arm settings and out of
  the allowed settings, like `own` and `shared`.
- `internal/watch`: `FindArmed`, a one-shot lookup of the armed
  containers and their live mount tables. It uses the start-time rule
  with grace 0 and returns `ErrNoArmedContainer` when none runs. The
  stateless part of `Watcher` (polling, merge, mount tables) moved into
  an embedded `inspector`; `Watcher` behaves as before.
- `internal/activation` (new):
  - unit names `hostrunner-<16 hex of sha256(dir)>.socket` and
    `…@.service`;
  - the rendering of the units with systemd escaping;
  - `InstallUnits` (dir 0700, files 0600);
  - the environment file `<dir>.env` (NUL-terminated);
  - the arm record `<dir>.arm.json` (version 1: armed_at, rules_digest,
    settings, serve_args).

  All writes are atomic; reads refuse symlinks.
- `internal/activation/activationtest` (test only): a fake `systemctl` on
  PATH. It logs its calls, injects failures (reload, start, a hanging
  start, never listening) and runs an activator. The activator listens
  on the socket of the unit and, for each connection, runs the
  `ExecStart` of the template service with fd 3, `LISTEN_FDS=1` and
  `LISTEN_PID`.
- `internal/launch`: `up` with `process: per-request` runs
  `upPerRequest`, in this order:
  1. It refuses when a daemon answers on the approval socket.
  2. It installs the client.
  3. It writes the environment file (up's environment) and the arm
     record.
  4. It installs the units.
  5. It runs `systemctl --user daemon-reload` and `start <socket>` within
     `ready_timeout`.
  6. It waits for the socket file.

  Each failing step fails `up` with its error, and no daemon is ever
  started. `Config.Environ` gives the environment to write; nil means
  `os.Environ()`.
- `cmd/hostrunner`: the hidden `request --runtime-dir <dir>` subcommand
  (`request.go`), in this order:
  1. It checks `LISTEN_PID` and `LISTEN_FDS`, then takes fd 3.
  2. It logs to `daemon.log`, each line carrying `request_pid`.
  3. It reads the environment file and the arm record, and resolves the
     settings from the record's serve args in up's environment.
  4. It loads the rules.
  5. It checks the allow. Rules that are not allowed are recorded as
     pending and refused with 126.
  6. It sets up the mount check through `FindArmed`.
  7. It serves the connection with the options it shares with `serve`
     (`serverOptions`, `mountCheckOption`, `attachCheck`, extracted from
     `serve` and `wireMountCheck`).
- `e2e/devcontainer_test.go`: `TestDevcontainerPerRequest`, for docker
  and podman. It skips with the reason when `XDG_RUNTIME_DIR` is unset or
  `systemctl --user show-environment` fails.

## Problems found and what was decided

- A request process with no armed container running: the request is
  refused as before an attach, so no request runs unchecked (user's
  decision, fail closed).
- `grace` in per-request mode: armed containers are found with grace 0
  (user's decision).
- The refusal for rules that are not allowed first carried
  `launch.NotAllowedError`'s text, which names the host rules file and
  workspace. By the user's decision the container now gets
  `notAllowedMessage(digest)`, which names no host path, and the full
  error goes to `daemon.log` only.
- The ADR says a request process serves the copy of the last allowed
  rules when the rules are not allowed. No such copy exists before #176,
  so the request is refused with 126 and recorded as pending.
  `Record.RulesDigest` and `Record.Settings` are written but not read
  yet.
- Branch and ADR number: the task branch is `feat/daemonless-mode`.
  `origin/main` was merged in, and the ADR was renumbered from 0011 to
  0014, because main already had a 0011.

## Deviations and decisions made during implementation

- `up` treats "a daemon answers" as a listener on the approval socket.
- A connection is handed over as fd 3 by socket activation (user's
  decision). The environment goes in a file that the request process
  reads (user's decision).
- Readiness is a deadline on the systemctl calls plus a poll for the
  socket file every 20 ms (user's decision). `WaitDelay` is 200 ms.
- Unit files are 0600. Paths with control characters or invalid UTF-8
  are refused, and so is an executable whose path holds a quote or a
  backslash.
- The client harness loops over the modes explicitly (`forEachMode`,
  user's decision). Tests that only make sense for a daemon stay
  daemon-only:
  - the daemon going away mid-command;
  - an unreachable daemon;
  - a daemon without dry runs;
  - the UTF-8 approval case;
  - the `runOffline` tests;
  - `runout_test.go`.
- In per-request mode `--ask` gets "no approval session serves this
  devcontainer" (126), the same as a daemon without a session.
  Approvals are #178.
- The e2e scenario is a top-level test with per-runtime subtests, like
  the other e2e scenarios, not a `t.Run("per-request")` inside an
  existing test.
- A request process has no watcher. Its mount-check refusals never say
  "another container (…)", and the warning about several configs is not
  shown.

## Risks: what the reviewer should check

- The live systemd path was not run: the session's container has no
  user systemd. These behaviours were checked only against the unit
  syntax and the fake, never against a real manager:
  - fd 3 with `LISTEN_FDS`/`LISTEN_PID` from `Accept=yes`;
  - the unit search path `$XDG_RUNTIME_DIR/systemd/user`;
  - `start` returning once the socket listens;
  - `is-active` saying `active`.

  Run `mise run e2e` (or `go test -tags e2e -run TestDevcontainerPerRequest -v ./e2e/`)
  on a host with user systemd, docker or podman, and the devcontainer
  CLI.
- The e2e test assumes:
  - the container's mount source of the runtime dir equals the `dir` the
    unit hash is computed from (a symlinked `XDG_RUNTIME_DIR` would
    break the names);
  - `HOSTRUNNER_PROCESS` reaches `up` through `initializeCommand`.

  Its cleanup does not stop running `@.service` instances. It leaves the
  runtime dir when `devcontainer up` fails after the units are
  installed. It does not assert that no daemon runs.
- Each request queries the container runtime several times: `FindArmed`
  runs at attach and again for each live check.
- `RefuseRequest` builds a `Server` without `New`. That works because
  `reject` reads only zero-value fields, but it is fragile.
- `TestActivatedConnTakesTheDescriptorAndTheVariables` checks the closed
  fd with `Getpeername` returning EBADF. It could be flaky if another
  goroutine reuses the fd number.
- With rules that are not allowed and a running allowed daemon, `up`
  (own or shared) still arms that daemon. Restart and mode changes with
  per-request go through the `UpLocked` branch untested. Both are #177.
- The atomic temp-file-and-rename writer now exists three times: allow
  `writeTemp`, launch `installClient`, activation `writeFile`. An
  extraction was not done.
- The suffix "(see the daemon log)" is spelled out twice in `request.go`.
- The bodies of #174 and #175 still say "ADR 0011"; the ADR is 0014.
- TDD gaps:
  - step 3 showed no RED for the other-workspace test;
  - step 4 showed no RED for an unwritable unit dir;
  - in step 5 the two `serveRequest` refusal tests went GREEN together;
  - the e2e test was never RED or GREEN, only skipped.
- The settings error "want own or shared or per-request" comes from the
  shared join in `internal/settings/kind.go`; it was not changed.

## Test and linter results

- `gofmt -l .`: clean.
- `go vet -tags e2e ./...`: ok.
- `go test -race -count=1 ./...`: 29 packages ok, exit 0.
- `go test -tags e2e -count=1 -run TestDevcontainerPerRequest -v ./e2e/`:
  SKIP ("XDG_RUNTIME_DIR is not set, so there is no user service manager
  unit directory").
- `bats scripts/`: not run, because no script changed.
- After the runs, no fake activator or request process was left running.

## Suggested skills for the next session

`code-review`, `review-feedback`, `golang-how-to` (with
`golang-concurrency`, `golang-security`, `golang-testing`), `debugging`
for any failure the live e2e shows.

## Review
- Branch: `feat/daemonless-mode`
- Fixed point: `f5004d5`
- Reviewed commit: `63106b6`
- Fix decision: Fix all confirmed findings
- Fix commits: `0b4a1f8`, `7b6dc53`

## Open after the review

- The live `TestDevcontainerPerRequest` e2e test has never run: it skips
  without `XDG_RUNTIME_DIR` and a user service manager. Run it on a host
  with user systemd
  (`go test -tags e2e -count=1 -run TestDevcontainerPerRequest -v ./e2e/`)
  before #179 counts its end-to-end check as done.
- `Up` records the pending request of rules that are not allowed
  (`checkAllowed`) before it takes the lock and before
  `refuseServingDaemon`, so a per-request `up` refused because a daemon
  serves the runtime directory still leaves a request for
  `hostrunner allow`. The spec does not say whether it should; decide it
  in #177, with stop and the mode change.

# Handoff: #176 (reread and the copy of the allowed rules)

- Branch: `feat/daemonless-mode`
- Fixed point: `5a7a79e` (docs(handoff): record the review follow-ups).
- Spec: #174 and `docs/adr/0014-per-request-process.md` (status:
  proposed). Ticket: #176. Left to the sibling tickets: #177 (stop,
  restart, mode change, `up` with rules not allowed), #178 (approvals),
  #179 (README, e2e, ADR accepted).
- Plan: decisions P1 to P9 and test seams S1 to S7, agreed in the
  session; the plan file was a session scratch file and is not in the
  repository.

## What was built

- `internal/rules`: `MissingDigest` (exported), `LoadContent` (the
  policy and the bytes it was parsed from) and `FromContent(digest,
  data)`, which rebuilds the policy `Load` gives from those bytes and
  refuses bytes of another digest.
- `internal/activation`:
  - `RulesCopyFile(dir)` is `<dir>.rules.yaml`, beside the runtime dir,
    outside the container's mounts, like `<dir>.env` and
    `<dir>.arm.json`;
  - `WriteRulesCopy` writes it 0600 atomically, or removes it for a
    missing rules file (`MissingDigest`); `ReadRulesCopy` refuses a
    symlink and reads a missing copy as a missing rules file;
  - `Record.Rules`: the content of the rules up armed with
    (`rules_digest` is its digest). `RecordVersion` stays 1 (no
    compatibility with older records, user's decision).
- `internal/launch`: `upPerRequest` writes the content into the record
  and the copy beside the runtime dir.
- `internal/daemon`: `(*Server).RulesNotAllowed(digest)` marks the
  rules file as holding content not allowed while older rules are
  served: the log line, the pending request and the hostrun warning, as
  the daemon's watcher does. `recordRefusal` now reads the rules file
  through `rulesFile()`, which a request process (no approvals) has.
- `cmd/hostrunner request` (`selectRules`):
  - `reread: false`: serves the rules of the arm record, without an
    allow check (the rules up armed with were allowed by up);
  - `reread: true`: reads the rules file once, checks the allow by its
    digest before parsing; allowed → served; not allowed → the copy is
    served when it is allowed, with `RulesNotAllowed`; no copy, or a
    copy not allowed → the request is recorded and refused with 126.
  - The arm record and the copy are added to the protected paths of
    the mount check (`serveConfig.servesFrom`).
- `cmd/hostrunner allow`: after `AllowAll`, beside each allowed runtime
  dir that has an arm record, writes the exact bytes it checked against
  the request digest as the copy (`keepRulesCopies`). A copy it cannot
  write is returned as an error after it prints what it allowed (P8).

## Problems found and what was decided

- Where the copy lives: beside the runtime dir as `<dir>.rules.yaml`
  (user's decision).
- `reread: false`: a snapshot of up in the arm record, no allow check
  (user's decision).
- `allow` writes the copy only where an arm record exists (user's
  decision): a daemon's runtime dir gets none.
- Acceptance criterion 5 is met by the location of the files plus the
  write check of the mount check (user's decision); a mount that only
  reads them is not refused.
- A missing rules file is the same as no copy file (P2).
- `up` per-request with rules not allowed is unchanged (P3, #177).
  Request processes never write the copy (P4).
- `poll_interval` needs nothing in per-request mode (P6); its README
  note is #179.
- `daemon.recordRefusal` would dereference nil approvals in a request
  process; fixed with `rulesFile()`, shown by a mutation that panicked.

## Deviations and decisions made during implementation

- The existing test `TestRequestProcessRefusesRulesNotAllowedAndRecordsTheRequest`
  now removes the copy after up, so it still covers "nothing allowed to
  serve" (P7).
- TDD: the branches of `selectRules` were written with the first S7
  test; RED for the later S7 tests and for the S1 scenario tests was
  shown by temporary mutations. The S1 tests of rules and activation
  passed on their first run; their RED was shown by mutation too.
- The edits were made in the main session, not by subagents.

## Risks: what the reviewer should check

- `allow` writes the copy at `<entry.RuntimeDir>.rules.yaml`, the
  canonical runtime dir the store keeps; `up` and the request process
  use `filepath.Clean(dir)`. If the runtime dir is reached through a
  symlink, `allow` writes a copy the request processes do not read
  (P9).
- The environment file `<dir>.env` is not in the protected paths.
- The mount check refuses mounts that can write the copy and the
  record, not mounts that can read them.
- `RulesNotAllowed` records the pending request on each request while
  the content stays not allowed; the store keeps one entry per runtime
  dir, which a test checks (`TestRulesNotAllowedKeepsTheRulesServedAndWarns`).
- The live systemd path still has not run (see the risks of #175).

## Test and linter results

- `gofmt -l` on the changed Go files: clean.
- `go vet -tags e2e ./...`: ok.
- `CGO_ENABLED=0 go build -trimpath ./cmd/...`: ok.
- `go test -race -count=1 ./...`: 31 packages ok, exit 0.
- `go test -tags e2e -count=1 -v ./e2e/`: every test skipped (no
  devcontainer CLI; `TestDevcontainerPerRequest`: "XDG_RUNTIME_DIR is
  not set, so there is no user service manager unit directory").
- Not run: `go mod tidy` (go.mod, go.sum and external imports did not
  change), `goreleaser check` (its config did not change), `bats
  scripts/` (no script changed).
- After the runs, no request process or fake activator was left
  running.

## Suggested skills for the next session

`code-review`, `review-feedback`, `golang-how-to` (with
`golang-security`, `golang-testing`, `golang-error-handling`),
`debugging` for any failure.

## Review
- Branch: `feat/daemonless-mode`
- Fixed point: `5a7a79e`
- Reviewed commit: `93aae13`
- Fix decision: Fix all confirmed findings
- Fix commits: `de5378c`

# Handoff: #177 (stop, restart and mode change)

- Branch: `feat/daemonless-mode`
- Fixed point: `efc29d4` (docs(handoff): record the #176 review).
- Spec: #174 and `docs/adr/0014-per-request-process.md` (status:
  proposed). Ticket: #177. Left to the sibling tickets: #178 (approvals,
  the approval session list), #179 (README, e2e, ADR accepted).
- Plan: decisions D1 to D9 and test seams S1 (the fake `systemctl`), S2
  (`launch.Up`), S3 (`stop.Run`, `stop.UpRestart`) and S4 (the
  hostrunner binary with the client), agreed in the session; the plan
  file was a session scratch file and is not in the repository.

## What was built

- `internal/activation/activationtest` (the fake `systemctl`): `stop` of
  the `.socket` unit (the activator closes its listener, removes the
  socket file only with `RemoveOnStop=yes`, waits for its request
  processes, exits; a unit with no file is "not loaded", exit 5),
  `list-units --plain --no-legend --full <patterns>`, `stop` of
  instances (SIGTERM, then SIGKILL after 5 s), `Instances`,
  `ActivatorRunning` and `FailStop` for tests. An instance whose
  request process exits non-zero is listed as `failed`.
- `internal/activation`:
  - the units are named by the canonical runtime dir
    (`allow.Canonical`), like the files beside it (D1);
  - `Record` gains `workspace`, `container_workspace` and
    `build_version`; `RecordVersion` stays 1 (D8);
  - `Lookup(dir, unitDir)` and `Find(root, unitDir)`: an activation
    socket is an arm record whose `.socket` unit file exists;
  - `InstancePattern`, `RemoveUnits`, `RemoveFiles` (the env file, the
    record and the rules copy; missing files are fine).
- `internal/launch`:
  - `ActivationSocket` (`NewActivationSocket`, `RequestProcesses`,
    `Stop`, `Remove`) and `KillRequestProcesses` (`StopRequestProcesses`
    before the review). `RequestProcesses`
    counts only live instances (active, activating, deactivating,
    reloading; user's decision). `Remove` removes the units, reloads
    the service manager, removes the files, then waits until the socket
    file is gone (D2).
  - `UpLocked` with process per-request calls `stepAsideDaemon` first:
    a daemon answering on the approval socket is armed with up's
    settings, steps aside, and up waits until it has stopped (D4). With
    own or shared it calls `endActivationSocket` first: an activation
    socket up installed is stopped as a drain and removed before any
    connection to the socket (D5). `refuseServingDaemon` is gone.
- `internal/stop`:
  - `stop`, `--wait`, `--kill`, `restart`, `--all`, `--choose` and
    `--dir` find activation sockets as well as daemons (`choose`
    merges `daemonlist.List` and `activation.Find`; with `--dir` a
    daemon wins). `stopActivation`: under the dir lock, list the live
    request processes, ask k/w/q as for a daemon ("<dir> runs N
    requests"; without a terminal: "give --kill or --wait"), stop the
    socket, kill or wait for the requests, remove (D3).
  - `restart` always creates the activation socket again with the
    current settings of the record's workspace (D7).
  - `UpRestart` (`up --restart`) looks for an activation socket before
    any connection to the socket and stops it as `stop` does, then runs
    up in its place (D6).
- `cmd/hostrunner`: `parseStop` sets the unit dir from
  `XDG_RUNTIME_DIR`; `up` passes the build version for the record.
- Tests: S1 in `activationtest_test.go`; S2 in
  `internal/launch/perrequest_test.go`; S3 in
  `internal/stop/activation_test.go` and `uprestart_test.go`; S4 in
  `cmd/hostrunner/request_process_test.go` (a command running during
  `stop --wait` finishes; a new run after a stop gets the same 125 and
  message as with no daemon; `stop --kill` ends the request process; no
  socket file is left).
- Docs: ADR 0014 (the consequence on a daemon answering during `up`)
  and CONTEXT.md (Step aside, Restart, Drain) (D9).

## Problems found and what was decided

- Stopping an `Accept=yes` socket does not stop its running instances
  (systemd gives an instance only `After=` and `TriggeredBy=` on its
  socket), so a stop is a drain by itself; `--kill` stops the listed
  instances by name.
- A failed request process stays listed by `list-units` as `failed`;
  counting it made `stop --wait` wait for ever. Only live instances are
  counted (user's decision).
- The open item of #175 (`Up` records the pending request before
  `refuseServingDaemon`): with the refusal gone, a per-request `up` of
  rules not allowed goes through `keepAllowed` like own and shared and
  records the request; an allowed `up` records none.
- A flaky test unrelated to #177,
  `TestServeServesAChangeOfMountsOnlyOnceAllowed` (a non-atomic rules
  write in the test), failed once; it is #209.

## Deviations and decisions made during implementation

- An interrupted `stop --wait` (Ctrl+C, then neither kill nor wait)
  still removes the units and the files and says the requests finish on
  their own: decided in the session, not asked separately.
- In per-request mode `WaitStopped` dials `Socket(dir)` once, only
  after a daemon stepped aside, while that socket is still the
  daemon's. A daemon that takes a per-request arm without stepping aside
  fails the up.
- The D5 drain lives in `UpLocked`, so it also runs under `restart` and
  `up --restart`, where it finds nothing.
- `UpRestart` reads `XDG_RUNTIME_DIR` itself, as `launch.UpLocked`
  does, instead of taking the unit dir from main; an invalid value is
  ignored and no activation socket is looked for.
- The ADR's rejected option "no copy of the allowed rules" still ends
  "`up` still fails on rules not allowed", which is about that option
  and was left as is.
- TDD: most tests cover code written with an earlier test of the same
  step; their RED was shown by temporary mutations. Subagents wrote the
  code; two of them once wrote a file outside the edit tools (a
  `python3` import edit in `perrequest_test.go`, an empty heredoc to
  `uprestart_test.go`); the results were checked.

## Risks: what the reviewer should check

- The fake `systemctl` differs from systemd: it signals one pid, not
  the cgroup; its instance names differ from systemd's; its
  `list-units` states are simplified; only the exact text
  `RemoveOnStop=yes` counts; a unit is looked up by its file only; a
  repeated `start` starts a second activator. The live systemd path has
  still not run (see the risks of #175).
- A plain stop and `up --restart` look the activation socket up before
  they take the dir lock; a concurrent `up` can change it in between.
- `Find` hides the errors of the records it cannot read; records written
  before this ticket lack `workspace`, so `restart` of them resolves the
  settings of an empty workspace.
- `ListenStream` names the runtime dir as given while the unit names use
  its canonical path.
- The `--all` summary said "N of M daemons not stopped" when activation
  sockets were among them; since the review it says "N of M not stopped".
- After a drain, running request processes keep going while their env,
  record and rules-copy files are removed; this assumes they read them
  only at start.
- If something other than a daemon answers on the approval socket while
  an activation socket exists, `stepAsideDaemon` arms it.
- The launch methods of `ActivationSocket` are tested only through S2
  and S3; S4 test 3 relies on a 0.5 s sleep in its command, and "the
  client" in S4 is `client.Run` in the test process, as in the existing
  harness.
- `stop --kill` of a per-request command gives the client 125 "connection
  closed before the command finished"; a daemon-mode `--kill` was not
  compared.

## Test and linter results

- `go test -race -count=1 ./...`: 31 packages ok, exit 0.
- `go vet ./...` and `go vet -tags e2e ./...`: ok.
- `gofmt -l .`: clean.
- During the work: the changed packages (`internal/activation/...`,
  `internal/launch`, `internal/stop`, `cmd/hostrunner`) with `-race`
  after each step, and the new S4 tests three times in a row: ok.
- Not run: the e2e tests (`-tags e2e`, they need a user service manager
  and the devcontainer CLI), `go mod tidy` (go.mod and go.sum did not
  change), `goreleaser check`, `bats scripts/` (their inputs did not
  change).

## Suggested skills for the next session

`code-review`, `review-feedback`, `golang-how-to` (with
`golang-concurrency`, `golang-testing`, `golang-error-handling`),
`debugging` for any failure.

## Review
- Branch: `feat/daemonless-mode`
- Fixed point: `efc29d4`
- Reviewed commit: `f1c94ca`
- Fix decision: Fix all confirmed findings
- Fix commits: `d968002`

## Decided in the review

- A `stop --wait` interrupted while the requests finish still removes
  the units and files of the stopped activation socket, as it did: the
  user chose this; the stop reports that the requests finish on their
  own.

# Handoff: #178 (approvals through a listening approval session)

- Branch: `feat/daemonless-mode`
- Fixed point: `5d7abdf`.
- Spec: #174 and `docs/adr/0014-per-request-process.md`. Ticket: #178
  (blockers #175 and #177 done). Left to the sibling ticket #179
  (README, e2e, ADR accepted).
- Plan: decisions D1 to D9 and test seams S1 (the client harness in
  per-request mode with a real session hub), S2 (the standing file in
  `internal/activation`), S3 (`internal/stop`), S4 (`cmd/hostrunner`
  with the fake `systemctl`) and S5 (the request process's mount
  check), agreed in the session; the plan file was a session scratch
  file and is not in the repository.

## What was built

- Hub (D1): `hostrunner approve`, for a runtime dir with an activation
  socket, runs a hub: a `daemon.Server` built from the arm record as a
  request process is, `WithApprovals` + `WithHub(standing, after)`,
  served by `ServeApprovals` on `<dir>.approval.sock`
  (`internal/daemon/relay.go`, `cmd/hostrunner/hub.go`
  `approvalHub`). `internal/approval` gets the factory through
  `Config.Hub` and keeps one hub per activation socket (`hubs`); it
  lists and awaits activation sockets beside daemons when `Hub` and
  `UnitDir` are set (`internal/approval/daemons.go`,
  `internal/launch/find.go` `launch.Find`).
- Relay (D2): a request process dials the hub (`hubLink`,
  `joinSession`), sends its requests over a relay and gets the answers
  back. New frames: FrameRelay 45, FrameHeld 46, FrameUnanswered 47,
  FrameEnqueued 48, FrameGrant 49, FrameMoved 50, FrameMountCheckPassed
  51. With no hub, `--ask` gets the same refusal as before.
- Standing file (D3, S2): `<canonical dir>.standing.json` (0600,
  atomic, under `<dir>.standing.lock`) in
  `internal/activation/standing.go`, read by request processes and the
  hub (`internal/daemon/standing.go`); `RemoveFiles` deletes it, so a
  stop clears the standing approvals. Session approvals live in the
  hub.
- Take over (D4): the second session asks, the first hub stops
  listening, tells its relays and the new session it moved
  (`takeOverHub`, `moveHub`); each request process follows to the next
  hub with its waiting requests (hub-1 ids kept) and runs going
  (`hubLink.rejoin`, `approvals.rejoined`).
- Add a rule (D5): the hub rereads with the added rule and keeps the
  allowed-rules copy (`keepAddedRule`, `hubAllowRecorder`); a request
  process answered `ScopeRule` rereads its rules before prepare.
- Stop (D7, S3): a hub ends at once on FrameStop; `stopActivation`
  says "N standing and M session approvals end" (`sayHubApprovals`);
  `restart` refuses a hub; `up` recognises a hub (`Armed.Hub`,
  `DaemonInfo.Hub`) and stops it before starting a daemon for own or
  shared; a hub only answers an arm.
- Unreachability (D8, S5): `readsFrom` adds the approval socket, the
  standing file and its lock; the request process refuses a container
  that can reach them
  (`TestRequestProcessRefusesAContainerThatCanReachItsApprovals`).
- Notices (D9):
  - rules not allowed: the hub watches the rules file itself every
    `poll_interval` (`ServeApprovals` runs `watchRules`;
    `watchRulesOptions`) and reports a served file not allowed at its
    start (`reportRulesNotAllowed`, `WithRulesNotAllowed`);
  - runs: start line, output and summary come over the relay, never
    the log;
  - mount checks: request processes forward their attach-time and
    per-request results (a failure with `MountFailureKey`, or a pass)
    only to a hub whose FrameHeld says `MountChecks`; the hub tells its
    session once per path and reason, again after a pass, and keeps
    `DaemonInfo.MountCheckFailed`; the attach result is forwarded
    again to the hub a request process moves to.
- Also built on the way (each on the user's choice): `up` resolves
  `stop_timeout` (settings, flags, README, ADR 0008, CONTEXT.md); the
  runTee race (`runTee.Write` takes the feed before the container
  write); a confirmed stop closes the listeners before FrameStopping
  and `markStopping` waits for a take over in progress; an `--ask`
  whose limit runs out before the hub showed it ends as "nobody
  answered on the host" after a Waiting line, and the ask's limit runs
  from the request's deadline.
- Tests: the approval, session, standing, add-rule, take-over, run,
  repeat, reread-allow and mount-check notice tests of
  `internal/client` run on `forEachMode` (daemon and per-request);
  white-box tests in `internal/daemon/relay_internal_test.go` and
  `approvals_internal_test.go`; S4 in `cmd/hostrunner/hub_test.go`.
- Docs: ADR 0014 (consequences; `poll_interval` tunes the hub's
  rereads), `docs/specs/host-approvals.md` (Notices, unanswered
  requests, standing, delivery), `docs/specs/daemon-stop-restart.md`,
  README (`poll_interval`, the `--ask` limit, the 126 window).

## Problems found and what was decided

- Rules-not-allowed notices: the hub watches the rules file itself
  instead of request processes forwarding them (user's choice).
- A hub that does not say `MountChecks` gets no mount check frames: the
  request process sends nothing (user's choice).
- `--ask` flake (`TestAskLimitUnderAMillisecondExpiresAtOnce/
  per-request`): a limit that ran out before the hub's ack was reported
  as no session. Fixed at the root: expired while the relay serves, a
  Waiting line first, the limit counted from the request's deadline. A
  hub that moved without a next hub taking the request stays "no
  session" (user's choice).
- The full suite found a stop race: a stop confirmed before the
  listeners closed (fixed, see above), and a window in which a take
  over could reach a stopping hub (closed).
- A flaky reread test is product behaviour that predates the ticket (an
  in-place write seen half-written): #214.
- `up` over an activation socket failed with a stop timeout of 0s: `up`
  now resolves `stop_timeout` (outside the ticket text; user's choice).

## Deviations and decisions made during implementation

- D9 changed for rules not allowed (hub watcher, above).
- D8 names `servesFrom`; it does not exist, only `readsFrom` changed.
- `WithHub` takes `after` (the last request number of the hub taken
  over); FrameMoved to a session carries `Moved{LastRequest}`, to a
  request process nothing. No guard against a kept hub-1 id colliding.
- Activation sockets are listed only when the session has a hub
  factory and a unit dir.
- An interrupted stop wait keeps the hub running (user's choice).
- An unreadable standing file counts as 0 standing in the hub's
  running answer; the reason is only in the hub log (user: record
  here; a `RunningList.Error` would carry it).
- A forwarded attach failure does not end the hub's waiting requests,
  as a daemon's `MountChecked` does: each request process refuses its
  own (user's choice).
- A hub ignores `WithMountCheck` (documented on it and on `WithHub`).
- The #176 section of this file says "`poll_interval` needs nothing in
  per-request mode (P6)": no longer true, the hub rereads every
  `poll_interval`; left as the record of #176.
- TDD: most tests of behaviour that already existed were shown RED by
  temporary mutations. Subagents wrote most code; several of them once
  edited a file outside the edit tools (heredoc, `python3`, `cp`), and
  the step-9c one joined script edits with test runs in one command;
  one (the runTee fix) also edited `host-approvals.md` beyond its
  brief. The results were checked.

## Risks: what the reviewer should check

- Not told to a per-request session: a daemon's warnings, an armed
  settings change not allowed, a pending mount check and a re-arm
  (#216); forwarded mount check results are ordered by arrival (#215).
- A request process forwards its attach result on joining after it
  sends its waiting requests; the hub handles them independently, so a
  session may see a request before the failure.
- A request's ack racing its limit can still report no session (#217).
- The UI text "standing (until the daemon stops)"
  (`internal/approval/approval.go`, `internal/protocol/protocol.go`,
  README) is inaccurate in per-request mode.
- `docs/specs/daemon-stop-restart.md` "Choosing the daemon", "Exit
  codes" and "Tests" do not cover activation sockets and hubs.
- `up --restart` over a hub prints no approvals line.
- Relayed run output: the "earlier output not received" boundary of a
  take over is best effort.
- `--ask` gets 126 for about 2 s after a daemon is replaced (the
  session polls); documented, predates the branch.
- Lock order (`approvals.takeovers`, then the mount hold, …, then `mu`;
  `markStopping` takes takeovers then `mu`): check for deadlocks.
- The hub listens on the socket spelled by `--dir`, request processes
  on `servePlace(cfg).RuntimeDir`; a symlinked spelling is untested.
- Tests kept in daemon mode, as they need what per-request cannot
  give: `TestARunCancelledForTheDaemonStoppingIsSummarised`,
  `TestASessionFallingBehindLosesOutputNotItsConnection`, the arm
  warning tests, `TestMountCheckFailureIsNotSentTwiceOrToAnOlderSession`
  (its take over moves the hub),
  `TestMountCheckFailureRefusesWaitingRequests`, the pending, re-arm
  and earlier-arm tests. The rejoin of the attach result is tested only
  in `internal/daemon` (user's choice). Several new tests rely on
  timing (a 400 ms limit with a 300 ms ack, 5 s waits).
- The fake `systemctl` and the live systemd path: as in #175 and #177.

## Test and linter results

- `gofmt -l .`: clean. `go vet -tags e2e ./...`: ok.
- `go test -race -count=1 ./...`: 31 packages ok, exit 0, no data race
  or panic.
- During the work: the changed packages with `-race` after each step;
  new and moved tests repeated (`-count` 30 to 600) where they touch
  timing; flaky runs before fixes are recorded above and in #214.
- Not run: the e2e tests (`-tags e2e`, they need a user service manager
  and the devcontainer CLI; vet covers their build), `go mod tidy`
  (go.mod and go.sum did not change), `goreleaser check` and
  `bats scripts/` (their inputs did not change), a Markdown linter (the
  repository has none).

## Suggested skills for the next session

`code-review`, `review-feedback`, `golang-how-to` (with
`golang-concurrency`, `golang-testing`, `golang-error-handling`),
`debugging` for any failure.

## Review
- Branch: `feat/daemonless-mode`
- Fixed point: `5d7abdf`
- Reviewed commit: `bc2ed00`
- Fix decision: Fix all confirmed findings
- Fix commits: `9526dc5`

# Handoff: #179 (README, end-to-end check, ADR accepted)

- Branch: `feat/daemonless-mode`
- Fixed point: `1cf033e` (docs(handoff): record the review of #178).
- Spec: #174 and `docs/adr/0014-per-request-process.md`. Ticket: #179,
  the last ticket of #174 (blockers #176, #177 and #178 done). The
  ticket's body said "ADR 0011"; it was corrected to 0014 and its
  acceptance criteria ticked.
- Plan: agreed in the session (no plan file): the only test seam is
  the e2e test `TestDevcontainerPerRequest`; no Go test reads the
  README.

## What was built

- `e2e/devcontainer_test.go`, `testPerRequest`, new subtests:
  - `--ask` with an approval session: the test runs `hostrunner
    approve --dir <runtime dir>` (`startApproval`, `approvalSession`),
    asks `hostrun --ask id -u`, answers `o` and checks the output;
  - a rules edit: a rule added on the host (`addRule`, atomic rename)
    is refused with 126 before the allow while `pwd` is served from the
    copy of the allowed rules, and runs after `hostrunner allow`;
  - a stop: `hostrunner stop --dir <runtime dir> --wait` removes both
    units and the socket file, and a later `hostrun pwd` exits 125.
- No hostrunner process remains (`hostrunnerProcesses`,
  `expectNoHostrunnerProcess`): `/proc/*/exe` is compared with the
  hostrunner the test built, within 5 s (`processExitWait`), after `up`,
  after every command subtest and after the stop; only the pid of the
  test's own approval session is excepted, and only while it runs
  (user's decision).
- The cleanup `removeActivation` (systemctl and file removal by hand)
  became `stopActivation`: `hostrunner stop --dir … --kill`, skipped
  once the socket unit is gone.
- README: the `process` row names `per-request`; `startup_timeout`,
  `grace` and `stopped_inspection_max_age` say "accepted and without
  effect" for it; `ready_timeout` covers the activation socket; a new
  section **Process per request** (after **Shared process**): the user
  systemd need, the two units, the files beside the runtime
  directory, what each request process does, approvals, the settings,
  the mode change; a paragraph in **Stop and restart** on activation
  sockets.
- ADR 0014: `status: accepted`.

## Problems found and what was decided

- The live e2e path needed an environment: the session's container has
  no user systemd, no running container engine and no devcontainer
  CLI. By the user's decisions: a docker daemon and `systemd --user`
  were started by hand (the latter needs `/run/systemd/system` to
  exist), and the devcontainer CLI at the version `mise.toml` pins was
  installed. Docker Hub refused the example's image with 429 and one
  mirror refused too; an Alpine-based devcontainer image was tagged
  locally in its place, later replaced by the real image once a pull
  passed.
- RCA of the full e2e failures (user: record as an environment
  failure): `TestDevcontainerIntegration/docker/daemon survives a
  rebuild slower than its grace period` fails because `devcontainer up
  --build-no-cache` asks Docker Hub for the base image again and gets
  429; the next two subtests (`daemon exits after the rebuilt container
  stops at once`, `restart brings a new daemon`) fail as a consequence.
  On the first full run the substitute image caused the same subtest to
  fail on a missing `vscode` user. Daemon mode and its tests were not
  changed by this ticket.

## Deviations and decisions made during implementation

- The ticket lists `poll_interval` among the settings without effect;
  since #178 the approval session's hub rereads the rules file every
  `poll_interval`, so the README says that it tunes only that.
- `stopped_inspection_max_age` is also documented as without effect:
  `watch.FindArmed` reads only the workspace, the selector and the query
  timeout, and inspects afresh on each request.
- The README lists `rules_file`, `reread`, `ask_timeout`,
  `request_timeout`, `mount_check` and the selector keys as applying to
  each request (checked in `serverOptions`, `selectRules` and
  `wireRequestMountCheck`).
- The e2e approval-session helpers repeat the shape of
  `cmd/hostrunner/hub_test.go`'s (`approveSession`); the e2e package
  cannot import them.
- TDD: each subtest covers existing code; RED was shown by temporary
  mutations, each removed before GREEN: a request process sleeping
  10 s before exit (process check), `joinSession` never joining the hub
  (`--ask`), `selectRules` ignoring the allowed copy (rules edit),
  `ActivationSocket.Remove` returning before removing anything (stop;
  a first mutation that still removed the units passed and was
  corrected).

## Risks: what the reviewer should check

- The process check identifies hostrunner by `/proc/<pid>/exe` equal to
  the binary the test built; a request process started from another
  copy of hostrunner would not be seen.
- The `--ask` subtest's goroutine runs `e.exec` with the subtest's `t`
  (only `t.Helper`, no `Fatal`); a `Fatal` after `waitFor` fails leaves
  the goroutine to finish into a buffered channel.
- Only docker was run; podman is opt-in and was not installed.
- Two unit files of an earlier run of this session (which run left them
  was not established) stayed in the session container's user unit
  directory; they are outside the repository.
- The README text was checked against the code and the earlier
  handoffs, not against a second reader.

## Test and linter results

- `gofmt -l e2e/devcontainer_test.go`: clean.
- `go vet -tags e2e ./e2e/`: ok.
- `go test -tags e2e -count=1 -run TestDevcontainerPerRequest -v ./e2e/`
  with a live user systemd and docker: PASS (all 8 subtests; podman
  skipped, not installed). The base test passed live before the change
  too, the first live run of the per-request path.
- `go test -tags e2e -count=1 -v ./e2e/` (the file every e2e test is in
  changed): all PASS but the three `TestDevcontainerIntegration/docker`
  subtests above (Docker Hub 429, environment).
- Not run: `go test ./...` and the other Go packages (no file of theirs
  changed; the mutations were reverted and `git diff` of `internal/` and
  `cmd/` is empty), `bats scripts/`, `goreleaser check`, `go mod tidy`
  (inputs unchanged); no Markdown linter exists.

## Suggested skills for the next session

`code-review`, `review-feedback`, `golang-how-to` (with
`golang-testing`), `debugging` for any failure.

## Review
- Branch: `feat/daemonless-mode`
- Fixed point: `1cf033e`
- Reviewed commit: `ccc045a`
- Fix decision: Fix all confirmed findings
- Fix commits: `278e773`

## Decided in the review

- The e2e cleanup `stopActivation` (`hostrunner stop --dir … --kill`,
  in place of removing the units and files by hand) was not asked for
  by #179. It is kept: the comment of the code it replaced called the
  hand removal a stand-in until hostrunner had a stop command.
- The bodies of #179 and #174 said `poll_interval` has no effect with
  `per-request`, and #174 named "ADR 0011 (proposed)". Both bodies now
  say what the README says: `poll_interval` only sets how often an
  approval session's hub rereads the rules file; the ADR is 0014,
  accepted.

## Branch review
- Branch: `feat/daemonless-mode`
- Primary branch: `main`
- Fixed point: `ee12634`
- Reviewed commit: `1674340`
- Fix decision: Fix all confirmed findings
- Fix commits: `d7e88ad`

## Decided in the branch review

- Spec findings, all fixed:
  - P1: after `update`, the program version an installed unit still
    names is kept, so a request process does not lose its program.
  - P3: a request process names the container of an armed request.
  - P2: the client tests run per-request against the real request
    process and the real approval hub. The serve and request-process
    wiring moved to `internal/serving`.
  - P4–P7: the bodies of #174, #176 and #179 now match what was built.
    They name `stopped_inspection_max_age`, `up --stop-timeout`, the new
    relay frames and the work beyond the stories.
- Standards findings: S1–S14 fixed, with two rejected.
  - S7 was rejected at assessment. The code names the systemd
    `.socket` unit, not the Activation socket term that `CONTEXT.md`
    bans.
  - S10a was rejected at fix time: `ApprovalHub` takes only the unit
    dir, a per-process setting.
- N1 (#208): the flaky allow test read the rules file between the
  truncate and the write of `os.WriteFile`. The serving tests now write
  a rules edit atomically. Before the fix it failed 7 of 200 runs;
  after, 0 of 100 runs for each of the three tests. The same fix
  closes #209, the race of `TestServeServesAChangeOfMountsOnlyOnceAllowed`
  (5 of 200 runs before).
- Known differences and gaps, kept:
  - Six per-request client cases stay on the in-memory hub, because
    the real hub cannot produce their condition:
    - four need the reread question, which the real hub never asks;
    - one needs an allow write that fails after a read that passes,
      and root ignores write protection;
    - one needs a request with no allow record, and the hub always
      records one.
  - The mount-check tests with injected results, the relative-program
    tests and `WithRulesNotAllowed` stay on the in-memory path.
  - A request process refuses with 125 where a daemon refuses with 126
    when the allow cannot be checked. A warning that picks nothing is
    not available in a request process.
  - Not covered per-request:
    - the `FrameArm` refusal on the container's socket;
    - `TestAddRuleRereadsAHandEditWithoutAsking`, which needs a
      settable `poll_interval` in the per-request harness.
  - In `daemon.Server`, if `WithHub` and `WithSessionSocket` are both
    given, the last one wins. No caller combines them.
  - The client tests still edit rules in place with `os.WriteFile`, as
    an editor does. They did not fail in 150 runs.
