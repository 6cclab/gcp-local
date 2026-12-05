package ec2

import (
	"slices"
	"strings"
)

func (s *Service) registerInstanceOptions() {
	register(s, "DescribeInstanceCreditSpecifications", func(r request, in *DescribeInstanceCreditSpecificationsRequest) (*DescribeInstanceCreditSpecificationsResult, error) {
		items, err := selectRecords(r, instances, in.InstanceIds, func(v instanceRecord) bool {
			return v.CpuCredits != "" && matches(in.Filters, v.Tags, fields{"instance-id": {v.InstanceId}})
		})
		out := &DescribeInstanceCreditSpecificationsResult{InstanceCreditSpecifications: []InstanceCreditSpecification{}}
		for _, v := range items {
			out.InstanceCreditSpecifications = append(out.InstanceCreditSpecifications, InstanceCreditSpecification{InstanceId: v.InstanceId, CpuCredits: v.CpuCredits})
		}
		return out, err
	})
	register(s, "ModifyInstanceCreditSpecification", func(r request, in *ModifyInstanceCreditSpecificationRequest) (*ModifyInstanceCreditSpecificationResult, error) {
		out := &ModifyInstanceCreditSpecificationResult{}
		for _, item := range in.InstanceCreditSpecifications {
			v, err := get[instanceRecord](r, instances, item.InstanceId)
			if err != nil {
				return nil, err
			}
			if v.CpuCredits == "" || !slices.Contains([]string{"standard", "unlimited"}, item.CpuCredits) {
				return nil, invalid("Invalid CPU credit specification.")
			}
			v.CpuCredits = item.CpuCredits
			if err := put(r, instances, v.InstanceId, v); err != nil {
				return nil, err
			}
			out.SuccessfulInstanceCreditSpecifications = append(out.SuccessfulInstanceCreditSpecifications, SuccessfulInstanceCreditSpecificationItem{InstanceId: v.InstanceId})
		}
		return out, nil
	})
	register(s, "DescribeIamInstanceProfileAssociations", func(r request, in *DescribeIamInstanceProfileAssociationsRequest) (*DescribeIamInstanceProfileAssociationsResult, error) {
		items, err := records[instanceRecord](r, instances)
		if err != nil {
			return nil, err
		}
		out := &DescribeIamInstanceProfileAssociationsResult{IamInstanceProfileAssociations: []IamInstanceProfileAssociation{}}
		for _, item := range items {
			v := item.data
			if v.ProfileAssociation == nil || v.State.Name == "terminated" {
				continue
			}
			a := v.ProfileAssociation
			if (len(in.AssociationIds) == 0 || slices.Contains(in.AssociationIds, a.AssociationId)) && matches(in.Filters, v.Tags, fields{"instance-id": {v.InstanceId}, "state": {a.State}}) {
				out.IamInstanceProfileAssociations = append(out.IamInstanceProfileAssociations, *a)
			}
		}
		return out, nil
	})
	register(s, "AssociateIamInstanceProfile", func(r request, in *AssociateIamInstanceProfileRequest) (*AssociateIamInstanceProfileResult, error) {
		v, err := get[instanceRecord](r, instances, in.InstanceId)
		if err != nil {
			return nil, err
		}
		if v.ProfileAssociation != nil {
			return nil, fault("IncorrectState", "The instance already has an IAM instance profile.")
		}
		a, err := changeProfile(r, &v, in.IamInstanceProfile)
		return &AssociateIamInstanceProfileResult{IamInstanceProfileAssociation: a}, err
	})
	register(s, "ReplaceIamInstanceProfileAssociation", func(r request, in *ReplaceIamInstanceProfileAssociationRequest) (*ReplaceIamInstanceProfileAssociationResult, error) {
		v, err := profileAssociation(r, in.AssociationId)
		if err != nil {
			return nil, err
		}
		a, err := changeProfile(r, &v, in.IamInstanceProfile)
		return &ReplaceIamInstanceProfileAssociationResult{IamInstanceProfileAssociation: a}, err
	})
	register(s, "DisassociateIamInstanceProfile", func(r request, in *DisassociateIamInstanceProfileRequest) (*DisassociateIamInstanceProfileResult, error) {
		v, err := profileAssociation(r, in.AssociationId)
		if err != nil {
			return nil, err
		}
		a := v.ProfileAssociation
		a.State = "disassociated"
		v.ProfileAssociation, v.IamInstanceProfile = nil, nil
		v.ProfileName = ""
		if g := s.guests[v.InstanceId]; g != nil {
			g.profileName.Store(&v.ProfileName)
		}
		return &DisassociateIamInstanceProfileResult{IamInstanceProfileAssociation: a}, put(r, instances, v.InstanceId, v)
	})
	register(s, "MonitorInstances", func(r request, in *MonitorInstancesRequest) (*MonitorInstancesResult, error) {
		items, err := monitoring(r, in.InstanceIds, "enabled")
		return &MonitorInstancesResult{InstanceMonitorings: items}, err
	})
	register(s, "UnmonitorInstances", func(r request, in *UnmonitorInstancesRequest) (*UnmonitorInstancesResult, error) {
		items, err := monitoring(r, in.InstanceIds, "disabled")
		return &UnmonitorInstancesResult{InstanceMonitorings: items}, err
	})
	register(s, "ModifyPrivateDnsNameOptions", func(r request, in *ModifyPrivateDnsNameOptionsRequest) (*ModifyPrivateDnsNameOptionsResult, error) {
		v, err := get[instanceRecord](r, instances, in.InstanceId)
		if err != nil {
			return nil, err
		}
		o := v.PrivateDnsNameOptions
		o.HostnameType = fallback(in.PrivateDnsHostnameType, o.HostnameType)
		if in.EnableResourceNameDnsARecord != nil {
			o.EnableResourceNameDnsARecord = in.EnableResourceNameDnsARecord
		}
		if in.EnableResourceNameDnsAAAARecord != nil {
			o.EnableResourceNameDnsAAAARecord = in.EnableResourceNameDnsAAAARecord
		}
		return &ModifyPrivateDnsNameOptionsResult{Return: ptr(true)}, put(r, instances, v.InstanceId, v)
	})
}

