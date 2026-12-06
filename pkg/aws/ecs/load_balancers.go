package ecs

import (
	"context"
	"log"
	"time"

	"gcp-local/pkg/aws/awslocal"
	"gcp-local/pkg/aws/protocol"
)

func (s *Service) syncTaskTargets(ctx context.Context, caller protocol.Caller, state *regionState, task *taskRecord, now time.Time) {
	if task.Service == "" || s.opts.RegisterTargets == nil {
		return
	}
	var wanted []awslocal.TargetRegistration
	running := task.Data.str("lastStatus") == "RUNNING" && task.Data.str("desiredStatus") == "RUNNING"
	if running {
		svc := state.Services[resourceName(task.Data.str("clusterArn"))+"/"+resourceName(task.Service)]
		if svc == nil {
			return
		}
		for _, lb := range svc.Data.objects("loadBalancers") {
			container := taskContainer(task, lb.str("containerName"))
			if container == nil {
				continue
			}
			ip, port := "127.0.0.1", lb.num("containerPort")
			registration := awslocal.TargetRegistration{Group: lb.str("targetGroupArn")}
			if interfaces := container.objects("networkInterfaces"); len(interfaces) != 0 {
				ip = interfaces[0].str("privateIpv4Address")
			}
			// Docker Desktop reaches the task namespace through published ports.
			for _, binding := range container.objects("networkBindings") {
				if binding.num("containerPort") == port && binding.str("protocol") == "tcp" {
					if ip != "127.0.0.1" {
						registration.BackendHost, registration.BackendPort = binding.str("bindIP"), binding.num("hostPort")
					} else {
						ip, port = binding.str("bindIP"), binding.num("hostPort")
					}
					break
				}
			}
			registration.ID, registration.Port = ip, port
			wanted = append(wanted, registration)
		}
	}
	if len(wanted) == 0 && !task.TargetsRegistered {
		return
	}
	deadline, err := s.opts.RegisterTargets(ctx, caller, task.Data.str("taskArn"), wanted)
	if err != nil {
		log.Printf("ECS target registration for %s: %v", task.Data.str("taskArn"), err)
		return
	}
	task.TargetsRegistered = len(wanted) != 0
	task.TargetHealthy, task.TargetUnhealthy = false, false
	if task.TargetsRegistered && s.opts.TargetHealth != nil {
		task.TargetHealthy, task.TargetUnhealthy = s.opts.TargetHealth(ctx, caller, task.Data.str("taskArn"))
	}
	if deadline.After(task.DrainUntil) && deadline.After(now) {
		task.DrainUntil = deadline
	}
}

func setTaskAddress(task *taskRecord, ip string) {
	for _, container := range task.Data.objects("containers") {
		for _, nic := range container.objects("networkInterfaces") {
			nic["privateIpv4Address"] = ip
		}
	}
	for _, attachment := range task.Data.objects("attachments") {
		for _, detail := range attachment.objects("details") {
			if detail.str("name") == "privateIPv4Address" {
				detail["value"] = ip
			}
		}
	}
}
