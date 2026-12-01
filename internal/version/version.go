package version

import "fmt"

// Build-time metadata injected via -ldflags.
var (
	Version = "dev"
	Commit  = "none"
	Date    = "unknown"
)

// String returns a human-readable version summary.
func String() string {
	return fmt.Sprintf("rhea %s (commit %s, built %s)", Version, Commit, Date)
}
