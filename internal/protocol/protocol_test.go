package protocol

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"reflect"
	"slices"
	"strings"
	"testing"
)

func TestFrameRoundTrip(t *testing.T) {
	frames := []Frame{
		{Type: FrameStdout, Payload: []byte("hello")},
		{Type: FrameStdinClose},
		{Type: FrameStderr, Payload: bytes.Repeat([]byte{0xff}, 70000)},
	}
	var buf bytes.Buffer
	for _, f := range frames {
		if err := WriteFrame(&buf, f); err != nil {
			t.Fatalf("WriteFrame(%v): %v", f.Type, err)
		}
	}
	for _, want := range frames {
		got, err := ReadFrame(&buf)
		if err != nil {
			t.Fatalf("ReadFrame: %v", err)
		}
		if got.Type != want.Type || !bytes.Equal(got.Payload, want.Payload) {
			t.Fatalf("got frame %v (%d bytes), want %v (%d bytes)", got.Type, len(got.Payload), want.Type, len(want.Payload))
		}
	}
	if _, err := ReadFrame(&buf); !errors.Is(err, io.EOF) {
		t.Fatalf("ReadFrame on empty stream: got %v, want io.EOF", err)
	}
}

func TestReadFrameRejectsTruncatedFrame(t *testing.T) {
	var buf bytes.Buffer
	if err := WriteFrame(&buf, Frame{Type: FrameStdout, Payload: []byte("hello")}); err != nil {
		t.Fatal(err)
	}
	truncated := bytes.NewReader(buf.Bytes()[:buf.Len()-2])
	if _, err := ReadFrame(truncated); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("got %v, want io.ErrUnexpectedEOF", err)
	}
}

func TestReadFrameRejectsOversizedPayload(t *testing.T) {
	header := make([]byte, 5)
	header[0] = byte(FrameStdout)
	binary.BigEndian.PutUint32(header[1:], MaxPayload+1)
	if _, err := ReadFrame(bytes.NewReader(header)); !errors.Is(err, ErrPayloadTooLarge) {
		t.Fatalf("got %v, want ErrPayloadTooLarge", err)
	}
}

func TestWriteFrameRejectsOversizedPayload(t *testing.T) {
	err := WriteFrame(io.Discard, Frame{Type: FrameStdout, Payload: make([]byte, MaxPayload+1)})
	if !errors.Is(err, ErrPayloadTooLarge) {
		t.Fatalf("got %v, want ErrPayloadTooLarge", err)
	}
}

func TestReadFrameRejectsUnknownType(t *testing.T) {
	header := []byte{0xee, 0, 0, 0, 0}
	if _, err := ReadFrame(bytes.NewReader(header)); !errors.Is(err, ErrUnknownFrameType) {
		t.Fatalf("got %v, want ErrUnknownFrameType", err)
	}
}

func TestJSONFrameRoundTrip(t *testing.T) {
	want := Request{Version: Version, Argv: []string{"git", "push"}, Cwd: "/workspaces/app"}
	var buf bytes.Buffer
	if err := WriteJSON(&buf, FrameRequest, want); err != nil {
		t.Fatal(err)
	}
	f, err := ReadFrame(&buf)
	if err != nil {
		t.Fatal(err)
	}
	if f.Type != FrameRequest {
		t.Fatalf("got type %v, want FrameRequest", f.Type)
	}
	var got Request
	if err := DecodeJSON(f, &got); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v, want %+v", got, want)
	}
}

func TestDecodeJSONRejectsMalformedPayload(t *testing.T) {
	var exit Exit
	if err := DecodeJSON(Frame{Type: FrameExit, Payload: []byte("{not json")}, &exit); err == nil {
		t.Fatal("expected an error for malformed JSON")
	}
}

func TestReadFrameAcceptsUpToTheLastFrameType(t *testing.T) {
	if _, err := ReadFrame(bytes.NewReader([]byte{byte(FrameHeldRevoked), 0, 0, 0, 0})); err != nil {
		t.Fatalf("FrameHeldRevoked: %v", err)
	}
	unknown := bytes.NewReader([]byte{byte(FrameHeldRevoked) + 1, 0, 0, 0, 0})
	if _, err := ReadFrame(unknown); !errors.Is(err, ErrUnknownFrameType) {
		t.Fatalf("the type after FrameHeldRevoked: got %v, want ErrUnknownFrameType", err)
	}
}

