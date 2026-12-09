package dataproc

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	pb "cloud.google.com/go/dataproc/v2/apiv1/dataprocpb"
	"github.com/6cclab/stackyard/pkg/containers"
	"github.com/6cclab/stackyard/pkg/local"
)

const sparkImage = "apache/spark:4.0.2-scala2.13-java17-python3-ubuntu"
const connectorSHA256 = "8810bae84a665a7bc70699eaaab1b3026fae6c397aef62f3fb3731a64307783d"
const connectorVersion = "3.1.10"
const connectorJar = "gcs-connector-" + connectorVersion + "-shaded.jar"
const connectorURL = "https://repo.maven.apache.org/maven2/com/google/cloud/bigdataoss/gcs-connector/" + connectorVersion + "/" + connectorJar
const mountedJar = "/opt/spark/jars/" + connectorJar

type DockerRuntime struct {
	docker             *containers.Docker
	storage            Storage
	stateKey, endpoint string
	assets             sync.Mutex
}

// NewDockerRuntime configures the endpoint as seen from Spark containers.
func NewDockerRuntime(docker *containers.Docker, storage Storage, stateDir, storageEndpoint string) *DockerRuntime {
	return &DockerRuntime{docker: docker, storage: storage, stateKey: local.StateKey(stateDir), endpoint: strings.TrimRight(storageEndpoint, "/") + "/"}
}

func (r *DockerRuntime) clusterName(id string) string {
	return "dataproc-" + r.stateKey + "-" + strings.ReplaceAll(id, "-", "")
}
func (r *DockerRuntime) labels() map[string]string {
	return map[string]string{containers.LabelState: r.stateKey, containers.LabelKind: "dataproc"}
}

func (r *DockerRuntime) connector(ctx context.Context) (string, error) {
	r.assets.Lock()
	defer r.assets.Unlock()
	cache, err := os.UserCacheDir()
	if err != nil {
		return "", err
	}
	dir := filepath.Join(cache, "gcp-local", "dataproc")
	dest := filepath.Join(dir, connectorJar)
	if _, err := os.Stat(dest); err == nil {
		return dest, nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, connectorURL, nil)
	if err != nil {
		return "", err
	}
	client := http.Client{Timeout: 2 * time.Minute}
	res, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return "", fmt.Errorf("download Cloud Storage connector: %s", res.Status)
	}
	f, err := os.CreateTemp(dir, "connector-*.jar")
	if err != nil {
		return "", err
	}
	defer os.Remove(f.Name())
	hash := sha256.New()
	_, copyErr := io.Copy(io.MultiWriter(f, hash), res.Body)
	if err := errors.Join(copyErr, f.Close()); err != nil {
		return "", err
	}
	if got := fmt.Sprintf("%x", hash.Sum(nil)); got != connectorSHA256 {
		return "", fmt.Errorf("unexpected SHA-256 for %s: %s", connectorJar, got)
	}
	if err := os.Chmod(f.Name(), 0o644); err != nil {
		return "", err
	}
	return dest, os.Rename(f.Name(), dest)
}

func (r *DockerRuntime) base(ctx context.Context, name, project string) (containers.Container, error) {
	var output bytes.Buffer
	if err := r.docker.Pull(ctx, sparkImage, &output); err != nil {
		return containers.Container{}, fmt.Errorf("prepare Spark image: %w: %s", err, containers.LastLines(output.String(), 5))
	}
	jar, err := r.connector(ctx)
	if err != nil {
		return containers.Container{}, err
	}
	return containers.Container{
		Image: sparkImage, Name: name, Labels: r.labels(), Mounts: map[string]string{jar: mountedJar + ":ro"},
		Env: map[string]string{"SPARK_LOCAL_HOSTNAME": name, "PYSPARK_PYTHON": "python3", "SPARK_NO_DAEMONIZE": "1",
			"SPARK_LOCAL_DIRS": "/tmp/spark", "SPARK_WORKER_DIR": "/tmp/spark-worker"},
		User: "0",
	}, nil
}

