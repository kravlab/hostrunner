// Package protocol defines the wire format between the hostrun client and
// the hostrunner daemon.
//
// A connection carries a sequence of frames, each encoded as
// [type:1][length:4, big-endian][payload:length]. A connection to the
// container's socket either dry-runs one command (FrameDryRun, answered by
// FrameAllowed or FrameError, the command never starting), or runs one
// command: the client opens with one FrameRequest, then streams FrameStdin/FrameStdinClose; the daemon streams
// FrameStdout/FrameStderr and, when it has a result to report, ends the
// exchange with one FrameExit or FrameError. If the exchange is cancelled
// (client gone, daemon shutting down) the connection just closes.
//
// Stdin is flow-controlled: the client may only send as many stdin bytes as
// the daemon has granted with FrameStdinCredit (StdinWindow up front, then
// more as the command consumes them). This keeps the daemon's reader of the
// connection from ever blocking on a command that does not read stdin, so it
// always notices a disconnect. Structured payloads are JSON.
//
// The first answer of an exchange may carry a Warning, which the client
// prints on stderr once without changing the command's output or exit
// code (see Credit).
//
// A dry run has a frame type of its own rather than a field in Request: a
// daemon that predates it rejects the unknown frame type, where it would
// ignore an unknown field and run the command.
//
// A connection opened with FrameAsk runs a command as FrameRequest does
// when the rules allow it. When they refuse it but a human may approve it,
// the daemon first sends FrameWaiting and then, on an approval,
// FrameApproved and the ordinary run stream, or FrameError on a refusal;
// the client sends no stdin until the command has started.
//
// The approval socket speaks its own frames (FrameHello onwards), with its
// own version (ApprovalVersion): a session opens with FrameHello, the
// daemon answers FrameDaemonInfo; FrameServe makes the session the one
// that serves the daemon, which then sends it each FrameApprovalRequest
// and takes its FrameAnswer, confirmed by FrameAnswered, or tells it with
// FrameWithdrawn that a request ended unanswered. FrameStanding and
// FrameRevoke list and revoke the standing and session approvals;
// FrameReread makes the daemon reread its rules file once the session has
// added a rule, and FrameRulesReread tells the session the daemon reread
// it by itself; FrameRulesNotAllowed tells it the rules or the daemon
// settings changed to ones not allowed, which it keeps the old ones
// against; FrameMountCheckFailed tells it the check of the armed
// container's mounts failed; FrameDaemonWarning tells it of a warning
// about the daemon's containers. A session that asks for them (Serve.Runs)
// learns how the runs a human approved go: FrameRunStarted,
// FrameRunOutput, FrameRunEnded, sent apart from the container's stream
// so that a session falling behind loses output but neither slows the
// command nor is dropped for it. A
// session that takes the daemon over from another (Serve.TakeOver) gets
// its waiting requests, and the other FrameTakenOver. `hostrunner stop`,
// `restart` and `up --restart` open with FrameHello too, without
// serving: FrameRunning lists what the daemon runs, and FrameStop,
// confirmed by FrameStopping, stops it. `hostrunner up` arms the daemon on
// the approval socket too: a connection that opens with FrameArm instead
// of FrameHello carries that one arm, answered by FrameArmed or
// FrameError. The container's socket refuses FrameArm, so only the host
// arms the daemon.
//
// With an activation socket no daemon listens on the approval socket:
// the approval session does, through its hub, which a session connects
// to as to a daemon. A request process that finds it there opens with
// FrameRelay, answered by FrameHeld, and the hub's session then serves it
// through the hub: the request process sends the hub the frames a daemon
// sends the session serving it, and the hub acknowledges each request it
// forwarded with FrameEnqueued, then answers it with FrameAnswer, or
// with FrameUnanswered when it ended unanswered there (see Relay); the
// request process has the hub grant a standing or session approval with
// FrameGrant, and, when the hub says it takes them (Held.MountChecks),
// tells it the results of its mount checks with FrameMountCheckFailed and
// FrameMountCheckPassed, which the hub tells its session of as a daemon
// does of its own. The hub tells each request process relayed with
// FrameHeldRevoked that its session revoked an approval it held as the
// relay opened (HeldRevoked), so that it no longer lets anything through
// there either. A session that takes over the hub's session is told
// FrameMoved, and so is each request process: the session, handed the
// approval socket itself, still listening, right after the frame
// (Moved.Listener), then serves it with its own hub, where the request
// processes open a relay again, with their waiting requests, which keep
// their numbers there (Moved, ApprovalRequest.HubID), and the result of their
// attach-time mount check again, as on every relay they open.
//
// The control socket of a shared process speaks its own frames, with its
// own version (SharedVersion): a connection carries one FrameAddDaemon,
// answered by FrameDaemonAdded, FrameEnding or FrameError.
package protocol

import (
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"time"
	"unicode/utf16"
	"unicode/utf8"
)

// Version is the protocol version the client sends in Request. The daemon
// rejects requests with any other version.
const Version = 1

// StdinWindow is the stdin credit the daemon grants when the command starts,
// and so the most stdin data it ever buffers per connection.
const StdinWindow = 256 * 1024

// MaxPayload bounds a single frame's payload so a malformed or hostile peer
// cannot make the reader allocate arbitrary memory. Stream data larger than
// this is split across several frames by the sender.
const MaxPayload = 1 << 20

// FrameType identifies what a frame's payload carries.
type FrameType byte

