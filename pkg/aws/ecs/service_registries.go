package ecs

import (
	"context"
	"fmt"
	"log"
	"sort"
	"strconv"
	"strings"

	"github.com/6cclab/stackyard/pkg/aws/protocol"
)

// A service's serviceRegistries name Cloud Map services. While a task of the
// service is running it is an instance of each, with the task's ID as the
// instance ID, its address as AWS_INSTANCE_IPV4 and its port as
// AWS_INSTANCE_PORT; when it stops, the instance is deregistered. Without a
// Cloud Map service in the stack, the registries are stored and nothing is
// registered.

// registryInstance is one registration a task wants.
type registryInstance struct {
	serviceID  string
	attributes map[string]string
}

// fingerprint is what is registered: a change in it registers again.
func (r registryInstance) fingerprint() string {
	keys := make([]string, 0, len(r.attributes))
	for k := range r.attributes {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var b strings.Builder
	for _, k := range keys {
		fmt.Fprintf(&b, "%s=%s;", k, r.attributes[k])
	}
	return b.String()
}

// registryServiceID is the Cloud Map service ID in a registry ARN.
func registryServiceID(arn string) string {
	if !strings.Contains(arn, ":servicediscovery:") {
		return ""
	}
	id, ok := strings.CutPrefix(arn[strings.LastIndex(arn, ":")+1:], "service/")
	if !ok {
		return ""
	}
	return id
}

// taskRegistrations are the Cloud Map instances a running task of a service
// should be, by service ARN.
func taskRegistrations(task *taskRecord, svc *serviceRecord) map[string]registryInstance {
	out := map[string]registryInstance{}
	for _, registry := range svc.Data.objects("serviceRegistries") {
		arn := registry.str("registryArn")
		id := registryServiceID(arn)
		if id == "" {
			continue
		}
		ip, port := "", registry.num("port")
		if name := registry.str("containerName"); name != "" {
			container := taskContainer(task, name)
			if container == nil {
				continue
			}
			ip, port, _, _ = taskAddress(container, registry.num("containerPort"))
		} else if containers := task.Data.objects("containers"); len(containers) > 0 {
			ip, _, _, _ = taskAddress(containers[0], port)
		}
		if ip == "" {
			continue
		}
		attributes := map[string]string{
			"AWS_INSTANCE_IPV4":          ip,
			"ECS_CLUSTER_NAME":           resourceName(task.Data.str("clusterArn")),
			"ECS_SERVICE_NAME":           resourceName(task.Service),
			"ECS_TASK_DEFINITION_FAMILY": strings.SplitN(resourceName(task.Data.str("taskDefinitionArn")), ":", 2)[0],
		}
		if port > 0 {
			attributes["AWS_INSTANCE_PORT"] = strconv.Itoa(port)
		}
		out[arn] = registryInstance{serviceID: id, attributes: attributes}
	}
	return out
}

func (s *Service) syncTaskRegistries(ctx context.Context, caller protocol.Caller, state *regionState, task *taskRecord) {
	if task.Service == "" || s.opts.Call == nil {
		return
	}
	var wanted map[string]registryInstance
	if task.Data.str("lastStatus") == "RUNNING" && task.Data.str("desiredStatus") == "RUNNING" {
		svc := state.Services[resourceName(task.Data.str("clusterArn"))+"/"+resourceName(task.Service)]
		if svc == nil {
			return
		}
		wanted = taskRegistrations(task, svc)
	}
	if len(wanted) == 0 && len(task.Registered) == 0 {
		return
	}
	instanceID := resourceName(task.Data.str("taskArn"))
	for arn, want := range wanted {
		if task.Registered[arn] == want.fingerprint() {
			continue
		}
		if _, err := s.call(ctx, caller, "servicediscovery", "RegisterInstance", document{"ServiceId": want.serviceID, "InstanceId": instanceID, "Attributes": want.attributes}); err != nil {
			log.Printf("ECS service registry %s for %s: %v", arn, task.Data.str("taskArn"), err)
			continue
		}
		if task.Registered == nil {
			task.Registered = map[string]string{}
		}
		task.Registered[arn] = want.fingerprint()
	}
	for arn := range task.Registered {
		if _, keep := wanted[arn]; keep {
			continue
		}
		_, err := s.call(ctx, caller, "servicediscovery", "DeregisterInstance", document{"ServiceId": registryServiceID(arn), "InstanceId": instanceID})
		if err != nil && !registryGone(err) {
			log.Printf("ECS service registry %s for %s: %v", arn, task.Data.str("taskArn"), err)
			continue
		}
		delete(task.Registered, arn)
	}
}

// registryGone is a Cloud Map service or instance that no longer exists, so
// there is nothing to deregister.
func registryGone(err error) bool {
	code := protocol.AsError(err).Code
	return code == "ServiceNotFound" || code == "InstanceNotFound"
}
