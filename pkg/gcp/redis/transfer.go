package redis

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"cloud.google.com/go/longrunning/autogen/longrunningpb"
	"cloud.google.com/go/redis/apiv1/redispb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	"github.com/6cclab/stackyard/pkg/gcp/storage"
)

type ObjectStore interface {
	ReadObject(bucket, name string, generation int64) (io.ReadCloser, int64, error)
	WriteObject(bucket, name, contentType string, r io.Reader) error
}

func (s *Service) ExportInstance(_ context.Context, r *redispb.ExportInstanceRequest) (*longrunningpb.Operation, error) {
	return s.transfer(r.GetName(), r.GetOutputConfig().GetGcsDestination().GetUri(), false)
}

func (s *Service) ImportInstance(_ context.Context, r *redispb.ImportInstanceRequest) (*longrunningpb.Operation, error) {
	return s.transfer(r.GetName(), r.GetInputConfig().GetGcsSource().GetUri(), true)
}

func (s *Service) transfer(name, uri string, load bool) (*longrunningpb.Operation, error) {
	n, err := parseInstanceName(name)
	if err != nil {
		return nil, err
	}
	path, gs := strings.CutPrefix(uri, "gs://")
	bucket, object, found := strings.Cut(path, "/")
	if !gs || bucket == "" || object == "" || !found {
		return nil, status.Error(codes.InvalidArgument, "Specify a Cloud Storage URI in the form gs://bucket/object.")
	}
	if s.opts.Storage == nil {
		return nil, status.Error(codes.FailedPrecondition, "Cloud Storage is disabled.")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	inst, auth, err := s.loadLocked(n)
	if err != nil {
		return nil, err
	}
	if inst.State != redispb.Instance_READY {
		return nil, status.Error(codes.FailedPrecondition, "The instance must be READY.")
	}
	db, err := s.db(n.Project)
	if err != nil {
		return nil, err
	}
	verb := "export"
	inst.State = redispb.Instance_UPDATING
	if load {
		verb = "import"
		inst.State = redispb.Instance_IMPORTING
	}
	op, err := s.newOpLocked(db, n, verb)
	if err != nil {
		return nil, err
	}
	if err := saveLocked(db, inst, auth); err != nil {
		return nil, err
	}
	runOp := cloneOperation(op)
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		var err error
		if load {
			err = s.importRDB(n, inst, auth, bucket, object)
		} else {
			err = s.exportRDB(n, inst, auth, bucket, object)
		}
		s.completeWork(n, runOp, inst, auth, err)
	}()
	return op, nil
}

func cloneOperation(op *longrunningpb.Operation) *longrunningpb.Operation {
	return proto.Clone(op).(*longrunningpb.Operation)
}

func (s *Service) completeWork(n instanceName, op *longrunningpb.Operation, inst *redispb.Instance, auth string, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	db, dbErr := s.db(n.Project)
	if dbErr != nil {
		return
	}
	if inst.State != redispb.Instance_REPAIRING {
		inst.State, inst.StatusMessage = redispb.Instance_READY, ""
	}
	if saveErr := saveLocked(db, inst, auth); saveErr != nil {
		s.failOpLocked(db, op, codes.Internal, "%v", saveErr)
		return
	}
	if err == nil {
		s.endOp(op)
		s.FinishLocked(db, op, inst, nil)
	} else {
		code := status.Code(err)
		if errors.Is(err, storage.ErrNotFound) {
			code = codes.NotFound
		} else if code == codes.Unknown {
			code = codes.FailedPrecondition
		}
		s.failOpLocked(db, op, code, "%v", err)
	}
}

func (s *Service) exportRDB(n instanceName, inst *redispb.Instance, auth, bucket, object string) error {
	ctx, cancel := context.WithTimeout(s.ctx, s.opts.ReadyTimeout)
	defer cancel()
	do := func(args ...string) (string, error) {
		return s.client(inst).Do(ctx, serverAddr(inst), auth, args...)
	}
	if _, err := do("BGSAVE"); err != nil {
		return err
	}
	tick := time.NewTicker(s.opts.PollInterval)
	defer tick.Stop()
	for {
		info, err := do("INFO", "persistence")
		if err != nil {
			return err
		}
		values := infoValues(info)
		if values["rdb_bgsave_in_progress"] == "0" {
			if values["rdb_last_bgsave_status"] != "ok" {
				return fmt.Errorf("Redis could not write its RDB snapshot")
			}
			break
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-tick.C:
		}
	}
	file, err := os.Open(filepath.Join(s.primaryDir(n, inst), "dump.rdb"))
	if err != nil {
		return err
	}
	defer file.Close()
	return s.opts.Storage.WriteObject(bucket, object, "application/octet-stream", file)
}