func monitorDefault(typ string) string {
	if strings.HasPrefix(typ, "t2.") {
		return "standard"
	}
	for _, family := range []string{"t3.", "t3a.", "t4g."} {
		if strings.HasPrefix(typ, family) {
			return "unlimited"
		}
	}
	return ""
}

func monitoring(r request, ids []string, status string) ([]InstanceMonitoring, error) {
	var out []InstanceMonitoring
	for _, id := range ids {
		v, err := get[instanceRecord](r, instances, id)
		if err != nil {
			return nil, err
		}
		v.Monitoring = &Monitoring{State: status}
		if err := put(r, instances, id, v); err != nil {
			return nil, err
		}
		out = append(out, InstanceMonitoring{InstanceId: id, Monitoring: v.Monitoring})
	}
	return out, nil
}

func newProfileAssociation(r request, v instanceRecord) *IamInstanceProfileAssociation {
	return &IamInstanceProfileAssociation{AssociationId: id("iip-assoc"), InstanceId: v.InstanceId, IamInstanceProfile: v.IamInstanceProfile, State: "associated", Timestamp: stamp(r.s.now())}
}

func profileAssociation(r request, id string) (instanceRecord, error) {
	items, err := records[instanceRecord](r, instances)
	if err != nil {
		return instanceRecord{}, err
	}
	for _, item := range items {
		v := item.data
		if v.ProfileAssociation != nil && v.ProfileAssociation.AssociationId == id {
			return v, nil
		}
	}
	return instanceRecord{}, fault("InvalidAssociationID.NotFound", "The association '%s' does not exist.", id)
}

func changeProfile(r request, v *instanceRecord, spec *IamInstanceProfileSpecification) (*IamInstanceProfileAssociation, error) {
	if spec == nil {
		return nil, invalid("An IAM instance profile is required.")
	}
	name := fallback(spec.Arn, spec.Name)
	p, err := resolveProfile(r.s, r.account, name)
	if err != nil {
		return nil, invalid("Invalid instance profile %s: %v", name, err)
	}
	if err := checkProfileRole(r, p); err != nil {
		return nil, err
	}
	v.ProfileName = name
	v.IamInstanceProfile = &IamInstanceProfile{Arn: p.Arn, Id: p.ID}
	v.ProfileAssociation = newProfileAssociation(r, *v)
	if err := put(r, instances, v.InstanceId, v); err != nil {
		return nil, err
	}
	if g := r.s.guests[v.InstanceId]; g != nil {
		g.profileName.Store(ptr(name))
	}
	return v.ProfileAssociation, nil
}

func checkProfileRole(r request, profile Profile) error {
	if profile.RoleArn != "" && r.s.options.CheckProfileRole != nil {
		return r.s.options.CheckProfileRole(r.ctx, profile.RoleArn)
	}
	return nil
}
