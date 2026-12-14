package main

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"os"
	"path/filepath"

	"github.com/kravlab/hostrunner/internal/activation"
	"github.com/kravlab/hostrunner/internal/allow"
	"github.com/kravlab/hostrunner/internal/daemon"
	"github.com/kravlab/hostrunner/internal/launch"
	"github.com/kravlab/hostrunner/internal/rules"
	"github.com/kravlab/hostrunner/internal/transport"
	"github.com/kravlab/hostrunner/internal/workspace"
)

// approvalHub returns the hub factory of `hostrunner approve` of build
// version (approval.Config.Hub) for the activation sockets whose units lie
// in unitDir (ADR 0014). For an approval socket whose runtime directory
// has an activation socket (activation.Lookup), it prepares the hub as a
// request process of that directory is prepared (see prepareRequest), with
// the rules a request process would serve (see selectServed) and the
// options a request process has too (see serverOptions), checks that the
// approval socket lies outside the workspace (see checkApprovalSocket),
// listens on it, or takes up inherited, the approval socket the hub taken
// over handed the session, still listening (transport.Unix.ListenOn), and
// returns the ServeApprovals of a Server that is the hub
// of the session there (daemon.WithApprovals, daemon.WithHub), numbering
// its requests after after, with the standing approvals of the directory
// (see requestApprovals) and logging to the daemon log in it, as its
// request processes do, each line marked with the pid of the session
// (hub_pid); the log is closed once ServeApprovals returns.
//
// With reread, the hub rereads the rules file once the session added a
// rule to it (see rereadRulesFile), allowing what it adds to a file
// allowed and keeping it as the copy of the allowed rules (see
// hubAllowRecorder), as `hostrunner allow` does, for the request processes
// to serve; without, it does not reread, as a Server without
// daemon.WithReread.
//
// With reread, it also rereads the rules file by itself once it changes,
// as a daemon does (see watchRulesOptions), so that its session is told of
// an edit not allowed; one the request processes serve the copy of the
// last allowed rules over as the hub starts it reports from the start
// (daemon.WithRulesNotAllowed), as they do, so that the session is told of
// it as it starts serving; the hub also records the allow request of that
// content, and logs it when it recorded it (see reportRulesNotAllowed), as
// a request process does, so that a session that starts before any request
// process ran over it has the request recorded, and the request processes
// that run later do not record it again.
//
// A runtime directory without an activation socket has no hub: ok is
// false. Rules that are not allowed, with no allowed copy to serve
// instead, are an error, as is any step that fails; an approval socket
// another hub listens on already is one wrapping
// transport.ErrAlreadyListening.
func approvalHub(version, unitDir string) func(ctx context.Context, socket string, after uint64, inherited net.Listener) (func(context.Context) error, bool, error) {
	return func(_ context.Context, socket string, after uint64, inherited net.Listener) (func(context.Context) error, bool, error) {
		dir := launch.RuntimeDir(socket)
		if _, found, err := activation.Lookup(dir, unitDir); err != nil || !found {
			return nil, false, err
		}
		h, err := prepareHub(dir, version, socket)
		if err != nil {
			return nil, false, err
		}
		serveHub, err := h.listen(after, inherited)
		if err != nil {
			return nil, false, err
		}
		return serveHub, true, nil
	}
}

// preparedHub is the hub of the approval session on socket, the approval
// socket of the runtime directory dir, as prepareHub prepares it: all a
// request process of dir would have, checked before the hub listens, so
// that a hub that cannot serve takes no socket and opens no log.
type preparedHub struct {
	dir, socket string
	cfg         serveConfig
	mapper      *workspace.Mapper
	served      servedRules
	standing    daemon.StandingFiles
}

// prepareHub prepares the hub of the approval socket socket of the runtime
// directory dir, of build version, as a request process of dir is prepared
// (see prepareRequest), with the rules it would serve (see selectServed)
// and the standing approvals files of dir (see requestApprovals), and
// checks that the approval socket lies outside the workspace (see
// checkApprovalSocket). Any step that fails is the error.
func prepareHub(dir, version, socket string) (preparedHub, error) {
	cfg, _, record, err := prepareRequest(dir, version)
	if err != nil {
		return preparedHub{}, err
	}
	mapper, err := workspace.NewMapper(cfg.workspace, cfg.containerWorkspace)
	if err != nil {
		return preparedHub{}, err
	}
	served, err := selectServed(cfg, record)
	if err != nil {
		return preparedHub{}, err
	}
	_, standing, err := requestApprovals(cfg)
	if err != nil {
		return preparedHub{}, err
	}
	if err := checkApprovalSocket(cfg.workspace, socket); err != nil {
		return preparedHub{}, err
	}
	return preparedHub{dir: dir, socket: socket, cfg: cfg, mapper: mapper, served: served, standing: standing}, nil
}

