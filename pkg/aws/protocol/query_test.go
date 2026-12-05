package protocol

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strings"
	"testing"
	"time"
)

type tag struct {
	Key   string `json:"Key"`
	Value string `json:"Value"`
}

type msgAttr struct {
	DataType    string `json:"DataType"`
	StringValue string `json:"StringValue,omitempty"`
}

type decodeIn struct {
	Name       string             `json:"Name"`
	Count      int                `json:"Count"`
	Enabled    *bool              `json:"Enabled"`
	Tags       []tag              `json:"Tags"`
	Names      []string           `json:"AttributeNames" query:"AttributeName,flat"`
	Attributes map[string]string  `json:"Attributes" query:"Attribute,flat,key=Name,value=Value"`
	Entries    map[string]string  `json:"Entries"`
	MsgAttrs   map[string]msgAttr `json:"MessageAttributes" query:"MessageAttribute,flat,key=Name,value=Value"`
	Body       []byte             `json:"Body"`
	At         Time               `json:"At"`
}

func TestDecodeQuery(t *testing.T) {
	form := url.Values{
		"Action":                               {"X"},
		"Name":                                 {"q"},
		"Count":                                {"3"},
		"Enabled":                              {"false"},
		"Tags.member.1.Key":                    {"env"},
		"Tags.member.1.Value":                  {"dev"},
		"Tags.member.2.Key":                    {"team"},
		"Tags.member.2.Value":                  {"a"},
		"AttributeName.1":                      {"All"},
		"AttributeName.2":                      {"Policy"},
		"Attribute.1.Name":                     {"DelaySeconds"},
		"Attribute.1.Value":                    {"5"},
		"Entries.entry.1.key":                  {"k"},
		"Entries.entry.1.value":                {"v"},
		"MessageAttribute.1.Name":              {"color"},
		"MessageAttribute.1.Value.DataType":    {"String"},
		"MessageAttribute.1.Value.StringValue": {"red"},
		"Body":                                 {"aGk="},
		"At":                                   {"2026-12-04T10:00:00Z"},
	}
	var got decodeIn
	if err := DecodeQuery(form, &got); err != nil {
		t.Fatal(err)
	}
	f := false
	want := decodeIn{
		Name: "q", Count: 3, Enabled: &f,
		Tags:       []tag{{"env", "dev"}, {"team", "a"}},
		Names:      []string{"All", "Policy"},
		Attributes: map[string]string{"DelaySeconds": "5"},
		Entries:    map[string]string{"k": "v"},
		MsgAttrs:   map[string]msgAttr{"color": {DataType: "String", StringValue: "red"}},
		Body:       []byte("hi"),
		At:         At(time.Date(2026, 12, 4, 10, 0, 0, 0, time.UTC)),
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got  %+v\nwant %+v", got, want)
	}
}

func TestDecodeQueryLeavesAbsentMembersZero(t *testing.T) {
	var got decodeIn
	if err := DecodeQuery(url.Values{"Name": {"q"}}, &got); err != nil {
		t.Fatal(err)
	}
	if got.Enabled != nil || got.Tags != nil || got.Attributes != nil {
		t.Errorf("absent members were set: %+v", got)
	}
}

func TestDecodeQueryRejectsBadNumber(t *testing.T) {
	var got decodeIn
	err := DecodeQuery(url.Values{"Count": {"many"}}, &got)
	if e := AsError(err); err == nil || e.Code != "ValidationError" {
		t.Fatalf("err = %v, want a ValidationError", err)
	}
}

type encodeOut struct {
	Arn      string            `json:"Arn"`
	Empty    string            `json:"Empty,omitempty"`
	Tags     []tag             `json:"Tags"`
	Flat     []string          `json:"Flat" query:",flat"`
	Attrs    map[string]string `json:"Attributes" query:"Attribute,flat,key=Name,value=Value"`
	Entries  map[string]string `json:"Entries"`
	Created  Time              `json:"Created"`
	Missing  *string           `json:"Missing"`
	Truncate bool              `json:"IsTruncated"`
	Escape   string            `json:"Escape"`
}

