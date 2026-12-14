package daemon

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/kravlab/hostrunner/internal/mountcheck"
	"github.com/kravlab/hostrunner/internal/protocol"
	"github.com/kravlab/hostrunner/internal/rules"
	"github.com/kravlab/hostrunner/internal/watch"
)

// Messages of the refusals of the mount check, for the client: they name
// container paths only, and the failing container by its name or ID,
// never by its config file. Those of a failed check end with mountOffForm.
// A form that names the failing container takes it first, as
// mountFailureKey.subject words it, "the container" when the failure
// names none.
const (
	mountPendingMessage         = "the mount check has not run yet: the daemon has not attached to the container; retry"
	mountUnreadableMessageForm  = "the daemon cannot read the mounts of %s to check them: every command is refused"
	mountUncheckableMessageForm = "the daemon cannot check the mounts of %s: every command is refused"
	mountWritableMessageForm    = "%s can write %s, so it could change the daemon's configuration: every command is refused until it is mounted read-only"
	mountReachableMessageForm   = "%s can reach %s, which holds the files the request process runs with (its environment, arm record, rules copy): every command is refused until no mount reaches it"
	// Of a failed mount requirement: the container, the container path,
	// then the rule.
	mountNotMountedMessageForm  = "%s does not have %s as a mount point of its own, which rule %q requires: the command is refused until it is mounted"
	mountNotReadOnlyMessageForm = "%s can write %s, which rule %q requires to be read-only: the command is refused until it is mounted read-only"
	// Of any other failure of the requirements stage: the container, then
	// the rule.
	mountRequirementUncheckableMessageForm = "the daemon cannot check the mounts of %s that rule %q requires: the command is refused"
)

// mountOffForm ends the refusals of a failed mount check with how a human
// on the host turns the check off (the hint WithMountCheck is given) for a
// devcontainer that cannot mount its configuration read-only: the
// container itself cannot.
const mountOffForm = "; a human on the host can turn the mount check off: %s"

// mountSeveralConfigsNote comes right before mountOffForm in the refusals
// of a failed mount check while the warning that the armed containers
// belong to more than one devcontainer config holds
// (watch.WarningSeveralConfigs): the failing container may be one the daemon
// should not serve, and `hostrunner up` can select one config.
const mountSeveralConfigsNote = "; another devcontainer config's container is armed: --config-file or --devcontainer-id on hostrunner up selects one config"

// ErrMountCheckPending is why a command is refused before the first mount
// check of the latest arm; the per-request check of WithMountCheck returns
// it when it cannot run yet, before the latest arm has attached.
var ErrMountCheckPending = errors.New("mount check pending: the daemon has not attached to the container yet")

// MountCheck is the per-request mount check of WithMountCheck, made in two
// stages on one reading of the live mount tables of the armed containers,
// so that the daemon knows which stage failed. The protected-path stage is
// the call itself: it reads the tables and checks the protected paths on
// them, and its error refuses every command. When it passes it returns the
// requirements stage, which checks the mount requirements of the rules
// that start the request on the same tables, and whose error refuses only
// the commands of the rule that declares the requirement that failed. The
// requirements stage it returns with a nil error is never nil: the daemon
// calls it without a check, so a nil one is a programming error.
type MountCheck func(ctx context.Context) (MountRequirementsCheck, error)

// MountRequirementsCheck is the requirements stage of a MountCheck: it
// returns nil when the containers meet every one of reqs, the mount
// requirements one rule of a request declares (the part of
// rules.Allowed.Mounts that names that rule), or why they do not. The
// daemon calls it once per rule that declares requirements, in the order
// of their first requirement.
type MountRequirementsCheck func(reqs []rules.MountRequirement) error

// ruleRequirements are the mount requirements of one rule, reqs, which
// the per-request mount check checks for a request besides the protected
// paths, and rule, the command of the rule that declares them, for the
// refusals and notices that name it: a failed requirement refuses the
// commands of that rule, which are those it starts, whichever rule
// selects the request. A request has those of every rule that starts it,
// from one policy, the rules.Allowed that holds them (see
// requirementsByRule).
type ruleRequirements struct {
	rule string
	reqs []rules.MountRequirement
}

// requirementsByRule groups reqs, the mount requirements of every rule
// that starts a request (rules.Allowed.Mounts), by the rule that declares
// each (rules.MountRequirement.Rule), in the order the first requirement
// of each rule comes in reqs, which keeps its own order; nil for none.
func requirementsByRule(reqs []rules.MountRequirement) []ruleRequirements {
	var groups []ruleRequirements
	for _, req := range reqs {
		i := slices.IndexFunc(groups, func(g ruleRequirements) bool { return g.rule == req.Rule })
		if i < 0 {
			groups = append(groups, ruleRequirements{rule: req.Rule})
			i = len(groups) - 1
		}
		groups[i].reqs = append(groups[i].reqs, req)
	}
	return groups
}

// ruleResult is the result of the requirements stage of a live check for
// one rule: err, why the mount requirements of rule are not met, or nil
// when they are (see mountState.requestRefusal).
type ruleResult struct {
	rule string
	err  error
}