func (r *DockerRuntime) defaults(project string) map[string]string {
	return map[string]string{
		"spark.hadoop.fs.gs.impl":                    "com.google.cloud.hadoop.fs.gcs.GoogleHadoopFileSystem",
		"spark.hadoop.fs.AbstractFileSystem.gs.impl": "com.google.cloud.hadoop.fs.gcs.GoogleHadoopFS",
		"spark.hadoop.fs.gs.auth.type":               "UNAUTHENTICATED",
		"spark.hadoop.fs.gs.storage.root.url":        r.endpoint,
		"spark.hadoop.fs.gs.max.requests.per.batch":  "1",
		"spark.hadoop.fs.gs.project.id":              project,
		"spark.executor.memory":                      "512m",
		"spark.driver.memory":                        "512m",
		"spark.cores.max":                            "2",
		"spark.sql.shuffle.partitions":               "2",
	}
}

func writeDefaults(dir string, props map[string]string) error {
	var data strings.Builder
	for _, key := range containers.SortedKeys(props) {
		if strings.ContainsAny(key, " \t\r\n") || strings.ContainsAny(props[key], "\r\n") {
			return fmt.Errorf("invalid Spark property %q", key)
		}
		fmt.Fprintf(&data, "%s %s\n", key, props[key])
	}
	return os.WriteFile(filepath.Join(dir, "spark-defaults.conf"), []byte(data.String()), 0o644)
}

func (r *DockerRuntime) clusterDefaults(c *pb.Cluster) map[string]string {
	props := r.defaults(c.ProjectId)
	for key, value := range c.GetConfig().GetSoftwareConfig().GetProperties() {
		if property, ok := strings.CutPrefix(key, "spark:"); ok {
			props[property] = value
		}
	}
	return props
}

func (r *DockerRuntime) stage(dir, uri string, index int) (string, error) {
	bucket, object, err := gsPath(uri)
	if err != nil {
		return "", err
	}
	data, _, err := r.storage.ReadObject(bucket, object, 0)
	if err != nil {
		return "", fmt.Errorf("read %s: %w", uri, err)
	}
	defer data.Close()
	folder := strconv.Itoa(index)
	if err := os.MkdirAll(filepath.Join(dir, folder), 0o755); err != nil {
		return "", err
	}
	file := path.Base(object)
	if file == "." || file == ".." || file == "/" {
		return "", fmt.Errorf("invalid artifact filename in %q", uri)
	}
	dest := path.Join(folder, file)
	f, err := os.Create(filepath.Join(dir, filepath.FromSlash(dest)))
	if err != nil {
		return "", err
	}
	_, copyErr := io.Copy(f, data)
	return "/dataproc/" + dest, errors.Join(copyErr, f.Close())
}

