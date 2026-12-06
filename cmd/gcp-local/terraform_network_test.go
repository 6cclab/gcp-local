package main

func init() {
	for i := range examples {
		switch examples[i].dir {
		case "network":
			examples[i].resources += 13
			examples[i].imports = append(examples[i].imports,
				importCheck{"google_compute_network.auto", "projects/my-project/global/networks/auto", []string{`"projects/my-project/global/networks/auto"`}},
				importCheck{"google_compute_network_firewall_policy.workloads", "projects/my-project/global/firewallPolicies/workload-policy", []string{`"workload-policy"`}},
				importCheck{"google_compute_ha_vpn_gateway.main", "projects/my-project/regions/europe-west1/vpnGateways/main-vpn", []string{`"main-vpn"`}},
				importCheck{"google_compute_service_attachment.psc", "projects/my-project/regions/europe-west1/serviceAttachments/psc-service", []string{`"ACCEPT_AUTOMATIC"`}},
			)
		case "iam":
			examples[i].resources += 2
			examples[i].imports = append(examples[i].imports, importCheck{
				"google_service_usage_consumer_quota_override.requests", "output.consumer_quota_override_id", []string{`"95"`},
			})
		}
	}
}
