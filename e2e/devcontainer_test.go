//go:build e2e

// Package e2e checks the devcontainer integration end to end: it brings up
// examples/devcontainer through the devcontainer CLI with freshly built
// binaries, once per available container runtime, and walks the container
// through its lifecycle (re-up, rebuild with a slow image build, stop,
// restart). It also brings up a variant of the example without the read-only
// .devcontainer mount and checks that the daemon refuses every command, and
// that it runs them once the host turns the mount check off. The daemons
// live in the shared process, the default, but for that last scenario's,
// which starts in a process of its own (process: own) and moves to the
// shared process when the process setting is dropped, with no new allow.
// Finally it brings up two devcontainer configs of one workspace, an
// everyday one without hostrunner, whose container can write .devcontainer/,
// and an agent one that runs `hostrunner up`: without a container selector
// the agent's daemon refuses every command naming the everyday container,
// with `--config-file` or `--devcontainer-id` it follows its own container
// alone and runs them. A last scenario runs the daemonless mode
// (process: per-request) through the real user systemd, where it is
// available: no daemon runs, and each hostrun command is served by a request
// process that the activation socket starts.
package e2e

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/kravlab/hostrunner/internal/activation"
	"github.com/kravlab/hostrunner/internal/launch"
	"github.com/kravlab/hostrunner/internal/testbin"
	"github.com/kravlab/hostrunner/internal/transport"
)

const (
	// cliTimeout bounds one devcontainer CLI call, including image builds.
	cliTimeout = 5 * time.Minute
	// stopTimeout covers the daemon's 2 s poll plus its 15 s grace period.
	stopTimeout = 60 * time.Second
	// slowBuild makes an image build outlast the daemon's 15 s grace period,
	// as real rebuilds often do.
	slowBuild = "FROM docker.io/library/alpine:3\nRUN sleep 20\n"
	// systemdProbeTimeout bounds the probe of the user service manager.
	systemdProbeTimeout = 10 * time.Second
)

// env is the environment the devcontainer CLI (and so initializeCommand)
// runs with: the runtime's wrapper and the fresh binaries first in PATH,
// and XDG_DATA_HOME in a
// directory of the test's, so the allows the suite records stay out of the
// host's own allow store. XDG_RUNTIME_DIR is left as
// is: rootless podman keeps its own container state there, so overriding it
// would leave containers that later podman calls cannot stop. The container
// runtime must not see the test's XDG_DATA_HOME either: rootless podman
// keeps its whole storage under it, so its containers would be created in a
// storage of the test's, out of reach of the calls the test makes outside
// the devcontainer CLI. The runtime is therefore run through a wrapper (see
// runtimeWrapper) that restores the host's XDG_DATA_HOME, and every runtime
// call, the CLI's and hostrunner's included, uses the host's storage.
type env struct {
	bin     string
	runtime string   // wrapper of the docker or podman binary, see runtimeWrapper
	ws      string   // host workspace
	data    string   // XDG_DATA_HOME, which holds the allow store
	extra   []string // more variables, NAME=value, for every command the test runs on the host
	config  string   // devcontainer config file the CLI is given as --config; empty for the default one
}

// shortTemp makes a temp dir with a short path.
func shortTemp(t *testing.T, prefix string) string {
	t.Helper()
	dir, err := os.MkdirTemp("", prefix)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	return dir
}

// runtimeWrapper writes an executable POSIX sh script, named name as the
// runtime is (so hostrunner finds it in PATH under the runtime's name; the
// devcontainer CLI tells docker from podman by the output of `-v`, which
// the script passes through), alone in its directory, that runs the runtime binary at real with the host's own
// XDG_DATA_HOME, as it is now (unset when it is unset), and passes the
// arguments, the standard streams and the exit code through. It returns the
// script's path. Call it before the test changes any variable for the
// commands it runs: real is an absolute path, and the quoting keeps paths
// with spaces or quotes intact.
func runtimeWrapper(t *testing.T, name, real string) string {
	t.Helper()
	setup := "unset XDG_DATA_HOME"
	if data, ok := os.LookupEnv("XDG_DATA_HOME"); ok {
		setup = "XDG_DATA_HOME=" + shellQuote(data) + "\nexport XDG_DATA_HOME"
	}
	script := "#!/bin/sh\n" + setup + "\nexec " + shellQuote(real) + " \"$@\"\n"
	path := filepath.Join(shortTemp(t, "hrrt"), name)
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return path
}

// shellQuote quotes s as one word for a POSIX shell.
func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

func buildBinaries(t *testing.T) string {
	t.Helper()
	bin := shortTemp(t, "hrbin")
	if err := testbin.Build(bin, []string{"./cmd/..."}, "-trimpath"); err != nil {
		t.Fatalf("build: %v", err)
	}
	return bin
}

// testRules extend the example rules with the commands the tests use to
// look at the host side.
const testRules = `
  - command: pwd
    args: none
  - command: sh
    flags:
      allow: [-c]
`

// readOnlyMount is the example's mount that keeps .devcontainer read-only
// in the container, with the comma that separates it from the mount before
// it.
var readOnlyMount = regexp.MustCompile(`,\s*//[^\n]*\n\s*"source=\$\{localWorkspaceFolder\}/\.devcontainer,[^"]*"`)

// gitMounts are the example's three mounts that the git rules require (.git,
// then .git/config and .git/hooks read-only inside it), with the comment block
// that precedes them and the comma that separates them from the mount before
// them. They follow the .devcontainer mount and end the mounts list, so
// dropping them leaves the list valid.
var gitMounts = regexp.MustCompile(`,(?:\s*//[^\n]*)+\s*"source=\$\{localWorkspaceFolder\}/\.git,[^"]*",\s*"source=\$\{localWorkspaceFolder\}/\.git/config,[^"]*",\s*"source=\$\{localWorkspaceFolder\}/\.git/hooks,[^"]*"`)

// newWorkspace copies the example devcontainer into a fresh git workspace
// whose path contains a space, adding testRules to the example rules. With
// writable false it is the example with a slow image build; with writable
// true it is the example with the prebuilt image and without the read-only
// .devcontainer mount, so the container can write the daemon's
// configuration.
func newWorkspace(t *testing.T, writable bool) string {
	t.Helper()
	if writable {
		return newWorkspaceWith(t, false, withoutReadOnlyMount(t))
	}
	return newWorkspaceWith(t, true, nil)
}

