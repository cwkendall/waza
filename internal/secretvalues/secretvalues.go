// Package secretvalues redacts known credential values wherever they appear.
//
// Pattern rules catch secrets by shape; a Set catches the exact values a
// caller names, such as an agent CLI's API key, whatever their shape. Callers
// choose the values: a Set never discovers them from names, so planted leak
// canaries stay visible to the detectors that look for them.
package secretvalues

import (
	"sort"
	"strings"
)

// Placeholder replaces each redacted run of text.
const Placeholder = "[REDACTED]"

// MinLength is the shortest value a Set redacts. Shorter values, such as
// "1" or "true", would destroy ordinary text without protecting anything.
const MinLength = 8

// Set is an immutable set of values to redact. The zero Set redacts nothing.
type Set struct {
	values []string // unique, longest first
}

// With returns a Set that also redacts values, ignoring any shorter than
// MinLength.
func (s Set) With(values ...string) Set {
	seen := make(map[string]bool, len(s.values)+len(values))
	out := make([]string, 0, len(s.values)+len(values))
	for _, value := range append(append([]string(nil), s.values...), values...) {
		if len(value) >= MinLength && !seen[value] {
			seen[value] = true
			out = append(out, value)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if len(out[i]) != len(out[j]) {
			return len(out[i]) > len(out[j])
		}
		return out[i] < out[j]
	})
	return Set{values: out}
}

// Empty reports whether the Set redacts nothing.
func (s Set) Empty() bool { return len(s.values) == 0 }

// Values returns a copy of the values, longest first.
func (s Set) Values() []string { return append([]string(nil), s.values...) }

// Redact replaces every occurrence of every value with Placeholder and
// returns the text and the number of placeholders written. Overlapping or
// adjacent occurrences become one placeholder, so no fragment of either
// value survives.
func (s Set) Redact(text string) (string, int) {
	if s.Empty() || text == "" {
		return text, 0
	}
	covered := make([]bool, len(text))
	found := false
	for _, value := range s.values {
		for start := 0; ; {
			i := strings.Index(text[start:], value)
			if i < 0 {
				break
			}
			for j := start + i; j < start+i+len(value); j++ {
				covered[j] = true
			}
			found = true
			start += i + 1
		}
	}
	if !found {
		return text, 0
	}
	var out strings.Builder
	count := 0
	for i := 0; i < len(text); i++ {
		if !covered[i] {
			out.WriteByte(text[i])
			continue
		}
		if i == 0 || !covered[i-1] {
			out.WriteString(Placeholder)
			count++
		}
	}
	return out.String(), count
}

// RedactTail redacts text that is the end of a longer, truncated output: as
// well as whole values, it removes a value's trailing fragment left at the
// start of text by the truncation.
func (s Set) RedactTail(text string) string {
	for _, value := range s.values {
		for k := len(value) - 1; k > 0; k-- {
			if strings.HasPrefix(text, value[len(value)-k:]) {
				text = Placeholder + text[k:]
				break
			}
		}
	}
	redacted, _ := s.Redact(text)
	return redacted
}
