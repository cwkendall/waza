package secretvalues

import (
	"strings"
	"testing"
)

func TestWithKeepsUniqueValuesLongestFirst(t *testing.T) {
	set := Set{}.With("synthetic-key-0001", "short", "", "synthetic-token-0002").With("synthetic-key-0001")
	got := strings.Join(set.Values(), "|")
	if want := "synthetic-token-0002|synthetic-key-0001"; got != want {
		t.Fatalf("values = %q, want %q", got, want)
	}
}

func TestRedactMergesOverlappingAndAdjacentValues(t *testing.T) {
	set := Set{}.With("syn-identity-0002", "identity-0002-tail", "QQQQQQQQ")
	tests := []struct{ in, want string }{
		{"x syn-identity-0002-tail y", "x [REDACTED] y"},
		{"QQQQQQQQQQQQQQQQ", "[REDACTED]"},
		{"a QQQQQQQQsyn-identity-0002 b", "a [REDACTED] b"},
		{"no credential here: AMP_API_KEY", "no credential here: AMP_API_KEY"},
	}
	for _, test := range tests {
		got, _ := set.Redact(test.in)
		if got != test.want {
			t.Errorf("Redact(%q) = %q, want %q", test.in, got, test.want)
		}
	}
	if _, count := set.Redact("syn-identity-0002 and syn-identity-0002"); count != 2 {
		t.Errorf("count = %d, want 2", count)
	}
}

func TestRedactTailRemovesLeadingFragment(t *testing.T) {
	set := Set{}.With("synthetic-secret-0001")
	got := set.RedactTail("secret-0001: request failed")
	if got != "[REDACTED]: request failed" {
		t.Fatalf("RedactTail = %q", got)
	}
	if got := set.RedactTail("request failed"); got != "request failed" {
		t.Fatalf("RedactTail changed clean text: %q", got)
	}
}
