// Package version carries build metadata injected with -ldflags.
package version

import "fmt"

var (
	// Version is the release or git describe value.
	Version = "dev"
	// Commit is the git commit hash.
	Commit = "unknown"
	// Date is the build timestamp.
	Date = "unknown"
)

// String is the human-readable build identity.
func String() string {
	return fmt.Sprintf("%s (commit %s, built %s)", Version, Commit, Date)
}
