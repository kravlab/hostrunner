---
status: proposed
---

# A process per request behind an activation socket

A daemon is a host process that runs for as long as its container,
even when no command comes. With `process: per-request` there is no
such process: `hostrunner up` has the host system (a user systemd
socket unit, `Accept=yes`) hold the devcontainer's socket, and each
connection starts a request process of the same build as that `up`,
which serves one request as a daemon would and ends with it. The
daemon stays (`own`, `shared`); the setting chooses, and the allow
does not cover it, as with ADR 0010.

## Considered Options

- **sshd on the host, with a key restricted to a forced command**:
  needs a running sshd and network access from the container, and puts
  a credential in the container. Rejected.
- **A foreground process for the session**: a daemon in a terminal;
  closing it stops `hostrun`. Rejected.
- **Replacing the daemon**: hostrunner would not run without a user
  systemd. Rejected: a third value of `process`.
- **Unit files in `~/.config/systemd/user`**: they outlive the login
  session and pile up per workspace. Rejected for unit files in
  `$XDG_RUNTIME_DIR/systemd/user`, which `up` writes and a stop
  removes, and which end with the login session.
- **A transient unit from `systemd-run`**: with `Accept=yes` the socket
  looks for a template service, which `systemd-run` does not create,
  and fails at the first connection. Rejected.
- **Approvals through request and answer files**: a second approvals
  protocol. Rejected: the approval session listens on the approval
  socket, and request processes ask it.
- **A service started with the host**, rejected in ADR 0010, stays
  rejected: the host system holds only a socket; no hostrunner process
  runs between requests.
- **No copy of the allowed rules**, as ADR 0009 chose: no daemon runs
  to keep serving the allowed rules, so a human's own edit would stop
  every command until the allow. Rejected: this reopens, for request
  processes only, the copy of the allowed rules ADR 0009 rejected for
  now. `up` still fails on rules not allowed.

## Consequences

- Each request reads the allow, the rules (unless `reread: false`:
  then the rules `up` armed with, which the arm record holds, while
  they are allowed) and runs the mount check itself; the arm is a
  record `up` writes, and the armed container is found per request.
- When the rules file is not allowed, a request process serves the
  copy of the last allowed rules that `up` and `hostrunner allow` keep
  outside the container's reach, and records a pending request once.
  A request process refuses every request while an armed container
  can reach that copy, the arm record or the environment file, even
  read-only.
- Standing approvals live in a file beside the runtime directory and
  end when the activation socket stops or the login session ends;
  session approvals live in the approval session.
- Commands run with the environment of the `up` that created the unit.
- A stop ends the activation socket; running requests finish, as in a
  drain, or are killed with `--kill`. Changing `process` replaces one
  mode with the other, as a step aside does.
- `startup_timeout`, `grace` and `poll_interval` have no effect;
  `ready_timeout` is how long `up` waits for the unit to listen.
- `up` fails when it cannot create the unit; it never falls back to a
  daemon.
- With allowed rules, `up` with `process: per-request` arms a daemon
  that answers on the approval socket of the runtime directory with its
  settings, so that the daemon steps aside, waits until it has stopped,
  then installs the activation socket. With `own` or `shared`, `up`
  stops an activation socket it installed for the runtime directory as
  a drain, removes its units and files, waits until the socket is gone,
  then starts the daemon. With rules not allowed, a daemon keeps serving
  the allowed rules with a warning, as for `own` and `shared`, and an
  activation socket stays and `up` fails.
- `up` reloads the user service manager after it writes the units; the
  socket is removed when it stops (`RemoveOnStop=yes`).
- Request processes append to the daemon log in the runtime directory.