// Older daemons and sessions read the frame types by number, so new
// frames are only ever appended.
func TestFrameTypesKeepTheirWireValues(t *testing.T) {
	for typ, want := range map[FrameType]byte{
		FrameRequest: 1, FrameApproved: 15, FrameHello: 16, FrameTakenOver: 30,
		FrameRunning: 31, FrameRunningList: 32, FrameStop: 33, FrameStopping: 34,
		FrameRulesReread: 35, FrameRunStarted: 36, FrameRunOutput: 37, FrameRunEnded: 38,
		FrameMountCheckFailed: 39, FrameRulesNotAllowed: 40, FrameAddDaemon: 41, FrameDaemonAdded: 42,
		FrameEnding: 43, FrameDaemonWarning: 44, FrameRelay: 45, FrameHeld: 46,
		FrameUnanswered: 47, FrameEnqueued: 48, FrameGrant: 49,
		FrameMoved: 50, FrameMountCheckPassed: 51, FrameHeldRevoked: 52,
	} {
		if byte(typ) != want {
			t.Errorf("frame %v has value %d, want %d", typ, byte(typ), want)
		}
	}
}

// lastFrameType bounds the frame types ReadFrame accepts and is set by
// hand, so a frame declared after it would be refused without a word.
func TestLastFrameTypeIsTheLastFrameDeclared(t *testing.T) {
	file, err := parser.ParseFile(token.NewFileSet(), "protocol.go", nil, 0)
	if err != nil {
		t.Fatalf("parse protocol.go: %v", err)
	}
	var lastDeclared, lastNamed string
	for _, decl := range file.Decls {
		gen, ok := decl.(*ast.GenDecl)
		if !ok || gen.Tok != token.CONST {
			continue
		}
		if !startsFrameTypeGroup(gen) {
			continue
		}
		for _, spec := range gen.Specs {
			vs := spec.(*ast.ValueSpec)
			for i, name := range vs.Names {
				switch {
				case name.Name == "lastFrameType":
					if id, ok := vs.Values[i].(*ast.Ident); ok {
						lastNamed = id.Name
					}
				case strings.HasPrefix(name.Name, "Frame"):
					lastDeclared = name.Name
				}
			}
		}
	}
	if lastNamed == "" || lastDeclared == "" {
		t.Fatalf("found lastFrameType = %q and last frame %q in protocol.go", lastNamed, lastDeclared)
	}
	if lastNamed != lastDeclared {
		t.Errorf("lastFrameType is %s, but the last frame declared is %s: set lastFrameType to the new last frame", lastNamed, lastDeclared)
	}
}

// startsFrameTypeGroup reports whether the first constant of the group
// is declared with the type FrameType, as FrameRequest is.
func startsFrameTypeGroup(gen *ast.GenDecl) bool {
	vs, ok := gen.Specs[0].(*ast.ValueSpec)
	if !ok {
		return false
	}
	id, ok := vs.Type.(*ast.Ident)
	return ok && id.Name == "FrameType"
}

func TestDaemonInfoOfOlderDaemonDoesNotStop(t *testing.T) {
	payload := []byte(`{"version":1,"workspace":"/home/u/app","container_workspace":"/workspaces/app","rules_file":"/home/u/app/.devcontainer/hostrun.yaml"}`)
	var info DaemonInfo
	if err := DecodeJSON(Frame{Type: FrameDaemonInfo, Payload: payload}, &info); err != nil {
		t.Fatal(err)
	}
	if info.Stops || info.ContainerStopped {
		t.Fatalf("got Stops=%v ContainerStopped=%v, want both false", info.Stops, info.ContainerStopped)
	}
}

func TestDaemonInfoOfStoppingDaemon(t *testing.T) {
	payload := []byte(`{"version":1,"workspace":"/home/u/app","container_workspace":"/workspaces/app","rules_file":"/home/u/app/.devcontainer/hostrun.yaml","stops":true,"container_stopped":true}`)
	var info DaemonInfo
	if err := DecodeJSON(Frame{Type: FrameDaemonInfo, Payload: payload}, &info); err != nil {
		t.Fatal(err)
	}
	if !info.Stops || !info.ContainerStopped {
		t.Fatalf("got Stops=%v ContainerStopped=%v, want both true", info.Stops, info.ContainerStopped)
	}
}

