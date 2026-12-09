package ses

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"

	"github.com/6cclab/stackyard/pkg/aws/protocol"
)

type restRoute struct {
	pattern, op string
	query       []queryParam
}

type queryParam struct {
	name, kind string
}

func (s *Service) restHandler() http.Handler {
	mux := http.NewServeMux()
	for _, route := range restRoutes {
		mux.HandleFunc(route.pattern, func(w http.ResponseWriter, r *http.Request) {
			s.callREST(w, r, route)
		})
	}
	return mux
}

func (s *Service) callREST(w http.ResponseWriter, r *http.Request, route restRoute) {
	in := document{}
	if r.Body != nil {
		dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 32<<20))
		if err := dec.Decode(&in); err != nil && err != io.EOF {
			protocol.WriteJSONError(w, "application/json", protocol.Errorf(400, "BadRequestException", "Invalid request body: %v", err))
			return
		}
		if in == nil {
			in = document{}
		}
	}
	for _, part := range strings.Split(route.pattern, "/") {
		if strings.HasPrefix(part, "{") {
			name := strings.Trim(part, "{}")
			in[name] = r.PathValue(name)
		}
	}
	for _, q := range route.query {
		values := r.URL.Query()[q.name]
		if len(values) == 0 {
			continue
		}
		switch q.kind {
		case "integer":
			n, err := strconv.Atoi(values[0])
			if err != nil {
				protocol.WriteJSONError(w, "application/json", protocol.Errorf(400, "BadRequestException", "Invalid %s.", q.name))
				return
			}
			in[q.name] = n
		case "list":
			in[q.name] = values
		default:
			in[q.name] = values[0]
		}
	}
	body, err := json.Marshal(in)
	if err != nil {
		protocol.WriteJSONError(w, "application/json", protocol.AsError(err))
		return
	}
	out, err := s.rest.CallJSON(r.Context(), route.op, body)
	if err != nil {
		protocol.WriteJSONError(w, "application/json", protocol.AsError(err))
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("X-Amzn-Requestid", protocol.RequestID())
	w.Write(out)
}

func stringField(d document, key string) string {
	value, _ := d[key].(string)
	return value
}

func object(value any) document {
	m, _ := value.(map[string]any)
	return m
}

func convert(value any, out any) error {
	body, err := json.Marshal(value)
	if err != nil {
		return err
	}
	return json.Unmarshal(body, out)
}

func paginateREST[T any](items []T, in document, out document, key string) error {
	size, _ := in["PageSize"].(float64)
	items, next, err := page(items, stringField(in, "NextToken"), int(size))
	if err != nil {
		return err
	}
	out[key] = items
	if next != "" {
		out["NextToken"] = next
	}
	return nil
}

func restOp(s *Service, name string, f func(dataStore, document, document) error) {
	protocol.Register(s.rest, name, func(ctx context.Context, in *document) (*document, error) {
		out := document{}
		err := s.inStore(ctx, func(d dataStore) error { return f(d, *in, out) })
		return &out, err
	})
}

func (s *Service) registerREST() {
	s.registerRESTIdentities()
	s.registerRESTTemplates()
	s.registerRESTConfigurations()
	s.registerRESTAccount()
	s.registerRESTSuppression()
	s.registerRESTTags()
	protocol.Register(s.rest, "SendEmail", s.sendREST)
	// Expose non-overlapping query operations through the console as well.
	for _, name := range s.query.Names() {
		if _, ok := s.rest.Op(name); !ok {
			s.rest.Include(s.query, name)
		}
	}
	for _, route := range restRoutes {
		if _, ok := s.rest.Op(route.op); !ok {
			panic(fmt.Sprintf("SES REST route for unregistered operation %s", route.op))
		}
	}
}

type sendRESTInput struct {
	FromEmailAddress string
	Destination      Destination
	Content          struct {
		Simple   *Message
		Raw      *RawMessage
		Template *struct {
			TemplateName, TemplateArn, TemplateData string
			TemplateContent                         *struct{ Subject, Text, Html string }
		}
	}
	EmailTags            []MessageTag
	ConfigurationSetName string
}

func (s *Service) sendREST(ctx context.Context, in *sendRESTInput) (*SendEmailResponse, error) {
	out := new(SendEmailResponse)
	err := s.inStore(ctx, func(d dataStore) error {
		m := outgoing{source: in.FromEmailAddress, to: recipients(in.Destination), configuration: in.ConfigurationSetName, tags: in.EmailTags}
		switch {
		case in.Content.Simple != nil:
			simple := in.Content.Simple
			m.subject, m.text, m.html = simple.Subject.Data, simple.Body.Text.Data, simple.Body.Html.Data
		case in.Content.Raw != nil:
			m.raw = in.Content.Raw.Data
			if err := rawEmail(&m); err != nil {
				return err
			}
		case in.Content.Template != nil:
			t := in.Content.Template
			if t.TemplateContent != nil {
				content := t.TemplateContent
				if err := renderOutgoing(&m, Template{SubjectPart: content.Subject, TextPart: content.Text, HtmlPart: content.Html}, t.TemplateData); err != nil {
					return err
				}
			} else if err := applyTemplate(d, &m, t.TemplateName, t.TemplateArn, t.TemplateData, "NotFoundException"); err != nil {
				return err
			}
		default:
			return protocol.Errorf(400, "BadRequestException", "Email content is required.")
		}
		var err error
		out.MessageId, err = s.send(d, m, "NotFoundException")
		return err
	})
	if err == nil {
		s.deliverEvents(ctx, protocol.CallerFrom(ctx).Account)
	}
	return out, err
}
