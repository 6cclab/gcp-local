package compute

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"cloud.google.com/go/compute/apiv1/computepb"
	"google.golang.org/genproto/googleapis/api/monitoredres"
	"google.golang.org/protobuf/proto"

	"gcp-local/pkg/containers"
	"gcp-local/pkg/gcp/gcplocal"
	"gcp-local/pkg/gcp/iamcheck"
	"gcp-local/pkg/gcp/logging"
	"gcp-local/pkg/local"
)

// VMRuntime runs the containers used by VM instances.
type VMRuntime interface {
	Start(context.Context, containers.Container) (string, error)
	Stop(context.Context, string) error
}

// VMOptions wires Compute VMs to local services. A nil runtime simulates
// instance states without starting containers.
type VMOptions struct {
	Runtime    VMRuntime
	Logs       logging.Writer
	Tokens     *iamcheck.Tokens
	Account    func(string) (string, bool)
	ReadObject func(string, string, int64) (io.ReadCloser, int64, error)
	// MetadataListen is the interface on which to expose per-VM metadata.
	MetadataListen string
	// Random supplies a value in [0, n) for managed instance names.
	Random func(n int) int
}

const vmKind = "compute-vm"

type vmContainer struct {
	name       string
	startupDir string
	metadata   atomic.Pointer[computepb.Instance]
	server     *http.Server
	guestMu    sync.Mutex
	guest      map[string]string
}

type vmSerial struct {
	mu    sync.Mutex
	start int64
	data  []byte
}

const vmSerialLimit = 1 << 20

func (s *vmSerial) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(p) >= vmSerialLimit {
		s.start += int64(len(s.data) + len(p) - vmSerialLimit)
		s.data = append(s.data[:0], p[len(p)-vmSerialLimit:]...)
		return len(p), nil
	}
	if trim := len(s.data) + len(p) - vmSerialLimit; trim > 0 {
		copy(s.data, s.data[trim:])
		s.data = s.data[:len(s.data)-trim]
		s.start += int64(trim)
	}
	s.data = append(s.data, p...)
	return len(p), nil
}

func (s *vmSerial) read(start int64) (string, int64, int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	next := s.start + int64(len(s.data))
	start = min(max(start, s.start), next)
	return strings.ToValidUTF8(string(s.data[start-s.start:]), "\uFFFD"), start, next
}

type vmLogWriter struct {
	io.Writer
	log io.WriteCloser
}

func (w vmLogWriter) Close() error { return w.log.Close() }

func defaultVMAccount(project string) string {
	return gcplocal.ProjectNumber(project) + "-compute@developer.gserviceaccount.com"
}

func (s *Service) serialLocked(link string) *vmSerial {
	if s.vm.serial[link] == nil {
		s.vm.serial[link] = &vmSerial{}
	}
	return s.vm.serial[link]
}

func metadataValue(vm *computepb.Instance, key string) string {
	for _, item := range vm.GetMetadata().GetItems() {
		if item.GetKey() == key {
			return item.GetValue()
		}
	}
	return ""
}

// The startup directory is a read-only bind mount. It keeps scripts out of
// Docker's config and supports scripts larger than an individual argument.
const vmStartupMount = "/run/gcp-local/startup:ro"

func (s *Service) vmStartupScripts(project string, vm *computepb.Instance, serial io.Writer) (string, error) {
	inline := metadataValue(vm, "startup-script")
	source := metadataValue(vm, "startup-script-url")
	if inline == "" && source == "" {
		return "", nil
	}
	root, err := filepath.Abs(gcplocal.ProjectDir(s.stateDir, project))
	if err != nil {
		return "", err
	}
	dir, err := os.MkdirTemp(root, ".vm-startup-")
	if err != nil {
		return "", err
	}
	if inline != "" {
		if err := os.WriteFile(filepath.Join(dir, "10-startup-script"), []byte(inline), 0o700); err != nil {
			os.RemoveAll(dir)
			return "", err
		}
	}
	if source != "" {
		if err := s.copyVMStartupObject(filepath.Join(dir, "20-startup-script-url"), source); err != nil {
			fmt.Fprintln(serial, err)
		}
	}
	return dir, nil
}

