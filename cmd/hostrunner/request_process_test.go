package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kravlab/hostrunner/internal/activation"
	"github.com/kravlab/hostrunner/internal/activation/activationtest"
	"github.com/kravlab/hostrunner/internal/allow"
	"github.com/kravlab/hostrunner/internal/client"
	"github.com/kravlab/hostrunner/internal/launch"
	"github.com/kravlab/hostrunner/internal/rules"
	"github.com/kravlab/hostrunner/internal/selector"
	"github.com/kravlab/hostrunner/internal/testbin"
	"github.com/kravlab/hostrunner/internal/transport"
	"github.com/kravlab/hostrunner/internal/watch"
)

// binariesDir holds the hostrunner and hostrun binaries built for the
// tests of a request process; removeBinaries removes it.
var binariesDir string

// binaries builds hostrunner and hostrun once per test run, statically, as
// up installs the client only so, into one directory, which it returns:
// up installs the hostrun beside its hostrunner.
var binaries = sync.OnceValues(func() (string, error) {
	dir, err := os.MkdirTemp("", "hr-bin")
	if err != nil {
		return "", err
	}
	binariesDir = dir
	if err := testbin.Build(dir, []string{
		"github.com/kravlab/hostrunner/cmd/hostrunner",
		"github.com/kravlab/hostrunner/cmd/hostrun",
	}); err != nil {
		return "", err
	}
	return dir, nil
})

// removeBinaries removes what binaries built, if it ran.
func removeBinaries() {
	if binariesDir != "" {
		os.RemoveAll(binariesDir)
	}
}

// The container workspace of the tests of a request process, and the
// command timeout of each step they drive.
const (
	requestContainerWorkspace = "/workspaces/app"
	requestStepTimeout        = 30 * time.Second
)

// perRequest is a workspace served with process: per-request by the real
// hostrunner, end to end: its up writes the units for the fake systemctl,
// whose activator runs the real request process for each connection, and
// the watch finds the containers of a fake docker.
type perRequest struct {
	t         *testing.T
	bin       string   // the directory of hostrunner and hostrun
	base      string   // a short temporary directory holding the rest
	workspace string   // the workspace on the host
	rulesFile string   // its rules file
	dir       string   // the runtime directory
	dockerDir string   // the directory of the fake docker and of its containers
	upEnv     []string // what up runs with besides the test's environment
	systemctl *activationtest.Systemctl
}

// fakeDocker answers `ps` with the ID of each container in containers.json
// beside it and `inspect` with containers.json, as {{json}} lines; it has
// no volumes.
const fakeDocker = `#!/bin/sh
dir=$(dirname "$0")
case "$1" in
ps) [ -f "$dir/ids" ] && cat "$dir/ids"; exit 0 ;;
inspect) cat "$dir/containers.json"; exit 0 ;;
esac
echo "fake docker: unsupported $*" >&2
exit 1
`

// newPerRequest prepares a workspace with rules, the fake systemctl and
// docker first on PATH and XDG_RUNTIME_DIR, XDG_DATA_HOME (the allow store)
// and XDG_CONFIG_HOME (the host settings) in a temporary directory; up
// and the other commands of hostrunner run with the test's environment as
// they start, and upEnv. It uses t.Setenv, so the
// test cannot be parallel.
func newPerRequest(t *testing.T, rules string, upEnv ...string) *perRequest {
	t.Helper()
	bin, err := binaries()
	if err != nil {
		t.Fatalf("build hostrunner and hostrun: %v", err)
	}
	base, err := os.MkdirTemp("", "hrq") // short: the socket's path has a limit
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(base) })
	p := &perRequest{
		t:         t,
		bin:       bin,
		base:      base,
		workspace: filepath.Join(base, "ws"),
		dir:       filepath.Join(base, "rt"),
		dockerDir: filepath.Join(base, "docker"),
	}
	p.rulesFile = filepath.Join(p.workspace, ".devcontainer", "hostrunner-rules.yaml")
	for _, d := range []string{filepath.Dir(p.rulesFile), p.dockerDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	p.writeRules(rules)
	if err := os.WriteFile(filepath.Join(p.dockerDir, "docker"), []byte(fakeDocker), 0o700); err != nil {
		t.Fatal(err)
	}
	p.systemctl = activationtest.Install(t)
	t.Setenv("PATH", p.dockerDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("XDG_RUNTIME_DIR", filepath.Join(base, "xdg"))
	t.Setenv("XDG_DATA_HOME", filepath.Join(base, "data"))
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(base, "config"))
	t.Setenv("HOSTRUNNER_SETTINGS", "")
	t.Setenv("HOSTRUNNER_MOUNT_CHECK", "")
	p.upEnv = upEnv
	t.Cleanup(func() {
		if t.Failed() {
			if data, err := os.ReadFile(p.systemctl.RequestLog()); err == nil {
				t.Logf("stderr of the request processes:\n%s", data)
			}
			if data, err := os.ReadFile(filepath.Join(p.dir, launch.LogName)); err == nil {
				t.Logf("daemon log:\n%s", data)
			}
		}
	})
	return p
}

// writeRules writes rules to the rules file of p.
func (p *perRequest) writeRules(rules string) {
	p.t.Helper()
	if err := os.WriteFile(p.rulesFile, []byte(rules), 0o600); err != nil {
		p.t.Fatal(err)
	}
}

