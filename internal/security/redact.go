// Package security contains small fail-closed helpers for secret handling.
package security

import (
	"sort"
	"strings"
)

const redacted = "[REDACTED]"

// RedactSecrets removes every non-empty secret from text. Callers should still
// prefer fixed diagnostics over passing arbitrary upstream data to this helper.
func RedactSecrets(text string, secrets ...string) string {
	filtered := make([]string, 0, len(secrets))
	for _, secret := range secrets {
		if secret != "" {
			filtered = append(filtered, secret)
		}
	}
	sort.Slice(filtered, func(i, j int) bool { return len(filtered[i]) > len(filtered[j]) })
	for _, secret := range filtered {
		text = strings.ReplaceAll(text, secret, redacted)
	}
	return text
}