// mountChecker is what the Server does about the mount check: mountState
// when WithMountCheck turned the check on, noMountCheck, which does
// nothing and refuses nothing, otherwise. New picks one, so the entry
// points do not each ask whether the check is on.
type mountChecker interface {
	// rearmed puts the check back to pending for the arm at armedAt (see
	// Server.MountRearmed).
	rearmed(armedAt time.Time)
	// checked records err, the result of the check for the arm at armedAt
	// (see Server.MountChecked).
	checked(armedAt time.Time, err error)
	// failure returns why the latest check failed, and the count of failed
	// checks so far (see mountState.failure).
	failure() (text string, failures uint64)
	// refusal returns the refusal of every run, dry run and --ask by the
	// attach-time state, while the check of the latest arm has not passed,
	// or nil, its message worded for a request from who (see
	// mountState.refusal).
	refusal(who requester) *refusal
	// requestRefusal returns the refusal of a run, dry run or --ask from
	// who by the per-request check: that of the attach-time state, then
	// that of the live check made for the request now, with rrs, the
	// requirements of every rule that starts it, or nil (see
	// mountState.requestRefusal).
	requestRefusal(ctx context.Context, who requester, rrs []ruleRequirements) *refusal
	// recheck ends the request id, r, just enqueued from who, for a failed
	// check of the attach-time state (see mountState.recheck).
	recheck(id uint64, r *approvalRequest, who requester) (outcome, bool)
	// holdReports makes the report of a failed check to a session wait for
	// the caller (see mountState.reporting), until the returned function is
	// called.
	holdReports() (release func())
	// relayAttach tells the hub a request process relays through, each time
	// it joins one, the result of the attach-time check (see
	// mountState.relayAttach).
	relayAttach()
}

// noMountCheck is the mountChecker of a Server that does not check the
// mounts (see WithMountCheck): every check passes unseen. Its methods do
// nothing: the result of a check is dropped, none failed and none
// refuses, no request ends for the check, and holding the reports of a
// failed check holds nothing. It has no failure to report and counts no
// failed checks (see mountState.failure).
type noMountCheck struct{}

// rearmed records nothing: with no mount check there is no pending state.
func (noMountCheck) rearmed(time.Time) {}

// checked drops err: no check ran, so there is no result to record.
func (noMountCheck) checked(time.Time, error) {}

// failure reports no failure text and no failed checks.
func (noMountCheck) failure() (string, uint64) { return "", 0 }

// refusal refuses nothing: it returns nil for every requester.
func (noMountCheck) refusal(requester) *refusal { return nil }

// holdReports holds nothing: no failed check is reported, so the returned
// release does nothing.
func (noMountCheck) holdReports() (release func()) { return func() {} }

// recheck ends no request: it reports the outcome as not reached.
func (noMountCheck) recheck(uint64, *approvalRequest, requester) (outcome, bool) {
	return outcome{}, false
}

// requestRefusal checks nothing before a request, the mount requirements
// of its rules included: none is refused.
func (noMountCheck) requestRefusal(context.Context, requester, []ruleRequirements) *refusal {
	return nil
}

// relayAttach tells the hub nothing: no check ran as the request process
// attached.
func (noMountCheck) relayAttach() {}

// mountState is the result of the latest check of the armed container's
// mounts (see WithMountCheck), the mountChecker of a Server that checks
// them.
type mountState struct {
	log       *slog.Logger // the Server's log
	approvals *approvals   // the Server's approval sessions; nil without WithApprovals
	offHint   string       // how a human on the host turns the check off; see WithMountCheck
	// warnings returns the warnings that hold now (see WithWarnings); nil
	// without that option.
	warnings func() []Warning
	// liveCheck is the check made for every request, on the live mount
	// tables, its requirements stage with the mount requirements of each
	// rule that starts the request (see WithMountCheck and requestRefusal).
	liveCheck MountCheck
	// requestsStarted counts the live checks started: each takes the next
	// number as it starts, which orders their results (see
	// requestChecked). A hub, which makes none, counts the results its
	// request processes forward instead, each taking the next number as
	// it arrives (see requestRelayed and attachRelayed).
	requestsStarted atomic.Uint64

	mu sync.Mutex
	// armedAt is the arm the latest is for: that of the latest re-arm
	// (MountRearmed) or result (MountChecked), whichever is later. Neither
	// of an earlier arm changes latest.
	armedAt time.Time
	latest  mountSnapshot

	// reporting makes the report of a failed check to the session serving
	// the daemon (see MountChecked), to a session starting to serve it (see
	// serveSession) and the recheck of an --ask request just enqueued (see
	// recheck) one at a time: a session is told of a failure once, and
	// before it is told of a request ended for it. It also makes the
	// reports of the per-request checks one at a time (see requestChecked).
	reporting sync.Mutex
	// requestFailure is the path and reason of the latest per-request
	// check whose protected-path stage failed, which refuses every
	// command; the zero key once one passed that stage, or before any
	// failed. Guarded by reporting.
	requestFailure recordedFailure
	// ruleFailures are, by rule, the path and reason of the latest failed
	// check of the mount requirements the rule declares, which refuses only
	// its commands; the zero key once a check of a request that has them
	// passed them, none before any was checked. Guarded by reporting.
	ruleFailures map[string]recordedFailure
	// attachFailure is, for a hub, the path and reason of the latest
	// attach-time check one of its request processes forwarded that
	// failed; the zero key once one passed, or before any failed (see
	// attachRelayed). Guarded by reporting.
	attachFailure recordedFailure
}