func (s *Service) copyVMStartupObject(path, source string) error {
	u, err := url.Parse(source)
	if err != nil || u.Host == "" || u.Path == "" || u.Scheme != "gs" {
		return fmt.Errorf("startup-script-url must be a gs:// URL: %q", source)
	}
	if s.opts.VM.ReadObject == nil {
		return errors.New("startup-script-url requires local Cloud Storage")
	}
	object, _, err := s.opts.VM.ReadObject(u.Host, strings.TrimPrefix(u.Path, "/"), 0)
	if err != nil {
		return fmt.Errorf("read startup script: %w", err)
	}
	defer object.Close()
	file, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0o700)
	if err != nil {
		return err
	}
	_, copyErr := io.Copy(file, object)
	if err := errors.Join(copyErr, file.Close()); err != nil {
		os.Remove(path)
		return err
	}
	return nil
}

const vmEntrypoint = `
for script in /run/gcp-local/startup/*; do
    if [ -x "$script" ]; then
        "$script"
        result=$?
        if [ "$result" -ne 0 ]; then
            echo "${script##*/} exited with status $result" >&2
        fi
    fi
done
exec sleep infinity
`

func (s *Service) vmDockerName(id uint64) string {
	return fmt.Sprintf("gcp-local-vm-%s-%x", local.StateKey(s.stateDir), id)
}

func (s *Service) vmVolumeName(disk *computepb.Disk) string {
	return fmt.Sprintf("gcp-local-vm-disk-%s-%x", local.StateKey(s.stateDir), disk.GetId())
}

func (s *Service) vmLabels(project string) map[string]string {
	return map[string]string{containers.LabelState: local.StateKey(s.stateDir), containers.LabelKind: vmKind, "gcp-local.project": project}
}

func (s *Service) startVMContainerLocked(project string, vm *computepb.Instance) error {
	if s.opts.VM.Runtime == nil || s.vm.running[vm.GetSelfLink()] != nil {
		return nil
	}
	var boot *computepb.Disk
	for _, attach := range vm.Disks {
		if attach.GetBoot() {
			_, disk, err := s.diskReferenceLocked(project, "", attach.GetSource())
			if err != nil {
				return err
			}
			boot = disk
			break
		}
	}
	if boot == nil {
		return errors.New("the instance needs a boot disk")
	}
	image, err := s.artifactImageLocked(project, boot.GetId())
	if err != nil {
		return err
	}
	if image == "" {
		image = "debian:12" // a blank disk has no image mapping
	}
	serial := s.serialLocked(vm.GetSelfLink())
	startupDir, err := s.vmStartupScripts(project, vm, serial)
	if err != nil {
		return err
	}
	defer func() {
		if startupDir != "" {
			os.RemoveAll(startupDir)
		}
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	host := s.opts.VM.MetadataListen
	if host == "" {
		host = "127.0.0.1"
		if docker, ok := s.opts.VM.Runtime.(*containers.Docker); ok && runtime.GOOS == "linux" {
			host, err = docker.BridgeGateway(ctx)
			if err != nil {
				return err
			}
		}
	}
	listener, err := net.Listen("tcp", net.JoinHostPort(host, "0"))
	if err != nil {
		return err
	}
	defer func() {
		if listener != nil {
			listener.Close()
		}
	}()
	port := listener.Addr().(*net.TCPAddr).Port
	container := &vmContainer{name: s.vmDockerName(vm.GetId()), startupDir: startupDir, guest: map[string]string{}}
	link := vm.GetSelfLink()
	container.metadata.Store(proto.CloneOf(vm))
	container.server = &http.Server{
		Handler:           s.vmMetadata(project, container),
		ReadHeaderTimeout: 5 * time.Second,
	}
	volume := s.vmVolumeName(boot)
	labels := s.vmLabels(project)
	if creator, ok := s.opts.VM.Runtime.(interface {
		CreateVolume(context.Context, string, map[string]string) error
	}); ok {
		if err := creator.CreateVolume(ctx, volume, labels); err != nil {
			return err
		}
	}
	output := func(stream string) io.Writer {
		if s.opts.VM.Logs == nil {
			return serial
		}
		writer := logging.LogOutputWriter(s.opts.VM.Logs, s.opts.Now, logging.Source{
			Project: project,
			Resource: &monitoredres.MonitoredResource{Type: "gce_instance", Labels: map[string]string{
				"project_id": project, "instance_id": strconv.FormatUint(vm.GetId(), 10), "zone": resourceName(vm.GetZone()),
			}},
		}, "serialconsole.googleapis.com/serial_port_1_"+stream)
		return vmLogWriter{io.MultiWriter(serial, writer), writer}
	}
	mounts := map[string]string{volume: "/mnt/disks/boot"}
	if startupDir != "" {
		mounts[startupDir] = vmStartupMount
	}
	args := containers.Container{
		Name: container.name, Image: image, Unpublished: true,
		Command: []string{"/bin/sh", "-c", vmEntrypoint}, User: "0:0",
		Labels: labels, Mounts: mounts,
		Env: map[string]string{
			"GCE_METADATA_HOST": net.JoinHostPort("host.docker.internal", strconv.Itoa(port)),
		},
		Stdout: output("stdout"), Stderr: output("stderr"),
	}
	// Serve metadata before Docker launches the startup scripts.
	go container.server.Serve(listener)
	listener = nil
	if _, err := s.opts.VM.Runtime.Start(ctx, args); err != nil {
		container.server.Close()
		return err
	}
	s.vm.running[link] = container
	startupDir = ""
	return nil
}

func (s *Service) stopVMContainerLocked(link string) error {
	container := s.vm.running[link]
	if container == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if err := s.opts.VM.Runtime.Stop(ctx, container.name); err != nil {
		return err
	}
	container.server.Close()
	if container.startupDir != "" {
		if err := os.RemoveAll(container.startupDir); err != nil {
			log.Printf("remove Compute startup scripts: %v", err)
		}
	}
	delete(s.vm.running, link)
	return nil
}

func (s *Service) removeVMVolume(disk *computepb.Disk) {
	if remover, ok := s.opts.VM.Runtime.(interface {
		RemoveVolume(context.Context, string) error
	}); ok {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		if err := remover.RemoveVolume(ctx, s.vmVolumeName(disk)); err != nil {
			log.Printf("remove Compute disk volume: %v", err)
		}
	}
}

func (s *Service) closeVMs() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.vm.closed = true
	for link, container := range s.vm.running {
		if err := s.stopVMContainerLocked(link); err != nil {
			container.server.Close()
			log.Printf("stop Compute instance container: %v", err)
		}
	}
}