// hostrunner runs the hostrunner of p with args in its workspace, with the
// environment of up (see newPerRequest), and returns its stdout, its stderr and whether it
// exited 0.
func (p *perRequest) hostrunner(args ...string) (stdout, stderr string, ok bool) {
	p.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), requestStepTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, filepath.Join(p.bin, "hostrunner"), args...)
	cmd.Dir, cmd.Env = p.workspace, append(os.Environ(), p.upEnv...)
	var out, errOut bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errOut
	err := cmd.Run()
	if err != nil && !errors.As(err, new(*exec.ExitError)) {
		p.t.Fatalf("hostrunner %q: %v", args, err)
	}
	return out.String(), errOut.String(), err == nil
}

// up runs `hostrunner up` with process: per-request for p and, when the
// rules and settings are not allowed yet, `hostrunner allow` and up again,
// as a human on the host would.
func (p *perRequest) up() {
	p.t.Helper()
	args := []string{
		"up", "--process", "per-request", "--dir", p.dir,
		"--workspace", p.workspace, "--container-workspace", requestContainerWorkspace,
	}
	if _, stderr, ok := p.hostrunner(args...); ok {
		return
	} else if !strings.Contains(stderr, "are not allowed") {
		p.t.Fatalf("up: %s", stderr)
	}
	if _, stderr, ok := p.hostrunner("allow", p.workspace); !ok {
		p.t.Fatalf("allow: %s", stderr)
	}
	if _, stderr, ok := p.hostrunner(args...); !ok {
		p.t.Fatalf("up once allowed: %s", stderr)
	}
}

// container is a container of the fake docker, as its inspection prints it.
type container struct {
	ID        string            `json:"Id"`
	Name      string            `json:"Name"`
	Running   bool              `json:"Running"`
	Pid       int               `json:"Pid"`
	StartedAt time.Time         `json:"StartedAt"`
	Labels    map[string]string `json:"Labels"`
	Mounts    []containerMount  `json:"Mounts"`
}

// containerMount is a mount of a container of the fake docker.
type containerMount struct {
	Type        string `json:"Type"`
	Source      string `json:"Source"`
	Destination string `json:"Destination"`
	RW          bool   `json:"RW"`
}

// runContainer has the fake docker report one container of p's workspace
// running, started now, with mounts; its init process is the test's, so
// its live mount table is the test's (see writablePoint).
func (p *perRequest) runContainer(mounts ...containerMount) {
	p.t.Helper()
	p.runContainers(p.newContainer("c1", mounts...))
}

// newContainer returns a container of p's workspace named id, running,
// started now, with mounts; its init process is the test's, so its live
// mount table is the test's (see writablePoint).
func (p *perRequest) newContainer(id string, mounts ...containerMount) container {
	return container{
		ID: id, Name: "/" + id, Running: true, Pid: os.Getpid(), StartedAt: time.Now(),
		Labels: map[string]string{selector.LocalFolderLabel: p.workspace}, Mounts: mounts,
	}
}

// runContainers has the fake docker report cs, in that order, as the
// containers of p's workspace.
func (p *perRequest) runContainers(cs ...container) {
	p.t.Helper()
	var lines, ids []byte
	for _, c := range cs {
		line, err := json.Marshal(c)
		if err != nil {
			p.t.Fatal(err)
		}
		lines = append(append(lines, line...), '\n')
		ids = append(append(ids, c.ID...), '\n')
	}
	if err := os.WriteFile(filepath.Join(p.dockerDir, "containers.json"), lines, 0o600); err != nil {
		p.t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(p.dockerDir, "ids"), ids, 0o600); err != nil {
		p.t.Fatal(err)
	}
}

// safeMount mounts a directory outside the workspace writable at the
// container's root, which every mount table has: a container with it
// alone cannot write the workspace's configuration.
func (p *perRequest) safeMount() containerMount {
	p.t.Helper()
	other := filepath.Join(p.base, "other")
	if err := os.MkdirAll(other, 0o700); err != nil {
		p.t.Fatal(err)
	}
	return containerMount{Type: "bind", Source: other, Destination: "/", RW: true}
}

// writablePoint returns a mount point of the test process's live mount
// table whose topmost mount is writable, where a mount of the fake docker's
// container counts as writable (see mountcheck.Mounts.Check); it skips the
// test when there is none.
func writablePoint(t *testing.T) string {
	t.Helper()
	return topmostPoint(t, false)
}

// readOnlyPoint returns a mount point of the test process's live mount
// table whose topmost mount is read-only, where a mount of the fake docker's
// container counts as read-only; it skips the test when there is none.
func readOnlyPoint(t *testing.T) string {
	t.Helper()
	return topmostPoint(t, true)
}

// topmostPoint returns a mount point of the test process's live mount table
// whose topmost mount has the read-only flag readOnly; it skips the test
// when there is none.
func topmostPoint(t *testing.T, readOnly bool) string {
	t.Helper()
	table, err := watch.CLI{}.MountTable(context.Background(), os.Getpid())
	if err != nil {
		t.Fatal(err)
	}
	for i, m := range slices.Backward(table) {
		if m.ReadOnly != readOnly {
			continue
		}
		// The topmost mount at a point is the last in the table.
		if !slices.ContainsFunc(table[i+1:], func(later watch.MountPoint) bool { return later.Path == m.Path }) {
			return m.Path
		}
	}
	t.Skipf("no mount point with read-only %t in the mount table of the test process", readOnly)
	return ""
}

// run runs argv with the real client on the socket of p in the container
// workspace and returns its exit code, its stdout and its stderr.
func (p *perRequest) run(argv ...string) (code int, stdout, stderr string) {
	p.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), requestStepTimeout)
	defer cancel()
	var out, errOut strings.Builder
	code = client.Run(
		ctx,
		transport.Unix{Path: launch.Socket(p.dir)},
		argv,
		requestContainerWorkspace,
		strings.NewReader(""),
		&out,
		&errOut,
	)
	return code, out.String(), errOut.String()
}