// recordedFailure is the latest result of one stage of the per-request
// check, for the protected paths or for the requirements of one rule (see
// requestChecked): key, the zero key for a pass, and seq, the number of
// the live check it is of (see requestsStarted).
type recordedFailure struct {
	key mountFailureKey
	seq uint64
}

// mountFailureKind is the reason a mount check failed, as its refusal
// tells it (see failureRefusal).
type mountFailureKind string

// Reasons a mount check fails.
const (
	mountWritable    mountFailureKind = "writable"      // a container can write a protected path (mountcheck.WritableError)
	mountReachable   mountFailureKind = "reachable"     // a container can reach a path the request process reads from (mountcheck.ReachableError)
	mountUnreadable  mountFailureKind = "unreadable"    // a container's mounts cannot be read (mountcheck.UnreadableError)
	mountNotMounted  mountFailureKind = "not mounted"   // a required path is not a mount of its own (mountcheck.NotMountedError)
	mountNotReadOnly mountFailureKind = "not read-only" // a container can write a path required read-only (mountcheck.ReadOnlyRequirementError)
	mountUncheckable mountFailureKind = "uncheckable"   // any other failure of the protected-path stage
	// mountRequirementUncheckable is any other failure of the requirements
	// stage (see MountCheck): a container's mounts that cannot be read or
	// resolved, which names the container, or e.g. a
	// *mountcheck.UnresolvableError for a required path, which names none.
	mountRequirementUncheckable mountFailureKind = "requirement uncheckable"
)

// mountFailureMessages build the message of the refusal of each kind of
// failed mount check from its key and subject, which words the failing
// container (see mountFailureKey.subject); a message that may name none,
// as mountUncheckable, takes "the container" from it.
var mountFailureMessages = map[mountFailureKind]func(key mountFailureKey, subject func() string) string{
	mountWritable: func(key mountFailureKey, subject func() string) string {
		return fmt.Sprintf(mountWritableMessageForm, subject(), key.containerPath)
	},
	mountReachable: func(key mountFailureKey, subject func() string) string {
		return fmt.Sprintf(mountReachableMessageForm, subject(), key.containerPath)
	},
	mountUnreadable: func(_ mountFailureKey, subject func() string) string {
		return fmt.Sprintf(mountUnreadableMessageForm, subject())
	},
	mountUncheckable: func(_ mountFailureKey, subject func() string) string {
		return fmt.Sprintf(mountUncheckableMessageForm, subject())
	},
	mountNotMounted: func(key mountFailureKey, subject func() string) string {
		return fmt.Sprintf(mountNotMountedMessageForm, subject(), key.containerPath, key.rule)
	},
	mountNotReadOnly: func(key mountFailureKey, subject func() string) string {
		return fmt.Sprintf(mountNotReadOnlyMessageForm, subject(), key.containerPath, key.rule)
	},
	mountRequirementUncheckable: func(key mountFailureKey, subject func() string) string {
		return fmt.Sprintf(mountRequirementUncheckableMessageForm, subject(), key.rule)
	},
}

// mountStage is the stage of a mount check a failure is of (see
// MountCheck).
type mountStage int

// Stages of a mount check.
const (
	stageProtected    mountStage = iota // the protected paths, or the attach-time check
	stageRequirements                   // the mount requirements of one rule
)

// mountFailureKey is the path and reason of a failed mount check: two
// failures with the same key are the same failure, whatever else their
// error text says. Its zero value is no failure.
type mountFailureKey struct {
	stage         mountStage
	kind          mountFailureKind
	container     string // the container ID, of a writable, reachable, unreadable or uncheckable container or one failing a mount requirement
	name          string // the name of that container; "" when it has none or the failure names no container
	containerPath string // where in the container a protected path is writable or a path of the request process is reachable, or a mount requirement fails
	// rule is the rule whose mount requirements failed, for a failure of
	// the requirements stage; "" otherwise.
	rule string
}

// subject words the failing container of k as a refusal to a request from
// who names it (see mountFailureMessages): "another container (…)" when
// who is identified as a different armed container, "the container …"
// otherwise, by its name, quoted, or by its ID when it has none. For a key
// that names no container it is "the container", whatever who identifies:
// there is no container to compare it with. It identifies who (see
// requester.container) only for a key that names one.
func (k mountFailureKey) subject(who requester) string {
	if k.container == "" {
		return "the container"
	}
	ref := k.container
	if k.name != "" {
		ref = strconv.Quote(k.name)
	}
	if id, ok := who.container(); ok && id != k.container {
		return "another container (" + ref + ")"
	}
	return "the container " + ref
}

// ofRequirements reports whether k is a failure of the requirements stage
// (see MountCheck), which refuses only the commands of k.rule, rather than
// one that refuses every command.
func (k mountFailureKey) ofRequirements() bool { return k.stage == stageRequirements }