// options returns the options of the Server that is hub h, serving the
// approval socket l, numbering its requests after after and logging to
// log: those of a request process (see serverOptions), the hub's own
// (daemon.WithApprovals, daemon.WithHub), with reread the reread of the
// rules file and the allow of a rule added (see rereadRulesFile,
// hubAllowRecorder) and the watch of the rules file (see
// watchRulesOptions), and the rules not allowed it serves the copy of the
// allowed rules over (daemon.WithRulesNotAllowed). It records and writes
// nothing.
func (h preparedHub) options(l net.Listener, after uint64, log *slog.Logger) []daemon.Option {
	cfg := h.cfg
	opts := append(serverOptions(cfg), daemon.WithApprovals(l, cfg.RulesFile), daemon.WithHub(h.standing, after))
	if cfg.Reread {
		opts = append(opts, daemon.WithReread(h.served.policy.Digest(), rereadRulesFile(cfg)), daemon.WithAllowRecorder(hubAllowRecorder(cfg, log)))
	}
	opts = append(opts, watchRulesOptions(cfg)...)
	if h.served.over != "" {
		opts = append(opts, daemon.WithRulesNotAllowed(h.served.over))
	}
	return opts
}

// listen opens the daemon log of h's runtime directory and listens on its
// approval socket, or takes up inherited (transport.Unix.ListenOn), then
// records the allow request of rules not allowed (see
// reportRulesNotAllowed) and returns the ServeApprovals of the hub's
// Server (see options), which closes the log once it returns. A socket it
// cannot listen on closes the log and is the error, one wrapping
// transport.ErrAlreadyListening when another hub listens there.
func (h preparedHub) listen(after uint64, inherited net.Listener) (func(context.Context) error, error) {
	logFile, err := launch.OpenLog(filepath.Join(h.dir, launch.LogName))
	if err != nil {
		return nil, err
	}
	l, err := transport.Unix{Path: h.socket}.ListenOn(inherited)
	if err != nil {
		logFile.Close()
		return nil, err
	}
	log := slog.New(slog.NewTextHandler(logFile, nil)).With("hub_pid", os.Getpid())
	opts := h.options(l, after, log)
	if h.served.over != "" {
		reportRulesNotAllowed(h.cfg, log, h.served.over)
	}
	srv := daemon.New(h.mapper, h.served.policy, log, opts...)
	return func(ctx context.Context) error {
		defer logFile.Close()
		return srv.ServeApprovals(ctx)
	}, nil
}

// hubAllowRecorder returns what the hub of cfg records the allow of a rule
// added with (daemon.WithAllowRecorder), in place of the one of
// allowOptions: the same allow (allow.Store.AllowAddedRule), and then, for
// each runtime directory it allowed whose activation socket up armed, the
// content of the rules file allowed as the copy of its last allowed rules
// (see keepRulesCopies), as `hostrunner allow` keeps it, so that its
// request processes serve the rule added over a later edit not allowed.
// The content is read from the rules file again; one that has another
// digest by then is not kept. A copy not kept is logged to log as a
// warning and fails nothing: the request processes check the allow of the
// copy they serve, so an older copy only keeps them on the rules allowed
// before.
func hubAllowRecorder(cfg serveConfig, log *slog.Logger) func(writtenOver allow.Scope, digest string) error {
	place := servePlace(cfg)
	return func(writtenOver allow.Scope, digest string) error {
		allowed, err := cfg.allows.AllowAddedRule(place, writtenOver, digest)
		if !allow.OnlyWarns(err) {
			return err
		}
		if copyErr := keepAddedRule(cfg, allowed, digest); copyErr != nil {
			log.Warn("copy of the allowed rules not kept", "file", cfg.RulesFile, "digest", digest, "error", copyErr)
		}
		return err
	}
}

// keepAddedRule keeps the content of the rules file of cfg, which must
// have digest, as the copy of the last allowed rules of each of allowed
// (see keepRulesCopies).
func keepAddedRule(cfg serveConfig, allowed []allow.Entry, digest string) error {
	got, data, err := rules.FileDigest(os.DirFS(filepath.Dir(cfg.RulesFile)), filepath.Base(cfg.RulesFile))
	if err != nil {
		return err
	}
	if got != digest {
		return errors.New("the rules file changed since the rule was added: digest " + got)
	}
	checked := make([]checkedRequest, len(allowed))
	for i, e := range allowed {
		checked[i] = checkedRequest{entry: e, content: data}
	}
	return keepRulesCopies(allowed, checked)
}

// requestApprovals returns where the approvals of the request processes of
// cfg go (ADR 0014): the approval socket of their runtime directory, the
// directory of cfg's socket, beside it as a daemon's is (see serve), where
// the hub of an approval session listens, and the standing approvals
// files beside it as the allow store keys it (allow.Canonical), as `up`
// names the files beside it. A runtime directory that cannot be resolved is
// an error.
func requestApprovals(cfg serveConfig) (socket string, standing daemon.StandingFiles, err error) {
	dir := servePlace(cfg).RuntimeDir
	base, err := allow.Canonical(dir)
	if err != nil {
		return "", daemon.StandingFiles{}, err
	}
	return launch.ApprovalSocket(dir), daemon.StandingFiles{Path: activation.StandingFile(base), Lock: activation.StandingLockFile(base)}, nil
}
