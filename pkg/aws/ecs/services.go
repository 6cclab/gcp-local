package ecs

import (
	"fmt"
	"maps"
	"slices"
	"time"

	"github.com/6cclab/stackyard/pkg/aws/protocol"
)

type serviceRecord struct {
	Data        document
	Deployments []*deployment
	Events      []document
}

type deployment struct {
	Data     document
	Config   document
	Failures int
}

func (s *Service) registerServices() {
	s.register("CreateService", true, s.createService)
	s.register("UpdateService", true, s.updateService)
	s.register("DeleteService", true, s.deleteService)
	s.register("DescribeServices", false, describeServices)
	s.register("ListServices", false, listServices)
}

func serviceKey(cluster document, name string) string { return cluster.str("clusterName") + "/" + name }

func findService(state *regionState, cluster document, ref string) *serviceRecord {
	svc := state.Services[serviceKey(cluster, resourceName(ref))]
	if svc == nil || !matches(svc.Data, "serviceArn", ref) {
		return nil
	}
	return svc
}

func deploymentConfig(original, changes document) (document, error) {
	config := maps.Clone(original)
	maps.Copy(config, changes)
	if config.num("minimumHealthyPercent") < 0 || config.num("minimumHealthyPercent") > 100 ||
		config.num("maximumPercent") < 100 || config.num("maximumPercent") > 200 {
		return nil, invalid("Invalid deployment configuration.")
	}
	return config, nil
}

var serviceFields = []string{
	"capacityProviderStrategy", "platformVersion", "launchType", "networkConfiguration", "loadBalancers",
	"serviceRegistries", "serviceConnectConfiguration", "deploymentController", "placementConstraints",
	"placementStrategy", "healthCheckGracePeriodSeconds", "enableExecuteCommand", "enableECSManagedTags",
	"propagateTags", "availabilityZoneRebalancing", "volumeConfigurations", "vpcLatticeConfigurations",
}

func (s *Service) createService(c protocol.Caller, state *regionState, in document) (document, error) {
	cluster, err := clusterFor(state, in.str("cluster"))
	if err != nil {
		return nil, err
	}
	name := in.str("serviceName")
	if !namePattern.MatchString(name) {
		return nil, invalid("Service name is invalid.")
	}
	key := serviceKey(cluster, name)
	if svc := state.Services[key]; svc != nil && svc.Data.str("status") != "INACTIVE" {
		if token := in.str("clientToken"); token != "" && svc.Data.str("clientToken") == token {
			return document{"service": serviceView(state, svc, true)}, nil
		}
		return nil, invalid("Creation of service was not idempotent.")
	}
	def, err := definitionFor(state, in.str("taskDefinition"), true)
	if err != nil {
		return nil, err
	}
	if in.num("desiredCount") < 0 {
		return nil, invalid("Desired count cannot be negative.")
	}
	launch, err := launchConfig(cluster, in, def)
	if err != nil {
		return nil, err
	}
	config, err := deploymentConfig(document{
		"minimumHealthyPercent": 100, "maximumPercent": 200,
		"deploymentCircuitBreaker": document{"enable": false, "rollback": false},
	}, in.obj("deploymentConfiguration"))
	if err != nil {
		return nil, err
	}
	data := document{
		"serviceName": name, "clusterArn": cluster.str("clusterArn"), "serviceArn": arn(c, "service/"+key), "status": "ACTIVE",
		"taskDefinition": def.str("taskDefinitionArn"), "desiredCount": in.num("desiredCount"), "createdAt": timestamp(s.now()),
		"createdBy": c.Arn, "schedulingStrategy": "REPLICA", "deploymentController": document{"type": "ECS"},
		"deploymentConfiguration": config, "loadBalancers": []document{}, "serviceRegistries": []document{},
		"placementConstraints": []document{}, "placementStrategy": []document{}, "tags": []document{},
		"enableECSManagedTags": false, "enableExecuteCommand": false, "propagateTags": "NONE",
		"capacityProviderStrategy": []document{}, "availabilityZoneRebalancing": "DISABLED",
	}
	if schedule := in.str("schedulingStrategy"); schedule != "" && schedule != "REPLICA" {
		return nil, invalid("Only the REPLICA scheduling strategy is supported.")
	}
	copyFields(data, in, serviceFields...)
	copyFields(data, launch, "launchType", "platformVersion", "capacityProviderStrategy")
	copyFields(data, in, "tags", "clientToken")
	if len(data.objects("capacityProviderStrategy")) > 0 {
		delete(data, "launchType")
	}
	if data.str("launchType") == "FARGATE" && data.str("platformVersion") == "" {
		data["platformVersion"] = "LATEST"
	}
	svc := &serviceRecord{Data: data, Events: []document{}}
	svc.deploy(s.now(), s.newID())
	state.Services[key] = svc
	return document{"service": serviceView(state, svc, true)}, nil
}

