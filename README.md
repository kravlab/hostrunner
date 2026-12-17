# hostrunner

Run host commands from inside a devcontainer: `hostrun git push` in the
container runs `git push` on the host, in the host directory that mirrors
the container's current directory, with the host's environment and
credentials. Stdin, stdout and stderr are streamed; the exit code is
propagated.

Only commands allowed by `.devcontainer/hostrunner-rules.yaml` run. The
host side (`hostrunner`) starts with the devcontainer and exits after the
container stops. Linux hosts; Docker and Podman.

> **Rules restrict argv only.** A host tool that reads configuration or
> hooks from the workspace — git (`.git/config`, `.git/hooks`), fakehost
> (`fakehost.json` predeploy scripts), … — can be steered by the container,
> which can write the workspace. A rule's mount requirements (`mounts:`, see
> [Rules](#rules)) promise only that the devcontainer's protection is in
> place. For git, as in [the example](examples/devcontainer/.devcontainer),
> that is `.git` a mount of its own and `.git/config` and `.git/hooks`
> read-only, checked before every request (see [Mount check](#mount-check)).
> A host command that replaces such a file removes the container's
> read-only mount of it: host git writes `.git/config.lock` and renames it
> over `.git/config`. From then on the container can write the file, and
> the check refuses the rule's commands.
>
> A requirement does not make the tool safe. It names paths from the
> workspace root, so a nested repository the container creates
> (`git init sub`, then `hostrun git …` from `sub/`) passes it while git
> reads that repository's config and hooks. For git, a rule can pin the
> common directory to the workspace's own `.git`, so that git takes its
> config, hooks and `info/` from there whatever a nested repository, a
> `.git` file or a `commondir` file says:
>
> ```yaml
> rules:
>   - command: git
>     args: any
>     inject:
>       env:
>         GIT_COMMON_DIR: "${host.workspace}/.git"
>     mounts:
>       .git: mounted
>       .git/config: read-only
>       .git/hooks: read-only
> ```
>
> The recipe protects only together with those mounts, checked before
> every request (see [Mount check](#mount-check)). `args: any` only keeps
> it short: restrict git's flags with `allow` lists, as the example does.
> hostrunner does not touch a tool's config or hooks either. Allowing
> such a tool against an agent you do not trust stays a conscious risk of
> code execution on the host.

## Install

The latest release, into `~/.local` (`hostrunner` and `hostrun` in
`~/.local/bin`, which must be in `PATH`):

```sh
curl -fsSL https://raw.githubusercontent.com/kravlab/hostrunner/main/scripts/install.sh | bash
curl -fsSL https://raw.githubusercontent.com/kravlab/hostrunner/main/scripts/install.sh | bash -s -- -v v0.5.0
curl -fsSL https://raw.githubusercontent.com/kravlab/hostrunner/main/scripts/install.sh | PREFIX=/usr/local bash
```

The script checks the archive against the release's `checksums.txt`
and installs the layout described below; it installs the version asked
for whatever is installed, an older one too.

By hand, with a build provenance check,
from a [release](https://github.com/kravlab/hostrunner/releases)
(`gh release download` or the Releases page):

```sh
v=0.1.0 arch=amd64                  # the release, without the v; amd64 or arm64
archive=hostrunner_${v}_linux_${arch}.tar.gz
gh release download "v$v" --repo kravlab/hostrunner -p "$archive" -p checksums.txt
sha256sum -c --ignore-missing checksums.txt
gh attestation verify "$archive" --repo kravlab/hostrunner  # optional: built by this repo's CI
root=~/.local/lib/hostrunner bin=~/.local/bin   # bin: any directory in PATH
mkdir -p "$root/v$v" "$bin"
tar -xzf "$archive" -C "$root/v$v" hostrunner hostrun
ln -sfn "v$v" "$root/current"
ln -sfn "$root/current/hostrunner" "$bin/hostrunner"
ln -sfn "$root/current/hostrun" "$bin/hostrun"
hostrunner version
```

Each version gets its own directory and the `current` link points to
the one in use: `hostrunner update` needs this layout to replace both
binaries at once. These steps are for a first install, or to reinstall
one `hostrunner update` refuses; later versions come with
`hostrunner update`, which v0.4.0 and older releases do not have.

From source:

```sh
git fetch --tags                    # the version comes from the tags
mise install                        # the pinned toolchain (see mise.toml)
mise run install                    # builds with CGO_ENABLED=0 into the layout under ~/.local
PREFIX=/usr/local mise run install
```

The build's version comes from the clone's git tags: without them it is
`v0.0.0-…`, which `hostrunner update` replaces with the latest release
even when the build is newer. Updated to v0.4.0 or an older release, a
source build loses `update` until a release that has it is installed.
`mise run install` installs the version it builds, an older one than
installed too.

`hostrunner` must be in the `PATH` of the process that starts your
devcontainer (VS Code, the devcontainer CLI). The `hostrun` client is
installed next to it; it must stay statically linked, which
`mise run install` guarantees.

### Update

```sh
hostrunner update --check   # hostrunner: v0.5.0 available (current v0.4.0)
hostrunner update           # hostrunner: updated v0.4.0 -> v0.5.0
```

`update` downloads the latest release for the host's architecture, checks
it against the release's `checksums.txt`, extracts it into a new version
directory, switches the `current` link to it with one rename and removes
the other version directories. Both binaries change together: on an
error or a crash the `current` link points to the old pair or the new
one, never a mix.
When a newer release exists, an install outside the layout above is
refused (`--check` too): reinstall it as described. It never downgrades,
refuses a build from source without a version (`dev`), runs only while
no other update or `mise run install` is running and gives up after 5
minutes. Build provenance is
not checked: use the manual steps above for `gh attestation verify`.

A running daemon keeps the old version until it exits after its
container stops; a container restart or rebuild before that reuses it
with the old `hostrun`, unless the next `hostrunner up` resolves other
settings or, when it ran with `--no-reread`, the rules changed (it
rereads them otherwise): then the new version takes over. The first
`hostrunner up` after it has exited runs the new version, and
`hostrunner restart` (see [Stop and restart](#stop-and-restart))
switches a running daemon at once. A `hostrunner up` already in progress
during the update may fail; run it again. A daemon of a hostrunner that
still took arms on the container's socket refuses the arm `up` now sends
on its approval socket, and `up` fails with `stop the process serving
<socket> and retry`: run `hostrunner restart` or `hostrunner stop` once.

With `process: per-request`, `update` keeps a version directory while a
unit installed in `$XDG_RUNTIME_DIR/systemd/user` still runs it: the
units keep running the version of the `up` that installed them until the
next `up` or `restart` (see [Process per
request](#process-per-request)), and a later `update` removes the
directory once no unit names it. When it cannot read those units, it
still switches, removes no old version directory and reports the error.

## Use in a devcontainer

Add to `.devcontainer/devcontainer.json`
(full example: [examples/devcontainer](examples/devcontainer/.devcontainer/devcontainer.json)):

```jsonc
"initializeCommand": [
  "hostrunner", "up",
  "--dir", "${localEnv:XDG_RUNTIME_DIR}/hostrunner/${devcontainerId}",
  "--workspace", "${localWorkspaceFolder}",
  "--container-workspace", "${containerWorkspaceFolder}"
],
"mounts": [
  "source=${localEnv:XDG_RUNTIME_DIR}/hostrunner/${devcontainerId},target=/run/hostrunner,type=bind,readonly",
  "source=${localWorkspaceFolder}/.devcontainer,target=${containerWorkspaceFolder}/.devcontainer,type=bind,readonly",
  "source=${localWorkspaceFolder}/.git,target=${containerWorkspaceFolder}/.git,type=bind",
  "source=${localWorkspaceFolder}/.git/config,target=${containerWorkspaceFolder}/.git/config,type=bind,readonly",
  "source=${localWorkspaceFolder}/.git/hooks,target=${containerWorkspaceFolder}/.git/hooks,type=bind,readonly"
],
"remoteEnv": { "PATH": "${containerEnv:PATH}:/run/hostrunner" }
```

The last three mounts are what the example's git rules require (their
`mounts:`, see [Rules](#rules)): `.git` mounted onto itself, so the
container cannot rename it away, with `.git/config` and `.git/hooks`
read-only inside it. Without them the daemon refuses git and still runs
the other commands. They need a workspace whose `.git` is a directory
holding `hooks/`, not a worktree's `.git` file. The example's `git push`
takes no `-u`/`--set-upstream` and runs with
`-c push.autoSetupRemote=false`, so the container cannot make host git
rewrite `.git/config` during a request.

Keep `initializeCommand` in the array form: it runs without a shell, so
workspace paths with spaces work. `XDG_RUNTIME_DIR` must be set for the
process that starts the devcontainer (it is in a normal desktop session).
If `hostrunner up` fails, `devcontainer up` fails with its message.
Adding `"--restart"` (with `"--kill"` or `"--wait"` for a daemon running
commands) replaces a running daemon at every container start instead of
arming it (see [Stop and restart](#stop-and-restart)). Adding
`"--no-reread"` keeps the daemon from rereading the rules file by itself
when it changes; a running daemon started without it, or with it when
`up` no longer gives it, is replaced. The timeouts and rereading can
also come from variables or a host settings file (see
[Settings](#settings)).

Add the rules as `.devcontainer/hostrunner-rules.yaml` (start from
[the example](examples/devcontainer/.devcontainer/hostrunner-rules.yaml)),
allow them on the host (see [Allow](#allow)), then, inside the container:

```sh
hostrun git push
hostrun git push --force   # hostrun: denied by rule "git push": flag --force is not allowed
hostrun --dry-run git push # hostrun: dry run: allowed by rule "git push"
```

Without a `rules_file` setting, `up` uses `.devcontainer/hostrunner-rules.yaml`
and, only while that file is absent, `.devcontainer/hostrun.yaml`, so a
workspace with the older name needs no change. With both files, `up`,
`restart` and `hostrunner test` warn on stderr that the older one is
ignored and go on with `hostrunner-rules.yaml`. A `rules_file` from a
flag, a variable or a settings file is used as given, with no fallback
and no warning.

To move an older workspace to the new name, rename the file, then run
`hostrunner restart`. A running daemon follows the path it started with,
so once that file is gone it denies every command until the restart
(with `reread` off it does not look at the file, and keeps serving the
rules it loaded until the restart); the new daemon has another
`rules_file`, so it replaces the old one and the old daemon's approvals
end with it, as with any change of `rules_file`.

A dry run (`--dry-run` as hostrun's first argument) asks the daemon
whether the command would run, without running it: the daemon checks the
rules, the working directory and the path checks, then looks the program
up as starting it would (127 when the host lacks it, 126 when it cannot
execute it) and answers. It exits 0
with the allowing rule, the rule's `dir` when it has one
(`allowed by rule "tix issues", runs in /`), the names of the secrets
it would inject (`, injects secrets: token`) and the mounts the rule
requires, those of the shorter rules it inherits included, sorted by path
(`, requires mounts: .git mounted, .git/config read-only`; one of a
shorter rule names it: `.git mounted (rule "git")`), or with the code and
message the run would get. It checks a secret's source without obtaining
the value: a `command` source's program is looked up but not run, an
`env` variable must be set, a `file` must open.
It does not read stdin, and the daemon log records it with
`dry_run=true`. After the program, `--dry-run` is the command's own
(`hostrun git push --dry-run` runs git's dry run). A daemon older than
dry runs refuses one with 125 rather than running the command.

An agent in the container needs to know how to use `hostrun`: the rules
file, the exit codes, dry runs and approvals. On the host, add the
instructions to the project's instructions file:

```sh
hostrunner instructions                      # print them
hostrunner instructions --append             # add them to ./AGENTS.md
hostrunner instructions --append CLAUDE.md   # or to another file
```

The text sits between `<!-- hostrunner instructions begin -->` and
`<!-- hostrunner instructions end -->` lines. A missing file is created
after a question; for a file that already holds the instructions,
`--append` asks whether to replace them (after an update of hostrunner,
say), append another copy or cancel. The questions need a terminal:
without one, `--append` still adds the text to a file that lacks it and
refuses otherwise. The file is written in place, so a symlink keeps
pointing to it.

### Mount check

A daemon that watches its container (`hostrunner up`, that is
`serve --watch`) checks the container's mounts, so that the container
cannot rewrite the configuration it is served by. Once the daemon attaches
to the armed container, again whenever a new container joins the armed
ones (a Compose recreate, say), and before every request, it checks that
the container cannot write `.devcontainer/`, the rules file or the
workspace settings file. These are host paths with symlinks followed, and
a deeper mount shadows a shallower one, so the read-only `.devcontainer`
mount in the example above passes.

The mounts come from `docker inspect` (`podman inspect`), which can be
stale: a mount can be unmounted, mounted over or remounted after the
container started. So for a running container the daemon also reads the
live mount table of its init process (`/proc/<pid>/mountinfo` on the
host): a host command that replaces a file under a read-only bind mount
of it (an editor's atomic save, host git renaming `config.lock` over
`.git/config`) removes that mount from the container, while the
inspection still lists it. A mount from the inspection counts only when
the live table has a mount at its destination, and its read-only flag is
that of the topmost live entry there. Host sources are still compared
from the inspection, so
a second read-write mount of a protected directory elsewhere is refused
too. A container that is stopped when the daemon attaches is judged by
the inspection alone.

A named volume is judged by what `docker volume inspect` (`podman volume
inspect`) reports of it: a `local` volume whose `device` option is an
absolute path (one created with `--opt type=none --opt o=bind --opt
device=<dir>` binds that host directory) is checked as a mount of that
directory, with the mount's own read-only flag. Any local volume whose
device is an absolute path is judged as a bind of that path, whatever its
`type` and `o` options say, a block device included, so no volume that
could show a protected path through its device goes unchecked. A volume
whose device is no host path (a tmpfs, an NFS export), or that names
none, holds only what the runtime keeps and is skipped. A volume the runtime cannot
inspect, or of another driver whose options name a device, fails the
check as unreadable mounts do.

- Until the first check has run, every request (a run, `--ask`, a dry
  run) is refused with 125 `the mount check has not run yet`; retry. Each
  `hostrunner up` (an arm, which the daemon takes on its approval socket
  only, so the container cannot send one) puts the check back to pending until the daemon
  attaches again, so when `up` reuses the running container `hostrun` gets
  125 (retry) for up to the grace period (about 15 s).
- If the container can write any of them, or its mounts cannot be read,
  every request is refused with 126. The message names the container path
  and the failing container (see [Diagnostics](#diagnostics)), never a
  host path. Waiting `--ask` requests are withdrawn. The
  daemon log and the approval session report the failure, the log with the
  host path.
- The check before a request makes the same refusal, but does not
  withdraw waiting `--ask` requests, and the approval session is told of
  a failure once, again only when the failure changes or after a check
  passed. A live mount table that cannot be read refuses every command. A
  table whose process is gone is read again after one more inspection, at
  once. An armed container that did not run at its last inspection cannot
  write and is skipped; it is inspected again at most once per
  `stopped_inspection_max_age` (by default the poll interval), and the
  daemon's own polls refresh what the check sees. Each armed container
  is checked against its own table.
- A run is checked when it arrives and again right before the process
  starts, after the other checks and the secrets. A dry run starts
  nothing and is checked like a run: when it arrives, before the rules'
  checks, so a failure refuses even a dry run the rules would refuse,
  and again after the rules' checks, right before it answers. An
  `--ask` is checked when it arrives, before it is queued, and once more
  after the human's answer, right before the approved run starts; a
  standing or session approval is granted only once that check has
  passed. A repeat under a standing or session approval is checked like
  any run.
- A rule may require mounts of the workspace (`mounts:`, see
  [Rules](#rules)), such as `.git` for git. The check before a request
  adds the requirements of every rule whose command starts that request's
  argv, allowing or refusing it (a longer rule inherits those of the
  shorter ones), in every armed container, at the same two points as the
  rest of it, not at attach. `mounted` holds when, for every mount of
  the container that reaches the path (the mount of the workspace root,
  of a parent of it or of a directory between the root and the path),
  the live mount table has a mount point at exactly the container path
  the path is reached at, read-only or not; a mount that a deeper mount
  of the same container covers there does not reach it, and a container
  with no mount that reaches the path passes. A container that mounts a
  parent of the workspace without a mount of `.git` onto itself
  therefore fails `.git: mounted`. `read-only` is judged as a protected
  path is: any writable mount reaching the path fails it, a writable
  mount of an ancestor of the workspace included, and a container that
  does not mount the workspace root can still fail it that way. A failed
  requirement refuses only the commands of the rule that declares it,
  those it starts, with 126 and no approval to get past it; the refusal
  names the container path and that rule, which is a shorter rule when a
  longer one selects the command (`git commit amend` is refused for a
  requirement of `git`). The approval session's notice and the daemon's
  log name that rule too.
- A request checked as the daemon stops is refused with 125 `the
  hostrunner daemon is stopping`, not as a failed check.
- The next check that passes serves requests again.

A devcontainer that cannot mount `.devcontainer/` read-only can have
the check turned off by a human on the host: `mount_check: false` in
the host settings file (its common part or the workspace's section),
`HOSTRUNNER_MOUNT_CHECK=false` or `--no-mount-check` for `up`,
`restart` and `serve` (see [Settings](#settings)). The refusals of a
failed check say so; it turns the requirements of rules off too. The
container cannot turn it off: the workspace
settings file refuses `mount_check`. Like the other daemon settings it
is part of what an allow covers and what an arm compares, so turning it
off needs a new `hostrunner allow` and applies on the next `up`. With
the check off, the daemon serves the container whatever it can write:
an agent in the container that rewrites the rules file or the
workspace settings file changes what the daemon allows, held back only
by the allow (a rewrite takes effect only once a human allows it) and
by what the human reads before allowing.

### Container selector

A daemon follows, and mount-checks, only the containers its container
selector picks. By default that is the containers of the workspace, the
ones labelled `devcontainer.local_folder=<workspace>`. A workspace with
two devcontainer configs has containers of both under that label, so
the daemon of one would follow the other's container too, and a
container of the other config that can write `.devcontainer/` would make
the mount check refuse every command. The selector settings (all
optional) tell the daemons apart; a container must meet every one that
is set:

- `id_label` is a list of `name=value` labels, as the devcontainer
  tooling's `--id-label` takes them (repeat the flag for each). A
  container must carry all of them, and they replace the default
  `devcontainer.local_folder` label, as `--id-label` replaces the
  default id labels in the devcontainer tooling. Two values for one
  name, or an entry with no `=`, an empty name or bytes that are not
  valid UTF-8, are an error.
  Each entry must be a YAML string, so one that YAML would read
  otherwise (it contains `: `, or starts with `@`, `[`, `{`, `*`, `&` or
  `!`) must be quoted; such an entry is refused.
- `config_file` adds the label `devcontainer.config_file=<path>`, the
  path of the config a container was made from. A relative path is read
  against the workspace from every source, the flag included. The label
  matches literally or through symbolic links (both paths resolve to the
  same file).
- `devcontainer_id` keeps only the container whose devcontainer id is
  that value. The daemon computes the id of a container from its id
  labels the way the devcontainer tooling does (the labels named in
  `id_label` when given, else the workspace folder and the config file
  labels). It is the `${devcontainerId}` of a config, 52 characters of
  `0-9a-v`; in YAML an id of digits alone must be quoted, or it is read
  as a number and refused.

`config_file` together with an `id_label` that names another config is
refused, naming the source of each. An empty `id_label: []` is the same
as none: the default label applies. Without any of the three, the daemon
picks by the default label alone.

The selector decides which containers the mount check covers, so its
settings are part of an allow and of an arm: a changed selector needs a
new `hostrunner allow` (which prints the selector settings it allows,
see [Allow](#allow)), and a running daemon started with another selector
steps aside for a new one on the next `up`, as for changed rules.

#### Diagnostics

The daemon warns of two situations in which its selector is probably not
what was meant. Each warning is raised once per arm (`hostrunner up`),
written to `daemon.log` and shown to the approval session as a notice,
also at its start for a warning that already holds; a session is shown
each warning once.

- Several configs: no selector setting is set and the armed containers
  belong to more than one devcontainer config (their
  `devcontainer.config_file` labels name more than one file, paths that
  are the same file counting as one; a container without the label counts
  as a config of its own):

  ```text
  the armed containers belong to more than one devcontainer config and no container selector is set: container c0ffee "app-1" (config file /home/u/app/.devcontainer/devcontainer.json), container c0ffed "app-2" (config file /home/u/app/.devcontainer/agent/devcontainer.json); --config-file or --devcontainer-id on hostrunner up selects one config
  ```

- Picks nothing: a selector setting is set, the grace period has passed
  since the arm and the selector picks none of the containers, while the
  workspace has containers (those labelled
  `devcontainer.local_folder=<workspace>`, which the warning lists with
  the ID, name, config file and computed devcontainer id of each, so the
  setting can be compared with them). The daemon keeps waiting for a
  container the selector picks:

  ```text
  the container selector picks none of the workspace's containers: container c0ffee "app-1" (config file /home/u/app/.devcontainer/devcontainer.json) with devcontainer id <52 characters>; the daemon keeps waiting for a container it picks
  ```

  A container with no name is listed without the quoted name, one with no
  `devcontainer.config_file` label as `(no config file label)`.

A refusal of a failed [mount check](#mount-check) names the failing
container, by its name in quotes, or by its ID when the runtime reports
no name, but never by its config file, a host path:

```text
the container "app-1" can write /workspace/.devcontainer, so it could change the daemon's configuration: every command is refused until it is mounted read-only; a human on the host can turn the mount check off: <how>
```

A refusal for a failure of a mount requirement of a rule names the
container the same way, before the container path and the rule, also
when a mount cannot be read or resolved. A failure that names no
container says "the container", never "another". When the request is
identified as coming from another armed container than the
failing one, the container is worded `another container ("app-2")`
instead of `the container "app-2"`, so a client knows the failure is not
its own container's. The daemon identifies the client from the
connection's peer credentials: the container whose init process shares
the client's mount namespace is the client's (the
`/proc/<pid>/ns/mnt` links are compared first and, when the daemon cannot
read them, as for a root-owned container process, the mount ID of the
root mount in `/proc/<pid>/mountinfo`). When it cannot tell, or no armed
container matches the containers as last inspected, the daemon
re-inspects those whose init process is gone, reading no mount table,
and compares again (a recorded pid reused by another live process counts
as alive); when none matches then, the request is not identified and
the refusal does not say "another". A dry run gets the same message as a
run.

While the several-configs warning holds, a refusal of a failed mount
check says so, before the way to turn the check off:

```text
…; another devcontainer config's container is armed: --config-file or --devcontainer-id on hostrunner up selects one config; a human on the host can turn the mount check off: <how>
```

The daemon log, the approval session's notice and the mount check's
failure told at its start name the container by ID, name and config file.

Example: one workspace with `.devcontainer/devcontainer.json` and
`.devcontainer/agent/devcontainer.json`. Each config's
`initializeCommand` names its own containers. The devcontainer tooling
has no variable for the path of the config file, so `--config-file`
writes it out, relative to the workspace. In
`.devcontainer/devcontainer.json`:

```jsonc
"initializeCommand": [
  "hostrunner", "up",
  "--dir", "${localEnv:XDG_RUNTIME_DIR}/hostrunner/${devcontainerId}",
  "--workspace", "${localWorkspaceFolder}",
  "--container-workspace", "${containerWorkspaceFolder}",
  "--config-file", ".devcontainer/devcontainer.json"
]
```

In `.devcontainer/agent/devcontainer.json`, by the path of its config:

```jsonc
"initializeCommand": [
  "hostrunner", "up",
  "--dir", "${localEnv:XDG_RUNTIME_DIR}/hostrunner/${devcontainerId}",
  "--workspace", "${localWorkspaceFolder}",
  "--container-workspace", "${containerWorkspaceFolder}",
  "--config-file", ".devcontainer/agent/devcontainer.json"
]
```

or by the devcontainer id, with no path to write:

```jsonc
"initializeCommand": [
  "hostrunner", "up",
  "--dir", "${localEnv:XDG_RUNTIME_DIR}/hostrunner/${devcontainerId}",
  "--workspace", "${localWorkspaceFolder}",
  "--container-workspace", "${containerWorkspaceFolder}",
  "--devcontainer-id", "${devcontainerId}"
]
```

or by labels of your own, which the config puts on its container with
`runArgs`:

```jsonc
"runArgs": ["--label", "example.app=agent"],
"initializeCommand": [
  "hostrunner", "up",
  "--dir", "${localEnv:XDG_RUNTIME_DIR}/hostrunner/${devcontainerId}",
  "--workspace", "${localWorkspaceFolder}",
  "--container-workspace", "${containerWorkspaceFolder}",
  "--id-label", "example.app=agent"
]
```

The everyday config needs no `hostrunner up` at all: only the agent's
config arms a daemon, and its selector keeps that daemon to the agent's
container, so the everyday container, even one that can write
`.devcontainer/` and that starts after the daemon's arm, is neither
followed nor mount-checked. Without the selector the daemon follows it
too, and every command is refused with
`another container ("<name>")` naming it (see Diagnostics above). To
change the selector of a running daemon without rebuilding the
container, restart it from a host terminal with the new value:

```sh
hostrunner restart --config-file .devcontainer/agent/devcontainer.json
hostrunner restart --devcontainer-id <52 characters>
```

`restart` keeps the selector the running daemon has unless one of its
flags `--id-label`, `--config-file` or `--devcontainer-id` replaces it
(see [Stop and restart](#stop-and-restart)). A selector the daemon has
not got stays unset on restart, whatever a settings file or a variable
says: give it as a flag, or set it for the next `up`. Either way the
new selector needs a `hostrunner allow`, as on `up`.

### Allow

`hostrunner up` starts a daemon only for rules and settings a human on
the host has allowed: otherwise anything that can write the rules file
or the workspace settings file (an agent in the container, or a command
it runs on the host through `hostrun`, such as `git checkout`) could
grant itself commands on the host. After every change of its rules or
settings, once `hostrunner up` (or a running daemon) has asked for it,
allow the workspace on the host, in the workspace or naming it. An allow
belongs to one devcontainer config of the workspace, by the runtime
directory `up` gives its daemon, and `allow` answers those of all of
them at once:

```sh
hostrunner allow                 # the current directory
hostrunner allow ~/src/app       # or the workspace given
hostrunner deny ~/src/app        # withdraw its allows
```

Without an allow of the current rules and settings, `up` keeps a
running daemon that serves allowed ones: it arms that daemon, which
goes on serving them, so a container restart or rebuild does not drop
the allowed rules, and says on stderr that the rules file, with its
digest, and the settings are not allowed, that a human on the host runs
`hostrunner allow` to allow them, and that the daemon keeps serving the
allowed rules. The daemon logs that arm (`hostrunner up reported a change
not allowed`, with the digest and whether the settings differ) and tells
the approval session serving it, in the words of the `hostrun` warning
below, once: not again for the same change, whether the daemon found it
in the rules file first or `up` reported it first, and a session that
starts serving later is told of it as it starts, unless it is allowed by
then. Without such a daemon (none runs, or it serves rules or
settings not allowed either, or is of a hostrunner older than this
check) `up` fails, naming the rules file, its digest and `hostrunner
allow`, so `devcontainer up` fails and the container does not start; it
starts nothing and leaves a running daemon as it is. It also records
what it asked for (the rules file, its digest and the daemon settings,
from every flag devcontainer.json gave it but `--process`, which an
allow leaves out) as the request of its runtime directory, replacing
only that directory's earlier request, in
`$XDG_DATA_HOME/hostrunner/allow` (`~/.local/share/hostrunner/allow`
when it is unset). `allow` allows exactly the pending requests of the
workspace, all at once, after checking that the rules file of each
still has the digest `up` saw (if one changed since, `allow` fails
naming that request's runtime directory, rules file and digests, and
allows none: run `up` again), and prints for each the runtime
directory, the rules file, the digest and the settings it allowed, each
setting that differs from its default with the default
(`mount_check: false (default true)`), since the flags came from
devcontainer.json rather than from the human (a rules file is compared
with its symbolic links followed, as the allow keeps it; if the defaults
cannot be worked out, no setting is marked and a last line, `defaults not
shown`, says why); the next `up` passes. `allow` allows only such a
request, or one a daemon recorded (see below): without one it allows
nothing and fails, telling to start the container first, since
`hostrunner up` asks for the allow. A missing rules file is allowed
too, as the daemon would serve it, denying every command. It takes no
settings flags and asks nothing. Each devcontainer config of a workspace
keeps an allow of its own, so configs whose `initializeCommand`s give
`up` different settings flags do not replace each other's allow. Only
the latest allow of a runtime directory is kept: going back to content
allowed before there needs a new allow. Settings that only
tune `up`, `stop`, `restart` or `approve` (`ready_timeout`,
`runtime_root`, `stop_timeout`, `approve_tail_lines`) are not part of an
allow. `deny` removes the allows of every runtime directory of the
workspace, printing each (`hostrunner: denied <workspace> for <runtime
directory>`), and leaves the pending requests; without an allow it says
so and succeeds. An allow file that cannot be read or is not valid
allows nothing: `deny` removes it too and succeeds, with a warning on
stderr (`hostrunner: warning: removed the allow file <path>, which
cannot be read: <why>`). The allow of a devcontainer config that is
gone stays until a `deny`.

A daemon that rereads its rules file by itself serves an edit only once
it is allowed for its runtime directory, and records the request there
with its own rules file and settings, so `hostrunner allow` allows exactly that request and takes
effect within about 2 s, without a restart (see [Rules](#rules)). With `--no-reread` an allowed
edit takes effect at the next `up`. Adding a rule (`a`) after a hand
edit not allowed adds none, and the old rules stay.

An approval session from a hostrunner older than the notice of a change
not allowed shows no notice of rules changed but not allowed, whether the
daemon found a hand edit or `up` armed it with one; the `hostrun` warning
above and `daemon.log` still report it.

A rule added from the approval session to rules that are allowed is
allowed with the content the session wrote: the daemon records the allow
as `hostrunner allow` would, for every runtime directory of the workspace
whose allow covered the same rules file with the content before the
write, its own included, each with its own settings, and removes the
pending requests these allows answer. It serves the rule at once, with
or without `reread`, so the next `up` of each of these devcontainer
configs finds it allowed. A runtime directory whose allow did not cover
that content (an earlier edit, another rules file) keeps its allow. An
allow file of another runtime directory that cannot be read or is not
valid is left as it is and logged (`damaged allow file skipped`); that
of the daemon's own runtime directory records no allow.
Added to rules not allowed (after `hostrunner deny`, say), it is not:
the daemon keeps the rules it serves, the change waits for
`hostrunner allow` as above, the session says the daemon kept its old
rules and the request runs once. The same happens if the allow cannot
be recorded (`allow not recorded` in `daemon.log`); a pending request
answered that cannot be removed is only logged
(`allow request not removed`).

While rules or settings wait for an allow (the daemon found the rules
file changed to content not allowed, or `up` armed it as above), every
`hostrun` call, a run, `--ask`, a dry run or a refusal, prints one line
on stderr, `hostrun: warning: <text>`, saying that a human on the host
runs `hostrunner allow`. The command's output and exit code do not
change. The line goes once the change is allowed or undone (the file
goes back to the rules served, or a later `up` arms none); undoing a
settings change alone is seen only at the next `up`.

The first `up` after upgrading to a hostrunner with allows fails the
same way until the workspace is allowed. So does the first `up` after an
upgrade that adds a daemon setting, such as `mount_check`: the allow
covers the resolved daemon settings, so it needs a new `hostrunner
allow`; `process` is the exception, outside the allow, so changing it
needs none. After updating to a build that compares `process`, a daemon
started by an older build steps aside once on the next `up` (its
settings lack `process`), and `up` starts its replacement, in the shared
process unless `process` is `own`; no new allow is needed. `up
--restart` and `hostrunner restart` check the allow before they stop the
running daemon: content not allowed fails them, records the request as
`up` does, for the runtime directory of the daemon they replace, and
leaves the daemon running.

### Settings

Besides its rules, a daemon has settings:

| Key | Variable | Flag | Default | What it sets |
|---|---|---|---|---|
| `rules_file` | `HOSTRUNNER_RULES_FILE` | `--rules-file`, `--config` | `.devcontainer/hostrunner-rules.yaml` in the workspace, else `hostrun.yaml` there | its rules file |
| `startup_timeout` | `HOSTRUNNER_STARTUP_TIMEOUT` | `--startup-timeout` | `30m` | how long it waits for its container to start; with `process: per-request`, accepted and without effect |
| `grace` | `HOSTRUNNER_GRACE` | `--grace` | `15s` | how long its container may be gone before it exits; with `process: per-request`, accepted and without effect |
| `reread` | `HOSTRUNNER_REREAD` | `--reread`, `--no-reread` | `true` | whether it rereads the rules file by itself once it changes |
| `poll_interval` | `HOSTRUNNER_POLL_INTERVAL` | `--poll-interval` | `2s` | how often it asks the container runtimes about its container and looks at the rules file; with `process: per-request`, how often the hub of the approval session looks at the rules file |
| `stopped_inspection_max_age` | `HOSTRUNNER_STOPPED_INSPECTION_MAX_AGE` | `--stopped-inspection-max-age` | `0` | with the mount check, how old an inspection that found its container stopped may be before the check of a request inspects it again; `0` (also unset) means `poll_interval`; with `process: per-request`, accepted and without effect |
| `ask_timeout` | `HOSTRUNNER_ASK_TIMEOUT` | `--ask-timeout` | `10m` | how long an `--ask` request waits for an answer when hostrun sets no limit |
| `request_timeout` | `HOSTRUNNER_REQUEST_TIMEOUT` | `--request-timeout` | `10s` | how long a new connection may take to send its request |
| `mount_check` | `HOSTRUNNER_MOUNT_CHECK` | `--mount-check`, `--no-mount-check` | `true` | whether it checks that its container cannot write its configuration (see [Mount check](#mount-check)); not in the workspace settings file |
| `id_label` | `HOSTRUNNER_ID_LABEL` | `--id-label <name=value>`, repeatable (also `restart`) | none | a label its containers must carry, as the devcontainer tooling's `--id-label`; replaces the default `devcontainer.local_folder` label (see [Container selector](#container-selector)); a list: a YAML sequence of strings in a settings file, a YAML flow sequence in the variable (`[example.app=agent, "a=b,c"]`) |
| `config_file` | `HOSTRUNNER_CONFIG_FILE` | `--config-file` (also `restart`) | none | the devcontainer config whose containers it follows: the label `devcontainer.config_file=<path>` its containers must carry; a relative path is read against the workspace (see [Container selector](#container-selector)) |
| `devcontainer_id` | `HOSTRUNNER_DEVCONTAINER_ID` | `--devcontainer-id` (also `restart`) | none | the devcontainer id (`${devcontainerId}`) its containers must have (see [Container selector](#container-selector)) |
| `ready_timeout` | `HOSTRUNNER_READY_TIMEOUT` | `--ready-timeout` (`up` only) | `10s` | how long `up` waits for the daemon it starts to listen; with `process: shared`, for the whole add to the shared process; a shared process `up` starts waits for its first daemon for what remains of it; with `process: per-request`, for the activation socket to listen, its `systemctl` calls included |
| `process` | `HOSTRUNNER_PROCESS` | `--process` | `shared` | whether `up` adds the daemon to the shared process of its build (`shared`, see [Shared process](#shared-process)), starts it in a process of its own (`own`), or starts no daemon and has the user systemd start a process for each request (`per-request`, see [Process per request](#process-per-request)); in the arm, outside the allow |

`hostrunner stop`, `restart` and `approve` have settings of their own:

| Key | Variable | Flag | Default | What it sets | Read by |
|---|---|---|---|---|---|
| `runtime_root` | `HOSTRUNNER_RUNTIME_ROOT` | `--runtime-root` | `$XDG_RUNTIME_DIR/hostrunner` | where they look for daemons without `--dir` | `stop`, `restart`, `approve` |
| `stop_timeout` | `HOSTRUNNER_STOP_TIMEOUT` | `--stop-timeout` | `10s` | how long they wait for a stopped daemon to close its sockets | `stop`, `restart`, `up` |
| `approve_tail_lines` | `HOSTRUNNER_APPROVE_TAIL_LINES` | `--approve-tail-lines` | `3` | how many of an approved run's last lines of output show under its summary; `0` shows the summary alone | `approve` |

They do not know a workspace before they choose a daemon, so they read
only the flag, the variable and the common part of the host settings
file (`--settings` names it), then the default; in the workspace
settings file or a workspace section these keys are an error. A
`runtime_root` from the file or the variable must be absolute after `~`
expansion; a relative `--runtime-root` is read against the current
directory. Without `XDG_RUNTIME_DIR` and a runtime root from any source,
these commands need `--dir`.

`serve` neither reads nor checks these settings, and `up` only
`stop_timeout`, which it reads as `stop` does, from the same sources:
`up --restart` waits that long for the daemon it stops to close its
sockets. `up` puts the runtime directory where its `--dir` says, so set
`runtime_root` to the directory that holds the `--dir` of your
`devcontainer.json`.

Each daemon setting comes from the first that gives it:

1. the flag;
2. the variable (an empty one is unset);
3. the workspace settings file;
4. the workspace's section of the host settings file;
5. the common part of the host settings file;
6. the default.

The host settings file is `$XDG_CONFIG_HOME/hostrunner/settings.yaml`
(`~/.config/hostrunner/settings.yaml` when `XDG_CONFIG_HOME` is empty),
or the file `--settings` or else `HOSTRUNNER_SETTINGS` names (either
relative to the current directory); the default file may be missing, a named one may not. It holds the keys at
the top level, its common part, and under `workspaces` a section per
workspace host path with keys for that workspace alone:

```yaml
startup_timeout: 1h
grace: 1m30s
reread: false
poll_interval: 5s
ask_timeout: 30m
request_timeout: 30s
ready_timeout: 1m
runtime_root: ~/.local/run/hostrunner
stop_timeout: 1m
approve_tail_lines: 5
workspaces:
  ~/src/app:
    grace: 5m
  /home/u/other:
    reread: true
    mount_check: false
```

A section applies to the workspace whose `--workspace` path is its path
after `~` expansion and symlink resolution, and to no other (not to a
directory inside it). Its path must be absolute after `~` expansion; one
that does not exist matches nothing; two paths of the same workspace are
an error.

The workspace settings file is `.devcontainer/hostrunner.yaml` in the
workspace, or the file `--workspace-settings` (relative to the current
directory) or else `HOSTRUNNER_WORKSPACE_SETTINGS` (relative to the
workspace) names; the default file may be missing, a named one may not.
It holds the keys at the top level, with no `workspaces`, none of the
keys of `stop`, `restart` and `approve`, and no `mount_check`, which the
container could otherwise turn off by writing the file (`settings file
<path>: mount_check: only allowed in the host settings file`), and wins
over the host settings file.

A relative `rules_file` from a settings file or a variable is read
against the workspace (after `~` expansion), so one `rules_file` in the
common part fits every workspace; a relative flag value is read against
the current directory. A leading `~` is `$HOME`, and an error when
`HOME` is not set. `--config` is a synonym of `--rules-file`; giving
both is an error.

A duration is written with a unit (`90s`, `1m30s`, `2h`) and must be
above zero; a bool is `true` or `false` (`1`, `0` and the like in a
variable); an integer is written in decimal (`3`), unquoted in a
settings file, and must not be negative: a fraction (`2.5`) or a quoted
number (`"3"`) is refused. A list (`id_label`) is a YAML sequence of
strings in a settings file and a YAML flow sequence in a variable
(`HOSTRUNNER_ID_LABEL='[example.app=agent, "a=b,c"]'`: quote an entry
that holds a comma, or that YAML would not read as a string); an empty
variable is unset, and a value that is not a sequence of strings, a
comment alone included, is refused. A flag is repeated for each entry. An
unknown key or an invalid value fails
`hostrunner up`, and with it `devcontainer up`, naming the source and the key
(`settings file /home/u/.config/hostrunner/settings.yaml: grase: unknown
key`, `settings file /home/u/.config/hostrunner/settings.yaml:
workspaces./home/u/other: grase: unknown key`, `HOSTRUNNER_GRACE:
invalid duration "abc"`). `up` resolves the settings and starts the
daemon with every one as a flag but `ready_timeout`, its own, so its
command line shows them (`process` included: a daemon of the other kind
of process steps aside, and `up` starts the new one in that kind);
`hostrunner serve` started by hand resolves them the same way, without
reading or checking `ready_timeout`. A settings edit applies on the next
container start (reopen, container restart or rebuild): `up` tells the
running daemon the settings it resolved, and a daemon running with
others steps aside for a new one, as for changed rules; it compares only
the settings the arm carries.
`hostrunner restart` applies a settings edit at once: it resolves the
new daemon's settings the same way, for the workspace of the daemon it
replaces (see [Stop and restart](#stop-and-restart)), except for the
container selector keys (`id_label`, `config_file`, `devcontainer_id`):
it keeps the running daemon's and takes no value of them from a settings
file or a variable, so give them as restart's flags, or the next `up`
applies them. `--reread` and
`--no-reread` exclude each other, as do `--mount-check` and
`--no-mount-check`.

### Approvals on the host

A command the rules refuse can be approved by a human on the host, one
request at a time. In a host terminal (not one inside the container),
start an approval session:

```sh
hostrunner approve                                                  # choose from the list
hostrunner approve --dir "$XDG_RUNTIME_DIR/hostrunner/<devcontainerId>"   # that devcontainer's daemon
```

Without `--dir` it lists the daemons under the runtime root
(`$XDG_RUNTIME_DIR/hostrunner` unless `runtime_root` says, see
[Settings](#settings)), looking again every 2 seconds and waiting while
there is none: the one whose host workspace holds the current directory
is marked `*` and is chosen with Enter, one another session serves is
marked, and one of another approval protocol version cannot be chosen
(restart its container). Choosing a served daemon asks
`Take over? [y/N]`: the other session says it was taken over and ends,
and the requests waiting pass to this one with the rest of their limit;
the approved runs going are announced to it, as to any session that
starts serving a daemon, marked `started before this session`.
`--dir` serves the daemon of that runtime directory, the `--dir` its
`initializeCommand` gives `hostrunner up`; a directory without an
approval socket has no approvals; a session given `--dir` serves that
daemon alone, asking first whether to take it over from another session
serving it. When its daemon ends, or its connection to it fails, the
session waits for the next one in the same runtime directory. At the
idle `>` prompt, `daemons` leaves the daemon for the list (without
`--dir`) and `quit` ends the session. `runs` lists the session's last 20
approved runs, and `out [n]` prints the last 64 KiB of the output of run
n (by default the last one), kept in the session's memory only.

The session prints its version as it starts and the daemon's on each
serving line, followed by a warning ending `run hostrunner restart to
update` when they differ. Each approved run gets a number on its
answer's line (`approved once · run 1`); when it ends, a summary line
(`── run 1 · <cmd> · exit 0 · 2.4s · 3 lines ──`) follows, with the
last `approve_tail_lines` lines of its output under it (`│` stdout,
`!` stderr). A run that a standing or session approval lets through
without asking prints a start line first (`run 2 · <cmd> · by
standing approval`).

It serves the daemon chosen: it prints each approval request as
it arrives, with the container directory, the argv (`cmd` line) and why
the rules refused it, rings the terminal bell, and takes the answer, a
letter and Enter: `r` refuses it (then an optional note for the agent,
at most 4096 bytes), `o` approves this request only, `s` grants a
session approval (until it ends), `d` a standing approval (until hostrunner
stops for this devcontainer), `a` adds a rule (all below), `c` shows every argument
whole (see below), `h` prints what each answer offered does, then asks
again. Input typed before the prompt is discarded. Each argument is
quoted so that bash reads it back unchanged, and none can steer the
terminal or hide where it ends:

- one made only of ASCII letters, digits and `_@%+=:,./-` is shown bare
  (`feat/x`);
- an empty one as `''`;
- one holding any other printable character, `'` and combining marks
  excepted, in single quotes (`'fix: a b'`);
- one holding `'`, a control character, a combining mark, a character
  that is not printable or invalid UTF-8 in ANSI-C quotes
  (`$'\x1b[2J'`): `'` and `\` as `\'` and `\\`, newline and tab as `\n`
  and `\t`, any other ASCII control character, DEL and a byte of
  invalid UTF-8 as `\xHH`, a combining mark and any other character
  that is not printable as `\uHHHH`, or `\UHHHHHHHH` above U+FFFF.
  Invalid UTF-8 never reaches the session: hostrun refuses an argument
  or current directory holding it with 125.

The directory, reasons and guards are shown as they are, Go-quoted when
they hold a character that is not printable; a note for the agent with
control characters reaches it quoted too. An argument holding non-ASCII
gets a line of its own, `⚠ non-ASCII: argument N <as shown> is <ASCII
form>`, the ASCII form in ANSI-C quotes with every character outside
ASCII escaped (`'-а'` is `$'-\u0430'`), so a look-alike letter in a
flag stands out. An argument over 200 characters is cut, its first 200
shown as above and followed by `…(+N bytes)`, and an argv over 20
arguments too (`…(+N args)`), with `cmd truncated: c shows all`; the
ASCII form is cut alike. `c` prints every argument whole, one numbered
per line, one holding non-ASCII followed by `   ⚠ non-ASCII: <ASCII
form>`, whole too, and asks again. `standing` shows an argv cut and
marked as a request's block does.
Requests are shown one at a time, first in, first out; a new one rings
the bell without interrupting the prompt and is counted in the next
block (`(1 more waiting)`). A shown request whose agent goes away or
whose time runs out is announced (`request 7 withdrawn`, `request 7
expired`) and the next is shown; a queued one drops out silently.
Leaving the session (Ctrl+C, end of input) refuses the requests still
waiting and says how many.

A standing approval (`d`, "standing (until hostrunner stops for this
devcontainer)") lets the same argv, byte for byte, from the same
container directory through from then on, with or without `--ask`,
printing nothing of hostrun's own; it runs as the approved request did.
A guarded request gets one after one `yes`, when it is granted. Standing
approvals work without a session. With `process: shared` or `own` they
live in the daemon's memory: they survive a container restart or rebuild
that keeps the daemon, and end with it. With `process: per-request` they
live in a standing file beside the runtime directory: `hostrunner stop`
removes it, and `up` removes one a stop left behind. A session approval (`s`,
"session (until the approval session ends)") is the same, but ends when
the session that granted it stops serving the daemon: it quits, goes to
`daemons`, is interrupted, its input ends or its connection fails, it is
dropped or it is taken over. While no request is shown, the session's
`>` prompt takes `standing`, which lists both kinds (number, argv,
directory, `guarded`, `session`), and `revoke <n>`, which ends one; a
command it let through keeps running. A dry run of a
command one lets through reports `hostrun: dry run: allowed by a
standing approval` (`a session approval`).

Adding a rule (`a`, not offered for a guarded refusal) proposes the
narrowest edit of the rules file the daemon loaded, as a diff: a new rule
for a command no rule matches (the program and the next token unless it
is a flag, allowing exactly the flags, values and arguments given), or
the matching rule's allow lists widened by what they refused. `w` writes
it, `e` opens it in `$VISUAL` or `$EDITOR` first, `c` goes back to the
answer. Only the rule's lines change; the file is written at once, and
only when it parses and allows the request, so an edit that does not is
offered for editing again. The daemon then rereads the file and the
request runs under the new rule; later runs need no approval, and the
next container start keeps the daemon, as the rule is allowed with the
content written (see [Allow](#allow)) when the rules were allowed before.
If the reread fails, or the rules were not allowed, the old rules stay
and the request runs once. It also runs once, and the session
and the agent are told so, when a rule edited by hand still fails a
later check (a fixed directory missing). For a rules file edited by hand
since the daemon loaded it, the daemon rereads it first, and the diff is
against the rules it then serves; a daemon run with `--no-reread` asks
first whether it rereads it, making that edit live now
(`[r]eread [c]ancel`): with `r` as before, with `c` the edit waits for
the next container start and no rule is added. A rule is written only
when the file has not changed since the proposal. A rule sharing YAML
anchors or aliases is not widened. A missing rules file is created, but
not its directory.

In the container, ask with `--ask` as hostrun's first argument:

```sh
hostrun --ask git rebase -i main
# hostrun: waiting for approval on the host: no rule allows "git rebase"
# hostrun: approved on the host: this request only
```

- A command that would run without `--ask` runs at once, without asking.
- While a session serves the daemon, a run or dry run that the rules or
  a path check refuse ends with a hint when `--ask` would ask a human
  about it, marked guarded when any of its reasons is:
  `hostrun: denied by rule "git push": flag --force is not allowed (ask
  for an approval: hostrun --ask …; guarded: needs a second
  confirmation)`. No hint comes when `--ask` would be refused anyway:
  the working directory, the rule's `dir`, a secret's source or the
  program.
- `--dry-run` and `--ask` cannot be combined: either followed by the
  other fails with 125.
- Approvals are on only while a session serves the daemon: without one,
  `--ask` is refused at once with 126 and `not approved: no approval
  session serves this devcontainer`. After a daemon is replaced (a
  restart, `up --restart`), `--ask` gets that 126 until the session
  waiting for the next daemon finds it, within about 2 s.
- A refusal exits 126 with `refused on the host` and the human's note
  (`hostrun: refused on the host: use git rebase main`).
- A request waits as long as the daemon's `ask_timeout` (10 minutes
  unless set, see [Settings](#settings)), or as long as
  `--ask=<duration>` says (a Go duration: `--ask=3m`, `--ask=90s`);
  then it is refused with 126 `not approved: nobody answered on the
  host`. A limit that is not a positive duration fails with 125 before
  connecting; the daemon refuses one over 1 hour with 125 (`ask_timeout`
  may be longer). Set it within your tool's timeout. With `process:
  per-request`, a limit that runs out before the approval session has
  shown the request ends the same way, after `waiting for approval on the
  host`.
- Ctrl+C, or anything else that drops the connection, withdraws the
  request. A session that leaves refuses every request still waiting
  (126 `refused on the host`); a daemon that stops or steps aside
  answers every waiting request with 126 `not approved: the hostrunner
  daemon is stopping`.
- A command the daemon would refuse anyway (the working directory, the
  program) is refused at once, before anyone is asked. So is one too
  large to show (`not approved: the request is too large to show`).
- An approved command runs as the rule that refused it runs the commands
  it allows: in its `dir`, with its injection and its secrets masked; one
  no rule matches runs in the mirrored directory with nothing injected.
  Arguments that pass their path check are handed over as for an allowed
  command; one approved after failing it is passed as given.
- Some refusals are guarded: by a deny list, by a path check, an argv the
  rules cannot read (an ambiguous flag), or a rule that injects secrets.
  The request shows each as `⚠ guarded: …`, the agent's wait line says
  `(guarded)`, and `o` approves it only after the warning is read and
  `yes` typed; anything else returns to the answer prompt.

The session reaches the daemon over its approval socket,
`<runtime directory>.approval.sock`, beside the runtime directory: the
container mounts the runtime directory alone, so it cannot answer its own
requests, and only the daemon's user may connect; `hostrunner serve`
refuses to start when the approval socket would lie inside the
workspace, and a session that stops reading (suspended) is dropped
rather than holding up its daemon. A daemon older than
`--ask` refuses it with 125 rather than running the command. The daemon
log, `daemon.log` in the runtime directory, records the requests and
answers, standing and session approvals granted, revoked and ended, and
marks with `approved=standing` (`approved=session`) the run the answer
`d` (`s`) started (with its `approval_id`) and the later runs such an
approval lets through (without one); the container can read it.

### Stop and restart

A daemon ends by itself about 15 s after its armed container stops. To
run a new version after `hostrunner update`, pick up a hand-edited rules
file at once under `--no-reread`, apply a settings edit before the next
container start or drop standing approvals, stop or
restart it from a host terminal:

```sh
hostrunner stop                                                   # the daemon serving the current directory
hostrunner restart --dir "$XDG_RUNTIME_DIR/hostrunner/<devcontainerId>"
hostrunner stop --all --kill                                      # every daemon, killing what they run
hostrunner restart --choose                                       # choose from the list
```

Without a flag it takes the one daemon under the runtime root
(`$XDG_RUNTIME_DIR/hostrunner` unless `runtime_root` says, see
[Settings](#settings)) whose host workspace holds the current directory;
none, or several, is an error listing them. `--dir` takes that runtime
directory's daemon, `--all` every daemon (one failing does not keep the
others from stopping), `--choose` the list `hostrunner approve` shows. A
daemon running commands lists them and asks: `k` kills them, `w` waits
for them to finish (the daemon closes its sockets meanwhile, so new
requests fail and waiting approval requests end with 126
`the hostrunner daemon is stopping`; Ctrl+C asks again), `q` leaves it
running. `--kill` or `--wait` answers up front; without a terminal on
stdin, one of them is needed, or the daemon is left alone. A stopped
daemon has `stop_timeout` (10 seconds unless set) to close its sockets.
Standing and session approvals end with the daemon; the count lost is
printed.

`restart` resolves the new daemon's settings as `up` does, for the
workspace the daemon serves: from the settings files as they are now,
the variables of the terminal it runs in and its own flags
(`--workspace-settings`, and `--rules-file` or `--config`, both read
against the current directory and refused with `--all`, as they name one
workspace's files, `--mount-check` or `--no-mount-check`, and
`--process`, and the container selector flags below; the other daemon
settings have no flag here). It
checks them and reads and checks the rules file before stopping anything
(an invalid setting or invalid rules leave the daemon running, the error
naming the source, and so do rules or settings not allowed, see
[Allow](#allow)), then starts a new daemon, the installed
`hostrunner`, for the same workspace, with those settings, and waits
`ready_timeout` for it to listen. It names what they change of the old
daemon's rules file, rereading and process (`hostrunner: restarted <dir>;
rules_file <old> → <new>, reread true → false, process own → shared`; a
daemon of an older hostrunner does not say whether it rereads or in which
process it runs). A daemon still waiting for
its container (right after `up`, during a rebuild) is replaced by one
that waits the same way. A daemon that saw its container stop, and is
about to exit, is only stopped (`hostrunner: stopped <dir>; its
container is not running`), its settings and rules unchecked: the next
`hostrunner up` starts a new one. Stop, restart and `up` take the
runtime directory's lock, so they run one after the other.

The new daemon keeps the container selector (`id_label`, `config_file`,
`devcontainer_id`, see [Container selector](#container-selector)) the
running daemon reports, unless restart's own `--id-label` (repeatable),
`--config-file` or `--devcontainer-id` is given; each flag replaces only
the key it names (`--config-file` leaves the daemon's `id_label` and
`devcontainer_id` as they are). A key the running daemon does not
report, because it is unset or the daemon is of an older hostrunner that
reports no settings, stays unset: on restart the settings files and the
`HOSTRUNNER_*` variables do not set the selector, only restart's flags
do; restart warns of each such value it ignores. An invalid selector
value in a settings file or a variable still fails the restart, as every
source is read as for `up`, though restart does not use it. The three flags are allowed with `--all`: each replaces
its key for every daemon restarted, and a relative `--config-file` is
read against each daemon's workspace. The allow check sees the resulting
selector, so a changed selector needs a `hostrunner allow`, as on `up`.
A selector that can pick nothing leaves the daemon running, the error
naming its source (`--config-file and the running daemon: id_label:
config file … and id label … name different devcontainer configs; the
daemon keeps running`).

`hostrunner up --restart [--kill | --wait]` replaces a running daemon at
a container start: in `initializeCommand` (no terminal), a daemon
running commands makes it fail, and with it `devcontainer up`, unless
`--kill` or `--wait` is given.

With `process: per-request` (see [Process per
request](#process-per-request)) there is no daemon: the activation socket
stays until it is stopped or the login session ends, whether or not its
container runs. `stop`, `restart`, `up --restart`, `--dir`, `--all` and
`--choose` find it as they find a daemon. Requests running are listed
(`<dir> runs N requests`) and asked about as a daemon's commands are:
`w` lets them finish, `k` kills them. A stop stops the socket, so a new
`hostrun` fails with 125 as with no daemon; it removes the units and the
files beside the runtime directory, standing approvals included, and
stops the hub of an approval session serving it, first printing how
many standing and session approvals end. `restart` creates the
activation socket again with the settings of its workspace as they are
now; `up --restart` stops it as a stop does and runs `up` in its place.

A daemon of an older hostrunner, which cannot be asked to stop, is
stopped by SIGTERM, which kills what it runs (`k` or `--kill`; `--wait`
is refused), once the process on its socket is the user's
`hostrunner serve --socket <that socket>`. One from before approvals is
found only by `--dir` and cannot be restarted.

### Shared process

By default (`process: shared`) the daemons of all your devcontainers
live in one host process, the shared process (`hostrunner shared`),
rather than in a `hostrunner serve` each. The first `hostrunner up` that
starts a daemon starts it, the next ones add their daemons to it, and it
ends with its last daemon; one that no daemon is added to within the
`ready_timeout` of the `up` that started it ends on its own. Only the
process is shared: each daemon keeps its runtime directory, sockets,
`daemon.log`, rules, settings, allow, mount check, approvals and
approval session, its commands and secret sources get the environment
of the `up` that added it, and a container cannot reach the daemon of
another workspace. A panic in one daemon ends that daemon alone, with
the panic and its stack in its `daemon.log` and in the process log.

There is one shared process per runtime root and build: builds of
different content, also builds from source that are all `dev`, get one
each. After `hostrunner update`, `up` and `restart` put their daemon
into the process of the new build, and the older process keeps its other
daemons, though update removed its version directory, until its last one
ends. `stop`, `restart` and step aside act on one daemon and never
signal the process; `stop --all` ends every daemon, and with them the
shared processes. SIGINT or SIGTERM sent to the shared process ends its
daemons as it ends a daemon of its own. The daemon lines of `hostrunner
approve` and `hostrunner stop --choose` say `own` or `shared` (`unknown`
for a daemon of an older hostrunner).

The shared process listens on `shared-<id>.sock` in the runtime root,
the parent of the runtime directory (`$XDG_RUNTIME_DIR/hostrunner` in
the example), owner-only and refusing other users, and logs to
`shared-<id>.log` beside it, both out of every container's reach: when
it started, the daemons added and ended, adds refused, and why it
exited. `<id>` is the start of the digest of the `hostrunner`
executable. When `up` cannot add its daemon, it names the reason with
the tail of the daemon's `daemon.log` and, for a shared process that
failed to start, of its log.

`process: own` (in a settings file, `HOSTRUNNER_PROCESS=own`, or
`--process own` on `up` and `restart`) keeps a process of its own for
each daemon. Changing `process` needs no new allow: the running daemon
steps aside on the next `up`, which starts it in the other kind of
process.

The accepted risk of sharing one process is in
[Limitations](#limitations).

### Process per request

`process: per-request` (in a settings file,
`HOSTRUNNER_PROCESS=per-request`, or `--process per-request` on `up`)
runs no daemon, so no hostrunner process stays on the host between
commands: `hostrunner up` has the user systemd hold the devcontainer's
socket, and each connection starts a request process of the same build
as that `up`, which serves the one request as a daemon would, with the
environment of that `up`, and ends with it.

It needs a user systemd: `XDG_RUNTIME_DIR` set and `systemctl --user`
answering. `up` fails when it cannot create the units or start the
socket; it never falls back to a daemon. It writes two units into
`$XDG_RUNTIME_DIR/systemd/user`, named by the first 16 hex digits of the
SHA-256 of the runtime directory's path:

- `hostrunner-<digest>.socket`, the activation socket: it listens on the
  devcontainer's socket in the runtime directory, owner-only, accepts
  each connection itself (`Accept=yes`) and removes the socket file when
  it stops;
- `hostrunner-<digest>@.service`, the template of the request process
  (`hostrunner request --runtime-dir <dir>`), one instance per
  connection.

The template runs the executable of the `up` that installed it, so
`hostrunner update` takes effect at the next `up` or `restart`, as with a
daemon: `update` keeps the version directory of that executable while a
unit names it and removes it in a later `update` once no unit does.

Then it reloads the user service manager and starts the socket, all
within `ready_timeout`. The units end with the login session. Beside the
runtime directory, out of the container's reach, `up` keeps the
environment it ran with (`<dir>.env`), the arm record (`<dir>.arm.json`)
and the copy of the last allowed rules (`<dir>.rules.yaml`, which
`hostrunner allow` also writes); standing approvals go into
`<dir>.standing.json`.

Each request process reads the allow and, with `reread: true` (the
default), the rules file; with `reread: false` it serves the rules `up`
armed with. When the rules file holds an edit not allowed, it serves the
copy of the last allowed rules, with the warning a daemon gives, and
records the request for `hostrunner allow`; without an allowed copy it
refuses with 126. It runs the [mount check](#mount-check) itself, looking
for the armed container at each request; with none running, the request
is refused as before a daemon attaches. It words the refusals of a failed
check as a daemon does: it identifies the container the client runs in
among the armed ones it found, for `another container ("<name>")`, and a
refusal says so while the armed containers belong to more than one
devcontainer config (see [Diagnostics](#diagnostics)); it raises no other
warning, and logs none. It appends to `daemon.log` in the runtime
directory, each line with its `request_pid`.

`--ask` needs an approval session (see [Approvals on the
host](#approvals-on-the-host)): `hostrunner approve` serves an activation
socket as it serves a daemon, and the request processes ask it.

Of the settings, `startup_timeout`, `grace` and
`stopped_inspection_max_age` are accepted and have no effect (each request
inspects the containers afresh); `poll_interval` sets only how often the
approval session rereads the rules file; `ready_timeout` bounds the wait
of `up` for the socket. `rules_file`, `reread`, `ask_timeout`,
`request_timeout`, `mount_check` and the container selector (`id_label`,
`config_file`, `devcontainer_id`) apply to each request as to a daemon.

Changing `process` to `per-request` needs no new allow: on the next `up`
a running daemon steps aside and `up` installs the activation socket in
its place. Changing it back, `up` stops the activation socket as a drain
(running requests finish), removes its units and files, then starts the
daemon.

## Rules

```yaml
rules:
  - command: git status        # argv prefix; the longest matching one decides
    args: any                  # any flags and arguments
  - command: tix pr list
    args: none                 # the bare command only
  - command: git push
    flags:
      allow: [--tags, --follow-tags]   # or deny: [...], never both
      values:                  # flags that take a value, with a value filter
        -o: { allow: [ci.skip] }
        --repo: {}             # any value
    positional:
      deny: [main, "+*"]       # or allow: [...], never both
  - command: tix api --repo example/example-app
    flags:
      allow: []                # no flags
    positional:
      allow_regex:             # regular expressions instead of globs
        - '^/repos/example/example-app/issues(/[0-9]+)?(\?state=(open|closed))?$'
  - command: abx install
    flags:
      allow: [-r]
    positional:
      allow: ["*.pkg"]
      path: open               # and a file inside the workspace
  - command: tix pr
    flag_style: go             # -name and --name are one flag (urfave/cli)
    flags:
      deny: [-asap]
      values:
        -repo: { allow: [my/repo] }
  - command: tix issues
    dir: /                     # run in / on the host, not where the container stands
    args: any
  - command: git commit
    args: any
    mounts:                    # the container must have these mounted
      .git: mounted            # a mount point of its own
      .git/config: read-only   # not writable
      .git/hooks: read-only
```

- A command no rule matches is denied, and so is everything when the file
  is missing. An invalid file (unknown key, two keys on one list such as
  both `allow` and `deny`, a regex that does not compile, `args` together
  with `flags`/`positional`/`flag_style`, an empty section, a rule
  without any of them, a relative program path or `dir`, `dir` with
  `path: check`, …) makes `hostrunner up`
  fail, and with it `devcontainer up`.
- Changes apply within about 2 s: the daemon looks at the file every 2 s
  and, once it changed, rereads it without stopping. Running commands,
  the approval session and standing and session approvals stay; requests
  after it are checked against the new rules. A file that does not load
  keeps the old rules, and a missing one denies every command, as at
  start; `daemon.log` and the approval session serving the daemon say
  which (`the rules file changed; the daemon reread it`, or why the old
  rules stay). The daemon rereads only content allowed (see
  [Allow](#allow)): an edit not allowed, a deleted file (digest
  `missing`) among them, keeps the rules served, and `daemon.log` and the approval session say
  so, with its digest and `hostrunner allow`, once each time the file
  changes to that content (again if the reason changes: not allowed, or
  the allow store unreadable; the session in the words of the `hostrun`
  warning of [Allow](#allow), a session older than this notice gets
  none; an edit refused when the session adds a rule is shown too; a
  session that starts serving while the refusal is pending is shown it
  as it starts, unless it is allowed by then); after `hostrunner allow` the daemon
  rereads it within about 2 s, standing and session approvals kept, and
  the file going back to the rules served ends it without an allow.
  With `hostrunner up --no-reread`, changes apply on the
  next container start (reopen, restart or rebuild): `hostrunner up`
  notices that the file differs from what the running daemon loaded and
  replaces the daemon; a rule added from the approval session (to rules
  that are allowed), and a hand edit the human agrees to have reread
  then, apply at once. The file
  lives in `.devcontainer/`,
  which is read-only inside the container, so the agent can read but not
  change its rules.
- Matching is literal on argv: `/usr/bin/git push` and `git -C dir push` do
  not match `git push`. The program must be a name or an absolute path.
- A command runs in the mirrored directory: the host directory that
  matches the container's current one. A tool that reads configuration
  from its working directory (`tix` probes it with git and reads
  `--repo owner/name` as a path when that directory exists there; a mise
  shim reads the `mise.toml` above it) is then steered by whatever the
  container puts there. Give its rule `dir:` with an absolute host path to
  run the command there instead; `PWD` is set to it. It must be an
  existing directory outside the workspace, symlinks followed: otherwise the
  command is refused (126). This is checked on every command, not when
  the rules load. The container must still stand inside the workspace. A
  longer rule does not inherit `dir`: `tix issues list` above runs in `/`,
  but a `tix issues list` rule of its own runs in the mirrored directory
  unless it says `dir` too. `dir: inherit` takes the `dir` of the nearest
  shorter rule whose command starts the same way (`tix issues` for
  `tix issues list`), following further `inherit`s; it is an error when
  there is no such rule or it has no `dir`.
- `mounts:` makes a rule require mounts of the container: a map from a
  path relative to the workspace root to `mounted` (a mount point of its
  own) or `read-only` (not writable), checked before each request (see
  [Mount check](#mount-check)). Every rule whose command starts the
  request's argv contributes, whether the rules allow or refuse it, so a
  longer rule inherits the requirements of the shorter ones (a `git`
  rule's `mounts:` also bind `git commit amend` when a longer `git commit
  amend` rule selects it); a path two rules name with different modes
  must meet both, and an argv no rule starts is held to the protected
  paths alone. A path that is absolute, has a `..` component, is not
  clean (`.`, `.git/`, `./.git`), is given twice, or a mode other than
  the two, makes the file invalid, with the line, and so does `mounts:`
  with no value (null); `mounts: {}` means none. Rules can share one
  block through a YAML anchor: `mounts: &git-mounts {…}` on one rule and
  `mounts: *git-mounts` on the others, as in the example; an alias is
  checked as the map it refers to. `hostrunner
  test` and the dry run report them (`, requires mounts: …`) without
  checking them. They are part of the rules file: its digest, allow and
  reread cover them.
- Arguments are parsed like getopt, unless the rule says `flag_style: go`
  (below): `--flag=value`, `--flag value`, `-abc` (= `-a -b -c`),
  `-ovalue`, and `--` ending the flags. Only flags
  listed under `values` take a value; that is how flag values are told
  apart from positional arguments.
- `flags.allow` is strict: an unlisted flag is denied. `flags.deny` is
  best effort: it also catches abbreviations (`--forc`) and combined short
  flags, but a tool may offer other ways to the same effect (e.g. git's
  `+refspec` for a force push, or `--upload-pack`, which makes git run a
  command you name), so prefer `allow`, especially for git.
- A `flags` section with `values` only does not restrict the other flags:
  it filters the values of the flags it lists and lets every other flag
  pass. Add `allow: []` to deny all flags that are not under `values`:

  ```yaml
  flags:
    allow: []                # no flag but --repo
    values:
      --repo: { allow: [my/repo] }
  ```
- Flag names are `-x` or `--name` (see `flag_style: go` below for
  `-name`). Filters apply to the names listed only:
  list every spelling of a flag, e.g. both `-P` and `--project` under
  `values`. An abbreviated value flag must carry its value inline
  (`--proj=dev`), otherwise it is denied.
- A token with one dash and several characters is read as short flags:
  `-asap` is `-a -s -a -p`, or `-a` with the value `sap` when `-a` is
  under `values`. Programs built on Go's `flag` package or on urfave/cli
  (such as `tix`) take it as the long flag `--asap` instead: give their
  rules `flag_style: go`. Programs built on cobra/pflag read flags like
  getopt and need nothing.
- Under `flag_style: go` (urfave/cli v1 to v3, with or without
  `UseShortOptionHandling`):
  - Flag names are `-name` or `--name`, any length; both spellings name
    one flag, in the rule and in argv, so list it once. Names match
    exactly: there are no abbreviations.
  - A value flag takes `-name=value`, `--name=value` or the next token,
    even one starting with `-`; `-nvalue` is not a value.
  - An inline value on a flag not under `values` is denied
    (`--dry-run=false` would turn a boolean flag off). To allow it, list
    the flag under `values`, e.g. `--dry-run: { allow: ["false"] }`.
  - A single-dash token the rule does not list whole may also be a
    cluster of short flags: a `deny` list catches any of its letters, and
    a letter under `values` denies the token.
  - A token starting with `---` is denied, and `--` before any positional
    argument ends the flags.
  - These parsers disagree on what follows the first positional argument,
    a single-dash token not followed by a letter (`-1`) or a lone `-`, and
    on a token with whitespace around it: Go's `flag` and urfave/cli v1
    and v2 read positional arguments there, v3 still reads flags. Such a
    token must pass both the flag and the positional filters
    (`tix pr view 5 --comments` needs `--comments` to pass the positional
    list too), a value flag there may not be followed by a token starting
    with `-`, and a path check denies it.
- The patterns of an `allow` or `deny` list for values and positional
  arguments are globs: `*` matches anything, including `/`; `?` one
  character. Under `allow` every argument must match; under `deny` none
  may.
- A glob cannot keep a path inside a prefix: `/repos/x/*` also matches
  `/repos/x/../../user`. For that, write the list as `allow_regex` or
  `deny_regex` instead of `allow` or `deny` (one of the four per list).
  Its patterns are [Go regular expressions](https://pkg.go.dev/regexp/syntax),
  used as written: hostrunner adds no anchors, so a pattern matches anywhere
  in the value, and an `allow_regex` pattern without `^…$` allows every
  value that contains a match. Quote a regex with single quotes: in double
  quotes YAML reads `\` as its own escape character.
- A glob or a regex sees only the text of an argument. It does not resolve
  symlinks, so it keeps a file argument inside a directory by its spelling
  only.
- To keep a file argument inside the workspace, add `path: open` or
  `path: check` to its list, next to the patterns or alone (`positional:
  { path: open }`, `--file: { path: check }`). Every argument the list
  applies to (every positional argument of the rule, or every value of
  the flag in any spelling) must then be a relative path, from the mirrored
  directory, to an existing regular file whose real location on the host,
  symlinks followed, is inside the workspace. Absolute paths, missing
  files, directories, FIFOs and devices are refused, and so is a symlink
  that leads out of the workspace or is absolute. The patterns still see
  the argument as given.
  - `path: open`: the daemon opens the file, and the program gets
    `/proc/self/fd/N` in its place (`--file=/proc/self/fd/3` for
    `--file=app.pkg`), numbered in argument order. A symlink swapped in
    after the check cannot redirect the program, but the program never
    sees the file's name: one that looks at the name or its extension
    needs `path: check`. The program's own children inherit the file.
  - `path: check`: the program gets the argument as given and opens it
    itself, after the check. Between the two the container can still swap
    a symlink into the path and point it out of the workspace; `check`
    only stops what is already there when the command starts.
  - A rule with `dir` can use `path: open` (the file is found from the
    mirrored directory and handed over open) but not `path: check`: the
    program would look for the argument in `dir`, not where it was
    checked, so the rules file is invalid.

### Secrets and injection

A rule can add to its command, on the host, what the container never
sees: a token only the host can obtain. The rule alone decides where it
goes; the container cannot move it.

```yaml
  - command: curl
    secrets:
      token: { env: API_TOKEN }  # the daemon's environment variable
    inject:
      command_args: ["-H", "Authorization: Bearer ${token}"]
    flags:
      allow: [-s]
      values:
        -X: { allow: [GET, PUT] }
    positional:
      allow_regex: ['^https://api\.example\.com/v1/items/42$']
```

- `secrets` names the values a rule obtains, each from one source. A
  name is lower-case letters, digits and `_`, starting with a letter.
  - `command: [authtool, print-token]` takes the stdout of a host
    command. It runs where the rule's command would (the rule's `dir`, or
    the mirrored directory, which the container can write to), with the
    daemon's environment and an empty stdin, for at most `timeout` (a Go
    duration, `30s` by default), after which it and whatever it started
    are killed. A failed source's stderr goes to the daemon log; a
    successful one's is discarded.
  - `env: API_TOKEN` reads a variable of the daemon's environment (the
    one `hostrunner up` was started in).
  - `file: /home/u/.config/app/token` reads a host file; a relative path
    is read from the same working directory as a command source. The file
    may lie anywhere, the workspace included: what the devcontainer mounts,
    and so what the container can read or replace, is yours to decide.
- The value is obtained fresh for every request; trailing CR and LF are
  trimmed. A source that yields nothing, or a value shorter than 8
  characters, stops the request with 125 and `secret "token" is not
  available` or `… is too short to mask`; the reason is in the daemon log.
- `inject` adds arguments at three places: `program_args` right after the
  program (global flags, as in `git -c …`), `command_args` right after the
  rule's command (`gh api -H …`), and `trailing_args` after the
  container's arguments. For `git push` that is `git <program_args> push
  <command_args> <container's arguments> <trailing_args>`. A trailing
  argument is positional only: one starting with `-` makes the rules file
  invalid, and a value that makes one start with `-` stops the request
  with 125, so a `--` from the container cannot turn it into something the
  program echoes.
- `inject.env` sets environment variables for the command, as
  `{API_TOKEN: "${token}"}`, over the daemon's variable of the same name.
  `PWD` is the working directory and cannot be set.
- `inject.files` hands the command files whose content is a template, for
  a program that reads its secret from a config file:
  `{cfg: 'header = "Authorization: Bearer ${token}"'}`. The program gets
  each as an inherited descriptor, after the `path: open` files in the
  order the rules file writes them, and `${file.cfg}` in an argument or a
  variable is its path (`curl -K ${file.cfg}` runs as
  `curl -K /proc/self/fd/4`). The file is read-only, can be read again and
  sought in, and lives in memory only (a sealed memfd), never on a disk.
  Its content may refer to secrets and `${host.workspace}`, not to files.
- Their strings are templates: `${token}` is the secret's value,
  `${file.cfg}` an injected file's path, `${host.workspace}` the
  workspace's real path on the host (symlinks resolved), `$$` a literal
  `$`; any other `$`, an unknown name (a `${host.…}` other than
  `${host.workspace}` included), or a secret or file no template uses makes
  the rules file invalid. A `path: open` argument is still replaced
  where it moved to.
- `${host.workspace}` is plain text, not a secret: in `program_args`,
  `command_args`, `trailing_args`, `env` values and the content of
  `inject.files` it is the workspace's root whichever directory the
  command runs from, it is not masked, and a rule that uses only it needs
  no strict lists. A secret named `workspace`
  is still `${workspace}`. Secret sources (`command`, `env`, `file`) are
  not templates: a `$` there is literal text. The note at the
  [top](#hostrunner) gives a recipe with it: git pinned to the
  workspace's own `.git` through `GIT_COMMON_DIR`.
- The rule's lists check the container's arguments only, as without an
  injection; the added ones are not checked, so the rule need not allow the
  container the flags it adds itself.
- A program can give its secret away itself (`-v`, `--trace-ascii -`, `-o`,
  a proxy, a config of its own), more ways than a deny list can name. A
  rule with `secrets` therefore takes allow lists only: `flags.allow`
  (`[]` for no flags), an `allow` or `allow_regex` list for every flag
  under `values`, and `positional` with `allow` or `allow_regex`; `deny`,
  `deny_regex` and a missing list make the rules file invalid. `args: none`
  is fine; `args: any` needs `secrets_with_any_args: true` next to it, as a
  deliberate choice.
- The daemon replaces a secret's exact value with `***` wherever the
  command writes it to stdout or stderr, a server echoing the request
  included, even split across writes. It does not catch an encoded value
  (base64, URL or JSON escaping, a hash): masking is a safeguard, not a
  boundary. What keeps a secret from leaking is the strict allow lists
  above and the API you allow.
- An `inject` without `secrets` adds fixed arguments and needs no strict
  lists.
- The daemon log records the container's argv and the names of the
  secrets, never the argv, environment or files with the values in them.

To see whether a rules file allows a command before restarting the
container, run the Rules test on the host, in the project root:

```sh
hostrunner test git push origin main      # hostrunner: allowed by rule "git push"
hostrunner test git push --force          # hostrunner: denied by rule "git push": flag --force is not allowed (approvable)
hostrunner test --rules-file draft.yaml -- tix pr list
```

It reads the rules file `up` would use with the current directory as
the workspace (`.devcontainer/hostrunner-rules.yaml` there, else `hostrun.yaml`,
unless `rules_file` names another; see [Settings](#settings)), or the `--rules-file` file
(`--config` is its synonym; `--settings` and `--workspace-settings`
name the settings files), and tests the command against the rules alone: not the
working directory, path checks or the host's programs. It reports the
rule's `dir` (`inherit` resolved) and its secrets' names as a dry run
does, without checking that the directory exists or lies outside the
workspace, or touching any secret's source. It exits 0 when
the command is allowed, 126 when it is denied, and 1 when the file is
missing or invalid (unlike the daemon, which denies everything without a
file) or no command is given. Its flags end at the first argument that is
not one of them, or at `--`.

Unlike a refusal from the daemon, which names the first reason, a denied
command's line lists every reason, joined by `; `, and ends with the class
an approval would get: `(approvable)`, or `(guarded: approvable after a
second confirmation)` for a deny pattern, an argv the rules cannot read
(a flag missing its value, an abbreviated flag without `=`, an ambiguous
abbreviation, a value for a flag that takes none, tokens Go flag parsers
read differently) or a rule with secrets. A failed path check
makes a refusal guarded too, but the Rules test does no path checks.

How it works:

- `hostrunner up` runs on the host before every container start. It
  creates the per-container runtime directory and either arms the daemon
  already serving it, over the daemon's approval socket, or copies
  `hostrun` into it and starts a detached daemon, in the shared process
  unless `process` is `own` (see [Shared process](#shared-process)). The
  socket the container reaches refuses an arm.
- The directory is mounted read-only at `/run/hostrunner`; the client
  talks to the daemon over the Unix socket in it.
- The daemon follows its armed container, the one the latest `up` started
  (or found running): it polls `docker`/`podman` for the workspace's
  containers, stopped ones included, and exits about 15 s after that
  container stops, however briefly it ran.
  After an arm it waits (up to 30 min) for the new container of a
  rebuild, however long the image build takes. A container run with
  `--rm` (through `runArgs`) leaves no trace when it stops, so if it stops
  before a poll (every 2 s) sees it, the daemon waits out those 30 min or
  the next `up`. Its log is `daemon.log` in the runtime directory.
- `.devcontainer/` is read-only inside the container, so the container
  cannot rewrite the rules that govern it. `hostrun` warns on stderr when
  the nearest `.devcontainer/` above its working directory, or the
  rules file in it (`hostrunner-rules.yaml`, else `hostrun.yaml`), is
  writable (the default location only, not a `--rules-file` file).
  The daemon itself checks the armed container's mounts and refuses every
  command while that container can write `.devcontainer/`, the rules file
  or the workspace settings file (see [Mount check](#mount-check)).
- The working directory (the mirrored directory, or the rule's `dir`) is
  opened, not re-resolved, when the command starts, so a symlink swapped
  in by the container cannot redirect it.
  Symlinks inside the workspace must be relative.
- A rule added from the approval session is written into the directory
  the rules file was read from for the proposal, kept open meanwhile: a
  symlink swapped in for the file or its directory after the proposal
  cannot redirect the write. Links in the rules file's path at the
  proposal are followed; when they lead off the configured path, the
  proposal shows the file it writes (`writes …`).

## Exit codes

| Code | Meaning |
|---|---|
| command's own | the command ran |
| 0 | `--dry-run`: the command would run |
| 128+N | the command was killed by signal N |
| 125 | hostrun failed: daemon unreachable, protocol error, no command given, `--dry-run` and `--ask` combined, or an argument or the current directory not valid UTF-8; also, the [mount check](#mount-check) has not run yet (retry), or the daemon is stopping (`the hostrunner daemon is stopping`) |
| 126 | refused: denied by the rules, an argument not a workspace file, current directory outside the workspace, a rule's `dir` missing, not a directory or inside the workspace, or not executable; every command while the [mount check](#mount-check) finds the container able to write the configuration or cannot read its mounts; the commands of a rule whose mount requirements the container does not meet; with `--ask`, not approved on the host (refused, unanswered, no approval session, too large to show, the daemon stopping) |
| 127 | command not found on the host |
| 130 | interrupted (Ctrl+C); the host command is killed |

## Limitations

- `hostrunner up` arms a running daemon again rather than replacing it,
  unless its rules or the settings the arm carries differ: after
  upgrading hostrunner, run
  `hostrunner restart`; after changing `workspaceFolder`, which a
  restart keeps, run `hostrunner stop` before the next `up`, or give `up`
  `--restart` (see [Stop and restart](#stop-and-restart)).
- A [shared process](#shared-process) that falls as a whole (out of
  memory, killed) takes the daemons of every workspace it held with it:
  `hostrun` fails there until their next `up` (reopen or restart the
  container) or `hostrunner up` by hand. No supervisor restarts it.
- The container user must be root or have your host UID (devcontainers
  do this by default on Linux via `updateRemoteUserUID`): the runtime
  directory and socket are owner-only.
- Docker with SELinux enabled in dockerd (e.g. Fedora's `moby-engine`)
  confines containers so they cannot connect to the socket. Add
  `"runArgs": ["--security-opt", "label=disable"]`. Podman through the
  devcontainer tooling is not affected.
- No TTY and no signal forwarding yet: interactive prompts do not work.
- `path: check` checks a file argument when the command starts, not when
  the program opens it: the container can swap a symlink in between. Use
  `path: open` where the program accepts `/proc/self/fd/N`.
- Arguments and the current directory must be valid UTF-8: hostrun
  refuses others with 125 (a Latin-1 file name, binary data as an
  argument) rather than have them reach the host changed. Pass bytes
  through stdin instead.

## Development

`mise run setup` installs the toolchain and a pre-commit hook
([lefthook.yml](lefthook.yml)): a commit with staged `.go` files fails
when they are not gofmt-formatted or `go vet` reports a problem.

```sh
mise run fmt    # gofmt -w .
mise run lint   # gofmt check and go vet, as CI runs them
mise run test   # unit and integration tests (go test -race ./...)
mise run test-scripts  # the release script's tests (bats, from setup-dev)
mise run check  # lint and test
mise run pre-commit   # the hook's jobs on the staged files (-- --all-files: all)
mise run e2e    # brings up examples/devcontainer on docker
HOSTRUNNER_E2E_PODMAN=1 mise run e2e   # also on podman
```

The podman run is opt-in because devcontainer CLI 0.89 sometimes waits
forever for the container's start event from `podman events`, even
without hostrunner.

A pushed `vX.Y.Z` tag on `main` publishes a release: CI runs again, then
GoReleaser ([.goreleaser.yaml](.goreleaser.yaml)) uploads the archives,
`checksums.txt` and a build provenance attestation. `mise run release`
lists the last commits of `origin/main` (`-n N`, default 10), asks which
one to tag, checks the version, and pushes the tag after a confirmation
([spec](docs/specs/release-script.md)).

```sh
mise run release -- v0.2.0               # pick the commit from the list
git tag v0.1.0 && git push origin v0.1.0 # by hand, on the current commit
mise exec goreleaser -- goreleaser release --snapshot --clean   # local dry run into dist/
```
