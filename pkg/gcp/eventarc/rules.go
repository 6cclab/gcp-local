package eventarc

// The rules Eventarc applies to triggers, as pure functions.

import (
	"net/url"
	"regexp"
	"strings"

	"cloud.google.com/go/eventarc/apiv1/eventarcpb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/6cclab/stackyard/pkg/gcp/eventpattern"
	"github.com/6cclab/stackyard/pkg/gcp/events"
	"github.com/6cclab/stackyard/pkg/gcp/firestore"
	"github.com/6cclab/stackyard/pkg/gcp/gcplocal"
)

var (
	locationPattern  = regexp.MustCompile(`^[a-z]+(-[a-z]+)*[0-9]*$`)
	triggerIDPattern = regexp.MustCompile(`^[a-z]([a-z0-9-]{0,61}[a-z0-9])?$`)
	topicPattern     = regexp.MustCompile(`^projects/[a-z][a-z0-9-]{4,28}[a-z0-9]/topics/[A-Za-z][A-Za-z0-9._~%+-]{2,254}$`)
)

// triggerName is projects/{project}/locations/{location}/triggers/{id}.
type triggerName struct{ Project, Location, ID string }

func (n triggerName) String() string {
	return "projects/" + n.Project + "/locations/" + n.Location + "/triggers/" + n.ID
}

func parseLocation(parent string) (project, location string, err error) {
	p := strings.Split(parent, "/")
	if len(p) != 4 || p[0] != "projects" || p[2] != "locations" || gcplocal.ValidateProjectID(p[1]) != nil || !locationPattern.MatchString(p[3]) {
		return "", "", status.Errorf(codes.InvalidArgument, "Invalid parent %q: use projects/PROJECT_ID/locations/LOCATION.", parent)
	}
	return p[1], p[3], nil
}

func parseTriggerName(name string) (triggerName, error) {
	p := strings.Split(name, "/")
	if len(p) != 6 || p[4] != "triggers" {
		return triggerName{}, status.Errorf(codes.InvalidArgument, "Invalid trigger name %q: use projects/PROJECT_ID/locations/LOCATION/triggers/TRIGGER_ID.", name)
	}
	project, location, err := parseLocation(strings.Join(p[:4], "/"))
	if err != nil {
		return triggerName{}, err
	}
	if !triggerIDPattern.MatchString(p[5]) {
		return triggerName{}, status.Errorf(codes.InvalidArgument, "Invalid trigger ID %q: use lowercase letters, digits and hyphens, starting with a letter.", p[5])
	}
	return triggerName{project, location, p[5]}, nil
}

// source is what a trigger listens to: its event type, the bucket of a
// Cloud Storage trigger, and a Firestore trigger's documents (with whether
// failed events are retried, which the emulator's trigger records).
type source struct {
	EventType, Bucket, Topic, Channel string
	NamePattern                       string
	Firestore                         firestore.Trigger
}

// sourceOf reads and checks a trigger's event filters and transport.
func sourceOf(t *eventarcpb.Trigger) (source, error) {
	src := source{Channel: t.GetChannel()}
	other := map[string]string{}
	var rest []firestore.Filter // for a Firestore trigger
	for _, f := range t.EventFilters {
		switch f.Attribute {
		case "type":
			src.EventType = f.Value
		case "bucket":
			src.Bucket = f.Value
		default:
			other[f.Attribute] = f.Value
			rest = append(rest, firestore.Filter{Attribute: f.Attribute, Value: f.Value, Operator: f.Operator})
			continue
		}
		if f.Operator != "" {
			return src, status.Errorf(codes.Unimplemented, "gcp-local matches the %s event filter exactly; the %s operator isn't emulated.", f.Attribute, f.Operator)
		}
	}
	isFirestore := firestore.EventType(src.EventType)
	_, isStorage := events.StorageNotifications[src.EventType]
	if !isFirestore {
		for _, f := range rest {
			if isStorage && f.Attribute == "name" && f.Operator == "match-path-pattern" {
				src.NamePattern = f.Value
				continue
			}
			if f.Operator != "" && !(f.Operator == "match-path-pattern" && f.Attribute == "resourceName" && src.EventType == auditWritten && src.Channel == "") {
				return src, status.Errorf(codes.Unimplemented, "gcp-local matches event filters exactly; the %s operator isn't emulated for %s.", f.Operator, src.EventType)
			}
		}
	}
	src.Topic = t.GetTransport().GetPubsub().GetTopic()
	switch {
	case src.EventType == "":
		return src, status.Error(codes.InvalidArgument, "The trigger needs an event filter on type, like google.cloud.pubsub.topic.v1.messagePublished.")
	case src.Channel != "":
		if src.Bucket != "" || src.Topic != "" {
			return src, status.Error(codes.InvalidArgument, "Channel triggers cannot specify a bucket or transport topic.")
		}
	case src.EventType == auditWritten:
		if src.Topic != "" || src.Bucket != "" || other["serviceName"] == "" || other["methodName"] == "" {
			return src, status.Error(codes.InvalidArgument, "Audit log triggers require serviceName and methodName filters.")
		}
		for _, f := range rest {
			switch f.Attribute {
			case "resourceName":
				if f.Operator == "match-path-pattern" && !eventpattern.Valid(f.Value) {
					return src, status.Errorf(codes.InvalidArgument, "Invalid resourceName path pattern %q.", f.Value)
				}
			case "serviceName", "methodName":
			default:
				return src, status.Errorf(codes.InvalidArgument, "Invalid audit log filter %q.", f.Attribute)
			}
		}
	case src.EventType == events.PubSubPublished:
		if src.Bucket != "" || len(rest) > 0 {
			return src, status.Error(codes.InvalidArgument, "A Pub/Sub trigger filters on type only; its topic goes in transport.pubsub.topic.")
		}
		if src.Topic != "" && !topicPattern.MatchString(src.Topic) {
			return src, status.Errorf(codes.InvalidArgument, "Invalid topic %q: use projects/PROJECT_ID/topics/TOPIC_ID.", src.Topic)
		}
	case isFirestore:
		if src.Bucket != "" || src.Topic != "" {
			return src, status.Error(codes.InvalidArgument, "A Firestore trigger filters on type, database, namespace and document; it takes no bucket or transport topic.")
		}
		ft, err := firestore.NewTrigger(src.EventType, rest)
		if err != nil {
			return src, err
		}
		ft.Retry = t.GetRetryPolicy().GetMaxAttempts() != 1
		src.Firestore = ft
	case isStorage:
		if src.Bucket == "" || len(rest) > 1 || (len(rest) == 1 && src.NamePattern == "") {
			return src, status.Error(codes.InvalidArgument, "A Cloud Storage trigger requires type and bucket and accepts a name path pattern.")
		}
		if src.Topic != "" {
			return src, status.Error(codes.InvalidArgument, "A Cloud Storage trigger can't take a transport topic: Eventarc makes its own.")
		}
	default:
		return src, status.Errorf(codes.Unimplemented, "gcp-local routes Pub/Sub messages, Cloud Storage object events and Firestore document events; %s triggers aren't emulated.", src.EventType)
	}
	return src, nil
}