// Tick advances persisted VM states using the injected clock.
func (s *Service) Tick() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.vm.closed {
		return nil
	}
	now := s.opts.Now()
	var errs []error
	for project := range s.vm.projects {
		db, err := s.db(project)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		instances, err := s.vm.instances.listLocked(db, "")
		if err != nil {
			errs = append(errs, err)
			continue
		}
		for _, vm := range instances {
			if err := s.tickInstanceLocked(project, vm, now); err != nil {
				errs = append(errs, err)
			}
		}
	}
	return errors.Join(errs...)
}

func (s *Service) tickInstanceLocked(project string, vm *computepb.Instance, now time.Time) error {
	db, err := s.db(project)
	if err != nil {
		return err
	}
	scope := zoneScope(resourceName(vm.GetZone()))
	var nanos int64
	var operation string
	if err := db.QueryRow(`SELECT since, operation FROM compute_vm_lifecycle WHERE scope = ? AND name = ?`, scope, vm.GetName()).Scan(&nanos, &operation); err != nil {
		return err
	}
	previous := vm.GetStatus()
	next, since := advanceVM(previous, time.Unix(0, nanos), now)
	if next == vmRunning {
		if err := s.startVMContainerLocked(project, vm); err != nil {
			fmt.Fprintln(s.serialLocked(vm.GetSelfLink()), err)
			vm.StatusMessage = proto.String(err.Error())
			next, since = vmTerminated, now
		} else if previous != vmRunning {
			vm.LastStartTimestamp = proto.String(now.Format(timeFormat))
		}
	}
	if next == previous {
		return nil
	}
	if next == vmTerminated {
		vm.LastStopTimestamp = proto.String(now.Format(timeFormat))
	} else if next == vmSuspended {
		vm.LastSuspendedTimestamp = proto.String(now.Format(timeFormat))
	}
	vm.Status = proto.String(next)
	_, err = runVMTransaction(db, func(tx *sql.Tx) (*computepb.Operation, error) {
		if err := s.vm.instances.save(tx, scope, vm); err != nil {
			return nil, err
		}
		if _, err := tx.Exec(`UPDATE compute_vm_lifecycle SET since = ? WHERE scope = ? AND name = ?`, since.UnixNano(), scope, vm.GetName()); err != nil {
			return nil, err
		}
		if next == nextVMStatus(next) {
			var code string
			if vm.GetStatusMessage() != "" {
				code = "INTERNAL_ERROR"
			}
			return nil, s.finishVMOperationLocked(tx, project, scope, operation, vm.GetName(), code, vm.GetStatusMessage())
		}
		return nil, nil
	})
	return err
}