func (r *DockerRuntime) node(ctx context.Context, c *pb.Cluster, cluster, name string, master, single bool) (string, error) {
	container, err := r.base(ctx, name, c.ProjectId)
	if err != nil {
		return "", err
	}
	dir, err := os.MkdirTemp("", "gcp-local-dataproc-node-")
	if err != nil {
		return "", err
	}
	// Docker keeps the bind mounts for the lifetime of the node. An in-container
	// copy makes the temporary host files unnecessary once the UI responds.
	defer os.RemoveAll(dir)
	if err := writeDefaults(dir, r.clusterDefaults(c)); err != nil {
		return "", err
	}
	container.Network = cluster
	container.Labels["gcp-local.dataproc-cluster"] = cluster
	container.Mounts[dir] = "/dataproc:ro"
	container.Env["SPARK_MASTER_HOST"] = cluster + "-master"
	container.Env["SPARK_WORKER_CORES"] = "2"
	container.Env["SPARK_WORKER_MEMORY"] = "1g"
	container.Command = []string{"/bin/bash", "-ec"}
	var script strings.Builder
	script.WriteString("mkdir -p /opt/spark/conf\ncp /dataproc/spark-defaults.conf /opt/spark/conf/spark-defaults.conf\n")
	var scripts []string
	for i, action := range c.Config.GetInitializationActions() {
		file, err := r.stage(dir, action.GetExecutableFile(), i)
		if err != nil {
			return "", err
		}
		seconds := action.GetExecutionTimeout().AsDuration().Seconds()
		if seconds <= 0 {
			seconds = (10 * time.Minute).Seconds()
		}
		scripts = append(scripts, strconv.FormatFloat(seconds, 'f', -1, 64)+"s", file)
		script.WriteString("timeout \"$1\" /bin/bash \"$2\"\nshift 2\n")
	}
	if master {
		container.Port = "8080"
		if single {
			script.WriteString("/opt/spark/bin/spark-class org.apache.spark.deploy.master.Master --host \"$SPARK_MASTER_HOST\" &\n")
			script.WriteString("/opt/spark/bin/spark-class org.apache.spark.deploy.worker.Worker spark://\"$SPARK_MASTER_HOST\":7077 &\nwait -n\n")
		} else {
			script.WriteString("exec /opt/spark/bin/spark-class org.apache.spark.deploy.master.Master --host \"$SPARK_MASTER_HOST\"\n")
		}
	} else {
		container.Port = "8081"
		script.WriteString("exec /opt/spark/bin/spark-class org.apache.spark.deploy.worker.Worker spark://\"$SPARK_MASTER_HOST\":7077\n")
	}
	container.Args = append([]string{script.String(), "dataproc"}, scripts...)
	addr, err := r.docker.Start(ctx, container)
	if err != nil {
		return "", err
	}
	if err := waitUI(ctx, addr, 0); err != nil {
		return "", fmt.Errorf("Spark node %s: %w", name, err)
	}
	return addr, nil
}

