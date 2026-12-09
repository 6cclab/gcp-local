package ecs

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/6cclab/stackyard/pkg/aws/awslocal"
	"github.com/6cclab/stackyard/pkg/aws/protocol"
	"github.com/6cclab/stackyard/pkg/containers"
)

const namespaceImage = "alpine:latest"

// Reserve a loopback port in the task namespace. AWS SDKs require a
// loopback or recognized link-local address for cleartext credentials URLs.
func credentialsPort(def document) string {
	used := map[int]bool{}
	for _, container := range def.objects("containerDefinitions") {
		for _, mapping := range container.objects("portMappings") {
			used[mapping.num("containerPort")] = true
		}
	}
	port := 51679
	for used[port] {
		port++
		if port > 65535 {
			port = 1024
		}
	}
	return strconv.Itoa(port)
}

func (s *Service) namespaceArgs(task *taskRecord) []string {
	endpoint, err := url.Parse(dockerEndpoint(s.endpoint()))
	if err != nil || endpoint.Hostname() == "" || taskRole(task, "taskRoleArn") == "" {
		return []string{"sleep", "infinity"}
	}
	port := endpoint.Port()
	if port == "" {
		port = "80"
	}
	return []string{"nc", "-lk", "-s", "127.0.0.1", "-p", credentialsPort(task.Definition),
		"-e", "nc", endpoint.Hostname(), port}
}

func (s *Service) taskName(task *taskRecord) string {
	return "aws-local-ecs-" + s.stateKey + "-" + resourceName(task.Data.str("taskArn"))
}

func (s *Service) endpoint() string {
	if s.opts.Endpoint != nil {
		return s.opts.Endpoint()
	}
	return ""
}

func dockerEndpoint(endpoint string) string {
	u, err := url.Parse(endpoint)
	if err != nil || u.Host == "" {
		return ""
	}
	u.Host = "host.docker.internal"
	if original, _ := url.Parse(endpoint); original.Port() != "" {
		u.Host = net.JoinHostPort(u.Host, original.Port())
	}
	return strings.TrimRight(u.String(), "/")
}

func (s *Service) activate(ctx context.Context, c protocol.Caller, task *taskRecord, now time.Time) (bool, error) {
	managed, _ := s.opts.Runtime.(containers.TaskRuntime)
	labels := map[string]string{containers.LabelState: s.stateKey, containers.LabelKind: "ecs"}
	owner := s.taskName(task)
	if task.Runtime && managed != nil {
		if !task.NetworkStarted {
			if err := managed.CreateTaskNetwork(ctx, owner, labels); err != nil {
				return false, err
			}
			task.NetworkStarted = true
		}
		if !task.OwnerStarted {
			if err := managed.Pull(ctx, namespaceImage, &bytes.Buffer{}); err != nil {
				return false, err
			}
			ports, err := taskPorts(task.Definition)
			if err != nil {
				return false, err
			}
			spec := containers.TaskContainer{Container: containers.Container{
				Image: namespaceImage, Name: owner, Network: owner, Labels: labels, Args: s.namespaceArgs(task),
			}, Ports: ports}
			if err := startRetained(ctx, managed, spec); err != nil {
				return false, err
			}
			task.OwnerStarted = true
			if task.Definition.str("networkMode") == "awsvpc" {
				if runtime, ok := managed.(interface {
					TaskIP(context.Context, string) (string, error)
				}); ok {
					ip, err := runtime.TaskIP(ctx, owner)
					if err != nil {
						return false, err
					}
					setTaskAddress(task, ip)
				}
			}
		}
	}

	defs := task.Definition.objects("containerDefinitions")
	for {
		progress := false
		for _, def := range defs {
			name := def.str("name")
			if task.Started[name] {
				continue
			}
			ready, err := dependenciesReady(task, def, task.Runtime && managed != nil)
			if err != nil {
				return false, err
			}
			if !ready {
				continue
			}
			if task.Runtime {
				if err := s.startContainer(ctx, c, task, def, labels); err != nil {
					return false, err
				}
			}
			task.Started[name] = true
			container := taskContainer(task, name)
			container["lastStatus"] = "RUNNING"
			if (!task.Runtime || managed == nil) && def.obj("healthCheck") != nil {
				container["healthStatus"] = "HEALTHY"
			}
			progress = true
		}
		if len(task.Started) == len(defs) {
			return true, nil
		}
		if !progress {
			if started, ok := task.Data["pullStartedAt"].(float64); ok && timestamp(now)-started >= 300 {
				return false, errors.New("Container dependencies did not become ready before the startup timeout.")
			}
			return false, nil
		}
	}
}

