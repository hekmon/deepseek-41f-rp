// Package version tells the version of the proxy, read from its build: the module version Go
// stamps (a tag, or a pseudo-version from the commit, "+dirty" for uncommitted changes), with the
// Go version and the platform it was built for.
package version

import (
	"fmt"
	"runtime"
	"runtime/debug"
)

// String returns the version of the proxy for humans (--version, logs): the module version, the
// Go version and the platform it was built for.
func String() string {
	info, ok := debug.ReadBuildInfo()
	if !ok {
		return fmt.Sprintf("unknown (%s/%s)", runtime.GOOS, runtime.GOARCH)
	}
	return fmt.Sprintf("%s (%s, %s/%s)", info.Main.Version, info.GoVersion, runtime.GOOS, runtime.GOARCH)
}
