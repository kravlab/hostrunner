package main

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/kravlab/hostrunner/internal/activation"
	"github.com/kravlab/hostrunner/internal/allow"
	"github.com/kravlab/hostrunner/internal/allow/allowtest"
	"github.com/kravlab/hostrunner/internal/protocol"
	"github.com/kravlab/hostrunner/internal/rules"
	"github.com/kravlab/hostrunner/internal/settings"
	"github.com/kravlab/hostrunner/internal/watch"
)

// A request process serves only the one connection socket activation
// handed it, for it: LISTEN_PID must be its own pid and LISTEN_FDS 1, or
// it serves nothing and says why.
func TestCheckActivationNeedsOneDescriptorForThisProcess(t *testing.T) {
	const pid = 4242
	tests := []struct {
		name string
		env  map[string]string
		want string // a part of the error; "" for none
	}{
		{"passed", map[string]string{"LISTEN_PID": "4242", "LISTEN_FDS": "1"}, ""},
		{"no LISTEN_PID", map[string]string{"LISTEN_FDS": "1"}, "LISTEN_PID is not set"},
		{"another process's", map[string]string{"LISTEN_PID": "4243", "LISTEN_FDS": "1"}, `LISTEN_PID is "4243", not this process (4242)`},
		{"no number", map[string]string{"LISTEN_PID": "x", "LISTEN_FDS": "1"}, `LISTEN_PID is "x", not this process (4242)`},
		{"no LISTEN_FDS", map[string]string{"LISTEN_PID": "4242"}, "LISTEN_FDS is not set"},
		{"two descriptors", map[string]string{"LISTEN_PID": "4242", "LISTEN_FDS": "2"}, `LISTEN_FDS is "2", want 1`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := checkActivation(envOf(tt.env), pid)
			if tt.want == "" {
				if err != nil {
					t.Fatalf("got %v, want none", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("got %v, want an error containing %q", err, tt.want)
			}
			if !strings.Contains(err.Error(), "socket activation") {
				t.Errorf("the error %q does not say a request process is started by socket activation", err)
			}
		})
	}
}

// activatedConn makes the descriptor socket activation handed the process
// its connection, closing the descriptor itself, and unsets the variables
// of the activation, so that no command the request runs inherits them.
func TestActivatedConnTakesTheDescriptorAndTheVariables(t *testing.T) {
	fds, err := syscall.Socketpair(syscall.AF_UNIX, syscall.SOCK_STREAM, 0)
	if err != nil {
		t.Fatal(err)
	}
	// Non-blocking, so that the peer's reads take a deadline.
	if err := syscall.SetNonblock(fds[1], true); err != nil {
		t.Fatal(err)
	}
	peer := os.NewFile(uintptr(fds[1]), "peer")
	defer peer.Close()
	for _, name := range []string{"LISTEN_PID", "LISTEN_FDS", "LISTEN_FDNAMES"} {
		t.Setenv(name, "set")
	}

	conn, err := activatedConn(uintptr(fds[0]))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if _, err := peer.WriteString("ping"); err != nil {
		t.Fatal(err)
	}
	got := make([]byte, 4)
	if _, err := io.ReadFull(conn, got); err != nil || string(got) != "ping" {
		t.Errorf("read %q, %v from the connection; want what the peer wrote", got, err)
	}
	// The peer sees the end of the stream once conn is closed only if no
	// other descriptor of the socket stays open: the handed one is closed.
	// Unlike a check of the descriptor number, which another descriptor may
	// reuse, this cannot pass by chance.
	conn.Close()
	if err := peer.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatal(err)
	}
	if n, err := peer.Read(make([]byte, 1)); n != 0 || err != io.EOF {
		t.Errorf("the peer read %d bytes, %v after the connection was closed; want the end of the stream, the handed descriptor closed", n, err)
	}
	for _, name := range []string{"LISTEN_PID", "LISTEN_FDS", "LISTEN_FDNAMES"} {
		if v, ok := os.LookupEnv(name); ok {
			t.Errorf("%s is still set to %q", name, v)
		}
	}
}