// checkDestination checks where a trigger delivers, and fills the Cloud Run
// region.
func checkDestination(t *eventarcpb.Trigger, location string) error {
	d := t.GetDestination()
	switch {
	case d.GetCloudRun() != nil:
		cr := d.GetCloudRun()
		if cr.Service == "" {
			return status.Error(codes.InvalidArgument, "destination.cloud_run needs a service.")
		}
		if cr.Region == "" {
			cr.Region = location
		}
		if cr.Path != "" && !strings.HasPrefix(cr.Path, "/") {
			return status.Errorf(codes.InvalidArgument, "destination.cloud_run.path %q must start with /.", cr.Path)
		}
	case d.GetHttpEndpoint() != nil:
		u, err := url.Parse(d.GetHttpEndpoint().Uri)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return status.Errorf(codes.InvalidArgument, "Invalid destination.http_endpoint.uri %q: use an http or https URL.", d.GetHttpEndpoint().Uri)
		}
	case d.GetWorkflow() != "":
		if !resourceDestination(d.GetWorkflow(), "workflows") {
			return status.Error(codes.InvalidArgument, "Invalid destination workflow name.")
		}
	case d.GetCloudFunction() != "":
		if !resourceDestination(d.GetCloudFunction(), "functions") {
			return status.Error(codes.InvalidArgument, "Invalid destination function name.")
		}
	case d.GetGke() != nil:
		g := d.GetGke()
		if g.Cluster == "" || g.Location == "" || g.Namespace == "" || g.Service == "" {
			return status.Error(codes.InvalidArgument, "A GKE destination needs a cluster, location, namespace and service.")
		}
	case d == nil:
		return status.Error(codes.InvalidArgument, "The trigger needs a destination.")
	default:
		return status.Error(codes.InvalidArgument, "The trigger needs a destination.")
	}
	return nil
}

// providers are the event providers gcp-local routes.
var providers = []*eventarcpb.Provider{
	{Name: "cloudaudit.googleapis.com", DisplayName: "Cloud Audit Logs", EventTypes: []*eventarcpb.EventType{
		{Type: auditWritten, FilteringAttributes: []*eventarcpb.FilteringAttribute{
			{Attribute: "type", Required: true}, {Attribute: "serviceName", Required: true}, {Attribute: "methodName", Required: true},
			{Attribute: "resourceName", PathPatternSupported: true},
		}},
	}},

	{Name: "pubsub.googleapis.com", DisplayName: "Cloud Pub/Sub", EventTypes: []*eventarcpb.EventType{
		{Type: events.PubSubPublished, Description: "A message is published to the specified Pub/Sub topic.",
			FilteringAttributes: []*eventarcpb.FilteringAttribute{{Attribute: "type", Required: true}}},
	}},
	{Name: "firestore.googleapis.com", DisplayName: "Cloud Firestore", EventTypes: func() []*eventarcpb.EventType {
		var out []*eventarcpb.EventType
		for _, t := range []string{"created", "updated", "deleted", "written"} {
			for _, suffix := range []string{"", ".withAuthContext"} {
				for _, event := range []struct {
					prefix, path string
					required     bool
				}{
					{"google.cloud.firestore.document.v1.", "document", true},
					{"google.cloud.datastore.entity.v1.", "entity", false},
				} {
					out = append(out, &eventarcpb.EventType{Type: event.prefix + t + suffix,
						FilteringAttributes: []*eventarcpb.FilteringAttribute{{Attribute: "type", Required: true}, {Attribute: "database", Required: true},
							{Attribute: event.path, Required: event.required, PathPatternSupported: true}, {Attribute: "namespace"}}})
				}
			}
		}
		return out
	}()},
	{Name: "storage.googleapis.com", DisplayName: "Cloud Storage", EventTypes: func() []*eventarcpb.EventType {
		var out []*eventarcpb.EventType
		for _, t := range []string{"finalized", "deleted", "archived", "metadataUpdated"} {
			out = append(out, &eventarcpb.EventType{Type: "google.cloud.storage.object.v1." + t,
				FilteringAttributes: []*eventarcpb.FilteringAttribute{{Attribute: "type", Required: true}, {Attribute: "bucket", Required: true}, {Attribute: "name", PathPatternSupported: true}}})
		}
		return out
	}()},
}