// The JSON names of rereading are the contract between versions: a
// daemon's DaemonInfo, a session's Serve and the notice of a reread.
func TestRereadWireFormat(t *testing.T) {
	var info DaemonInfo
	if err := DecodeJSON(Frame{Type: FrameDaemonInfo, Payload: []byte(`{"version":1,"rereads":true,"no_reread":true}`)}, &info); err != nil {
		t.Fatal(err)
	}
	if !info.Rereads || !info.NoReread {
		t.Fatalf("got Rereads=%v NoReread=%v, want both true", info.Rereads, info.NoReread)
	}
	var sv Serve
	if err := DecodeJSON(Frame{Type: FrameServe, Payload: []byte(`{"take_over":true,"notices":true}`)}, &sv); err != nil {
		t.Fatal(err)
	}
	if want := (Serve{TakeOver: true, Notices: true}); sv != want {
		t.Fatalf("got %+v, want %+v", sv, want)
	}
	var n RulesReread
	if err := DecodeJSON(Frame{Type: FrameRulesReread, Payload: []byte(`{"digest":"d","error":"e"}`)}, &n); err != nil {
		t.Fatal(err)
	}
	if want := (RulesReread{Digest: "d", Error: "e"}); n != want {
		t.Fatalf("got %+v, want %+v", n, want)
	}
}

// The JSON names of the mount check are the contract between versions: a
// daemon's DaemonInfo, a session's Serve and the frame of a failed check.
func TestMountCheckWireFormat(t *testing.T) {
	var info DaemonInfo
	if err := DecodeJSON(Frame{Type: FrameDaemonInfo, Payload: []byte(`{"version":1,"mount_check_failed":"e"}`)}, &info); err != nil {
		t.Fatal(err)
	}
	if info.MountCheckFailed != "e" {
		t.Fatalf("got MountCheckFailed %q, want %q", info.MountCheckFailed, "e")
	}
	var sv Serve
	if err := DecodeJSON(Frame{Type: FrameServe, Payload: []byte(`{"mount_check":true}`)}, &sv); err != nil {
		t.Fatal(err)
	}
	if want := (Serve{MountCheck: true}); sv != want {
		t.Fatalf("got %+v, want %+v", sv, want)
	}
	var m MountCheckFailed
	if err := DecodeJSON(Frame{Type: FrameMountCheckFailed, Payload: []byte(`{"error":"e"}`)}, &m); err != nil {
		t.Fatal(err)
	}
	if want := (MountCheckFailed{Error: "e"}); m != want {
		t.Fatalf("got %+v, want %+v", m, want)
	}
}

// The rule of a failed mount requirement is written under "rule" in the
// frame of a failed check, and left out for a failure that refuses every
// command, so a session that predates the field reads either as before.
func TestMountCheckFailedRuleWireFormat(t *testing.T) {
	var m MountCheckFailed
	if err := DecodeJSON(Frame{Type: FrameMountCheckFailed, Payload: []byte(`{"error":"e","rule":"git"}`)}, &m); err != nil {
		t.Fatal(err)
	}
	if want := (MountCheckFailed{Error: "e", Rule: "git"}); m != want {
		t.Fatalf("got %+v, want %+v", m, want)
	}
	var buf bytes.Buffer
	if err := WriteJSON(&buf, FrameMountCheckFailed, MountCheckFailed{Error: "e"}); err != nil {
		t.Fatal(err)
	}
	f, err := ReadFrame(&buf)
	if err != nil {
		t.Fatal(err)
	}
	if want := `{"error":"e"}`; string(f.Payload) != want {
		t.Errorf("payload %s, want %s", f.Payload, want)
	}
}