// Frame types. The zero value is deliberately invalid.
const (
	FrameRequest     FrameType = iota + 1 // client → daemon, JSON Request
	FrameStdin                            // client → daemon, raw stdin bytes
	FrameStdinClose                       // client → daemon, stdin reached EOF
	FrameStdout                           // daemon → client, raw stdout bytes
	FrameStderr                           // daemon → client, raw stderr bytes
	FrameExit                             // daemon → client, JSON Exit
	FrameError                            // daemon → client, JSON Error
	FrameStdinCredit                      // daemon → client, JSON Credit
	FrameArm                              // `hostrunner up` → daemon, on the approval socket only, JSON Arm
	FrameArmed                            // daemon → `hostrunner up`, JSON Armed
	FrameDryRun                           // client → daemon, JSON Request
	FrameAllowed                          // daemon → client, JSON Allowed
	FrameAsk                              // client → daemon, JSON Ask
	FrameWaiting                          // daemon → client, JSON Waiting
	FrameApproved                         // daemon → client, JSON Approved

	// Frames of the approval socket, between the daemon and an approval
	// session, or `hostrunner stop` (restart and `up --restart` send the
	// same frames); the container's socket refuses them, and the approval
	// socket refuses every other frame but FrameArm and FrameArmed.
	FrameHello            // session → daemon, JSON Hello
	FrameDaemonInfo       // daemon → session, JSON DaemonInfo
	FrameServe            // session → daemon, JSON Serve (or no payload): serve the daemon
	FrameServing          // daemon → session, no payload: the session serves it
	FrameApprovalRequest  // daemon → session, JSON ApprovalRequest
	FrameAnswer           // session → daemon, JSON Answer
	FrameAnswered         // daemon → session, JSON Answered
	FrameWithdrawn        // daemon → session, JSON Withdrawn
	FrameStanding         // session → daemon, no payload: list the standing and session approvals
	FrameStandingList     // daemon → session, JSON StandingList
	FrameRevoke           // session → daemon, JSON Revoke
	FrameRevoked          // daemon → session, JSON Revoked
	FrameReread           // session → daemon, JSON Reread
	FrameRereadResult     // daemon → session, JSON RereadResult
	FrameTakenOver        // daemon → session, no payload: another session took over
	FrameRunning          // `hostrunner stop` → daemon, no payload: list the running commands and count the approvals
	FrameRunningList      // daemon → `hostrunner stop`, JSON RunningList
	FrameStop             // `hostrunner stop` → daemon, JSON Stop
	FrameStopping         // daemon → `hostrunner stop`, no payload: the daemon stops; the connection closes once it does, maybe before its sockets are closed and its commands are gone
	FrameRulesReread      // daemon → session, JSON RulesReread: the daemon reread its rules file by itself, to a session that said it reads this (Serve.Notices)
	FrameRunStarted       // daemon → session, JSON RunStarted: an approved run began, to a session that asked for runs (Serve.Runs)
	FrameRunOutput        // daemon → session, JSON RunOutput: a chunk of an approved run's output, likewise
	FrameRunEnded         // daemon → session, JSON RunEnded: an approved run ended, likewise
	FrameMountCheckFailed // daemon → session, JSON MountCheckFailed: the check of the armed container's mounts failed, for every command or for the commands of one rule (MountCheckFailed.Rule), to a session that said it reads this (Serve.MountCheck)
	FrameRulesNotAllowed  // daemon → session, JSON RulesNotAllowed: the rules or the daemon settings changed to ones not allowed, to a session that said it reads this (Serve.RulesNotAllowed)

	// Frames of the control socket of a shared process, between
	// `hostrunner up` and the process; it refuses every other frame.
	FrameAddDaemon   // `hostrunner up` → shared process, JSON AddDaemon
	FrameDaemonAdded // shared process → `hostrunner up`, no payload: the daemon was added and started, not that it listens yet: up waits for its arm
	FrameEnding      // shared process → `hostrunner up`, no payload: the process is ending and added nothing: up starts a new one and adds again

	// Frames of the approval socket added after those of the shared
	// process: frame numbers are wire values, so new frames go last.
	FrameDaemonWarning // daemon → session, JSON DaemonWarning: a warning the daemon logged about its containers, to a session that said it reads this (Serve.Warnings)

	// Frames of the approval socket between a request process and the hub
	// of the approval session that listens on it (see Relay); a daemon
	// refuses them.
	FrameRelay      // request process → hub, JSON Relay: the hub's session is to serve the request process
	FrameHeld       // hub → request process, JSON Held: the relay is taken, with the held approvals that apply
	FrameUnanswered // hub → request process, JSON Unanswered: a request relayed ended unanswered at the hub
	FrameEnqueued   // hub → request process, JSON Enqueued: a request relayed is shown to the hub's session
	// FrameGrant: request process → hub, JSON Grant: a standing or session
	// approval the human gave, to grant as its command starts.
	FrameGrant
	// FrameMoved: hub → session, JSON Moved, or → request process, no payload:
	// another session took the hub's session over, and the approval socket is
	// no longer the hub's (see Relay, Serve).
	FrameMoved

	// Frames of a relay added after FrameMoved, which a hub takes only once
	// it says so in FrameHeld (Held.MountChecks).
	// FrameMountCheckPassed: request process → hub, JSON MountCheckPassed: a
	// stage of a mount check of the request process passed.
	FrameMountCheckPassed

	// Frames of a relay added after FrameMountCheckPassed.
	// FrameHeldRevoked: hub → request process, JSON HeldRevoked: the hub's
	// session revoked an approval the relay was answered with (Held), which
	// lets nothing through any more.
	FrameHeldRevoked

	lastFrameType = FrameHeldRevoked
)

// Exit codes for failures of hostrun itself rather than of the command,
// following the Docker/POSIX shell conventions so scripts can tell them apart.
// The daemon sends them in Error; the client exits with them.
const (
	ExitHostrunError = 125 // transport or protocol failure, or bad usage
	ExitRejected     = 126 // call refused (cwd outside workspace) or not executable
	ExitNotFound     = 127 // command not found on the host
)

// Errors returned by ReadFrame and WriteFrame.
var (
	ErrPayloadTooLarge  = errors.New("protocol: frame payload exceeds MaxPayload")
	ErrUnknownFrameType = errors.New("protocol: unknown frame type")
)

// Frame is one unit on the wire.
type Frame struct {
	Type    FrameType
	Payload []byte
}

// Request asks the daemon to run Argv with the working directory Cwd, a path
// inside the container.
type Request struct {
	Version int      `json:"version"`
	Argv    []string `json:"argv"`
	Cwd     string   `json:"cwd"`
}

