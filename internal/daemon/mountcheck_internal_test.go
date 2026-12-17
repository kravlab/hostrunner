package daemon

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kravlab/hostrunner/internal/mountcheck"
	"github.com/kravlab/hostrunner/internal/protocol"
	"github.com/kravlab/hostrunner/internal/rules"
	"github.com/kravlab/hostrunner/internal/workspace"
)

// mountCheckServer returns a Server with approvals that makes check the
// live check of every request (see WithMountCheck), its attach-time check
// passed, served by a session that reads the notices of failed checks, its
// frames going to the peer it returns. Its rules allow echo with no
// arguments, requiring echoRequirements, and `echo plain` with any,
// requiring none. opts come after the options it sets.
func mountCheckServer(t *testing.T, check MountCheck, opts ...Option) (*Server, net.Conn) {
	t.Helper()
	mapper, err := workspace.NewMapper(t.TempDir(), "/workspaces/app")
	if err != nil {
		t.Fatal(err)
	}
	p, err := rules.Parse([]byte("rules:\n" +
		"  - command: echo\n    args: none\n    mounts:\n      .git: mounted\n      .git/config: read-only\n" +
		"  - command: echo plain\n    args: any\n"))
	if err != nil {
		t.Fatal(err)
	}
	s := New(mapper, p, slog.New(slog.DiscardHandler), append([]Option{WithApprovals(nil, ""), WithMountCheck("turn it off", check)}, opts...)...)
	s.MountChecked(time.Time{}, nil)
	c, peer := newSession(t, false)
	c.readsMountCheck.Store(true)
	s.approvals.serving = c
	return s, peer
}

// protectedStage returns the per-request mount check whose protected-path
// stage returns what check does, and whose requirements stage passes.
func protectedStage(check func(ctx context.Context) error) MountCheck {
	return func(ctx context.Context) (MountRequirementsCheck, error) {
		if err := check(ctx); err != nil {
			return nil, err
		}
		return func([]rules.MountRequirement) error { return nil }, nil
	}
}

// writableAt returns the failure of a check that finds the container path
// /workspaces/app/.devcontainer writable, its host source source: failures
// with different sources have the same path and reason.
func writableAt(source string) *mountcheck.WritableError {
	return &mountcheck.WritableError{Container: "c0ffee", Path: "/host/app/.devcontainer", Source: source, ContainerPath: "/workspaces/app/.devcontainer"}
}

// TestFailureKeyNamesTheStageOfItsFailure checks that failureKey keys a
// failure as of the stage it is given, whatever its error, with the kind
// that stage gives it, and that only the requirements stage keys the rule.
func TestFailureKeyNamesTheStageOfItsFailure(t *testing.T) {
	failure := mountcheck.RequirementFailure{Container: "c0ffee", Path: ".git", ContainerPath: "/workspaces/app/.git"}
	unreadable := &mountcheck.UnreadableError{Container: "c0ffee", Err: errors.New("gone")}
	tests := []struct {
		name     string
		failure  error
		stage    mountStage
		rule     string
		wantKind mountFailureKind
	}{
		{"not mounted", &mountcheck.NotMountedError{RequirementFailure: failure}, stageRequirements, "git", mountNotMounted},
		{
			"not read-only",
			&mountcheck.ReadOnlyRequirementError{RequirementFailure: failure},
			stageRequirements,
			"git",
			mountNotReadOnly,
		},
		{"requirement uncheckable", errors.New("boom"), stageRequirements, "git", mountRequirementUncheckable},
		{"writable", writableAt("/host/app"), stageProtected, "", mountWritable},
		{
			"reachable",
			&mountcheck.ReachableError{
				Container:     "c0ffee",
				Path:          "/host/app.env",
				Source:        "/host/app",
				ContainerPath: "/workspaces/app.env",
			},
			stageProtected,
			"",
			mountReachable,
		},
		{"unreadable", unreadable, stageProtected, "", mountUnreadable},
		{"uncheckable", errors.New("boom"), stageProtected, "", mountUncheckable},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			key := failureKey(tt.failure, tt.stage, tt.rule)
			if key.kind != tt.wantKind {
				t.Fatalf("got kind %q, want %q", key.kind, tt.wantKind)
			}
			if key.stage != tt.stage {
				t.Fatalf("got stage %v, want %v", key.stage, tt.stage)
			}
			if got := key.ofRequirements(); got != (tt.stage == stageRequirements) {
				t.Fatalf("ofRequirements() = %v, want %v", got, tt.stage == stageRequirements)
			}
			if key.rule != tt.rule {
				t.Fatalf("got rule %q, want %q", key.rule, tt.rule)
			}
		})
	}
}

