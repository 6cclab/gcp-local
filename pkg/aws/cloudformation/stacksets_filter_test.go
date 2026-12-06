package cloudformation

import (
	"reflect"
	"strings"
	"testing"
)

func TestFilterAccounts(t *testing.T) {
	members := []string{"333333333333", "111111111111", "222222222222"}
	listed := []string{"222222222222", "444444444444", "222222222222"}
	for _, c := range []struct {
		filter string
		listed []string
		want   []string
	}{
		{"", nil, []string{"111111111111", "222222222222", "333333333333"}},
		{"NONE", nil, []string{"111111111111", "222222222222", "333333333333"}},
		{"INTERSECTION", listed, []string{"222222222222"}},
		{"DIFFERENCE", listed, []string{"111111111111", "333333333333"}},
		{"UNION", listed, []string{"111111111111", "222222222222", "333333333333", "444444444444"}},
		{"INTERSECTION", []string{"999999999999"}, nil},
	} {
		got, err := filterAccounts(members, c.filter, c.listed)
		if err != nil || !reflect.DeepEqual(got, c.want) {
			t.Errorf("filter %q with %v = %v, %v; want %v", c.filter, c.listed, got, err, c.want)
		}
	}
	if _, err := filterAccounts(members, "NONE", listed); err == nil || !strings.Contains(err.Error(), "AccountFilterType") {
		t.Errorf("NONE with accounts error = %v", err)
	}
	if _, err := filterAccounts(members, "SOME", nil); err == nil {
		t.Error("an unknown filter was accepted")
	}
}

func TestForgetUnits(t *testing.T) {
	r := &stackSetRecord{Groups: []targetGroup{
		{OrganizationalUnitIds: []string{"ou-a", "ou-b"}, Regions: []string{"us-east-1", "eu-west-1"}},
		{OrganizationalUnitIds: []string{"ou-c"}, Regions: []string{"us-east-1"}},
	}}
	// Deleting one region leaves the unit covered in the other.
	r.forgetUnits([]string{"ou-a"}, []string{"us-east-1"})
	if want := []string{"eu-west-1"}; !reflect.DeepEqual(r.Groups[0].Regions, want) || len(r.Groups[0].OrganizationalUnitIds) != 2 {
		t.Fatalf("groups = %+v", r.Groups)
	}
	// Deleting every region removes the unit.
	r.forgetUnits([]string{"ou-a"}, nil)
	if want := []string{"ou-b"}; !reflect.DeepEqual(r.Groups[0].OrganizationalUnitIds, want) || len(r.Groups) != 2 {
		t.Fatalf("groups = %+v", r.Groups)
	}
}
