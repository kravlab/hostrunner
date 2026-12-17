package client_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io/fs"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kravlab/hostrunner/internal/activation"
	"github.com/kravlab/hostrunner/internal/allow"
	"github.com/kravlab/hostrunner/internal/daemon"
	"github.com/kravlab/hostrunner/internal/launch"
	"github.com/kravlab/hostrunner/internal/rules"
	"github.com/kravlab/hostrunner/internal/serving"
	"github.com/kravlab/hostrunner/internal/settings"
	"github.com/kravlab/hostrunner/internal/settings/settingstest"
	"github.com/kravlab/hostrunner/internal/workspace"
)

// requestArm is how a perRequestMode harness arms its activation socket,
// as `hostrunner up` arms one with process: per-request (see
// upPerRequest).
type requestArm struct {
	// tune changes the settings up resolved, those of harnessSettings,
	// before it arms; nil keeps them.
	tune func(s *settings.Settings)
	// testAllows leaves the allow of the rules file to the test, as a
	// human on the host records it (hostrunner allow): the harness records
	// none, and keeps the content it arms with as the copy of the allowed
	// rules only.
	testAllows bool
	// injected serves each connection with a Server of the policy and
	// the options of the harness's setup (see serveInjected) instead of
	// the request process: for a mount check the test brings itself.
	injected bool
}

// harnessSettings are the settings `up` arms the request processes of a
// perRequestMode harness with, the rules file being rulesFile: the
// built-in ones (settingstest.Defaults) with process per-request and the
// mount check off, as no container runs whose mounts it could check, then
// changed by tune, when not nil.
func harnessSettings(rulesFile string, tune func(*settings.Settings)) settings.Settings {
	s := settingstest.Defaults(rulesFile)
	s.Process = settings.ProcessPerRequest
	s.MountCheck = false
	if tune != nil {
		tune(&s)
	}
	return s
}

// rulesFileOf is the rules file of a harness whose host workspace is
// hostRoot.
func rulesFileOf(hostRoot string) string {
	return filepath.Join(hostRoot, ".devcontainer", "hostrun.yaml")
}

// dataHomeOf is the XDG_DATA_HOME of the up that armed the runtime
// directory base, in which its request processes find their allow store
// (allow.Open).
func dataHomeOf(base string) string { return filepath.Join(base, "data") }

// allowStoreAt is the allow store of the request processes of the
// runtime directory base serving the host workspace given (see
// dataHomeOf), the place they check the allow of the rules file at
// rulesFile in, and the daemon settings of s the allow covers.
func allowStoreAt(base, given, rulesFile string, s settings.Settings) allowStore {
	return allowStore{
		store:      allow.Store{Dir: filepath.Join(dataHomeOf(base), "hostrunner", "allow")},
		workspace:  given,
		runtimeDir: base,
		rulesFile:  rulesFile,
		settings:   s.AllowedSettings(),
	}
}

// The suffixes of the files of a runtime directory in an allow store (see
// allowStore.storeFile).
const (
	allowFileSuffix   = ".json"         // its allow
	requestFileSuffix = ".request.json" // its pending request
)

// storeFile is the file of the runtime directory runtimeDir of a's
// workspace in a's store, as the store names it: in the directory named
// by the hex SHA-256 of the workspace's key, the hex SHA-256 of the
// runtime directory's key followed by suffix (allowFileSuffix or
// requestFileSuffix). Both keys are the paths themselves, which must be
// canonical (see realTempDir); the file need not exist. A test damages it
// to have the store fail as it does in production.
func (a allowStore) storeFile(runtimeDir, suffix string) string {
	hexOf := func(key string) string {
		sum := sha256.Sum256([]byte(key))
		return hex.EncodeToString(sum[:])
	}
	return filepath.Join(a.store.Dir, hexOf(a.workspace), hexOf(runtimeDir)+suffix)
}

// damageAllowFile makes the allow file of a's runtime directory in a's
// store, which must exist, one that is not valid: the store fails to
// check any allow there (allow.Store.Allowed) until an allow replaces it.
func damageAllowFile(t *testing.T, a allowStore) {
	t.Helper()
	path := a.storeFile(a.runtimeDir, allowFileSuffix)
	if _, err := os.Stat(path); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("not json\n"), 0o600); err != nil {
		t.Fatal(err)
	}
}

// fakeDocker is a container runtime that fails every command: what `serve
// --watch` needs in PATH to start (see serving.Prepare), which no request
// process of a harness calls, the mount check being off.
const fakeDocker = "#!/bin/sh\necho 'docker: no container runtime in this test' >&2\nexit 1\n"

// fakeDockerDir is the directory of the runtime directory base that holds
// fakeDocker (see installFakeDocker).
func fakeDockerDir(base string) string { return filepath.Join(base, "bin") }

// installFakeDocker puts fakeDocker in fakeDockerDir(base).
func installFakeDocker(t *testing.T, base string) {
	t.Helper()
	bin := fakeDockerDir(base)
	if err := os.MkdirAll(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bin, "docker"), []byte(fakeDocker), 0o755); err != nil {
		t.Fatal(err)
	}
}