func waitUI(ctx context.Context, addr string, workers int) error {
	ctx, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()
	client := &http.Client{Timeout: time.Second}
	ticker := time.NewTicker(200 * time.Millisecond)
	defer ticker.Stop()
	for {
		url := "http://" + addr + "/"
		if workers > 0 {
			url += "json/"
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
		if err != nil {
			return err
		}
		if res, err := client.Do(req); err == nil {
			ready := res.StatusCode == http.StatusOK
			if ready && workers > 0 {
				var result struct {
					AliveWorkers int `json:"aliveworkers"`
				}
				ready = json.NewDecoder(res.Body).Decode(&result) == nil && result.AliveWorkers >= workers
			}
			res.Body.Close()
			if ready {
				return nil
			}
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("waiting for the Spark UI on %s: %w", addr, ctx.Err())
		case <-ticker.C:
		}
	}
}

func (r *DockerRuntime) Start(ctx context.Context, c *pb.Cluster, workers int) (err error) {
	name := r.clusterName(c.ClusterUuid)
	if err = r.docker.EnsureNetwork(ctx, name, r.labels()); err != nil {
		return err
	}
	defer func() {
		if err != nil {
			stop, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			err = errors.Join(err, r.Stop(stop, c.ClusterUuid))
		}
	}()
	addr, err := r.node(ctx, c, name, name+"-master", true, workers == 0)
	if err != nil {
		return err
	}
	for i := 0; i < workers; i++ {
		if _, err = r.node(ctx, c, name, workerName(name, i), false, false); err != nil {
			return err
		}
	}
	return waitUI(ctx, addr, max(1, workers))
}

func workerName(cluster string, index int) string { return cluster + "-worker-" + strconv.Itoa(index) }

func (r *DockerRuntime) Resize(ctx context.Context, c *pb.Cluster, from, to int) error {
	if from == 0 || to == 0 {
		if err := r.Stop(ctx, c.ClusterUuid); err != nil {
			return err
		}
		return r.Start(ctx, c, to)
	}
	name := r.clusterName(c.ClusterUuid)
	for i := to; i < from; i++ {
		if err := r.docker.Stop(ctx, workerName(name, i)); err != nil {
			return err
		}
	}
	for i := from; i < to; i++ {
		if _, err := r.node(ctx, c, name, workerName(name, i), false, false); err != nil {
			return err
		}
	}
	addr, err := r.docker.HostPort(ctx, name+"-master", "8080")
	if err != nil {
		return err
	}
	return waitUI(ctx, addr, to)
}

func (r *DockerRuntime) Stop(ctx context.Context, id string) error {
	name := r.clusterName(id)
	labels := r.labels()
	labels["gcp-local.dataproc-cluster"] = name
	if err := r.docker.StopAll(ctx, labels); err != nil {
		return err
	}
	return r.docker.RemoveNetwork(ctx, name)
}

type sparkExecution struct {
	docker    *containers.Docker
	container containers.Container
	dir       string
}

func (e *sparkExecution) Close() { _ = os.RemoveAll(e.dir) }

func (e *sparkExecution) Run(ctx context.Context, output io.Writer) error {
	code, err := e.docker.Run(ctx, e.container, output)
	if err != nil {
		return err
	}
	if code != 0 {
		return fmt.Errorf("Spark exited with status %d. See driver output for details.", code)
	}
	return nil
}

func (r *DockerRuntime) Prepare(ctx context.Context, project, id string, c *pb.Cluster, w Workload) (Execution, error) {
	name := r.clusterName(id) + "-driver"
	container, err := r.base(ctx, name, c.GetProjectId())
	if err != nil {
		return nil, err
	}
	dir, err := os.MkdirTemp("", "gcp-local-dataproc-driver-")
	if err != nil {
		return nil, err
	}
	execution := &sparkExecution{docker: r.docker, dir: dir}
	if err := r.prepareExecution(project, c, w, container, execution); err != nil {
		execution.Close()
		return nil, err
	}
	return execution, nil
}

func (r *DockerRuntime) prepareExecution(project string, c *pb.Cluster, w Workload, container containers.Container, e *sparkExecution) error {
	index := 0
	stage := func(uri string) (string, error) {
		if !strings.HasPrefix(uri, "gs://") {
			return uri, nil
		}
		uri, alias, _ := strings.Cut(uri, "#")
		file, err := r.stage(e.dir, uri, index)
		index++
		if alias != "" {
			file += "#" + alias
		}
		return file, err
	}
	var err error
	if w.Main, err = stage(w.Main); err != nil {
		return err
	}
	for _, files := range []*[]string{&w.PyFiles, &w.Jars, &w.Files, &w.Archives} {
		staged := make([]string, len(*files))
		for i, uri := range *files {
			staged[i], err = stage(uri)
			if err != nil {
				return err
			}
		}
		*files = staged
	}
	master := "local[2]"
	container.Env["SPARK_LOCAL_HOSTNAME"] = "localhost"
	props := r.defaults(project)
	if c != nil {
		cluster := r.clusterName(c.ClusterUuid)
		container.Network = cluster
		container.Env["SPARK_LOCAL_HOSTNAME"] = container.Name
		container.Labels["gcp-local.dataproc-cluster"] = cluster
		master = "spark://" + cluster + "-master:7077"
		props = r.clusterDefaults(c)
		props["spark.driver.host"] = container.Name
		props["spark.driver.bindAddress"] = "0.0.0.0"
	}
	if err := writeDefaults(e.dir, props); err != nil {
		return err
	}
	container.Mounts[e.dir] = "/dataproc:ro"
	container.Env["SPARK_CONF_DIR"] = "/dataproc"
	command := sparkCommand(w, master, nil)
	container.Command, container.Args = command[:1], command[1:]
	e.container = container
	return nil
}
