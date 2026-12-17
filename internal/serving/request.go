package serving

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"time"

	"github.com/kravlab/hostrunner/internal/activation"
	"github.com/kravlab/hostrunner/internal/allow"
	"github.com/kravlab/hostrunner/internal/daemon"
	"github.com/kravlab/hostrunner/internal/launch"
	"github.com/kravlab/hostrunner/internal/protocol"
	"github.com/kravlab/hostrunner/internal/rules"
	"github.com/kravlab/hostrunner/internal/settings"
	"github.com/kravlab/hostrunner/internal/watch"
	"github.com/kravlab/hostrunner/internal/workspace"
)

// ServeRequest serves conn, the one connection socket activation handed
// the request process of build version for the runtime directory dir (ADR
// 0014), as the daemon `serve` would serve it with the arguments of the arm
// record of dir and the environment of the `up` that wrote it (see
// prepareRequest and servePrepared), logging to log, and returns once the
// request is done. A failure to read what that up left for it is answered
// on conn with 125 and logged to log, and an error that only points to the
// log (see refuseHostrunError) is returned, for the caller to print on
// stderr; so it is for any other failure servePrepared returns.
func ServeRequest(ctx context.Context, conn net.Conn, dir, version string, log *slog.Logger) error {
	req, err := prepareRequest(dir, version)
	if err != nil {
		return refuseHostrunError(
			conn,
			log,
			"the request process cannot read what hostrunner up left for it",
			err,
		)
	}
	return servePrepared(ctx, conn, req, log)
}

// refuseHostrunError refuses the request on conn, which the request
// process cannot serve, with 125 and message, to which it adds that the
// cause is in the daemon log, and returns an error with that same text.
// The cause err is reported once: RefuseRequest logs it to the daemon log,
// the record of the workspace, and the returned error, which the caller of
// ServeRequest prints on stderr, the journal of the service manager, and
// takes the exit status from, only points to that log. opts are those of
// daemon.RefuseRequest.
func refuseHostrunError(
	conn net.Conn,
	log *slog.Logger,
	message string,
	err error,
	opts ...daemon.Option,
) error {
	message += " (see the daemon log)"
	daemon.RefuseRequest(
		conn,
		log,
		daemon.Refusal{
			Code:    protocol.ExitHostrunError,
			Message: message,
			Err:     err,
		},
		opts...,
	)
	return errors.New(message)
}

// prepareRequest prepares the request process of build version for the
// runtime directory dir as Prepare prepares the daemon `serve` would
// run with the arguments of dir's arm record (activation.Record.ServeArgs),
// resolved with the environment of the `up` that wrote it, which the
// environment file beside dir holds, in place of the process's (that of
// the service manager): the settings and the allow store are resolved in
// it, the commands and secret sources run with it, and the container
// runtimes are found in its PATH. That environment file, the record and the
// copy of the allowed rules lie beside dir as the allow store keys it
// (allow.Canonical: where up wrote them and hostrunner allow keeps the copy
// when dir is reached through a symbolic link), and must not be reachable
// through any mount of the armed container, read-only ones included, which
// its mount check judges (Config.readsFrom); nor must its approvals,
// the approval socket a session's hub listens on and the standing
// approvals file with its lock file (see requestApprovals), which the
// container could otherwise answer or grant itself. It returns the
// record and those approvals too (see preparedRequest).
func prepareRequest(dir, version string) (preparedRequest, error) {
	base, err := allow.Canonical(dir)
	if err != nil {
		return preparedRequest{}, err
	}
	env, err := activation.ReadEnv(activation.EnvFile(base))
	if err != nil {
		return preparedRequest{}, err
	}
	record, err := activation.ReadRecord(activation.RecordFile(base))
	if err != nil {
		return preparedRequest{}, err
	}
	environment := daemon.NewEnvironment(env)
	cfg, runtimes, err := Prepare(
		record.ServeArgs,
		environment.Getenv,
		environment,
		io.Discard,
		version,
	)
	if err != nil {
		return preparedRequest{}, fmt.Errorf("the arm record: %w", err)
	}
	cfg.runsIn = settings.ProcessPerRequest
	approvalSocket, standing, err := requestApprovals(cfg)
	if err != nil {
		return preparedRequest{}, err
	}
	cfg.readsFrom = []string{
		activation.EnvFile(base), activation.RecordFile(base), activation.RulesCopyFile(base),
		approvalSocket, standing.Path, standing.Lock,
	}
	return preparedRequest{
		cfg:            cfg,
		runtimes:       runtimes,
		record:         record,
		approvalSocket: approvalSocket,
		standing:       standing,
	}, nil
}

