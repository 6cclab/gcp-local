package ecs

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"maps"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/6cclab/stackyard/pkg/aws/awslocal"
	"github.com/6cclab/stackyard/pkg/aws/protocol"
)

type taskRecord struct {
	DrainUntil                     time.Time
	TargetsRegistered              bool
	TargetHealthy, TargetUnhealthy bool
	// Registered maps the Cloud Map services this task is registered in, by
	// service ARN, to what was registered (see service_registries.go).
	Registered      map[string]string
	Data            document
	Definition      document
	Next            time.Time
	Runtime         bool
	NetworkStarted  bool
	OwnerStarted    bool
	Started         map[string]bool
	LogOffsets      map[string]int
	Service         string
	Deployment      string
	CredentialToken string
	ExecRequests    []document
}

type runRequest struct {
	Hash    [sha256.Size]byte
	Tasks   []string
	Expires time.Time
}

func (s *Service) registerTasks() {
	s.register("RunTask", true, s.runTask)
	s.register("StartTask", true, s.startTask)
	s.register("StopTask", true, s.stopTask)
	s.register("DescribeTasks", false, describeTasks)
	s.register("ListTasks", false, listTasks)
	s.register("ExecuteCommand", true, executeCommand)
}

func launchConfig(cluster, in, def document) (document, error) {
	out := document{}
	copyFields(out, in, "capacityProviderStrategy", "launchType", "platformVersion")
	if in.str("launchType") != "" && len(in.objects("capacityProviderStrategy")) > 0 {
		return nil, invalid("Specify a launch type or a capacity provider strategy.")
	}
	if len(out.objects("capacityProviderStrategy")) == 0 && out.str("launchType") == "" {
		copyFields(out, cluster, "defaultCapacityProviderStrategy")
		if strategy, ok := out["defaultCapacityProviderStrategy"]; ok {
			out["capacityProviderStrategy"] = strategy
			delete(out, "defaultCapacityProviderStrategy")
		}
	}
	weight, base := 0, 0
	seen := map[string]bool{}
	fargate, ec2 := false, false
	for _, provider := range out.objects("capacityProviderStrategy") {
		name := provider.str("capacityProvider")
		if !slices.Contains(cluster.strings("capacityProviders"), name) {
			return nil, invalid("The capacity provider %s is not associated with the cluster.", name)
		}
		if seen[name] || provider.num("weight") < 0 || provider.num("weight") > 1000 ||
			provider.num("base") < 0 || provider.num("base") > 100000 {
			return nil, invalid("Invalid capacity provider strategy.")
		}
		seen[name] = true
		fargate = fargate || builtinProvider(name)
		ec2 = ec2 || !builtinProvider(name)
		weight += provider.num("weight")
		if provider.num("base") > 0 {
			base++
		}
	}
	if fargate && ec2 {
		return nil, invalid("The strategy cannot mix Fargate and EC2 capacity providers.")
	}
	if len(out.objects("capacityProviderStrategy")) > 0 && (weight <= 0 || base > 1) {
		return nil, invalid("The capacity provider strategy must have a positive weight and at most one base.")
	}
	if out.str("launchType") == "" && len(out.objects("capacityProviderStrategy")) == 0 {
		out["launchType"] = "EC2"
		if slices.Contains(def.strings("requiresCompatibilities"), "FARGATE") {
			out["launchType"] = "FARGATE"
		}
	}
	if lt := out.str("launchType"); lt != "" && lt != "EC2" && lt != "FARGATE" {
		return nil, invalid("Invalid launch type.")
	}
	if (fargate || out.str("launchType") == "FARGATE") && def.str("networkMode") != "awsvpc" {
		return nil, invalid("Fargate requires task definition to have networkMode 'awsvpc'.")
	}
	return out, nil
}

func providerFor(strategy []document, index int) string {
	total := 0
	for _, provider := range strategy {
		base := provider.num("base")
		if index < base {
			return provider.str("capacityProvider")
		}
		index -= base
		total += provider.num("weight")
	}
	if total <= 0 {
		return ""
	}
	index %= total
	for _, provider := range strategy {
		index -= provider.num("weight")
		if index < 0 {
			return provider.str("capacityProvider")
		}
	}
	return ""
}

