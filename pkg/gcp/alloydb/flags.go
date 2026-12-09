package alloydb

import (
	"cloud.google.com/go/alloydb/apiv1/alloydbpb"
	"context"
	"fmt"
	"google.golang.org/protobuf/types/known/wrapperspb"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/6cclab/stackyard/pkg/containers"
	"github.com/6cclab/stackyard/pkg/gcp/postgres"
)

func flagArgs(values map[string]string) ([]string, error) {
	supported := map[string]postgres.IntegerFlag{}
	for _, f := range postgres.IntegerFlags() {
		supported[f.Name] = f
	}
	var args []string
	for _, name := range containers.SortedKeys(values) {
		flag, ok := supported[name]
		if !ok {
			return nil, status.Errorf(codes.InvalidArgument, "Unsupported database flag %q.", name)
		}
		value := values[name]
		number, scale := value, int64(1)
		if name == "work_mem" {
			for _, unit := range []struct {
				name   string
				factor int64
			}{{"kB", 1}, {"MB", 1024}, {"GB", 1024 * 1024}} {
				if n, ok := strings.CutSuffix(value, unit.name); ok {
					number, scale = strings.TrimSpace(n), unit.factor
					break
				}
			}
		}
		n, err := strconv.ParseInt(number, 10, 64)
		if err != nil || n < flag.Min/scale || n > flag.Max/scale || n*scale < flag.Min {
			return nil, status.Errorf(codes.InvalidArgument, "Invalid value %q for database flag %q.", value, name)
		}
		args = append(args, "-c", name+"="+value)
	}
	return args, nil
}

func (s *Service) ListSupportedDatabaseFlags(_ context.Context, req *alloydbpb.ListSupportedDatabaseFlagsRequest) (*alloydbpb.ListSupportedDatabaseFlagsResponse, error) {
	if _, _, err := regionOf(req.GetParent()); err != nil {
		return nil, err
	}
	out := &alloydbpb.ListSupportedDatabaseFlagsResponse{}
	if scope := req.GetScope(); scope != 0 && scope != alloydbpb.SupportedDatabaseFlag_DATABASE {
		return out, nil
	}
	var supported []alloydbpb.DatabaseVersion
	for _, v := range versions {
		supported = append(supported, v.Version)
	}
	for _, f := range postgres.IntegerFlags() {
		out.SupportedDatabaseFlags = append(out.SupportedDatabaseFlags, &alloydbpb.SupportedDatabaseFlag{
			Name:     req.GetParent() + "/flags/" + f.Name,
			FlagName: f.Name, RequiresDbRestart: f.Restart, SupportedDbVersions: supported,
			ValueType: alloydbpb.SupportedDatabaseFlag_INTEGER, Scope: alloydbpb.SupportedDatabaseFlag_DATABASE,
			Restrictions: &alloydbpb.SupportedDatabaseFlag_IntegerRestrictions_{
				IntegerRestrictions: &alloydbpb.SupportedDatabaseFlag_IntegerRestrictions{
					MinValue: wrapperspb.Int64(f.Min), MaxValue: wrapperspb.Int64(f.Max),
				},
			},
		})
	}
	return out, nil
}

const flagConfigPath = "/alloydb-settings/flags.conf"

func (s *Service) writeFlags(n clusterName, values map[string]string) error {
	// Old instances can carry flags from the API before flags were applied.
	// Keep their API values while writing just the supported settings.
	var args []string
	for _, key := range containers.SortedKeys(values) {
		if setting, err := flagArgs(map[string]string{key: values[key]}); err == nil {
			args = append(args, setting...)
		}
	}
	dir := filepath.Join(s.clusterDir(n), "settings")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	file, err := os.CreateTemp(dir, "flags-")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	defer file.Close()
	if err := file.Chmod(0o644); err != nil {
		return err
	}
	for i := 1; i < len(args); i += 2 {
		key, value, _ := strings.Cut(args[i], "=")
		if _, err := fmt.Fprintf(file, "%s = %s\n", key, quoteLiteral(value)); err != nil {
			return err
		}
	}
	if err := file.Close(); err != nil {
		return err
	}
	return os.Rename(file.Name(), filepath.Join(dir, "flags.conf"))
}

func (s *Service) reloadFlags(ctx context.Context, n clusterName, inst *alloydbpb.Instance) error {
	nodes := []clusterName{n}
	if inst.InstanceType == alloydbpb.Instance_READ_POOL {
		nodes = make([]clusterName, inst.GetReadPoolConfig().GetNodeCount())
		for i := range nodes {
			nodes[i] = poolNode(n, inst.Uid, i)
		}
	}
	for _, node := range nodes {
		if err := s.writeFlags(node, inst.GetDatabaseFlags()); err != nil {
			return err
		}
		if _, real := s.opts.Runtime.(postgres.StreamRuntime); real {
			args := postgres.Command(localAdmin, "psql", "-X", "-v", "ON_ERROR_STOP=1", "-d", "postgres", "-c", "SELECT pg_reload_conf()")
			if err := postgres.Exec(ctx, s.opts.Runtime, s.containerName(node), nil, io.Discard, args...); err != nil {
				return err
			}
		}
	}
	return nil
}