// Arm asks a running daemon to wait for its devcontainer (again), as
// `hostrunner up` does on every container start. ConfigDigest identifies the
// rules file `up` just validated (rules.Policy.Digest), so a daemon running
// older rules can step aside; NoReread is the `up`'s --no-reread, so a
// daemon that rereads its rules file otherwise can too. Settings are the
// daemon settings `up` resolved, key to value text, as
// settings.Settings.ArmSettings writes them, so a daemon running with others
// steps aside too. A daemon that predates them ignores the field and
// still reads NoReread, which Settings' reread then repeats, and a
// current daemon reads only Settings; an arm without the field, from an
// `up` that predates it, has the daemon compare its NoReread alone.
// NotAllowed is set when `up` found the rules file and settings not
// allowed (see ArmNotAllowed); a daemon that predates it ignores the
// field.
type Arm struct {
	Version      int               `json:"version"`
	ConfigDigest string            `json:"config_digest"`
	NoReread     bool              `json:"no_reread,omitempty"`
	Settings     map[string]string `json:"settings,omitempty"`
	NotAllowed   *ArmNotAllowed    `json:"not_allowed,omitempty"`
}

// ArmNotAllowed tells a running daemon that `hostrunner up` found the rules
// file of Digest, with the daemon settings Settings that the allow covers
// (key to value text, as settings.Settings.AllowedSettings writes them:
// ArmSettings without the process), not allowed. The daemon, which serves
// allowed ones, is armed instead of replaced; it warns the client (the
// Warning fields) while that change stays not allowed, until an arm without
// the field or the allow store allows it.
type ArmNotAllowed struct {
	Digest   string            `json:"digest"`
	Settings map[string]string `json:"settings,omitempty"`
}

// Armed answers Arm. Restart means the daemon steps aside: it will not
// follow this arm (its rules are stale, or its watch has ended) and is
// stopping, so `up` must start a new one once the socket is free. Hub
// means the answer is not a daemon's but that of the hub of an approval
// session listening on the approval socket of an activation socket
// (ADR 0014), which serves no container and holds no socket of the
// container's, so it never steps aside; a daemon leaves it out, and an
// `up` that predates it ignores it.
type Armed struct {
	Version int  `json:"version"`
	Restart bool `json:"restart"`
	Hub     bool `json:"hub,omitempty"`
}

// Allowed answers a dry run whose command passed every check before its
// start. Rule is the command of the rule that allows it; Dir is the rule's
// fixed directory, the command's working directory, and is omitted when
// the command would run in the mirrored directory. Secrets are the names
// of the secrets the rule would inject, omitted when there are none; a
// client that predates them ignores the field. Approval is ScopeStanding
// or ScopeSession when a standing or session approval lets the command
// through, which runs it as the rule that refused it would (Dir,
// Secrets). Mounts are the mount requirements of every rule that starts
// the command, the allowing rule's and those of shorter rules, in the order
// the daemon reports them, omitted when there are none; a client that
// predates them ignores the field. Warning is described on Credit.
type Allowed struct {
	Rule     string             `json:"rule"`
	Dir      string             `json:"dir,omitempty"`
	Secrets  []string           `json:"secrets,omitempty"`
	Mounts   []MountRequirement `json:"mounts,omitempty"`
	Approval Scope              `json:"approval,omitempty"`
	Warning  string             `json:"warning,omitempty"`
}

// MountRequirement is one mount a rule requires of the container. Path is
// relative to the workspace root, in forward-slash form; Mode is how it has
// to be mounted, as the rules file spells it: "mounted" or "read-only".
// Rule is the command of the rule that declares it, omitted when that is
// the rule that allows the command (Allowed.Rule): the requirements of a
// shorter rule that also start the command name their rule. A client that
// predates Rule ignores it.
type MountRequirement struct {
	Path string `json:"path"`
	Mode string `json:"mode"`
	Rule string `json:"rule,omitempty"`
}

// String describes a, as the dry run and the Rules test report it.
func (a Allowed) String() string {
	s := fmt.Sprintf("allowed by rule %q", a.Rule)
	if a.Approval != "" {
		s = "allowed by a " + string(a.Approval) + " approval"
	}
	if a.Dir != "" {
		s += ", runs in " + a.Dir
	}
	if len(a.Secrets) > 0 {
		s += ", injects secrets: " + strings.Join(a.Secrets, ", ")
	}
	if len(a.Mounts) > 0 {
		reqs := make([]string, len(a.Mounts))
		for i, m := range a.Mounts {
			reqs[i] = m.Path + " " + m.Mode
			if m.Rule != "" {
				reqs[i] += fmt.Sprintf(" (rule %q)", m.Rule)
			}
		}
		s += ", requires mounts: " + strings.Join(reqs, ", ")
	}
	return s
}

// Ask asks the daemon to run a command as Request does and, if the rules
// refuse it, to ask an approval session for an approval. TimeoutMs bounds
// how long it waits for an answer, in milliseconds; 0 is the daemon's
// default. It has a frame type of its own for the reason a dry run has: a
// daemon that predates it rejects the frame type instead of running the
// command.
type Ask struct {
	Request
	TimeoutMs int64 `json:"timeout_ms,omitempty"`
}

// Waiting tells the client that its command waits for a human's answer.
// Reasons are every reason it was refused, the first naming the rule that
// refused it, as a refusal does; Guarded is set when approving it needs a
// second confirmation. Warning is described on Credit.
type Waiting struct {
	Reasons []string `json:"reasons"`
	Guarded bool     `json:"guarded,omitempty"`
	Warning string   `json:"warning,omitempty"`
}

// String is the line the client prints while its command waits.
func (w Waiting) String() string {
	s := "waiting for approval on the host"
	if w.Guarded {
		s += " (guarded)"
	}
	return s + ": " + strings.Join(w.Reasons, "; ")
}

// Scope is how far an approval reaches.
type Scope string

// Scopes of an approval.
const (
	ScopeOnce     Scope = "once"     // this request only
	ScopeSession  Scope = "session"  // a session approval: until the session that granted it stops serving
	ScopeStanding Scope = "standing" // a standing approval: until hostrunner stops for this devcontainer
	ScopeRule     Scope = "rule"     // a rule added to the rules file
)

