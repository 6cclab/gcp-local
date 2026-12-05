package ses

import (
	"reflect"
	"testing"
)

func TestClassify(t *testing.T) {
	for _, tc := range []struct {
		recipient  string
		suppressed bool
		kind, sub  string
	}{
		{"person@example.test", false, "Delivery", ""},
		{"person@example.test", true, "Bounce", "OnAccountSuppressionList"},
		{"bounce@simulator.amazonses.com", false, "Bounce", "General"},
		{"Bounce+label@Simulator.amazonses.com", false, "Bounce", "General"},
		{"Someone <complaint@simulator.amazonses.com>", false, "Complaint", ""},
		{"suppressionlist@simulator.amazonses.com", false, "Bounce", "OnAccountSuppressionList"},
		{"success@simulator.amazonses.com", false, "Delivery", ""},
		{"ooto@simulator.amazonses.com", false, "Delivery", ""},
	} {
		got := classify(tc.recipient, tc.suppressed)
		if got.Kind != tc.kind || got.SubType != tc.sub || got.Recipient != tc.recipient {
			t.Errorf("classify(%q, %v) = %+v, want %s %s", tc.recipient, tc.suppressed, got, tc.kind, tc.sub)
		}
	}
}

func TestSendEventsGroupRecipients(t *testing.T) {
	n := 0
	outcomes := []outcome{
		{"a@x.test", "Delivery", ""}, {"b@x.test", "Bounce", "General"}, {"c@x.test", "Bounce", "OnAccountSuppressionList"},
		{"d@x.test", "Bounce", "General"}, {"e@x.test", "Complaint", ""}, {"f@x.test", "Delivery", ""},
	}
	events := sendEvents(outcomes, "stamp", func() string { n++; return "feedback" })
	var got []string
	for _, e := range events {
		got = append(got, e.kind)
		switch e.kind {
		case "Delivery":
			if !reflect.DeepEqual(e.recipients, []string{"a@x.test", "f@x.test"}) {
				t.Errorf("delivered = %v", e.recipients)
			}
		case "Bounce":
			if e.detail["bounceSubType"] == "General" && !reflect.DeepEqual(e.recipients, []string{"b@x.test", "d@x.test"}) {
				t.Errorf("general bounces = %v", e.recipients)
			}
		}
	}
	if want := []string{"Send", "Delivery", "Bounce", "Bounce", "Complaint"}; !reflect.DeepEqual(got, want) {
		t.Errorf("events = %v, want %v", got, want)
	}
}

func TestRecipientMatches(t *testing.T) {
	for _, tc := range []struct {
		recipients []string
		address    string
		want       bool
	}{
		{nil, "anyone@example.test", true},
		{[]string{"inbox@example.test"}, "INBOX@example.test", true},
		{[]string{"inbox@example.test"}, "other@example.test", false},
		{[]string{"example.test"}, "anyone@example.test", true},
		{[]string{"example.test"}, "anyone@mail.example.test", false},
		{[]string{".example.test"}, "anyone@mail.example.test", true},
		{[]string{".example.test"}, "anyone@example.test", false},
		{[]string{"other.test", "inbox@example.test"}, "inbox@example.test", true},
	} {
		if got := recipientMatches(ReceiptRule{Recipients: tc.recipients}, tc.address); got != tc.want {
			t.Errorf("recipientMatches(%v, %q) = %v, want %v", tc.recipients, tc.address, got, tc.want)
		}
	}
}

func TestParseHeaders(t *testing.T) {
	raw := []byte("Return-Path: <a@x.test>\r\nSubject: one\r\n two\r\nFrom: A <a@x.test>\r\n\r\nSubject: in the body\r\n")
	want := []mailHeader{{"Return-Path", "<a@x.test>"}, {"Subject", "one two"}, {"From", "A <a@x.test>"}}
	if got := parseHeaders(raw); !reflect.DeepEqual(got, want) {
		t.Errorf("headers = %+v, want %+v", got, want)
	}
}

func TestSMTPPath(t *testing.T) {
	for _, tc := range []struct {
		arg, prefix, want string
		ok                bool
	}{
		{"FROM:<a@x.test>", "FROM:", "a@x.test", true},
		{"from:<a@x.test> SIZE=100", "FROM:", "a@x.test", true},
		{"FROM:<>", "FROM:", "", true},
		{"TO: <b@x.test>", "TO:", "b@x.test", true},
		{"TO:b@x.test", "TO:", "", false},
		{"FROM:<a@x.test", "FROM:", "", false},
	} {
		got, ok := smtpPath(tc.arg, tc.prefix)
		if got != tc.want || ok != tc.ok {
			t.Errorf("smtpPath(%q, %q) = %q, %v, want %q, %v", tc.arg, tc.prefix, got, ok, tc.want, tc.ok)
		}
	}
}
