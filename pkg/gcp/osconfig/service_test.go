package osconfig

import (
	"errors"
	"testing"
	"time"

	api "cloud.google.com/go/osconfig/apiv1"
	pb "cloud.google.com/go/osconfig/apiv1/osconfigpb"
	"github.com/googleapis/gax-go/v2/apierror"
	"google.golang.org/api/option"
	"google.golang.org/genproto/googleapis/type/dayofweek"
	"google.golang.org/genproto/googleapis/type/timeofday"
	"google.golang.org/protobuf/types/known/fieldmaskpb"

	"github.com/6cclab/stackyard/pkg/gcp/rest/resttest"
)

func noError(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func httpCode(err error) int {
	var apiErr *apierror.APIError
	if errors.As(err, &apiErr) {
		return apiErr.HTTPCode()
	}
	return 0
}

func newClient(t *testing.T) *api.Client {
	t.Helper()
	now := time.Unix(1700000000, 0).UTC()
	s := Open(t.TempDir(), func() time.Time { return now })
	t.Cleanup(func() { noError(t, s.Close()) })
	h, err := s.Handler()
	noError(t, err)
	c, err := api.NewRESTClient(t.Context(), option.WithEndpoint("http://local"), option.WithHTTPClient(resttest.Client(h)), option.WithoutAuthentication())
	noError(t, err)
	t.Cleanup(func() { c.Close() })
	return c
}

// A weekly deployment for every VM.
func TestPatchDeploymentLifecycle(t *testing.T) {
	c := newClient(t)
	ctx := t.Context()
	const name = "projects/test-project/patchDeployments/dev-patch-deployment"
	weekly := &pb.PatchDeployment{
		InstanceFilter: &pb.PatchInstanceFilter{All: true},
		PatchConfig:    &pb.PatchConfig{Goo: &pb.GooSettings{}, RebootConfig: pb.PatchConfig_DEFAULT},
		Schedule: &pb.PatchDeployment_RecurringSchedule{RecurringSchedule: &pb.RecurringSchedule{
			Frequency: pb.RecurringSchedule_WEEKLY, TimeOfDay: &timeofday.TimeOfDay{Hours: 2},
			ScheduleConfig: &pb.RecurringSchedule_Weekly{Weekly: &pb.WeeklySchedule{DayOfWeek: dayofweek.DayOfWeek_SUNDAY}},
		}},
	}
	d, err := c.CreatePatchDeployment(ctx, &pb.CreatePatchDeploymentRequest{Parent: "projects/test-project", PatchDeploymentId: "dev-patch-deployment", PatchDeployment: weekly})
	noError(t, err)
	if d.Name != name || d.State != pb.PatchDeployment_ACTIVE || d.CreateTime == nil || d.PatchConfig.GetGoo() == nil ||
		d.GetRecurringSchedule().GetWeekly().GetDayOfWeek() != dayofweek.DayOfWeek_SUNDAY {
		t.Fatalf("created: %v", d)
	}
	got, err := c.GetPatchDeployment(ctx, &pb.GetPatchDeploymentRequest{Name: name})
	noError(t, err)
	if got.Name != name || got.GetRecurringSchedule().GetTimeOfDay().GetHours() != 2 {
		t.Fatalf("get: %v", got)
	}
	if _, err := c.CreatePatchDeployment(ctx, &pb.CreatePatchDeploymentRequest{Parent: "projects/test-project", PatchDeploymentId: "dev-patch-deployment", PatchDeployment: weekly}); httpCode(err) != 409 {
		t.Fatalf("duplicate: %v", err)
	}
	if _, err := c.CreatePatchDeployment(ctx, &pb.CreatePatchDeploymentRequest{Parent: "projects/test-project", PatchDeploymentId: "no-schedule", PatchDeployment: &pb.PatchDeployment{InstanceFilter: &pb.PatchInstanceFilter{All: true}}}); httpCode(err) != 400 {
		t.Fatalf("no schedule: %v", err)
	}

	paused, err := c.PausePatchDeployment(ctx, &pb.PausePatchDeploymentRequest{Name: name})
	noError(t, err)
	if paused.State != pb.PatchDeployment_PAUSED {
		t.Fatalf("paused: %v", paused)
	}
	if _, err := c.PausePatchDeployment(ctx, &pb.PausePatchDeploymentRequest{Name: name}); httpCode(err) != 400 {
		t.Fatalf("pause twice: %v", err)
	}
	resumed, err := c.ResumePatchDeployment(ctx, &pb.ResumePatchDeploymentRequest{Name: name})
	noError(t, err)
	if resumed.State != pb.PatchDeployment_ACTIVE {
		t.Fatalf("resumed: %v", resumed)
	}

	updated, err := c.UpdatePatchDeployment(ctx, &pb.UpdatePatchDeploymentRequest{
		PatchDeployment: &pb.PatchDeployment{Name: name, Description: "weekly"},
		UpdateMask:      &fieldmaskpb.FieldMask{Paths: []string{"description"}},
	})
	noError(t, err)
	if updated.Description != "weekly" || updated.GetRecurringSchedule() == nil {
		t.Fatalf("updated: %v", updated)
	}

	list, err := c.ListPatchDeployments(ctx, &pb.ListPatchDeploymentsRequest{Parent: "projects/test-project"}).Next()
	noError(t, err)
	if list.Name != name {
		t.Fatalf("list: %v", list)
	}

	noError(t, c.DeletePatchDeployment(ctx, &pb.DeletePatchDeploymentRequest{Name: name}))
	if _, err := c.GetPatchDeployment(ctx, &pb.GetPatchDeploymentRequest{Name: name}); httpCode(err) != 404 {
		t.Fatalf("get after delete: %v", err)
	}
}
