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
