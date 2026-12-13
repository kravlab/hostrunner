package activation

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/kravlab/hostrunner/internal/hostterm"
)

// Found is a runtime directory armed with process: per-request, as Find
// returns it.
type Found struct {
	// Dir is the runtime directory, its path named as Find's root is.
	Dir string
	// Record is the arm record of Dir.
	Record Record
}

// Lookup returns the arm record of the runtime directory dir when `up`
// armed it with process: per-request: dir has an arm record (see RecordFile)
// and its .socket unit file (see SocketUnit) is in unitDir. Either missing,
// it returns false and no error; an arm record that cannot be read, or a
// unit file that cannot be looked at, is an error. dir is named as `up`
// names it, by its allow.Canonical path (see EnvFile), which Lookup does not
// resolve.
func Lookup(dir, unitDir string) (Record, bool, error) {
	socketUnit := filepath.Join(unitDir, SocketUnit(dir))
	if _, err := os.Lstat(socketUnit); errors.Is(err, fs.ErrNotExist) {
		return Record{}, false, nil
	} else if err != nil {
		return Record{}, false, fmt.Errorf("look for %s: %w", hostterm.Display(socketUnit), err)
	}
	r, err := ReadRecord(RecordFile(dir))
	if errors.Is(err, fs.ErrNotExist) {
		return Record{}, false, nil
	}
	if err != nil {
		return Record{}, false, err
	}
	return r, true, nil
}

// Find returns the runtime directories under root that `up` armed with
// process: per-request (see Lookup), each with its arm record, sorted by
// directory. root is named as `up` names a runtime directory's parent, by
// its allow.Canonical path. An arm record that cannot be read, or a unit
// file that cannot be looked at, skips its directory, as does a root that
// cannot be read, which has none.
func Find(root, unitDir string) []Found {
	entries, err := os.ReadDir(root)
	if err != nil {
		return nil
	}
	var found []Found
	for _, e := range entries {
		name, ok := strings.CutSuffix(e.Name(), recordSuffix)
		if !ok || name == "" {
			continue
		}
		dir := filepath.Join(root, name)
		if r, ok, err := Lookup(dir, unitDir); err == nil && ok {
			found = append(found, Found{Dir: dir, Record: r})
		}
	}
	slices.SortFunc(found, func(a, b Found) int { return strings.Compare(a.Dir, b.Dir) })
	return found
}