// scopeReach is what an approval of each scope reaches, as the client
// says it; its keys are the scopes there are.
var scopeReach = map[Scope]string{
	ScopeOnce:     "this request only",
	ScopeSession:  "session (until the approval session ends)",
	ScopeStanding: "standing (until hostrunner stops for this devcontainer)",
	ScopeRule:     "rule added",
}

// Valid reports whether s is a scope of an approval.
func (s Scope) Valid() bool {
	_, ok := scopeReach[s]
	return ok
}

// Approved tells the client that a human approved its command, which the
// ordinary run stream (FrameStdinCredit, output, FrameExit) then follows.
type Approved struct {
	Scope Scope `json:"scope"`
}

// String is the line the client prints before the approved command runs.
func (a Approved) String() string {
	reach, ok := scopeReach[a.Scope]
	if !ok {
		reach = string(a.Scope)
	}
	return "approved on the host: " + reach
}

// ApprovalSuffix makes a runtime directory's path into its daemon's
// approval socket: it lies beside the runtime directory, which the
// container mounts, not in it.
const ApprovalSuffix = ".approval.sock"

// ApprovalVersion is the version of the approval socket's protocol, which
// the session and the daemon exchange in Hello and DaemonInfo. A session
// serves only a daemon of its own version.
const ApprovalVersion = 1

// Serve asks the daemon to be served by the session; TakeOver replaces
// the session that serves it, which is told so (FrameTakenOver) and whose
// waiting requests pass to the new one with the rest of their limit. A
// hub (see Relay) answers a take over with FrameMoved (Moved) instead of
// FrameServing: it stops accepting on the approval socket and hands the
// socket, still listening, to the new session (Moved.Listener), which is
// to serve it with a hub of its own, and tells its request processes to
// move there with their waiting requests.
// Notices says the session reads FrameRulesReread: an older session takes
// a frame it does not know for an error, so a daemon sends it none. Runs
// says, for the same reason, that it reads the frames of approved runs
// (FrameRunStarted, FrameRunOutput, FrameRunEnded), which a daemon with
// DaemonInfo.Runs then sends it. MountCheck says, for the same reason,
// that it reads FrameMountCheckFailed, RulesNotAllowed that it reads
// FrameRulesNotAllowed, and Warnings that it reads FrameDaemonWarning.
type Serve struct {
	TakeOver        bool `json:"take_over,omitempty"`
	Notices         bool `json:"notices,omitempty"`
	Runs            bool `json:"runs,omitempty"`
	MountCheck      bool `json:"mount_check,omitempty"`
	RulesNotAllowed bool `json:"rules_not_allowed,omitempty"`
	Warnings        bool `json:"warnings,omitempty"`
}

// RunStarted tells the session serving the daemon that an approved run
// began: Run, the daemon's number for it, names it in the run's later
// frames; Argv ran from the container directory Cwd, let through by
// Approval, the scope of the answer to request Request, which the session
// is told it took with FrameAnswered, perhaps after this frame. A repeat
// a standing or session approval let through without asking has Request
// 0 and that approval's kind, ScopeStanding or ScopeSession. A run that
// does not start after all ends at once, with RunEnded.Error. Earlier
// says the run started before the session served the daemon: the daemon
// announces each run still going as the session starts serving it,
// right after FrameServing, and the run's output from then on and its
// end follow; the answer to its request, if any, went to another
// session, or to an earlier connection of this one. ElapsedMs, with
// Earlier, is how long the run had gone when the daemon announced it.
type RunStarted struct {
	Run       uint64   `json:"run"`
	Argv      []string `json:"argv"`
	Cwd       string   `json:"cwd"`
	Approval  Scope    `json:"approval"`
	Request   uint64   `json:"request,omitempty"`
	Earlier   bool     `json:"earlier,omitempty"`
	ElapsedMs int64    `json:"elapsed_ms,omitempty"`
}

// Repeat reports whether m is the start of a repeat, a run a standing or
// session approval let through without asking: one with Request 0.
func (m RunStarted) Repeat() bool {
	return m.Request == 0
}

// RunOutput is a chunk of approved run Run's output, as the container
// gets it, after the mask of the rule's secrets: of its stderr with
// Stderr, of its stdout otherwise.
type RunOutput struct {
	Run    uint64 `json:"run"`
	Stderr bool   `json:"stderr,omitempty"`
	Data   []byte `json:"data"`
}

// RunEnded tells the session that approved run Run ended: it exited with
// Code; or it never started, Error saying why as the client is told; or
// it was cancelled, Cancelled saying why. DurationMs is how long it took
// since its RunStarted, in milliseconds; Dropped counts the bytes of its
// output the session was not sent because it fell behind.
type RunEnded struct {
	Run        uint64       `json:"run"`
	Code       int          `json:"code"`
	Error      string       `json:"error,omitempty"`
	Cancelled  CancelReason `json:"cancelled,omitempty"`
	DurationMs int64        `json:"duration_ms"`
	Dropped    int64        `json:"dropped,omitempty"`
}

// CancelReason is why an approved run was cancelled, as RunEnded gives it.
type CancelReason string

// Reasons an approved run is cancelled.
const (
	CancelledClientGone CancelReason = "client gone"     // its client went away
	CancelledStopping   CancelReason = "daemon stopping" // the daemon stopped or stepped aside
)

// RulesReread tells the session serving the daemon that the daemon found
// its rules file changed: it now serves the rules of Digest, or Error says
// why it kept its old ones.
type RulesReread struct {
	Digest string `json:"digest,omitempty"`
	Error  string `json:"error,omitempty"`
}

// RulesNotAllowed tells the session serving the daemon that the rules
// file, or with Settings the rules or the daemon settings (a change
// `hostrunner up` reported in its arm, see ArmNotAllowed, with settings
// other than the daemon's), changed to content of Digest that is not
// allowed, or with NotChecked whose allow cannot be checked, so the
// daemon keeps the old ones. Text says so, as hostrun's warning does.
type RulesNotAllowed struct {
	Digest     string `json:"digest"`
	Settings   bool   `json:"settings,omitempty"`
	NotChecked bool   `json:"not_checked,omitempty"`
}

// AllowCommand is the command a human on the host runs to allow the
// rules and the daemon settings of a workspace.
const AllowCommand = "hostrunner allow"

