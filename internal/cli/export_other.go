//go:build !linux

package cli

import "github.com/avitamin/go-jiractl/internal/domain"

func exportArtifact(string, []byte, bool) error {
	return domain.Failure("UNSUPPORTED_CAPABILITY", "secure export is currently supported on Linux/WSL only", 6)
}