// The JSON names of the mount checks a request process forwards on a
// relay are the contract between versions: the hub's Held that says it
// takes them, a hub that predates it saying nothing, and the frames of a
// failed and a passed check.
func TestMountCheckRelayWireFormat(t *testing.T) {
	var held Held
	heldFrame := Frame{Type: FrameHeld, Payload: []byte(`{"approvals":[],"served":true,"mount_checks":true}`)}
	if err := DecodeJSON(heldFrame, &held); err != nil {
		t.Fatal(err)
	}
	if !held.MountChecks {
		t.Fatalf("got %+v, want MountChecks", held)
	}
	var older Held
	if err := DecodeJSON(Frame{Type: FrameHeld, Payload: []byte(`{"approvals":[],"served":true}`)}, &older); err != nil {
		t.Fatal(err)
	}
	if older.MountChecks {
		t.Fatalf("an older hub's Held decodes as %+v, want no MountChecks", older)
	}
	var m MountCheckFailed
	failedFrame := Frame{Type: FrameMountCheckFailed, Payload: []byte(
		`{"error":"e","rule":"git","key":{"reason":"writable","container":"c","name":"n",` +
			`"container_path":"/p"},"attach":true}`)}
	if err := DecodeJSON(failedFrame, &m); err != nil {
		t.Fatal(err)
	}
	wantKey := MountFailureKey{Reason: "writable", Container: "c", Name: "n", ContainerPath: "/p"}
	if m.Key == nil || *m.Key != wantKey || m.Error != "e" || m.Rule != "git" || !m.Attach {
		t.Fatalf("got %+v (key %+v)", m, m.Key)
	}
	var p MountCheckPassed
	passedFrame := Frame{Type: FrameMountCheckPassed, Payload: []byte(`{"rule":"git","attach":true}`)}
	if err := DecodeJSON(passedFrame, &p); err != nil {
		t.Fatal(err)
	}
	if want := (MountCheckPassed{Rule: "git", Attach: true}); p != want {
		t.Fatalf("got %+v, want %+v", p, want)
	}
}

// The JSON names of a change not allowed are the contract between
// versions: a session's Serve and the frame that reports the change.
func TestRulesNotAllowedWireFormat(t *testing.T) {
	var sv Serve
	if err := DecodeJSON(Frame{Type: FrameServe, Payload: []byte(`{"rules_not_allowed":true}`)}, &sv); err != nil {
		t.Fatal(err)
	}
	if want := (Serve{RulesNotAllowed: true}); sv != want {
		t.Fatalf("got %+v, want %+v", sv, want)
	}
	var n RulesNotAllowed
	if err := DecodeJSON(Frame{Type: FrameRulesNotAllowed, Payload: []byte(`{"digest":"d","settings":true,"not_checked":true}`)}, &n); err != nil {
		t.Fatal(err)
	}
	if want := (RulesNotAllowed{Digest: "d", Settings: true, NotChecked: true}); n != want {
		t.Fatalf("got %+v, want %+v", n, want)
	}
}

// The JSON names of the daemon's warnings are the contract between
// versions: a daemon's DaemonInfo, a session's Serve and the frame of a
// warning.
func TestDaemonWarningWireFormat(t *testing.T) {
	var info DaemonInfo
	if err := DecodeJSON(Frame{Type: FrameDaemonInfo, Payload: []byte(`{"version":1,"warnings":["a","b"]}`)}, &info); err != nil {
		t.Fatal(err)
	}
	if want := []string{"a", "b"}; !slices.Equal(info.Warnings, want) {
		t.Fatalf("got Warnings %q, want %q", info.Warnings, want)
	}
	var sv Serve
	if err := DecodeJSON(Frame{Type: FrameServe, Payload: []byte(`{"warnings":true}`)}, &sv); err != nil {
		t.Fatal(err)
	}
	if want := (Serve{Warnings: true}); sv != want {
		t.Fatalf("got %+v, want %+v", sv, want)
	}
	var w DaemonWarning
	if err := DecodeJSON(Frame{Type: FrameDaemonWarning, Payload: []byte(`{"text":"t"}`)}, &w); err != nil {
		t.Fatal(err)
	}
	if want := (DaemonWarning{Text: "t"}); w != want {
		t.Fatalf("got %+v, want %+v", w, want)
	}
}

// The JSON names of a hub's move are the contract between versions: the
// last request number FrameMoved carries to the session that took over,
// and the number a request sent to the next hub keeps, left out of every
// other request, so a session that predates the field reads it as before.
func TestHubMoveWireFormat(t *testing.T) {
	var m Moved
	if err := DecodeJSON(Frame{Type: FrameMoved, Payload: []byte(`{"last_request":4}`)}, &m); err != nil {
		t.Fatal(err)
	}
	if want := (Moved{LastRequest: 4}); m != want {
		t.Fatalf("got %+v, want %+v", m, want)
	}
	var r ApprovalRequest
	if err := DecodeJSON(Frame{Type: FrameApprovalRequest, Payload: []byte(`{"id":1,"hub_id":7}`)}, &r); err != nil {
		t.Fatal(err)
	}
	if r.ID != 1 || r.HubID != 7 {
		t.Fatalf("got %+v, want ID 1 and HubID 7", r)
	}
	encoded, err := json.Marshal(ApprovalRequest{ID: 1})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(encoded), "hub_id") {
		t.Fatalf("a request with no hub id encodes as %s, want no hub_id", encoded)
	}
}