// writeUpEnv writes the environment file of the runtime directory base as
// the up that arms it does: this process's environment, with XDG_DATA_HOME
// at dataHomeOf(base) and, last in PATH, fakeDockerDir(base), so that its
// request processes find their allow store there and a container runtime
// whatever the host has.
func writeUpEnv(base string) error {
	env := slices.DeleteFunc(os.Environ(), func(kv string) bool {
		return strings.HasPrefix(kv, "XDG_DATA_HOME=") || strings.HasPrefix(kv, "PATH=")
	})
	path := os.Getenv("PATH") + string(filepath.ListSeparator) + fakeDockerDir(base)
	env = append(env, "XDG_DATA_HOME="+dataHomeOf(base), "PATH="+path)
	return activation.WriteEnv(activation.EnvFile(base), env)
}

// upPerRequest leaves of the runtime directory base what `hostrunner up`
// leaves with process: per-request, short of starting its activation
// socket, which the harness's serveRequests stands in for: the
// environment file (see writeUpEnv), the arm record of the rules file of
// a as it is now, its content and digest, with the settings s and the
// arguments of serve up gives them (launch.ServeArgs), for the workspace
// given; that content as the copy of the allowed rules; and the units of
// the activation socket in unitDir, where a session looks for it. Unless
// testAllows, it also allows that content in a's store, as a human on the
// host does before up arms.
func upPerRequest(t *testing.T, a allowStore, given, unitDir string, s settings.Settings, testAllows bool) {
	t.Helper()
	base := a.runtimeDir
	digest, content, err := rules.FileDigest(os.DirFS(filepath.Dir(a.rulesFile)), filepath.Base(a.rulesFile))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := rules.FromContent(digest, content); err != nil {
		t.Fatalf("up arms only rules that load: %v", err)
	}
	installFakeDocker(t, base)
	if err := writeUpEnv(base); err != nil {
		t.Fatal(err)
	}
	socket := filepath.Join(base, launch.SocketName)
	upCfg := launch.Config{Dir: base, Workspace: given, ContainerWorkspace: containerRoot, Settings: s}
	record := activation.Record{
		ArmedAt:            time.Now(),
		RulesDigest:        digest,
		Rules:              content,
		Settings:           s.ArmSettings(),
		ServeArgs:          launch.ServeArgs(upCfg, socket)[1:], // without the subcommand, as up records them
		Workspace:          given,
		ContainerWorkspace: containerRoot,
	}
	if err := activation.WriteRecord(activation.RecordFile(base), record); err != nil {
		t.Fatal(err)
	}
	if testAllows {
		err = activation.WriteRulesCopy(a.copyFile(), digest, content)
	} else {
		err = a.keep(a.rulesFile, digest, content)
	}
	if err != nil {
		t.Fatal(err)
	}
	if err := activation.InstallUnits(unitDir, base, socket, "/usr/bin/hostrunner"); err != nil {
		t.Fatal(err)
	}
}

// writePolicyRules writes the rules file at rulesFile of a perRequestMode
// harness, which its request processes read (ADR 0014), from p, the
// policy its daemon would serve: the content of a contentPolicy, the
// anyArgsRules of allowAll, and no file for a laterPolicy, whose rules the
// test writes later (see harness.serveLater). Any other p is to be the
// rules file the harness's setup left, which must load as p.
func writePolicyRules(t *testing.T, rulesFile string, p daemon.Policy) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(rulesFile), 0o755); err != nil {
		t.Fatal(err)
	}
	write := func(content string) {
		if err := os.WriteFile(rulesFile, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	switch p := p.(type) {
	case contentPolicy:
		write(p.content)
	case allowAll:
		write(anyArgsRules)
	case *laterPolicy:
	case *rules.Policy:
		loaded, err := rules.Load(rulesFile)
		if err != nil {
			t.Fatal(err)
		}
		if loaded.Digest() != p.Digest() {
			t.Fatalf("the rules file holds digest %s, not the rules of digest %s the harness serves",
				loaded.Digest(), p.Digest())
		}
	default:
		t.Fatalf("a perRequestMode harness cannot write a rules file for the policy %T", p)
	}
}

// serveRequests serves l as an activation socket does: it hands each
// connection it accepts, in a goroutine of its own, to the request process
// of the runtime directory dir (serving.ServeRequest), which `hostrunner
// request` runs on the connection socket activation hands it, logging to
// log, so that no state outlives a request but what lies on disk; a
// request process that fails, having refused its request with 125, is
// reported to failed, as `hostrunner request` prints it on stderr. Before
// each request it writes the environment file again (see writeUpEnv), as
// if up had armed dir just then: the tests set the environment of the
// commands they run (t.Setenv) after the harness starts, which a daemon,
// started by up, reads live. Once ctx is cancelled it closes l and returns
// nil after every request it handed over is done; an accept error before
// then it returns, after those requests are done too.
func serveRequests(ctx context.Context, l net.Listener, dir string, log *slog.Logger, failed func(error)) error {
	return acceptRequests(ctx, l, func(conn net.Conn) {
		if err := writeUpEnv(dir); err != nil {
			conn.Close()
			failed(err)
			return
		}
		if err := serving.ServeRequest(ctx, conn, dir, "", log); err != nil {
			failed(err)
		}
	})
}

// serveInjected is serveRequests with each connection served by the
// ServeConn of a new Server of mapper, p, log and opts (daemon.New) in
// place of a request process: for the tests that bring the mount check
// themselves (daemon.WithMountCheck) and its attach-time result
// (harness.mountChecked), which a request process finds by inspecting the
// armed containers and reading their live mount tables from
// /proc/<pid>/mountinfo, which a test cannot fake. Each Server is handed to
// attach before it serves, as a request process gives it the attach-time
// mount check then (see attachResult).
func serveInjected(
	ctx context.Context, l net.Listener, mapper *workspace.Mapper, p daemon.Policy, log *slog.Logger,
	opts []daemon.Option, attach func(*daemon.Server),
) error {
	return acceptRequests(ctx, l, func(conn net.Conn) {
		srv := daemon.New(mapper, p, log, opts...)
		attach(srv)
		srv.ServeConn(ctx, conn)
	})
}

// acceptRequests hands each connection l accepts to serve, in a goroutine
// of its own. Once ctx is cancelled it closes l and returns nil after every
// serve it started is done; an accept error before then it returns, after
// those are done too.
func acceptRequests(ctx context.Context, l net.Listener, serve func(net.Conn)) error {
	defer l.Close()
	stop := context.AfterFunc(ctx, func() { l.Close() })
	defer stop()
	var requests sync.WaitGroup
	defer requests.Wait()
	for {
		conn, err := l.Accept()
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			return err
		}
		requests.Go(func() { serve(conn) })
	}
}

