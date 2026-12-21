package version

import (
	"runtime"
	"runtime/debug"
	"testing"
)

// TestVersionFormat guards the shape of the version the proxy reports for a build, with fixed inputs
// and the literal output each of them gives: the module version, the Go version and the platform the
// build is for, and only the platform when the build carries no module information.
func TestVersionFormat(t *testing.T) {
	for _, tt := range []struct {
		name string
		got  string
		want string
	}{
		{
			name: "a tagged build",
			got:  Format("v1.2.3", "go1.26.0", "linux", "amd64"),
			want: "v1.2.3 (go1.26.0, linux/amd64)",
		},
		{
			name: "a build from a commit",
			got:  Format("v0.0.0-20261218090000-59ed603abcd1", "go1.27.4", "darwin", "arm64"),
			want: "v0.0.0-20261218090000-59ed603abcd1 (go1.27.4, darwin/arm64)",
		},
		{
			name: "a build with uncommitted changes",
			got:  Format("v1.2.3+dirty", "go1.27.4", "windows", "arm64"),
			want: "v1.2.3+dirty (go1.27.4, windows/arm64)",
		},
		{
			name: "a build carrying no module information",
			got:  FormatUnknown("linux", "amd64"),
			want: "unknown (linux/amd64)",
		},
		{
			name: "a build carrying no module information, on another platform",
			got:  FormatUnknown("darwin", "arm64"),
			want: "unknown (darwin/arm64)",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if tt.got != tt.want {
				t.Errorf("version: want %q, got %q", tt.want, tt.got)
			}
		})
	}
}

// TestVersion guards the version the proxy reports of the build it was built as: the module version,
// the Go version and the platform it was built for, or "unknown" with the platform when the build
// carries no module information. The Go version is the one the build info carries, which is the one
// String reports.
func TestVersion(t *testing.T) {
	var wantString string
	if info, ok := debug.ReadBuildInfo(); ok {
		wantString = Format(info.Main.Version, info.GoVersion, runtime.GOOS, runtime.GOARCH)
	} else {
		wantString = FormatUnknown(runtime.GOOS, runtime.GOARCH)
	}
	if got := String(); got != wantString {
		t.Errorf("String() = %q, want %q", got, wantString)
	}
}

// TestModuleVersion guards which version a build reports: the one Go stamped, and the one given to
// the build only when Go stamped none.
func TestModuleVersion(t *testing.T) {
	for _, tt := range []struct {
		name    string
		stamped string
		release string
		want    string
	}{
		{name: "stamped", stamped: "v1.2.3", want: "v1.2.3"},
		{name: "stamped and given", stamped: "v1.2.3+dirty", release: "v1.2.3", want: "v1.2.3+dirty"},
		{name: "not stamped, given", stamped: "(devel)", release: "v1.2.3", want: "v1.2.3"},
		{name: "empty, given", release: "v1.2.3", want: "v1.2.3"},
		{name: "not stamped, not given", stamped: "(devel)", want: "(devel)"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if got := moduleVersion(tt.stamped, tt.release); got != tt.want {
				t.Errorf("moduleVersion(%q, %q) = %q, want %q", tt.stamped, tt.release, got, tt.want)
			}
		})
	}
}