func dependenciesReady(task *taskRecord, def document, observed bool) (bool, error) {
	for _, dep := range def.objects("dependsOn") {
		name := dep.str("containerName")
		if !task.Started[name] {
			return false, nil
		}
		if !observed {
			continue
		}
		target := taskContainer(task, name)
		done := target.str("lastStatus") == "STOPPED"
		switch dep.str("condition") {
		case "COMPLETE":
			if !done {
				return false, nil
			}
		case "SUCCESS":
			if !done {
				return false, nil
			}
			if target.num("exitCode") != 0 {
				return false, fmt.Errorf("Container dependency %s exited unsuccessfully.", name)
			}
		case "HEALTHY":
			if done {
				return false, fmt.Errorf("Container dependency %s stopped before becoming healthy.", name)
			}
			if target.str("healthStatus") != "HEALTHY" {
				return false, nil
			}
		}
	}
	return true, nil
}

func taskContainer(task *taskRecord, name string) document {
	for _, container := range task.Data.objects("containers") {
		if container.str("name") == name {
			return container
		}
	}
	return nil
}

func taskPorts(def document) ([]containers.PublishedPort, error) {
	ports := []containers.PublishedPort{}
	seen := map[string]string{}
	for _, container := range def.objects("containerDefinitions") {
		for _, mapping := range container.objects("portMappings") {
			port := portSpec(mapping)
			host := ""
			if number := mapping.num("hostPort"); number > 0 {
				host = strconv.Itoa(number)
			}
			if previous, ok := seen[port]; ok {
				if previous != host {
					return nil, fmt.Errorf("Conflicting host port mappings for %s.", port)
				}
				continue
			}
			seen[port] = host
			ports = append(ports, containers.PublishedPort{ContainerPort: port, HostPort: host})
		}
	}
	return ports, nil
}

func portSpec(mapping document) string {
	return strconv.Itoa(mapping.num("containerPort")) + "/" + fallback(mapping.str("protocol"), "tcp")
}

func startRetained(ctx context.Context, runtime containers.TaskRuntime, spec containers.TaskContainer) error {
	if _, err := runtime.InspectTaskContainer(ctx, spec.Name); err == nil {
		return nil
	}
	return runtime.StartTaskContainer(ctx, spec)
}

func (s *Service) startContainer(ctx context.Context, c protocol.Caller, task *taskRecord, def document, labels map[string]string) error {
	name := def.str("name")
	executionCaller, err := s.executionCaller(ctx, c, task)
	if err != nil {
		return fmt.Errorf("Could not assume the task execution role: %w", err)
	}
	spec, err := s.containerSpec(ctx, executionCaller, task, def, labels)
	if err != nil {
		return err
	}
	image, repository := ecrImage(spec.Image, s.endpoint())
	var output bytes.Buffer
	if repository != "" {
		if image == "" {
			return errors.New("The local ECR registry endpoint is unavailable.")
		}
		if err := s.authorize(ctx, executionCaller, "ecr:GetAuthorizationToken", "*"); err != nil {
			return err
		}
		for _, action := range []string{"ecr:BatchGetImage", "ecr:GetDownloadUrlForLayer", "ecr:BatchCheckLayerAvailability"} {
			if err := s.authorize(ctx, executionCaller, action, repository); err != nil {
				return err
			}
		}
	}
	spec.Image = image
	if err := s.pull(ctx, spec.Image, repository != "", &output); err != nil {
		return fmt.Errorf("CannotPullContainerError: %w", err)
	}
	if err := s.prepareLogs(ctx, executionCaller, task, def); err != nil {
		return fmt.Errorf("Could not initialize the awslogs log driver: %w", err)
	}
	if runtime, ok := s.opts.Runtime.(containers.TaskRuntime); ok {
		owner := s.taskName(task)
		spec.Network = "container:" + owner
		if err := startRetained(ctx, runtime, containers.TaskContainer{Container: spec, Health: healthCheck(def)}); err != nil {
			return err
		}
		container := taskContainer(task, name)
		bindings := []document{}
		for _, mapping := range def.objects("portMappings") {
			addr, err := runtime.HostPort(ctx, owner, portSpec(mapping))
			if err != nil {
				continue
			}
			_, port, err := net.SplitHostPort(addr)
			if err != nil {
				continue
			}
			hostPort, _ := strconv.Atoi(port)
			bindings = append(bindings, document{"bindIP": "127.0.0.1", "containerPort": mapping.num("containerPort"),
				"hostPort": hostPort, "protocol": fallback(mapping.str("protocol"), "tcp")})
		}
		container["networkBindings"] = bindings
		return nil
	}
	address, err := s.opts.Runtime.Start(ctx, spec)
	if err != nil {
		return err
	}
	host, port, err := net.SplitHostPort(address)
	if err != nil {
		return nil
	}
	hostPort, err := strconv.Atoi(port)
	if err != nil {
		return nil
	}
	var bindings []document
	for _, mapping := range def.objects("portMappings") {
		bindings = append(bindings, document{"bindIP": host, "containerPort": mapping.num("containerPort"), "hostPort": hostPort,
			"protocol": fallback(mapping.str("protocol"), "tcp")})
	}
	taskContainer(task, name)["networkBindings"] = bindings
	return nil
}