// failureKey returns the key of failure, the error of a failed mount
// check of stage, or the zero key for nil. For stageRequirements, rule is
// the rule whose requirements were checked; for stageProtected, which is
// also the attach-time check, it is "".
func failureKey(failure error, stage mountStage, rule string) mountFailureKey {
	switch {
	case failure == nil:
		return mountFailureKey{}
	case stage == stageRequirements:
		if n, ok := errors.AsType[*mountcheck.NotMountedError](failure); ok {
			return mountFailureKey{
				stage:         stageRequirements,
				kind:          mountNotMounted,
				container:     n.Container,
				name:          n.Name,
				containerPath: n.ContainerPath,
				rule:          rule,
			}
		}
		if r, ok := errors.AsType[*mountcheck.ReadOnlyRequirementError](failure); ok {
			return mountFailureKey{
				stage:         stageRequirements,
				kind:          mountNotReadOnly,
				container:     r.Container,
				name:          r.Name,
				containerPath: r.ContainerPath,
				rule:          rule,
			}
		}
		// A container's unreadable mounts or unresolvable mount source names
		// the container; a required path that cannot be resolved names none.
		if u, ok := errors.AsType[*mountcheck.UnreadableError](failure); ok {
			return mountFailureKey{stage: stageRequirements, kind: mountRequirementUncheckable, container: u.Container, name: u.Name, rule: rule}
		}
		if u, ok := errors.AsType[*mountcheck.UnresolvableError](failure); ok {
			return mountFailureKey{stage: stageRequirements, kind: mountRequirementUncheckable, container: u.Container, name: u.Name, rule: rule}
		}
		return mountFailureKey{stage: stageRequirements, kind: mountRequirementUncheckable, rule: rule}
	}
	if w, ok := errors.AsType[*mountcheck.WritableError](failure); ok {
		return mountFailureKey{kind: mountWritable, container: w.Container, name: w.Name, containerPath: w.ContainerPath}
	}
	if r, ok := errors.AsType[*mountcheck.ReachableError](failure); ok {
		return mountFailureKey{kind: mountReachable, container: r.Container, name: r.Name, containerPath: r.ContainerPath}
	}
	if u, ok := errors.AsType[*mountcheck.UnreadableError](failure); ok {
		return mountFailureKey{kind: mountUnreadable, container: u.Container, name: u.Name}
	}
	if u, ok := errors.AsType[*mountcheck.UnresolvableError](failure); ok {
		// A mount source's names its container; a protected path's none.
		return mountFailureKey{kind: mountUncheckable, container: u.Container, name: u.Name}
	}
	return mountFailureKey{kind: mountUncheckable}
}

// wire returns k, the key of a failure, as a request process forwards it
// to its hub (protocol.MountCheckFailed.Key); its stage and rule go in
// MountCheckFailed.Rule (see relayedKey).
func (k mountFailureKey) wire() *protocol.MountFailureKey {
	return &protocol.MountFailureKey{Reason: string(k.kind), Container: k.container, Name: k.name, ContainerPath: k.containerPath}
}

// relayedKey returns the key of m, a failure a request process forwarded
// to its hub with its key (see wire): of the requirements stage of m.Rule
// when it names one, of the protected paths otherwise.
func relayedKey(m protocol.MountCheckFailed) mountFailureKey {
	key := mountFailureKey{kind: mountFailureKind(m.Key.Reason), container: m.Key.Container, name: m.Key.Name, containerPath: m.Key.ContainerPath, rule: m.Rule}
	if m.Rule != "" {
		key.stage = stageRequirements
	}
	return key
}

// mountSnapshot is the result of the latest mount check, read at once.
type mountSnapshot struct {
	checked bool  // a check of the latest arm has reported its result
	failure error // why the latest check failed; nil when it passed
	// failures counts the failed checks so far: it tells one failure from
	// the next, whatever their text (see sessionConn.helloMountFailures).
	failures uint64
}

// snapshot returns the result of the latest mount check.
func (m *mountState) snapshot() mountSnapshot {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.latest
}

// WithMountCheck makes the Server check the mounts of the container it is
// armed for, as a `serve --watch` daemon does: it refuses every run, dry
// run and --ask until the first result of the check of the latest arm
// arrives (see MountRearmed and MountChecked), as a hostrun failure the
// client may retry, and while the latest result is a failure; offHint,
// how a human on the host turns the check off (`mount_check: false in the
// host settings file, …`), ends the refusals of a failed check. Without it
// the Server ignores MountRearmed and MountChecked, and checks nothing
// before a request. New builds the check once every option is applied,
// so that it reports to the approval sessions of WithApprovals whichever
// option comes first.
//
// Once the check of the latest arm has passed, check, which must not be
// nil, checks the mounts again for every request, on the live mount
// tables of the armed containers: for a run as it arrives and right
// before its command would start; for a dry run as it arrives and as its
// last check; for an --ask as it arrives, before it is queued, and once
// after the human's answer, right before the approved run starts, a
// standing or session approval granted only once it passed; for a repeat
// of a standing or session approval as for a run. Its protected-path
// stage checks the protected paths; its requirements stage (see
// MountCheck), the mount requirements of the rules that start the
// request, those of every rule whose command is a prefix of its argv,
// each rule's apart: as the request arrives, those of the rules served at
// that moment, an argv no rule starts having none; after the other
// checks, those of the rules as they were prepared for the command that
// was allowed or approved, so the rules and their requirements always
// come from one policy. A nil error of both passes; ErrMountCheckPending
// from the protected-path stage, when it cannot run yet, refuses the
// request as before the first check; any other error refuses it as a
// failed check does, without withdrawing the requests waiting for an
// answer or changing the result MountChecked recorded. Any error of the
// requirements stage names the rule in the refusal and the session's
// notice: a *mountcheck.NotMountedError or
// *mountcheck.ReadOnlyRequirementError the requirement that failed, any
// other that the rule's requirements cannot be checked. It is called
// concurrently, under the daemon's context.
//
// The refusal of a failed check names the failing container its error
// carries, by name or else ID, as another container when WithRequester
// identifies the request as coming from a different armed container, and
// says so while the several-configs warning of WithWarnings holds (see
// mountState.failureRefusal); the daemon log, the session's notice and
// protocol.DaemonInfo.MountCheckFailed carry the error's text, which
// names its ID, name and config file.
//
// A hub (see WithHub) ignores it: it checks no mounts itself and keeps
// the results its request processes forward instead.
func WithMountCheck(offHint string, check MountCheck) Option {
	return func(s *Server) { s.mountOffHint, s.mountLiveCheck = &offHint, check }
}

