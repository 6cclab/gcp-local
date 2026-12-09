package dataproc

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"maps"
	"strings"
	"sync"

	pb "cloud.google.com/go/dataproc/v2/apiv1/dataprocpb"
	"github.com/6cclab/stackyard/pkg/containers"
)

// Workload is the Spark invocation shared by jobs and batches.
type Workload struct {
	SQL                                  bool
	Main, Class                          string
	Queries                              []string
	Args, PyFiles, Jars, Files, Archives []string
	Properties, QueryVariables           map[string]string
}

func jobWorkload(job *pb.Job) (Workload, error) {
	switch j := job.GetTypeJob().(type) {
	case *pb.Job_PysparkJob:
		p := j.PysparkJob
		if p.GetMainPythonFileUri() == "" {
			return Workload{}, invalid("mainPythonFileUri is required.")
		}
		return Workload{Main: p.GetMainPythonFileUri(), Args: p.GetArgs(), PyFiles: p.GetPythonFileUris(), Jars: p.GetJarFileUris(), Files: p.GetFileUris(), Archives: p.GetArchiveUris(), Properties: p.GetProperties()}, nil
	case *pb.Job_SparkJob:
		p := j.SparkJob
		if p.GetMainClass() == "" && p.GetMainJarFileUri() == "" {
			return Workload{}, invalid("mainClass or mainJarFileUri is required.")
		}
		return Workload{Main: p.GetMainJarFileUri(), Class: p.GetMainClass(), Args: p.GetArgs(), Jars: p.GetJarFileUris(), Files: p.GetFileUris(), Archives: p.GetArchiveUris(), Properties: p.GetProperties()}, nil
	case *pb.Job_HiveJob:
		p := j.HiveJob
		return sqlWorkload(p.GetQueryFileUri(), p.GetQueryList().GetQueries(), p.GetScriptVariables(), p.GetJarFileUris(), p.GetProperties())
	case *pb.Job_SparkSqlJob:
		p := j.SparkSqlJob
		return sqlWorkload(p.GetQueryFileUri(), p.GetQueryList().GetQueries(), p.GetScriptVariables(), p.GetJarFileUris(), p.GetProperties())
	case nil:
		return Workload{}, invalid("Job type is required.")
	default:
		return Workload{}, invalid("Dataproc job type %s is not emulated.", job.ProtoReflect().WhichOneof(job.ProtoReflect().Descriptor().Oneofs().ByName("type_job")).JSONName())
	}
}

func sqlWorkload(file string, queries []string, variables map[string]string, jars []string, properties map[string]string) (Workload, error) {
	if file == "" && len(queries) == 0 {
		return Workload{}, invalid("queryFileUri or queryList is required.")
	}
	return Workload{SQL: true, Main: file, Queries: queries, QueryVariables: variables, Jars: jars, Properties: properties}, nil
}

func batchWorkload(batch *pb.Batch) (Workload, error) {
	j := &pb.Job{}
	switch b := batch.GetBatchConfig().(type) {
	case *pb.Batch_PysparkBatch:
		p := b.PysparkBatch
		j.TypeJob = &pb.Job_PysparkJob{PysparkJob: &pb.PySparkJob{MainPythonFileUri: p.GetMainPythonFileUri(), Args: p.GetArgs(), PythonFileUris: p.GetPythonFileUris(), JarFileUris: p.GetJarFileUris(), FileUris: p.GetFileUris(), ArchiveUris: p.GetArchiveUris()}}
	case *pb.Batch_SparkBatch:
		p := b.SparkBatch
		job := &pb.SparkJob{Args: p.GetArgs(), JarFileUris: p.GetJarFileUris(), FileUris: p.GetFileUris(), ArchiveUris: p.GetArchiveUris()}
		if p.GetMainClass() != "" {
			job.Driver = &pb.SparkJob_MainClass{MainClass: p.GetMainClass()}
		} else {
			job.Driver = &pb.SparkJob_MainJarFileUri{MainJarFileUri: p.GetMainJarFileUri()}
		}
		j.TypeJob = &pb.Job_SparkJob{SparkJob: job}
	case *pb.Batch_SparkSqlBatch:
		p := b.SparkSqlBatch
		j.TypeJob = &pb.Job_SparkSqlJob{SparkSqlJob: &pb.SparkSqlJob{Queries: &pb.SparkSqlJob_QueryFileUri{QueryFileUri: p.GetQueryFileUri()}, ScriptVariables: p.GetQueryVariables(), JarFileUris: p.GetJarFileUris()}}
	case nil:
		return Workload{}, invalid("Batch type is required.")
	default:
		return Workload{}, invalid("Dataproc batch type %s is not emulated.", batch.ProtoReflect().WhichOneof(batch.ProtoReflect().Descriptor().Oneofs().ByName("batch_config")).JSONName())
	}
	work, err := jobWorkload(j)
	work.Properties = batch.GetRuntimeConfig().GetProperties()
	return work, err
}