// requestRules are the rules of the tests of a request process.
const requestRules = "rules:\n  - command: sh\n    args: any\n  - command: printenv\n    args: any\n"

// A request process runs a command on the host and answers with its
// output and exit code; it answers a dry run too.
func TestRequestProcessRunsACommandAndADryRun(t *testing.T) {
	p := newPerRequest(t, requestRules)
	p.runContainer(p.safeMount())
	p.up()

	if code, stdout, stderr := p.run("sh", "-c", "echo on the host; exit 3"); code != 3 || stdout != "on the host\n" {
		t.Errorf("run: got %d, %q, %q; want 3, the command's output", code, stdout, stderr)
	}
	if code, stdout, stderr := p.run("--dry-run", "sh", "-c", "exit 3"); code != 0 ||
		stderr != "hostrun: dry run: allowed by rule \"sh\"\n" {
		t.Errorf("dry run: got %d, %q, %q; want 0 and the dry run's report", code, stdout, stderr)
	}
}

// Two requests at once are served at once, each by a request process of
// its own: each command, started by its request process, prints that
// process's pid, creates its file and waits for the other's, which it
// sees only while both run.
func TestRequestProcessesServeConcurrentRequestsInProcessesOfTheirOwn(t *testing.T) {
	p := newPerRequest(t, requestRules)
	p.runContainer(p.safeMount())
	p.up()

	const waitForOther = `echo $PPID; : > "$1"; i=0; until [ -e "$2" ]; ` +
		`do i=$((i+1)); [ $i -gt 1000 ] && exit 9; sleep 0.01; done`
	type result struct {
		code           int
		stdout, stderr string
	}
	results := make([]result, 2)
	var wg sync.WaitGroup
	for i, files := range [][2]string{{"a", "b"}, {"b", "a"}} {
		wg.Go(func() {
			code, stdout, stderr := p.run("sh", "-c", waitForOther, "sh", files[0], files[1])
			results[i] = result{code, stdout, stderr}
		})
	}
	wg.Wait()
	for i, r := range results {
		if r.code != 0 {
			t.Errorf("request %d: got %d, %q, %q; want 0 once it saw the other's file", i, r.code, r.stdout, r.stderr)
		}
	}
	if results[0].stdout == "" || results[0].stdout == results[1].stdout {
		t.Errorf("the commands ran in request processes %q and %q, want two", results[0].stdout, results[1].stdout)
	}
}

// writableWorkspace mounts the workspace of p writable at point, a
// writable point of the live mount table (see writablePoint), so that the
// container can write the workspace's configuration.
func (p *perRequest) writableWorkspace(point string) containerMount {
	return containerMount{Type: "bind", Source: p.workspace, Destination: point, RW: true}
}

// A request process checks the mounts of the armed container before its
// request, as a daemon does: one that can write the workspace's
// configuration has a run and a dry run alike refused with 126, telling
// how a human on the host turns the check off, and nothing runs.
func TestRequestProcessRefusesAContainerThatCanWriteTheConfiguration(t *testing.T) {
	point := writablePoint(t)
	p := newPerRequest(t, requestRules)
	p.runContainer(p.writableWorkspace(point))
	p.up()

	for _, argv := range [][]string{{"sh", "-c", ": > ran"}, {"--dry-run", "sh", "-c", ": > ran"}} {
		code, _, stderr := p.run(argv...)
		if code != 126 || !strings.Contains(stderr, "mount_check: false in the host settings file") {
			t.Errorf("%q: got %d, %q; want 126 telling how to turn the mount check off", argv, code, stderr)
		}
		if strings.Contains(stderr, p.workspace) {
			t.Errorf("%q: the refusal %q names the host workspace", argv, stderr)
		}
	}
	if _, err := os.Stat(filepath.Join(p.workspace, "ran")); err == nil {
		t.Error("the command ran")
	}
}

// A request process words the refusal of a mount check that another armed
// container fails as a daemon does: it identifies the container the request
// comes from, "app", whose init process is the client's, so the container
// that can write the configuration is another container, "other".
func TestRequestProcessRefusalNamesAnotherArmedContainer(t *testing.T) {
	point := writablePoint(t)
	p := newPerRequest(t, requestRules)
	p.runContainers(p.newContainer("app", p.safeMount()), p.newContainer("other", p.writableWorkspace(point)))
	p.up()

	code, _, stderr := p.run("sh", "-c", ": > ran")

	if want := `another container ("other") can write`; code != 126 || !strings.Contains(stderr, want) {
		t.Errorf("got %d, %q; want 126 saying %q", code, stderr, want)
	}
}

// A request process finds the armed containers of two devcontainer configs,
// no container selector set, a warning, as a daemon's watcher does: the
// refusal of a mount check that one of them fails says that another
// devcontainer config's container is armed and how to select one config.
func TestRequestProcessRefusalSaysAnotherConfigsContainerIsArmed(t *testing.T) {
	point := writablePoint(t)
	p := newPerRequest(t, requestRules)
	app := p.newContainer("app", p.safeMount())
	other := p.newContainer("other", p.writableWorkspace(point))
	for _, c := range []container{app, other} {
		c.Labels[selector.ConfigFileLabel] = filepath.Join(p.workspace, ".devcontainer", c.ID, "devcontainer.json")
	}
	p.runContainers(app, other)
	p.up()

	code, _, stderr := p.run("sh", "-c", ": > ran")

	const want = "another devcontainer config's container is armed: " +
		"--config-file or --devcontainer-id on hostrunner up selects one config"
	if code != 126 || !strings.Contains(stderr, want) {
		t.Errorf("got %d, %q; want 126 saying %q", code, stderr, want)
	}
}