// preparedRequest is a request process as prepareRequest prepares it.
type preparedRequest struct {
	// cfg is the Config of the daemon `serve` would run with the arguments
	// of the arm record.
	cfg Config
	// runtimes are the container runtimes found in the PATH of up.
	runtimes []watch.Runtime
	// record is the arm record, whose ArmedAt picks the armed containers
	// and whose rules a request process without reread serves.
	record activation.Record
	// approvalSocket and standing are where the approvals of the request
	// process go (see requestApprovals).
	approvalSocket string
	standing       daemon.StandingFiles
}

// servePrepared serves conn, the one connection of the request process
// req, as the daemon `serve` would serve it for its cfg, logging to log: it
// selects the rules a daemon of cfg would serve, those of the rules file
// that are allowed as up checks them, the copy of the last allowed rules,
// or without reread those of the arm of its record, when allowed (see
// selectRules), finds the armed containers of that arm with its runtimes
// for the mount check (see wireRequestMountCheck), then serves the request with a Server built
// with the options a daemon has too (see serverOptions), whose approvals go
// through the hub of the approval session of its runtime directory, if one
// listens there, and whose standing approvals are those of the standing
// file beside it (preparedRequest.approvalSocket and standing, see
// requestApprovals, daemon.WithSessionSocket); a
// request the session answers by adding a rule, which the hub reread, has
// it select its rules again before it runs (see selectPolicy). When it cannot,
// it refuses the request (see daemon.RefuseRequest): rules not allowed
// with 126, any other failure, for which it returns an error too (see
// refuseHostrunError), with 125. The
// message of the 126 goes to the container, so it holds no host path (see
// notAllowedMessage); the full *launch.NotAllowedError goes to log only. The
// message of the 125 is that of the *requestRefusal selectRules returns.
func servePrepared(
	ctx context.Context,
	conn net.Conn,
	req preparedRequest,
	log *slog.Logger,
) error {
	cfg, record := req.cfg, req.record
	opts := serverOptions(cfg)
	fail := func(message string, err error) error {
		return refuseHostrunError(conn, log, message, err, opts...)
	}
	mapper, err := workspace.NewMapper(cfg.Workspace, cfg.ContainerWorkspace)
	if err != nil {
		return fail("the request process cannot map the workspace", err)
	}
	served, refusal := selectRules(cfg, record)
	if refusal != nil {
		return fail(refusal.message, refusal.err)
	}
	if served.notAllowed != nil {
		daemon.RefuseRequest(
			conn,
			log,
			daemon.Refusal{
				Code:    protocol.ExitRejected,
				Message: notAllowedMessage(served.notAllowed.Digest),
				Err:     served.notAllowed,
			},
			opts...,
		)
		return nil
	}
	policy := served.policy
	mountOpts, attach, err := wireRequestMountCheck(
		cfg,
		req.runtimes,
		record.ArmedAt,
		log,
	)
	if err != nil {
		return fail("the request process cannot select the containers of the workspace", err)
	}
	log.Info(
		"serving a request",
		"workspace", cfg.Workspace,
		"container_workspace", cfg.ContainerWorkspace,
		"rules_file", cfg.RulesFile,
		"rules_digest", policy.Digest(),
		"watch", cfg.watch,
		"mount_check", cfg.MountCheck,
	)
	srvOpts := append(opts, mountOpts...)
	srvOpts = append(srvOpts, daemon.WithSessionSocket(req.approvalSocket, req.standing))
	// A request answered by a rule added, which the hub reread, runs under
	// the rules the request process selects then.
	reselect := withDigest(func() (*rules.Policy, error) { return selectPolicy(cfg, record) })
	srvOpts = append(srvOpts, daemon.WithReread(policy.Digest(), reselect))
	if served.over != "" {
		reportRulesNotAllowed(cfg, log, served.over)
		srvOpts = append(srvOpts, daemon.WithRulesNotAllowed(served.over))
	}
	srv := daemon.New(mapper, policy, log, srvOpts...)
	attach(ctx, srv)
	srv.ServeConn(ctx, conn)
	return nil
}

