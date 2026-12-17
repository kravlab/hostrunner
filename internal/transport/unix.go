package transport

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"sync"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

// ErrAlreadyListening means another process is serving the socket path.
var ErrAlreadyListening = errors.New("another daemon is already listening on the socket")

// probeTimeout bounds the liveness check of an existing socket file.
const probeTimeout = time.Second

// Unix is a Transport over a Unix domain socket at Path. Access control is
// the filesystem: the socket is created owner-only (mode 0600) and reaches
// the container only through an explicit bind mount of its directory.
type Unix struct {
	Path string
}

var _ Transport = Unix{}

// Listen binds the socket, first removing a stale socket left by a daemon
// that did not shut down cleanly. It returns ErrAlreadyListening if a live
// daemon still answers on Path; any other kind of file at Path is left
// untouched and reported as an error.
//
// The socket is never reachable with permissions looser than the owner's,
// not even briefly: it is bound in a new directory only the owner can
// enter, beside Path, made owner-only there and then linked to Path,
// already listening. The link never replaces what is at Path: of two
// Listens at once, the second gets ErrAlreadyListening. The process's
// umask, which is process-wide, is left alone, so Listen may run while
// other goroutines create files. Closing the listener removes the socket.
func (u Unix) Listen() (net.Listener, error) {
	if err := removeStaleSocket(u.Path); err != nil {
		return nil, err
	}
	dir, err := os.MkdirTemp(filepath.Dir(u.Path), ".hr")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(dir)
	tmp := filepath.Join(dir, "s")
	l, err := net.ListenUnix("unix", &net.UnixAddr{Name: tmp, Net: "unix"})
	if err != nil {
		return nil, err
	}
	// The socket leaves tmp, which goes with dir: Close removes it at Path.
	l.SetUnlinkOnClose(false)
	if err = os.Chmod(tmp, 0o600); err == nil {
		err = os.Link(tmp, u.Path)
	}
	if errors.Is(err, fs.ErrExist) {
		if info, lerr := os.Lstat(u.Path); lerr == nil && info.Mode().Type() == fs.ModeSocket {
			err = fmt.Errorf("%w: %s", ErrAlreadyListening, u.Path)
		}
	}
	if err != nil {
		l.Close()
		return nil, err
	}
	return &unixListener{UnixListener: l, path: u.Path}, nil
}

// ListenOn returns inherited, a socket handed over still listening at Path
// (ReceiveListener), when it is not nil, and otherwise listens anew
// (Listen).
func (u Unix) ListenOn(inherited net.Listener) (net.Listener, error) {
	if inherited != nil {
		return inherited, nil
	}
	return u.Listen()
}

// unixListener is a listener on the Unix socket at path, which Close
// removes, once.
type unixListener struct {
	*net.UnixListener
	path   string
	remove sync.Once
}

// Close removes the socket and stops listening, in that order, as
// net.UnixListener does: once Accept returns, the socket is gone.
func (l *unixListener) Close() error {
	var err error
	l.remove.Do(func() {
		if rerr := os.Remove(l.path); !errors.Is(rerr, fs.ErrNotExist) {
			err = rerr
		}
	})
	if cerr := l.UnixListener.Close(); err == nil {
		err = cerr
	}
	return err
}

// Addr returns the socket's address, at its path.
func (l *unixListener) Addr() net.Addr { return &net.UnixAddr{Name: l.path, Net: "unix"} }

// Detached is the socket of a listener of Unix.Listen that stopped
// accepting (Detach) but still listens at its path, so that connections
// dialled meanwhile wait in its backlog for whoever accepts next. Send
// hands it over to another process (ReceiveListener); Close closes this
// process's copy and, unless Send handed it over, removes the socket file,
// as the listener's Close would, so that nothing stale is left. It is not
// safe for concurrent use.
type Detached struct {
	file *os.File
	path string
	sent bool
}

// Detach stops l, a listener of Unix.Listen, accepting, as its Close does,
// but leaves its socket listening at its path, and returns it: from then
// on the Detached removes the socket file, l's Close no longer does. A
// listener of no Unix.Listen, or one closed already, is an error, and l is
// left as it was.
func Detach(l net.Listener) (*Detached, error) {
	ul, ok := l.(*unixListener)
	if !ok {
		return nil, fmt.Errorf("detach a %T, not a listener of Unix.Listen", l)
	}
	f, err := ul.UnixListener.File()
	if err != nil {
		return nil, fmt.Errorf("detach the listener: %w", err)
	}
	removes := false
	ul.remove.Do(func() { removes = true })
	if !removes {
		// Close got there first and removed the socket.
		f.Close()
		return nil, fmt.Errorf("detach the listener: %w", net.ErrClosed)
	}
	// Its copy, f, keeps the socket listening.
	_ = ul.UnixListener.Close()
	return &Detached{file: f, path: ul.path}, nil
}