// Text says that the rules file, or the rules or the daemon settings,
// changed to content of n.Digest, but the change is not allowed, or its
// allow cannot be checked, so the daemon keeps the old ones, and what a
// human on the host does about it: runs hostrunner allow, or looks at the
// daemon log. It defines the texts of all four variants, which the
// daemon's warning to hostrun (the Warning fields) and the approval
// session both give.
func (n RulesNotAllowed) Text() string {
	subject, kept := "the rules file", "rules"
	if n.Settings {
		subject, kept = "the rules or the daemon settings", "ones"
	}
	cause, remedy := "the change is not allowed", "runs "+AllowCommand+" to allow it"
	if n.NotChecked {
		cause, remedy = "its allow cannot be checked", "looks at the daemon log"
	}
	return subject + " changed (digest " + n.Digest + "), but " + cause + ", so the daemon keeps the old " + kept + "; a human on the host " + remedy
}

// MountCheckFailed tells the session serving the daemon that the check of
// the mounts of the container the daemon attached to failed: Error says
// why, in host terms (it may name host paths). Rule is empty for a failure
// that makes the daemon refuse every command until a later check passes;
// for a failed mount requirement of a rule, or mount requirements the
// daemon cannot check, it is that rule's command, and the daemon refuses
// only the commands of that rule until a later check of them passes, Error
// then not naming the rule. A session that predates Rule ignores it.
//
// A request process sends it to its hub on a relay (see Relay) too, with
// the fields below, which a hub never sends its session. Key is the path
// and reason of the failure, by which the hub tells its session of each
// failure once, as a daemon tells it of its own. Attach marks the failure
// of the check the request process made as it attached, before its
// request, which the hub keeps as its own (DaemonInfo.MountCheckFailed),
// as a daemon keeps that of its attach. The request process sends it on
// every relay it opens, the one to the next hub after a move (FrameMoved)
// too, which starts with no result of its own.
type MountCheckFailed struct {
	Error  string           `json:"error"`
	Rule   string           `json:"rule,omitempty"`
	Key    *MountFailureKey `json:"key,omitempty"`
	Attach bool             `json:"attach,omitempty"`
}

// MountFailureKey is the path and reason of a failed mount check: two
// failures with the same key, and the same MountCheckFailed.Rule, are the
// same failure, whatever else their Error says. Reason is why the check
// failed (e.g. "writable"); Container and Name, the failing container's ID
// and name, when the failure names one; ContainerPath, where in the
// container the check failed, when it fails at a path.
type MountFailureKey struct {
	Reason        string `json:"reason"`
	Container     string `json:"container,omitempty"`
	Name          string `json:"name,omitempty"`
	ContainerPath string `json:"container_path,omitempty"`
}

// MountCheckPassed tells a hub, on a relay, that a stage of a mount check
// a request process made passed: that of its mount requirements of rule
// Rule, or, when Rule is empty, that of the protected paths; with Attach,
// the check it made as it attached, which the hub keeps as its own, as
// MountCheckFailed.Attach. After it, the hub tells its session of a
// failure of that stage again, as a daemon does after a check passed.
type MountCheckPassed struct {
	Rule   string `json:"rule,omitempty"`
	Attach bool   `json:"attach,omitempty"`
}

// DaemonWarning tells the session serving the daemon of a warning about
// the daemon's containers that the daemon logged: Text is the warning as
// the log gives it.
type DaemonWarning struct {
	Text string `json:"text"`
}

// ServedRefusal is the message of the error a daemon refuses Serve with
// when another session serves it and Serve does not take it over.
const ServedRefusal = "another approval session serves this daemon"

// Hello opens a session's connection to an approval socket.
type Hello struct {
	Version int `json:"version"`
}

// DaemonInfo answers Hello: the daemon's approval protocol version, its
// workspace on the host and in the container, the rules file it loaded
// and the digest of the rules it serves (empty when it never rereads
// them), whether a session serves it, whether it accepts FrameRunning
// and FrameStop, and whether it saw its armed container stopped: it is
// attached and the last runtime answer showed that container gone, so it
// counts the grace before it exits; not while waiting for the container
// (after an arm, during a rebuild) or while it runs.
// A daemon with Stops accepts those frames whatever the Hello version,
// so a daemon of any version can be stopped. Older daemons report
// neither Stops nor ContainerStopped and are stopped by signal:
// ContainerStopped means something only when Stops is set.
// Rereads says the daemon rereads its rules file by itself once it
// changes, NoReread that it does not (`serve --no-reread`):
// a daemon older than both reports neither, so a session asks before
// having it reread a file changed by hand, and `hostrunner restart`
// names no change of rereading.
// BuildVersion is the build version of the daemon's hostrunner, as
// `hostrunner version` prints it, apart from the approval protocol
// version: a daemon older than the field reports none, which reads as an
// unknown version. An older session ignores it.
// Runs says the daemon sends the frames of approved runs to a session
// that asks for them (Serve.Runs); a daemon older than the field reports
// it not, and a session then gets no run output.
// MountCheckFailed is why the check of the armed container's mounts
// failed, when it has, as the session says Hello: the daemon refuses
// every command until a later check passes (see FrameMountCheckFailed);
// a failed mount requirement of one rule, which refuses only that rule's
// commands, is told with FrameMountCheckFailed alone, never here; a
// daemon older than the field, or one that does not check, reports none,
// and an older session ignores it.
// Settings are the daemon settings the daemon runs with that the allow
// covers, keyed by their names as an arm carries them
// (settings.Settings.AllowedSettings: ArmSettings without the process), so
// that `hostrunner up` can tell whether what it serves is allowed; a daemon
// older than the field reports none, and an older session ignores it.
// Process is the kind of process the daemon actually runs in, "own" or
// "shared", or "per-request" for a request process (the values of
// settings.Process; not the process setting, which may name another); a
// daemon older than the field reports none, and an older session ignores
// it.
// Warnings are the texts of the warnings about the daemon's containers
// that hold now, those of its latest arm, as the daemon logged them, for
// a session that starts serving after they were sent (see
// FrameDaemonWarning); a daemon older than the field, or one that warns
// of nothing, reports none, and an older session ignores it.
// Hub means the answer is not a daemon's but that of the hub of an
// approval session listening on the approval socket of an activation
// socket (ADR 0014), which a session serves as a daemon but which serves
// no container, so that `hostrunner up` does not take it for a daemon
// serving allowed rules; a daemon leaves it out, and an older session or
// `up` ignores it (see Armed.Hub).
type DaemonInfo struct {
	Version            int               `json:"version"`
	Workspace          string            `json:"workspace"`
	ContainerWorkspace string            `json:"container_workspace"`
	RulesFile          string            `json:"rules_file"`
	RulesDigest        string            `json:"rules_digest,omitempty"`
	Served             bool              `json:"served,omitempty"`
	Stops              bool              `json:"stops,omitempty"`
	ContainerStopped   bool              `json:"container_stopped,omitempty"`
	Rereads            bool              `json:"rereads,omitempty"`
	NoReread           bool              `json:"no_reread,omitempty"`
	BuildVersion       string            `json:"build_version,omitempty"`
	Runs               bool              `json:"runs,omitempty"`
	Settings           map[string]string `json:"settings,omitempty"`
	MountCheckFailed   string            `json:"mount_check_failed,omitempty"`
	Process            string            `json:"process,omitempty"`
	Warnings           []string          `json:"warnings,omitempty"`
	Hub                bool              `json:"hub,omitempty"`
}