func sparkCommand(w Workload, master string, properties map[string]string) []string {
	program := "/opt/spark/bin/spark-submit"
	if w.SQL {
		program = "/opt/spark/bin/spark-sql"
	}
	args := []string{program, "--master", master}
	props := make(map[string]string, len(properties)+len(w.Properties))
	maps.Copy(props, properties)
	maps.Copy(props, w.Properties)
	for _, k := range containers.SortedKeys(props) {
		args = append(args, "--conf", k+"="+props[k])
	}
	for _, group := range []struct {
		flag  string
		paths []string
	}{
		{"--py-files", w.PyFiles}, {"--jars", w.Jars}, {"--files", w.Files}, {"--archives", w.Archives},
	} {
		if len(group.paths) > 0 {
			args = append(args, group.flag, strings.Join(group.paths, ","))
		}
	}
	if w.SQL {
		for _, key := range containers.SortedKeys(w.QueryVariables) {
			args = append(args, "--hivevar", key+"="+w.QueryVariables[key])
		}
		if w.Main != "" {
			return append(args, "-f", w.Main)
		}
		queries := make([]string, len(w.Queries))
		for i, query := range w.Queries {
			queries[i] = strings.TrimSuffix(strings.TrimSpace(query), ";")
		}
		return append(args, "-e", strings.Join(queries, ";\n"))
	}
	if w.Class != "" {
		args = append(args, "--class", w.Class)
	}
	main := w.Main
	if main == "" {
		main = "spark-internal"
		if len(w.Jars) > 0 {
			main = w.Jars[0]
		}
	}
	args = append(args, main)
	return append(args, w.Args...)
}

func gsPath(uri string) (string, string, error) {
	path, ok := strings.CutPrefix(uri, "gs://")
	bucket, object, split := strings.Cut(path, "/")
	if !ok || !split || bucket == "" || object == "" {
		return "", "", fmt.Errorf("invalid Cloud Storage URI %q", uri)
	}
	return bucket, object, nil
}

type driverOutput struct {
	mu             sync.Mutex
	storage        Storage
	bucket, object string
	data           bytes.Buffer
}

func (o *driverOutput) Write(p []byte) (int, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	n, _ := o.data.Write(p)
	return n, o.flush()
}

func (o *driverOutput) flush() error {
	return o.storage.WriteObject(o.bucket, o.object, "text/plain", bytes.NewReader(o.data.Bytes()))
}

func (s *Service) run(ctx context.Context, project, id string, c *pb.Cluster, w Workload, uri string, setup, running func() error) error {
	bucket, object, err := gsPath(uri)
	if err != nil {
		return err
	}
	output := &driverOutput{storage: s.opts.Storage, bucket: bucket, object: object}
	if err := output.flush(); err != nil {
		return err
	}
	exec, err := s.opts.Runtime.Prepare(ctx, project, id, c, w)
	if err != nil {
		_, _ = fmt.Fprintln(output, err)
		return err
	}
	defer exec.Close()
	if err := setup(); err != nil {
		return err
	}
	if err := running(); err != nil {
		return err
	}
	err = exec.Run(ctx, output)
	if err != nil {
		_, _ = fmt.Fprintln(output, err)
	}
	return err
}

var _ io.Writer = (*driverOutput)(nil)
