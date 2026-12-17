package serving

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"os"
	"path/filepath"

	"github.com/kravlab/hostrunner/internal/activation"
	"github.com/kravlab/hostrunner/internal/allow"
	"github.com/kravlab/hostrunner/internal/approval"
	"github.com/kravlab/hostrunner/internal/daemon"
	"github.com/kravlab/hostrunner/internal/launch"
	"github.com/kravlab/hostrunner/internal/rules"
	"github.com/kravlab/hostrunner/internal/transport"
	"github.com/kravlab/hostrunner/internal/workspace"
)

// ApprovalHub returns the hub factory of `hostrunner approve` of build
// version (approval.Config.Hub) for the activation sockets whose units lie
// in unitDir (ADR 0014).
//
// For an approval socket whose runtime directory has an activation socket
// (activation.Lookup), the hub is prepared as a request process of that
// directory is (see prepareHub): same rules, options and standing approvals
// files, with the socket checked to lie outside the workspace. It listens on
// the socket, or takes up inherited, the listener the hub taken over handed
// the session, and returns the ServeApprovals of a Server that is the hub of
// the session there. That Server numbers its requests after after and logs
// to the daemon log of the directory, each line marked hub_pid, closing it
// once ServeApprovals returns.
//
// With reread, the hub rereads the rules file when the session adds a rule
// to it, allowing the rule and keeping the file as the copy of the allowed
// rules for the request processes to serve, as `hostrunner allow` does (see
// hubAllowRecorder); and when the file changes by itself, as a daemon does
// (see watchRulesOptions), so that the session is told of an edit not
// allowed. Without it, the hub does not reread.
//
// Content not allowed that the request processes serve the copy over is
// reported from the start (daemon.WithRulesNotAllowed), so the session is
// told of it as it starts serving. The hub also records and logs the allow
// request of that content (see reportRulesNotAllowed), so a session that
// starts before any request process ran over it has the request recorded and
// later request processes do not record it again.
//
// A runtime directory without an activation socket has no hub: ok is false.
// Rules not allowed with no allowed copy to serve instead, and any failing
// step, are an error; an approval socket another hub already listens on is
// one wrapping transport.ErrAlreadyListening.
func ApprovalHub(version, unitDir string) approval.HubFactory {
	return func(
		_ context.Context,
		socket string,
		after uint64,
		inherited net.Listener,
	) (func(context.Context) error, bool, error) {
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
	cfg         Config
	mapper      *workspace.Mapper
	served      servedRules
	standing    daemon.StandingFiles
}

// prepareHub prepares the hub of the approval socket socket of the runtime
// directory dir, of build version, as a request process of dir is prepared
// (see prepareRequest), with the rules it would serve (see selectServed)
// and the standing approvals files of dir it prepares (see
// requestApprovals), and checks that the approval socket lies outside the
// workspace (see checkApprovalSocket). Any step that fails is the error.
func prepareHub(dir, version, socket string) (preparedHub, error) {
	req, err := prepareRequest(dir, version)
	if err != nil {
		return preparedHub{}, err
	}
	cfg := req.cfg
	mapper, err := workspace.NewMapper(cfg.Workspace, cfg.ContainerWorkspace)
	if err != nil {
		return preparedHub{}, err
	}
	served, err := selectServed(cfg, req.record)
	if err != nil {
		return preparedHub{}, err
	}
	if err := checkApprovalSocket(cfg.Workspace, socket); err != nil {
		return preparedHub{}, err
	}
	return preparedHub{dir: dir, socket: socket, cfg: cfg, mapper: mapper, served: served, standing: req.standing}, nil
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
		opts = append(
			opts,
			daemon.WithReread(h.served.policy.Digest(), rereadRulesFile(cfg)),
			daemon.WithAllowRecorder(hubAllowRecorder(cfg, log)),
		)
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
// (see KeepRulesCopies), as `hostrunner allow` keeps it, so that its
// request processes serve the rule added over a later edit not allowed.
// The content is read from the rules file again; one that has another
// digest by then is not kept. A copy not kept is logged to log as a
// warning and fails nothing: the request processes check the allow of the
// copy they serve, so an older copy only keeps them on the rules allowed
// before.
func hubAllowRecorder(cfg Config, log *slog.Logger) func(writtenOver allow.Scope, digest string) error {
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
// (see KeepRulesCopies).
func keepAddedRule(cfg Config, allowed []allow.Entry, digest string) error {
	got, data, err := rules.FileDigest(os.DirFS(filepath.Dir(cfg.RulesFile)), filepath.Base(cfg.RulesFile))
	if err != nil {
		return err
	}
	if got != digest {
		return errors.New("the rules file changed since the rule was added: digest " + got)
	}
	checked := make([]CheckedRequest, len(allowed))
	for i, e := range allowed {
		checked[i] = CheckedRequest{Entry: e, Content: data}
	}
	return KeepRulesCopies(allowed, checked)
}

// requestApprovals returns where the approvals of the request processes of
// cfg go (ADR 0014): the approval socket of their runtime directory, the
// directory of cfg's socket, beside it as a daemon's is (see Serve), where
// the hub of an approval session listens, and the standing approvals
// files beside it as the allow store keys it (allow.Canonical), as `up`
// names the files beside it. A runtime directory that cannot be resolved is
// an error.
func requestApprovals(cfg Config) (socket string, standing daemon.StandingFiles, err error) {
	dir := servePlace(cfg).RuntimeDir
	base, err := allow.Canonical(dir)
	if err != nil {
		return "", daemon.StandingFiles{}, err
	}
	standing = daemon.StandingFiles{Path: activation.StandingFile(base), Lock: activation.StandingLockFile(base)}
	return launch.ApprovalSocket(dir), standing, nil
}