// The files beside the runtime directory a request process serves from are
// protected as the workspace's configuration is: a container that can
// write the copy of the allowed rules or the arm record, which holds the
// rules a request process without reread serves, has its request refused
// with 126 by the mount check, and nothing runs.
func TestRequestProcessRefusesAContainerThatCanWriteTheRulesItServes(t *testing.T) {
	point := writablePoint(t)
	for name, file := range map[string]func(dir string) string{
		"the copy of the allowed rules": activation.RulesCopyFile,
		"the arm record":                activation.RecordFile,
		"the environment file":          activation.EnvFile,
	} {
		t.Run(name, func(t *testing.T) {
			p := newPerRequest(t, requestRules)
			p.runContainer(containerMount{Type: "bind", Source: file(p.dir), Destination: point, RW: true})
			p.up()

			code, _, stderr := p.run("sh", "-c", ": > ran")
			if code != 126 || !strings.Contains(stderr, "mount_check: false in the host settings file") {
				t.Errorf("got %d, %q; want 126 from the mount check", code, stderr)
			}
			if _, err := os.Stat(filepath.Join(p.workspace, "ran")); err == nil {
				t.Error("the command ran")
			}
		})
	}
}

// The files beside the runtime directory a request process reads are
// hidden from the container, not only protected from its writes: a
// container that only reads them through a read-only mount of their
// directory has its request refused with 126 by the mount check, and
// nothing runs.
func TestRequestProcessRefusesAContainerThatCanReadTheFilesItReadsFrom(t *testing.T) {
	point := readOnlyPoint(t)
	p := newPerRequest(t, requestRules)
	p.runContainer(containerMount{Type: "bind", Source: p.base, Destination: point})
	p.up()

	code, _, stderr := p.run("sh", "-c", ": > ran")
	if code != 126 || !strings.Contains(stderr, "mount_check: false in the host settings file") {
		t.Errorf("got %d, %q; want 126 from the mount check", code, stderr)
	}
	if !strings.Contains(stderr, "which holds the files the request process runs with") ||
		strings.Contains(stderr, "cannot check the mounts") {
		t.Errorf("got %q; want the refusal to say the container can reach the files", stderr)
	}
	if _, err := os.Stat(filepath.Join(p.workspace, "ran")); err == nil {
		t.Error("the command ran")
	}
}

// The approvals of a request process are out of the container's reach as
// the files it reads from are: a container that only reads, through a
// read-only mount, the approval socket a session's hub listens on, the
// standing approvals file or its lock file has its request refused with
// 126 by the mount check, and nothing runs.
func TestRequestProcessRefusesAContainerThatCanReachItsApprovals(t *testing.T) {
	point := readOnlyPoint(t)
	for name, file := range map[string]func(dir string) string{
		"the approval socket":            launch.ApprovalSocket,
		"the standing approvals file":    activation.StandingFile,
		"the lock of standing approvals": activation.StandingLockFile,
	} {
		t.Run(name, func(t *testing.T) {
			p := newPerRequest(t, requestRules)
			p.runContainer(containerMount{Type: "bind", Source: file(p.dir), Destination: point})
			p.up()

			code, _, stderr := p.run("sh", "-c", ": > ran")
			if code != 126 || !strings.Contains(stderr, "mount_check: false in the host settings file") {
				t.Errorf("got %d, %q; want 126 from the mount check", code, stderr)
			}
			if _, err := os.Stat(filepath.Join(p.workspace, "ran")); err == nil {
				t.Error("the command ran")
			}
		})
	}
}