func TestEncodeQueryXML(t *testing.T) {
	var b bytes.Buffer
	EncodeQueryXML(&b, &encodeOut{
		Arn:     "arn:x",
		Tags:    []tag{{"a", "b"}},
		Flat:    []string{"u1", "u2"},
		Attrs:   map[string]string{"Z": "1", "A": "2"},
		Entries: map[string]string{"k": "v"},
		Created: At(time.Date(2026, 12, 4, 10, 0, 0, 0, time.UTC)),
		Escape:  `<a&b>`,
	})
	want := `<Arn>arn:x</Arn>` +
		`<Tags><member><Key>a</Key><Value>b</Value></member></Tags>` +
		`<Flat>u1</Flat><Flat>u2</Flat>` +
		`<Attribute><Name>A</Name><Value>2</Value></Attribute><Attribute><Name>Z</Name><Value>1</Value></Attribute>` +
		`<Entries><entry><key>k</key><value>v</value></entry></Entries>` +
		`<Created>2026-12-04T10:00:00.000Z</Created>` +
		`<IsTruncated>false</IsTruncated>` +
		`<Escape>&lt;a&amp;b&gt;</Escape>`
	if b.String() != want {
		t.Errorf("got\n%s\nwant\n%s", b.String(), want)
	}
}

func TestServeQueryEnvelopeAndErrors(t *testing.T) {
	tbl := NewTable("demo")
	Register(tbl, "Get", func(_ context.Context, in *struct {
		Name string `json:"Name"`
	}) (*struct {
		Name string `json:"Name"`
	}, error) {
		if in.Name == "" {
			return nil, NotFound("NoSuchEntity", "No such thing.")
		}
		return &struct {
			Name string `json:"Name"`
		}{in.Name}, nil
	})
	Register(tbl, "Delete", func(_ context.Context, _ *struct{}) (*struct{}, error) { return nil, nil })
	h := QueryHandler(tbl, "urn:demo")

	call := func(form string) *httptest.ResponseRecorder {
		r := httptest.NewRequest("POST", "/", strings.NewReader(form))
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}
	w := call("Action=Get&Name=x")
	if !strings.Contains(w.Body.String(), `<GetResponse xmlns="urn:demo"><GetResult><Name>x</Name></GetResult><ResponseMetadata>`) {
		t.Errorf("Get response:\n%s", w.Body)
	}
	w = call("Action=Delete")
	if strings.Contains(w.Body.String(), "DeleteResult") {
		t.Errorf("an empty output has a result element:\n%s", w.Body)
	}
	w = call("Action=Get")
	if w.Code != http.StatusNotFound || !strings.Contains(w.Body.String(), "<Type>Sender</Type><Code>NoSuchEntity</Code><Message>No such thing.</Message>") {
		t.Errorf("error response %d:\n%s", w.Code, w.Body)
	}
	w = call("Action=Nope")
	if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "InvalidAction") {
		t.Errorf("unknown action %d:\n%s", w.Code, w.Body)
	}
}

type namedEmpty struct{}

func TestNamedEmptyResults(t *testing.T) {
	tbl := NewTable("demo")
	tbl.NamedEmptyResults = true
	Register(tbl, "Verify", func(context.Context, *struct{}) (*namedEmpty, error) { return &namedEmpty{}, nil })
	Register(tbl, "Forget", func(context.Context, *struct{}) (*struct{}, error) { return nil, nil })
	h := QueryHandler(tbl, "urn:demo")
	for action, want := range map[string]bool{"Verify": true, "Forget": false} {
		r := httptest.NewRequest("POST", "/", strings.NewReader("Action="+action))
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if got := strings.Contains(w.Body.String(), "<"+action+"Result></"+action+"Result>"); got != want {
			t.Errorf("%s: result element %v, want %v:\n%s", action, got, want, w.Body)
		}
	}
}
