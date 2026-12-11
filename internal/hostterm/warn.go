package hostterm

import (
	"fmt"
	"io"
)

// WarnIgnoredRules warns on w that the older rules file ignored is left
// unread because the rules file used exists; it prints nothing when
// ignored is empty (see settings.Resolved.IgnoredRules). The line, with
// both paths shown as Display shows them, is
//
//	hostrunner: warning: <ignored> is ignored: <used> is used; remove it
func WarnIgnoredRules(w io.Writer, ignored, used string) {
	if ignored != "" {
		fmt.Fprintf(w, "hostrunner: warning: %s is ignored: %s is used; remove it\n", Display(ignored), Display(used))
	}
}

// WarnIgnoredSelector warns on w that restart ignored the container
// selector value entry names (see settings.Resolved.IgnoredSelector), shown
// as Display shows it. The line is
//
//	hostrunner: warning: <entry> is ignored: restart keeps the running daemon's container selector; restart's --id-label, --config-file or --devcontainer-id changes it
func WarnIgnoredSelector(w io.Writer, entry string) {
	fmt.Fprintf(w, "hostrunner: warning: %s is ignored: restart keeps the running daemon's container selector; restart's --id-label, --config-file or --devcontainer-id changes it\n", Display(entry))
}