// newWorkspaceWith copies the example devcontainer into a fresh git workspace
// whose path contains a space, adding testRules to the example rules. With
// slow it switches the example from its prebuilt image to a slow build; with
// slow false it keeps the prebuilt image, so the workspace is the example as
// it is. A non-nil edit then changes devcontainer.json, given the workspace.
func newWorkspaceWith(t *testing.T, slow bool, edit func(ws string, cfg []byte) []byte) string {
	t.Helper()
	ws := filepath.Join(shortTemp(t, "hrws"), "my app")
	if err := os.MkdirAll(filepath.Join(ws, ".devcontainer"), 0o755); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("git", "init", "-q", ws).CombinedOutput(); err != nil {
		t.Fatalf("git init: %v: %s", err, out)
	}
	rules, err := os.ReadFile("../examples/devcontainer/.devcontainer/hostrunner-rules.yaml")
	if err != nil {
		t.Fatal(err)
	}
	rules = append(bytes.TrimRight(rules, "\n"), testRules...)
	cfg, err := os.ReadFile("../examples/devcontainer/.devcontainer/devcontainer.json")
	if err != nil {
		t.Fatal(err)
	}
	files := map[string][]byte{"hostrunner-rules.yaml": rules}
	if slow {
		const image = `"image": "docker.io/library/alpine:3",`
		if !bytes.Contains(cfg, []byte(image)) {
			t.Fatalf("example devcontainer.json no longer contains %s", image)
		}
		cfg = bytes.Replace(cfg, []byte(image), []byte(`"build": { "dockerfile": "Dockerfile" },`), 1)
		files["Dockerfile"] = []byte(slowBuild)
	}
	if edit != nil {
		cfg = edit(ws, cfg)
	}
	files["devcontainer.json"] = cfg
	for name, data := range files {
		if err := os.WriteFile(filepath.Join(ws, ".devcontainer", name), data, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return ws
}

// requireReadOnlyMount fails the test unless the example's cfg still
// contains the read-only .devcontainer mount (see readOnlyMount), which the
// variants that replace or drop it rely on.
func requireReadOnlyMount(t *testing.T, cfg []byte) {
	t.Helper()
	if !readOnlyMount.Match(cfg) {
		t.Fatal("example devcontainer.json no longer contains the read-only .devcontainer mount")
	}
}

// withoutReadOnlyMount returns the edit of a devcontainer.json that drops the
// read-only .devcontainer mount (see readOnlyMount), for newWorkspaceWith.
func withoutReadOnlyMount(t *testing.T) func(ws string, cfg []byte) []byte {
	return func(_ string, cfg []byte) []byte {
		t.Helper()
		requireReadOnlyMount(t, cfg)
		if cfg = readOnlyMount.ReplaceAll(cfg, nil); bytes.Contains(cfg, []byte("/.devcontainer,")) {
			t.Fatal("the variant still mounts .devcontainer")
		}
		return cfg
	}
}

// withoutGitMounts returns the edit of a devcontainer.json that drops the
// git mounts (see gitMounts), for newWorkspaceWith.
func withoutGitMounts(t *testing.T) func(ws string, cfg []byte) []byte {
	return func(_ string, cfg []byte) []byte {
		t.Helper()
		if !gitMounts.Match(cfg) {
			t.Fatal("example devcontainer.json no longer contains the git mounts")
		}
		cfg = gitMounts.ReplaceAll(cfg, nil)
		if bytes.Contains(cfg, []byte("${localWorkspaceFolder}/.git")) {
			t.Fatal("the variant still mounts .git")
		}
		return cfg
	}
}

// run executes a command with a timeout and returns its stdout; stderr is
// included in the error.
func run(t *testing.T, environ []string, name string, args ...string) (string, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), cliTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Env = environ
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		return stdout.String(), &cmdError{err: err, stderr: stderr.String()}
	}
	return stdout.String(), nil
}

type cmdError struct {
	err    error
	stderr string
}

func (c *cmdError) Error() string { return c.err.Error() + "\n" + lastLines(c.stderr, 20) }

// Unwrap gives errors.As the command's *exec.ExitError, for its exit code.
func (c *cmdError) Unwrap() error { return c.err }

func lastLines(s string, n int) string {
	lines := strings.Split(strings.TrimSpace(s), "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return strings.Join(lines, "\n")
}

// vars is the environment of the commands the test runs on the host: the
// test's own, with the runtime's wrapper and then the fresh binaries first
// in PATH, XDG_DATA_HOME set to the test's directory, and extra. It is for
// hostrunner and the devcontainer CLI only: the container runtime restores
// the host's XDG_DATA_HOME itself (see runtimeWrapper), so the commands the
// test runs on the runtime take os.Environ(). The wrapper comes first in
// PATH because hostrunner finds the runtime there (watch.Detect): its own
// runtime calls must use the host's storage too, where the CLI created the
// container.
func (e env) vars() []string {
	sep := string(os.PathListSeparator)
	path := filepath.Dir(e.runtime) + sep + e.bin + sep + os.Getenv("PATH")
	out := append(os.Environ(), "PATH="+path, "XDG_DATA_HOME="+e.data)
	return append(out, e.extra...)
}

// configFlags returns the devcontainer CLI flags that name the config the
// test works with: --config and its path, or none for the default config.
func (e env) configFlags() []string {
	if e.config == "" {
		return nil
	}
	return []string{"--config", e.config}
}

// containerPath returns the path in the container of rel inside the
// workspace. devcontainer's default workspace mount puts the workspace at
// /workspaces/<its directory name>.
func (e env) containerPath(rel ...string) string {
	return path.Join(append([]string{"/workspaces", filepath.Base(e.ws)}, rel...)...)
}

// allowPoll and allowWait bound the retry of `hostrunner allow` while a
// daemon that rereads by itself (every 2 s) has not yet recorded its
// request.
const (
	allowPoll = 500 * time.Millisecond
	allowWait = 10 * time.Second
)

// allow runs `hostrunner allow` for the workspace, as the human on the
// host does after a refused up or a hand edit of the rules: it allows the
// pending request of the workspace. A daemon that rereads by itself records
// its request only at its next look (every 2 s), so allow is retried every
// allowPoll for up to allowWait while it fails.
func (e env) allow(t *testing.T) {
	t.Helper()
	deadline := time.Now().Add(allowWait)
	for {
		_, err := run(t, e.vars(), filepath.Join(e.bin, "hostrunner"), "allow", e.ws)
		if err == nil {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("hostrunner allow: %v", err)
		}
		time.Sleep(allowPoll)
	}
}

// expectUpRefused runs `devcontainer up` while the rules and settings are not
// allowed, as a human's first start does: the `hostrunner up` of
// initializeCommand refuses and records its request, so `devcontainer up`
// fails and starts no container; the test fails unless it does, and unless
// its output names `hostrunner allow`.
func (e env) expectUpRefused(t *testing.T) {
	t.Helper()
	args := append([]string{"up", "--workspace-folder", e.ws, "--docker-path", e.runtime}, e.configFlags()...)
	out, err := run(t, e.vars(), "devcontainer", args...)
	if err == nil {
		t.Fatalf("devcontainer up succeeded with the rules not allowed: %q", out)
	}
	if text := out + err.Error(); !strings.Contains(text, "hostrunner allow") {
		t.Fatalf("devcontainer up refused without naming `hostrunner allow`: %q", text)
	}
}

// allowAfterRefusedUp brings the workspace to its first allow, as a human
// does before the first start: a refused `devcontainer up` records the
// request (expectUpRefused), and `hostrunner allow` allows it.
func (e env) allowAfterRefusedUp(t *testing.T) {
	t.Helper()
	e.expectUpRefused(t)
	e.allow(t)
}

// up runs `devcontainer up` with extra flags and returns the container ID.
func (e env) up(t *testing.T, flags ...string) string {
	t.Helper()
	args := append([]string{"up", "--workspace-folder", e.ws, "--docker-path", e.runtime}, e.configFlags()...)
	args = append(args, flags...)
	out, err := run(t, e.vars(), "devcontainer", args...)
	if err != nil {
		t.Fatalf("devcontainer up %v: %v", flags, err)
	}
	var result struct {
		Outcome     string `json:"outcome"`
		ContainerID string `json:"containerId"`
	}
	if err := json.Unmarshal([]byte(lastLines(out, 1)), &result); err != nil || result.Outcome != "success" {
		t.Fatalf("devcontainer up result %q: %v", out, err)
	}
	return result.ContainerID
}

// pendingPoll and pendingWait bound the retry of exec while the daemon has
// not yet checked the container's mounts.
const (
	pendingPoll = 500 * time.Millisecond
	pendingWait = 30 * time.Second
	// pendingMessage is the daemon's refusal (exit 125) until it has
	// attached to the armed container, which it does on its next poll after
	// the container starts, or, for a running container `up` reused, on its
	// first poll a grace (15 s) after the arm: within pendingWait.
	pendingMessage = "the mount check has not run yet"
)

// exec runs a command in the container through the devcontainer CLI. It
// retries, for up to pendingWait, while the daemon refuses with the
// pending mount check message (and only that one): the container may have
// started before the daemon attached to it.
func (e env) exec(t *testing.T, args ...string) (string, error) {
	t.Helper()
	full := append([]string{"exec", "--workspace-folder", e.ws, "--docker-path", e.runtime}, e.configFlags()...)
	full = append(full, args...)
	deadline := time.Now().Add(pendingWait)
	for {
		out, err := run(t, e.vars(), "devcontainer", full...)
		if err == nil || !strings.Contains(err.Error(), pendingMessage) || time.Now().After(deadline) {
			return out, err
		}
		time.Sleep(pendingPoll)
	}
}

// expectHostrunWorks checks that hostrun reaches the daemon and runs in the
// host workspace.
func (e env) expectHostrunWorks(t *testing.T) {
	t.Helper()
	got, err := e.exec(t, "hostrun", "pwd")
	if err != nil {
		t.Fatalf("hostrun pwd: %v", err)
	}
	if strings.TrimSpace(got) != e.ws {
		t.Fatalf("hostrun pwd = %q, want %q", strings.TrimSpace(got), e.ws)
	}
}

// expectMountRefused checks that `hostrun args…` is refused by the daemon's
// mount check: exit 126 with a message that contains want, names no host
// path (the workspace's temp directory), and says how to turn the check off.
func (e env) expectMountRefused(t *testing.T, want string, args ...string) {
	t.Helper()
	_, err := e.exec(t, append([]string{"hostrun"}, args...)...)
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) || exitErr.ExitCode() != 126 {
		t.Fatalf("hostrun %v = %v, want exit 126", args, err)
	}
	if !strings.Contains(err.Error(), want) {
		t.Fatalf("hostrun %v = %v, want a refusal containing %q", args, err, want)
	}
	if strings.Contains(err.Error(), filepath.Dir(e.ws)) {
		t.Fatalf("hostrun %v = %v, want no host path", args, err)
	}
	if off := "mount_check: false in the host settings file, HOSTRUNNER_MOUNT_CHECK=false or --no-mount-check"; !strings.Contains(err.Error(), off) {
		t.Fatalf("hostrun %v = %v, want a refusal saying how to turn the check off", args, err)
	}
}