// With mount_check off in the host settings, a request process checks no
// mounts: the command of a container that can write the workspace's
// configuration runs.
func TestRequestProcessWithTheMountCheckOffRunsTheCommand(t *testing.T) {
	point := writablePoint(t)
	p := newPerRequest(t, requestRules)
	hostSettings := filepath.Join(p.base, "config", "hostrunner", "settings.yaml")
	if err := os.MkdirAll(filepath.Dir(hostSettings), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(hostSettings, []byte("mount_check: false\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	p.runContainer(p.writableWorkspace(point))
	p.up()

	if code, stdout, stderr := p.run("sh", "-c", "echo ran"); code != 0 || stdout != "ran\n" {
		t.Errorf("got %d, %q, %q; want the command to run", code, stdout, stderr)
	}
}

// Values of the variables the environment test sets: each distinct, so
// that the daemon log can be searched for it.
const (
	upOnlyValue      = "up-only-5d1e"
	bothUpValue      = "both-up-3a7c"
	bothManagerValue = "both-manager-8b21"
	managerOnlyValue = "manager-only-0f94"
	secretValue      = "secret-value-91c2"
)

// envRules are requestRules and a rule for date whose secret source, a
// command, writes what it sees of the variables of the environment test to
// the file $HR_SEEN names, then prints secretValue.
const envRules = requestRules + `  - command: date
    args: none
    secrets:
      tok:
        command: [sh, -c, 'printenv HR_UP_ONLY HR_BOTH > "$HR_SEEN"; ` +
	`printenv HR_MANAGER_ONLY >> "$HR_SEEN"; echo ` + secretValue + `']
    inject:
      env: { HR_TOKEN: "${tok}" }
`

// perRequestWithEnv is newPerRequest with envRules, up given HR_UP_ONLY,
// HR_BOTH and HR_SEEN, the service manager HR_MANAGER_ONLY and HR_BOTH
// with another value, and a safe container running, once up has run; it
// returns the file HR_SEEN names too.
func perRequestWithEnv(t *testing.T) (*perRequest, string) {
	t.Helper()
	seen := filepath.Join(t.TempDir(), "seen")
	p := newPerRequest(t, envRules, "HR_UP_ONLY="+upOnlyValue, "HR_BOTH="+bothUpValue, "HR_SEEN="+seen)
	p.systemctl.SetManagerEnv("HR_MANAGER_ONLY", managerOnlyValue)
	p.systemctl.SetManagerEnv("HR_BOTH", bothManagerValue)
	p.runContainer(p.safeMount())
	p.up()
	return p, seen
}

// A request process runs commands and secret sources with the environment
// of up, not with its own, the service manager's: a variable only up has
// is set, one only the manager has is not, and one both have has up's
// value.
func TestRequestProcessRunsCommandsAndSecretSourcesWithTheEnvironmentOfUp(t *testing.T) {
	p, seen := perRequestWithEnv(t)

	for _, tt := range []struct {
		name   string
		code   int
		stdout string
	}{
		{"HR_UP_ONLY", 0, upOnlyValue + "\n"},
		{"HR_MANAGER_ONLY", 1, ""},
		{"HR_BOTH", 0, bothUpValue + "\n"},
	} {
		if code, stdout, stderr := p.run("printenv", tt.name); code != tt.code || stdout != tt.stdout {
			t.Errorf("printenv %s: got %d, %q, %q; want %d, %q", tt.name, code, stdout, stderr, tt.code, tt.stdout)
		}
	}
	if code, _, stderr := p.run("date"); code != 0 {
		t.Fatalf("date with the secret: got %d, %q; want 0", code, stderr)
	}
	data, err := os.ReadFile(seen)
	if err != nil {
		t.Fatal(err)
	}
	if want := upOnlyValue + "\n" + bothUpValue + "\n"; string(data) != want {
		t.Errorf("the secret source saw %q, want %q", data, want)
	}
}

// With reread, request processes follow the rules file as a daemon that
// rereads it does: an edit not allowed keeps the rules allowed served,
// through the copy up kept, with hostrun warned as a daemon warns it, and
// is recorded as the pending request that hostrunner allow shows; once
// allowed, the edit is served from the next request on.
func TestRequestProcessesServeAnEditOnceAllowedAndTheAllowedRulesUntilThen(t *testing.T) {
	p := newPerRequest(t, requestRules)
	p.runContainer(p.safeMount())
	p.up()
	edited := requestRules + "  - command: date\n    args: none\n"
	p.writeRules(edited)
	digest := rules.ContentDigest([]byte(edited))
	warning := "hostrun: warning: the rules file changed (digest " + digest +
		"), but the change is not allowed, so the daemon keeps the old rules; " +
		"a human on the host runs hostrunner allow to allow it\n"

	if code, stdout, stderr := p.run("sh", "-c", "echo old"); code != 0 || stdout != "old\n" || stderr != warning {
		t.Errorf(
			"a command of the allowed rules: got %d, %q, %q; want it to run, with the warning %q",
			code,
			stdout,
			stderr,
			warning,
		)
	}
	if code, _, _ := p.run("date"); code != 126 {
		t.Errorf("a command only the edit allows: got %d, want 126", code)
	}
	stdout, stderr, ok := p.hostrunner("allow", p.workspace)
	if !ok || !strings.Contains(stdout, "digest: "+digest) {
		t.Fatalf("allow: %q, %q; want it to allow the edit of digest %s", stdout, stderr, digest)
	}
	if code, _, stderr := p.run("date"); code != 0 || stderr != "" {
		t.Errorf("the command of the edit once allowed: got %d, %q; want it to run, without a warning", code, stderr)
	}
}

// The copy of the allowed rules follows hostrunner allow: once an edit is
// allowed, a further edit not allowed leaves request processes serving
// the edit allowed, not the rules up armed with.
func TestRequestProcessesServeTheRulesLastAllowedOverAFurtherEdit(t *testing.T) {
	p := newPerRequest(t, requestRules)
	p.runContainer(p.safeMount())
	p.up()
	allowedEdit := requestRules + "  - command: date\n    args: none\n"
	p.writeRules(allowedEdit)
	if code, _, _ := p.run("date"); code != 126 {
		t.Fatalf("a command only the edit allows, before allow: got %d, want 126", code)
	}
	if stdout, stderr, ok := p.hostrunner("allow", p.workspace); !ok {
		t.Fatalf("allow: %q, %q", stdout, stderr)
	}
	p.writeRules(allowedEdit + "  - command: id\n    args: none\n")

	if code, _, stderr := p.run("date"); code != 0 || !strings.Contains(stderr, "the change is not allowed") {
		t.Errorf(
			"the command of the edit allowed: got %d, %q; want it to run, with the warning of a change not allowed",
			code,
			stderr,
		)
	}
	if code, _, _ := p.run("id"); code != 126 {
		t.Errorf("a command only the further edit allows: got %d, want 126", code)
	}
}

// reachThroughALink makes the runtime directory of p a symbolic link to a
// directory beside it, as a human may name it with --dir: p.dir, which up
// and the client are given, is the link, its last component.
func (p *perRequest) reachThroughALink() {
	p.t.Helper()
	target := p.dir + "-target"
	if err := os.Mkdir(target, 0o700); err != nil {
		p.t.Fatal(err)
	}
	if err := os.Symlink(target, p.dir); err != nil {
		p.t.Fatal(err)
	}
}

// The copy of the allowed rules follows hostrunner allow also when the
// runtime directory is reached through a symbolic link: up, the request
// processes and allow name the files beside it by one base, so an edit
// allowed, and then a further edit not allowed, leave the edit allowed
// served, not refused.
func TestRequestProcessesServeTheRulesLastAllowedOverAFurtherEditThroughALinkedRuntimeDir(t *testing.T) {
	p := newPerRequest(t, requestRules)
	p.reachThroughALink()
	p.runContainer(p.safeMount())
	p.up()
	allowedEdit := requestRules + "  - command: date\n    args: none\n"
	p.writeRules(allowedEdit)
	if code, _, _ := p.run("date"); code != 126 {
		t.Fatalf("a command only the edit allows, before allow: got %d, want 126", code)
	}
	if stdout, stderr, ok := p.hostrunner("allow", p.workspace); !ok {
		t.Fatalf("allow: %q, %q", stdout, stderr)
	}
	p.writeRules(allowedEdit + "  - command: id\n    args: none\n")

	if code, _, stderr := p.run("date"); code != 0 || !strings.Contains(stderr, "the change is not allowed") {
		t.Errorf(
			"the command of the edit allowed: got %d, %q; want it to run, with the warning of a change not allowed",
			code,
			stderr,
		)
	}
	if code, _, _ := p.run("id"); code != 126 {
		t.Errorf("a command only the further edit allows: got %d, want 126", code)
	}
}

// Without reread, request processes serve the rules of the last up, as a
// daemon that does not reread serves the rules it loaded: an edit of the
// rules file takes effect only once an up, allowed, arms it.
func TestRequestProcessesWithoutRereadServeTheRulesOfTheLastUp(t *testing.T) {
	p := newPerRequest(t, requestRules, "HOSTRUNNER_REREAD=false")
	p.runContainer(p.safeMount())
	p.up()
	p.writeRules(requestRules + "  - command: date\n    args: none\n")

	if code, stdout, stderr := p.run("sh", "-c", "echo old"); code != 0 || stdout != "old\n" || stderr != "" {
		t.Errorf("a command of the rules of up: got %d, %q, %q; want it to run, without a warning", code, stdout, stderr)
	}
	if code, _, _ := p.run("date"); code != 126 {
		t.Errorf("a command only the edit allows, before up: got %d, want 126", code)
	}
	p.up()
	if code, _, stderr := p.run("date"); code != 0 {
		t.Errorf("the command of the edit once up armed it: got %d, %q; want it to run", code, stderr)
	}
}

// A request process serves only rules allowed for its runtime directory:
// once the rules file is edited after up, with no allowed copy of the
// rules to serve instead, a run and a dry run alike are refused with 126
// and what up says of rules not allowed, and the request is recorded for
// hostrunner allow to allow.
func TestRequestProcessRefusesRulesNotAllowedAndRecordsTheRequest(t *testing.T) {
	p := newPerRequest(t, requestRules)
	p.runContainer(p.safeMount())
	p.up()
	p.writeRules(requestRules + "  - command: date\n    args: none\n")
	if err := os.Remove(activation.RulesCopyFile(p.dir)); err != nil {
		t.Fatal(err)
	}
	policy, err := rules.Load(p.rulesFile)
	if err != nil {
		t.Fatal(err)
	}
	want := "hostrun: the rules file (digest " + policy.Digest() + ") and the daemon settings are not allowed " +
		"for this workspace: a human on the host runs hostrunner allow to allow them\n"

	for _, argv := range [][]string{{"sh", "-c", "echo ran"}, {"--dry-run", "sh", "-c", "echo ran"}} {
		code, stdout, stderr := p.run(argv...)
		if code != 126 || stdout != "" || stderr != want {
			t.Errorf("%q: got %d, %q, %q; want 126, %q", argv, code, stdout, stderr, want)
		}
		for _, hostPath := range []string{p.workspace, p.rulesFile} {
			if strings.Contains(stderr, hostPath) {
				t.Errorf("%q: the message to the client holds the host path %q: %q", argv, hostPath, stderr)
			}
		}
	}
	data, err := os.ReadFile(filepath.Join(p.dir, launch.LogName))
	if err != nil {
		t.Fatal(err)
	}
	notAllowed := &launch.NotAllowedError{Workspace: p.workspace, RulesFile: p.rulesFile, Digest: policy.Digest()}
	if full := notAllowed.Error(); !strings.Contains(string(data), strconv.Quote(full)) &&
		!strings.Contains(string(data), full) {
		t.Errorf("the daemon log lacks the full error %q:\n%s", full, data)
	}
	pending, err := allow.Store{Dir: filepath.Join(p.base, "data", "hostrunner", "allow")}.PendingAll(p.workspace)
	if err != nil {
		t.Fatal(err)
	}
	if len(pending) != 1 || pending[0].Digest != policy.Digest() {
		t.Errorf("pending requests %+v, want one for the digest %s of the edited rules", pending, policy.Digest())
	}
}

// Request processes log to the daemon log in the runtime directory, as a
// daemon does: one text record per line, each marked with the pid of its
// request process, holding neither a secret's value nor the values of the
// environment of up.
func TestRequestProcessesLogToTheDaemonLogWithoutSecretsOrTheEnvironment(t *testing.T) {
	p, _ := perRequestWithEnv(t)
	for _, argv := range [][]string{{"printenv", "HR_UP_ONLY"}, {"date"}, {"--dry-run", "date"}} {
		if code, _, stderr := p.run(argv...); code != 0 {
			t.Fatalf("%q: got %d, %q; want 0", argv, code, stderr)
		}
	}

	data, err := os.ReadFile(filepath.Join(p.dir, launch.LogName))
	if err != nil {
		t.Fatal(err)
	}
	pids := map[string]bool{}
	for line := range strings.Lines(string(data)) {
		if !strings.HasPrefix(line, "time=") || !strings.Contains(line, " level=") || !strings.Contains(line, " msg=") {
			t.Errorf("the log line %q is not a text record", line)
		}
		_, pid, ok := strings.Cut(line, " request_pid=")
		if !ok {
			t.Errorf("the log line %q does not name its request process", line)
			continue
		}
		pids[strings.Fields(pid)[0]] = true
	}
	if len(pids) != 3 {
		t.Errorf(
			"the log names the request processes %v, want 3, one per request:\n%s",
			slices.Collect(maps.Keys(pids)),
			data,
		)
	}
	for _, value := range []string{secretValue, upOnlyValue, bothUpValue} {
		if strings.Contains(string(data), value) {
			t.Errorf("the log holds %q:\n%s", value, data)
		}
	}
}

// A request process that cannot open the daemon log answers its request
// with 125 and fails with the error once on its stderr, the journal of the
// service manager: the error is returned for main to print, not logged to
// stderr as well.
func TestRequestProcessWithAnUnopenableDaemonLogPrintsTheErrorOnceOnStderr(t *testing.T) {
	p := newPerRequest(t, requestRules)
	p.runContainer(p.safeMount())
	p.up()
	logPath := filepath.Join(p.dir, launch.LogName)
	if err := os.RemoveAll(logPath); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(logPath, 0o700); err != nil { // a directory cannot be opened as the log
		t.Fatal(err)
	}

	code, stdout, stderr := p.run("sh", "-c", "echo ran")
	if code != 125 || stdout != "" || !strings.Contains(stderr, "the request process cannot open the daemon log") {
		t.Errorf("got %d, %q, %q; want 125 saying the request process cannot open the daemon log", code, stdout, stderr)
	}
	var got string
	for deadline := time.Now().Add(requestStepTimeout); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		data, err := os.ReadFile(p.systemctl.RequestLog())
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			t.Fatal(err)
		}
		// main prints the error last, so the process wrote all it would.
		if got = string(data); strings.Contains(got, "hostrunner: ") {
			break
		}
	}
	if n := strings.Count(got, "is a directory"); n != 1 {
		t.Errorf("the error is on the stderr of the request process %d times, want once:\n%s", n, got)
	}
}

// hostrunner request run by hand, without a connection socket activation
// handed it, fails, saying why, and serves nothing.
func TestRequestWithoutSocketActivationFails(t *testing.T) {
	p := newPerRequest(t, requestRules)
	_, stderr, ok := p.hostrunner("request", "--runtime-dir", p.dir)
	if ok || !strings.Contains(stderr, "LISTEN_PID is not set") || !strings.Contains(stderr, "socket activation") {
		t.Errorf("got ok %v, %q; want a failure saying socket activation handed it no connection", ok, stderr)
	}
}

// stop runs `hostrunner stop` with args for the runtime directory of p and
// fails the test when it fails.
func (p *perRequest) stop(args ...string) {
	p.t.Helper()
	if stdout, stderr, ok := p.hostrunner(append([]string{"stop", "--dir", p.dir}, args...)...); !ok {
		p.t.Fatalf("stop %q: %q, %q", args, stdout, stderr)
	}
}

// socketFiles returns the socket files in the runtime directory of p.
func (p *perRequest) socketFiles() []string {
	p.t.Helper()
	entries, err := os.ReadDir(p.dir)
	if err != nil {
		p.t.Fatal(err)
	}
	var sockets []string
	for _, e := range entries {
		if e.Type() == os.ModeSocket {
			sockets = append(sockets, e.Name())
		}
	}
	return sockets
}

// A stop of an idle activation socket leaves no socket file in the
// runtime directory, nor anything else `up` left of it.
func TestStopOfAnIdleActivationSocketLeavesNoSocketFile(t *testing.T) {
	p := newPerRequest(t, requestRules)
	p.runContainer(p.safeMount())
	p.up()
	if sockets := p.socketFiles(); !slices.Contains(sockets, launch.SocketName) {
		t.Fatalf("socket files %q after up, want %s", sockets, launch.SocketName)
	}

	p.stop()

	p.checkRemoved()
}

// After a stop of an activation socket, a hostrun call fails as it does
// with no daemon at all: 125 and the same message, that it cannot reach
// the daemon.
func TestRunAfterAStopOfAnActivationSocketFailsAsWithNoDaemon(t *testing.T) {
	p := newPerRequest(t, requestRules)
	p.runContainer(p.safeMount())
	noDaemonCode, _, noDaemon := p.run("sh", "-c", "echo ran")
	if noDaemonCode != 125 || !strings.HasPrefix(noDaemon, "hostrun: cannot reach the hostrunner daemon: ") {
		t.Fatalf("with no daemon: got %d, %q; want 125 saying it cannot reach the daemon", noDaemonCode, noDaemon)
	}
	p.up()
	p.stop()

	if code, stdout, stderr := p.run("sh", "-c", "echo ran"); code != 125 || stdout != "" || stderr != noDaemon {
		t.Errorf("after the stop: got %d, %q, %q; want 125, %q, as with no daemon", code, stdout, stderr, noDaemon)
	}
}

// checkRemoved fails the test when anything `up` left of the activation
// socket of p is still there: its units, the files beside the runtime
// directory or a socket file in it.
func (p *perRequest) checkRemoved() {
	p.t.Helper()
	unitDir := filepath.Join(p.base, "xdg", "systemd", "user")
	for _, path := range []string{
		filepath.Join(unitDir, activation.SocketUnit(p.dir)),
		filepath.Join(unitDir, activation.ServiceUnit(p.dir)),
		activation.EnvFile(p.dir),
		activation.RecordFile(p.dir),
		activation.RulesCopyFile(p.dir),
		activation.StandingFile(p.dir),
		activation.StandingLockFile(p.dir),
	} {
		if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
			p.t.Errorf("%s is left after the stop (%v)", path, err)
		}
	}
	if sockets := p.socketFiles(); len(sockets) != 0 {
		p.t.Errorf("socket files %q left in the runtime directory after the stop, want none", sockets)
	}
}

