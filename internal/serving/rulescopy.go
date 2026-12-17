package serving

import (
	"errors"
	"fmt"
	"io/fs"
	"os"

	"github.com/kravlab/hostrunner/internal/activation"
	"github.com/kravlab/hostrunner/internal/allow"
	"github.com/kravlab/hostrunner/internal/hostterm"
)

// CheckedRequest is a pending request with the content of its rules file
// as `hostrunner allow` checked it against the request.
type CheckedRequest struct {
	Entry   allow.Entry
	Content []byte
}

// KeepRulesCopies keeps, for each of allowed, the allows `hostrunner allow`
// (or the hub of an approval session, see hubAllowRecorder) recorded,
// the content of its rules file allowed, the one of the checked request with
// the same canonical runtime directory (checked against the
// request; never matched by position), as the copy of the last
// allowed rules of its runtime directory (activation.RulesCopyFile) when an
// arm record lies beside that directory (activation.RecordFile), both named
// by the runtime directory the store returns, allow.Canonical, as up and the
// request processes name them: up with
// process: per-request armed its activation socket, whose request
// processes serve that copy while the rules file holds content not
// allowed. A runtime directory without one, served by a daemon, gets no
// copy. It keeps every copy it can and returns the errors of those it
// cannot, each naming its runtime directory. An allowed entry without a
// checked request, or a request whose runtime directory cannot be made
// canonical, is such an error: no copy is written from content not matched.
func KeepRulesCopies(allowed []allow.Entry, checked []CheckedRequest) error {
	var errs []error
	contents := make(map[string][]byte, len(checked))
	for _, c := range checked {
		dir, err := allow.Canonical(c.Entry.RuntimeDir)
		if err != nil {
			errs = append(errs, fmt.Errorf(
				"keep the copy of the allowed rules of the runtime directory %s: %w",
				hostterm.Display(c.Entry.RuntimeDir),
				err,
			))
			continue
		}
		contents[dir] = c.Content
	}
	for _, e := range allowed {
		_, err := os.Lstat(activation.RecordFile(e.RuntimeDir))
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		content, found := contents[e.RuntimeDir]
		if err == nil && !found {
			err = errors.New("no checked request for it")
		}
		if err == nil {
			err = activation.WriteRulesCopy(activation.RulesCopyFile(e.RuntimeDir), e.Digest, content)
		}
		if err != nil {
			errs = append(errs, fmt.Errorf(
				"keep the copy of the allowed rules of the runtime directory %s: %w",
				hostterm.Display(e.RuntimeDir),
				err,
			))
		}
	}
	return errors.Join(errs...)
}
