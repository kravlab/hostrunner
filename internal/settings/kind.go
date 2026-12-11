package settings

import (
	"encoding/json"
	"flag"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"
)

// kind is the type of a key's value. What a kind does is told by its
// entry of kindSpecs, the one place a new kind is added to.
type kind int

const (
	kindDuration         kind = iota // a time.Duration above zero, written like 1m30s
	kindOptionalDuration             // a time.Duration not below zero, written like 1m30s; zero is the key's own default
	kindBool                         // a bool
	kindPath                         // a file path, not empty; a relative one is read against the workspace
	kindAbsPath                      // a directory path, not empty; a relative one is an error
	kindCount                        // a non-negative int, written in decimal
	kindChoice                       // one of the strings its key lists (values)
	kindList                         // a []string, nil for none
	kindString                       // a string, as given
)

// kindSpec is what one kind does. Every field is set, but check, which is
// nil for a kind that refuses no value of its type, and needsUnit.
type kindSpec struct {
	// name names the kind in errors ("invalid duration") and usages.
	name string
	// check returns the problem with v, a value of the kind, that no
	// setting can mean whatever its source: errNotPositive for a duration
	// at or below zero, errNegative for an integer or an optional duration
	// below zero; nil otherwise.
	check func(v any) error
	// parse reads raw, the text a variable or a file gives, as a value of
	// the kind, before check; the error describes the problem without
	// naming the source. values are the strings a kindChoice takes, which
	// no other kind reads.
	parse func(raw string, values []string) (any, error)
	// format writes v, a value of the kind, as a settings file writes it;
	// parse reads it back.
	format func(v any) string
	// tag is the YAML tag a settings file node must carry to be read as
	// the kind (see nodeValue): YAML would read a bare number into a
	// time.Duration as nanoseconds and `yes` into a bool. seqTag is a
	// sequence, whose entries are strings, for a list.
	tag string
	// needsUnit marks a kind written with a unit, so that a bare number
	// is told so: `give a unit, e.g. 90s`.
	needsUnit bool
	// register adds to fs the flag of the key k of this kind and notes
	// where its value is read (see Flags.layer); defaults are the values
	// the flag's help shows.
	register func(f *Flags, fs *flag.FlagSet, k key, defaults *Settings)
}

// seqTag is the tag of a kind read from a YAML sequence, not a scalar:
// the list's.
const seqTag = "!!seq"

// kindSpecs are the kinds' specs, indexed by kind: adding a kind is one
// constant and one entry.
var kindSpecs = [...]kindSpec{
	kindDuration: {
		name:      "duration",
		check:     checkPositiveDuration,
		parse:     parseDuration,
		format:    formatDuration,
		tag:       "!!str",
		needsUnit: true,
		register:  (*Flags).registerDuration,
	},
	kindOptionalDuration: {
		name:      "duration",
		check:     checkNonNegativeDuration,
		parse:     parseDuration,
		format:    formatDuration,
		tag:       "!!str",
		needsUnit: true,
		register:  (*Flags).registerDuration,
	},
	kindBool: {
		name:     "bool",
		parse:    parseBool,
		format:   formatBool,
		tag:      "!!bool",
		register: (*Flags).registerBool,
	},
	kindPath: {
		name:     "path",
		parse:    parsePath,
		format:   formatString,
		tag:      "!!str",
		register: (*Flags).registerPath,
	},
	kindAbsPath: {
		name:     "path",
		parse:    parsePath,
		format:   formatString,
		tag:      "!!str",
		register: (*Flags).registerPath,
	},
	kindCount: {
		name:     "integer",
		check:    checkNonNegativeCount,
		parse:    parseCount,
		format:   formatCount,
		tag:      "!!int",
		register: (*Flags).registerCount,
	},
	kindChoice: {
		name:     "value",
		parse:    parseChoice,
		format:   formatString,
		tag:      "!!str",
		register: (*Flags).registerChoice,
	},
	kindList: {
		name:     "list",
		parse:    func(raw string, _ []string) (any, error) { return parseList(raw) },
		format:   formatList,
		tag:      seqTag,
		register: (*Flags).registerList,
	},
	kindString: {
		name:     "string",
		parse:    parseString,
		format:   formatString,
		tag:      "!!str",
		register: (*Flags).registerString,
	},
}

// spec returns the spec of k.
func (k kind) spec() *kindSpec { return &kindSpecs[k] }

// String names the kind in errors ("invalid duration") and usages.
func (k kind) String() string { return k.spec().name }

// check returns the problem with v, a value of kind k, that no setting
// can mean whatever its source: errNotPositive for a duration at or
// below zero, errNegative for an integer or an optional duration below
// zero; nil otherwise.
func (k kind) check(v any) error {
	if check := k.spec().check; check != nil {
		return check(v)
	}
	return nil
}

