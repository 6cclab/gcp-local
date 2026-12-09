package spanner

import (
	"context"
	"strings"

	"cloud.google.com/go/longrunning/autogen/longrunningpb"
	"cloud.google.com/go/spanner/admin/instance/apiv1/instancepb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/fieldmaskpb"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/6cclab/stackyard/pkg/gcp/gcplocal"
	"github.com/6cclab/stackyard/pkg/gcp/secretmanager"
)

var regionalConfigs = []string{
	"asia-east1", "asia-northeast1", "asia-southeast1", "australia-southeast1",
	"europe-west1", "europe-west2", "europe-west3", "us-central1", "us-east1", "us-east4", "us-west1",
}

var multiConfigs = []struct {
	id, display, primary, secondary, witness string
	readOnly                                 []string
}{
	{"nam3", "United States", "us-east4", "us-east1", "us-central1", nil},
	{"nam6", "United States", "us-central1", "us-east1", "us-central2", []string{"us-west1", "us-west2"}},
	{"eur3", "Europe", "europe-west1", "europe-west4", "europe-north1", nil},
}

func instanceConfigs(project string) []*instancepb.InstanceConfig {
	prefix := "projects/" + project + "/instanceConfigs/"
	var configs []*instancepb.InstanceConfig
	for _, region := range regionalConfigs {
		configs = append(configs, &instancepb.InstanceConfig{
			Name: prefix + "regional-" + region, DisplayName: region, ConfigType: instancepb.InstanceConfig_GOOGLE_MANAGED,
			Replicas: []*instancepb.ReplicaInfo{
				{Location: region, Type: instancepb.ReplicaInfo_READ_WRITE, DefaultLeaderLocation: true},
				{Location: region, Type: instancepb.ReplicaInfo_READ_WRITE, DefaultLeaderLocation: true},
				{Location: region, Type: instancepb.ReplicaInfo_READ_WRITE, DefaultLeaderLocation: true},
			},
			LeaderOptions: []string{region},
		})
	}
	for _, c := range multiConfigs {
		config := &instancepb.InstanceConfig{
			Name: prefix + c.id, DisplayName: c.display, ConfigType: instancepb.InstanceConfig_GOOGLE_MANAGED,
			Replicas: []*instancepb.ReplicaInfo{
				{Location: c.primary, Type: instancepb.ReplicaInfo_READ_WRITE, DefaultLeaderLocation: true},
				{Location: c.primary, Type: instancepb.ReplicaInfo_READ_WRITE, DefaultLeaderLocation: true},
				{Location: c.secondary, Type: instancepb.ReplicaInfo_READ_WRITE},
				{Location: c.secondary, Type: instancepb.ReplicaInfo_READ_WRITE},
				{Location: c.witness, Type: instancepb.ReplicaInfo_WITNESS},
			},
			LeaderOptions: []string{c.primary, c.secondary},
		}
		for _, location := range c.readOnly {
			config.Replicas = append(config.Replicas, &instancepb.ReplicaInfo{Location: location, Type: instancepb.ReplicaInfo_READ_ONLY})
		}
		configs = append(configs, config)
	}
	return append(configs, &instancepb.InstanceConfig{Name: prefix + "emulator-config", DisplayName: "Emulator"})
}

func configFor(name, project string) (*instancepb.InstanceConfig, error) {
	for _, config := range instanceConfigs(project) {
		if config.Name == name {
			return config, nil
		}
	}
	return nil, status.Errorf(codes.NotFound, "Instance configuration %s not found.", name)
}

func (a *instanceAdmin) ListInstanceConfigs(_ context.Context, r *instancepb.ListInstanceConfigsRequest) (*instancepb.ListInstanceConfigsResponse, error) {
	project := projectOf(r.GetParent())
	if project == "" || r.GetParent() != "projects/"+project {
		return nil, status.Error(codes.InvalidArgument, "Invalid project name.")
	}
	db, err := a.s.projectDB(project)
	if err != nil {
		return nil, err
	}
	custom, err := gcplocal.ListRecords(db, r.Parent+"/instanceConfigs/", func() *instancepb.InstanceConfig { return &instancepb.InstanceConfig{} })
	if err != nil {
		return nil, err
	}
	configs, token, err := gcplocal.Page(r.GetPageSize(), r.GetPageToken(), append(instanceConfigs(project), custom...))
	return &instancepb.ListInstanceConfigsResponse{InstanceConfigs: configs, NextPageToken: token}, err
}

