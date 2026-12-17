// Package activation holds what `hostrunner up` leaves behind for a
// runtime directory with `process: per-request` (see ADR 0014), and what
// the request processes its activation socket starts read: the names and
// text of the user systemd units, the environment file, the arm record and
// the copy of the allowed rules. It also finds them again for
// `hostrunner stop` (see Find, Lookup, InstancePattern), which removes the
// units (see RemoveUnits) and the files beside the runtime directory (see
// RemoveFiles).
package activation

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/kravlab/hostrunner/internal/hostterm"
)

// unitPrefix starts the name of every unit of a runtime directory.
const unitPrefix = "hostrunner-"

// unitDigestLen is the number of hex digits of a unit digest (see
// unitDigest).
const unitDigestLen = 16

// serviceSuffix ends the name of the template service unit of a runtime
// directory (see ServiceUnit).
const serviceSuffix = "@.service"

// unitDigest returns the digest that names the units of the runtime
// directory dir: the first 16 hex digits of the SHA-256 of its clean path,
// so every spelling of one directory names the same units.
func unitDigest(dir string) string {
	sum := sha256.Sum256([]byte(filepath.Clean(dir)))
	return hex.EncodeToString(sum[:])[:unitDigestLen]
}

// isServiceUnit reports whether name is the file name of a template
// service unit of some runtime directory (see ServiceUnit): the prefix,
// a unit digest and the service suffix.
func isServiceUnit(name string) bool {
	rest, ok := strings.CutPrefix(name, unitPrefix)
	if !ok {
		return false
	}
	digest, ok := strings.CutSuffix(rest, serviceSuffix)
	if !ok || len(digest) != unitDigestLen {
		return false
	}
	_, err := hex.DecodeString(digest)
	return err == nil
}

// SocketUnit is the name of the .socket unit file of the activation
// socket of the runtime directory dir.
func SocketUnit(dir string) string { return unitPrefix + unitDigest(dir) + ".socket" }

// ServiceUnit is the name of the template service whose instances the
// activation socket of dir starts, one per connection (Accept=yes).
func ServiceUnit(dir string) string { return unitPrefix + unitDigest(dir) + serviceSuffix }

// InstancePattern is the glob of the names of the instances of the template
// service of the runtime directory dir, one per connection, for
// `systemctl --user list-units`.
func InstancePattern(dir string) string { return unitPrefix + unitDigest(dir) + "@*.service" }

// RenderSocket is the text of the .socket unit file of the runtime directory
// dir, listening on socket, the path the container's hostrun connects to:
// it accepts each connection itself and starts an instance of the template
// service (see RenderService) for it (Accept=yes), the socket owner-only,
// removed when the unit stops.
func RenderSocket(dir, socket string) (string, error) {
	description, err := unitValue("hostrunner activation socket of the runtime directory " + dir)
	if err != nil {
		return "", fmt.Errorf("runtime directory %s: %w", hostterm.Display(dir), err)
	}
	listen, err := unitValue(socket)
	if err != nil {
		return "", fmt.Errorf("socket %s: %w", hostterm.Display(socket), err)
	}
	return "[Unit]\n" +
		"Description=" + description + "\n" +
		"\n" +
		"[Socket]\n" +
		"ListenStream=" + listen + "\n" +
		"Accept=yes\n" +
		"SocketMode=0600\n" +
		"RemoveOnStop=yes\n", nil
}

// RenderService is the text of the template service of the runtime
// directory dir, an instance of which serves one connection: it runs the
// hostrunner at exe as `request --runtime-dir dir`, which gets the
// connection as fd 3 (LISTEN_FDS=1) by socket activation. Its stdin is
// null and its output goes to the journal, so none of the three is the
// connection.
func RenderService(exe, dir string) (string, error) {
	description, err := unitValue("hostrunner request process of the runtime directory " + dir)
	if err != nil {
		return "", fmt.Errorf("runtime directory %s: %w", hostterm.Display(dir), err)
	}
	program, err := execProgram(exe)
	if err != nil {
		return "", fmt.Errorf("executable %s: %w", hostterm.Display(exe), err)
	}
	return "[Unit]\n" +
		"Description=" + description + "\n" +
		"\n" +
		"[Service]\n" +
		"ExecStart=" + program + " request --runtime-dir " + execArg(dir) + "\n" +
		"StandardInput=null\n" +
		"StandardOutput=journal\n" +
		"StandardError=journal\n", nil
}