// servedRules are the rules a request process serves, as selectRules
// selects them.
type servedRules struct {
	// policy is the rules served; nil when notAllowed refuses the request.
	policy *rules.Policy
	// over is the digest of the content of the rules file, not allowed,
	// that policy, the copy of the last allowed rules, is served over; ""
	// when policy is not the copy.
	over string
	// notAllowed is why the request is refused: the rules file holds
	// content not allowed, recorded as the pending request, and no allowed
	// copy is there to serve instead; nil when policy is served.
	notAllowed *launch.NotAllowedError
}

// selectRules selects the rules a request process of cfg serves for the arm
// of record, as a daemon of cfg would serve them:
//   - without reread, the rules up armed with, which record holds, as a
//     daemon that does not reread serves the rules it loaded, when they are
//     allowed (see rulesAllowed) with the settings, as up checks them: the
//     rules file is not read; rules not allowed are refused as below;
//   - with reread, the content of the rules file, read once, when it is
//     allowed (see rulesAllowed), as a daemon rereads content allowed;
//   - with reread and content not allowed (one that does not load
//     included, as a daemon's watcher refuses it), the copy of the last
//     allowed rules beside the runtime directory as the allow store keys it
//     (activation.RulesCopyFile of allow.Canonical) when it is allowed,
//     served over that content, which the Server then reports as a daemon
//     keeping its rules does (see reportRulesNotAllowed,
//     daemon.WithRulesNotAllowed);
//   - otherwise, a refusal, the content recorded as the pending request of
//     the runtime directory (see allowRequest, refuseNotAllowed).
//
// When it cannot select them, it returns a non-nil *requestRefusal, which
// holds the message the request is refused with and the cause; otherwise the
// *requestRefusal is nil.
func selectRules(cfg Config, record activation.Record) (servedRules, *requestRefusal) {
	if !cfg.Reread {
		ok, err := rulesAllowed(cfg, record.RulesDigest)
		if err != nil {
			return servedRules{}, newRequestRefusal(notChecked, err)
		}
		if !ok {
			return refuseNotAllowed(cfg, record.RulesDigest)
		}
		policy, err := rules.FromContent(record.RulesDigest, record.Rules)
		if err != nil {
			return servedRules{}, newRequestRefusal(armRulesNotLoaded, fmt.Errorf("arm record: %w", err))
		}
		return servedRules{policy: policy}, nil
	}
	digest, data, err := rules.FileDigest(os.DirFS(filepath.Dir(cfg.RulesFile)), filepath.Base(cfg.RulesFile))
	if err != nil {
		return servedRules{}, newRequestRefusal(rulesFileNotLoaded, fmt.Errorf("rules file %s: %w", cfg.RulesFile, err))
	}
	ok, err := rulesAllowed(cfg, digest)
	if err != nil {
		return servedRules{}, newRequestRefusal(notChecked, err)
	}
	if ok {
		policy, err := rules.FromContent(digest, data)
		if err != nil {
			return servedRules{}, newRequestRefusal(rulesFileNotLoaded, fmt.Errorf("rules file %s: %w", cfg.RulesFile, err))
		}
		return servedRules{policy: policy}, nil
	}
	base, err := allow.Canonical(servePlace(cfg).RuntimeDir)
	if err != nil {
		return servedRules{}, newRequestRefusal(rulesCopyNotRead, err)
	}
	copied, err := activation.ReadRulesCopy(activation.RulesCopyFile(base))
	if err != nil {
		return servedRules{}, newRequestRefusal(rulesCopyNotRead, err)
	}
	ok, err = rulesAllowed(cfg, copied.Digest())
	if err != nil {
		return servedRules{}, newRequestRefusal(notChecked, err)
	}
	if ok {
		return servedRules{policy: copied, over: digest}, nil
	}
	return refuseNotAllowed(cfg, digest)
}

// selectPolicy is selectServed for a caller that needs only the rules
// selected: a request process rereading its rules for a rule added (see
// servePrepared).
func selectPolicy(cfg Config, record activation.Record) (*rules.Policy, error) {
	served, err := selectServed(cfg, record)
	return served.policy, err
}

// selectServed is selectRules for a caller that serves the rules selected
// or nothing: the hub of an approval session (see ApprovalHub) and, through
// selectPolicy, a request process rereading its rules for a rule added.
// What a request process would refuse its request for, the *requestRefusal
// of rules not selected or the *launch.NotAllowedError of rules not
// allowed, is an error; otherwise the rules served have a policy, and over
// when they are the copy of the last allowed rules.
func selectServed(cfg Config, record activation.Record) (servedRules, error) {
	served, refusal := selectRules(cfg, record)
	if refusal != nil {
		return servedRules{}, fmt.Errorf("%s: %w", refusal.message, refusal.err)
	}
	if served.notAllowed != nil {
		return servedRules{}, served.notAllowed
	}
	return served, nil
}

