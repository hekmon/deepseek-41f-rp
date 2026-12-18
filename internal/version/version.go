// Package version tells the version of the proxy, read from its build: the module version Go
// stamps (a tag, or a pseudo-version from the commit, "+dirty" for uncommitted changes), with the
// Go version and the platform it was built for.
package version

import (
	"fmt"
	"runtime"
	"runtime/debug"
)

// Format returns the version of a build whose module information is known: the module version, the
// Go version and the platform it was built for.
func Format(moduleVersion, goVersion, goos, goarch string) string {
	return fmt.Sprintf("%s (%s, %s/%s)", moduleVersion, goVersion, goos, goarch)
}

// FormatUnknown returns the version of a build that carries no module information: the platform it
// was built for, and "unknown" for the rest.
func FormatUnknown(goos, goarch string) string {
	return fmt.Sprintf("unknown (%s/%s)", goos, goarch)
}

// String returns the version of the proxy for humans (--version, logs): the module version, the
// Go version and the platform it was built for.
func String() string {
	info, ok := debug.ReadBuildInfo()
	if !ok {
		return FormatUnknown(runtime.GOOS, runtime.GOARCH)
	}
	return Format(info.Main.Version, info.GoVersion, runtime.GOOS, runtime.GOARCH)
}