// Send hands the socket over through conn, a Unix connection: a message
// of one byte carrying its descriptor (SCM_RIGHTS), which ReceiveListener
// reads on the other end. Once it is sent, the socket file is the
// receiver's to remove, and Close leaves it in place.
func (d *Detached) Send(conn net.Conn) error {
	uc, ok := conn.(*net.UnixConn)
	if !ok {
		return fmt.Errorf("hand the listening socket over a %T", conn)
	}
	raw, err := d.file.SyscallConn()
	if err != nil {
		return fmt.Errorf("hand the listening socket over: %w", err)
	}
	var n, oobn int
	var sendErr error
	if err := raw.Control(func(fd uintptr) {
		n, oobn, sendErr = uc.WriteMsgUnix([]byte{0}, unix.UnixRights(int(fd)), nil)
	}); err != nil {
		return fmt.Errorf("hand the listening socket over: %w", err)
	}
	if sendErr == nil && (n != 1 || oobn == 0) {
		sendErr = io.ErrShortWrite
	}
	if sendErr != nil {
		return fmt.Errorf("hand the listening socket over: %w", sendErr)
	}
	d.sent = true
	return nil
}

// Close closes this process's copy of the socket. Unless Send handed it
// over, it removes the socket file first, as a listener's Close does, and
// the socket stops listening.
func (d *Detached) Close() error {
	var err error
	if !d.sent {
		if rerr := os.Remove(d.path); !errors.Is(rerr, fs.ErrNotExist) {
			err = rerr
		}
	}
	if cerr := d.file.Close(); err == nil {
		err = cerr
	}
	return err
}

// ReceiveListener reads from conn, a Unix connection, the listening
// socket that Detached.Send handed over through its other end, and
// returns a listener on it at path, where it listens: it accepts the
// connections that waited meanwhile, and its Close removes the socket
// file, as one of Unix.Listen does. A message that carries anything but
// one listening Unix socket is an error; whatever it carried is closed.
func ReceiveListener(conn net.Conn, path string) (net.Listener, error) {
	uc, ok := conn.(*net.UnixConn)
	if !ok {
		return nil, fmt.Errorf("receive a listening socket over a %T", conn)
	}
	buf := make([]byte, 1)
	oob := make([]byte, unix.CmsgSpace(4))
	n, oobn, _, _, err := uc.ReadMsgUnix(buf, oob)
	if err != nil {
		return nil, fmt.Errorf("receive the listening socket: %w", err)
	}
	fds, err := receivedFDs(oob[:oobn])
	if err == nil && (n != 1 || len(fds) != 1) {
		err = fmt.Errorf("got %d bytes and %d descriptors, want 1 and 1", n, len(fds))
	}
	if err != nil {
		for _, fd := range fds {
			unix.Close(fd)
		}
		return nil, fmt.Errorf("receive the listening socket: %w", err)
	}
	f := os.NewFile(uintptr(fds[0]), path)
	defer f.Close()
	l, err := net.FileListener(f)
	if err != nil {
		return nil, fmt.Errorf("receive the listening socket: %w", err)
	}
	ul, ok := l.(*net.UnixListener)
	if !ok {
		l.Close()
		return nil, fmt.Errorf("receive the listening socket: got a %T", l)
	}
	ul.SetUnlinkOnClose(false)
	return &unixListener{UnixListener: ul, path: path}, nil
}

// receivedFDs returns the descriptors that the control messages oob
// carry (SCM_RIGHTS).
func receivedFDs(oob []byte) ([]int, error) {
	msgs, err := unix.ParseSocketControlMessage(oob)
	if err != nil {
		return nil, err
	}
	var fds []int
	for _, m := range msgs {
		got, err := unix.ParseUnixRights(&m)
		if err != nil {
			continue
		}
		fds = append(fds, got...)
	}
	return fds, nil
}

// Dial connects to the socket.
func (u Unix) Dial(ctx context.Context) (net.Conn, error) {
	var d net.Dialer
	return d.DialContext(ctx, "unix", u.Path)
}

// NothingListens reports whether err, from Dial, says that nothing
// listens on the socket: it does not exist, or nobody accepts on it.
func NothingListens(err error) bool {
	return errors.Is(err, syscall.ENOENT) || errors.Is(err, syscall.ECONNREFUSED)
}

// removeStaleSocket deletes the socket file at path if no daemon answers on
// it. A missing path is fine; a live socket or a non-socket file is an error.
func removeStaleSocket(path string) error {
	info, err := os.Lstat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if info.Mode().Type() != fs.ModeSocket {
		return fmt.Errorf("%s exists and is not a socket", path)
	}
	c, err := net.DialTimeout("unix", path, probeTimeout)
	if err == nil {
		c.Close()
		return fmt.Errorf("%w: %s", ErrAlreadyListening, path)
	}
	if !errors.Is(err, syscall.ECONNREFUSED) {
		return fmt.Errorf("probe existing socket %s: %w", path, err)
	}
	return os.Remove(path)
}

// PeerCred returns the uid and pid of the process on the other end of conn,
// a Unix socket connection, as the kernel recorded them when it connected
// (SO_PEERCRED). The daemon checks the uid on its approval socket.
func PeerCred(conn net.Conn) (uid, pid int, err error) {
	uc, ok := conn.(*net.UnixConn)
	if !ok {
		return 0, 0, fmt.Errorf("peer credentials of a %T", conn)
	}
	raw, err := uc.SyscallConn()
	if err != nil {
		return 0, 0, err
	}
	var cred *unix.Ucred
	var credErr error
	if err := raw.Control(func(fd uintptr) {
		cred, credErr = unix.GetsockoptUcred(int(fd), unix.SOL_SOCKET, unix.SO_PEERCRED)
	}); err != nil {
		return 0, 0, err
	}
	if credErr != nil {
		return 0, 0, credErr
	}
	return int(cred.Uid), int(cred.Pid), nil
}