// prepareRequest prepares the request process of a runtime directory as
// serve would be prepared with the arguments of its arm record, but with
// the environment of up, which the environment file holds, in place of the
// process's: the settings and the allow store are resolved in it, the
// commands run with it, and the container runtimes are found in its PATH.
func TestPrepareRequestServesTheArmRecordWithTheEnvironmentOfUp(t *testing.T) {
	base := t.TempDir()
	dir := filepath.Join(base, "rt")
	upBin := filepath.Join(base, "upbin")
	if err := os.Mkdir(upBin, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(upBin, "docker"), []byte("#!/bin/sh\nexit 0\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("XDG_DATA_HOME", "/process-data")
	t.Setenv("HR_MARKER", "the process's")
	upEnv := []string{"PATH=" + upBin, "XDG_DATA_HOME=/up-data", "HR_MARKER=up's"}
	if err := activation.WriteEnv(activation.EnvFile(dir), upEnv); err != nil {
		t.Fatal(err)
	}
	armedAt := time.Date(2026, 12, 12, 10, 11, 12, 0, time.UTC)
	record := activation.Record{ArmedAt: armedAt, ServeArgs: []string{
		"--socket", filepath.Join(dir, "hostrunner.sock"), "--workspace", "/home/u/app", "--container-workspace", "/workspaces/app",
		"--rules-file", "/home/u/app/rules.yaml", "--watch", "--process", "per-request", "--no-mount-check",
	}}
	if err := activation.WriteRecord(activation.RecordFile(dir), record); err != nil {
		t.Fatal(err)
	}

	cfg, runtimes, gotRecord, err := prepareRequest(dir, "v1.2.3")
	if err != nil {
		t.Fatal(err)
	}
	for _, tt := range []struct {
		name      string
		got, want any
	}{
		{"socket", cfg.socket, filepath.Join(dir, "hostrunner.sock")},
		{"workspace", cfg.workspace, "/home/u/app"},
		{"rules file", cfg.RulesFile, "/home/u/app/rules.yaml"},
		{"watch", cfg.watch, true},
		{"mount check", cfg.MountCheck, false},
		{"process", cfg.Process, settings.ProcessPerRequest},
		{"runs in", cfg.runsIn, settings.ProcessPerRequest},
		{"version", cfg.version, "v1.2.3"},
		{"allow store", cfg.allows, allow.Store{Dir: "/up-data/hostrunner/allow"}},
		{"environment", cfg.environment.Getenv("HR_MARKER"), "up's"},
		{"armed at", gotRecord.ArmedAt.Equal(armedAt), true},
	} {
		if !reflect.DeepEqual(tt.got, tt.want) {
			t.Errorf("%s: got %v, want %v", tt.name, tt.got, tt.want)
		}
	}
	if len(runtimes) != 1 {
		t.Fatalf("runtimes %v, want the docker in the PATH of up", runtimes)
	}
	if cli, ok := runtimes[0].(watch.CLI); !ok || cli.Binary != filepath.Join(upBin, "docker") {
		t.Errorf("runtimes %v, want the docker in the PATH of up", runtimes)
	}
}

// requestOverPipe has serveRequest serve cfg for one request of frame type
// ft running argv in the container workspace, written as a client writes
// it, and returns the frame that ends the answer, an Exit or an Error.
func requestOverPipe(t *testing.T, cfg serveConfig, ft protocol.FrameType, argv ...string) protocol.Frame {
	t.Helper()
	return armedRequestOverPipe(t, cfg, activation.Record{}, ft, argv...)
}

// armedRequestOverPipe is requestOverPipe for the arm of record.
func armedRequestOverPipe(t *testing.T, cfg serveConfig, record activation.Record, ft protocol.FrameType, argv ...string) protocol.Frame {
	t.Helper()
	return loggedRequestOverPipe(t, cfg, record, slog.New(slog.DiscardHandler), ft, argv...)
}

// loggedRequestOverPipe is armedRequestOverPipe with the request process
// logging to log, which it may read once the call returns.
func loggedRequestOverPipe(t *testing.T, cfg serveConfig, record activation.Record, log *slog.Logger, ft protocol.FrameType, argv ...string) protocol.Frame {
	t.Helper()
	client, server := net.Pipe()
	defer client.Close()
	done := make(chan struct{})
	go func() {
		serveRequest(
			context.Background(),
			server,
			cfg,
			nil,
			record,
			log,
		)
		close(done)
	}()
	defer func() { <-done }()
	client.SetDeadline(time.Now().Add(5 * time.Second))
	if err := protocol.WriteJSON(client, ft, protocol.Request{Version: protocol.Version, Argv: argv, Cwd: cfg.containerWorkspace}); err != nil {
		t.Fatal(err)
	}
	for {
		f, err := protocol.ReadFrame(client)
		if err != nil {
			t.Fatalf("no Exit or Error frame: %v", err)
		}
		if f.Type == protocol.FrameExit || f.Type == protocol.FrameError {
			return f
		}
	}
}

// requireError fails the test unless f is an Error frame with code and
// message.
func requireError(t *testing.T, f protocol.Frame, code int, message string) {
	t.Helper()
	var e protocol.Error
	if f.Type != protocol.FrameError || protocol.DecodeJSON(f, &e) != nil || e.Code != code || e.Message != message {
		t.Errorf("got frame %d %+v, want Error %d %q", f.Type, e, code, message)
	}
}

// requireErrorContaining fails the test unless f is an Error frame with
// code and a message that holds part.
func requireErrorContaining(t *testing.T, f protocol.Frame, code int, part string) {
	t.Helper()
	var e protocol.Error
	if f.Type != protocol.FrameError || protocol.DecodeJSON(f, &e) != nil || e.Code != code || !strings.Contains(e.Message, part) {
		t.Errorf("got frame %d %+v, want Error %d holding %q", f.Type, e, code, part)
	}
}

// A request process whose rules file, with its daemon settings, is not
// allowed for its runtime directory refuses its request, a run and a dry
// run alike, with 126 and what up says when it is refused, and records the
// request for hostrunner allow to allow.
func TestServeRequestRefusesRulesNotAllowedAndRecordsTheRequest(t *testing.T) {
	cfg := printenvConfig(t)
	cfg.allows = allow.Store{Dir: t.TempDir()}
	policy, err := rules.Load(cfg.RulesFile)
	if err != nil {
		t.Fatal(err)
	}
	want := "the rules file (digest " + policy.Digest() + ") and the daemon settings are not allowed for this workspace: a human on the host runs hostrunner allow to allow them"

	for _, ft := range []protocol.FrameType{protocol.FrameRequest, protocol.FrameDryRun} {
		f := requestOverPipe(t, cfg, ft, "printenv", "PATH")
		requireError(t, f, protocol.ExitRejected, want)
		for _, hostPath := range []string{cfg.workspace, cfg.RulesFile} {
			if strings.Contains(string(f.Payload), hostPath) {
				t.Errorf("the message to the client holds the host path %q: %s", hostPath, f.Payload)
			}
		}
	}
	pending, err := cfg.allows.PendingAll(cfg.workspace)
	if err != nil {
		t.Fatal(err)
	}
	if len(pending) != 1 || pending[0].Digest != policy.Digest() || pending[0].RuntimeDir != filepath.Dir(cfg.socket) {
		t.Errorf("pending requests %+v, want one of digest %s for %s", pending, policy.Digest(), filepath.Dir(cfg.socket))
	}
}

// Rules not allowed with no copy of allowed rules to serve are refused by
// every request, with 126, but the pending request is recorded once: a
// second request finds it pending and does not write it again.
func TestServeRequestRecordsTheRequestOnceWhenRefusingRulesNotAllowed(t *testing.T) {
	cfg := printenvConfig(t)
	cfg.allows = allow.Store{Dir: t.TempDir()}
	digest := rules.ContentDigest([]byte(printenvRules))

	requireError(t, requestOverPipe(t, cfg, protocol.FrameRequest, "printenv", "PATH"), protocol.ExitRejected, notAllowedMessage(digest))
	files := requestFiles(t, cfg.allows)
	if len(files) != 1 {
		t.Fatalf("pending request files %v, want one", files)
	}
	past := time.Now().Add(-time.Hour).Truncate(time.Second)
	if err := os.Chtimes(files[0], past, past); err != nil {
		t.Fatal(err)
	}
	requireError(t, requestOverPipe(t, cfg, protocol.FrameRequest, "printenv", "PATH"), protocol.ExitRejected, notAllowedMessage(digest))

	if info, err := os.Stat(files[0]); err != nil || !info.ModTime().Equal(past) {
		t.Errorf("the pending request was written again by the second request: %v, %v", info, err)
	}
}

// A request process that cannot read its allow store refuses its request
// as a failure of hostrunner itself, 125, not as a refusal of its rules.
func TestServeRequestRefusesWithAHostrunErrorWhenTheAllowStoreCannotBeRead(t *testing.T) {
	cfg := printenvConfig(t)
	cfg.allows = allow.Store{Dir: "relative"} // which every method of a Store refuses
	f := requestOverPipe(t, cfg, protocol.FrameRequest, "printenv", "PATH")
	var e protocol.Error
	if f.Type != protocol.FrameError || protocol.DecodeJSON(f, &e) != nil || e.Code != protocol.ExitHostrunError {
		t.Errorf("got frame %d %+v, want Error %d", f.Type, e, protocol.ExitHostrunError)
	}
}

// The rules of the request tests of the copy of the allowed rules: those
// printenvConfig writes, which the copy holds, and an edit of them.
const (
	printenvRules = "rules:\n  - command: printenv\n    args: any\n"
	editedRules   = printenvRules + "  - command: date\n    args: none\n"
)

// allowAndCopy records content as allowed for the runtime directory of
// cfg, with its daemon settings, and makes it the copy of the last allowed
// rules there, as `hostrunner allow` and up with process: per-request do.
func allowAndCopy(t *testing.T, cfg serveConfig, content string) {
	t.Helper()
	digest := rules.ContentDigest([]byte(content))
	allowtest.Allow(t, cfg.allows, servePlace(cfg), allow.NewTarget(cfg.RulesFile, digest, cfg.Settings.AllowedSettings()))
	if err := activation.WriteRulesCopy(activation.RulesCopyFile(servePlace(cfg).RuntimeDir), digest, []byte(content)); err != nil {
		t.Fatal(err)
	}
}

// A request process with reread whose rules file changed to content not
// allowed serves the copy of the last allowed rules instead, as a daemon
// keeps serving its allowed rules, and records the content not allowed as
// the pending request for hostrunner allow, logging it as a daemon's
// watcher does, with the rules file and the digest.
func TestServeRequestServesTheCopyOfTheAllowedRulesWhenTheRulesFileIsNotAllowed(t *testing.T) {
	cfg := printenvConfig(t)
	cfg.allows = allow.Store{Dir: t.TempDir()}
	allowAndCopy(t, cfg, printenvRules)
	if err := os.WriteFile(cfg.RulesFile, []byte(editedRules), 0o644); err != nil {
		t.Fatal(err)
	}

	var buf bytes.Buffer
	requireExit(t, loggedRequestOverPipe(t, cfg, activation.Record{}, slog.New(slog.NewTextHandler(&buf, nil)), protocol.FrameRequest, "printenv", "PATH"), 0)
	edited := rules.ContentDigest([]byte(editedRules))
	pending, err := cfg.allows.PendingAll(cfg.workspace)
	if err != nil {
		t.Fatal(err)
	}
	if len(pending) != 1 || pending[0].Digest != edited {
		t.Errorf("pending requests %+v, want one of the edited digest %s", pending, edited)
	}
	if want := "msg=\"" + notAllowedLogLine + "\" file=" + cfg.RulesFile + " digest=" + edited; !strings.Contains(buf.String(), want) {
		t.Errorf("the log lacks %q:\n%s", want, buf.String())
	}
}

// notAllowedLogLine is the start of the line a request process logs, as a
// daemon's watcher does, when the rules file holds content not allowed and
// the copy of the last allowed rules is served over it.
const notAllowedLogLine = "rules changed but not allowed: the old rules stay until `hostrunner allow`"

// requestFiles returns the files of the pending requests in store.
func requestFiles(t *testing.T, store allow.Store) []string {
	t.Helper()
	var files []string
	err := filepath.WalkDir(store.Dir, func(path string, d os.DirEntry, err error) error {
		if err == nil && strings.HasSuffix(path, ".request.json") {
			files = append(files, path)
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return files
}

// While the rules file stays not allowed and the copy of the last allowed
// rules is served, only the first request process reports it: it logs the
// refusal and records the pending request; the next ones find that request
// pending and log and record nothing.
func TestServeRequestReportsRulesNotAllowedOnceWhileTheCopyIsServed(t *testing.T) {
	cfg := printenvConfig(t)
	cfg.allows = allow.Store{Dir: t.TempDir()}
	allowAndCopy(t, cfg, printenvRules)
	if err := os.WriteFile(cfg.RulesFile, []byte(editedRules), 0o644); err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	log := slog.New(slog.NewTextHandler(&buf, nil))

	requireExit(t, loggedRequestOverPipe(t, cfg, activation.Record{}, log, protocol.FrameRequest, "printenv", "PATH"), 0)
	files := requestFiles(t, cfg.allows)
	if len(files) != 1 {
		t.Fatalf("pending request files %v, want one", files)
	}
	past := time.Now().Add(-time.Hour).Truncate(time.Second)
	if err := os.Chtimes(files[0], past, past); err != nil {
		t.Fatal(err)
	}
	requireExit(t, loggedRequestOverPipe(t, cfg, activation.Record{}, log, protocol.FrameRequest, "printenv", "PATH"), 0)

	if n := strings.Count(buf.String(), notAllowedLogLine); n != 1 {
		t.Errorf("the refusal was logged %d times, want once:\n%s", n, buf.String())
	}
	if info, err := os.Stat(files[0]); err != nil || !info.ModTime().Equal(past) {
		t.Errorf("the pending request was written again by the second request: %v, %v", info, err)
	}
}

// requireExit fails the test unless f is the Exit frame of code.
func requireExit(t *testing.T, f protocol.Frame, code int) {
	t.Helper()
	var exit protocol.Exit
	if f.Type != protocol.FrameExit || protocol.DecodeJSON(f, &exit) != nil || exit.Code != code {
		t.Errorf("got frame %d %s, want Exit %d", f.Type, f.Payload, code)
	}
}

// A copy of rules that are not allowed is not served either: the request
// is refused as when there is no copy, with 126, and the content of the
// rules file recorded as the pending request.
func TestServeRequestRefusesRulesNotAllowedWhenTheCopyIsNotAllowedEither(t *testing.T) {
	cfg := printenvConfig(t)
	cfg.allows = allow.Store{Dir: t.TempDir()}
	digest := rules.ContentDigest([]byte(printenvRules))
	if err := activation.WriteRulesCopy(activation.RulesCopyFile(servePlace(cfg).RuntimeDir), digest, []byte(printenvRules)); err != nil {
		t.Fatal(err)
	}
	f := requestOverPipe(t, cfg, protocol.FrameRequest, "printenv", "PATH")
	requireError(t, f, protocol.ExitRejected, notAllowedMessage(digest))
	if pending, err := cfg.allows.PendingAll(cfg.workspace); err != nil || len(pending) != 1 || pending[0].Digest != digest {
		t.Errorf("pending requests %+v, %v; want one of digest %s", pending, err, digest)
	}
}

// Content of the rules file that does not even load is refused as content
// not allowed, as a daemon's watcher refuses it: the copy of the allowed
// rules is served.
func TestServeRequestServesTheCopyOverARulesFileThatDoesNotLoad(t *testing.T) {
	cfg := printenvConfig(t)
	cfg.allows = allow.Store{Dir: t.TempDir()}
	allowAndCopy(t, cfg, printenvRules)
	if err := os.WriteFile(cfg.RulesFile, []byte("rules:\n  - command: printenv\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	requireExit(t, requestOverPipe(t, cfg, protocol.FrameRequest, "printenv", "PATH"), 0)
}

// Without reread a request process serves the rules up armed with, which
// its arm record holds, as a daemon that does not reread serves the rules
// it loaded, when they are allowed: whatever the rules file holds now.
func TestServeRequestWithoutRereadServesTheRulesUpArmedWith(t *testing.T) {
	cfg := printenvConfig(t)
	cfg.Reread = false
	cfg.allows = allow.Store{Dir: t.TempDir()}
	if err := os.WriteFile(cfg.RulesFile, []byte(editedRules), 0o644); err != nil {
		t.Fatal(err)
	}
	record := activation.Record{RulesDigest: rules.ContentDigest([]byte(printenvRules)), Rules: []byte(printenvRules)}
	allowtest.Allow(t, cfg.allows, servePlace(cfg), allow.NewTarget(cfg.RulesFile, record.RulesDigest, cfg.Settings.AllowedSettings()))
	requireExit(t, armedRequestOverPipe(t, cfg, record, protocol.FrameRequest, "printenv", "PATH"), 0)
	requireErrorContaining(t, armedRequestOverPipe(t, cfg, record, protocol.FrameRequest, "date"), protocol.ExitRejected, "date")
	if pending, err := cfg.allows.PendingAll(cfg.workspace); err != nil || len(pending) != 0 {
		t.Errorf("pending requests %+v, %v; want none", pending, err)
	}
}

// Without reread a request process checks the allow of the rules up armed
// with as well: rules of the arm record not allowed are not served, the
// request is refused with 126 and recorded as the pending request.
func TestServeRequestWithoutRereadRefusesArmRecordRulesNotAllowed(t *testing.T) {
	cfg := printenvConfig(t)
	cfg.Reread = false
	cfg.allows = allow.Store{Dir: t.TempDir()}
	digest := rules.ContentDigest([]byte(printenvRules))
	record := activation.Record{RulesDigest: digest, Rules: []byte(printenvRules)}
	f := armedRequestOverPipe(t, cfg, record, protocol.FrameRequest, "printenv", "PATH")
	requireError(t, f, protocol.ExitRejected, notAllowedMessage(digest))
	if pending, err := cfg.allows.PendingAll(cfg.workspace); err != nil || len(pending) != 1 || pending[0].Digest != digest {
		t.Errorf("pending requests %+v, %v; want one of digest %s", pending, err, digest)
	}
}

// Rules in the arm record that do not have the digest it gives are not
// served: the request is refused as a failure of hostrunner, 125.
func TestServeRequestWithoutRereadRefusesADamagedArmRecord(t *testing.T) {
	cfg := printenvConfig(t)
	cfg.Reread = false
	cfg.allows = allow.Store{Dir: t.TempDir()}
	record := activation.Record{RulesDigest: rules.ContentDigest([]byte(editedRules)), Rules: []byte(printenvRules)}
	allowtest.Allow(t, cfg.allows, servePlace(cfg), allow.NewTarget(cfg.RulesFile, record.RulesDigest, cfg.Settings.AllowedSettings()))
	f := armedRequestOverPipe(t, cfg, record, protocol.FrameRequest, "printenv", "PATH")
	requireError(t, f, protocol.ExitHostrunError, "the request process cannot load the rules up armed with (see the daemon log)")
}

// request takes the runtime directory it serves, which it needs.
func TestParseRequestNeedsTheRuntimeDirectory(t *testing.T) {
	if dir, err := parseRequest([]string{"--runtime-dir", "/run/user/1000/hostrunner/id"}, io.Discard); err != nil || dir != "/run/user/1000/hostrunner/id" {
		t.Errorf("got %q, %v; want the runtime directory", dir, err)
	}
	for _, args := range [][]string{nil, {"--runtime-dir", ""}, {"--runtime-dir", "/d", "extra"}} {
		if _, err := parseRequest(args, io.Discard); err == nil || !strings.Contains(err.Error(), "usage: hostrunner request --runtime-dir <dir>") {
			t.Errorf("args %q: got %v, want the usage", args, err)
		}
	}
}