// WithRequester lets the refusals of a failed mount check tell a request
// that comes from another armed container than the failing one (see
// mountState.failureRefusal): identify returns the ID, as the container
// runtime reports it, of the armed container conn, the connection of a
// request to the container's socket, comes from, or an error when it
// cannot tell, a peer that is no armed container's included. The daemon
// calls it only when it words such a refusal, at most once per request,
// from the request's goroutine, with ctx, the request's context, which
// ends with the request and with the daemon; identify may query the
// container runtime under it. It takes an error, or an empty ID, for a
// request not identified, worded as from the failing container. Whether a
// request is refused never depends on it. Without it, no request is
// identified.
func WithRequester(identify func(ctx context.Context, conn net.Conn) (containerID string, err error)) Option {
	return func(s *Server) { s.identify = identify }
}

// requester identifies the armed container a request comes from (see
// WithRequester), for the refusals of a failed mount check: it returns the
// container's ID and true, or false when the request is not identified.
// The one requesterOf returns identifies on its first call only. A nil
// requester identifies no request (see container).
type requester func() (containerID string, ok bool)

// container returns what r identifies, or "" and false for a nil r.
func (r requester) container() (containerID string, ok bool) {
	if r == nil {
		return "", false
	}
	return r()
}

// requesterOf returns the requester of a request on conn, whose context is
// ctx: nil without WithRequester, otherwise one that calls its identify
// function with ctx on its first call only, and remembers the answer.
func (s *Server) requesterOf(ctx context.Context, conn net.Conn) requester {
	if s.identify == nil {
		return nil
	}
	identify := s.identify
	return sync.OnceValues(func() (string, bool) {
		id, err := identify(ctx, conn)
		return id, err == nil && id != ""
	})
}

// MountRearmed puts the mount check back to pending for the arm at
// armedAt (watch.Config.Armed), called on every arm before `hostrunner up`
// gets its reply: the container the arm starts, or reuses, is not served
// on the result of the one before, until MountChecked brings the result
// for this arm. An arm no later than the one the latest re-arm or result
// is for changes nothing, as concurrent arms may report out of order. It
// is safe for concurrent use with request handling and MountChecked, and
// does nothing without WithMountCheck.
func (s *Server) MountRearmed(armedAt time.Time) { s.mount.rearmed(armedAt) }

// rearmed is MountRearmed of a Server that checks the mounts: it puts the
// check back to pending when armedAt is later than the arm the latest
// result is for, and logs it.
func (m *mountState) rearmed(armedAt time.Time) {
	m.mu.Lock()
	later := armedAt.After(m.armedAt)
	if later {
		m.armedAt = armedAt
		m.latest.checked, m.latest.failure = false, nil
	}
	m.mu.Unlock()
	if later {
		m.log.Info("mount check pending: re-armed")
	}
}

// MountChecked records err, the result of the check of the mounts of the
// container the Server attached to for the arm at armedAt
// (mountcheck.Mounts.Check), called on every attach: the result of the latest arm
// wins. A result of an arm earlier than the latest re-arm or result, from
// a poll under way as the daemon was re-armed, is dropped. nil passes, and
// commands are served again. A failure refuses every run, dry run and
// --ask from then on, before the rules are consulted; it is logged with
// its host paths, and the approval session serving the Server, if it reads
// it (protocol.Serve.MountCheck), is told. Every --ask request still
// waiting for an answer ends for it (protocol.WithdrawnMountCheck), its
// client refused as a new request would be. A request process given it
// before it serves (WithSessionSocket) tells its hub of the result, a
// pass too, each time it joins one, the next after a move too (see
// mountState.relayAttach). It is safe for
// concurrent use with request handling and MountRearmed, and does nothing
// without WithMountCheck.
func (s *Server) MountChecked(armedAt time.Time, err error) { s.mount.checked(armedAt, err) }

// checked is MountChecked of a Server that checks the mounts: it records
// err unless the arm at armedAt is earlier than the latest, logs the
// result and, for a failure, tells the approval session and ends the
// waiting requests (see approvals.mountCheckFailed). It reports one
// result at a time (see mountState.reporting).
func (m *mountState) checked(armedAt time.Time, err error) {
	m.reporting.Lock()
	defer m.reporting.Unlock()
	m.mu.Lock()
	stale := armedAt.Before(m.armedAt)
	if !stale {
		m.armedAt = armedAt
		m.latest.checked, m.latest.failure = true, err
		if err != nil {
			m.latest.failures++
		}
	}
	m.mu.Unlock()
	switch {
	case stale:
		m.log.Info("mount check result dropped: it is of an earlier arm")
	case err == nil:
		m.log.Info("mount check passed")
	default:
		m.log.Warn("mount check failed: every command is refused", "error", err)
		// One refusal for every waiting request: no requester is known.
		m.approvals.mountCheckFailed(err, m.failureRefusal(err, stageProtected, "", nil))
	}
}