// runtimeDirOf returns the host directory mounted at /run/hostrunner in
// the container: the daemon's runtime directory for this devcontainer.
func (e env) runtimeDirOf(t *testing.T, container string) string {
	t.Helper()
	out, err := run(t, os.Environ(), e.runtime, "inspect", "-f",
		`{{range .Mounts}}{{if eq .Destination "/run/hostrunner"}}{{.Source}}{{end}}{{end}}`, container)
	dir := strings.TrimSpace(out)
	if err != nil || dir == "" {
		t.Fatalf("find the runtime dir of %s: %v %s", container, err, out)
	}
	return dir
}

const (
	// sharedSubcommand is the subcommand of the process that serves a
	// daemon of the shared process.
	sharedSubcommand = "shared"
	// serveSubcommand is the subcommand of the process that serves a daemon
	// in a process of its own.
	serveSubcommand = "serve"
)

// expectServedBy fails the test unless the process listening on socket,
// found by the peer pid of a connection to it, is the user's `hostrunner
// <subcommand>`: sharedSubcommand for a daemon of the shared process,
// serveSubcommand for one in a process of its own. It reads /proc, so it
// runs on Linux only, like the rest of e2e.
func expectServedBy(t *testing.T, socket, subcommand string) {
	t.Helper()
	c, err := transport.Unix{Path: socket}.Dial(context.Background())
	if err != nil {
		t.Fatalf("dial %s: %v", socket, err)
	}
	defer c.Close()
	_, pid, err := transport.PeerCred(c)
	if err != nil {
		t.Fatalf("peer of %s: %v", socket, err)
	}
	cmdline, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/cmdline")
	if err != nil {
		t.Fatalf("command line of the process %d serving %s: %v", pid, socket, err)
	}
	if args := strings.Split(string(cmdline), "\x00"); len(args) < 2 || filepath.Base(args[0]) != "hostrunner" || args[1] != subcommand {
		t.Fatalf("%s is served by %q, want hostrunner %s", socket, args, subcommand)
	}
}

// daemonLog returns the runtime dir's daemon log, which every daemon
// started there appends to.
func daemonLog(t *testing.T, runtimeDir string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(runtimeDir, "daemon.log"))
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// daemonStarts counts how many daemons have started in the runtime dir.
func daemonStarts(t *testing.T, runtimeDir string) int {
	t.Helper()
	return strings.Count(daemonLog(t, runtimeDir), "msg=listening")
}

// eventually polls cond every 500 ms until it holds, and fails the test
// with describe's message once timeout has passed.
func eventually(t *testing.T, timeout time.Duration, cond func() bool, describe func() string) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal(describe())
		}
		time.Sleep(500 * time.Millisecond)
	}
}

// eachRuntime runs test once per available container runtime, in a
// workspace that newWs makes.
func eachRuntime(t *testing.T, newWs func(*testing.T) string, test func(*testing.T, env)) {
	t.Helper()
	if _, err := exec.LookPath("devcontainer"); err != nil {
		t.Skip("devcontainer CLI not installed")
	}
	if os.Getenv("XDG_RUNTIME_DIR") == "" {
		t.Skip("XDG_RUNTIME_DIR is not set")
	}
	bin := buildBinaries(t)
	for _, runtime := range []string{"docker", "podman"} {
		t.Run(runtime, func(t *testing.T) {
			rtPath, err := exec.LookPath(runtime)
			if err != nil {
				t.Skipf("%s not installed", runtime)
			}
			if rtPath, err = filepath.Abs(rtPath); err != nil {
				t.Fatal(err)
			}
			// devcontainer CLI 0.89 waits for the container's start event from
			// `podman events`, which sometimes never arrives (also without
			// hostrunner, ~1 run in 4), hanging `devcontainer up`. Opt in.
			if runtime == "podman" && os.Getenv("HOSTRUNNER_E2E_PODMAN") != "1" {
				t.Skip("podman e2e is opt-in (HOSTRUNNER_E2E_PODMAN=1): devcontainer up sometimes hangs on podman events")
			}
			test(t, env{bin: bin, runtime: runtimeWrapper(t, runtime, rtPath), ws: newWs(t), data: shortTemp(t, "hrdata")})
		})
	}
}

func TestDevcontainerIntegration(t *testing.T) {
	eachRuntime(t, func(t *testing.T) string { return newWorkspace(t, false) }, testLifecycle)
}

// TestDevcontainerWritableMount brings up the example without its read-only
// .devcontainer mount: the daemon must refuse every command, naming the
// container path only.
func TestDevcontainerWritableMount(t *testing.T) {
	eachRuntime(t, func(t *testing.T) string { return newWorkspace(t, true) }, testWritableMount)
}

// TestDevcontainerWritableVolumeMount brings up the example with its
// workspace mounted read-only and its .devcontainer mounted, in place of
// the read-only bind mount, from a writable local volume that binds the
// workspace's .devcontainer directory (type=none, o=bind), which the test
// creates and removes: only the volume lets the container write the
// daemon's configuration, so the daemon must tell it from the volume's
// options and refuse every command as for a writable bind mount.
func TestDevcontainerWritableVolumeMount(t *testing.T) {
	eachRuntime(t, func(t *testing.T) string { return newWorkspaceWith(t, false, volumeConfig(t)) }, func(t *testing.T, e env) {
		vol := volumeName(e.ws)
		// In the storage devcontainer runs the runtime with, the host's:
		// rootless podman keeps its volumes under XDG_DATA_HOME, and would
		// make a volume of its own of that name for the container otherwise.
		if _, err := run(t, os.Environ(), e.runtime, "volume", "create", "--driver", "local",
			"--opt", "type=none", "--opt", "o=bind", "--opt", "device="+filepath.Join(e.ws, ".devcontainer"), vol); err != nil {
			t.Fatalf("volume create: %v", err)
		}
		// Registered before testWritableMount's clean-up, so it runs after
		// the containers using the volume are gone.
		t.Cleanup(func() {
			if _, err := run(t, os.Environ(), e.runtime, "volume", "rm", "-f", vol); err != nil {
				t.Errorf("volume rm: %v", err)
			}
		})
		testWritableMount(t, e)
	})
}

