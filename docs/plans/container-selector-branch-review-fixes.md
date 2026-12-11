# Plan: fixes of the branch review of feat/container-selector

Branch review of `feat/container-selector`, fixed point `2094ea3` (merge
base with `main`), reviewed commit `edcf0fe`. Spec: #200. Fix decision:
"Fix all confirmed findings". Test seams: those of #200 (`## Tests`);
no new seam.

- [x] 1. S1-S5: doc comments on the `noMountCheck` methods
  (`internal/daemon/mountcheck.go`), the `Error()` methods of the
  mountcheck errors (`internal/mountcheck/{mountcheck,requirements}.go`),
  `arming.attached` and `Watcher.endLocked` (`internal/watch/watch.go`),
  `main`, `exitError.Error` and `exitError.Unwrap`
  (`cmd/hostrunner/main.go`). No behaviour change, no test.
- [x] 2. S6: one warning kind. `watch.WarningKind` gets `WarningUnknown`
  as its zero value; `daemon.Warning.Kind` is a `watch.WarningKind`;
  `daemon.WarningKind` and `daemonWarningKind` go. Refactor: existing
  tests move to the type and stay green.
- [x] 3. S7: `identifyRequester`, `identifyPeer` and `armedContainerOf`
  move from `cmd/hostrunner/main.go` to `cmd/hostrunner/diagnostics.go`,
  unchanged.
- [x] 4. S9b: `selector.LabelFilter` (label name, value, whether any
  value matches) with `String()` giving the `--filter label=` argument.
  `Selector.Filter()` returns it; `watch.Runtime.Containers` takes it;
  `watchtest` reads its fields instead of parsing a string. Existing
  tests move to the type.
- [x] 5. P9: `selector.ParseIDLabel` refuses an `id_label` entry that is
  not valid UTF-8 (it would come back from `ArmSettings` as U+FFFD, a
  different label). Tests first: `internal/selector` and
  `settings.Flags` (the error names the source).
- [x] 6. P1: `hostrunner restart` warns on stderr when a settings file
  or a variable sets a container selector key that restart ignores,
  naming the key, the source and the restart flag that changes it
  (as `IgnoredRules` / `warnIgnoredRules` do for the rules file).
  Tests first: `settings.Flags.ResolveRestart` and `stop.Run` with a
  `Restart`. README (Stop and restart) and
  `docs/specs/container-selector.md` (`## Restart`) updated.
- [x] 7. P2-P6: a comment on #200 recording the decisions not yet in an
  issue: the "(or none of them)" reading (as in the #202 comment), the
  mountinfo fallback of requester identification,
  `Watcher.ArmedWithCurrentProcesses` / `Runtime.ProcessExists`, the
  `\u` escapes of `id_label` in `ArmSettings`, and a pointer to the
  `--all` decision on #203.
- [x] 8. Checks: `gofmt -l`, `go vet ./...`, `go vet -tags e2e ./...`,
  `go build ./...`; `go test -count=1` of the changed packages and the
  packages importing them; e2e `TestDevcontainerTwoConfigs` (step 4
  changes the CLI adapter).
- [ ] 9. Commit the fixes; append `## Branch review` to
  `docs/handoffs/feat-container-selector.md` and commit it.