// failure returns why the latest mount check failed, as
// protocol.DaemonInfo.MountCheckFailed carries it, or "" when it passed or
// none has run yet. It also returns the count of failed checks so far,
// which names that failure (see mountSnapshot.failures).
func (m *mountState) failure() (text string, failures uint64) {
	r := m.snapshot()
	if r.failure == nil {
		return "", r.failures
	}
	return r.failure.Error(), r.failures
}

// refusal returns the refusal of every run, dry run and --ask by the
// attach-time state: while the mount check of the latest arm has not
// passed (see WithMountCheck), or nil. Unlike requestRefusal, it checks
// nothing now. Its message names container paths only, and the failing
// container as a request from who sees it (see failureRefusal); its error,
// for the log, the host's.
func (m *mountState) refusal(who requester) *refusal {
	r := m.snapshot()
	switch {
	case !r.checked:
		return pendingRefusal()
	case r.failure == nil:
		return nil
	}
	return m.failureRefusal(r.failure, stageProtected, "", who)
}

// pendingRefusal returns the refusal of every run, dry run and --ask
// before the mount check can run: a hostrun failure the client may retry.
func pendingRefusal() *refusal {
	return &refusal{protocol.ExitHostrunError, mountPendingMessage, ErrMountCheckPending}
}

// requestRefusal returns the refusal of a run, dry run or --ask from who
// by the per-request mount check, or nil: that of the attach-time state while it
// has not passed (see refusal), otherwise that of the live check made for
// the request now with rrs, the requirements of every rule that starts it
// (WithMountCheck), pending while it cannot run yet and failed while it
// fails, the session serving the daemon told of each new failure (see
// requestChecked). The requirements stage checks each rule's requirements
// apart, so that a failure names the rule that declares the requirement
// that failed, the first of rrs when several fail. A live check that ends
// with ctx done, the daemon stopping, refuses the request as a stopping
// daemon does, its result neither recorded nor told. Its message names
// container paths only, and the failing container as a request from who
// sees it (see failureRefusal); its error, for the log, the host's.
func (m *mountState) requestRefusal(ctx context.Context, who requester, rrs []ruleRequirements) *refusal {
	if r := m.refusal(who); r != nil {
		return r
	}
	seq := m.requestsStarted.Add(1)
	requirements, protected := m.liveCheck(ctx)
	var required []ruleResult // the requirements stage for each of rrs, run only once the protected paths passed
	if protected == nil {
		required = make([]ruleResult, len(rrs))
		for i, rr := range rrs {
			required[i] = ruleResult{rule: rr.rule, err: requirements(rr.reqs)}
		}
	}
	if ctx.Err() != nil {
		// What the check found, cut short, is not the container's state.
		return drainingRefusal()
	}
	pending := func(r ruleResult) bool { return errors.Is(r.err, ErrMountCheckPending) }
	if errors.Is(protected, ErrMountCheckPending) || slices.ContainsFunc(required, pending) {
		return pendingRefusal()
	}
	m.requestChecked(seq, protected, required)
	if protected != nil {
		return m.failureRefusal(protected, stageProtected, "", who)
	}
	for _, r := range required {
		if r.err != nil {
			return m.failureRefusal(r.err, stageRequirements, r.rule, who)
		}
	}
	return nil
}

// requestChecked records the result of the live check numbered seq (see
// requestsStarted), made for a request: protected, the result of its
// protected-path stage, and, once that passed, required, that of its
// requirements stage for each rule that starts it. It tells the session serving
// the daemon of a failure unlike the latest one of its stage: a failed
// protected path once per path and reason (failureKey), again after any
// check passed the protected paths (see requestFailure); a failure of the
// requirements of a rule once per path and reason for that rule, again
// after a check of a request that has that same rule's requirements
// passed them (see ruleFailures), whatever the requests of other rules
// found meanwhile. In each, a result of a check that started before the
// one recorded last is stale and dropped, so concurrent checks are
// recorded in the order they started. Unlike MountChecked, it ends no
// request waiting for an answer.
func (m *mountState) requestChecked(seq uint64, protected error, required []ruleResult) {
	m.reporting.Lock()
	defer m.reporting.Unlock()
	m.record(&m.requestFailure, seq, protected, stageProtected, "")
	if protected != nil {
		return
	}
	for _, r := range required {
		m.recordRule(r.rule, func(f *recordedFailure) { m.record(f, seq, r.err, stageRequirements, r.rule) })
	}
}

// recordRule has record record a result of the requirements stage for
// rule in ruleFailures[rule], which it creates for the first. The caller
// holds reporting.
func (m *mountState) recordRule(rule string, record func(f *recordedFailure)) {
	if m.ruleFailures == nil {
		m.ruleFailures = make(map[string]recordedFailure)
	}
	// Kept once it passes, so that its seq still drops stale results.
	f := m.ruleFailures[rule]
	record(&f)
	m.ruleFailures[rule] = f
}