// The text of a change not allowed says what changed, why the daemon
// keeps the old rules or settings and what a human on the host does.
func TestRulesNotAllowedText(t *testing.T) {
	for _, tt := range []struct {
		name string
		n    RulesNotAllowed
		want string
	}{
		{"the rules file, not allowed", RulesNotAllowed{Digest: "d"},
			"the rules file changed (digest d), but the change is not allowed, so the daemon keeps the old rules; a human on the host runs hostrunner allow to allow it"},
		{"the rules file, not checked", RulesNotAllowed{Digest: "d", NotChecked: true},
			"the rules file changed (digest d), but its allow cannot be checked, so the daemon keeps the old rules; a human on the host looks at the daemon log"},
		{"the settings, not allowed", RulesNotAllowed{Digest: "d", Settings: true},
			"the rules or the daemon settings changed (digest d), but the change is not allowed, so the daemon keeps the old ones; a human on the host runs hostrunner allow to allow it"},
		{"the settings, not checked", RulesNotAllowed{Digest: "d", Settings: true, NotChecked: true},
			"the rules or the daemon settings changed (digest d), but its allow cannot be checked, so the daemon keeps the old ones; a human on the host looks at the daemon log"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if got := tt.n.Text(); got != tt.want {
				t.Errorf("got %q, want %q", got, tt.want)
			}
		})
	}
}

// The description of an allowed dry run names the mounts the rule requires,
// in the order given, after the other parts.
func TestAllowedTextNamesTheRequiredMounts(t *testing.T) {
	a := Allowed{Rule: "git", Mounts: []MountRequirement{{Path: ".git", Mode: "mounted"}, {Path: ".git/config", Mode: "read-only"}}}
	want := `allowed by rule "git", requires mounts: .git mounted, .git/config read-only`
	if got := a.String(); got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}

// A requirement of another rule than the one that allows the command, one
// that names its rule, is told with it.
func TestAllowedTextNamesTheRuleOfAMountOfAnotherRule(t *testing.T) {
	a := Allowed{Rule: "git commit", Mounts: []MountRequirement{{Path: ".git", Mode: "mounted", Rule: "git"}, {Path: ".git/config", Mode: "read-only"}}}
	want := `allowed by rule "git commit", requires mounts: .git mounted (rule "git"), .git/config read-only`
	if got := a.String(); got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}

// The mounts come after the directory and the secrets, and a rule without
// mounts adds nothing to the description.
func TestAllowedTextOrdersTheMountsAfterTheOtherParts(t *testing.T) {
	for _, tt := range []struct {
		name string
		a    Allowed
		want string
	}{
		{"no mounts", Allowed{Rule: "git", Dir: "/w", Secrets: []string{"a"}},
			`allowed by rule "git", runs in /w, injects secrets: a`},
		{"all parts", Allowed{Rule: "git", Dir: "/w", Secrets: []string{"a", "b"}, Mounts: []MountRequirement{{Path: ".git", Mode: "mounted"}}},
			`allowed by rule "git", runs in /w, injects secrets: a, b, requires mounts: .git mounted`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if got := tt.a.String(); got != tt.want {
				t.Errorf("got %q, want %q", got, tt.want)
			}
		})
	}
}

// The mounts of an Allowed are written under "mounts" with a path and a
// mode each, and left out when there are none.
func TestAllowedMountsWireFormat(t *testing.T) {
	var buf bytes.Buffer
	if err := WriteJSON(&buf, FrameAllowed, Allowed{Rule: "git", Mounts: []MountRequirement{{Path: ".git", Mode: "read-only"}}}); err != nil {
		t.Fatal(err)
	}
	f, err := ReadFrame(&buf)
	if err != nil {
		t.Fatal(err)
	}
	if want := `{"rule":"git","mounts":[{"path":".git","mode":"read-only"}]}`; string(f.Payload) != want {
		t.Errorf("payload %s, want %s", f.Payload, want)
	}
	buf.Reset()
	if err := WriteJSON(&buf, FrameAllowed, Allowed{Rule: "git"}); err != nil {
		t.Fatal(err)
	}
	if f, err = ReadFrame(&buf); err != nil {
		t.Fatal(err)
	}
	if want := `{"rule":"git"}`; string(f.Payload) != want {
		t.Errorf("payload %s, want %s", f.Payload, want)
	}
}

