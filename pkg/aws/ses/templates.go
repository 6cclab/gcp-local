package ses

import (
	"bytes"
	"encoding/json"
	"fmt"
	"mime/multipart"
	"mime/quotedprintable"
	"net/textproto"
	"sort"
	"strings"

	"github.com/6cclab/stackyard/pkg/aws/protocol"
)

type storedTemplate struct {
	Template
	Created protocol.Time
	Tags    []resourceTag
}

type templateNode struct {
	text, path, block string

	children, alternate []templateNode
}

func parseTemplate(input *string, block string, depth int) ([]templateNode, string, error) {
	if depth > 100 {
		return nil, "", protocol.Invalid("Template blocks are nested too deeply.")
	}
	var nodes []templateNode
	for *input != "" {
		text, rest, found := strings.Cut(*input, "{{")
		nodes = append(nodes, templateNode{text: text})
		*input = rest
		if !found {
			break
		}
		closing := "}}"
		if strings.HasPrefix(rest, "{") {
			closing = "}}}"
			rest = rest[1:]
		}
		expr, rest, found := strings.Cut(rest, closing)
		if !found {
			return nil, "", protocol.Invalid("Unclosed template expression.")
		}
		*input = rest
		expr = strings.TrimSpace(expr)
		switch {
		case expr == "else" && block != "":
			return nodes, "else", nil
		case strings.HasPrefix(expr, "/"):
			if expr[1:] != block || block == "" {
				return nil, "", protocol.Invalid("Unexpected template expression %s.", expr)
			}
			return nodes, "end", nil
		case strings.HasPrefix(expr, "#"):
			kind, path, _ := strings.Cut(expr[1:], " ")
			if kind != "if" && kind != "each" {
				return nil, "", protocol.Invalid("Unsupported template block %s.", kind)
			}
			children, end, err := parseTemplate(input, kind, depth+1)
			if err != nil {
				return nil, "", err
			}
			n := templateNode{path: strings.TrimSpace(path), block: kind, children: children}
			if end == "else" {
				n.alternate, end, err = parseTemplate(input, kind, depth+1)
				if err != nil {
					return nil, "", err
				}
				if end != "end" {
					return nil, "", protocol.Invalid("Unexpected else in template block %s.", kind)
				}
			}
			nodes = append(nodes, n)
		default:
			nodes = append(nodes, templateNode{path: expr})
		}
	}
	if block != "" {
		return nil, "", protocol.Invalid("Unclosed template block %s.", block)
	}
	return nodes, "", nil
}

type templateScope struct {
	value  any
	parent *templateScope
	index  any
}

func (s *templateScope) lookup(path string) (any, bool) {
	for strings.HasPrefix(path, "../") {
		s = s.parent
		if s == nil {
			return nil, false
		}
		path = path[3:]
	}
	if path == "this" || path == "." {
		return s.value, true
	}
	if path == "@index" || path == "@key" {
		return s.index, s.index != nil
	}
	value := s.value
	for _, key := range strings.Split(strings.TrimPrefix(path, "this."), ".") {
		object, _ := value.(map[string]any)
		var ok bool
		value, ok = object[key]
		if !ok {
			return nil, false
		}
	}
	return value, true
}

func truthy(v any) bool {
	switch v := v.(type) {
	case nil:
		return false
	case bool:
		return v
	case string:
		return v != ""
	case float64:
		return v != 0
	case []any:
		return len(v) != 0
	default:
		return true
	}
}

func writeTemplate(out *strings.Builder, nodes []templateNode, scope *templateScope) error {
	for _, n := range nodes {
		if n.path == "" && n.block == "" {
			out.WriteString(n.text)
			continue
		}
		v, ok := scope.lookup(n.path)
		if !ok {
			return protocol.Errorf(400, "MissingRenderingAttributeException", "Attribute '%s' is not present in the rendering data.", n.path)
		}
		switch n.block {
		case "if":
			branch := n.alternate
			if truthy(v) {
				branch = n.children
			}
			if err := writeTemplate(out, branch, scope); err != nil {
				return err
			}
		case "each":
			if err := writeEach(out, n, scope, v); err != nil {
				return err
			}
		default:
			if v != nil {
				out.WriteString(fmt.Sprint(v))
			}
		}
	}
	return nil
}