func (s *Service) updateService(_ protocol.Caller, state *regionState, in document) (document, error) {
	cluster, err := clusterFor(state, in.str("cluster"))
	if err != nil {
		return nil, err
	}
	svc := findService(state, cluster, in.str("service"))
	if svc == nil || svc.Data.str("status") != "ACTIVE" {
		return nil, bad("ServiceNotFoundException", "The specified service was not found.")
	}
	data := svc.Data
	config, err := deploymentConfig(data.obj("deploymentConfiguration"), in.obj("deploymentConfiguration"))
	if err != nil {
		return nil, err
	}
	if in.num("desiredCount") < 0 {
		return nil, invalid("Desired count cannot be negative.")
	}
	redeploy := in.flag("forceNewDeployment")
	if ref := in.str("taskDefinition"); ref != "" && ref != data.str("taskDefinition") {
		def, err := definitionFor(state, ref, true)
		if err != nil {
			return nil, err
		}
		if _, err := launchConfig(cluster, data, def); err != nil {
			return nil, err
		}
		redeploy = redeploy || def.str("taskDefinitionArn") != data.str("taskDefinition")
		data["taskDefinition"] = def.str("taskDefinitionArn")
	}
	for _, field := range []string{"networkConfiguration", "platformVersion", "loadBalancers", "serviceRegistries", "serviceConnectConfiguration", "volumeConfigurations"} {
		if _, ok := in[field]; ok {
			redeploy = true
		}
	}
	if _, ok := in["capacityProviderStrategy"]; ok {
		if len(in.objects("capacityProviderStrategy")) > 0 {
			def, _ := definitionFor(state, data.str("taskDefinition"), false)
			if _, err := launchConfig(cluster, in, def); err != nil {
				return nil, err
			}
			delete(data, "launchType")
		}
	}
	data["deploymentConfiguration"] = config
	copyFields(data, in, serviceFields...)
	copyFields(data, in, "desiredCount")
	if redeploy {
		svc.deploy(s.now(), s.newID())
	}
	return document{"service": serviceView(state, svc, false)}, nil
}

func (svc *serviceRecord) deploy(now time.Time, newID string) {
	for _, dep := range svc.Deployments {
		dep.Data["status"] = "ACTIVE"
	}
	deploymentID := "ecs-svc/" + newID
	config := document{}
	copyFields(config, svc.Data, serviceFields...)
	dep := &deployment{Data: document{
		"id": deploymentID, "status": "PRIMARY", "taskDefinition": svc.Data.str("taskDefinition"),
		"createdAt": timestamp(now), "updatedAt": timestamp(now), "rolloutState": "IN_PROGRESS",
		"rolloutStateReason": "ECS deployment " + deploymentID + " in progress.",
	}, Config: config}
	copyFields(dep.Data, config, "launchType", "platformVersion", "capacityProviderStrategy", "networkConfiguration", "serviceConnectConfiguration")
	svc.Deployments = append([]*deployment{dep}, svc.Deployments...)
}

