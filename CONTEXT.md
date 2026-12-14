# hostrunner

Lets a devcontainer run chosen commands on the host.

## Language

**Rule**:
An entry of the rules file that says which arguments
one command may be given.

**Command**:
The argv prefix a rule is keyed by, e.g. `git push`.
_Avoid_: prefix

**Positional argument**:
An argument that is neither a flag nor a flag's value.

**Value flag**:
A flag a rule declares as taking a value.

**Flag style**:
The grammar a rule reads the program's argv
with: `getopt` (`-abc` is three short flags,
long flags take two dashes and may be
abbreviated) or `go` (one or two dashes name
the same flag, as Go's flag package and
urfave/cli read it).
_Avoid_: flag syntax, parser mode

**List**:
The allow or deny patterns a rule applies to positional
arguments or to the values of one value flag, and the path
check it may add.
_Avoid_: filter, matcher

**Pattern**:
One entry of a list: a glob or a regex.

**Glob**:
A pattern that must match the whole value; `*` is any
sequence of characters, `/` included.

**Regex**:
A pattern that is a regular expression, matched anywhere
in the value unless it anchors itself.

**Workspace**:
The host directory of one devcontainer's project, which
the container mounts; named by its real path, with
symlinks resolved.
_Avoid_: project, repo, checkout

**Mirrored directory**:
The host directory that matches the container's current
directory inside the workspace.

**Fixed directory**:
A host directory outside the workspace that a rule names
for its command to run in.

**Working directory**:
The directory a command runs in: the rule's fixed directory
if it names one, the mirrored directory otherwise.
_Avoid_: cwd

**Workspace file**:
An existing regular file inside the workspace, named by a
path relative to the mirrored directory.

**Path check**:
The requirement a rule puts on positional arguments or on
the values of one value flag that each names a workspace
file. It is `open` (the program gets the file the check
opened) or `check` (the program gets the argument as
given).
_Avoid_: path matcher

**Dry run**:
A request from the container that goes through every check
a command would meet before it starts, and reports whether
it would run instead of running it.
_Avoid_: check, test run

**Rules test**:
Testing a command against a rules file alone, on the host,
without a daemon or a container.
_Avoid_: check, dry run

**Secret**:
A value a rule obtains on the host for each request and adds
to its command; the container never sees it.
_Avoid_: credential, token

**Secret source**:
Where a secret's value comes from: the output of a host
command, a host environment variable, or a host file.
_Avoid_: provider

**Injection**:
What a rule adds to its command after the checks: arguments,
environment variables or files, with or without secrets.
_Avoid_: rewrite, wrapper

### Lifecycle

**Daemon**:
What runs one devcontainer's commands, alone in its own host
process or in a shared process; it lives as long as its armed
container.

**Shared process**:
A host process that holds the daemons of several
devcontainers, one process per build of hostrunner (named by
the digest of its executable), and
lives while one of its daemons does; one that no daemon is
added to within the ready timeout of the `up` that started it
ends on its own.
_Avoid_: global daemon

**Activation socket**:
The socket of one devcontainer that the host system holds when
`process` is `per-request`, starting a request process for each
connection; it lives until a stop or the end of the human's login
session.
_Avoid_: socket unit, daemonless daemon

**Request process**:
A host process an activation socket starts for one connection,
which serves that one request as a daemon would and ends with it.

**Arm**:
The signal `hostrunner up` gives the daemon, on its approval
socket, or records for the request processes of its activation
socket, each time the devcontainer tooling brings a container
of its workspace up, carrying the digest of the rules and all the
daemon settings it resolved, `process` included; the container cannot
give one.
_Avoid_: rearm

**Armed container**:
A container the last arm was for, among those the container
selector picks: one started after the arm or, when none starts,
one started before it that is still running a grace after it.
A daemon may have several.
_Avoid_: current container, the devcontainer

**Container selector**:
What a daemon tells its devcontainer's containers from the other
containers of the workspace by: id labels a container must all
carry and, optionally, a devcontainer id it must have; without
one, the workspace's `devcontainer.local_folder` label alone.
_Avoid_: filter, matcher, label filter

**Id label**:
A `name=value` container label by which the devcontainer tooling
finds the container of one devcontainer config; by default the
workspace folder and the config file.

**Devcontainer id**:
The devcontainer tooling's digest of a container's id labels, the
`${devcontainerId}` of a devcontainer config.

**Waiting**:
The daemon's state between an arm and finding its armed
container.

**Attached**:
The daemon's state while it knows its armed container.

**Grace**:
How long the armed container must be seen absent before
the daemon exits.

**Step aside**:
The daemon's answer to an arm it will not follow: it stops,
and `hostrunner up` starts a new daemon, or, when up's process
changes to per-request, installs an activation socket in its place.
_Avoid_: restart (a human's decision, not the daemon's)

**Stop**:
A human on the host ending a daemon or an activation socket.
_Avoid_: kill, shutdown