// RunningList answers FrameRunning: the commands the daemon runs, and
// how many standing and session approvals end with it.
type RunningList struct {
	Commands []RunningCommand `json:"commands"`
	Standing int              `json:"standing"`
	Session  int              `json:"session"`
}

// RunningCommand is a command the daemon runs: Argv, started from the
// container directory Cwd.
type RunningCommand struct {
	Argv []string `json:"argv"`
	Cwd  string   `json:"cwd"`
}

// Stop asks the daemon to stop: it kills its running commands, or with
// Drain takes no new requests and exits once they have finished. On the
// connection of a draining daemon, a Stop without Drain kills what still
// runs; it gets no second FrameStopping. Closing the connection does not
// cancel a stop FrameStopping has confirmed.
type Stop struct {
	Drain bool `json:"drain,omitempty"`
}

// ApprovalRequest is a command waiting for the serving session's answer.
// ID names it in the Answer; Cwd is the container directory; Reasons are
// as in Waiting, each also naming the kind of list that gave it where that
// matters; Guards are the guarded reasons, one line each ("explicitly
// denied: …"), empty unless approving it needs a second confirmation;
// TimeoutMs is the time left to answer it, in milliseconds. HubID is set
// only by a request process that sends a hub a request again after the
// hub before moved (FrameMoved; see Relay): the number that hub gave it
// (Enqueued.HubID), which the next hub keeps as its own.
type ApprovalRequest struct {
	ID        uint64   `json:"id"`
	Argv      []string `json:"argv"`
	Cwd       string   `json:"cwd"`
	Reasons   []string `json:"reasons"`
	Guards    []string `json:"guards,omitempty"`
	TimeoutMs int64    `json:"timeout_ms"`
	HubID     uint64   `json:"hub_id,omitempty"`
}

// Answer is the human's answer to the approval request ID: an approval of
// Scope, or a refusal when Scope is empty, with Note for the agent.
type Answer struct {
	ID    uint64 `json:"id"`
	Scope Scope  `json:"scope,omitempty"`
	Note  string `json:"note,omitempty"`
}

// Answered tells the session whether the daemon took its Answer to ID;
// Error says why not (the session does not serve the daemon; the scope
// is unknown; the request is unknown, answered, withdrawn or expired).
// Ended is the Withdrawn reason of a request that ended as the answer came,
// when the daemon has not finished telling the session of it, so the
// session reports the end whichever frame comes first.
type Answered struct {
	ID    uint64    `json:"id"`
	Error string    `json:"error,omitempty"`
	Ended EndReason `json:"ended,omitempty"`
}

// StandingList answers FrameStanding with the daemon's standing and
// session approvals, oldest first, or Error, why they are not listed.
type StandingList struct {
	Approvals []Standing `json:"approvals"`
	Error     string     `json:"error,omitempty"`
}

// Standing is a standing approval, or a session approval when Session is
// set: N, its number, lets Argv through from the container directory Cwd;
// Guarded says it was granted for a guarded refusal.
type Standing struct {
	N       uint64   `json:"n"`
	Argv    []string `json:"argv"`
	Cwd     string   `json:"cwd"`
	Guarded bool     `json:"guarded,omitempty"`
	Session bool     `json:"session,omitempty"`
}

// Revoke asks the daemon to revoke standing or session approval N.
type Revoke struct {
	N uint64 `json:"n"`
}

// Revoked answers Revoke; Error says why N was not revoked.
type Revoked struct {
	N     uint64 `json:"n"`
	Error string `json:"error,omitempty"`
}

// Reread asks the daemon to reread its rules file, into which the session
// has written Rule, the command of a rule it added or widened (Edited: by
// the human, in an editor), leaving the file with Digest; ID is the
// request the rule was added for. Without Rule, the file was changed by
// hand, and the human agreed to have it reread before a rule is proposed;
// Digest is that of the file the session read. The daemon keeps its rules
// when the file it rereads has another digest: an edit nobody reviewed
// waits for the next start. WrittenOver is the digest of the file Rule
// was written over: the daemon allows the content of a Rule it checks the
// allow of (see daemon.WithAllowed) if it allowed that file.
type Reread struct {
	Rule        string `json:"rule,omitempty"`
	Edited      bool   `json:"edited,omitempty"`
	Digest      string `json:"digest"`
	WrittenOver string `json:"written_over,omitempty"`
	ID          uint64 `json:"id,omitempty"`
}

// RereadResult answers Reread: Digest identifies the rules the daemon now
// serves, or Error says why it kept its old ones. RunsOnce says why the
// daemon's checks still refuse request ID under the new rules (a rule
// edited by hand that a later check refuses), so it runs approved once.
type RereadResult struct {
	Digest   string `json:"digest,omitempty"`
	Error    string `json:"error,omitempty"`
	RunsOnce string `json:"runs_once,omitempty"`
}