func (svc *serviceRecord) event(now time.Time, id, message string) {
	event := document{"id": id, "createdAt": timestamp(now), "message": "(service " + svc.Data.str("serviceName") + ") " + message}
	svc.Events = append([]document{event}, svc.Events...)
	svc.Events = svc.Events[:min(100, len(svc.Events))]
}

func (s *Service) deleteService(_ protocol.Caller, state *regionState, in document) (document, error) {
	cluster, err := clusterFor(state, in.str("cluster"))
	if err != nil {
		return nil, err
	}
	svc := findService(state, cluster, in.str("service"))
	if svc == nil {
		return nil, bad("ServiceNotFoundException", "The specified service was not found.")
	}
	if svc.Data.str("status") != "ACTIVE" {
		return document{"service": serviceView(state, svc, false)}, nil
	}
	if svc.Data.num("desiredCount") != 0 && !in.flag("force") {
		return nil, invalid("The service cannot be stopped while it is scaled above 0.")
	}
	svc.Data["desiredCount"], svc.Data["status"] = 0, "DRAINING"
	for _, task := range tasksForService(state, svc) {
		task.requestStop("ServiceSchedulerInitiated", "Service was deleted.", s.now())
	}
	if len(tasksForService(state, svc)) == 0 {
		svc.Data["status"] = "INACTIVE"
	}
	return document{"service": serviceView(state, svc, false)}, nil
}

func describeServices(_ protocol.Caller, state *regionState, in document) (document, error) {
	cluster, err := clusterFor(state, in.str("cluster"))
	if err != nil {
		return nil, err
	}
	refs := in.strings("services")
	if len(refs) < 1 || len(refs) > 10 {
		return nil, invalid("Specify between 1 and 10 services.")
	}
	services, failures := []document{}, []document{}
	for _, ref := range refs {
		svc := findService(state, cluster, ref)
		if svc == nil {
			failures = append(failures, missing(ref))
			continue
		}
		services = append(services, serviceView(state, svc, slices.Contains(in.strings("include"), "TAGS")))
	}
	return document{"services": services, "failures": failures}, nil
}

func listServices(_ protocol.Caller, state *regionState, in document) (document, error) {
	cluster, err := clusterFor(state, in.str("cluster"))
	if err != nil {
		return nil, err
	}
	var arns []string
	for _, name := range sortedKeys(state.Services) {
		data := state.Services[name].Data
		if data.str("status") != "ACTIVE" || data.str("clusterArn") != cluster.str("clusterArn") {
			continue
		}
		if filter := in.str("launchType"); filter != "" && data.str("launchType") != filter {
			continue
		}
		if filter := in.str("schedulingStrategy"); filter != "" && data.str("schedulingStrategy") != filter {
			continue
		}
		arns = append(arns, data.str("serviceArn"))
	}
	return paged(in, "serviceArns", arns)
}

func tasksForService(state *regionState, svc *serviceRecord) []*taskRecord {
	var tasks []*taskRecord
	for _, key := range sortedKeys(state.Tasks) {
		task := state.Tasks[key]
		if task.Service == svc.Data.str("serviceArn") && task.Data.str("lastStatus") != "STOPPED" {
			tasks = append(tasks, task)
		}
	}
	return tasks
}

func serviceView(state *regionState, svc *serviceRecord, tags bool) document {
	view := maps.Clone(svc.Data)
	delete(view, "clientToken")
	if !tags {
		delete(view, "tags")
	}
	tasks := tasksForService(state, svc)
	running, pending := serviceCounts(tasks, "")
	view["runningCount"], view["pendingCount"], view["events"] = running, pending, svc.Events
	deployments := []document{}
	for _, dep := range svc.Deployments {
		data := maps.Clone(dep.Data)
		running, pending := serviceCounts(tasks, dep.Data.str("id"))
		desired := running + pending
		if dep.Data.str("status") == "PRIMARY" {
			desired = svc.Data.num("desiredCount")
		}
		data["desiredCount"], data["runningCount"], data["pendingCount"], data["failedTasks"] = desired, running, pending, dep.Failures
		deployments = append(deployments, data)
	}
	view["deployments"] = deployments
	return view
}