// A requirement of another rule is written with that rule under "rule".
func TestAllowedMountRuleWireFormat(t *testing.T) {
	var buf bytes.Buffer
	if err := WriteJSON(&buf, FrameAllowed, Allowed{Rule: "git commit", Mounts: []MountRequirement{{Path: ".git", Mode: "mounted", Rule: "git"}}}); err != nil {
		t.Fatal(err)
	}
	f, err := ReadFrame(&buf)
	if err != nil {
		t.Fatal(err)
	}
	if want := `{"rule":"git commit","mounts":[{"path":".git","mode":"mounted","rule":"git"}]}`; string(f.Payload) != want {
		t.Errorf("payload %s, want %s", f.Payload, want)
	}
}

// The JSON names are the contract between versions, so the payload is
// written out rather than produced by the same struct.
func TestRunningListWireFormat(t *testing.T) {
	payload := []byte(`{"commands":[{"argv":["git","push"],"cwd":"/workspaces/app"}],"standing":2,"session":1}`)
	want := RunningList{
		Commands: []RunningCommand{{Argv: []string{"git", "push"}, Cwd: "/workspaces/app"}},
		Standing: 2,
		Session:  1,
	}
	var got RunningList
	if err := DecodeJSON(Frame{Type: FrameRunningList, Payload: payload}, &got); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v, want %+v", got, want)
	}
}

func TestStopWireFormat(t *testing.T) {
	var got Stop
	if err := DecodeJSON(Frame{Type: FrameStop, Payload: []byte(`{"drain":true}`)}, &got); err != nil {
		t.Fatal(err)
	}
	if !got.Drain {
		t.Fatal("got Drain=false, want true")
	}
}

// The JSON name hub is the contract between versions: an arm answered by
// the hub of an approval session says so, and a daemon's answer leaves the
// field out, so that an `up` that predates it reads the answer as before.
func TestArmedHubWireFormat(t *testing.T) {
	var got Armed
	armed := Frame{Type: FrameArmed, Payload: []byte(`{"version":1,"restart":false,"hub":true}`)}
	if err := DecodeJSON(armed, &got); err != nil {
		t.Fatal(err)
	}
	if want := (Armed{Version: 1, Hub: true}); got != want {
		t.Fatalf("got %+v, want %+v", got, want)
	}
	encoded, err := json.Marshal(Armed{Version: 1})
	if err != nil {
		t.Fatal(err)
	}
	if want := `{"version":1,"restart":false}`; string(encoded) != want {
		t.Fatalf("a daemon's answer encodes as %s, want %s", encoded, want)
	}
}

// The JSON name hub is the contract between versions: the hello of the hub
// of an approval session says so, and a daemon's leaves the field out, so
// that a daemon's DaemonInfo is unchanged on the wire.
func TestDaemonInfoHubWireFormat(t *testing.T) {
	var got DaemonInfo
	infoFrame := Frame{Type: FrameDaemonInfo, Payload: []byte(
		`{"version":1,"workspace":"/w","container_workspace":"/c","rules_file":"/w/r","hub":true}`)}
	if err := DecodeJSON(infoFrame, &got); err != nil {
		t.Fatal(err)
	}
	want := DaemonInfo{Version: 1, Workspace: "/w", ContainerWorkspace: "/c", RulesFile: "/w/r", Hub: true}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v, want %+v", got, want)
	}
	encoded, err := json.Marshal(DaemonInfo{Version: 1, Workspace: "/w", ContainerWorkspace: "/c", RulesFile: "/w/r"})
	if err != nil {
		t.Fatal(err)
	}
	if want := `{"version":1,"workspace":"/w","container_workspace":"/c","rules_file":"/w/r"}`; string(encoded) != want {
		t.Fatalf("a daemon's hello encodes as %s, want %s", encoded, want)
	}
}

