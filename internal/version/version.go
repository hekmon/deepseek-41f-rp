// Package version tells the version of the proxy, read from its build: the module version Go
// stamps (a tag, or a pseudo-version from the commit, "+dirty" for uncommitted changes), with the
// Go version and the platform it was built for. A build made without the repository, the container
// image's, is given its version by the linker instead (see release).
package version

import (
	"fmt"
	"runtime"
	"runtime/debug"
)

// develVersion is the module version Go stamps when it has no repository to read it from.
const develVersion = "(devel)"

// release is the version given to a build Go cannot stamp, empty otherwise:
// -ldflags "-X github.com/hekmon/deepseek-41f-rp/internal/version.release=v1.2.3".
var release string

// moduleVersion returns the version Go stamped, and the release given to the build when Go stamped
// none.
func moduleVersion(stamped, release string) string {
	if release != "" && (stamped == "" || stamped == develVersion) {
		return release
	}
	return stamped
}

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
	return Format(moduleVersion(info.Main.Version, release), info.GoVersion, runtime.GOOS, runtime.GOARCH)
}