// execProgram is exe written as the program of an ExecStart= command line
// (systemd.service(5)): in double quotes, so a space stays in it, every %
// doubled. systemd neither expands variables in the program nor runs one
// whose path holds a quote or a backslash, so those are refused, as is what
// no unit file can carry (see checkCarried).
func execProgram(exe string) (string, error) {
	if err := checkCarried(exe); err != nil {
		return "", err
	}
	if strings.ContainsAny(exe, `"'\`) {
		return "", errors.New("systemd does not run a program whose path holds a quote or a backslash")
	}
	return `"` + strings.ReplaceAll(exe, "%", "%%") + `"`, nil
}

// execArgEscaper writes an argument of an ExecStart= command line within
// double quotes: a backslash and a double quote escaped C-style, a % and a $
// doubled, so systemd expands neither a specifier nor a variable.
var execArgEscaper = strings.NewReplacer(`\`, `\\`, `"`, `\"`, "%", "%%", "$", "$$")

// execArg is s written as one argument of an ExecStart= command line, in
// double quotes (see execArgEscaper); s holds nothing checkCarried refuses.
func execArg(s string) string { return `"` + execArgEscaper.Replace(s) + `"` }

// unitValue is s written as the whole value of a unit file setting that
// systemd takes literally but for specifiers: every % doubled. It refuses
// what such a value cannot carry: invalid UTF-8, a control character (a
// newline would end the line) and a trailing backslash (which would join
// the next line to it).
func unitValue(s string) (string, error) {
	if err := checkCarried(s); err != nil {
		return "", err
	}
	if strings.HasSuffix(s, `\`) {
		return "", errors.New("a unit file setting cannot end with a backslash")
	}
	return strings.ReplaceAll(s, "%", "%%"), nil
}

// checkCarried refuses s, a value for a unit file, when it is not valid
// UTF-8 or holds a control character.
func checkCarried(s string) error {
	if !utf8.ValidString(s) {
		return errors.New("a unit file cannot carry invalid UTF-8")
	}
	if i := strings.IndexFunc(s, unicode.IsControl); i >= 0 {
		return fmt.Errorf("a unit file cannot carry the control character %q", s[i])
	}
	return nil
}

// UnitDir is the directory of the units of the user service manager that
// end with the login session, $XDG_RUNTIME_DIR/systemd/user, xdgRuntimeDir
// the value of XDG_RUNTIME_DIR; unset (empty), it is an error.
func UnitDir(xdgRuntimeDir string) (string, error) {
	if xdgRuntimeDir == "" {
		return "", errors.New("XDG_RUNTIME_DIR is not set, " +
			"so there is no unit directory of the user service manager ($XDG_RUNTIME_DIR/systemd/user)")
	}
	return filepath.Join(xdgRuntimeDir, "systemd", "user"), nil
}

// UserUnitDir is the unit directory of the user service manager of the
// environment getenv reads (see UnitDir, for the value of XDG_RUNTIME_DIR),
// and true; with XDG_RUNTIME_DIR unset (empty) there is none, so `up` installs
// no unit there and none is looked for: it returns false.
func UserUnitDir(getenv func(string) string) (string, bool) {
	unitDir, err := UnitDir(getenv("XDG_RUNTIME_DIR"))
	return unitDir, err == nil
}

// InstallUnits writes the .socket unit file of the runtime directory dir,
// listening on socket, and its template service, running the hostrunner at
// exe (see RenderSocket, RenderService), into unitDir, which it creates
// owner-only when missing. Each file is replaced atomically, owner-only
// (see writeFile).
func InstallUnits(unitDir, dir, socket, exe string) error {
	socketUnit, err := RenderSocket(dir, socket)
	if err != nil {
		return err
	}
	service, err := RenderService(exe, dir)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(unitDir, 0o700); err != nil {
		return fmt.Errorf("create the unit directory: %w", err)
	}
	if err := writeFile(filepath.Join(unitDir, SocketUnit(dir)), []byte(socketUnit)); err != nil {
		return err
	}
	return writeFile(filepath.Join(unitDir, ServiceUnit(dir)), []byte(service))
}

// InstalledPrograms returns the program each template service unit of
// hostrunner in unitDir runs (see ServiceUnit, RenderService), one per unit
// file, in the order of their names: the executable of the `up` that
// installed it, which the units keep running until the next `up`. A missing
// unitDir has none, with no error; files that are not such units are
// ignored. A unit that is a symbolic link (not followed), not a regular
// file, or whose ExecStart= line cannot be read back is an error naming its
// path, and nothing is returned.
func InstalledPrograms(unitDir string) ([]string, error) {
	entries, err := os.ReadDir(unitDir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read the unit directory: %w", err)
	}
	var programs []string
	for _, e := range entries {
		if !isServiceUnit(e.Name()) {
			continue
		}
		path := filepath.Join(unitDir, e.Name())
		data, err := readFile(path)
		if err != nil {
			return nil, err
		}
		program, err := parseProgram(string(data))
		if err != nil {
			return nil, fmt.Errorf("%s: %w", hostterm.Display(path), err)
		}
		programs = append(programs, program)
	}
	return programs, nil
}

// parseProgram returns the program of the first ExecStart= line of the unit
// file text, undoing what execProgram wrote: the double quotes around it and
// each doubled %. execProgram refuses a quote in the program, so the first
// closing quote ends it.
func parseProgram(text string) (string, error) {
	for _, line := range strings.Split(text, "\n") {
		command, ok := strings.CutPrefix(line, "ExecStart=")
		if !ok {
			continue
		}
		quoted, ok := strings.CutPrefix(command, `"`)
		if !ok {
			return "", errors.New("ExecStart= does not start with a quoted program")
		}
		program, rest, ok := strings.Cut(quoted, `"`)
		if !ok || program == "" || (rest != "" && !strings.HasPrefix(rest, " ")) {
			return "", errors.New("ExecStart= does not start with a quoted program")
		}
		return strings.ReplaceAll(program, "%%", "%"), nil
	}
	return "", errors.New("no ExecStart=")
}

// RemoveUnits removes the .socket unit file of the runtime directory dir
// and its template service from unitDir; a missing file is no error.
func RemoveUnits(unitDir, dir string) error {
	return removeFiles(filepath.Join(unitDir, SocketUnit(dir)), filepath.Join(unitDir, ServiceUnit(dir)))
}
