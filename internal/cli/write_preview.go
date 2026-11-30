//go:build jiractl_write && linux

package cli

// The unreleased v0.2 build is selected explicitly. The v0.1 executable
// remains read-only regardless of machine policy.
const writePreview = true
