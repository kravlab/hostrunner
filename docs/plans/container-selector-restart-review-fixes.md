# Plan: container selector restart review fixes (#203)

Fixes of the confirmed findings of the code review of `65beb19` against
`53499c4` (see `docs/handoffs/feat-container-selector.md`). Fix
decision: "Fix all confirmed findings". Each code step runs test first:
one test, the minimal code that passes it, then the next test; a test of
existing code shows RED by a temporary mutation. Seams: `settings.Flags`
and the e2e test, as agreed for #203.

- [x] 1. S1 and S2, `internal/settings`: the field `key.optional` becomes
  `key.selector` and `layer.withoutOptional` becomes
  `layer.withoutSelector`, so the one predicate of a container selector
  key has a name that says so; doc comments follow. A refactoring with no
  change of behaviour: the package's tests stay green.
- [x] 2. P1, `internal/settings/restart_test.go`: `--id-label
  devcontainer.config_file=<b>` against the running daemon's
  `config_file` `<a>` is an error naming both sources (`the running
  daemon: config_file and --id-label: ...`), no `*FlagError`.
- [x] 3. P8, same file: id labels with `,`, `:`, `#`, `"` and `<&>`,
  reported as `Settings.ArmSettings` writes them, come back unchanged
  from `ResolveRestart`. A failure is diagnosed (root cause) and fixed in
  `reportedLayer`.
  Extended on the user's answer (option A): DEL, the C1 controls, U+0085
  and U+FFFE/U+FFFF failed (YAML refuses them raw, or reads U+0085 as a
  line break) because `formatList` wrote JSON its kind's `parse` cannot
  read back; `formatList` now writes them as `\u` escapes
  (`escapeForYAML`), tested by the round trip and by the text of
  `ArmSettings` (`TestArmAndAllowedSettingsCarryTheSelectorWhenSet`).
- [x] 4. P2, `e2e/devcontainer_test.go`: the selector cases give the
  agent's daemon an explicit short poll interval, and `settle` is a
  number of those polls with a margin. Changed on the user's answer: the
  interval is the variable `HOSTRUNNER_POLL_INTERVAL` (`env.extra`), not
  an up flag, as `poll_interval` is in the allow and restart (step 5)
  does not take it from the running daemon; up, allow and restart read
  the same variable.
- [x] 5. P3, same file: the selector cases then run `hostrunner restart
  --dir <runtime dir>`; after `settle`, hostrun still works and the
  daemon log still does not name the everyday container.
  `docs/specs/container-selector.md` (`## End-to-end test`) follows.
- [x] 6. P4, P5 and P7: a comment on #203 records the three decisions
  (the selector flags are allowed with `--all`; files and variables do
  not set the selector on restart; a key the running daemon does not
  report stays unset).
- [x] 7. Checks: `gofmt -l`, `go vet` (also `-tags e2e`), `go test
  -count=1` of `internal/settings` and the packages that import it, and
  `go test -tags e2e -count=1 -run TestDevcontainerTwoConfigs ./e2e/` on
  docker.
- [x] 8. The outcome of the fix decision appended to the handoff file;
  the fixes committed in their own commit.