// record records in f the result of the live check numbered seq, failure,
// of stage (of the requirements of rule for stageRequirements, "" for
// stageProtected; see failureKey), as recordKey does, and, unless it is
// stale, forwards it, a failure or a pass, to the hub of a request process
// relaying its approvals (see tellHub), which keeps the record of its
// request processes, each having a record of its own request alone (see
// requestRelayed). The caller holds reporting.
func (m *mountState) record(f *recordedFailure, seq uint64, failure error, stage mountStage, rule string) {
	key := failureKey(failure, stage, rule)
	var failed string
	if failure != nil {
		failed = failure.Error()
	}
	switch {
	case !m.recordKey(f, seq, key, failed):
	case failure != nil:
		m.approvals.tellHub(protocol.FrameMountCheckFailed, protocol.MountCheckFailed{Error: failed, Rule: key.rule, Key: key.wire()})
	default:
		m.approvals.tellHub(protocol.FrameMountCheckPassed, protocol.MountCheckPassed{Rule: rule})
	}
}

// recordKey records in f key, the key of the result of the live check
// numbered seq, which failed saying failed when key is not the zero key,
// unless it is stale (see requestChecked), and reports whether it
// recorded it; it tells the session serving the daemon of a failure
// unlike the one f holds. The caller holds reporting.
func (m *mountState) recordKey(f *recordedFailure, seq uint64, key mountFailureKey, failed string) bool {
	if seq < f.seq {
		return false
	}
	f.seq = seq
	if key == f.key {
		return true
	}
	f.key = key
	if key != (mountFailureKey{}) {
		m.approvals.tellMountCheckFailed(failed, key.rule)
	}
	return true
}

// requestRelayed is a hub's record of the result of a per-request check
// one of its request processes forwarded (see record): key, the key of a
// failure that failed says why of, or the zero key of a pass, for the
// requirements of rule, or for the protected paths when rule is "". The
// hub records it, numbered as it
// arrives, as a daemon records the result of its own check (see
// requestChecked), so that its session is told of each failure once per
// path and reason, whichever request process it refused.
func (m *mountState) requestRelayed(rule string, key mountFailureKey, failed string) {
	m.reporting.Lock()
	defer m.reporting.Unlock()
	seq := m.requestsStarted.Add(1)
	if rule == "" {
		m.recordKey(&m.requestFailure, seq, key, failed)
		return
	}
	m.recordRule(rule, func(f *recordedFailure) { m.recordKey(f, seq, key, failed) })
}

// failureRefusal returns the refusal of a run, dry run or --ask from who
// for failure, the error of a failed mount check of stage (see refusal):
// of every one for stageProtected, of those of rule for stageRequirements,
// the stage checking rule's mount requirements (see failureKey). Its
// message names the failing container, when the failure has one, by name
// or else ID, never by its config file, a host path: as another container
// when who is identified as a different armed container (see
// mountFailureKey.subject), which only such a message asks who; nil who
// identifies nothing. It ends with how to turn the check off (see
// WithMountCheck). Its error, for the log, is failure's, which names the
// container's ID, name and config file, and names the rule of a failure
// of the requirements stage. Its exit code is protocol.ExitRejected: no
// approval lets the request through. While the several-configs warning
// holds as it is built, its message says so before the way to turn the
// check off (see mountSeveralConfigsNote).
func (m *mountState) failureRefusal(failure error, stage mountStage, rule string, who requester) *refusal {
	key := failureKey(failure, stage, rule)
	message := mountFailureMessages[key.kind](key, func() string { return key.subject(who) })
	if m.severalConfigs() {
		message += mountSeveralConfigsNote
	}
	message += fmt.Sprintf(mountOffForm, m.offHint)
	err := fmt.Errorf("mount check failed: %w", failure)
	if key.ofRequirements() {
		err = fmt.Errorf("mount check failed: rule %q: %w", key.rule, failure)
	}
	return &refusal{protocol.ExitRejected, message, err}
}

// severalConfigs reports whether the warning that the armed containers
// belong to more than one devcontainer config holds now (see
// WithWarnings).
func (m *mountState) severalConfigs() bool {
	if m.warnings == nil {
		return false
	}
	return slices.ContainsFunc(m.warnings(), func(w Warning) bool { return w.Kind == watch.WarningSeveralConfigs })
}

// recheck ends request id, r, just enqueued from who, for the failed
// mount check when the attach-time state failed after ask's gate:
// mountCheckFailed did not find it waiting. Its client is refused as a
// request from who (see refusal). It makes no live check (see
// requestRefusal). It returns the request's outcome, whatever ended it
// first, and true, or false when the check has not failed.
func (m *mountState) recheck(id uint64, r *approvalRequest, who requester) (outcome, bool) {
	m.reporting.Lock()
	defer m.reporting.Unlock()
	refused := m.refusal(who)
	if refused == nil {
		return outcome{}, false
	}
	return m.approvals.endWith(id, r, outcome{ended: endedMountCheck, refused: refused}), true
}

// holdReports makes the report of a failed check to a session wait until
// the returned function is called (see mountState.reporting).
func (m *mountState) holdReports() (release func()) {
	m.reporting.Lock()
	return m.reporting.Unlock
}