func (s *Service) pull(ctx context.Context, image string, registry bool, output *bytes.Buffer) error {
	if registry {
		if runtime, ok := s.opts.Runtime.(interface {
			PullRegistry(context.Context, string, *bytes.Buffer) error
		}); ok {
			return runtime.PullRegistry(ctx, image, output)
		}
	}
	return s.opts.Runtime.Pull(ctx, image, output)
}

var ecrHost = regexp.MustCompile(`^([0-9]{12})\.dkr\.ecr\.([a-z0-9-]+)\.amazonaws\.com(?:\.cn)?$`)

func ecrImage(image, endpoint string) (string, string) {
	host, path, _ := strings.Cut(image, "/")
	matches := ecrHost.FindStringSubmatch(host)
	if len(matches) == 0 {
		return image, ""
	}
	repo, _, _ := strings.Cut(path, "@")
	repo, _, _ = strings.Cut(repo, ":")
	arn := "arn:aws:ecr:" + matches[2] + ":" + matches[1] + ":repository/" + repo
	if u, err := url.Parse(endpoint); err == nil && u.Port() != "" {
		return net.JoinHostPort("localhost", u.Port()) + "/" + matches[1] + "/" + matches[2] + "/" + path, arn
	}
	return "", arn
}

func (s *Service) containerSpec(ctx context.Context, c protocol.Caller, task *taskRecord, def document, labels map[string]string) (containers.Container, error) {
	env := map[string]string{}
	override := document{}
	for _, item := range task.Data.obj("overrides").objects("containerOverrides") {
		if item.str("name") == def.str("name") {
			override = item
			break
		}
	}
	for _, entry := range append(def.objects("environment"), override.objects("environment")...) {
		env[entry.str("name")] = entry.str("value")
	}
	for _, entry := range def.objects("secrets") {
		value, err := s.secret(ctx, c, entry.str("valueFrom"))
		if err != nil {
			return containers.Container{}, fmt.Errorf("Could not resolve secret for %s: %w", entry.str("name"), err)
		}
		env[entry.str("name")] = value
	}
	env["AWS_REGION"], env["AWS_DEFAULT_REGION"] = c.Region, c.Region
	env["AWS_EC2_METADATA_DISABLED"] = "true"
	endpoint := dockerEndpoint(s.endpoint())
	if endpoint != "" {
		env["AWS_ENDPOINT_URL"] = endpoint
		if taskRole(task, "taskRoleArn") != "" {
			delete(env, "AWS_CONTAINER_CREDENTIALS_RELATIVE_URI")
			credentialEndpoint := endpoint
			if _, ok := s.opts.Runtime.(containers.TaskRuntime); ok {
				credentialEndpoint = "http://127.0.0.1:" + credentialsPort(task.Definition)
			}
			env["AWS_CONTAINER_CREDENTIALS_FULL_URI"] = credentialEndpoint + CredentialsPath + c.Account + "/" + c.Region + "/" + task.CredentialToken
		}
	}
	command := def.strings("command")
	if _, ok := override["command"]; ok {
		command = override.strings("command")
	}
	mounts := map[string]string{}
	for _, mount := range def.objects("mountPoints") {
		name := mount.str("sourceVolume")
		source := s.taskName(task) + "-" + name
		for _, volume := range task.Definition.objects("volumes") {
			if volume.str("name") == name {
				source = fallback(volume.obj("host").str("sourcePath"), source)
				break
			}
		}
		target := mount.str("containerPath")
		if mount.flag("readOnly") {
			target += ":ro"
		}
		mounts[source] = target
	}
	return containers.Container{Image: def.str("image"), Name: s.taskName(task) + "-" + def.str("name"), Env: env,
		Labels: labels, Unpublished: true, Command: def.strings("entryPoint"), Args: command, Mounts: mounts, User: def.str("user")}, nil
}