// TestAFailureNamingNoContainerIsWordedForNoContainer checks that the
// refusal of a failed protected-path check whose error names no container
// says "the container", and never "another container", whether or not the
// request is identified as an armed container's: there is no container to
// compare it with.
func TestAFailureNamingNoContainerIsWordedForNoContainer(t *testing.T) {
	const want = "the daemon cannot check the mounts of the container: every command is refused"
	identified := requester(func() (string, bool) { return "beef", true })
	tests := []struct {
		name string
		who  requester
	}{
		{"unidentified", nil},
		{"identified", identified},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m := &mountState{}

			r := m.failureRefusal(errors.New("boom"), stageProtected, "", tt.who)

			if got := strings.TrimSuffix(r.message, fmt.Sprintf(mountOffForm, m.offHint)); got != want {
				t.Fatalf("got message %q, want %q before the way to turn the check off", r.message, want)
			}
		})
	}
}

// TestSendMountCheckFailedSendsTheNoticeToASessionThatReadsIt checks the
// frame sendMountCheckFailed sends, and that it sends none to a session
// that does not read it.
func TestSendMountCheckFailedSendsTheNoticeToASessionThatReadsIt(t *testing.T) {
	type frame struct {
		t protocol.FrameType
		v any
	}
	for _, reads := range []bool{true, false} {
		var c sessionConn
		c.readsMountCheck.Store(reads)
		var sent []frame
		send := func(t protocol.FrameType, v any) error {
			sent = append(sent, frame{t, v})
			return nil
		}
		if err := c.sendMountCheckFailed(send, "boom", "git"); err != nil {
			t.Fatal(err)
		}
		want := []frame{{protocol.FrameMountCheckFailed, protocol.MountCheckFailed{Error: "boom", Rule: "git"}}}
		if !reads {
			want = nil
		}
		if !slices.Equal(sent, want) {
			t.Fatalf("reads %v: sent %+v, want %+v", reads, sent, want)
		}
	}
}

// TestSendMountCheckFailedReturnsTheErrorOfSend checks that a frame the
// session does not take is reported.
func TestSendMountCheckFailedReturnsTheErrorOfSend(t *testing.T) {
	var c sessionConn
	c.readsMountCheck.Store(true)
	gone := errors.New("gone")
	err := c.sendMountCheckFailed(func(protocol.FrameType, any) error { return gone }, "boom", "")
	if !errors.Is(err, gone) {
		t.Fatalf("got %v, want %v", err, gone)
	}
}

// loggedRecords is a slog.Handler that keeps every record logged, for a
// test to read while the server still logs. It keeps no attributes or
// groups added by With.
type loggedRecords struct {
	mu      sync.Mutex
	records []slog.Record
}

// Enabled reports that every level is kept.
func (h *loggedRecords) Enabled(context.Context, slog.Level) bool { return true }

// Handle keeps r.
func (h *loggedRecords) Handle(_ context.Context, r slog.Record) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.records = append(h.records, r.Clone())
	return nil
}

// WithAttrs returns h, dropping attrs.
func (h *loggedRecords) WithAttrs([]slog.Attr) slog.Handler { return h }

// WithGroup returns h, dropping the group.
func (h *loggedRecords) WithGroup(string) slog.Handler { return h }

// waitReason waits until a record with message msg is logged and returns
// its "reason" attribute, failing the test if none is within a few
// seconds.
func (h *loggedRecords) waitReason(t *testing.T, msg string) string {
	t.Helper()
	return h.waitAttr(t, msg, "reason")
}

// waitAttr waits until a record with message msg is logged and returns its
// attribute key as text, "" when it has none, failing the test if none is
// within a few seconds.
func (h *loggedRecords) waitAttr(t *testing.T, msg, key string) string {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		h.mu.Lock()
		for _, r := range h.records {
			if r.Message != msg {
				continue
			}
			value := ""
			r.Attrs(func(a slog.Attr) bool {
				if a.Key == key {
					value = a.Value.String()
					return false
				}
				return true
			})
			h.mu.Unlock()
			return value
		}
		h.mu.Unlock()
		if time.Now().After(deadline) {
			t.Fatalf("no %q was logged", msg)
		}
		time.Sleep(time.Millisecond)
	}
}