func (s *Service) importRDB(n instanceName, inst *redispb.Instance, auth, bucket, object string) error {
	src, _, err := s.opts.Storage.ReadObject(bucket, object, 0)
	if err != nil {
		return err
	}
	defer src.Close()
	dir := s.primaryDir(n, inst)
	stage, err := os.CreateTemp(dir, ".import-*")
	if err != nil {
		return err
	}
	defer os.Remove(stage.Name())
	_, copyErr := io.Copy(stage, src)
	if err := errors.Join(copyErr, stage.Close()); err != nil {
		return err
	}
	if err := checkRDB(stage.Name(), inst.RedisVersion); err != nil {
		return status.Error(codes.InvalidArgument, err.Error())
	}
	if _, err := s.client(inst).Do(s.ctx, serverAddr(inst), auth, "SAVE"); err != nil {
		return err
	}
	dump := filepath.Join(dir, "dump.rdb")
	backup := dump + ".pre-import"
	if err := os.Link(dump, backup); err != nil {
		return err
	}
	if top := s.getTopology(n); top != nil {
		top.write.route()
		if top.read != nil {
			top.read.route()
		}
	}
	// Keep the backup through a crash. Recovery restores it if import stopped mid-flight.
	if err := s.stopNodes(s.ctx, n); err != nil {
		return s.restoreImport(n, inst, auth, backup, dump, err)
	}
	if err := os.Rename(stage.Name(), dump); err != nil {
		return s.restoreImport(n, inst, auth, backup, dump, err)
	}
	if _, err := s.launch(s.ctx, n, inst, auth); err != nil {
		return s.restoreImport(n, inst, auth, backup, dump, err)
	}
	return os.Remove(backup)
}

func (s *Service) restoreImport(n instanceName, inst *redispb.Instance, auth, backup, dump string, cause error) error {
	err := os.Rename(backup, dump)
	if err == nil {
		// When dump and backup still refer to the same inode, rename leaves both names.
		if cleanup := os.Remove(backup); cleanup != nil && !os.IsNotExist(cleanup) {
			err = cleanup
		}
	}
	if err == nil {
		_, err = s.launch(s.ctx, n, inst, auth)
	}
	if err != nil {
		inst.State, inst.StatusMessage = redispb.Instance_REPAIRING, err.Error()
	}
	return errors.Join(cause, err)
}

// RDB format versions can be shared across Redis releases. When the RDB
// records its producer version, check that too.
func rdbCompatible(format int, producer, target string) bool {
	i := versionIndex(target)
	maxFormats := []int{7, 8, 9, 9, 10, 11}
	if i < 0 || i >= len(maxFormats) || format < 1 || format > maxFormats[i] {
		return false
	}
	if producer == "" {
		return true
	}
	pair := func(v string) int {
		p := strings.Split(v, ".")
		if len(p) < 2 {
			return -1
		}
		major, e1 := strconv.Atoi(p[0])
		minor, e2 := strconv.Atoi(p[1])
		if e1 != nil || e2 != nil || major < 0 || major > 100 || minor < 0 || minor >= 100 {
			return -1
		}
		return major*100 + minor
	}
	source, destination := pair(producer), pair(versions[i].Tag)
	if target == "REDIS_6_X" {
		destination = 699
	}
	return source >= 0 && source <= destination
}

func checkRDB(path, target string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	r := bufio.NewReader(f)
	var header [9]byte
	if _, err := io.ReadFull(r, header[:]); err != nil || string(header[:5]) != "REDIS" {
		return fmt.Errorf("The object is not a Redis RDB file.")
	}
	format, err := strconv.Atoi(string(header[5:]))
	if err != nil {
		return fmt.Errorf("Invalid RDB format version.")
	}
	var producer string
	// Redis writes AUX redis-ver first, encoded as two short strings.
	if prefix, _ := r.Peek(12); len(prefix) == 12 && string(prefix[:11]) == "\xfa\x09redis-ver" && prefix[11] < 64 {
		r.Discard(12)
		v := make([]byte, prefix[11])
		if _, err := io.ReadFull(r, v); err != nil {
			return err
		}
		producer = string(v)
	}
	if !rdbCompatible(format, producer, target) {
		return fmt.Errorf("The RDB was created by a newer Redis version than %s.", target)
	}
	return nil
}