// Withdrawn tells the session that request ID ended unanswered, for
// Reason: WithdrawnByClient or WithdrawnExpired. It takes no answer any
// more.
type Withdrawn struct {
	ID     uint64    `json:"id"`
	Reason EndReason `json:"reason"`
}

// EndReason is why a request ended unanswered, as Withdrawn and Answered
// give it.
type EndReason string

// Reasons a request ends unanswered that the session is told.
const (
	WithdrawnByClient   EndReason = "withdrawn"                     // the client went away
	WithdrawnExpired    EndReason = "expired"                       // its limit ran out
	WithdrawnStopping   EndReason = "ended: the daemon is stopping" // the daemon drains; a session that predates it shows the text as is
	WithdrawnMountCheck EndReason = "ended: the mount check failed" // the check of the armed container's mounts failed; likewise
)

// Relay opens a request process's connection to the approval socket of
// its runtime directory, where, with an activation socket, the hub of an
// approval session listens: a daemon.Server that serves no container,
// only the session's approvals. The hub answers FrameHeld, and from then
// on it is to the request process what a session serving it is to a
// daemon: the request process sends it the frames a daemon sends the
// session serving it (FrameApprovalRequest, FrameWithdrawn, …), naming
// its requests by its own ids, and the hub, which forwards each to its
// own session as its own request, acknowledges each with FrameEnqueued
// once it showed it, or with FrameUnanswered when it cannot, as a daemon
// refuses it at once, and then sends back FrameAnswer once the human
// answered, or FrameUnanswered once the request ended unanswered at the
// hub. Version is ApprovalVersion; the hub refuses another with
// FrameError. Deadline is when the request process stops waiting for
// FrameHeld: a hub that no session has served yet holds its answer until
// its first session serves it, but answers by then (see Held); a zero
// Deadline is answered at once.
type Relay struct {
	Version  int       `json:"version"`
	Deadline time.Time `json:"deadline,omitzero"`
}

// Held answers Relay with the standing and session approvals the hub
// holds, which let commands through in the request process as a daemon's
// do until the hub tells it one is revoked (FrameHeldRevoked), the
// session approvals until the hub moves (FrameMoved), and whether a session
// serves the hub (Served): only then does a refusal hint at --ask. A hub that
// no session has served yet, as it starts or takes the approval socket over,
// holds Held until its first session serves it, then answers Served; should
// none serve it before the request process stops waiting (Relay.Deadline), it
// answers in time, not Served. Once a session has served it, a hub answers at
// once. MountChecks says that the hub takes the results
// of the request process's mount checks (FrameMountCheckFailed, with its
// relay fields, and FrameMountCheckPassed): a hub that predates it refuses
// those frames and ends the relay, so a request process sends it none.
type Held struct {
	Approvals   []HeldApproval `json:"approvals"`
	Served      bool           `json:"served"`
	MountChecks bool           `json:"mount_checks,omitempty"`
}

// HeldApproval is a standing or session approval and the path failures
// it passes as given: those the human saw when granting it.
type HeldApproval struct {
	Standing
	Passes []PathPass `json:"passes,omitempty"`
}

// HeldRevoked tells a request process (FrameHeldRevoked) that the hub's
// session revoked approval N, by the number the hub gave it in Held
// (Standing.N): the request process holds it no more, so that no request
// it decides from then on is let through by it, as none is in the hub. A
// command it let through before keeps running. The hub tells every relay
// it took, whether or not its Held carried N: a relay taken as N was
// revoked may have been answered with it. A hub sends it on no relay
// after FrameMoved.
type HeldRevoked struct {
	N uint64 `json:"n"`
}

// PathPass is a path failure an approval passes as given: the argument at
// argv index Index, failing its path check for Message.
type PathPass struct {
	Index   int    `json:"index"`
	Message string `json:"message"`
}

// Enqueued tells a request process that the hub showed its request ID to
// the hub's session as the hub's request HubID, the number the human and
// the hub's log know it by, and the request process's log names it by.
type Enqueued struct {
	ID    uint64 `json:"id"`
	HubID uint64 `json:"hub_id"`
}

// Moved tells the session that took over a hub's session (FrameMoved)
// the last request number the hub gave, LastRequest: the session's own
// hub numbers its new requests after it, and keeps the numbers of the
// requests the request processes send it again (ApprovalRequest.HubID),
// so a request keeps its number across the move. Listener says that the
// hub hands its approval socket over, still listening, so that the
// session's hub serves it rather than listening anew: right after the
// frame the hub sends one byte carrying the socket's descriptor
// (SCM_RIGHTS), which the session reads with transport.ReceiveListener
// before anything else on the connection. Without it the hub has closed
// and removed the socket, and the session listens there anew.
type Moved struct {
	LastRequest uint64 `json:"last_request"`
	Listener    bool   `json:"listener,omitempty"`
}

// Grant asks the hub to grant a standing or session approval, as Kind
// says, of Argv from the container directory Cwd, guarded or not, passing
// as given the path failures Passes: the request process sends it once
// the command the human approved with that answer, the hub's request
// Request, passed every check, right before it starts, as a daemon grants
// one then. The hub answers nothing: a session approval belongs to the
// session serving the hub, and none is granted while none serves.
type Grant struct {
	Request uint64     `json:"request"`
	Argv    []string   `json:"argv"`
	Cwd     string     `json:"cwd"`
	Guarded bool       `json:"guarded,omitempty"`
	Passes  []PathPass `json:"passes,omitempty"`
	Kind    Scope      `json:"kind"`
}

// Unanswered tells a request process that the hub ended its request ID
// unanswered, for Reason; it takes no answer any more.
type Unanswered struct {
	ID     uint64           `json:"id"`
	Reason UnansweredReason `json:"reason"`
}

// UnansweredReason is why the hub ended a request unanswered, as
// Unanswered gives it: the request process refuses its client as a daemon
// does for that reason.
type UnansweredReason string

// Reasons the hub ends a request unanswered.
const (
	UnansweredNoSession   UnansweredReason = "no session"   // no session serves the hub
	UnansweredTooLarge    UnansweredReason = "too large"    // the request exceeds a frame
	UnansweredSessionLeft UnansweredReason = "session left" // the session serving the hub left
	UnansweredStopping    UnansweredReason = "stopping"     // the hub stops
)