// approvedRunLastCheck approves an --ask of `echo hi` on a server whose
// per-request mount check passes the --ask's own check and makes last the
// check right before the approved run starts, under the daemon context,
// which stop cancels. It returns the records the server logged.
func approvedRunLastCheck(
	t *testing.T,
	last func(ctx context.Context) error,
	stop func(cancel context.CancelFunc),
) *loggedRecords {
	t.Helper()
	var calls atomic.Int32
	s, peer := mountCheckServer(t, protectedStage(func(ctx context.Context) error {
		if calls.Add(1) == 1 {
			return nil
		}
		return last(ctx)
	}))
	collectFrames(peer)
	logged := &loggedRecords{}
	s.log = slog.New(logged)
	daemonCtx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	daemonEnd, client := net.Pipe()
	t.Cleanup(func() { client.Close() })
	go s.ServeConn(daemonCtx, daemonEnd)
	if err := protocol.WriteJSON(client, protocol.FrameAsk, protocol.Ask{Request: echoRequest("echo", "hi")}); err != nil {
		t.Fatal(err)
	}
	frames := collectFrames(client)
	id := waitingID(t, s)
	if why, _ := s.approvals.answer(s.approvals.serving, protocol.Answer{ID: id, Scope: protocol.ScopeOnce}); why != "" {
		t.Fatalf("the answer was not taken: %s", why)
	}
	stop(cancel)
	<-frames
	return logged
}

// TestAnApprovedRunWhoseLastCheckAStopCutsShortIsLoggedAsDraining checks
// that an approved run that does not start because the daemon stops while
// its last mount check runs is logged as such, not as a failed check.
func TestAnApprovedRunWhoseLastCheckAStopCutsShortIsLoggedAsDraining(t *testing.T) {
	started := make(chan struct{})
	logged := approvedRunLastCheck(t, func(ctx context.Context) error {
		close(started)
		<-ctx.Done()
		return ctx.Err()
	}, func(cancel context.CancelFunc) {
		<-started
		cancel()
	})
	if got := logged.waitReason(t, "approval not run"); got != string(endedDraining) {
		t.Fatalf("logged reason %q, want %q", got, endedDraining)
	}
}

// TestAnApprovedRunWhoseLastCheckFailsIsLoggedAsAFailedCheck checks that an
// approved run its last mount check refuses is logged as refused by the
// check.
func TestAnApprovedRunWhoseLastCheckFailsIsLoggedAsAFailedCheck(t *testing.T) {
	logged := approvedRunLastCheck(t, func(context.Context) error {
		return writableAt("/host/app")
	}, func(context.CancelFunc) {})
	if got := logged.waitReason(t, "approval not run"); got != string(endedMountCheck) {
		t.Fatalf("logged reason %q, want %q", got, endedMountCheck)
	}
}

// noticedFailures closes the session of s and returns the failed checks it
// was told of, in order.
func noticedFailures(t *testing.T, s *Server, frames <-chan []protocol.Frame) []protocol.MountCheckFailed {
	t.Helper()
	s.approvals.serving.conn.Close()
	var told []protocol.MountCheckFailed
	for _, f := range <-frames {
		told = append(told, decoded[protocol.MountCheckFailed](t, f, protocol.FrameMountCheckFailed))
	}
	return told
}

// noticed closes the session of s and returns the error texts of the
// failed checks it was told of, in order.
func noticed(t *testing.T, s *Server, frames <-chan []protocol.Frame) []string {
	t.Helper()
	var texts []string
	for _, m := range noticedFailures(t, s, frames) {
		texts = append(texts, m.Error)
	}
	return texts
}

// A live check made under a done context, as the daemon stops, refuses
// the request as a stopping daemon does: its result is neither recorded
// nor told to the session, which is told of the next failure, with the
// same path and reason, as of a new one.
func TestARequestMountCheckAsTheDaemonStopsRefusesItAsStopping(t *testing.T) {
	var calls atomic.Int32
	stopping, next := writableAt("/host/first"), writableAt("/host/next")
	s, peer := mountCheckServer(t, protectedStage(func(context.Context) error {
		if calls.Add(1) == 1 {
			return stopping
		}
		return next
	}))
	frames := collectFrames(peer)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	r := s.mount.requestRefusal(ctx, nil, nil)
	if r == nil || r.code != protocol.ExitHostrunError || r.message != drainingMessage || !errors.Is(r.err, errDraining) {
		t.Fatalf("got %+v, want the refusal of a stopping daemon", r)
	}
	if r := s.mount.requestRefusal(context.Background(), nil, nil); r == nil || r.code != protocol.ExitRejected {
		t.Fatalf("got %+v, want the refusal of a failed check", r)
	}
	if got := noticed(t, s, frames); len(got) != 1 || got[0] != next.Error() {
		t.Fatalf("the session was told of %q, want of %q alone", got, next.Error())
	}
}