// relayAttach tells the hub the request process relays through, each time
// it joins one (see joinSession) or follows its hub's move to the next
// (see hubLink.rejoin), the result of the check it made as it attached,
// before it serves its request (see MountChecked), a failure or a pass, so
// that the hub's session learns of it as a daemon's does (see
// attachRelayed). The next hub starts with no result, so each is told. A
// check that has not run, pending, tells nothing. It takes reporting, then
// the approvals' lock and the hub's frameWriter's, so the caller holds none
// of the locks (see the order of the locks in Server).
func (m *mountState) relayAttach() {
	m.reporting.Lock()
	defer m.reporting.Unlock()
	r := m.snapshot()
	switch {
	case !r.checked:
	case r.failure != nil:
		key := failureKey(r.failure, stageProtected, "")
		m.approvals.tellHub(protocol.FrameMountCheckFailed, protocol.MountCheckFailed{Error: r.failure.Error(), Key: key.wire(), Attach: true})
	default:
		m.approvals.tellHub(protocol.FrameMountCheckPassed, protocol.MountCheckPassed{Attach: true})
	}
}

// attachRelayed is a hub's record of the result of the attach-time check
// of one of its request processes (protocol.MountCheckFailed.Attach,
// protocol.MountCheckPassed.Attach): key, the key of a failure that failed
// says why of, or the zero key of a pass. As a daemon records its own (see
// checked), it becomes the hub's latest result, which its DaemonInfo
// carries and a session starting to serve it is told of (see
// serveSession). Every request process makes that check, so the session
// serving the hub is told of a failure as of a per-request one, once per
// path and reason, again after a pass (see attachFailure), and so is a
// session starting to serve it: a failure with the key of the one before
// counts as no new failed check (see mountSnapshot.failures). Unlike
// checked, it ends no request waiting for an answer.
func (m *mountState) attachRelayed(key mountFailureKey, failed string) {
	m.reporting.Lock()
	defer m.reporting.Unlock()
	var failure error
	if key != (mountFailureKey{}) {
		failure = errors.New(failed)
	}
	m.mu.Lock()
	m.latest.checked, m.latest.failure = true, failure
	if failure != nil && key != m.attachFailure.key {
		m.latest.failures++
	}
	m.mu.Unlock()
	m.recordKey(&m.attachFailure, m.requestsStarted.Add(1), key, failed)
}

// tellHub sends the hub that the connection serving the Server goes to,
// for a request process relaying its approvals (see sessionConn.relay), a
// frame of type t carrying v, a result of its mount check, if that hub
// takes them (sessionConn.hubMountChecks); with no such connection or an
// older hub, nothing: its request goes on as before. As in enqueue, a hub
// that does not take the frame is gone: the connection is closed.
func (a *approvals) tellHub(t protocol.FrameType, v any) {
	if a == nil {
		return
	}
	a.mu.Lock()
	c := a.serving
	a.mu.Unlock()
	if c == nil || !c.relay || !c.hubMountChecks {
		return
	}
	if err := c.out.writeJSON(t, v); err != nil {
		c.conn.Close()
	}
}

// tellMountCheckFailed tells the session serving the daemon, if it reads
// the frame (protocol.Serve.MountCheck), that a per-request mount check
// failed, failed saying why, a failure the frame names in Rule, not in
// Error, when it is a failure of the requirements stage, of the mount
// requirements of rule; rule is "" for one of the protected paths, or for
// an attach-time failure a hub's request process forwarded (see
// mountState.attachRelayed). Unlike mountCheckFailed, it ends no request.
// A session that does not take the frame is gone, as in enqueue.
func (a *approvals) tellMountCheckFailed(failed, rule string) {
	if a == nil {
		return
	}
	a.mu.Lock()
	c := a.serving
	a.mu.Unlock()
	if c == nil {
		return
	}
	if err := c.sendMountCheckFailed(c.out.writeJSON, failed, rule); err != nil {
		c.conn.Close()
	}
}

// sendMountCheckFailed sends c, through send, the notice that a mount
// check failed with failed, a failure of the mount requirements of rule
// when rule is not "", if c reads it (protocol.Serve.MountCheck). It
// returns the error of send.
func (c *sessionConn) sendMountCheckFailed(send func(protocol.FrameType, any) error, failed, rule string) error {
	if !c.readsMountCheck.Load() {
		return nil
	}
	return send(protocol.FrameMountCheckFailed, protocol.MountCheckFailed{Error: failed, Rule: rule})
}

// mountCheckFailed tells the session serving the daemon, if it reads the
// frame (protocol.Serve.MountCheck), that the mount check failed with
// failure, and ends every request waiting for an answer for it, their
// clients refused with refused, as a new request would be
// (mountState.failureRefusal), one refusal for all of them, worded for no
// requester: none of them is told the failing container is another one
// (see WithRequester). The session is told of their ends after
// the failure, in the order of their ids. A session that does not take the
// frames is gone, as in enqueue.
func (a *approvals) mountCheckFailed(failure error, refused *refusal) {
	if a == nil {
		return
	}
	told, _ := endedMountCheck.withdrawn()
	var ids []uint64
	a.mu.Lock()
	c := a.serving
	for id, r := range a.waiting {
		delete(a.waiting, id)
		r.done <- outcome{ended: endedMountCheck, refused: refused}
		if c != nil && r.session == c {
			ids = append(ids, id)
			a.telling[id] = told
		}
	}
	a.mu.Unlock()
	if c == nil {
		return
	}
	slices.Sort(ids)
	a.tellWithdrawn(c, told, ids, func(send func(protocol.FrameType, any) error) error {
		return c.sendMountCheckFailed(send, failure.Error(), "")
	})
}