func serviceCounts(tasks []*taskRecord, dep string) (running, pending int) {
	for _, task := range tasks {
		if dep != "" && task.Deployment != dep {
			continue
		}
		switch task.Data.str("lastStatus") {
		case "RUNNING":
			running++
		case "PROVISIONING", "PENDING", "ACTIVATING":
			pending++
		}
	}
	return running, pending
}

func taskHealthy(task *taskRecord) bool {
	if task.Data.str("lastStatus") != "RUNNING" {
		return false
	}
	for _, def := range task.Definition.objects("containerDefinitions") {
		if def.flag("essential") && def.obj("healthCheck") != nil &&
			taskContainer(task, def.str("name")).str("healthStatus") != "HEALTHY" {
			return false
		}
	}
	return true
}

func (s *Service) reconcile(c protocol.Caller, state *regionState, svc *serviceRecord, now time.Time) {
	if svc.Data.str("status") == "INACTIVE" {
		return
	}
	tasks := tasksForService(state, svc)
	if svc.Data.str("status") == "DRAINING" {
		if len(tasks) == 0 {
			svc.Data["status"] = "INACTIVE"
		}
		return
	}
	if len(svc.Deployments) == 0 {
		return
	}
	primary := svc.Deployments[0]
	primaryID := primary.Data.str("id")
	desired := svc.Data.num("desiredCount")
	config := svc.Data.obj("deploymentConfiguration")
	minHealthy := (desired*config.num("minimumHealthyPercent") + 99) / 100
	maxActive := desired * config.num("maximumPercent") / 100
	breaker := config.obj("deploymentCircuitBreaker")
	primary.Failures = 0
	for _, task := range state.Tasks {
		if task.Deployment == primaryID && (task.Data.str("stopCode") == "TaskFailedToStart" ||
			(task.Data.str("stopCode") == "EssentialContainerExited" && !task.Data.flag("reachedHealthy")) ||
			task.Data.str("stoppedReason") == "Task failed container health checks." || task.Data.str("stoppedReason") == "Task failed ELB health checks.") {
			primary.Failures++
		}
	}
	if primary.Data.str("rolloutState") == "IN_PROGRESS" && breaker.flag("enable") &&
		primary.Failures >= min(200, max(3, (desired+1)/2)) {
		s.failDeployment(svc, primary, tasks, now, breaker.flag("rollback"))
		return
	}
	if primary.Data.str("rolloutState") == "FAILED" {
		return
	}

	var current, old []*taskRecord
	healthy, currentHealthy, active := 0, 0, 0
	for _, task := range tasks {
		if task.Data.str("desiredStatus") == "STOPPED" {
			continue
		}
		started, _ := task.Data["startedAt"].(float64)
		grace := float64(svc.Data.num("healthCheckGracePeriodSeconds"))
		if (task.Data.str("healthStatus") == "UNHEALTHY" || task.TargetUnhealthy) && timestamp(now) >= started+grace {
			reason := "Task failed container health checks."
			if task.TargetUnhealthy {
				reason = "Task failed ELB health checks."
			}
			task.requestStop("ServiceSchedulerInitiated", reason, now)
			continue
		}
		active++
		isHealthy := taskHealthy(task) && (s.opts.TargetHealth == nil || len(svc.Data.objects("loadBalancers")) == 0 || task.TargetHealthy)
		if isHealthy {
			task.Data["reachedHealthy"] = true
			healthy++
		}
		if task.Deployment == primaryID {
			current = append(current, task)
			if isHealthy {
				currentHealthy++
			}
		} else {
			old = append(old, task)
		}
	}

	// During a rollout keep enough of the old deployment to meet the health
	// floor. Free a slot when the ceiling would otherwise block the rollout.
	for _, task := range old {
		excess := active > desired || currentHealthy >= desired
		needsSlot := len(current) < desired && active >= maxActive
		if !excess && !needsSlot {
			break
		}
		cost := 0
		if taskHealthy(task) {
			cost = 1
		}
		if healthy-cost < minHealthy && cost > 0 {
			continue
		}
		task.requestStop("ServiceSchedulerInitiated", "Scaling activity initiated by deployment "+primaryID, now)
		active--
		healthy -= cost
	}
	for len(current) > desired {
		task := current[len(current)-1]
		current = current[:len(current)-1]
		task.requestStop("ServiceSchedulerInitiated", "Service was scaled down.", now)
		active--
	}
	if len(current) == desired && currentHealthy == desired && len(tasks) == desired {
		if primary.Data.str("rolloutState") != "COMPLETED" || len(svc.Deployments) > 1 {
			primary.Data["rolloutState"], primary.Data["updatedAt"] = "COMPLETED", timestamp(now)
			primary.Data["rolloutStateReason"] = "ECS deployment " + primaryID + " completed."
			svc.Deployments = svc.Deployments[:1]
			svc.event(now, s.newID(), "has reached a steady state.")
		}
		return
	}
	add := min(desired-len(current), maxActive-active)
	if add <= 0 {
		return
	}
	cluster := state.Clusters[clusterKey(svc.Data.str("clusterArn"))]
	def, err := definitionFor(state, primary.Data.str("taskDefinition"), false)
	if cluster == nil || err != nil {
		return
	}
	taskConfig := maps.Clone(primary.Config)
	taskConfig["group"], taskConfig["startedBy"] = "service:"+svc.Data.str("serviceName"), primaryID
	if taskConfig.str("propagateTags") == "SERVICE" {
		taskConfig["tags"] = svc.Data.objects("tags")
	}
	for i := range add {
		s.newTask(c, state, cluster, def, taskConfig, svc.Data.str("serviceArn"), primaryID, len(current)+i)
	}
	svc.event(now, s.newID(), fmt.Sprintf("has started %d tasks.", add))
}