// volumeConfig returns the edit of TestDevcontainerWritableVolumeMount's
// devcontainer.json: the read-only .devcontainer mount replaced by one of
// the workspace's volume (see volumeName), and the workspace mounted
// read-only where devcontainer mounts it by default,
// /workspaces/<its directory name>.
func volumeConfig(t *testing.T) func(ws string, cfg []byte) []byte {
	return func(ws string, cfg []byte) []byte {
		requireReadOnlyMount(t, cfg)
		mount := "source=" + volumeName(ws) + ",target=${containerWorkspaceFolder}/.devcontainer,type=volume"
		cfg = readOnlyMount.ReplaceAllLiteral(cfg, []byte(",\n    "+strconv.Quote(mount)))
		const mounts = `"mounts": [`
		if !bytes.Contains(cfg, []byte(mounts)) {
			t.Fatalf("example devcontainer.json no longer contains %s", mounts)
		}
		workspace := `"workspaceMount": "source=${localWorkspaceFolder},target=/workspaces/${localWorkspaceFolderBasename},type=bind,readonly",` + "\n" +
			`  "workspaceFolder": "/workspaces/${localWorkspaceFolderBasename}",` + "\n  "
		return bytes.Replace(cfg, []byte(mounts), []byte(workspace+mounts), 1)
	}
}

// volumeName is the name of the volume TestDevcontainerWritableVolumeMount
// creates for the workspace ws: unique as ws's temp directory is.
func volumeName(ws string) string {
	return "hrvol-" + filepath.Base(filepath.Dir(ws))
}

// TestDevcontainerWritableMountWithTheCheckOff brings up the same variant
// with the mount check turned off on the host (HOSTRUNNER_MOUNT_CHECK=false
// for the `hostrunner up` the devcontainer CLI runs, which records the
// setting in its request, and `hostrunner allow` allows that request): the
// daemon runs the commands its rules allow. Its daemon first runs in a
// process of its own (HOSTRUNNER_PROCESS=own), the one scenario that does;
// the test then runs `devcontainer up` again without the process setting
// and without a new allow, and the daemon moves to the shared process.
func TestDevcontainerWritableMountWithTheCheckOff(t *testing.T) {
	eachRuntime(t, func(t *testing.T) string { return newWorkspace(t, true) }, func(t *testing.T, e env) {
		e.extra = []string{"HOSTRUNNER_MOUNT_CHECK=false", "HOSTRUNNER_PROCESS=own"}
		testWritableMountWithTheCheckOff(t, e)
	})
}

// TestDevcontainerGitMounts brings up the example with its git mounts: git
// runs while they hold, and the daemon refuses it, naming the container path
// only, once the host replaces .git/config by a rename (as git itself does
// to write its configuration), which removes the container's read-only mount
// of it. Commands of rules without mount requirements keep running.
func TestDevcontainerGitMounts(t *testing.T) {
	eachRuntime(t, func(t *testing.T) string { return newWorkspaceWith(t, false, nil) }, testGitMounts)
}

// TestDevcontainerWithoutGitMounts brings up the example without its git
// mounts: the daemon refuses git, naming the container path only, and keeps
// running the commands of rules without mount requirements.
func TestDevcontainerWithoutGitMounts(t *testing.T) {
	eachRuntime(t, func(t *testing.T) string { return newWorkspaceWith(t, false, withoutGitMounts(t)) }, testWithoutGitMounts)
}

// TestDevcontainerTwoConfigs brings up two devcontainer configs of one
// workspace: an everyday one without hostrunner, whose container mounts the
// workspace read-write and so can write .devcontainer/, and the agent's, the
// example, whose `hostrunner up` may carry a container selector. Without a
// selector the agent's daemon follows the everyday container too, so it
// refuses every command, saying another container's mounts are at fault and
// naming it; with `--config-file` or with `--devcontainer-id` it follows the
// agent's container alone and runs them while the everyday container runs.
func TestDevcontainerTwoConfigs(t *testing.T) {
	for _, tt := range []struct {
		name     string
		selector []string // flags added to the agent's `hostrunner up`
		refused  bool     // whether the daemon refuses the agent's commands
	}{
		{name: "no selector", refused: true},
		{name: "config file", selector: []string{"--config-file", agentConfigRel}},
		{name: "devcontainer id", selector: []string{"--devcontainer-id", "${devcontainerId}"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			eachRuntime(t, func(t *testing.T) string { return newTwoConfigsWorkspace(t, tt.selector...) },
				func(t *testing.T, e env) { testTwoConfigs(t, e, tt.refused) })
		})
	}
}

// TestDevcontainerPerRequest brings up the example with process: per-request
// (HOSTRUNNER_PROCESS=per-request) through the real user systemd, which it
// needs: the test skips where `systemctl --user` is unavailable. No daemon
// runs; hostrun reaches the host through the activation socket, and no
// hostrunner process stays on the host between commands, across a full
// session: commands, `--ask` with an approval session, a rules edit and a
// stop.
func TestDevcontainerPerRequest(t *testing.T) {
	requireUserSystemd(t)
	eachRuntime(t, func(t *testing.T) string { return newWorkspaceWith(t, false, nil) }, func(t *testing.T, e env) {
		e.extra = []string{"HOSTRUNNER_PROCESS=per-request"}
		testPerRequest(t, e)
	})
}

// requireUserSystemd skips the test unless the user service manager answers:
// XDG_RUNTIME_DIR is set, which holds its unit directory, and `systemctl
// --user show-environment` succeeds within systemdProbeTimeout. The reason
// names what is missing.
func requireUserSystemd(t *testing.T) {
	t.Helper()
	if os.Getenv("XDG_RUNTIME_DIR") == "" {
		t.Skip("XDG_RUNTIME_DIR is not set, so there is no user service manager unit directory")
	}
	ctx, cancel := context.WithTimeout(context.Background(), systemdProbeTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "systemctl", "--user", "show-environment")
	cmd.WaitDelay = time.Second
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Skipf("`systemctl --user show-environment` failed, so the user service manager is unavailable: %v: %s", err, lastLines(string(out), 3))
	}
}

// stopActivation ends what a per-request `hostrunner up` left for the
// runtime directory runtimeDir as a human on the host does, with `hostrunner
// stop --dir <runtimeDir> --kill`: the activation socket, its units in
// unitDir, the files beside the runtime directory and any request process
// still running. It does nothing once a stop has removed the socket unit,
// and reports a stop that fails.
func (e env) stopActivation(t *testing.T, unitDir, runtimeDir string) {
	t.Helper()
	if _, err := os.Stat(filepath.Join(unitDir, activation.SocketUnit(runtimeDir))); os.IsNotExist(err) {
		return
	}
	if _, err := run(t, e.vars(), filepath.Join(e.bin, "hostrunner"), "stop", "--dir", runtimeDir, "--kill"); err != nil {
		t.Errorf("hostrunner stop --dir %s --kill: %v", runtimeDir, err)
	}
}

// cleanUp removes everything a run left behind for the workspace, whether
// or not `devcontainer up` succeeded: its containers (found by label), its
// daemons (one armed by the last up would otherwise wait up to 30 min for a
// container that never returns), and its runtime directories (found by
// their daemon.log). The daemons need two ways: the /proc loop finds only
// the `hostrunner serve` processes, by their --workspace argument, while a
// daemon of the shared process has no process of its own to find, so
// `hostrunner stop --dir <runtime dir> --kill` stops it (the shared process
// ends with its last daemon).
func (e env) cleanUp(t *testing.T) {
	out, _ := run(t, os.Environ(), e.runtime, "ps", "-aq", "--filter", "label=devcontainer.local_folder="+e.ws)
	for _, id := range strings.Fields(out) {
		_, _ = run(t, os.Environ(), e.runtime, "rm", "-f", id)
	}
	cmdlines, _ := filepath.Glob("/proc/[0-9]*/cmdline")
	for _, path := range cmdlines {
		data, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		args := strings.Split(string(data), "\x00")
		if len(args) > 1 && filepath.Base(args[0]) == "hostrunner" && args[1] == "serve" && slices.Contains(args, e.ws) {
			if pid, err := strconv.Atoi(filepath.Base(filepath.Dir(path))); err == nil {
				_ = syscall.Kill(pid, syscall.SIGTERM)
			}
		}
	}
	logs, _ := filepath.Glob(filepath.Join(os.Getenv("XDG_RUNTIME_DIR"), "hostrunner", "*", "daemon.log"))
	for _, log := range logs {
		if data, err := os.ReadFile(log); err == nil && bytes.Contains(data, []byte(`workspace="`+e.ws+`"`)) {
			_, _ = run(t, e.vars(), filepath.Join(e.bin, "hostrunner"), "stop", "--dir", filepath.Dir(log), "--kill")
			os.RemoveAll(filepath.Dir(log))
		}
	}
}