func (s *Service) runTask(c protocol.Caller, state *regionState, in document) (document, error) {
	count := 1
	if _, ok := in["count"]; ok {
		count = in.num("count")
	}
	if count < 1 || count > 10 {
		return nil, invalid("Count must be between 1 and 10.")
	}
	if err := validateRoles(c, in.obj("overrides")); err != nil {
		return nil, err
	}
	token := in.str("clientToken")
	if token == "" {
		return s.launchTasks(c, state, in, make([]string, count))
	}
	if len(token) > 64 || strings.IndexFunc(token, func(r rune) bool { return r < 33 || r > 126 }) >= 0 {
		return nil, invalid("Client token must contain at most 64 printable ASCII characters.")
	}
	cluster, err := clusterFor(state, in.str("cluster"))
	if err != nil {
		return nil, err
	}
	request := maps.Clone(in)
	request["cluster"], request["count"] = cluster.str("clusterArn"), count
	delete(request, "clientToken")
	body, err := json.Marshal(request)
	if err != nil {
		return nil, err
	}
	key, checksum := cluster.str("clusterArn")+"\x00"+token, sha256.Sum256(body)
	now := s.now()
	if previous, ok := state.RunRequests[key]; ok && now.Before(previous.Expires) {
		if previous.Hash != checksum {
			conflict := protocol.Errorf(http.StatusConflict, "ConflictException", "The client token is associated with a different request.")
			conflict.Details = map[string]any{"resourceIds": previous.Tasks}
			return nil, conflict
		}
		tasks := []document{}
		for _, arn := range previous.Tasks {
			tasks = append(tasks, state.Tasks[resourceName(arn)].Data)
		}
		return document{"tasks": tasks, "failures": []document{}}, nil
	}
	out, err := s.launchTasks(c, state, in, make([]string, count))
	if err != nil {
		return nil, err
	}
	ids := []string{}
	for _, task := range out.objects("tasks") {
		ids = append(ids, task.str("taskArn"))
	}
	state.RunRequests[key] = runRequest{Hash: checksum, Tasks: ids, Expires: now.Add(24 * time.Hour)}
	return out, nil
}

func (s *Service) startTask(c protocol.Caller, state *regionState, in document) (document, error) {
	instances := in.strings("containerInstances")
	if len(instances) < 1 || len(instances) > 10 {
		return nil, invalid("Specify between 1 and 10 container instances.")
	}
	if err := validateRoles(c, in.obj("overrides")); err != nil {
		return nil, err
	}
	in["launchType"] = "EC2"
	return s.launchTasks(c, state, in, instances)
}

func (s *Service) launchTasks(c protocol.Caller, state *regionState, in document, instances []string) (document, error) {
	cluster, err := clusterFor(state, in.str("cluster"))
	if err != nil {
		return nil, err
	}
	def, err := definitionFor(state, in.str("taskDefinition"), true)
	if err != nil {
		return nil, err
	}
	config, err := launchConfig(cluster, in, def)
	if err != nil {
		return nil, err
	}
	copyFields(config, in, "enableExecuteCommand", "group", "startedBy", "overrides", "tags", "propagateTags", "networkConfiguration")
	tasks := []document{}
	for i, instance := range instances {
		task := s.newTask(c, state, cluster, def, config, "", "", i)
		if instance != "" {
			task.Data["containerInstanceArn"] = instance
		}
		tasks = append(tasks, task.Data)
	}
	return document{"tasks": tasks, "failures": []document{}}, nil
}