func (s *Service) failDeployment(svc *serviceRecord, primary *deployment, tasks []*taskRecord, now time.Time, rollback bool) {
	primary.Data["rolloutState"], primary.Data["updatedAt"] = "FAILED", timestamp(now)
	primary.Data["rolloutStateReason"] = "ECS deployment circuit breaker was triggered."
	svc.event(now, s.newID(), "deployment failed to start: tasks failed to start.")
	for _, task := range tasks {
		if task.Deployment == primary.Data.str("id") {
			task.requestStop("ServiceSchedulerInitiated", "Deployment circuit breaker was triggered.", now)
		}
	}
	if !rollback {
		return
	}
	for i, previous := range svc.Deployments[1:] {
		if previous.Data.str("rolloutState") != "COMPLETED" {
			continue
		}
		primary.Data["status"], previous.Data["status"] = "ACTIVE", "PRIMARY"
		previous.Data["rolloutState"], previous.Data["updatedAt"] = "IN_PROGRESS", timestamp(now)
		previous.Data["rolloutStateReason"] = "ECS deployment rollback in progress."
		svc.Deployments[0], svc.Deployments[i+1] = previous, primary
		svc.Data["taskDefinition"] = previous.Data.str("taskDefinition")
		for _, field := range serviceFields {
			delete(svc.Data, field)
		}
		maps.Copy(svc.Data, previous.Config)
		svc.event(now, s.newID(), "is rolling back to deployment "+previous.Data.str("id")+".")
		return
	}
}