func testLifecycle(t *testing.T, e env) {
	t.Cleanup(func() { e.cleanUp(t) })
	e.allowAfterRefusedUp(t)
	container := e.up(t)
	runtimeDir := e.runtimeDirOf(t, container)
	socket := filepath.Join(runtimeDir, "hostrunner.sock")

	t.Run("hostrun runs in the host workspace", func(t *testing.T) {
		e.expectHostrunWorks(t)
	})

	t.Run("the daemon lives in the shared process", func(t *testing.T) {
		expectServedBy(t, socket, sharedSubcommand)
	})

	t.Run("example rules allow git in the host workspace", func(t *testing.T) {
		got, err := e.exec(t, "hostrun", "git", "rev-parse", "--show-toplevel")
		if err != nil {
			t.Fatal(err)
		}
		if strings.TrimSpace(got) != e.ws {
			t.Fatalf("git rev-parse --show-toplevel = %q, want %q", strings.TrimSpace(got), e.ws)
		}
	})

	t.Run("example rules deny a force push", func(t *testing.T) {
		_, err := e.exec(t, "hostrun", "git", "push", "--force")
		if err == nil || !strings.Contains(err.Error(), `denied by rule "git push": flag --force is not allowed`) {
			t.Fatalf("got %v, want the rule denial", err)
		}
		if _, err := e.exec(t, "hostrun", "rm", "-rf", "."); err == nil || !strings.Contains(err.Error(), `no rule allows "rm -rf"`) {
			t.Fatalf("got %v, want an unlisted command denied", err)
		}
	})

	t.Run("the approval socket is out of the container's reach", func(t *testing.T) {
		approvalSocket := runtimeDir + ".approval.sock"
		if info, err := os.Stat(approvalSocket); err != nil || info.Mode().Type() != os.ModeSocket {
			t.Fatalf("approval socket %s on the host: %v", approvalSocket, err)
		}
		// The container mounts the runtime directory alone, at
		// /run/hostrunner, and the workspace; no approval socket is in either
		// or beside the runtime directory.
		got, err := e.exec(t, "sh", "-c", `find /run "$PWD" -name '*.approval.sock'`)
		if err != nil {
			t.Fatalf("searching the container: %v", err)
		}
		if strings.TrimSpace(got) != "" {
			t.Fatalf("the container sees an approval socket:\n%s", got)
		}
		start := time.Now()
		_, err = e.exec(t, "hostrun", "--ask", "rm", "-rf", ".")
		var exitErr *exec.ExitError
		if !errors.As(err, &exitErr) || exitErr.ExitCode() != 126 || !strings.Contains(err.Error(), "not approved: no approval session serves this devcontainer") {
			t.Fatalf("got %v, want --ask refused with 126 without a session", err)
		}
		if waited := time.Since(start); waited > cliTimeout/10 {
			t.Fatalf("--ask without a session took %v, want it refused at once", waited)
		}
	})

	t.Run("hostrun writes on the host", func(t *testing.T) {
		if _, err := e.exec(t, "hostrun", "sh", "-c", "echo from-host > created.txt"); err != nil {
			t.Fatal(err)
		}
		data, err := os.ReadFile(filepath.Join(e.ws, "created.txt"))
		if err != nil || string(data) != "from-host\n" {
			t.Fatalf("host file: %q, %v", data, err)
		}
	})

	t.Run("container cannot write .devcontainer or the runtime dir", func(t *testing.T) {
		for _, path := range []string{".devcontainer/tampered", "/run/hostrunner/tampered"} {
			if _, err := e.exec(t, "sh", "-c", "touch "+path); err == nil {
				t.Errorf("writing %s succeeded", path)
			}
		}
		for _, path := range []string{filepath.Join(e.ws, ".devcontainer", "tampered"), filepath.Join(runtimeDir, "tampered")} {
			if _, err := os.Stat(path); err == nil {
				t.Errorf("%s appeared on the host", path)
			}
		}
	})

	t.Run("second up reuses the daemon", func(t *testing.T) {
		e.up(t)
		e.expectHostrunWorks(t)
		if n := daemonStarts(t, runtimeDir); n != 1 {
			t.Fatalf("%d daemons started, want 1", n)
		}
	})

	t.Run("a hand-edited rules file is reread without a restart", func(t *testing.T) {
		if _, err := e.exec(t, "hostrun", "echo", "hi"); err == nil {
			t.Fatal("echo allowed before the rule was added")
		}
		rulesFile := filepath.Join(e.ws, ".devcontainer", "hostrunner-rules.yaml")
		data, err := os.ReadFile(rulesFile)
		if err != nil {
			t.Fatal(err)
		}
		data = append(data, "\n  - command: echo\n    args: any\n"...)
		before := daemonStarts(t, runtimeDir)
		if err := os.WriteFile(rulesFile, data, 0o644); err != nil {
			t.Fatal(err)
		}
		e.allow(t)
		// The daemon looks at the file every 2 s.
		deadline := time.Now().Add(10 * time.Second)
		for {
			got, err := e.exec(t, "hostrun", "echo", "hi")
			if err == nil && strings.TrimSpace(got) == "hi" {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("echo after the rule was added: %q, %v", got, err)
			}
			time.Sleep(500 * time.Millisecond)
		}
		e.up(t)
		if n := daemonStarts(t, runtimeDir); n != before {
			t.Fatalf("%d daemon starts, want %d (the rules reread, the daemon kept)", n, before)
		}
	})

	t.Run("restart picks up a hand-edited rules file", func(t *testing.T) {
		if _, err := e.exec(t, "hostrun", "printf", "hi"); err == nil {
			t.Fatal("printf allowed before the rule was added")
		}
		rulesFile := filepath.Join(e.ws, ".devcontainer", "hostrunner-rules.yaml")
		data, err := os.ReadFile(rulesFile)
		if err != nil {
			t.Fatal(err)
		}
		data = append(data, "\n  - command: printf\n    args: any\n"...)
		if err := os.WriteFile(rulesFile, data, 0o644); err != nil {
			t.Fatal(err)
		}
		e.allow(t)
		before := daemonStarts(t, runtimeDir)
		// By its path: exec resolves a bare name with the test's own PATH,
		// not e.vars()'s, and would find an installed hostrunner.
		if _, err := run(t, e.vars(), filepath.Join(e.bin, "hostrunner"), "restart", "--dir", runtimeDir); err != nil {
			t.Fatalf("hostrunner restart: %v", err)
		}
		if got, err := e.exec(t, "hostrun", "printf", "hi"); err != nil || got != "hi" {
			t.Fatalf("printf after the restart: %q, %v", got, err)
		}
		if n := daemonStarts(t, runtimeDir); n != before+1 {
			t.Fatalf("%d daemon starts, want %d (restarted)", n, before+1)
		}
	})

	// The settings files are read as they are at the restart: a workspace
	// settings file written now names another rules file, which the new
	// daemon serves, and the next up arms it as it is.
	t.Run("restart picks up an edited workspace settings file", func(t *testing.T) {
		if _, err := e.exec(t, "hostrun", "uname"); err == nil {
			t.Fatal("uname allowed before the settings named rules allowing it")
		}
		dotDir := filepath.Join(e.ws, ".devcontainer")
		data, err := os.ReadFile(filepath.Join(dotDir, "hostrunner-rules.yaml"))
		if err != nil {
			t.Fatal(err)
		}
		data = append(data, "\n  - command: uname\n    args: none\n"...)
		for name, content := range map[string][]byte{"other.yaml": data, "hostrunner.yaml": []byte("rules_file: .devcontainer/other.yaml\n")} {
			if err := os.WriteFile(filepath.Join(dotDir, name), content, 0o644); err != nil {
				t.Fatal(err)
			}
		}
		// The daemon does not watch this file: a restart of settings not
		// allowed fails before the old daemon stops, and records the request.
		if _, err := run(t, e.vars(), filepath.Join(e.bin, "hostrunner"), "restart", "--dir", runtimeDir); err == nil {
			t.Fatal("hostrunner restart succeeded with the settings not allowed")
		}
		e.allow(t)
		before := daemonStarts(t, runtimeDir)
		if _, err := run(t, e.vars(), filepath.Join(e.bin, "hostrunner"), "restart", "--dir", runtimeDir); err != nil {
			t.Fatalf("hostrunner restart: %v", err)
		}
		if got, err := e.exec(t, "hostrun", "uname"); err != nil || strings.TrimSpace(got) == "" {
			t.Fatalf("uname after the restart: %q, %v", got, err)
		}
		if n := daemonStarts(t, runtimeDir); n != before+1 {
			t.Fatalf("%d daemon starts, want %d (restarted)", n, before+1)
		}
	})

	t.Run("daemon survives a rebuild slower than its grace period", func(t *testing.T) {
		before := daemonStarts(t, runtimeDir)
		container = e.up(t, "--remove-existing-container", "--build-no-cache")
		e.expectHostrunWorks(t)
		if n := daemonStarts(t, runtimeDir); n != before {
			t.Fatalf("%d daemon starts, want %d (none during the rebuild)", n, before)
		}
	})

	// Stopped at once, before the daemon may have polled: it still sees the
	// container the rebuild started (#12).
	t.Run("daemon exits after the rebuilt container stops at once", func(t *testing.T) {
		e.stopAndExpectDaemonExit(t, container, socket)
	})

	t.Run("restart brings a new daemon", func(t *testing.T) {
		before := daemonStarts(t, runtimeDir)
		container = e.up(t)
		e.expectHostrunWorks(t)
		if n := daemonStarts(t, runtimeDir); n != before+1 {
			t.Fatalf("%d daemon starts, want %d", n, before+1)
		}
	})

	// `up` started the stopped container again under the same ID.
	t.Run("daemon exits after the restarted container stops at once", func(t *testing.T) {
		e.stopAndExpectDaemonExit(t, container, socket)
	})
}

