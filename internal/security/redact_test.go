package security

import (
	"strings"
	"testing"
)

func TestRedactSecrets(t *testing.T) {
	const canary = "SYNTHETIC_PAT_CANARY"
	got := RedactSecrets("Bearer "+canary+" and "+canary, "", canary)
	if strings.Contains(got, canary) {
		t.Fatalf("secret remained in redacted text: %q", got)
	}
	if got != "Bearer [REDACTED] and [REDACTED]" {
		t.Fatalf("unexpected redaction: %q", got)
	}
}

func TestRedactSecretsHandlesOverlappingValuesLongestFirst(t *testing.T) {
	got := RedactSecrets("token-long token", "token", "token-long")
	if got != "[REDACTED] [REDACTED]" {
		t.Fatalf("unexpected overlapping redaction: %q", got)
	}
}