// Concurrent live checks are recorded in the order they started: a
// failure that ends after a later check passed is stale, so the session
// is not told of it, and the next failure with its path and reason is
// told as a new one. The stale check still refuses its own request.
func TestAStaleRequestMountCheckIsNotRecorded(t *testing.T) {
	var calls atomic.Int32
	started, release := make(chan struct{}), make(chan struct{})
	stale, later := writableAt("/host/stale"), writableAt("/host/later")
	s, peer := mountCheckServer(t, protectedStage(func(context.Context) error {
		switch calls.Add(1) {
		case 1:
			close(started)
			<-release
			return stale
		case 2:
			return nil
		}
		return later
	}))
	frames := collectFrames(peer)
	first := make(chan *refusal, 1)
	go func() { first <- s.mount.requestRefusal(context.Background(), nil, nil) }()
	<-started
	if r := s.mount.requestRefusal(context.Background(), nil, nil); r != nil {
		t.Fatalf("got %+v, want the later check to pass", r)
	}
	close(release)
	if r := <-first; r == nil || r.code != protocol.ExitRejected {
		t.Fatalf("got %+v, want the stale check to refuse its own request", r)
	}
	if r := s.mount.requestRefusal(context.Background(), nil, nil); r == nil {
		t.Fatal("the next check passed, want it to fail")
	}
	if got := noticed(t, s, frames); len(got) != 1 || got[0] != later.Error() {
		t.Fatalf("the session was told of %q, want of %q alone", got, later.Error())
	}
}

// configLabel is the devcontainer.config_file label of the failing
// container of namedFailures: a host path, which a refusal never names.
const configLabel = "/host/app/.devcontainer/devcontainer.json"

// namedFailure is a failed mount check of the container c0ffee that names
// it, made by check, with the hostrun messages of its refusal: the, for a
// request not identified as another armed container's, and another, for
// one that is.
type namedFailure struct {
	name         string
	failure      error
	check        MountCheck
	the, another string
}