func testWritableMount(t *testing.T, e env) {
	t.Cleanup(func() { e.cleanUp(t) })
	e.allowAfterRefusedUp(t)
	container := e.up(t)

	want := `the container "` + e.containerName(t, container) + `" can write ` + e.containerPath(".devcontainer") + ","
	// --ask is refused by the same mount gate, before the daemon looks for an
	// approval session.
	for _, args := range [][]string{{"pwd"}, {"--dry-run", "pwd"}, {"--ask", "pwd"}} {
		e.expectMountRefused(t, want, args...)
	}
	expectServedBy(t, filepath.Join(e.runtimeDirOf(t, container), "hostrunner.sock"), sharedSubcommand)
}

// testWritableMountWithTheCheckOff brings the container up with the mount
// check off and the daemon in a process of its own (e.extra holds
// HOSTRUNNER_MOUNT_CHECK=false and HOSTRUNNER_PROCESS=own), and checks that
// hostrun works. It then models the upgrade to the shared default: the
// process setting is dropped from e.extra, and `devcontainer up` runs again
// without a new `hostrunner allow`, as the allow recorded under process:
// own must still cover the daemon (the process is not among the allowed
// settings). The daemon steps aside, and up starts it in the shared
// process on the same socket, where hostrun works again.
func testWritableMountWithTheCheckOff(t *testing.T, e env) {
	t.Cleanup(func() { e.cleanUp(t) })
	e.allowAfterRefusedUp(t)
	container := e.up(t)
	e.expectHostrunWorks(t)
	socket := filepath.Join(e.runtimeDirOf(t, container), "hostrunner.sock")
	expectServedBy(t, socket, serveSubcommand)

	e.extra = []string{"HOSTRUNNER_MOUNT_CHECK=false"}
	e.up(t)
	e.expectHostrunWorks(t)
	expectServedBy(t, socket, sharedSubcommand)
}

// testGitMounts brings the container up with the example's git mounts and
// checks that `hostrun git status` runs, then replaces .git/config on the
// host the way git does, by writing .git/config.lock and renaming it over
// config: the rename removes the container's read-only mount of the file, so
// .git/config is writable through the .git mount and the daemon must refuse
// git from then on, while `hostrun pwd` (a rule without requirements) works.
func testGitMounts(t *testing.T, e env) {
	t.Cleanup(func() { e.cleanUp(t) })
	e.allowAfterRefusedUp(t)
	e.up(t)

	if _, err := e.exec(t, "hostrun", "git", "status"); err != nil {
		t.Fatalf("hostrun git status with the git mounts: %v", err)
	}

	config := filepath.Join(e.ws, ".git", "config")
	data, err := os.ReadFile(config)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(config+".lock", data, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(config+".lock", config); err != nil {
		t.Fatal(err)
	}

	e.expectMountRefused(t, e.containerPath(".git", "config"), "git", "status")
	e.expectHostrunWorks(t)
}

// testWithoutGitMounts brings the container up without the git mounts and
// checks that the daemon refuses `hostrun git status` because .git is not a
// mount point of its own, while `hostrun pwd` (a rule without requirements)
// works.
func testWithoutGitMounts(t *testing.T, e env) {
	t.Cleanup(func() { e.cleanUp(t) })
	e.allowAfterRefusedUp(t)
	container := e.up(t)

	want := `the container "` + e.containerName(t, container) + `" does not have ` + e.containerPath(".git") + " as a mount point of its own"
	e.expectMountRefused(t, want, "git", "status")
	e.expectHostrunWorks(t)
}

const (
	// everydayConfig is the everyday devcontainer config of the two-config
	// scenarios: no hostrunner, and the default workspace mount, which is
	// read-write, so its container can write .devcontainer/.
	everydayConfig = `{
  "name": "everyday",
  "image": "docker.io/library/alpine:3"
}
`
	// agentConfigRel is the agent config's path in the workspace, as the
	// README's two-config example gives it to --config-file.
	agentConfigRel = ".devcontainer/agent/devcontainer.json"
	// lastUpArgs is the last argument of the example's initializeCommand,
	// after which a selector flag can follow.
	lastUpArgs = `"--container-workspace", "${containerWorkspaceFolder}"`
)

// withSelectorFlags returns cfg, the example's devcontainer.json, with flags
// added to the arguments of its `hostrunner up`; cfg as it is for no flags.
func withSelectorFlags(t *testing.T, cfg []byte, flags []string) []byte {
	t.Helper()
	if !bytes.Contains(cfg, []byte(lastUpArgs)) {
		t.Fatalf("example devcontainer.json no longer contains %s", lastUpArgs)
	}
	if len(flags) == 0 {
		return cfg
	}
	quoted := make([]string, len(flags))
	for i, flag := range flags {
		quoted[i] = strconv.Quote(flag)
	}
	return bytes.Replace(cfg, []byte(lastUpArgs), []byte(lastUpArgs+",\n    "+strings.Join(quoted, ", ")), 1)
}

// newTwoConfigsWorkspace makes the workspace of the two-config scenarios,
// from newWorkspaceWith's: .devcontainer/devcontainer.json is the everyday
// config (see everydayConfig), the example's rules stay in .devcontainer/,
// and agentConfigRel is the example's config with the selector flags added
// to its `hostrunner up`.
func newTwoConfigsWorkspace(t *testing.T, selector ...string) string {
	t.Helper()
	var agent []byte
	ws := newWorkspaceWith(t, false, func(_ string, cfg []byte) []byte {
		agent = withSelectorFlags(t, cfg, selector)
		return []byte(everydayConfig)
	})
	file := filepath.Join(ws, agentConfigRel)
	if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, agent, 0o644); err != nil {
		t.Fatal(err)
	}
	return ws
}

