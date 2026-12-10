package containers

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net"
	"os/exec"
	"strings"

	"github.com/google/go-containerregistry/pkg/name"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/google/go-containerregistry/pkg/v1/tarball"
)

// pull fetches image into Docker. An image tagged on a registry at this
// machine's loopback address (gcp-local's Artifact Registry, aws-local's ECR)
// is fetched here and loaded, because a daemon in a VM (Colima, Docker
// Desktop, OrbStack) resolves localhost to the VM and can't reach it. Any
// other image, and one named by digest (docker load restores tags only), is
// pulled by the daemon.
func (d *Docker) pull(ctx context.Context, image string, log *bytes.Buffer) error {
	if tag, ok := loopbackTag(image); ok {
		return d.loadFromHost(ctx, tag, log)
	}
	return d.run(ctx, log, "pull", image)
}

// loopbackTag parses image as a tag on a registry at localhost or a loopback
// IP.
func loopbackTag(image string) (name.Tag, bool) {
	tag, err := name.NewTag(image, name.Insecure)
	if err != nil {
		return name.Tag{}, false
	}
	host := tag.RegistryStr()
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	host = strings.Trim(host, "[]")
	if host == "localhost" {
		return tag, true
	}
	ip := net.ParseIP(host)
	return tag, ip != nil && ip.IsLoopback()
}

// loadFromHost fetches the image for the daemon's platform and pipes it into
// docker load.
func (d *Docker) loadFromHost(ctx context.Context, tag name.Tag, log *bytes.Buffer) error {
	platform, err := d.serverPlatform(ctx)
	if err != nil {
		return err
	}
	img, err := remote.Image(tag, remote.WithContext(ctx), remote.WithPlatform(platform))
	if err != nil {
		return fmt.Errorf("docker pull: fetching %s for %s: %w", tag, platform, err)
	}
	if log == nil {
		log = new(bytes.Buffer)
	}
	pr, pw := io.Pipe()
	go func() { pw.CloseWithError(tarball.Write(tag, img, pw)) }()
	cmd := exec.CommandContext(ctx, d.bin(), "load")
	cmd.Stdin, cmd.Stdout, cmd.Stderr = pr, log, log
	err = cmd.Run()
	pr.Close() // unblocks the writer if docker load stopped reading
	if err != nil {
		return fmt.Errorf("docker load %s: %w: %s", tag, err, LastLines(log.String(), 5))
	}
	return nil
}

// serverPlatform is the platform of the Docker daemon's own machine, which
// may differ from this one's (an amd64 VM on Apple silicon, say).
func (d *Docker) serverPlatform(ctx context.Context) (v1.Platform, error) {
	var out bytes.Buffer
	if err := d.run(ctx, &out, "version", "--format", "{{.Server.Os}}/{{.Server.Arch}}"); err != nil {
		return v1.Platform{}, err
	}
	p, err := v1.ParsePlatform(strings.TrimSpace(out.String()))
	if err != nil {
		return v1.Platform{}, fmt.Errorf("docker version: %w", err)
	}
	return *p, nil
}