// namedFailures returns a namedFailure of each kind that names the
// container, by its name "app-1", and one of a container without a name,
// which is named by its ID.
func namedFailures() []namedFailure {
	const off = "; a human on the host can turn the mount check off: turn it off"
	requirement := func(path string) mountcheck.RequirementFailure {
		return mountcheck.RequirementFailure{Container: "c0ffee", Name: "app-1", ConfigFile: configLabel, Path: path, ContainerPath: "/workspaces/app/" + path}
	}
	protected := func(failure error) MountCheck { return protectedStage(func(context.Context) error { return failure }) }
	writable := &mountcheck.WritableError{Container: "c0ffee", Name: "app-1", ConfigFile: configLabel, Path: "/host/app/.devcontainer", Source: "/host/app", ContainerPath: "/workspaces/app/.devcontainer"}
	unnamed := &mountcheck.WritableError{Container: "c0ffee", ConfigFile: configLabel, Path: "/host/app/.devcontainer", Source: "/host/app", ContainerPath: "/workspaces/app/.devcontainer"}
	reachable := &mountcheck.ReachableError{
		Container:     "c0ffee",
		Name:          "app-1",
		ConfigFile:    configLabel,
		Path:          "/host/app.env",
		Source:        "/host/app",
		ContainerPath: "/workspaces/app.env",
	}
	unreadable := &mountcheck.UnreadableError{Container: "c0ffee", Name: "app-1", ConfigFile: configLabel, Err: errors.New("no such process")}
	unresolvable := &mountcheck.UnresolvableError{Container: "c0ffee", Name: "app-1", ConfigFile: configLabel, Path: "/host/app/link", Err: errors.New("too many levels of symbolic links")}
	notMounted := &mountcheck.NotMountedError{RequirementFailure: requirement(".git")}
	notReadOnly := &mountcheck.ReadOnlyRequirementError{RequirementFailure: requirement(".git/config"), Source: "/host/app/.git/config"}
	const requirementUncheckableThe = `the daemon cannot check the mounts of the container "app-1" that rule "echo" requires: the command is refused`
	const requirementUncheckableAnother = `the daemon cannot check the mounts of another container ("app-1") that rule "echo" requires: the command is refused`
	const requirementUncheckableNone = `the daemon cannot check the mounts of the container that rule "echo" requires: the command is refused`
	return []namedFailure{
		{
			"writable", writable, protected(writable),
			`the container "app-1" can write /workspaces/app/.devcontainer, so it could change the daemon's configuration: every command is refused until it is mounted read-only` + off,
			`another container ("app-1") can write /workspaces/app/.devcontainer, so it could change the daemon's configuration: every command is refused until it is mounted read-only` + off,
		},
		{
			"writable unnamed", unnamed, protected(unnamed),
			`the container c0ffee can write /workspaces/app/.devcontainer, so it could change the daemon's configuration: every command is refused until it is mounted read-only` + off,
			`another container (c0ffee) can write /workspaces/app/.devcontainer, so it could change the daemon's configuration: every command is refused until it is mounted read-only` + off,
		},
		{
			"reachable", reachable, protected(reachable),
			`the container "app-1" can reach /workspaces/app.env, which holds the files the request process runs with ` +
				`(its environment, arm record, rules copy): every command is refused until no mount reaches it` + off,
			`another container ("app-1") can reach /workspaces/app.env, which holds the files the request process runs with ` +
				`(its environment, arm record, rules copy): every command is refused until no mount reaches it` + off,
		},
		{
			"unreadable", unreadable, protected(unreadable),
			`the daemon cannot read the mounts of the container "app-1" to check them: every command is refused` + off,
			`the daemon cannot read the mounts of another container ("app-1") to check them: every command is refused` + off,
		},
		{
			"uncheckable", unresolvable, protected(unresolvable),
			`the daemon cannot check the mounts of the container "app-1": every command is refused` + off,
			`the daemon cannot check the mounts of another container ("app-1"): every command is refused` + off,
		},
		{
			"not mounted", notMounted, failingRequirements(notMounted),
			`the container "app-1" does not have /workspaces/app/.git as a mount point of its own, which rule "echo" requires: the command is refused until it is mounted` + off,
			`another container ("app-1") does not have /workspaces/app/.git as a mount point of its own, which rule "echo" requires: the command is refused until it is mounted` + off,
		},
		{
			"not read-only", notReadOnly, failingRequirements(notReadOnly),
			`the container "app-1" can write /workspaces/app/.git/config, which rule "echo" requires to be read-only: the command is refused until it is mounted read-only` + off,
			`another container ("app-1") can write /workspaces/app/.git/config, which rule "echo" requires to be read-only: the command is refused until it is mounted read-only` + off,
		},
		{
			"requirement unreadable", unreadable, failingRequirements(unreadable),
			requirementUncheckableThe + off, requirementUncheckableAnother + off,
		},
		{
			"requirement uncheckable", unresolvable, failingRequirements(unresolvable),
			requirementUncheckableThe + off, requirementUncheckableAnother + off,
		},
		{
			"requirement uncheckable naming no container", unresolvableRequirement, failingRequirements(unresolvableRequirement),
			requirementUncheckableNone + off, requirementUncheckableNone + off,
		},
	}
}

// identifiedAs is the option that identifies every request as coming from
// the armed container id (see WithRequester).
func identifiedAs(id string) Option {
	return WithRequester(func(context.Context, net.Conn) (string, error) { return id, nil })
}

// requestOf is a request of frame type ft for echo, which the echo rule of
// mountCheckServer starts: for an --ask, one that rule refuses, so that a
// human would be asked.
func requestOf(ft protocol.FrameType) any {
	if ft == protocol.FrameAsk {
		return protocol.Ask{Request: echoRequest("echo", "hi")}
	}
	return echoRequest("echo")
}

// refusedWith has s serve a request of frame type ft (see requestOf) and
// returns the refusal its client gets, failing the test unless it gets
// that alone.
func refusedWith(t *testing.T, s *Server, ft protocol.FrameType) protocol.Error {
	t.Helper()
	got := <-served(t, s, ft, requestOf(ft))
	if len(got) != 1 {
		t.Fatalf("the client got frames %v, want its refusal alone", frameTypes(got))
	}
	return decoded[protocol.Error](t, got[0], protocol.FrameError)
}