// containerName returns the runtime's name of the container, without the
// leading slash docker reports.
func (e env) containerName(t *testing.T, container string) string {
	t.Helper()
	out, err := run(t, os.Environ(), e.runtime, "inspect", "-f", "{{.Name}}", container)
	name := strings.TrimPrefix(strings.TrimSpace(out), "/")
	if err != nil || name == "" {
		t.Fatalf("find the name of %s: %v %s", container, err, out)
	}
	return name
}

// expectRunning fails the test unless the runtime reports the container as
// running.
func (e env) expectRunning(t *testing.T, container string) {
	t.Helper()
	out, err := run(t, os.Environ(), e.runtime, "inspect", "-f", "{{.State.Running}}", container)
	if err != nil || strings.TrimSpace(out) != "true" {
		t.Fatalf("container %s is not running: %v %q", container, err, out)
	}
}

// selectorPoll is the poll interval of the agent's daemon in the selector
// cases, given as HOSTRUNNER_POLL_INTERVAL, which up, allow and restart
// all read: poll_interval is in the allow, and restart does not take it
// from the running daemon, so an up flag would leave the restarted daemon
// another interval than the one allowed.
const selectorPoll = 500 * time.Millisecond

// settle is how long a daemon that does not pick a container is given to
// notice it: a dozen of its polls (see selectorPoll).
const settle = 12 * selectorPoll

// testTwoConfigs brings up the agent's container with its `hostrunner up`
// (see newTwoConfigsWorkspace) and then the everyday container, which starts
// after the daemon's arm and so, unless the selector excludes it, joins the
// armed containers. With refused the daemon follows the everyday container:
// it logs it, and hostrun is refused by the mount check (exit 126) with the
// everyday container worded as another container, by its name, which also
// shows that the daemon sees the client's process in the host's PID
// namespace. Without refused the selector keeps the daemon to the agent's
// container: once the daemon, polling every selectorPoll, has had settle to
// notice the everyday container, which is still running, its log never names
// it and hostrun runs in the host workspace; so it stays after `hostrunner
// restart`, whose new daemon keeps the selector of the old one.
func testTwoConfigs(t *testing.T, e env, refused bool) {
	t.Cleanup(func() { e.cleanUp(t) })
	everyday := e
	everyday.config = filepath.Join(e.ws, ".devcontainer", "devcontainer.json")
	if !refused {
		e.extra = append(e.extra, "HOSTRUNNER_POLL_INTERVAL="+selectorPoll.String())
	}

	e.config = filepath.Join(e.ws, agentConfigRel)
	e.allowAfterRefusedUp(t)
	runtimeDir := e.runtimeDirOf(t, e.up(t))
	everydayContainer := everyday.up(t)
	name := e.containerName(t, everydayContainer)

	if refused {
		eventually(t, pendingWait, func() bool { return strings.Contains(daemonLog(t, runtimeDir), name) },
			func() string {
				return fmt.Sprintf("the daemon log does not name the everyday container %q:\n%s", name, daemonLog(t, runtimeDir))
			})
		e.expectMountRefused(t, `another container ("`+name+`")`, "pwd")
	} else {
		time.Sleep(settle)
		e.expectHostrunWorks(t)
		if log := daemonLog(t, runtimeDir); strings.Contains(log, name) {
			t.Fatalf("the daemon log names the everyday container %q:\n%s", name, log)
		}
		before := daemonStarts(t, runtimeDir)
		// By its path: exec resolves a bare name with the test's own PATH,
		// not e.vars()'s, and would find an installed hostrunner.
		if _, err := run(t, e.vars(), filepath.Join(e.bin, "hostrunner"), "restart", "--dir", runtimeDir); err != nil {
			t.Fatalf("hostrunner restart: %v", err)
		}
		if n := daemonStarts(t, runtimeDir); n != before+1 {
			t.Fatalf("%d daemon starts, want %d (restarted)", n, before+1)
		}
		time.Sleep(settle)
		e.expectHostrunWorks(t)
		if log := daemonLog(t, runtimeDir); strings.Contains(log, name) {
			t.Fatalf("after the restart, the daemon log names the everyday container %q:\n%s", name, log)
		}
	}
	e.expectRunning(t, everydayContainer)
}

// testPerRequest brings the container up with e.extra holding
// HOSTRUNNER_PROCESS=per-request and checks what the mode promises: hostrun
// runs host commands, returning their output and exit code, with no daemon,
// and `up` left the activation socket, active, and its template service in the
// user unit directory; `--ask` reaches an approval session; a rules edit is
// served once allowed, the allowed rules until then; `hostrunner stop`
// removes the activation socket and its units. No hostrunner process stays
// on the host between commands but the test's approval session.
func testPerRequest(t *testing.T, e env) {
	t.Cleanup(func() { e.cleanUp(t) })
	e.allowAfterRefusedUp(t)
	container := e.up(t)
	runtimeDir := e.runtimeDirOf(t, container)
	unitDir, err := activation.UnitDir(os.Getenv("XDG_RUNTIME_DIR"))
	if err != nil {
		t.Fatal(err)
	}
	// Registered once the runtime directory, which names the units, is
	// known, and after cleanUp's, so it runs before the container is removed.
	t.Cleanup(func() { e.stopActivation(t, unitDir, runtimeDir) })
	expectNoDaemon(t, runtimeDir)
	e.expectNoHostrunnerProcess(t)

	t.Run("hostrun runs in the host workspace", func(t *testing.T) {
		e.expectHostrunWorks(t)
		e.expectNoHostrunnerProcess(t)
	})

	t.Run("hostrun returns the output and exit code of a host command", func(t *testing.T) {
		got, err := e.exec(t, "hostrun", "sh", "-c", "echo from-host; exit 3")
		var exitErr *exec.ExitError
		if !errors.As(err, &exitErr) || exitErr.ExitCode() != 3 {
			t.Fatalf("hostrun sh -c = %v, want exit 3", err)
		}
		if got != "from-host\n" {
			t.Fatalf("hostrun sh -c output = %q, want %q", got, "from-host\n")
		}
		e.expectNoHostrunnerProcess(t)
	})

	t.Run("up leaves the activation socket and the template service", func(t *testing.T) {
		for _, unit := range []string{activation.SocketUnit(runtimeDir), activation.ServiceUnit(runtimeDir)} {
			if _, err := os.Stat(filepath.Join(unitDir, unit)); err != nil {
				t.Errorf("unit file: %v", err)
			}
		}
		if out, err := run(t, os.Environ(), "systemctl", "--user", "is-active", activation.SocketUnit(runtimeDir)); err != nil || strings.TrimSpace(out) != "active" {
			t.Errorf("activation socket state = %q, %v, want active", strings.TrimSpace(out), err)
		}
	})

	t.Run("hostrun --ask runs a command the approval session approves", func(t *testing.T) {
		s := e.startApproval(t, runtimeDir)
		s.waitFor(t, "waiting for requests")
		type result struct {
			out string
			err error
		}
		done := make(chan result, 1)
		go func() {
			out, err := e.exec(t, "hostrun", "--ask", "id", "-u")
			done <- result{out, err}
		}()
		s.waitFor(t, approvePrompt)
		s.answer(t, "o")
		r := <-done
		if r.err != nil {
			t.Fatalf("hostrun --ask id -u: %v", r.err)
		}
		if got, want := strings.TrimSpace(r.out), strconv.Itoa(os.Getuid()); got != want {
			t.Fatalf("hostrun --ask id -u output = %q, want %q", got, want)
		}
		e.expectNoHostrunnerProcess(t, s.cmd.Process.Pid)
		s.quit(t)
		e.expectNoHostrunnerProcess(t)
	})

	t.Run("a rules edit is served once allowed, the allowed rules until then", func(t *testing.T) {
		e.addRule(t, "  - command: uname\n    args: none\n")
		_, err := e.exec(t, "hostrun", "uname")
		var exitErr *exec.ExitError
		if !errors.As(err, &exitErr) || exitErr.ExitCode() != 126 {
			t.Fatalf("hostrun uname before the allow = %v, want exit 126", err)
		}
		e.expectHostrunWorks(t)
		e.allow(t)
		got, err := e.exec(t, "hostrun", "uname")
		if err != nil {
			t.Fatalf("hostrun uname after the allow: %v", err)
		}
		want, err := exec.Command("uname").Output()
		if err != nil {
			t.Fatal(err)
		}
		if got != string(want) {
			t.Fatalf("hostrun uname output = %q, want %q", got, want)
		}
		e.expectNoHostrunnerProcess(t)
	})

	t.Run("no daemon serves the runtime directory after the commands", func(t *testing.T) {
		expectNoDaemon(t, runtimeDir)
	})

	t.Run("no hostrunner process remains after the commands", func(t *testing.T) {
		e.expectNoHostrunnerProcess(t)
	})

	t.Run("a stop removes the activation socket and its units", func(t *testing.T) {
		if _, err := run(t, e.vars(), filepath.Join(e.bin, "hostrunner"), "stop", "--dir", runtimeDir, "--wait"); err != nil {
			t.Fatalf("hostrunner stop: %v", err)
		}
		for _, file := range []string{
			filepath.Join(unitDir, activation.SocketUnit(runtimeDir)),
			filepath.Join(unitDir, activation.ServiceUnit(runtimeDir)),
			filepath.Join(runtimeDir, "hostrunner.sock"),
		} {
			if _, err := os.Stat(file); !os.IsNotExist(err) {
				t.Errorf("%s after the stop: %v, want it gone", file, err)
			}
		}
		_, err := e.exec(t, "hostrun", "pwd")
		var exitErr *exec.ExitError
		if !errors.As(err, &exitErr) || exitErr.ExitCode() != 125 {
			t.Fatalf("hostrun pwd after the stop = %v, want exit 125", err)
		}
		e.expectNoHostrunnerProcess(t)
	})
}