func writeEach(out *strings.Builder, n templateNode, scope *templateScope, v any) error {
	switch v := v.(type) {
	case []any:
		if len(v) > 0 {
			for index, item := range v {
				if err := writeTemplate(out, n.children, &templateScope{item, scope, index}); err != nil {
					return err
				}
			}
			return nil
		}
	case map[string]any:
		if len(v) > 0 {
			keys := make([]string, 0, len(v))
			for k := range v {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			for _, key := range keys {
				if err := writeTemplate(out, n.children, &templateScope{v[key], scope, key}); err != nil {
					return err
				}
			}
			return nil
		}
	}
	return writeTemplate(out, n.alternate, scope)
}

func render(t Template, data string) (Template, error) {
	values := map[string]any{}
	if data != "" {
		if err := json.Unmarshal([]byte(data), &values); err != nil {
			return Template{}, protocol.Invalid("Invalid template data: %v", err)
		}
	}
	for _, part := range []*string{&t.SubjectPart, &t.TextPart, &t.HtmlPart} {
		input := *part
		nodes, _, err := parseTemplate(&input, "", 0)
		if err != nil {
			return Template{}, err
		}
		var out strings.Builder
		if err := writeTemplate(&out, nodes, &templateScope{value: values}); err != nil {
			return Template{}, err
		}
		*part = out.String()
	}
	return t, nil
}

func renderedMIME(t Template) (string, error) {
	var buf bytes.Buffer
	w := multipart.NewWriter(&buf)
	subject := strings.NewReplacer("\r", "", "\n", " ").Replace(t.SubjectPart)
	fmt.Fprintf(&buf, "Subject: %s\r\nMIME-Version: 1.0\r\nContent-Type: multipart/alternative; boundary=%q\r\n\r\n", subject, w.Boundary())
	for _, part := range []struct{ kind, content string }{{"plain", t.TextPart}, {"html", t.HtmlPart}} {
		if part.content == "" {
			continue
		}
		header := textproto.MIMEHeader{"Content-Type": {"text/" + part.kind + "; charset=UTF-8"}, "Content-Transfer-Encoding": {"quoted-printable"}}
		dst, err := w.CreatePart(header)
		if err != nil {
			return "", err
		}
		q := quotedprintable.NewWriter(dst)
		if _, err := q.Write([]byte(part.content)); err != nil {
			return "", err
		}
		if err := q.Close(); err != nil {
			return "", err
		}
	}
	if err := w.Close(); err != nil {
		return "", err
	}
	return buf.String(), nil
}

func getTemplate(d dataStore, name, code string) (storedTemplate, error) {
	var t storedTemplate
	err := require(d, "template", name, &t, code)
	return t, err
}

func updateTemplate(d dataStore, t Template, code string) error {
	stored, err := getTemplate(d, t.TemplateName, code)
	if err != nil {
		return err
	}
	stored.Template = t
	return d.put("template", t.TemplateName, stored)
}

func (s *Service) registerQueryTemplates() {
	queryOp(s, "CreateTemplate", func(d dataStore, in *CreateTemplateRequest, _ *CreateTemplateResponse) error {
		return create(d, "template", in.Template.TemplateName, storedTemplate{Template: in.Template, Created: protocol.At(s.now())}, "AlreadyExists")
	})
	queryOp(s, "GetTemplate", func(d dataStore, in *GetTemplateRequest, out *GetTemplateResponse) error {
		t, err := getTemplate(d, in.TemplateName, "TemplateDoesNotExist")
		out.Template = t.Template
		return err
	})
	queryOp(s, "UpdateTemplate", func(d dataStore, in *UpdateTemplateRequest, _ *UpdateTemplateResponse) error {
		return updateTemplate(d, in.Template, "TemplateDoesNotExist")
	})
	queryOp(s, "DeleteTemplate", func(d dataStore, in *DeleteTemplateRequest, _ *DeleteTemplateResponse) error {
		return d.delete("template", in.TemplateName)
	})
	queryOp(s, "ListTemplates", func(d dataStore, in *ListTemplatesRequest, out *ListTemplatesResponse) error {
		templates, err := list[storedTemplate](d, "template")
		if err != nil {
			return err
		}
		templates, out.NextToken, err = page(templates, in.NextToken, in.MaxItems)
		for _, t := range templates {
			out.TemplatesMetadata = append(out.TemplatesMetadata, TemplateMetadata{t.TemplateName, t.Created})
		}
		return err
	})
	queryOp(s, "TestRenderTemplate", func(d dataStore, in *TestRenderTemplateRequest, out *TestRenderTemplateResponse) error {
		var err error
		out.RenderedTemplate, err = testRender(d, in.TemplateName, in.TemplateData, "TemplateDoesNotExist")
		return err
	})
}

func testRender(d dataStore, name, data, code string) (string, error) {
	t, err := getTemplate(d, name, code)
	if err != nil {
		return "", err
	}
	rendered, err := render(t.Template, data)
	if err != nil {
		return "", err
	}
	return renderedMIME(rendered)
}