func (s *Service) newTask(c protocol.Caller, state *regionState, cluster, def, config document, service, dep string, index int) *taskRecord {
	taskID := s.newID()
	taskArn := arn(c, "task/"+cluster.str("clusterName")+"/"+taskID)
	now := s.now()
	data := document{
		"taskArn": taskArn, "clusterArn": cluster.str("clusterArn"), "taskDefinitionArn": def.str("taskDefinitionArn"),
		"lastStatus": "PROVISIONING", "desiredStatus": "RUNNING", "createdAt": timestamp(now),
		"group": "family:" + def.str("family"), "healthStatus": "UNKNOWN", "version": 1,
		"enableExecuteCommand": false, "overrides": document{"containerOverrides": []document{}}, "tags": []document{},
	}
	copyFields(data, config, "group", "startedBy", "overrides", "enableExecuteCommand", "launchType", "platformVersion", "tags", "cpu", "memory")
	copyFields(data, def, "cpu", "memory")
	copyFields(data, config.obj("overrides"), "cpu", "memory")
	if provider := providerFor(config.objects("capacityProviderStrategy"), index); provider != "" {
		data["capacityProviderName"] = provider
		data["launchType"] = "EC2"
		if builtinProvider(provider) {
			data["launchType"] = "FARGATE"
		}
	}
	if data.str("launchType") == "FARGATE" {
		if data.str("platformVersion") == "" || data.str("platformVersion") == "LATEST" {
			data["platformVersion"] = "1.4.0"
		}
		data["platformFamily"] = "Linux"
	}
	if config.str("propagateTags") == "TASK_DEFINITION" {
		tags := map[string]document{}
		for _, tag := range append(def.objects("tags"), data.objects("tags")...) {
			tags[tag.str("key")] = tag
		}
		values := []document{}
		for _, key := range sortedKeys(tags) {
			values = append(values, tags[key])
		}
		data["tags"] = values
	}
	list := []document{}
	attachmentID := s.newID()
	for _, container := range def.objects("containerDefinitions") {
		item := document{
			"name": container.str("name"), "image": container.str("image"), "lastStatus": "PENDING", "healthStatus": "UNKNOWN",
			"containerArn": arn(c, "container/"+cluster.str("clusterName")+"/"+taskID+"/"+s.newID()), "taskArn": taskArn,
			"networkBindings": []document{}, "networkInterfaces": []document{},
		}
		if def.str("networkMode") == "awsvpc" {
			item["networkInterfaces"] = []document{{"attachmentId": attachmentID, "privateIpv4Address": "127.0.0.1"}}
		}
		list = append(list, item)
	}
	data["containers"] = list
	if def.str("networkMode") == "awsvpc" {
		details := []document{
			{"name": "networkInterfaceId", "value": "eni-" + taskID[:17]},
			{"name": "privateIPv4Address", "value": "127.0.0.1"},
		}
		if subnets := config.obj("networkConfiguration").obj("awsvpcConfiguration").strings("subnets"); len(subnets) > 0 {
			details = append(details, document{"name": "subnetId", "value": subnets[0]})
		}
		data["attachments"] = []document{{"id": attachmentID, "type": "ElasticNetworkInterface", "status": "PRECREATED", "details": details}}
	}
	task := &taskRecord{Data: data, Definition: def, Next: now.Add(time.Second), Service: service, Deployment: dep,
		Started: map[string]bool{}, LogOffsets: map[string]int{}, CredentialToken: s.newID()}
	state.Tasks[taskID] = task
	return task
}

func taskFor(state *regionState, cluster document, ref string) *taskRecord {
	task := state.Tasks[resourceName(ref)]
	if task == nil || !matches(task.Data, "taskArn", ref) || task.Data.str("clusterArn") != cluster.str("clusterArn") {
		return nil
	}
	return task
}

func (s *Service) stopTask(_ protocol.Caller, state *regionState, in document) (document, error) {
	cluster, err := clusterFor(state, in.str("cluster"))
	if err != nil {
		return nil, err
	}
	task := taskFor(state, cluster, in.str("task"))
	if task == nil {
		return nil, invalid("The referenced task could not be found.")
	}
	reason := in.str("reason")
	if reason == "" {
		reason = "Task stopped by user"
	}
	task.requestStop("UserInitiated", reason, s.now())
	return document{"task": task.Data}, nil
}

func describeTasks(_ protocol.Caller, state *regionState, in document) (document, error) {
	cluster, err := clusterFor(state, in.str("cluster"))
	if err != nil {
		return nil, err
	}
	tasks, failures := []document{}, []document{}
	refs := in.strings("tasks")
	if len(refs) < 1 || len(refs) > 100 {
		return nil, invalid("Specify between 1 and 100 tasks.")
	}
	for _, ref := range refs {
		task := taskFor(state, cluster, ref)
		if task == nil {
			failures = append(failures, missing(ref))
			continue
		}
		data := maps.Clone(task.Data)
		if !slices.Contains(in.strings("include"), "TAGS") {
			delete(data, "tags")
		}
		tasks = append(tasks, data)
	}
	return document{"tasks": tasks, "failures": failures}, nil
}

func listTasks(_ protocol.Caller, state *regionState, in document) (document, error) {
	cluster, err := clusterFor(state, in.str("cluster"))
	if err != nil {
		return nil, err
	}
	status := in.str("desiredStatus")
	if status == "" {
		status = "RUNNING"
	}
	if !slices.Contains([]string{"RUNNING", "STOPPED", "PENDING"}, status) {
		return nil, invalid("Invalid desired status.")
	}
	var arns []string
	for _, id := range sortedKeys(state.Tasks) {
		task := state.Tasks[id]
		data := task.Data
		if data.str("clusterArn") != cluster.str("clusterArn") || data.str("desiredStatus") != status {
			continue
		}
		if value := in.str("serviceName"); value != "" && data.str("group") != "service:"+resourceName(value) {
			continue
		}
		if value := in.str("family"); value != "" && task.Definition.str("family") != value {
			continue
		}
		if value := in.str("startedBy"); value != "" && data.str("startedBy") != value {
			continue
		}
		if value := in.str("launchType"); value != "" && data.str("launchType") != value {
			continue
		}
		if value := in.str("containerInstance"); value != "" && resourceName(data.str("containerInstanceArn")) != resourceName(value) {
			continue
		}
		arns = append(arns, data.str("taskArn"))
	}
	return paged(in, "taskArns", arns)
}

