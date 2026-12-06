package compute

import (
	"cloud.google.com/go/compute/apiv1/computepb"
	"context"
	"errors"
	"strings"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// SSHAddress returns the host address of an SSH-enabled running VM.
func (s *Service) SSHAddress(ctx context.Context, project, zone, name string) (string, error) {
	s.mu.Lock()
	vm := s.vm.running[selfLink(project, zoneScope(zone), "instances", name)]
	s.mu.Unlock()
	if vm == nil {
		return "", status.Error(codes.NotFound, "The instance container is not running.")
	}
	publisher, ok := s.opts.VM.Runtime.(interface {
		HostPort(context.Context, string, string) (string, error)
	})
	if !ok || !vmSSHEnabled(vm.metadata.Load()) {
		return "", errors.New("SSH is not enabled on this instance")
	}
	return publisher.HostPort(ctx, vm.name, "22")
}

func vmSSHEnabled(vm *computepb.Instance) bool {
	return len(vm.GetNetworkInterfaces()) > 0 && len(vm.NetworkInterfaces[0].AccessConfigs) > 0 &&
		strings.EqualFold(metadataValue(vm, vmSSHMetadata), "true") &&
		!strings.EqualFold(metadataValue(vm, "enable-oslogin"), "true")
}

const vmSSHMetadata = "gcp-local-enable-ssh"

const vmSSHStartup = `#!/bin/sh
set -eu
if ! command -v sshd >/dev/null || ! command -v curl >/dev/null; then
    if command -v apt-get >/dev/null; then
        export DEBIAN_FRONTEND=noninteractive
        apt-get update
        apt-get install -y --no-install-recommends openssh-server curl
    elif command -v apk >/dev/null; then
        apk add --no-cache openssh-server curl
    else
        echo "SSH requires openssh-server and curl in this image" >&2
        exit 1
    fi
fi
mkdir -p /run/sshd
printf '%s\n' "$GCE_METADATA_HOST" >/run/gcp-local-ssh-metadata-host
chmod 644 /run/gcp-local-ssh-metadata-host
cat >/usr/local/bin/gcp-local-authorized-keys <<'KEYS'
#!/bin/sh
host=$(cat /run/gcp-local-ssh-metadata-host)
curl -fsS --max-time 3 -H 'Metadata-Flavor: Google' "http://$host/computeMetadata/v1/instance/attributes/ssh-keys" |
  awk -v user="$1" 'index($0, user ":") == 1 { print substr($0, length(user) + 2) }'
KEYS
chmod 755 /usr/local/bin/gcp-local-authorized-keys
ssh-keygen -A
(
    while true; do
        curl -fsS --max-time 3 -H 'Metadata-Flavor: Google' "http://$GCE_METADATA_HOST/computeMetadata/v1/instance/attributes/ssh-keys" 2>/dev/null |
          cut -d: -f1 | sort -u |
          while read -r user; do
              case "$user" in
                  ""|*[!a-z0-9_-]*|[!a-z_]*) continue ;;
              esac
              if ! id "$user" >/dev/null 2>&1; then
                  if command -v useradd >/dev/null; then
                      useradd -m -s /bin/sh "$user" && passwd -d "$user" >/dev/null
                  else
                      adduser -D -s /bin/sh "$user" && passwd -d "$user" >/dev/null
                  fi
              fi
          done
        sleep 2
    done
) </dev/null &
cat >/run/gcp-local-sshd.conf <<'CONFIG'
Port 22
PermitRootLogin no
PasswordAuthentication no
KbdInteractiveAuthentication no
AuthenticationMethods publickey
AuthorizedKeysFile none
AuthorizedKeysCommand /usr/local/bin/gcp-local-authorized-keys %u
AuthorizedKeysCommandUser nobody
Subsystem sftp internal-sftp
CONFIG
/usr/sbin/sshd -f /run/gcp-local-sshd.conf
`
