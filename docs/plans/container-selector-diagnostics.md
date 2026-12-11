# Plan: container selector diagnostics (#202)

Branch `feat/container-selector`, fixed point `b1a8186`. Spec #200,
ticket #202, decision record ADR 0013, previous handoff
`docs/handoffs/feat-container-selector.md`.

## Decisions taken before the implementation

- Requester identification compares `/proc/<pid>/ns/mnt` first
  (`os.SameFile`) and, when a link cannot be read (a non-root daemon
  cannot read it for a root process, as for rootful docker), the mount
  ID of the root mount in `/proc/<pid>/mountinfo`.
- The several-configs line is added to the refusals of a failed mount
  check only (both stages), not to other refusals.
- A requester whose namespace matches no armed container is a failed
  identification: the refusal names the container without "another".

## Steps

- [x] 1. `internal/selector`: `Selector.Default()` (built without
  settings) and `Selector.DevcontainerIDOf(labels)`.
- [x] 2. `internal/mountcheck`: the errors that name a container carry
  its `Name` and `ConfigFile`; `Error()` names ID, name and config file.
- [x] 3. `internal/mountns`: `Same(a, b int) (bool, error)`, ns link
  first, the root mount ID of mountinfo when a link cannot be read.
- [x] 4. `internal/watch`: the several-configs warning (default
  selector, armed containers of more than one config), once per arm, on
  attach or join: log, `Config.Warned`, `Watcher.Warnings()`;
  `Watcher.Armed()`.
- [x] 5. `internal/watch`: the picks-nothing warning (waiting, grace
  passed since the arm, selector set, nothing selected, workspace
  containers listed by `devcontainer.local_folder=<workspace>`), once
  per arm, with computed devcontainer ids; the watcher keeps waiting.
- [x] 6. `protocol`, `daemon`, approval session: `FrameDaemonWarning`
  (`Serve.Warnings`), `Server.Warned`, `DaemonInfo.Warnings`; the
  session shows both.
- [x] 7. `daemon`: the mount-check refusal names the container,
  "another" through `WithRequester` when identified as a different
  armed container, the several-configs line while that warning holds;
  the dry run alike.
- [x] 8. `cmd/hostrunner`: wiring (`armedContainerOf`, `PeerCred`,
  `Watcher.Armed`, `mountns.Same`; `Config.Warned` to `srv.Warned`
  whether or not the mount check is on).
- [x] 9. Docs: README, `docs/specs/container-selector.md`, handoff.

## Test seams

1. `selector`: `Default`, `DevcontainerIDOf`.
2. `mountcheck`: the fields and text of the errors.
3. `mountns.Same`: own pid against itself on the real `/proc`; a fake
   proc root (internal test) for the mountinfo fallback and failures.
4. `watch.Watcher` through `watchtest`: both warnings, `Armed()`.
5. `daemon` mount-check internal tests: log, notice, `DaemonInfo`,
   the `hostrun` message, the several-configs line, the dry run, the
   warning notices.
6. `internal/client` approval-session tests: both warnings as notices.
7. `cmd/hostrunner`: `armedContainerOf` and a serve test over
   `watchtest`.