func healthCheck(def document) *containers.HealthCheck {
	health := def.obj("healthCheck")
	command := health.strings("command")
	if len(command) < 2 {
		return nil
	}
	script := strings.Join(command[1:], " ")
	if command[0] == "CMD" {
		words := []string{}
		for _, word := range command[1:] {
			words = append(words, "'"+strings.ReplaceAll(word, "'", "'\"'\"'")+"'")
		}
		script = strings.Join(words, " ")
	}
	seconds := func(key string, defaultValue int) string {
		n := health.num(key)
		if _, ok := health[key]; !ok {
			n = defaultValue
		}
		return fmt.Sprintf("%ds", n)
	}
	retries := health.num("retries")
	if retries == 0 {
		retries = 3
	}
	return &containers.HealthCheck{Command: script, Interval: seconds("interval", 30), Timeout: seconds("timeout", 5),
		StartPeriod: seconds("startPeriod", 0), Retries: retries}
}

func (s *Service) observeContainers(ctx context.Context, c protocol.Caller, task *taskRecord, now time.Time) {
	runtime, ok := s.opts.Runtime.(containers.TaskRuntime)
	if !ok || !slices.Contains([]string{"ACTIVATING", "RUNNING", "DEACTIVATING"}, task.Data.str("lastStatus")) {
		return
	}
	health := "UNKNOWN"
	hasHealth, allHealthy, unhealthy := false, true, false
	for _, def := range task.Definition.objects("containerDefinitions") {
		name := def.str("name")
		if !task.Started[name] {
			continue
		}
		container := taskContainer(task, name)
		dockerName := s.taskName(task) + "-" + name
		state, err := runtime.InspectTaskContainer(ctx, dockerName)
		s.collectLogs(ctx, c, task, def, now)
		if err != nil {
			if !strings.Contains(err.Error(), "No such") {
				continue
			}
			container["reason"] = "Container was removed."
		}
		containerHealth := "UNKNOWN"
		switch state.Health {
		case "healthy":
			containerHealth = "HEALTHY"
		case "unhealthy":
			containerHealth = "UNHEALTHY"
		}
		container["healthStatus"] = containerHealth
		if !state.Running {
			container["lastStatus"] = "STOPPED"
			if err == nil {
				container["exitCode"] = state.ExitCode
			}
			if def.flag("essential") {
				code, reason := "EssentialContainerExited", "Essential container in task exited"
				if task.Data.str("lastStatus") == "ACTIVATING" {
					code, reason = "TaskFailedToStart", "Essential container exited before the task started"
				}
				task.requestStop(code, reason, now)
			}
		}
		if def.flag("essential") && def.obj("healthCheck") != nil {
			hasHealth = true
			allHealthy = allHealthy && containerHealth == "HEALTHY"
			unhealthy = unhealthy || containerHealth == "UNHEALTHY"
		}
	}
	if hasHealth && allHealthy {
		health = "HEALTHY"
	}
	if unhealthy {
		health = "UNHEALTHY"
	}
	task.Data["healthStatus"] = health
}

func (s *Service) stopContainers(ctx context.Context, c protocol.Caller, task *taskRecord, now time.Time) error {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	if task.Runtime {
		for _, def := range slices.Backward(task.Definition.objects("containerDefinitions")) {
			name := def.str("name")
			if !task.Started[name] {
				continue
			}
			dockerName := s.taskName(task) + "-" + name
			if runtime, ok := s.opts.Runtime.(containers.TaskRuntime); ok {
				state, err := runtime.InspectTaskContainer(ctx, dockerName)
				if err == nil && state.Running {
					if err := runtime.StopTaskContainer(ctx, dockerName); err != nil {
						return err
					}
					state, err = runtime.InspectTaskContainer(ctx, dockerName)
				}
				if err == nil {
					taskContainer(task, name)["exitCode"] = state.ExitCode
				}
				s.collectLogs(ctx, c, task, def, now)
			}
			if err := s.opts.Runtime.Stop(ctx, dockerName); err != nil {
				return err
			}
		}
	}
	for _, container := range task.Data.objects("containers") {
		container["lastStatus"] = "STOPPED"
	}
	return nil
}