// A failed mount check refuses a run, a dry run and an --ask with 126,
// naming the failing container, by its name or else its ID: as "another
// container" when the request is identified as coming from a different
// armed container, as "the container" when it is identified as that
// container, when its identification fails and without WithRequester.
func TestAMountCheckRefusalNamesTheFailingContainer(t *testing.T) {
	identifications := []struct {
		name    string
		opts    []Option
		another bool
	}{
		{"not identified", nil, false},
		{"identification failing", []Option{WithRequester(func(context.Context, net.Conn) (string, error) { return "", errors.New("no peer") })}, false},
		{"the failing container", []Option{identifiedAs("c0ffee")}, false},
		{"another armed container", []Option{identifiedAs("beef")}, true},
	}
	frameNames := map[protocol.FrameType]string{protocol.FrameRequest: "run", protocol.FrameDryRun: "dry run", protocol.FrameAsk: "ask"}
	for _, f := range namedFailures() {
		for _, id := range identifications {
			for _, ft := range []protocol.FrameType{protocol.FrameRequest, protocol.FrameDryRun, protocol.FrameAsk} {
				t.Run(f.name+"/"+id.name+"/"+frameNames[ft], func(t *testing.T) {
					s, peer := mountCheckServer(t, f.check, id.opts...)
					collectFrames(peer)
					want := f.the
					if id.another {
						want = f.another
					}

					e := refusedWith(t, s, ft)

					if e.Code != protocol.ExitRejected || e.Message != want {
						t.Fatalf("the client got %+v, want code %d, %q", e, protocol.ExitRejected, want)
					}
				})
			}
		}
	}
}

// recheckedMountState returns a mountState whose latest check, made now,
// ended with failure (nil: passed), and a request, id 1, waiting for an
// approval as one just enqueued.
func recheckedMountState(failure error) (m *mountState, r *approvalRequest) {
	a := &approvals{waiting: map[uint64]*approvalRequest{}, telling: map[uint64]protocol.EndReason{}, going: map[uint64]*approvedRun{}}
	m = &mountState{log: slog.New(slog.DiscardHandler), approvals: a, offHint: "turn it off"}
	m.checked(time.Now(), failure)
	r = &approvalRequest{session: &sessionConn{}, done: make(chan outcome, 1)}
	a.waiting[1] = r
	return m, r
}

// TestRecheckRefusesAnAskForTheFailedCheckWordedForItsRequester checks that
// recheck ends a request just enqueued, when the latest mount check failed,
// with the refusal of a request from its requester: naming the failing
// container as "the container" for a request not identified as another
// armed container's, and as another container for one that is, with exit
// code 126, and that it ends it as waiting no more.
func TestRecheckRefusesAnAskForTheFailedCheckWordedForItsRequester(t *testing.T) {
	f := namedFailures()[0]
	tests := []struct {
		name string
		who  requester
		want string
	}{
		{"the failing container", func() (string, bool) { return "c0ffee", true }, f.the},
		{"another armed container", func() (string, bool) { return "beef", true }, f.another},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m, r := recheckedMountState(f.failure)

			o, rechecked := m.recheck(1, r, tt.who)

			if !rechecked || o.ended != endedMountCheck || o.refused == nil {
				t.Fatalf("got %+v, %v; want the request ended for the mount check with a refusal", o, rechecked)
			}
			if o.refused.code != protocol.ExitRejected || o.refused.message != tt.want {
				t.Fatalf("refused with %d, %q; want %d, %q", o.refused.code, o.refused.message, protocol.ExitRejected, tt.want)
			}
			if _, waiting := m.approvals.waiting[1]; waiting {
				t.Fatal("the request still waits")
			}
		})
	}
}

// TestRecheckLeavesAnAskWhenTheCheckPassed checks that recheck ends nothing
// and returns false when the latest mount check passed.
func TestRecheckLeavesAnAskWhenTheCheckPassed(t *testing.T) {
	m, r := recheckedMountState(nil)

	o, rechecked := m.recheck(1, r, func() (string, bool) { return "beef", true })

	if rechecked || o.refused != nil {
		t.Fatalf("got %+v, %v; want the request left", o, rechecked)
	}
	if _, waiting := m.approvals.waiting[1]; !waiting {
		t.Fatal("the request no longer waits")
	}
}

// A request is identified only when a refusal of a failed mount check
// names the failing container, and then once: not for a pending check,
// not for a failure that names no container, not for a request that
// passes.
func TestARequestIsIdentifiedOnlyForARefusalNamingAContainer(t *testing.T) {
	writable := namedFailures()[0]
	tests := []struct {
		name      string
		check     MountCheck
		pending   bool
		wantCalls int32
	}{
		{"failure naming the container", writable.check, false, 1},
		{"pending", writable.check, true, 0},
		{"failure naming no container", failingRequirements(unresolvableRequirement), false, 0},
		{"passing", protectedStage(func(context.Context) error { return nil }), false, 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var calls atomic.Int32
			s, peer := mountCheckServer(t, tt.check, WithRequester(func(context.Context, net.Conn) (string, error) {
				calls.Add(1)
				return "beef", nil
			}))
			collectFrames(peer)
			if tt.pending {
				s.MountRearmed(time.Now())
			}

			<-served(t, s, protocol.FrameRequest, echoRequest("echo"))

			if got := calls.Load(); got != tt.wantCalls {
				t.Fatalf("the request was identified %d times, want %d", got, tt.wantCalls)
			}
		})
	}
}