// runResult is what a run of the client answered: its exit code, stdout
// and stderr.
type runResult struct {
	code           int
	stdout, stderr string
}

// runInBackground runs argv as run does, in a goroutine of its own, and
// returns the channel its result is sent on once it ends.
func (p *perRequest) runInBackground(argv ...string) <-chan runResult {
	done := make(chan runResult, 1)
	go func() {
		code, stdout, stderr := p.run(argv...)
		done <- runResult{code, stdout, stderr}
	}()
	return done
}

// waitForFile waits until a file is at path, failing the test when none
// is there within requestStepTimeout.
func waitForFile(t *testing.T, path string) {
	t.Helper()
	for deadline := time.Now().Add(requestStepTimeout); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		if _, err := os.Lstat(path); err == nil {
			return
		}
	}
	t.Fatalf("no %s within %v", path, requestStepTimeout)
}

// A command that runs when `hostrunner stop --wait` stops its activation
// socket finishes with its own output and exit code, and the stop returns
// only once it has ended, then removes all `up` left. The command ends
// only once the socket file is gone, which the stop removes first, and a
// while after, so a stop that did not wait would return before it.
func TestStopWaitLetsARunningCommandFinish(t *testing.T) {
	p := newPerRequest(t, requestRules)
	p.runContainer(p.safeMount())
	p.up()
	started, ended := filepath.Join(p.base, "started"), filepath.Join(p.base, "ended")
	const untilStopped = `: > "$1"; i=0; while [ -e "$2" ]; do i=$((i+1)); [ $i -gt 3000 ] && exit 9; sleep 0.01; done; ` +
		`sleep 0.5; echo finished; : > "$3"; exit 7`
	done := p.runInBackground("sh", "-c", untilStopped, "sh", started, launch.Socket(p.dir), ended)
	waitForFile(t, started)

	p.stop("--wait")

	if _, err := os.Lstat(ended); err != nil {
		t.Errorf("the stop returned before the command ended: %v", err)
	}
	if r := <-done; r.code != 7 || r.stdout != "finished\n" {
		t.Errorf("the command: got %d, %q, %q; want 7 and its output", r.code, r.stdout, r.stderr)
	}
	p.checkRemoved()
}

