# Plan: per-request, the activation socket and the request process

Ticket: [#175](https://github.com/kravlab/hostrunner/issues/175), parent
[#174](https://github.com/kravlab/hostrunner/issues/174)
([ADR 0014](../adr/0014-per-request-process.md)).
Branch: `feat/daemonless-mode`. Fixed point: `f5004d5`.

Decisions:

- The service instance gets the accepted connection as fd 3 by socket
  activation (`LISTEN_FDS=1`, `LISTEN_PID` checked); stdin, stdout and
  stderr stay off the connection.
- The environment of `up` is kept in a file of its own, NUL-separated
  `NAME=value` entries, read whole by the request process, which runs
  commands and secret sources with it in place of its own.
- Files beside the runtime directory `<dir>`, outside the container's
  reach, mode 0600: the arm record `<dir>.arm.json`, the environment
  `<dir>.env`. Units in `$XDG_RUNTIME_DIR/systemd/user`:
  `hostrunner-<hash>.socket` and `hostrunner-<hash>@.service`, `<hash>`
  the first 16 hex digits of the SHA-256 of the clean runtime directory
  path.
- `up` runs `daemon-reload` and `start` under one deadline of
  `ready_timeout`, then polls until the same deadline that the socket
  file exists and is a socket; no probe connection (it would start a
  request process).
- A request process finds the armed containers by the start-time rule
  with grace 0: `grace` has no effect in this mode. When no armed
  container runs, the lookup fails (`watch.ErrNoArmedContainer`) and the
  request is refused as before an attach: no request runs unchecked.
- `up` with `per-request` fails when a daemon answers on the approval
  socket, telling to stop it; the mode change itself is #177.
- The e2e subtest skips, with the reason, where `systemctl --user` is
  unavailable.

Test seams: S1 the client harness, by mode (`daemon`, `per-request`);
S2 `launch.Up` with a fake `systemctl` on PATH; S3 the `hostrunner`
binary end to end with the fake `systemctl` and its activator, a fake
container runtime and the real client; S4 `settings`; S5 the one-shot
armed lookup in `watch` on its in-process fake runtime; S6 the
devcontainer e2e test.

- [x] 1. daemon: `(*Server).ServeConn` serves one accepted connection,
  `Serve` uses it; `daemon.ServeRequest` serves one connection with a
  new Server. The client harness takes a mode; the tests of run, stdio,
  stdin flow control, exit codes, path checks, secrets, injection and
  dry run run in both modes (S1).
- [x] 2. settings: `process` accepts `per-request` from the flag, the
  variable and both settings files; the allow does not cover it (S4).
- [x] 3. watch: a one-shot lookup of the armed containers with their
  live mount tables, by the start-time rule with grace 0 (S5).
- [x] 4. launch: `up` with `per-request` writes the arm record, the
  environment and the units, reloads the manager and starts the socket
  within `ready_timeout`, fails clearly at each step and never starts a
  daemon; the fake `systemctl` with its activator (S2).
- [x] 5. hostrunner: the hidden `request` subcommand serves fd 3 with
  the arm record, the environment, the allow, the mount check and the
  daemon log, sharing the daemon's wiring with `serve` (S3).
- [x] 6. e2e: a `per-request` subtest through a real user systemd (S6).
- [x] 7. Change-scoped checks, the full test suite once, the handoff
  file.