// reportRulesNotAllowed reports the content of the rules file of cfg, whose
// digest is given, which a request process serves the copy of the last
// allowed rules over, as a daemon's watcher reports a change it refuses: it
// records it as the pending request of the runtime directory (see
// recordRequest) and, when that recorded a request, logs it to log. Every
// request process of the runtime directory finds the same content not
// allowed until a human allows it, so it reports it once, not on every
// request. A request that cannot be recorded is logged, and the request is
// served all the same.
func reportRulesNotAllowed(cfg Config, log *slog.Logger, digest string) {
	recorded, err := recordRequest(cfg, digest)
	if err == nil && !recorded {
		return
	}
	log.Warn(daemon.RulesNotAllowedLog, "file", cfg.RulesFile, "digest", digest)
	if err != nil {
		log.Warn(daemon.AllowRequestNotRecordedLog, "file", cfg.RulesFile, "digest", digest, "error", err)
	}
}

// The messages a request is refused with, by selectRules, when its rules
// cannot be selected. They go to the container, so they hold no host path.
const (
	// notChecked is the message when the allow of the rules cannot be
	// checked or the request cannot be recorded.
	notChecked = "the request process cannot check the allow of the rules file"
	// rulesFileNotLoaded is the message when the rules file cannot be loaded.
	rulesFileNotLoaded = "the request process cannot load the rules file"
	// rulesCopyNotRead is the message when the copy of the allowed rules
	// cannot be read.
	rulesCopyNotRead = "the request process cannot read the copy of the allowed rules"
	// armRulesNotLoaded is the message when the rules of the arm record
	// cannot be loaded.
	armRulesNotLoaded = "the request process cannot load the rules up armed with"
)

// requestRefusal is the failure of selectRules: the message the request is
// refused with, which goes to the container, and the cause, which goes to
// the log only. Unlike daemon.Refusal, which carries the exit code of a
// refusal, it is not an error: selectRules returns it as a *requestRefusal
// up to servePrepared, which refuses every one of them with 125.
type requestRefusal struct {
	// message is the reason the container is told; it holds no host path.
	message string
	// err is the cause.
	err error
}

// newRequestRefusal returns a *requestRefusal with message and cause err.
func newRequestRefusal(message string, err error) *requestRefusal {
	return &requestRefusal{message: message, err: err}
}

// refuseNotAllowed is the outcome of selectRules for rules of cfg, whose
// content has digest, that are not allowed and have no allowed copy to serve
// instead: the pending request is recorded (see allowRequest) and the request
// is refused. When the request cannot be recorded it fails with a
// *requestRefusal of notChecked; otherwise the *requestRefusal is nil.
func refuseNotAllowed(cfg Config, digest string) (servedRules, *requestRefusal) {
	notAllowed, err := allowRequest(cfg, digest)
	if err != nil {
		return servedRules{}, newRequestRefusal(notChecked, err)
	}
	return servedRules{notAllowed: notAllowed}, nil
}

// notAllowedMessage is the message a request refused as not allowed
// carries to the container: the digest of the rules file, what is not
// allowed, and the command a human on the host runs to allow it. Unlike
// (*launch.NotAllowedError).Error, it names no host path, which must not
// reach the container (see daemon.RefuseRequest).
func notAllowedMessage(digest string) string {
	return "the rules file (digest " + digest + ") and the daemon settings are not allowed for this workspace: " +
		"a human on the host runs " + protocol.AllowCommand + " to allow them"
}

// rulesAllowed reports whether rules of cfg whose content has digest, with
// the daemon settings the allow covers, are allowed in cfg's allow store
// for its workspace and runtime directory (see servePlace), as up checks
// them. A store that cannot be read is an error.
func rulesAllowed(cfg Config, digest string) (bool, error) {
	return cfg.allows.Allowed(servePlace(cfg), allow.Scope{Digest: digest, Settings: cfg.Settings.AllowedSettings()})
}