// addRule appends rule, YAML lines of one entry of the rules list, to the
// workspace's rules file, as a human edits it on the host. The new file
// replaces the old one by a rename, so no request reads it half-written.
func (e env) addRule(t *testing.T, rule string) {
	t.Helper()
	file := filepath.Join(e.ws, ".devcontainer", "hostrunner-rules.yaml")
	data, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	tmp := file + ".tmp"
	if err := os.WriteFile(tmp, append(data, rule...), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(tmp, file); err != nil {
		t.Fatal(err)
	}
}

const (
	// approvePrompt ends the block of an approval request the approval
	// session shows.
	approvePrompt = "answer [r]efuse [o]nce [s]ession stan[d]ing [a]dd rule [c]md [h]elp ? "
	// approveWait bounds each wait for the approval session: for it to
	// print, and for it to exit.
	approveWait = 30 * time.Second
)

// lockedBuffer is a bytes.Buffer that the approval session's process
// writes and the test reads at the same time.
type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

// Write appends p, for the process's stdout and stderr.
func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

// String returns all written so far.
func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// approvalSession is a `hostrunner approve --dir` of a runtime directory,
// run as a human on the host runs it: the test types on its stdin and
// reads what it prints.
type approvalSession struct {
	cmd   *exec.Cmd
	in    io.WriteCloser
	out   *lockedBuffer
	seen  int           // how much of out the test has read
	ended chan struct{} // closed once the process has exited
}

// startApproval starts an approval session for runtimeDir in the host
// workspace, with the environment of the commands the test runs on the
// host, and returns at once. The end of the test closes its input, which
// ends it, and kills it if it has not ended within approveWait.
func (e env) startApproval(t *testing.T, runtimeDir string) *approvalSession {
	t.Helper()
	cmd := exec.Command(filepath.Join(e.bin, "hostrunner"), "approve", "--dir", runtimeDir)
	cmd.Dir, cmd.Env = e.ws, e.vars()
	in, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	s := &approvalSession{cmd: cmd, in: in, out: &lockedBuffer{}, ended: make(chan struct{})}
	cmd.Stdout, cmd.Stderr = s.out, s.out
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	go func() {
		defer close(s.ended)
		_ = cmd.Wait()
	}()
	t.Cleanup(func() {
		in.Close()
		select {
		case <-s.ended:
		case <-time.After(approveWait):
			_ = cmd.Process.Kill()
			<-s.ended
			t.Errorf("the approval session did not end once its input did; it printed %q", s.out.String())
		}
	})
	return s
}

// waitFor waits up to approveWait until the session prints text after
// what the test has read, and marks it read; a session that exits without
// printing it fails the test at once.
func (s *approvalSession) waitFor(t *testing.T, text string) {
	t.Helper()
	deadline := time.Now().Add(approveWait)
	for {
		exited := false
		select {
		case <-s.ended:
			exited = true // all it printed is in out
		default:
		}
		out := s.out.String()
		if i := strings.Index(out[s.seen:], text); i >= 0 {
			s.seen += i + len(text)
			return
		}
		if exited || time.Now().After(deadline) {
			t.Fatalf("the approval session did not print %q; it printed %q", text, out[s.seen:])
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// answer types line, and Enter, in the session.
func (s *approvalSession) answer(t *testing.T, line string) {
	t.Helper()
	if _, err := io.WriteString(s.in, line+"\n"); err != nil {
		t.Fatal(err)
	}
}

// quit types quit in the session and waits up to approveWait until it has
// exited.
func (s *approvalSession) quit(t *testing.T) {
	t.Helper()
	s.answer(t, "quit")
	select {
	case <-s.ended:
	case <-time.After(approveWait):
		t.Fatalf("the approval session did not end on quit; it printed %q", s.out.String())
	}
}

// processExitWait bounds how long a request process may take to exit
// once hostrun has: it ends with its command, a moment later.
const processExitWait = 5 * time.Second

// hostrunnerProcesses returns the pids of the running processes whose
// executable is the hostrunner the test built, but for those in except. It
// reads /proc, so it runs on Linux only, like the rest of e2e.
func (e env) hostrunnerProcesses(t *testing.T, except ...int) []int {
	t.Helper()
	want, err := filepath.EvalSymlinks(filepath.Join(e.bin, "hostrunner"))
	if err != nil {
		t.Fatal(err)
	}
	exes, _ := filepath.Glob("/proc/[0-9]*/exe")
	var pids []int
	for _, exe := range exes {
		pid, err := strconv.Atoi(filepath.Base(filepath.Dir(exe)))
		if err != nil || slices.Contains(except, pid) {
			continue
		}
		if got, err := os.Readlink(exe); err == nil && got == want {
			pids = append(pids, pid)
		}
	}
	return pids
}

// expectNoHostrunnerProcess fails the test unless, within processExitWait,
// no process of the hostrunner the test built runs on the host, but for
// those in except (the approval session the test runs): in per-request mode
// neither a daemon nor a request process stays between commands.
func (e env) expectNoHostrunnerProcess(t *testing.T, except ...int) {
	t.Helper()
	eventually(t, processExitWait,
		func() bool { return len(e.hostrunnerProcesses(t, except...)) == 0 },
		func() string {
			return fmt.Sprintf("hostrunner processes %v still run %v after the last command; want none in per-request mode",
				e.hostrunnerProcesses(t, except...), processExitWait)
		})
}

// expectNoDaemon fails the test when anything accepts connections on the
// approval socket of runtimeDir, which only a daemon listens on: in
// per-request mode none runs.
func expectNoDaemon(t *testing.T, runtimeDir string) {
	t.Helper()
	socket := launch.ApprovalSocket(runtimeDir)
	conn, err := net.DialTimeout("unix", socket, time.Second)
	if err == nil {
		conn.Close()
		t.Errorf("a daemon answers on the approval socket %s; want none in per-request mode", socket)
	}
}

// stopAndExpectDaemonExit stops the container and waits for the daemon
// serving socket to exit.
func (e env) stopAndExpectDaemonExit(t *testing.T, container, socket string) {
	t.Helper()
	if _, err := run(t, os.Environ(), e.runtime, "stop", container); err != nil {
		t.Fatalf("stop: %v", err)
	}
	eventually(t, stopTimeout,
		func() bool { _, err := os.Stat(socket); return os.IsNotExist(err) },
		func() string {
			return fmt.Sprintf("daemon still serving %s %v after the container stopped", socket, stopTimeout)
		})
}
