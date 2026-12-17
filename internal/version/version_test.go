package version

import (
	"fmt"
	"runtime"
	"runtime/debug"
	"testing"
)

// TestVersion guards the format of the version the proxy reports: the module version, the Go
// version and the platform it was built for, or "unknown" with the platform when the build carries
// no module information.
func TestVersion(t *testing.T) {
	var wantString, wantModule string
	if info, ok := debug.ReadBuildInfo(); ok {
		wantString = fmt.Sprintf("%s (%s, %s/%s)", info.Main.Version, runtime.Version(), runtime.GOOS, runtime.GOARCH)
		wantModule = info.Main.Version
	} else {
		wantString = fmt.Sprintf("unknown (%s/%s)", runtime.GOOS, runtime.GOARCH)
		wantModule = "unknown"
	}
	if got := String(); got != wantString {
		t.Errorf("String() = %q, want %q", got, wantString)
	}
	if got := Module(); got != wantModule {
		t.Errorf("Module() = %q, want %q", got, wantModule)
	}
}