func executeCommand(_ protocol.Caller, state *regionState, in document) (document, error) {
	cluster, err := clusterFor(state, in.str("cluster"))
	if err != nil {
		return nil, err
	}
	task := taskFor(state, cluster, in.str("task"))
	if task == nil || task.Data.str("lastStatus") != "RUNNING" || !task.Data.flag("enableExecuteCommand") {
		return nil, invalid("Execute command is not enabled on the task or the task is not running.")
	}
	containers := task.Data.objects("containers")
	name := in.str("container")
	if name == "" && len(containers) == 1 {
		name = containers[0].str("name")
	}
	index := slices.IndexFunc(containers, func(container document) bool { return container.str("name") == name })
	if index < 0 || in.str("command") == "" {
		return nil, invalid("Specify a valid container and command.")
	}
	task.ExecRequests = append(task.ExecRequests, document{"container": name, "command": in.str("command"), "interactive": in.flag("interactive")})
	return document{"clusterArn": cluster.str("clusterArn"), "containerArn": containers[index].str("containerArn"),
		"containerName": name, "taskArn": task.Data.str("taskArn"), "interactive": in.flag("interactive")}, nil
}

func (task *taskRecord) requestStop(code, reason string, now time.Time) {
	if task.Data.str("desiredStatus") == "STOPPED" {
		return
	}
	task.Data["desiredStatus"], task.Data["stopCode"], task.Data["stoppedReason"] = "STOPPED", code, reason
	task.Data["stoppingAt"] = timestamp(now)
	task.transition("DEACTIVATING", now)
}

func (task *taskRecord) transition(status string, now time.Time) {
	task.Data["lastStatus"], task.Data["version"] = status, task.Data.num("version")+1
	task.Next = now.Add(time.Second)
}

func (s *Service) advanceTask(ctx context.Context, c protocol.Caller, task *taskRecord, now time.Time) {
	if now.Before(task.Next) || ctx.Err() != nil {
		return
	}
	if task.Runtime {
		ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
		s.observeContainers(ctx, c, task, now)
		if now.Before(task.Next) {
			return
		}
	}
	switch task.Data.str("lastStatus") {
	case "PROVISIONING":
		if available, ok := s.opts.Runtime.(interface{ Available(context.Context) error }); ok {
			probe, cancel := context.WithTimeout(ctx, 3*time.Second)
			task.Runtime = available.Available(probe) == nil
			cancel()
		} else {
			task.Runtime = s.opts.Runtime != nil
		}
		task.transition("PENDING", now)
	case "PENDING":
		task.Data["pullStartedAt"] = timestamp(now)
		task.transition("ACTIVATING", now)
	case "ACTIVATING":
		ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
		defer cancel()
		ready, err := s.activate(ctx, c, task, now)
		if err != nil {
			task.requestStop("TaskFailedToStart", err.Error(), now)
		} else if ready {
			task.Data["startedAt"], task.Data["pullStoppedAt"] = timestamp(now), timestamp(now)
			task.transition("RUNNING", now)
			setAttachments(task, "ATTACHED")
		}
	case "DEACTIVATING":
		if task.TargetsRegistered || now.Before(task.DrainUntil) {
			return
		}
		task.transition("STOPPING", now)
	case "STOPPING":
		if err := s.stopContainers(ctx, c, task, now); err != nil {
			return
		}
		task.transition("DEPROVISIONING", now)
		setAttachments(task, "DETACHING")
	case "DEPROVISIONING":
		if err := s.cleanupTask(ctx, task); err != nil {
			return
		}
		task.Data["stoppedAt"] = timestamp(now)
		task.transition("STOPPED", now)
		setAttachments(task, "DELETED")
	}
}

func setAttachments(task *taskRecord, status string) {
	for _, attachment := range task.Data.objects("attachments") {
		attachment["status"] = status
	}
}

func validateRoles(c protocol.Caller, data document) error {
	for _, field := range []string{"taskRoleArn", "executionRoleArn"} {
		value := data.str(field)
		if value == "" {
			continue
		}
		role, err := awslocal.ParseARN(value)
		if err != nil || role.Service != "iam" || !strings.HasPrefix(role.Resource, "role/") || role.Account != c.Account {
			return invalid("%s must be an IAM role ARN in the task's account.", field)
		}
	}
	return nil
}

func taskRole(task *taskRecord, field string) string {
	if role := task.Data.obj("overrides").str(field); role != "" {
		return role
	}
	return task.Definition.str(field)
}

func fallback(value, defaultValue string) string {
	if strings.TrimSpace(value) == "" {
		return defaultValue
	}
	return value
}
