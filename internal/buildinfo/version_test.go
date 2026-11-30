package buildinfo

import (
	"runtime/debug"
	"testing"
)

func TestResolveVersion(t *testing.T) {
	tests := []struct {
		name     string
		injected string
		module   string
		settings []debug.BuildSetting
		want     string
	}{
		{name: "linker version wins", injected: "1.2.3-test", module: "v0.1.0", want: "1.2.3-test"},
		{name: "go install module version", injected: "dev", module: "v0.1.0", want: "v0.1.0"},
		{name: "local vcs build", injected: "dev", module: "v0.0.0-20260907122205-6d55990d7473+dirty", settings: []debug.BuildSetting{{Key: "vcs.revision", Value: "6d55990d7473"}}, want: "dev"},
		{name: "development build", injected: "dev", module: "(devel)", want: "dev"},
		{name: "missing build metadata", injected: "dev", want: "dev"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var info *debug.BuildInfo
			if tt.module != "" {
				info = &debug.BuildInfo{Main: debug.Module{Version: tt.module}, Settings: tt.settings}
			}
			if got := resolveVersion(tt.injected, info); got != tt.want {
				t.Fatalf("resolveVersion(%q, %q) = %q, want %q", tt.injected, tt.module, got, tt.want)
			}
		})
	}
}