// A request is identified under the context of the request, which ends
// with it, not under one that never ends.
func TestARequestIsIdentifiedUnderItsContext(t *testing.T) {
	ctxs := make(chan context.Context, 1)
	s, peer := mountCheckServer(t, namedFailures()[0].check, WithRequester(func(ctx context.Context, _ net.Conn) (string, error) {
		ctxs <- ctx
		return "beef", nil
	}))
	collectFrames(peer)
	<-served(t, s, protocol.FrameRequest, echoRequest("echo"))

	ctx := <-ctxs
	select {
	case <-ctx.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("the context identification got did not end with the request")
	}
}

// The refusal of a failed mount check never names a host path, though the
// failure's error does: its source, its protected path, the container's
// config file label.
func TestAMountCheckRefusalNamesNoHostPath(t *testing.T) {
	for _, f := range namedFailures() {
		for _, id := range []string{"c0ffee", "beef"} {
			t.Run(f.name+"/"+id, func(t *testing.T) {
				s, peer := mountCheckServer(t, f.check, identifiedAs(id))
				collectFrames(peer)

				e := refusedWith(t, s, protocol.FrameRequest)

				if !strings.Contains(f.failure.Error(), "/host/") {
					t.Fatalf("the failure %q names no host path to leave out", f.failure)
				}
				if strings.Contains(e.Message, "/host/") {
					t.Fatalf("the client got %q, which names a host path", e.Message)
				}
			})
		}
	}
}

// warningsOf is the option under which warnings hold (see WithWarnings).
func warningsOf(warnings ...Warning) Option {
	return WithWarnings(func() []Warning { return warnings })
}

// While the several-configs warning holds, the refusal of a failed mount
// check, of either stage, says that another config's container is armed
// and how `hostrunner up` selects one config, right before how to turn the
// check off; not while no warning or only another warning holds.
func TestAFailedMountCheckRefusalTellsOfSeveralConfigs(t *testing.T) {
	const (
		off  = "; a human on the host can turn the mount check off: turn it off"
		note = "; another devcontainer config's container is armed: --config-file or --devcontainer-id on hostrunner up selects one config"
	)
	warnings := []struct {
		name     string
		warnings []Warning
		told     bool
	}{
		{"several configs", []Warning{pickingNothing, severalConfigs}, true},
		{"no warning", nil, false},
		{"another warning only", []Warning{pickingNothing}, false},
		{"unknown kind only", []Warning{{Text: "a warning of no known kind"}}, false},
	}
	for _, f := range namedFailures() {
		for _, w := range warnings {
			t.Run(f.name+"/"+w.name, func(t *testing.T) {
				s, peer := mountCheckServer(t, f.check, warningsOf(w.warnings...))
				collectFrames(peer)
				want := f.the
				if w.told {
					want = strings.TrimSuffix(f.the, off) + note + off
				}

				e := refusedWith(t, s, protocol.FrameRequest)

				if e.Code != protocol.ExitRejected || e.Message != want {
					t.Fatalf("the client got %+v, want code %d, %q", e, protocol.ExitRejected, want)
				}
			})
		}
	}
}

// The refusal of a pending mount check says nothing of several configs,
// even while that warning holds.
func TestAPendingMountCheckRefusalDoesNotTellOfSeveralConfigs(t *testing.T) {
	s, peer := mountCheckServer(t, namedFailures()[0].check, warningsOf(severalConfigs))
	collectFrames(peer)
	s.MountRearmed(time.Now())

	e := refusedWith(t, s, protocol.FrameRequest)

	const want = "the mount check has not run yet: the daemon has not attached to the container; retry"
	if e.Code != protocol.ExitHostrunError || e.Message != want {
		t.Fatalf("the client got %+v, want code %d, %q", e, protocol.ExitHostrunError, want)
	}
}

// failingAfter returns the per-request mount check whose protected-path
// stage passes its first passes calls, then fails with failure.
func failingAfter(passes int32, failure error) MountCheck {
	var calls atomic.Int32
	return protectedStage(func(context.Context) error {
		if calls.Add(1) <= passes {
			return nil
		}
		return failure
	})
}

