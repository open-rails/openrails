package openrails

import "github.com/open-rails/openrails/internal/buildinfo"

// Build identifies the running OpenRails build: its version, source commit,
// and commit timestamp.
type Build struct {
	Version string
	Commit  string
	Date    string
}

// String formats b as "openrails <version> (commit <commit>, <date>)".
func (b Build) String() string {
	return buildinfo.Info(b).String()
}

// Version returns the stamped OpenRails version, or "dev" for an unstamped build.
func Version() string {
	return buildinfo.Get().Version
}

// BuildInfo returns the running build's version, commit, and commit date.
func BuildInfo() Build {
	return Build(buildinfo.Get())
}
