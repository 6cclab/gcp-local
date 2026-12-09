package cloudsql

import "github.com/6cclab/stackyard/pkg/gcp/gcplocal"

func privateOnly(sp spec) bool {
	enabled, ok := path(sp, "settings", "ipConfiguration", "ipv4Enabled").(bool)
	return ok && !enabled
}

func instanceIPs(sp spec, connectorAddress string) []any {
	addresses := []any{}
	if !privateOnly(sp) {
		addresses = append(addresses, spec{"type": "PRIMARY", "ipAddress": orDefault(connectorAddress, "127.0.0.1")})
	}
	if ip := str(sp, "gcpLocalPrivateIP"); ip != "" {
		if connectorAddress != "" {
			ip = connectorAddress
		}
		addresses = append(addresses, spec{"type": "PRIVATE", "ipAddress": ip})
	}
	return addresses
}

func (s *Service) assignPrivateIP(project string, next, previous spec) error {
	network, _ := path(next, "settings", "ipConfiguration", "privateNetwork").(string)
	rangeName, _ := path(next, "settings", "ipConfiguration", "allocatedIpRange").(string)
	delete(next, "gcpLocalPrivateIP")
	if network == "" {
		psc, _ := path(next, "settings", "ipConfiguration", "pscConfig", "pscEnabled").(bool)
		if privateOnly(next) && !psc {
			return invalid("Invalid request: a private network is required when IPv4 is disabled.")
		}
		return nil
	}
	if network == path(previous, "settings", "ipConfiguration", "privateNetwork") &&
		rangeName == path(previous, "settings", "ipConfiguration", "allocatedIpRange") && str(previous, "gcpLocalPrivateIP") != "" {
		next["gcpLocalPrivateIP"] = previous["gcpLocalPrivateIP"]
		return nil
	}
	if s.opts.PrivateRange == nil {
		return invalid("Invalid request: private networking requires the Compute API.")
	}
	prefix, err := s.opts.PrivateRange(project, network, rangeName)
	if err != nil {
		return invalid("Invalid request: %v", err)
	}
	projects, err := gcplocal.ListProjects(s.stateDir)
	if err != nil {
		return err
	}
	used := map[string]bool{}
	for _, p := range append(projects, project) {
		db, err := s.db(p)
		if err != nil {
			return err
		}
		rows, err := s.instances(db)
		if err != nil {
			return err
		}
		for _, row := range rows {
			used[str(row.spec, "gcpLocalPrivateIP")] = true
		}
	}
	for address := prefix.Masked().Addr().Next(); prefix.Contains(address) && prefix.Contains(address.Next()); address = address.Next() {
		if !used[address.String()] {
			next["gcpLocalPrivateIP"] = address.String()
			return nil
		}
	}
	return invalid("Invalid request: the allocated range %s has no free IP addresses.", prefix.String())
}
