# Plan: container selector review fixes (#202)

Fixes of the confirmed findings of the code review of `dc11826` against
`b1a8186` (see `docs/handoffs/feat-container-selector.md`). Fix
decision: "Fix all confirmed findings". Each code step runs test first:
one test, the minimal code that passes it, then the next test; a test of
existing code shows RED by a temporary mutation.

- [x] 1. S2, `internal/protocol`: a guard test parses `protocol.go`
  (`go/parser`), collects every `Frame*` constant and checks that
  `lastFrameType` is the last frame. Seam: the package source.
- [x] 2. S3 and P5b, `internal/watch`, `internal/daemon`,
  `cmd/hostrunner`: `daemon.Warning` carries a warning kind (zero value
  unknown) and the time of its arm instead of `SeveralConfigs bool`; a
  warning is identified by (arm, kind), not by its text; `Warned` does
  not tell a session that its hello or the start of its serving already
  told of it, so no warning reaches a session twice, while the same text
  of a later arm still does. Seams: `daemon.Server` through the approval
  socket (`warning_test.go`), `daemonWarning` (`diagnostics_test.go`),
  and, added on the user's answer, `watch.Watcher` (`watchtest`,
  `internal/watch/warning_test.go`): `Config.Warned` and `Warnings` give
  each warning the `ArmedAt` of its arm.
- [x] 3. S5, `internal/daemon/mountcheck.go`: one uncheckable message
  form; `mountFailureKey.subject` words a failure without a container as
  "the container". Seam: the message table of
  `mountcheck_internal_test.go`.
- [x] 4. P3, same file: in the requirements stage, an `UnreadableError`
  or `UnresolvableError` that carries a container gives a key with the
  container and its name, and the refusal names it ("the daemon cannot
  check the mounts of %s that rule %q requires"). Seam: the same table.
- [x] 5. P6, `internal/daemon`, `cmd/hostrunner`: the identify function
  of `WithRequester` gets the request's context; `identifyRequester`
  looks at `Watcher.Armed` first and, without a match, re-inspects only
  the armed containers whose process is gone, then compares again. On
  the user's answer ("Лёгкая переинспекция"), that re-inspection is a new
  watcher method that returns their current Pid without reading any live
  mount table, not `Watcher.Live`; the expected table reads of
  `TestServeWatchChecksTheLiveMountsAgainRightBeforeTheStart` go back to
  2 and 1. Seams: `identifyRequester`, and, on the user's answer,
  `watch.Watcher` through `watchtest` (`internal/watch/watch_test.go`)
  for the new method. Done as `Watcher.ArmedWithCurrentProcesses`; the
  liveness check is `ProcessExists(pid)` on `watch.Runtime`, accepted on
  the user's answer ("Принять"). Open: a recorded pid reused by another
  live process counts as alive, so that container is not re-inspected.
- [x] 6. P7, tests: `identifyRequester` over a real unix socket pair with
  the test process as an armed container (match), with no armed container
  and with a process that does not exist (errors); the `recheck` path
  with a requester and the "another" wording (internal `daemon` test).
  Seams: `identifyRequester`, `mountState.recheck`.
- [x] 7. P1, P2, P4: a comment on #202 that records the three decisions
  of `docs/specs/container-selector.md` (`## Diagnostics`): an
  unidentified request gets no "another"; the several-configs line goes
  on the refusals of a failed mount check only; the asks a failing check
  withdraws get one refusal without a requester.
- [x] 8. Docs: `docs/specs/container-selector.md` for the behaviour
  steps 2 to 5 change; the README where it quotes a changed message.
- [x] 9. Checks: `gofmt`, `go vet`, `go build`; the tests of the changed
  packages and of the packages that import them (unix-socket tests
  outside the sandbox).
- [x] 10. The outcome of the fix decision appended to the handoff file;
  the fixes committed on their own after commit permission and the
  ticket list confirmation.
