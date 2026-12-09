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
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"cloud.google.com/go/compute/apiv1/computepb"
	"google.golang.org/genproto/googleapis/api/monitoredres"
	"google.golang.org/protobuf/proto"

	"github.com/6cclab/stackyard/pkg/containers"
	vmbox "github.com/6cclab/stackyard/pkg/containers/vm"
	"github.com/6cclab/stackyard/pkg/gcp/gcplocal"
	"github.com/6cclab/stackyard/pkg/gcp/iamcheck"
	"github.com/6cclab/stackyard/pkg/gcp/logging"
	"github.com/6cclab/stackyard/pkg/local"
)

// VMRuntime runs the containers used by VM instances.
type VMRuntime = vmbox.Runtime

// VMOptions wires Compute VMs to local services. A nil runtime simulates
// instance states without starting containers.
type VMOptions struct {
	Runtime    VMRuntime
	Monitoring MonitoringReader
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
const vmStartupMount = "/run/gcp-local/startup:ro"

type vmContainer struct {
	name       string
	startupDir string
	metadata   atomic.Pointer[computepb.Instance]
	server     *http.Server
	guestMu    sync.Mutex
	guest      map[string]string
	sourceIP   net.IP
	ports      sync.Map // guest port to published address
}

type vmSerial = vmbox.Console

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

func (s *Service) vmStartupScripts(project string, vm *computepb.Instance, serial io.Writer) (string, error) {
	inline := metadataValue(vm, "startup-script")
	source := metadataValue(vm, "startup-script-url")
	sshEnabled := vmSSHEnabled(vm)
	if inline == "" && source == "" && !sshEnabled {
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
	if sshEnabled {
		if err := os.WriteFile(filepath.Join(dir, "90-ssh"), []byte(vmSSHStartup), 0o700); err != nil {
			os.RemoveAll(dir)
			return "", err
		}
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
	listener, err := vmbox.ListenMetadata(ctx, s.opts.VM.Runtime, s.opts.VM.MetadataListen)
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
	labels["gcp-local.compute-instance"] = vm.GetName()
	labels["gcp-local.compute-zone"] = resourceName(vm.GetZone())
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
	ports := []string{"80", "443", "8080", "8443"}
	if vmSSHEnabled(vm) {
		ports = append(ports, "22")
	}
	for _, field := range strings.Split(metadataValue(vm, "gcp-local-publish-ports"), ",") {
		raw, proto, _ := strings.Cut(strings.TrimSpace(field), "/")
		port, err := strconv.ParseUint(raw, 10, 16)
		if err != nil || port == 0 || (proto != "" && proto != "tcp" && proto != "udp") {
			continue
		}
		value := strconv.FormatUint(port, 10)
		if proto == "udp" {
			value += "/udp"
		}
		if !slices.Contains(ports, value) {
			ports = append(ports, value)
		}
	}
	args := containers.Container{
		ExtraPorts: ports,
		Mounts:     map[string]string{},
		Name:       container.name, Image: image, Labels: labels,
		Env: map[string]string{
			"GCE_METADATA_HOST": net.JoinHostPort(vmbox.GuestHost, strconv.Itoa(port)),
		},
		Stdout: output("stdout"), Stderr: output("stderr"),
	}
	if d, ok := s.opts.VM.Runtime.(*containers.Docker); ok {
		for _, attach := range vm.Disks {
			_, disk, err := s.diskReferenceLocked(project, "", attach.GetSource())
			if err != nil {
				return err
			}
			if err := s.ensureDiskVolume(ctx, d, disk, labels); err != nil {
				return err
			}
			if !attach.GetBoot() {
				args.Mounts[s.vmVolumeName(disk)] = "/mnt/disks/" + attach.GetDeviceName()
			}
		}
	}
	// Serve metadata before Docker launches the startup scripts.
	go container.server.Serve(listener)
	listener = nil
	if err := vmbox.Start(ctx, s.opts.VM.Runtime, args, volume, startupDir, vmStartupMount); err != nil {
		container.server.Close()
		return err
	}
	if runtime, ok := s.opts.VM.Runtime.(interface {
		ContainerIP(context.Context, string, string) (string, error)
	}); ok {
		ip, _ := runtime.ContainerIP(ctx, container.name, "bridge")
		container.sourceIP = net.ParseIP(ip)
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
	if err := vmbox.Stop(ctx, s.opts.VM.Runtime, container.name); err != nil {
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
	_ = os.Remove(s.archivePath(disk.GetId()))
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if err := vmbox.RemoveVolume(ctx, s.opts.VM.Runtime, s.vmVolumeName(disk)); err != nil {
		log.Printf("remove Compute disk volume: %v", err)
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
	err := s.tickVMs()
	s.tickHealth()
	return err
}

func (s *Service) tickVMs() error {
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
			errs = append(errs, s.tickInstanceLocked(project, vm, now))
		}
		errs = append(errs, s.tickManagersLocked(db, project, now))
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