// The JSON names warning and not_allowed are the contract between versions.
func TestNotAllowedWarningWireFormat(t *testing.T) {
	var (
		credit  Credit
		waiting Waiting
		allowed Allowed
		errAns  Error
	)
	for _, c := range []struct {
		name string
		typ  FrameType
		into any
		warn *string
	}{
		{"Credit", FrameStdinCredit, &credit, &credit.Warning},
		{"Waiting", FrameWaiting, &waiting, &waiting.Warning},
		{"Allowed", FrameAllowed, &allowed, &allowed.Warning},
		{"Error", FrameError, &errAns, &errAns.Warning},
	} {
		if err := DecodeJSON(Frame{Type: c.typ, Payload: []byte(`{"warning":"w"}`)}, c.into); err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		if *c.warn != "w" {
			t.Errorf("%s: got Warning %q, want %q", c.name, *c.warn, "w")
		}
	}

	var arm Arm
	payload := []byte(`{"not_allowed":{"digest":"d","settings":{"grace":"15s"}}}`)
	if err := DecodeJSON(Frame{Type: FrameArm, Payload: payload}, &arm); err != nil {
		t.Fatal(err)
	}
	want := &ArmNotAllowed{Digest: "d", Settings: map[string]string{"grace": "15s"}}
	if !reflect.DeepEqual(arm.NotAllowed, want) {
		t.Fatalf("got %+v, want %+v", arm.NotAllowed, want)
	}
}

// An arm carrying settings still decodes into the Arm an older daemon
// declares, its other fields unchanged: DecodeJSON, json.Unmarshal,
// ignores the field the older Arm lacks. olderArm copies the fields of
// the Arm before Settings by hand.
func TestOlderDaemonIgnoresArmSettings(t *testing.T) {
	type olderArm struct {
		Version      int    `json:"version"`
		ConfigDigest string `json:"config_digest"`
		NoReread     bool   `json:"no_reread,omitempty"`
	}
	var buf bytes.Buffer
	if err := WriteJSON(&buf, FrameArm, Arm{Version: Version, ConfigDigest: "digest", NoReread: true, Settings: map[string]string{"grace": "15s"}}); err != nil {
		t.Fatal(err)
	}
	f, err := ReadFrame(&buf)
	if err != nil {
		t.Fatal(err)
	}
	var got olderArm
	if err := DecodeJSON(f, &got); err != nil || got != (olderArm{Version: Version, ConfigDigest: "digest", NoReread: true}) {
		t.Fatalf("got %+v, %v", got, err)
	}
}

// A DaemonInfo carrying a build version still decodes into the DaemonInfo
// an older session declares, its other fields unchanged, and the approval
// protocol version stays 1: the build version needs no new protocol.
// olderDaemonInfo copies the fields of the DaemonInfo before BuildVersion
// by hand.
func TestOlderSessionIgnoresTheBuildVersion(t *testing.T) {
	if ApprovalVersion != 1 {
		t.Fatalf("ApprovalVersion = %d, want 1", ApprovalVersion)
	}
	type olderDaemonInfo struct {
		Version            int    `json:"version"`
		Workspace          string `json:"workspace"`
		ContainerWorkspace string `json:"container_workspace"`
		RulesFile          string `json:"rules_file"`
		RulesDigest        string `json:"rules_digest,omitempty"`
		Served             bool   `json:"served,omitempty"`
		Stops              bool   `json:"stops,omitempty"`
		ContainerStopped   bool   `json:"container_stopped,omitempty"`
		Rereads            bool   `json:"rereads,omitempty"`
		NoReread           bool   `json:"no_reread,omitempty"`
	}
	var buf bytes.Buffer
	sent := DaemonInfo{Version: ApprovalVersion, Workspace: "/home/u/app", ContainerWorkspace: "/workspaces/app", RulesFile: "/home/u/app/rules.yaml", RulesDigest: "digest", Served: true, Stops: true, Rereads: true, BuildVersion: "v1.2.0"}
	if err := WriteJSON(&buf, FrameDaemonInfo, sent); err != nil {
		t.Fatal(err)
	}
	f, err := ReadFrame(&buf)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(f.Payload, []byte(`"build_version":"v1.2.0"`)) {
		t.Fatalf("payload %s lacks the build version", f.Payload)
	}
	var got olderDaemonInfo
	want := olderDaemonInfo{Version: 1, Workspace: "/home/u/app", ContainerWorkspace: "/workspaces/app", RulesFile: "/home/u/app/rules.yaml", RulesDigest: "digest", Served: true, Stops: true, Rereads: true}
	if err := DecodeJSON(f, &got); err != nil || got != want {
		t.Fatalf("got %+v, %v; want %+v", got, err, want)
	}
}