// parse reads raw, the text a variable or a file gives, as a value of
// kind k; the error describes the problem without naming the source.
// values are the strings a kindChoice takes, which no other kind reads.
// A list is a YAML flow sequence, as a settings file may write it: [a=b,
// "c=d,e"].
func (k kind) parse(raw string, values []string) (any, error) {
	v, err := k.spec().parse(raw, values)
	if err != nil {
		return nil, err
	}
	return k.checked(v, raw)
}

// checked returns v, read from raw, or the problem check finds with it,
// naming raw: `must be positive, got 0s`.
func (k kind) checked(v any, raw string) (any, error) {
	if err := k.check(v); err != nil {
		return nil, fmt.Errorf("%w, got %s", err, raw)
	}
	return v, nil
}

// format writes v, a value of kind k, as a settings file writes it:
// `1m30s`, `true`, a path, `3`; a list as a JSON array of its entries,
// sorted and without repeats, so that lists of the same entries in any
// order write the same string: `["a=b","c=d"]`, the characters YAML reads
// only escaped written as \u escapes (see escapeForYAML).
func (k kind) format(v any) string { return k.spec().format(v) }

// checkPositiveDuration refuses a duration at or below zero.
func checkPositiveDuration(v any) error {
	if v.(time.Duration) <= 0 {
		return errNotPositive
	}
	return nil
}

// checkNonNegativeDuration refuses a duration below zero.
func checkNonNegativeDuration(v any) error {
	if v.(time.Duration) < 0 {
		return errNegative
	}
	return nil
}

// checkNonNegativeCount refuses an integer below zero.
func checkNonNegativeCount(v any) error {
	if v.(int) < 0 {
		return errNegative
	}
	return nil
}

// parseDuration reads raw as a time.Duration.
func parseDuration(raw string, _ []string) (any, error) {
	d, err := time.ParseDuration(raw)
	if err != nil {
		return nil, fmt.Errorf("invalid duration %q", raw)
	}
	return d, nil
}

// parseBool reads raw as a bool.
func parseBool(raw string, _ []string) (any, error) {
	b, err := strconv.ParseBool(raw)
	if err != nil {
		return nil, fmt.Errorf("invalid bool %q", raw)
	}
	return b, nil
}

// parsePath returns raw, a path that is not empty.
func parsePath(raw string, _ []string) (any, error) {
	if raw == "" {
		return nil, errEmptyPath
	}
	return raw, nil
}

// parseCount reads raw as an int, in decimal.
func parseCount(raw string, _ []string) (any, error) {
	n, err := strconv.Atoi(raw)
	if err != nil {
		return nil, fmt.Errorf("invalid integer %q", raw)
	}
	return n, nil
}

// parseChoice returns raw, one of values.
func parseChoice(raw string, values []string) (any, error) {
	if !slices.Contains(values, raw) {
		return nil, fmt.Errorf("invalid value %q (want %s)", raw, strings.Join(values, " or "))
	}
	return raw, nil
}

// parseString returns raw as given.
func parseString(raw string, _ []string) (any, error) { return raw, nil }

// formatDuration writes v, a time.Duration, like 1m30s.
func formatDuration(v any) string { return v.(time.Duration).String() }

// formatBool writes v, a bool.
func formatBool(v any) string { return strconv.FormatBool(v.(bool)) }

// formatCount writes v, an int, in decimal.
func formatCount(v any) string { return strconv.Itoa(v.(int)) }

// formatString returns v, a string, as it is.
func formatString(v any) string { return v.(string) }

// formatList writes v, a []string, as a JSON array of its entries, sorted
// and without repeats, the characters YAML allows only escaped written as
// \u escapes (see escapeForYAML), so that parseList, which reads YAML,
// reads it back.
func formatList(v any) string {
	b, err := json.Marshal(slices.Compact(slices.Sorted(slices.Values(v.([]string)))))
	if err != nil {
		panic(fmt.Sprintf("settings: list %q: %v", v, err)) // strings always marshal
	}
	return escapeForYAML(string(b))
}

// escapeForYAML writes each character of s, a JSON text, that YAML reads
// only escaped but json.Marshal leaves as it is (DEL, the C1 controls,
// U+FFFE and U+FFFF; YAML refuses them, or, U+0085, reads it as a line
// break) as a JSON \u escape, which a YAML double-quoted scalar reads as
// that character. Such characters stand only inside JSON strings, so the
// text means the same as JSON.
func escapeForYAML(s string) string {
	var b strings.Builder
	for _, r := range s {
		if r >= 0x7f && r <= 0x9f || r == 0xfffe || r == 0xffff {
			fmt.Fprintf(&b, `\u%04x`, r)
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}