func (a *instanceAdmin) GetInstanceConfig(_ context.Context, r *instancepb.GetInstanceConfigRequest) (*instancepb.InstanceConfig, error) {
	name := r.GetName()
	project := projectOf(name)
	if project != "" && strings.HasPrefix(name, "projects/"+project+"/instanceConfigs/custom-") && resourceID.MatchString(lastSegment(name)) {
		db, err := a.s.projectDB(project)
		if err != nil {
			return nil, err
		}
		spec := &instancepb.InstanceConfig{}
		return spec, gcplocal.ReadRecord(db, name, spec, nil)
	}
	return configFor(name, project)
}

func (a *instanceAdmin) CreateInstance(ctx context.Context, r *instancepb.CreateInstanceRequest) (*longrunningpb.Operation, error) {
	project := projectOf(r.GetParent())
	if project == "" || r.GetParent() != "projects/"+project || r.GetInstance() == nil {
		return nil, status.Error(codes.InvalidArgument, "An instance and project are required.")
	}
	req := proto.Clone(r).(*instancepb.CreateInstanceRequest)
	config := req.Instance.GetConfig()
	if config != "" && !strings.Contains(config, "/") {
		config = r.Parent + "/instanceConfigs/" + config
	}
	req.Instance.Config = emulatorConfig(project)
	start := timestamppb.New(a.s.opts.Now())
	op, err := a.s.instances.CreateInstance(ctx, req)
	if err != nil || op.GetError() != nil {
		return op, err
	}
	if err := a.s.record(ctx, project); err != nil {
		return nil, err
	}
	if config == "" {
		config = req.Instance.Config
	}
	name := r.Parent + "/instances/" + r.InstanceId
	a.s.snapMu.Lock()
	defer a.s.snapMu.Unlock()
	inst, err := a.s.loadInstance(name)
	if err != nil {
		return nil, err
	}
	inst.Config = config
	db, err := a.s.projectDB(project)
	if err != nil {
		return nil, err
	}
	spec, err := protojson.Marshal(inst)
	if err != nil {
		return nil, err
	}
	if _, err := db.Exec(`UPDATE spanner_instances SET spec=? WHERE name=?`, string(spec), name); err != nil {
		return nil, err
	}
	return a.s.ops.Complete(name, inst, &instancepb.CreateInstanceMetadata{
		Instance: inst, StartTime: start, EndTime: timestamppb.New(a.s.opts.Now()),
	})
}

func emulatorConfig(project string) string {
	return "projects/" + project + "/instanceConfigs/emulator-config"
}

func (a *instanceAdmin) MoveInstance(ctx context.Context, r *instancepb.MoveInstanceRequest) (*longrunningpb.Operation, error) {
	return a.updateInstance(ctx, &instancepb.UpdateInstanceRequest{
		Instance:  &instancepb.Instance{Name: r.GetName(), Config: r.GetTargetConfig()},
		FieldMask: &fieldmaskpb.FieldMask{Paths: []string{"config"}},
	}, true)
}

var instanceFilterSchema = secretmanager.Schema{
	Fields:   map[string]secretmanager.Kind{"name": secretmanager.String, "state": secretmanager.String},
	Prefixes: map[string]secretmanager.Kind{"labels.": secretmanager.String},
}

type instanceFields struct{ *instancepb.Instance }

func (i instanceFields) Field(path string) (secretmanager.Value, bool) {
	switch path {
	case "name":
		return secretmanager.Value{S: i.Name}, true
	case "state":
		return secretmanager.Value{S: i.State.String()}, true
	default:
		key, _ := strings.CutPrefix(path, "labels.")
		value, ok := i.Labels[key]
		return secretmanager.Value{S: value}, ok
	}
}
