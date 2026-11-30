// Package buildinfo holds release metadata injected at link time.
package buildinfo

import "runtime/debug"

// Version is overridden with -ldflags '-X github.com/avitamin/go-jiractl/internal/buildinfo.Version=...'.
var Version = "dev"

// Current returns the linker-provided version or the Go module version embedded
// by commands such as "go install module@version".
func Current() string {
	info, ok := debug.ReadBuildInfo()
	if !ok {
		return resolveVersion(Version, nil)
	}
	return resolveVersion(Version, info)
}

func resolveVersion(injected string, info *debug.BuildInfo) string {
	if injected != "" && injected != "dev" {
		return injected
	}
	if info != nil && !hasVCSRevision(info.Settings) && info.Main.Version != "" && info.Main.Version != "(devel)" {
		return info.Main.Version
	}
	return "dev"
}

func hasVCSRevision(settings []debug.BuildSetting) bool {
	for _, setting := range settings {
		if setting.Key == "vcs.revision" && setting.Value != "" {
			return true
		}
	}
	return false
}
