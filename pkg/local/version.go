package local

// Version is the release a binary was built from, stamped by the release
// workflow (-ldflags "-X gcp-local/pkg/local.Version=v0.1.0"). Built from
// source, it's "dev".
var Version = "dev"
