---
status: accepted
---

# A container selector beside the workspace label

The daemon picked the workspace's containers by the
`devcontainer.local_folder` label alone, so with two devcontainer
configs of one workspace the daemon of one followed and mount-checked
the other's container: a container of the other config that can write
`.devcontainer/` refused every command, with nothing in the requesting
container naming the cause
([#199](https://github.com/kravlab/hostrunner/issues/199)). A daemon
now has a container selector, three daemon settings that all must hold:
`id_label` (`name=value` labels a container must all carry, as the
devcontainer tooling's `--id-label`), `config_file` (the same as an
`id_label` of `devcontainer.config_file`) and `devcontainer_id` (the
`${devcontainerId}` of the config, which the daemon recomputes from a
container's id labels as the devcontainer tooling does). An `id_label`
replaces the default `devcontainer.local_folder` label, as `--id-label`
does in the devcontainer tooling; `config_file` and `devcontainer_id`
add to it. Without a selector the daemon picks as before and warns when
its armed containers belong to more than one config.

## Considered Options

- **Only `config_file`**: covers #199 but not configs brought up with
  `--id-label`, whose containers may lack `devcontainer.local_folder`
  and are not seen at all. Kept as a shorthand, not the only way.
- **Only `id_label`**: general, but the config path must be written by
  hand in `initializeCommand`, as the devcontainer tooling offers no
  variable for it. `devcontainer_id` takes `${devcontainerId}` instead.
- **Only `devcontainer_id`**: no path to write, but it depends on how
  the devcontainer tooling computes the id (a sha256 of the sorted id
  labels as JSON), which no spec documents. Kept beside the labels, not
  in place of them.
- **Documenting that a workspace may have one devcontainer while
  hostrunner serves it**: leaves the refusal in place. Rejected.
- **Following only the config of the first armed container**: in #199
  the first armed container is the other config's. Rejected.
- **Refusing every command until a selector is set**: breaks every
  existing single-config setup. Rejected for a warning.

## Consequences

- The selector decides which containers the mount check covers, so it
  is a daemon setting: it travels in the arm, a change makes the daemon
  step aside, and an allow covers it.
- `hostrunner restart` keeps the running daemon's selector unless its
  own flags give one, as `initializeCommand` flags are not known to it.
- A selector that cannot pick anything (two values for one label, a
  malformed label or id) is a settings error on `up` and `restart`.
- A newer devcontainer tooling that computes the id differently makes
  `devcontainer_id` match nothing; the daemon warns a grace after the
  arm when workspace containers exist but none passes the selector.
