package local

import "runtime/debug"

// Version is the release a binary was built from: stamped by the release
// workflow (-ldflags "-X github.com/6cclab/stackyard/pkg/local.stamped=v0.2.0"),
// else the module version Go records: v0.2.0 for `go install …@v0.2.0`, a
// pseudo-version (v0.2.1-0.2026…-abcdef+dirty) for a build in a checkout,
// "dev" when there's neither.
var Version = moduleVersion(stamped)

// stamped is what the release workflow sets with -X.
var stamped = ""

func moduleVersion(stamp string) string {
	if stamp != "" {
		return stamp
	}
	if info, ok := debug.ReadBuildInfo(); ok {
		return versionOf(info.Main.Version)
	}
	return "dev"
}

// versionOf turns a build's main module version into Version: a checkout
// build reports "(devel)" or nothing.
func versionOf(module string) string {
	if module == "" || module == "(devel)" {
		return "dev"
	}
	return module
}
