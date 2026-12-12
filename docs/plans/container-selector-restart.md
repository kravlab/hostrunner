# Plan: restart keeps the container selector; e2e with two configs

Ticket: [#203](https://github.com/kravlab/hostrunner/issues/203), spec
[#200](https://github.com/kravlab/hostrunner/issues/200)
([docs/specs/container-selector.md](../specs/container-selector.md)).
Branch: `feat/container-selector`. Fixed point: `53499c4`.

Decisions:

- A selector key the running daemon does not report (unset, or a daemon
  that sends no `DaemonInfo.Settings`) is kept unset: the settings files
  and variables do not set the selector on `restart`; only its flags do.
- `--id-label`, `--config-file` and `--devcontainer-id` are allowed with
  `restart --all`; each replaces its key for every daemon restarted.
- An invalid selector value in a settings file or variable still fails
  `restart` (every source is read, as for `Resolve`), though `restart`
  does not use it.

Test seams: `settings.Flags` (restart's flags and resolution), `stop.Run`
with a `Restart` (the restart tests' daemons), the devcontainer e2e test
(docker; podman opt-in).

- [x] 1. settings: `RegisterRestart` adds `--id-label`, `--config-file`
  and `--devcontainer-id`; `RestartUsage` shows them.
- [x] 2. settings: `Flags.ResolveRestart(getenv, workspace, running)`:
  `Resolve` with the selector keys from the running daemon's settings,
  each replaced by its restart flag; the daemon's values are parsed and
  checked as a source named after the running daemon; the config file
  conflict names both sources.
- [x] 3. stop: `Restart.Settings` takes the running daemon's settings;
  `ending` passes `info.Settings`; the allow check sees the resulting
  selector.
- [x] 4. cmd/hostrunner: `parseStop` resolves with `ResolveRestart`.
- [x] 5. e2e: one workspace with an everyday config and an agent config;
  no selector (126, the everyday container named, "another container"),
  `--config-file` and `--devcontainer-id ${devcontainerId}` (success).
- [x] 6. Docs: README (restart, two configs end to end);
  `docs/specs/container-selector.md` (Restart, e2e, out of scope).
- [x] 7. Checks: gofmt, `go vet` (also `-tags e2e`), build, the tests of
  the changed packages, e2e on docker.