// `hostrunner stop --kill` ends the request process of a running command
// and returns, leaving no instance running and removing all `up` left; the
// command does not finish: the request process, sent SIGTERM, cancels it
// and closes the connection without an exit code, so hostrun fails with
// 125, saying the connection closed first.
func TestStopKillEndsTheRequestProcessOfARunningCommand(t *testing.T) {
	p := newPerRequest(t, requestRules)
	p.runContainer(p.safeMount())
	p.up()
	started := filepath.Join(p.base, "started")
	const runsOn = `: > "$1"; i=0; while :; do i=$((i+1)); [ $i -gt 3000 ] && exit 9; sleep 0.01; done`
	done := p.runInBackground("sh", "-c", runsOn, "sh", started)
	waitForFile(t, started)

	p.stop("--kill")

	if instances := p.systemctl.Instances(activation.SocketUnit(p.dir)); len(instances) != 0 {
		t.Errorf("instances %q run after the stop, want none", instances)
	}
	const closed = "hostrun: connection closed before the command finished\n"
	if r := <-done; r.code != 125 || r.stdout != "" || r.stderr != closed {
		t.Errorf("the command: got %d, %q, %q; want 125, %q", r.code, r.stdout, r.stderr, closed)
	}
	p.checkRemoved()
}

func TestUpPerRequestServiceRunsTheResolvedExecutableWhenUpRunsThroughASymlink(t *testing.T) {
	p := newPerRequest(t, "rules: []\n")
	real := filepath.Join(p.bin, "hostrunner")
	linkDir := filepath.Join(p.base, "current")
	if err := os.MkdirAll(linkDir, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"hostrunner", "hostrun"} {
		if err := os.Symlink(filepath.Join(p.bin, name), filepath.Join(linkDir, name)); err != nil {
			t.Fatal(err)
		}
	}
	p.bin = linkDir

	p.up()

	unit, err := os.ReadFile(filepath.Join(p.base, "xdg", "systemd", "user", activation.ServiceUnit(p.dir)))
	if err != nil {
		t.Fatal(err)
	}
	resolved, err := filepath.EvalSymlinks(real)
	if err != nil {
		t.Fatal(err)
	}
	if want := "ExecStart=" + strconv.Quote(resolved) + " request"; !strings.Contains(string(unit), want) {
		t.Errorf("service unit does not run the resolved executable, want %q in:\n%s", want, unit)
	}
}