// SharedVersion is the version of the control socket's protocol, which
// `hostrunner up` sends in AddDaemon. The shared process refuses a request
// of any other version.
const SharedVersion = 1

// AddDaemon asks a shared process to add a daemon. Args are the arguments
// of `hostrunner serve` for that daemon, without the word serve; Env is the
// environment, in os.Environ's form, of the `hostrunner up` that sends it,
// which the daemon resolves its settings with and runs its commands with,
// not the process's. The process answers FrameDaemonAdded once it started
// the daemon, maybe before the daemon listens: up then waits until it
// follows its arm; FrameEnding when its end is decided and it added
// nothing.
type AddDaemon struct {
	Version int      `json:"version"`
	Args    []string `json:"args"`
	Env     []string `json:"env"`
}

// Exit reports the exit code of a command that ran.
type Exit struct {
	Code int `json:"code"`
}

// Error reports that the command could not run. Code is the exit code the
// client must terminate with; Message is shown to the user. Warning is
// described on Credit.
type Error struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
	Warning string `json:"warning,omitempty"`
}

// Credit allows the client to send Bytes more bytes of stdin. Warning is a
// warning the daemon gives the client while the rules file or the daemon
// settings changed but a human on the host has not allowed the change
// (`hostrunner allow`); the client prints it on stderr, at most once per
// call, from the first answer carrying it, without changing the command's
// output or exit code. A daemon puts it in the first answer of an exchange:
// the initial Credit when the command starts, Waiting, Allowed or Error.
// An older client ignores the field; an older daemon sends none.
type Credit struct {
	Bytes   int    `json:"bytes"`
	Warning string `json:"warning,omitempty"`
}

const headerSize = 5

// WriteFrame encodes f to w with a single Write call, so a frame is never
// split by a failed partial write of a separate header. Concurrent callers
// must still serialize their calls.
func WriteFrame(w io.Writer, f Frame) error {
	buf, err := EncodeFrame(f)
	if err != nil {
		return err
	}
	_, err = w.Write(buf)
	return err
}

// EncodeFrame returns f as WriteFrame writes it, for a writer that must
// know how much of a frame went out.
func EncodeFrame(f Frame) ([]byte, error) {
	if len(f.Payload) > MaxPayload {
		return nil, ErrPayloadTooLarge
	}
	buf := make([]byte, headerSize+len(f.Payload))
	buf[0] = byte(f.Type)
	binary.BigEndian.PutUint32(buf[1:headerSize], uint32(len(f.Payload)))
	copy(buf[headerSize:], f.Payload)
	return buf, nil
}

// EncodeJSON returns v as a frame of type t, as WriteJSON writes it.
func EncodeJSON(t FrameType, v any) ([]byte, error) {
	payload, err := json.Marshal(v)
	if err != nil {
		return nil, fmt.Errorf("protocol: encode %T: %w", v, err)
	}
	return EncodeFrame(Frame{Type: t, Payload: payload})
}

// ReadFrame decodes the next frame from r. It returns io.EOF when r ends
// cleanly between frames and io.ErrUnexpectedEOF when it ends mid-frame.
func ReadFrame(r io.Reader) (Frame, error) {
	var header [headerSize]byte
	if _, err := io.ReadFull(r, header[:]); err != nil {
		return Frame{}, err
	}
	t := FrameType(header[0])
	if t < FrameRequest || t > lastFrameType {
		return Frame{}, fmt.Errorf("%w: %d", ErrUnknownFrameType, header[0])
	}
	n := binary.BigEndian.Uint32(header[1:])
	if n > MaxPayload {
		return Frame{}, ErrPayloadTooLarge
	}
	payload := make([]byte, n)
	if _, err := io.ReadFull(r, payload); err != nil {
		if errors.Is(err, io.EOF) {
			err = io.ErrUnexpectedEOF
		}
		return Frame{}, err
	}
	return Frame{Type: t, Payload: payload}, nil
}

// WriteJSON marshals v and writes it as a frame of type t.
func WriteJSON(w io.Writer, t FrameType, v any) error {
	buf, err := EncodeJSON(t, v)
	if err != nil {
		return err
	}
	_, err = w.Write(buf)
	return err
}

// DecodesLosslessly reports whether the JSON payload decodes without loss:
// encoding/json replaces bytes that are not valid UTF-8, and \u escapes
// of UTF-16 surrogates that are not a high-low pair, with U+FFFD rather
// than failing, so a request holding either would decode to other
// strings than its sender wrote.
func DecodesLosslessly(payload []byte) bool {
	if !utf8.Valid(payload) {
		return false
	}
	// A backslash appears in JSON only inside a string, where it starts an
	// escape; every escape but \uXXXX is two bytes long.
	for i := 0; i < len(payload); i++ {
		if payload[i] != '\\' {
			continue
		}
		r, ok := uEscape(payload[i:])
		if !ok {
			i++ // the escaped character, '\\' included
			continue
		}
		i += 5 // the rest of the escape
		switch {
		case utf16.IsSurrogate(r) && r < 0xdc00: // high: a low one must follow
			low, ok := uEscape(payload[i+1:])
			if !ok || utf16.DecodeRune(r, low) == utf8.RuneError {
				return false
			}
			i += 6
		case utf16.IsSurrogate(r): // low, with no high one before it
			return false
		}
	}
	return true
}

// uEscape returns the code unit of the \uXXXX escape b starts with, if it
// starts with one.
func uEscape(b []byte) (rune, bool) {
	if len(b) < 6 || b[0] != '\\' || b[1] != 'u' {
		return 0, false
	}
	n, err := strconv.ParseUint(string(b[2:6]), 16, 16)
	if err != nil {
		return 0, false
	}
	return rune(n), true
}

// DecodeJSON unmarshals f's payload into v.
func DecodeJSON(f Frame, v any) error {
	if err := json.Unmarshal(f.Payload, v); err != nil {
		return fmt.Errorf("protocol: decode %T: %w", v, err)
	}
	return nil
}
