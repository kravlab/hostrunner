package daemon

import (
	"cmp"
	"fmt"
	"maps"
	"slices"

	"github.com/kravlab/hostrunner/internal/activation"
	"github.com/kravlab/hostrunner/internal/protocol"
)

// StandingFiles names the file the standing approvals of a runtime
// directory live in with `process: per-request`, and its lock file (see
// activation.StandingFile, activation.StandingLockFile): with no daemon to
// hold them, they outlive the hub and the request processes that grant
// and use them (see WithHub, WithSessionSocket).
type StandingFiles struct {
	Path string // the standing approvals file
	Lock string // the lock file of its updates (see activation.UpdateStanding)
}

// grantInFile is grant with a standing file (a.standing): a standing
// approval is written to the file, a session approval is held in memory
// as a daemon holds it, and both take their number from the file's Last,
// so that the numbers of the two kinds never repeat. One held for the
// same argv and directory, in the file or among the session approvals in
// a.held, takes the new kind and terms and keeps its number. The caller
// holds a.mu.
func (a *approvals) grantInFile(req protocol.Request, guarded bool, passes pathPasses, by *sessionConn) (uint64, error) {
	j := slices.IndexFunc(a.held, func(ha heldApproval) bool {
		return ha.Session && ha.Cwd == req.Cwd && slices.Equal(ha.Argv, req.Argv)
	})
	var n uint64
	_, err := activation.UpdateStanding(a.standing.Lock, a.standing.Path, func(st *activation.Standing) error {
		i := slices.IndexFunc(st.Approvals, func(sa activation.StandingApproval) bool {
			return sa.Cwd == req.Cwd && slices.Equal(sa.Argv, req.Argv)
		})
		switch {
		case i >= 0:
			n = st.Approvals[i].N
			st.Approvals = slices.Delete(st.Approvals, i, i+1)
		case j >= 0:
			n = a.held[j].N
		default:
			st.Last++
			n = st.Last
		}
		if by == nil {
			st.Approvals = append(st.Approvals, activation.StandingApproval{N: n, Argv: slices.Clone(req.Argv), Cwd: req.Cwd, Guarded: guarded, Passes: maps.Clone(passes.seen)})
			slices.SortFunc(st.Approvals, func(x, y activation.StandingApproval) int { return cmp.Compare(x.N, y.N) })
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	if j >= 0 {
		a.held = slices.Delete(a.held, j, j+1)
	}
	if by != nil {
		a.held = append(a.held, heldApproval{
			Standing: protocol.Standing{N: n, Argv: slices.Clone(req.Argv), Cwd: req.Cwd, Guarded: guarded, Session: true},
			passes:   passes,
			by:       by,
		})
		slices.SortFunc(a.held, func(x, y heldApproval) int { return cmp.Compare(x.N, y.N) })
	}
	return n, nil
}

// heldNow returns the approvals the daemon holds, oldest first: those in
// a.held and, with a standing file, the standing approvals the file holds
// as it is read now, a.held then holding session approvals alone (see
// grantInFile). The caller holds a.mu.
func (a *approvals) heldNow() ([]heldApproval, error) {
	if a.standing == nil {
		return a.held, nil
	}
	st, err := activation.ReadStanding(a.standing.Path)
	if err != nil {
		return nil, err
	}
	held := slices.Clone(a.held)
	for _, sa := range st.Approvals {
		held = append(held, heldOfStanding(sa))
	}
	slices.SortFunc(held, func(x, y heldApproval) int { return cmp.Compare(x.N, y.N) })
	return held, nil
}

// heldOfStanding returns the standing approval sa of the standing file as
// the daemon holds one.
func heldOfStanding(sa activation.StandingApproval) heldApproval {
	pp := pathPasses{seen: sa.Passes}
	if pp.seen == nil {
		pp.seen = map[int]string{}
	}
	return heldApproval{
		Standing: protocol.Standing{N: sa.N, Argv: sa.Argv, Cwd: sa.Cwd, Guarded: sa.Guarded},
		passes:   pp,
	}
}

// revokeInFile revokes standing approval n from the standing file and
// reports whether the file held it. The caller holds a.mu.
func (a *approvals) revokeInFile(n uint64) (bool, error) {
	found := false
	_, err := activation.UpdateStanding(a.standing.Lock, a.standing.Path, func(st *activation.Standing) error {
		i := slices.IndexFunc(st.Approvals, func(sa activation.StandingApproval) bool { return sa.N == n })
		if i < 0 {
			return nil
		}
		found = true
		st.Approvals = slices.Delete(st.Approvals, i, i+1)
		return nil
	})
	if err != nil {
		return false, fmt.Errorf("revoke approval %d: %w", n, err)
	}
	return found, nil
}

// holdStanding makes the standing approvals of the standing file, if the
// Server has one, the approvals a request process that joined no hub
// holds (see joinSession); a file it cannot read is logged, and leaves it
// holding none.
func (s *Server) holdStanding() {
	if s.approvals.standing == nil {
		return
	}
	st, err := activation.ReadStanding(s.approvals.standing.Path)
	if err != nil {
		s.log.Warn("standing approvals not read", "error", err)
		return
	}
	s.approvals.mu.Lock()
	defer s.approvals.mu.Unlock()
	for _, sa := range st.Approvals {
		s.approvals.held = append(s.approvals.held, heldOfStanding(sa))
	}
}
