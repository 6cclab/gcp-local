package compute

import (
	"context"
	"database/sql"
	"net/netip"
	"strconv"
	"strings"

	"cloud.google.com/go/compute/apiv1/computepb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

const negEndpointsMigration = `
CREATE TABLE compute_neg_endpoints (
	scope TEXT NOT NULL,
	group_name TEXT NOT NULL,
	instance TEXT NOT NULL,
	ip TEXT NOT NULL,
	port INTEGER NOT NULL,
	PRIMARY KEY (scope, group_name, instance, ip, port)
);
CREATE TRIGGER compute_neg_endpoints_delete AFTER DELETE ON compute_resources
WHEN old.collection = 'networkEndpointGroups'
BEGIN
	DELETE FROM compute_neg_endpoints WHERE scope = old.scope AND group_name = old.name;
END;
`

type zonalNEGs struct {
	computepb.UnimplementedNetworkEndpointGroupsServer
	s *Service
}

func (x *zonalNEGs) Insert(_ context.Context, r *computepb.InsertNetworkEndpointGroupRequest) (*computepb.Operation, error) {
	return x.s.negs.insert(r.GetProject(), zoneScope(r.GetZone()), r.GetNetworkEndpointGroupResource())
}

func (x *zonalNEGs) Get(_ context.Context, r *computepb.GetNetworkEndpointGroupRequest) (*computepb.NetworkEndpointGroup, error) {
	return x.s.negs.get(r.GetProject(), zoneScope(r.GetZone()), r.GetNetworkEndpointGroup())
}

func (x *zonalNEGs) List(_ context.Context, r *computepb.ListNetworkEndpointGroupsRequest) (*computepb.NetworkEndpointGroupList, error) {
	items, err := x.s.negs.list(r.GetProject(), zoneScope(r.GetZone()))
	return &computepb.NetworkEndpointGroupList{Kind: proto.String("compute#networkEndpointGroupList"), Items: items}, err
}

func (x *zonalNEGs) Delete(_ context.Context, r *computepb.DeleteNetworkEndpointGroupRequest) (*computepb.Operation, error) {
	return x.s.negs.delete(r.GetProject(), zoneScope(r.GetZone()), r.GetNetworkEndpointGroup())
}

func (x *zonalNEGs) AttachNetworkEndpoints(_ context.Context, r *computepb.AttachNetworkEndpointsNetworkEndpointGroupRequest) (*computepb.Operation, error) {
	return x.s.changeEndpoints(r.GetProject(), zoneScope(r.GetZone()), r.GetNetworkEndpointGroup(), r.GetNetworkEndpointGroupsAttachEndpointsRequestResource().GetNetworkEndpoints(), true)
}

func (x *zonalNEGs) DetachNetworkEndpoints(_ context.Context, r *computepb.DetachNetworkEndpointsNetworkEndpointGroupRequest) (*computepb.Operation, error) {
	return x.s.changeEndpoints(r.GetProject(), zoneScope(r.GetZone()), r.GetNetworkEndpointGroup(), r.GetNetworkEndpointGroupsDetachEndpointsRequestResource().GetNetworkEndpoints(), false)
}

func (x *zonalNEGs) ListNetworkEndpoints(_ context.Context, r *computepb.ListNetworkEndpointsNetworkEndpointGroupsRequest) (*computepb.NetworkEndpointGroupsListNetworkEndpoints, error) {
	group := ref{r.GetProject(), zoneScope(r.GetZone()), "networkEndpointGroups", r.GetNetworkEndpointGroup()}
	return x.s.listLBEndpoints(group)
}

func (s *Service) listLBEndpoints(group ref) (*computepb.NetworkEndpointGroupsListNetworkEndpoints, error) {
	items, err := s.negEndpoints(group)
	result := &computepb.NetworkEndpointGroupsListNetworkEndpoints{Kind: proto.String("compute#networkEndpointGroupsListNetworkEndpoints")}
	for _, item := range items {
		result.Items = append(result.Items, &computepb.NetworkEndpointWithHealthStatus{NetworkEndpoint: item})
	}
	return result, err
}

func localAddress(value string) bool {
	ip, err := netip.ParseAddr(value)
	return err == nil && (ip.IsLoopback() || ip.IsPrivate())
}

func (s *Service) changeEndpoints(project, scope, name string, endpoints []*computepb.NetworkEndpoint, attach bool) (*computepb.Operation, error) {
	if err := checkProject(project); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	db, err := s.db(project)
	if err != nil {
		return nil, err
	}
	return runVMTransaction(db, func(tx *sql.Tx) (*computepb.Operation, error) {
		group, err := loadResource(s.negs, tx, project, scope, name)
		if err != nil {
			return nil, err
		}
		action := "detachNetworkEndpoints"
		query := `DELETE FROM compute_neg_endpoints WHERE scope = ? AND group_name = ? AND instance = ? AND ip = ? AND port = ?`
		if attach {
			action = "attachNetworkEndpoints"
			query = `INSERT INTO compute_neg_endpoints VALUES (?, ?, ?, ?, ?) ON CONFLICT DO NOTHING`
		}
		for _, ep := range endpoints {
			instance := ep.GetInstance()
			if instance != "" && !strings.Contains(instance, "/") {
				instance = selfLink(project, scope, "instances", instance)
			}
			instance = canonical(project, instance)
			port := ep.GetPort()
			if port == 0 {
				port = group.GetDefaultPort()
			}
			ip := ep.GetIpAddress()
			_, ipErr := netip.ParseAddr(ip)
			valid := port > 0 && (instance != "" || localAddress(ip))
			switch group.GetNetworkEndpointType() {
			case "INTERNET_IP_PORT":
				valid = instance == "" && ipErr == nil
			case "NON_GCP_PRIVATE_IP_PORT":
				valid = instance == "" && ipErr == nil && port > 0
			case "INTERNET_FQDN_PORT":
				valid = instance == "" && ip == "" && validEndpointFQDN(ep.GetFqdn())
				ip = ep.GetFqdn()
			}
			if port < 0 || port > 65535 || !valid {
				return nil, status.Error(codes.InvalidArgument, "An endpoint requires a port and an instance or local IP address.")
			}
			if instance != "" {
				r, ok := parseRef(instance)
				if !ok || r.Project != project || r.Scope != scope || r.Collection != "instances" {
					return nil, status.Error(codes.InvalidArgument, "An endpoint instance must be in the same project and zone.")
				}
				if attach {
					if _, err := loadResource(s.vm.instances, tx, project, scope, r.Name); err != nil {
						return nil, err
					}
				}
			}
			if _, err := tx.Exec(query, scope, name, instance, ip, port); err != nil {
				return nil, err
			}
		}
		var size int32
		if err := tx.QueryRow(`SELECT COUNT(*) FROM compute_neg_endpoints WHERE scope = ? AND group_name = ?`, scope, name).Scan(&size); err != nil {
			return nil, err
		}
		group.Size = proto.Int32(size)
		if err := s.negs.save(tx, scope, group); err != nil {
			return nil, err
		}
		return s.opLocked(tx, project, negScope(ref{Scope: scope}), action, group.GetSelfLink(), group.GetId())
	})
}

func (s *Service) negEndpoints(group ref) ([]*computepb.NetworkEndpoint, error) {
	if err := checkProject(group.Project); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	db, err := s.db(group.Project)
	if err != nil {
		return nil, err
	}
	neg, err := loadResource(s.negs, db, group.Project, group.Scope, group.Name)
	if err != nil {
		return nil, err
	}
	rows, err := db.Query(`SELECT instance, ip, port FROM compute_neg_endpoints WHERE scope = ? AND group_name = ? ORDER BY instance, ip, port`, group.Scope, group.Name)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*computepb.NetworkEndpoint
	for rows.Next() {
		var instance, ip string
		var port int32
		if err := rows.Scan(&instance, &ip, &port); err != nil {
			return nil, err
		}
		ep := &computepb.NetworkEndpoint{Port: proto.Int32(port)}
		if instance != "" {
			ep.Instance = proto.String(instance)
		}
		if neg.GetNetworkEndpointType() == "INTERNET_FQDN_PORT" {
			ep.Fqdn = proto.String(ip)
		} else if ip != "" {
			ep.IpAddress = proto.String(ip)
		}
		out = append(out, ep)
	}
	return out, rows.Err()
}

func portString(port int32) string { return strconv.Itoa(int(port)) }

func validEndpointFQDN(value string) bool {
	value = strings.TrimSuffix(value, ".")
	if len(value) > 253 {
		return false
	}
	for _, label := range strings.Split(value, ".") {
		if len(label) == 0 || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
			return false
		}
		for _, r := range label {
			if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-') {
				return false
			}
		}
	}
	return strings.Contains(value, ".")
}
