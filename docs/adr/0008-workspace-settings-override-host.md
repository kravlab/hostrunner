# Workspace settings override the host's

A daemon's settings come from flags, `HOSTRUNNER_*` variables, the
workspace settings file (`.devcontainer/hostrunner.yaml` unless
`--workspace-settings` or `HOSTRUNNER_WORKSPACE_SETTINGS` names another)
and the host settings file (`$XDG_CONFIG_HOME/hostrunner/settings.yaml`
unless `--settings` or `HOSTRUNNER_SETTINGS` names another; its section
for the workspace, then its common part), in that order. The workspace
settings file may set every setting a daemon applies but `mount_check`,
the rules file and the ask timeout (`ask_timeout`) included, and wins
over the host settings file.

## Considered Options

- **Only harmless keys in the workspace file** (timeouts, reread), paths
  and the ask timeout on the host alone.
- **The host file winning over the workspace file**: a workspace could
  not change a value the host file sets for all of them.

## Consequences

- hostrunner does not stop the container from writing the workspace
  settings file or the rules file: whether it can depends only on the
  mounts in `devcontainer.json`. A container that can write the
  workspace settings file chooses the daemon's rules file and timeouts,
  but they take effect only once a human allows them with `hostrunner
  allow` ([ADR 0009](0009-allow-rules-and-settings.md)).
- `runtime_root`, `stop_timeout` and `approve_tail_lines` are refused in
  the workspace file and in workspace sections: `stop`, `restart` and
  `approve` read them before they know a workspace (an approval
  session may serve several daemons in turn), and `up`, which also reads
  `stop_timeout`, reads it from the same sources as they do.
- `mount_check` is refused in the workspace settings file, which the
  container could write, so that the container cannot turn off the
  daemon's check of its mounts: only the host settings file (its common
  part or the workspace's section), `HOSTRUNNER_MOUNT_CHECK` or
  `--no-mount-check` sets it.
- `ready_timeout` tunes `up`, not the daemon: `up` reads it from every
  source like the daemon's settings, while `serve` neither reads nor
  checks it.
- As the workspace settings file can change a daemon's settings between
  two container starts, the arm of `up` carries the daemon settings it
  resolved, and a daemon running with others steps aside: a settings
  edit applies on the next container start.
- `hostrunner restart` resolves the new daemon's settings as `up` does,
  for the old daemon's workspace, from the settings files as they are
  then and its own environment, not the environment `up` saw: a restart
  applies a settings edit at once.