// allowRequest records the rules of cfg, whose content has digest and
// which rulesAllowed found not allowed, as the pending request of its
// runtime directory unless one is pending already (see recordRequest), and
// returns the *launch.NotAllowedError up would fail with, which the caller
// logs but does not send to the container, either way. A request that
// cannot be recorded is an error.
func allowRequest(cfg Config, digest string) (*launch.NotAllowedError, error) {
	if _, err := recordRequest(cfg, digest); err != nil {
		return nil, err
	}
	return &launch.NotAllowedError{Workspace: cfg.Workspace, RulesFile: cfg.RulesFile, Digest: digest}, nil
}

// recordRequest records the rules of cfg, whose content has digest, with
// the daemon settings the allow covers, as the pending request of its
// runtime directory (see servePlace), for hostrunner allow to allow, and
// reports whether it did: it does not when a request of that digest and
// those daemon settings is pending already (see allow.Store.Requested), as
// every request process of the runtime directory finds the same content
// not allowed until a human allows it, and writing it again on every
// request would only touch the file. A request file that cannot be read
// is not pending: the request recorded replaces it. A request that cannot
// be recorded is an error.
func recordRequest(cfg Config, digest string) (recorded bool, err error) {
	place := servePlace(cfg)
	settings := cfg.Settings.AllowedSettings()
	scope := allow.Scope{Digest: digest, Settings: settings}
	if pending, err := cfg.allows.Requested(place, scope); err == nil && pending {
		return false, nil
	}
	if err := cfg.allows.Request(place, allow.NewTarget(cfg.RulesFile, digest, settings)); err != nil {
		return false, fmt.Errorf("record the request: %w", err)
	}
	return true, nil
}

// wireRequestMountCheck sets up the mount check of a request process of
// cfg, the one place of a request process that looks at cfg.MountCheck:
// with it on and a watch (cfg.watch), it returns the option that has the
// Server check the live mount tables of the armed containers before every
// request, as a daemon's does (see mountCheckOption), each time finding
// them by the start-time rule with grace 0 (watch.FindArmed) for the arm
// at armedAt with runtimes; none armed leaves the check pending. attach
// gives the Server, before it serves, the arm and the result of the check
// of the armed containers found then (see attachCheck), as a daemon's
// watcher does once it attaches; when none is found, the check stays
// pending, which refuses the request as a daemon does before it attached,
// and the reason is logged. The Server also identifies the armed container
// a request comes from, so that a refusal says "another container (…)" for
// a failing container that is not it (daemon.WithRequester, see
// identifyConn): among the armed containers attach found, else among those
// of one more lookup. And it reports the warnings that hold for the armed
// containers attach found (daemon.WithWarnings, see watch.ArmedWarnings),
// so that a refusal says when several devcontainer configs are armed; a
// request process has no warning of a selector that picks nothing, which
// is about a container a watcher keeps waiting for. attach runs before the
// Server serves, so the options read what it found without a lock. With the
// check off, or no watch, it returns no option and attach does nothing. It
// fails when the settings of the container selector pick no container (see
// watcherConfig).
func wireRequestMountCheck(
	cfg Config,
	runtimes []watch.Runtime,
	armedAt time.Time,
	log *slog.Logger,
) (opts []daemon.Option, attach func(context.Context, *daemon.Server), err error) {
	if !cfg.watch || !cfg.MountCheck {
		return nil, func(context.Context, *daemon.Server) {}, nil
	}
	wc, err := watcherConfig(cfg)
	if err != nil {
		return nil, nil, err
	}
	find := func(ctx context.Context) ([]watch.Container, error) {
		return watch.FindArmed(
			ctx,
			runtimes,
			wc,
			armedAt,
			log,
		)
	}
	var recorded []watch.Container
	attach = func(ctx context.Context, srv *daemon.Server) {
		srv.MountRearmed(armedAt)
		armed, err := find(ctx)
		if err != nil {
			log.Warn("mount check pending", "reason", err)
			return
		}
		recorded = armed
		srv.MountChecked(armedAt, attachCheck(cfg, armed))
	}
	identify := func(ctx context.Context, conn net.Conn) (string, error) {
		return identifyConn(ctx, conn, func() ([]watch.Container, error) { return recorded, nil }, find)
	}
	warnings := func() []daemon.Warning {
		return daemonWarnings(watch.ArmedWarnings(wc, recorded, armedAt))
	}
	return []daemon.Option{
		mountCheckOption(cfg, find, watch.ErrNoArmedContainer),
		daemon.WithRequester(identify),
		daemon.WithWarnings(warnings),
	}, attach, nil
}