func (s *Service) cleanupTask(ctx context.Context, task *taskRecord) error {
	runtime, ok := s.opts.Runtime.(containers.TaskRuntime)
	if !ok || !task.Runtime {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	name := s.taskName(task)
	if task.OwnerStarted {
		if err := runtime.Stop(ctx, name); err != nil {
			return err
		}
		task.OwnerStarted = false
	}
	if task.NetworkStarted {
		if err := runtime.RemoveTaskNetwork(ctx, name); err != nil {
			return err
		}
		task.NetworkStarted = false
	}
	for _, volume := range task.Definition.objects("volumes") {
		if volume.obj("host").str("sourcePath") == "" {
			if err := runtime.RemoveVolume(ctx, name+"-"+volume.str("name")); err != nil {
				return err
			}
		}
	}
	return nil
}

func (s *Service) authorize(ctx context.Context, c protocol.Caller, action, resource string) error {
	if s.opts.Authorize == nil {
		return nil
	}
	return s.opts.Authorize(ctx, c, action, resource)
}

func (s *Service) executionCaller(ctx context.Context, c protocol.Caller, task *taskRecord) (protocol.Caller, error) {
	role := taskRole(task, "executionRoleArn")
	if role == "" {
		return c, nil
	}
	creds, err := s.issueRole(ctx, c, role, task.Data.str("taskArn"))
	if err != nil {
		return c, err
	}
	parts, err := awslocal.ParseARN(role)
	if err != nil {
		return c, err
	}
	c.Account, c.AccessKey = parts.Account, creds.AccessKeyID
	c.Arn = "arn:aws:sts::" + parts.Account + ":assumed-role/" + resourceName(role) + "/aws-local"
	return c, nil
}

func (s *Service) issueRole(ctx context.Context, c protocol.Caller, role, task string) (RoleCredentials, error) {
	if s.opts.IssueRole == nil {
		return RoleCredentials{}, errors.New("Task role credentials are unavailable.")
	}
	return s.opts.IssueRole(ctx, c, role, task)
}

func (s *Service) CredentialsHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		parts := strings.Split(strings.TrimPrefix(r.URL.Path, CredentialsPath), "/")
		if len(parts) != 3 || !awslocal.ValidAccount(parts[0]) || !awslocal.ValidRegion(parts[1]) ||
			len(parts[2]) != 32 {
			http.NotFound(w, r)
			return
		}
		c := protocol.Caller{Account: parts[0], Region: parts[1]}
		role, task := s.credentialRole(c, parts[2])
		if role == "" {
			http.NotFound(w, r)
			return
		}
		creds, err := s.issueRole(r.Context(), c, role, task)
		if err != nil {
			http.Error(w, "Could not issue task role credentials", http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		json.NewEncoder(w).Encode(struct {
			RoleCredentials
			RoleArn string
		}{RoleCredentials: creds, RoleArn: role})
	})
}

func (s *Service) credentialRole(c protocol.Caller, token string) (string, string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return "", ""
	}
	db, err := s.dbs.For(c.Account)
	if err != nil {
		return "", ""
	}
	state, _, err := load(db, c.Region)
	if err != nil {
		return "", ""
	}
	for _, task := range state.Tasks {
		if task.CredentialToken == token && task.Data.str("desiredStatus") == "RUNNING" {
			return taskRole(task, "taskRoleArn"), task.Data.str("taskArn")
		}
	}
	return "", ""
}

func (s *Service) call(ctx context.Context, c protocol.Caller, service, operation string, in document) (document, error) {
	if s.opts.Call == nil {
		return nil, fmt.Errorf("%s is unavailable", service)
	}
	body, err := json.Marshal(in)
	if err != nil {
		return nil, err
	}
	data, err := s.opts.Call(ctx, c, service, operation, body)
	if err != nil {
		return nil, err
	}
	var out document
	err = json.Unmarshal(data, &out)
	return out, err
}