// serveLater has h serve the rules content from now on in place of the
// rules of lp, the policy h started with: its daemon, and in
// perRequestMode an injected hub (see harness.injectingHub), serve lp,
// which serveLater sets; in perRequestMode the request processes and the
// hub of `hostrunner approve` read the rules file, which it writes and
// allows as a human on the host edits and allows it.
func (h harness) serveLater(t *testing.T, lp *laterPolicy, content string) {
	t.Helper()
	lp.Policy = policy(t, content)
	h.serving.serveLater(t, h, content)
}

// injectingHub returns h with, in perRequestMode, the hub of a session a
// Server of the policy and the options of h's setup
// (perRequestHarness.injectedHub),
// logging where h's request processes do, in place of the one of
// `hostrunner approve`, which prepares its own from the runtime directory:
// for a test that gives the hub what no runtime directory can give it, a
// reread of a hand edit after the session asked whether to (see
// mode.handEditedRules), an allow recorder that fails, or no allow
// recorder. In daemonMode it returns h.
func (h harness) injectingHub() harness {
	h.serving = h.serving.injectingHub()
	return h
}

// logText is the log lines a test reads, as String gives them at the time.
type logText interface{ String() string }

// logs is the log lines of h a test reads, log being the destination of
// the logger h was started with: log itself in daemonMode, where the
// daemon writes all of them; in perRequestMode the lines of the request
// processes, which write to log, followed by those of the hub of a
// session, which writes to the daemon log of the runtime directory (see
// hubLogged).
func (h harness) logs(log *lockedBuffer) logText { return h.serving.logs(log) }

// hubPIDMark is the mark the hub of a session gives each line it logs:
// the pid of the session (serving.ApprovalHub), which the lines a test
// expects in either mode leave out.
var hubPIDMark = regexp.MustCompile(` hub_pid=\d+`)

// hubLogged is the log lines of a perRequestMode harness: those of its
// request processes, in requests, then those of the hub, in the daemon log
// at hubLog, without the hub's mark (hubPIDMark).
type hubLogged struct {
	requests *lockedBuffer
	hubLog   string
}

// String returns the lines of the request processes, then those the hub
// logged so far: none before a hub opened the daemon log; a log it cannot
// read is a line saying why.
func (l hubLogged) String() string {
	data, err := os.ReadFile(l.hubLog)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		data = []byte("the daemon log cannot be read: " + err.Error() + "\n")
	}
	return l.requests.String() + hubPIDMark.ReplaceAllString(string(data), "")
}

// anyArgsRules are the rules the request processes of a perRequestMode
// harness serve for allowAll, which no rules file can say: every command
// the tests of allowAll run, with any arguments, but a program named by a
// relative path, which no rule can name (see startAllowingAnyProgram).
const anyArgsRules = `rules:
  - command: cat
    args: any
  - command: echo
    args: any
  - command: head
    args: any
  - command: hostrunner-no-such-command
    args: any
  - command: printenv
    args: any
  - command: printf
    args: any
  - command: pwd
    args: any
  - command: sh
    args: any
  - command: sleep
    args: any
  - command: "true"
    args: any
  - command: /no/such/program
    args: any
`
