package activation

import (
	"bytes"
	"fmt"
	"strings"

	"github.com/kravlab/hostrunner/internal/hostterm"
)

// WriteEnv writes env, the environment of `up` as os.Environ returns it,
// to the environment file at path (see EnvFile), each NAME=value entry
// followed by a NUL, as /proc/<pid>/environ holds it, so a value may hold
// a newline or an =. It replaces the file atomically, owner-only (see
// writeFile). An entry holding a NUL, which no environment can, is an
// error.
func WriteEnv(path string, env []string) error {
	var b bytes.Buffer
	for _, entry := range env {
		if strings.IndexByte(entry, 0) >= 0 {
			return fmt.Errorf("environment entry %s holds a NUL", hostterm.Display(entry))
		}
		b.WriteString(entry)
		b.WriteByte(0)
	}
	return writeFile(path, b.Bytes())
}

// ReadEnv reads the environment file at path, as WriteEnv wrote it, whole:
// its entries in their order. A file that does not end with a NUL was not
// written whole and is an error.
func ReadEnv(path string) ([]string, error) {
	data, err := readFile(path)
	if err != nil {
		return nil, err
	}
	if len(data) == 0 {
		return []string{}, nil
	}
	if data[len(data)-1] != 0 {
		return nil, fmt.Errorf("environment file %s does not end with a NUL", hostterm.Display(path))
	}
	return strings.Split(string(data[:len(data)-1]), "\x00"), nil
}