func (s *Service) secret(ctx context.Context, c protocol.Caller, ref string) (string, error) {
	if strings.Contains(ref, ":secretsmanager:") {
		pieces := strings.SplitN(ref, ":", 10)
		secretID := strings.Join(pieces[:min(7, len(pieces))], ":")
		req := document{"SecretId": secretID}
		if len(pieces) > 8 && pieces[8] != "" {
			req["VersionStage"] = pieces[8]
		}
		if len(pieces) > 9 && pieces[9] != "" {
			req["VersionId"] = pieces[9]
		}
		out, err := s.call(ctx, c, "secretsmanager", "GetSecretValue", req)
		if err != nil {
			return "", err
		}
		value := out.str("SecretString")
		if len(pieces) > 7 && pieces[7] != "" {
			var fields map[string]string
			if err := json.Unmarshal([]byte(value), &fields); err != nil {
				return "", err
			}
			value, ok := fields[pieces[7]]
			if !ok {
				return "", errors.New("Secret JSON key does not exist.")
			}
			return value, nil
		}
		return value, nil
	}
	if parsed, err := awslocal.ParseARN(ref); err == nil && parsed.Service == "ssm" {
		if parsed.Account != c.Account {
			return "", errors.New("Cross-account SSM parameters are unavailable.")
		}
		c.Region = parsed.Region
	}
	out, err := s.call(ctx, c, "ssm", "GetParameter", document{"Name": ref, "WithDecryption": true})
	if err != nil {
		return "", err
	}
	return out.obj("Parameter").str("Value"), nil
}

func logTarget(task *taskRecord, def document) (document, string, string) {
	config := def.obj("logConfiguration")
	options := config.obj("options")
	if config.str("logDriver") != "awslogs" {
		return nil, "", ""
	}
	return options, options.str("awslogs-group"), fallback(options.str("awslogs-stream-prefix"), "ecs") + "/" + def.str("name") + "/" + resourceName(task.Data.str("taskArn"))
}

func (s *Service) prepareLogs(ctx context.Context, c protocol.Caller, task *taskRecord, def document) error {
	options, group, stream := logTarget(task, def)
	if options == nil {
		return nil
	}
	c.Region = fallback(options.str("awslogs-region"), c.Region)
	if options.str("awslogs-create-group") == "true" {
		if _, err := s.call(ctx, c, "logs", "CreateLogGroup", document{"logGroupName": group}); err != nil && protocol.AsError(err).Code != "ResourceAlreadyExistsException" {
			return err
		}
	}
	_, err := s.call(ctx, c, "logs", "CreateLogStream", document{"logGroupName": group, "logStreamName": stream})
	if err != nil && protocol.AsError(err).Code == "ResourceAlreadyExistsException" {
		return nil
	}
	return err
}

func (s *Service) collectLogs(ctx context.Context, c protocol.Caller, task *taskRecord, def document, now time.Time) {
	options, group, stream := logTarget(task, def)
	if options == nil {
		return
	}
	runtime, ok := s.opts.Runtime.(containers.TaskRuntime)
	if !ok {
		return
	}
	name := def.str("name")
	data, err := runtime.TaskContainerLogs(ctx, s.taskName(task)+"-"+name)
	offset := task.LogOffsets[name]
	if err != nil || len(data) <= offset {
		return
	}
	c, err = s.executionCaller(ctx, c, task)
	if err != nil {
		return
	}
	c.Region = fallback(options.str("awslogs-region"), c.Region)
	for batch := range slices.Chunk(bytes.SplitAfter(data[offset:], []byte("\n")), 100) {
		events := []document{}
		consumed := 0
		for _, line := range batch {
			consumed += len(line)
			if len(line) == 0 {
				continue
			}
			message := bytes.TrimSuffix(line, []byte("\n"))
			// CloudWatch limits the size of a single event.
			for part := range slices.Chunk(message, 8*1024) {
				events = append(events, document{"timestamp": now.UnixMilli(), "message": string(part)})
			}
		}
		if len(events) > 0 {
			for chunk := range slices.Chunk(events, 100) {
				if _, err := s.call(ctx, c, "logs", "PutLogEvents", document{"logGroupName": group, "logStreamName": stream, "logEvents": chunk}); err != nil {
					return
				}
			}
		}
		task.LogOffsets[name] += consumed
	}
}