// lastRefusal returns the refusal that ends frames, failing the test if
// they end otherwise.
func lastRefusal(t *testing.T, frames []protocol.Frame) protocol.Error {
	t.Helper()
	if len(frames) == 0 {
		t.Fatal("the client got no frame, want a refusal")
	}
	return decoded[protocol.Error](t, frames[len(frames)-1], protocol.FrameError)
}

// Every check that refuses a request names another armed container as the
// request's arrival check does: the attach-time state, the check right
// before a run starts, the last check of a dry run, the check after a
// human approved an --ask, and the checks of a repeat of a standing
// approval.
func TestEveryMountCheckOfARequestNamesAnotherContainer(t *testing.T) {
	writable := namedFailures()[0]
	tests := []struct {
		name string
		// refused serves a request on s, whose check is made by check, and
		// returns the frames its client gets.
		refused func(t *testing.T, s *Server) []protocol.Frame
		check   MountCheck
	}{
		{"attach-time state", func(t *testing.T, s *Server) []protocol.Frame {
			s.MountChecked(time.Time{}, writable.failure)
			return <-served(t, s, protocol.FrameRequest, echoRequest("echo"))
		}, writable.check},
		{"right before a run starts", func(t *testing.T, s *Server) []protocol.Frame {
			return <-served(t, s, protocol.FrameRequest, echoRequest("echo"))
		}, failingAfter(1, writable.failure)},
		{"last check of a dry run", func(t *testing.T, s *Server) []protocol.Frame {
			return <-served(t, s, protocol.FrameDryRun, echoRequest("echo"))
		}, failingAfter(1, writable.failure)},
		{"after an --ask was approved", func(t *testing.T, s *Server) []protocol.Frame {
			client := served(t, s, protocol.FrameAsk, protocol.Ask{Request: echoRequest("echo", "hi")})
			if why, _ := s.approvals.answer(s.approvals.serving, protocol.Answer{ID: waitingID(t, s), Scope: protocol.ScopeOnce}); why != "" {
				t.Fatalf("the answer was not taken: %s", why)
			}
			return <-client
		}, failingAfter(1, writable.failure)},
		{"right before a repeat starts", func(t *testing.T, s *Server) []protocol.Frame {
			req := echoRequest("echo", "hi")
			if _, ok, _ := s.approvals.grant(req, false, pathPasses{}, nil); !ok {
				t.Fatal("the standing approval was not granted")
			}
			return <-served(t, s, protocol.FrameRequest, req)
		}, failingAfter(1, writable.failure)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s, peer := mountCheckServer(t, tt.check, identifiedAs("beef"))
			collectFrames(peer)

			e := lastRefusal(t, tt.refused(t, s))

			if e.Code != protocol.ExitRejected || e.Message != writable.another {
				t.Fatalf("the client got %+v, want code %d, %q", e, protocol.ExitRejected, writable.another)
			}
		})
	}
}

// The daemon's log and the session's notice of a failed mount check name
// the failing container by its ID, name and config file, for the
// attach-time check and for a request's.
func TestAFailedMountCheckIsLoggedAndNoticedWithTheContainer(t *testing.T) {
	const text = `container c0ffee "app-1" (config file /host/app/.devcontainer/devcontainer.json) can write /host/app/.devcontainer: host /host/app is mounted writable at /workspaces/app/.devcontainer`
	writable := namedFailures()[0]
	tests := []struct {
		name    string
		fail    func(t *testing.T, s *Server)
		logged  string // the message of the log record
		wantErr string // its error
	}{
		{"attach-time check", func(t *testing.T, s *Server) {
			s.MountChecked(time.Time{}, writable.failure)
		}, "mount check failed: every command is refused", text},
		{"request's check", func(t *testing.T, s *Server) {
			<-served(t, s, protocol.FrameRequest, echoRequest("echo"))
		}, "request rejected", "mount check failed: " + text},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s, peer := mountCheckServer(t, writable.check)
			frames := collectFrames(peer)
			logged := &loggedRecords{}
			s.log = slog.New(logged)
			s.mount.(*mountState).log = s.log

			tt.fail(t, s)

			if got := logged.waitAttr(t, tt.logged, "error"); got != tt.wantErr {
				t.Fatalf("logged %q with error %q, want %q", tt.logged, got, tt.wantErr)
			}
			if got := noticed(t, s, frames); !slices.Equal(got, []string{text}) {
				t.Fatalf("the session was told of %q, want of %q", got, text)
			}
		})
	}
}