**Restart**:
A human on the host replacing a daemon with a new one for
the same runtime directory, or an activation socket with one
stopped and created again with the current settings.
_Avoid_: step aside (the daemon's own decision), reload

**Reread**:
The daemon replacing the rules it serves with the rules
file's current content, without stopping.
_Avoid_: reload, restart (a human replacing the daemon)

**Drain**:
The state of a daemon that a stop or restart waits for: it
takes no new requests and finishes the running ones; likewise
an activation socket whose socket is stopped while its request
processes finish.

**Startup timeout**:
How long a waiting daemon waits for its armed container
before it exits.

**Ready timeout**:
How long `hostrunner up` waits for the daemon it starts, or
adds to a shared process, to listen; a shared process that
`up` starts ends when no daemon is added to it within it. It
tunes `up`, not the daemon.

**Stop timeout**:
How long a stop, restart or `up` waits for what it stopped
to end: a daemon, past any drain, to close its sockets, an
activation socket to stop and be removed; it tunes the stop,
not the daemon.

**Runtime directory**:
The host directory, one per devcontainer, that holds a
daemon's socket, the hostrun client and the daemon log, and
that the container mounts read-only.

**Runtime root**:
The host directory the runtime directories lie in, where a
stop, a restart and an approval session look for daemons.

**Layout root**:
The directory an install keeps its versions in,
`<prefix>/lib/hostrunner`.

**Version directory**:
A directory in the layout root named after the version of
the `hostrunner` and `hostrun` it holds.

**Current link**:
The symlink `current` in the layout root to the version
directory in use; `hostrunner update` switches it with one
rename.
_Avoid_: current (in code and specs that is the running version)

### Settings

**Settings**:
What tunes a daemon besides its rules (its timeouts, whether it
rereads, where its rules file is), and the commands that start,
stop or approve it (how long they wait, where they look for
daemons).
_Avoid_: config (`--config` names the rules file)

**Host settings file**:
The settings file a human keeps on the host, outside every
workspace, with sections that apply to single workspaces.

**Workspace settings file**:
The settings file of one workspace, kept in the workspace unless
its path is given; what it sets overrides the host settings file.
It cannot turn the mount check off.

### Config protection

**Allow**:
A human on the host trusting, for one runtime directory of a workspace,
one content of its rules file together with the daemon settings resolved
for it, except `process`.
_Avoid_: trust, approve (an approval lets one command through)

**Allowed**:
Said of rules and daemon settings an allow covers (all but `process`);
a daemon serves no others.

**Pending request**:
What a refused `up` or `restart`, or a daemon finding content not
allowed, recorded for one runtime directory of a workspace: the rules
file, its digest and the daemon settings but `process`, for
`hostrunner allow` to allow.
_Avoid_: approval request (one command waiting for a human's answer)

**Copy of the allowed rules**:
The content of a runtime directory's rules file last allowed, kept
beside that runtime directory out of the containers' reach, which its
request processes serve while the rules file holds content not allowed.
_Avoid_: rules cache, rules snapshot, backup rules

**Mount check**:
The check, by the daemon on attach and again before each request, or
by a request process before its request, that the armed containers
cannot write the files that configure the workspace's devcontainer and
daemon, through a bind mount or a volume that binds a host directory,
for a request process also that they cannot reach the files it runs
with (its environment, the arm, the copy of the allowed rules) even
read-only, and that it meets the mount requirements of the rules that
start the request. A human on the host may turn it off for a workspace
(`mount_check`); the container cannot.
_Avoid_: read-only check, writable warning

**Live mount table**:
The mount table of an armed container's init process as the kernel shows
it now (`/proc/<pid>/mountinfo` on the host): which of the mounts
`inspect` reports are still mounted in the container, and whether each is
read-only.
_Avoid_: mount snapshot, inspected mounts

**Mount requirement**:
A path in the workspace that a rule requires every armed container to
have as a mount point of its own (`mounted`) or to be unable to write
(`read-only`) before a request for a command that starts with the rule's
command runs, a longer rule's included. It says the devcontainer's
protection is in place, not that the rule's tool is safe.
_Avoid_: mount-check profile, required mount, protected path

### Approvals

**Approval request**:
A command the rules do not let through, sent with `--ask` and
waiting for a human's answer.
_Avoid_: prompt, confirmation

**Ask timeout**:
How long an approval request waits for a human's answer when
hostrun sets no limit; the host chooses it, and it may exceed
the longest limit hostrun may set.
_Avoid_: approval timeout

**Approval session**:
The host terminal process, `hostrunner approve`, in which a
human sees and answers one daemon's approval requests.
_Avoid_: approver, approval UI

**Serve**:
What an approval session does for the one daemon whose
requests it shows; approvals are on while one does.
_Avoid_: attach (the daemon's state towards its armed container)

**Take over**:
An approval session starting to serve a daemon another session
served, which ends the other.

**Approvable**:
Said of a refusal by the rules that a human may answer with an
approval.

**Guarded refusal**:
An approvable refusal that needs a warning and a second
confirmation: a deny pattern, a failed path check, an argv the
rules cannot read, or a rule with secrets.

**Explicitly denied**:
Refused by a deny pattern; one kind of guarded refusal.

**Standing approval**:
An approval of one argv from one container directory that lets
it through until its daemon ends or its activation socket stops,
or the human revokes it.
_Avoid_: lifetime approval, grant

**Session approval**:
An approval of one argv from one container directory that lets
it through until the approval session that granted it stops
serving its daemon, or the human revokes it.
_Avoid_: temporary approval

**Approved run**:
One run of a command that an approval let through: one a human
approved when asked, or a repeat a standing or session approval
let through. Runs the rules allow are not approved runs.

**Notice**:
What the daemon tells an approval session of its own accord, not
as the outcome of what the human typed: an approved run's start
line or summary, a reread of the rules, rules or daemon settings
changed but not allowed, a mount check that starts failing, a
warning about the armed containers.
_Avoid_: message, event

**Approval socket**:
The socket for approval sessions beside a runtime directory,
outside the container's reach: the daemon's, or, with an
activation socket, the approval session's own.

**Hub**:
With `process: per-request`, the approval session's server on the
approval socket. Request processes relay their approvals to it, and it
forwards them to its session; when another approval session takes over,
it moves to that session.
