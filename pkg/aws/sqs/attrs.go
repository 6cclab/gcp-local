package sqs

import (
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/6cclab/stackyard/pkg/aws/awslocal"
	"github.com/6cclab/stackyard/pkg/aws/protocol"
)

// qerr is an SQS error. query is the code awsQuery clients and the
// x-amzn-query-error header carry; empty when it's the same as code.
func qerr(code, query, format string, args ...any) *protocol.Error {
	e := protocol.Errorf(http.StatusBadRequest, code, format, args...)
	e.QueryCode = query
	return e
}

func errNoQueue() *protocol.Error {
	return qerr("QueueDoesNotExist", "AWS.SimpleQueueService.NonExistentQueue", "The specified queue does not exist.")
}

func errInvalidParam(format string, args ...any) *protocol.Error {
	return qerr("InvalidParameterValue", "", format, args...)
}

func errMissing(name string) *protocol.Error {
	return qerr("MissingParameter", "", "The request must contain the parameter %s.", name)
}

type attrKind int

const (
	kindInt attrKind = iota
	kindBool
	kindJSON
	kindString
	kindRedrive
	kindEnum
)

type attrSpec struct {
	kind     attrKind
	min, max int
	fifoOnly bool
	enum     []string
}

var queueAttrSpecs = map[string]attrSpec{
	"DelaySeconds":                  {kind: kindInt, min: 0, max: 900},
	"MaximumMessageSize":            {kind: kindInt, min: 1024, max: 1048576},
	"MessageRetentionPeriod":        {kind: kindInt, min: 60, max: 1209600},
	"ReceiveMessageWaitTimeSeconds": {kind: kindInt, min: 0, max: 20},
	"VisibilityTimeout":             {kind: kindInt, min: 0, max: 43200},
	"Policy":                        {kind: kindJSON},
	"RedrivePolicy":                 {kind: kindRedrive},
	"RedriveAllowPolicy":            {kind: kindJSON},
	"KmsMasterKeyId":                {kind: kindString},
	"KmsDataKeyReusePeriodSeconds":  {kind: kindInt, min: 60, max: 86400},
	"SqsManagedSseEnabled":          {kind: kindBool},
	"FifoQueue":                     {kind: kindBool, fifoOnly: true},
	"ContentBasedDeduplication":     {kind: kindBool, fifoOnly: true},
	"DeduplicationScope":            {kind: kindEnum, fifoOnly: true, enum: []string{"messageGroup", "queue"}},
	"FifoThroughputLimit":           {kind: kindEnum, fifoOnly: true, enum: []string{"perQueue", "perMessageGroupId"}},
}

// computedAttrs can be asked for but never set.
var computedAttrs = []string{
	"QueueArn", "ApproximateNumberOfMessages", "ApproximateNumberOfMessagesNotVisible",
	"ApproximateNumberOfMessagesDelayed", "CreatedTimestamp", "LastModifiedTimestamp",
}

var intDefaults = map[string]string{
	"DelaySeconds":                  "0",
	"MaximumMessageSize":            "1048576",
	"MessageRetentionPeriod":        "345600",
	"ReceiveMessageWaitTimeSeconds": "0",
	"VisibilityTimeout":             "30",
}

// validateQueueAttrs checks attributes a caller sets. Values are strings, as
// on the wire.
func validateQueueAttrs(attrs map[string]string, fifo bool) error {
	for name, v := range attrs {
		spec, ok := queueAttrSpecs[name]
		if !ok {
			return qerr("InvalidAttributeName", "", "Unknown Attribute %s.", name)
		}
		if spec.fifoOnly && !fifo {
			return qerr("InvalidAttributeName", "", "You can specify the %s attribute only for FIFO queues.", name)
		}
		if v == "" {
			continue // an empty value clears the attribute
		}
		invalid := qerr("InvalidAttributeValue", "", "Invalid value for the parameter %s.", name)
		switch spec.kind {
		case kindInt:
			n, err := strconv.Atoi(v)
			if err != nil || n < spec.min || n > spec.max {
				return qerr("InvalidAttributeValue", "", "Invalid value for the parameter %s. Reason: Must be between %d and %d.", name, spec.min, spec.max)
			}
		case kindBool:
			if b := strings.ToLower(v); b != "true" && b != "false" {
				return invalid
			}
		case kindJSON:
			var m map[string]any
			if err := json.Unmarshal([]byte(v), &m); err != nil {
				return invalid
			}
		case kindRedrive:
			if _, _, err := ParseRedrivePolicy(v); err != nil {
				return errInvalidParam("Value %s for parameter RedrivePolicy is invalid. Reason: %v.", v, err)
			}
		case kindEnum:
			found := false
			for _, e := range spec.enum {
				found = found || e == v
			}
			if !found {
				return invalid
			}
		}
	}
	return nil
}

// ParseRedrivePolicy reads a RedrivePolicy: the dead-letter queue's ARN and
// how many receives a message gets before it moves there. maxReceiveCount
// may be a number or a string, depending on who wrote the policy.
func ParseRedrivePolicy(s string) (dlqARN string, maxReceives int, err error) {
	var p struct {
		Target string          `json:"deadLetterTargetArn"`
		Max    json.RawMessage `json:"maxReceiveCount"`
	}
	if err := json.Unmarshal([]byte(s), &p); err != nil {
		return "", 0, fmt.Errorf("the policy must be a JSON object")
	}
	a, err := awslocal.ParseARN(p.Target)
	if err != nil || a.Service != "sqs" {
		return "", 0, fmt.Errorf("deadLetterTargetArn must be the ARN of an SQS queue")
	}
	n, err := strconv.Atoi(strings.Trim(string(p.Max), `"`))
	if err != nil || n < 1 || n > 1000 {
		return "", 0, fmt.Errorf("maxReceiveCount must be between 1 and 1000")
	}
	return p.Target, n, nil
}

// effectiveAttrs is the stored attributes with AWS's defaults filled in.
func effectiveAttrs(stored map[string]string, fifo bool) map[string]string {
	out := map[string]string{}
	for k, v := range intDefaults {
		out[k] = v
	}
	if fifo {
		out["FifoQueue"] = "true"
		out["ContentBasedDeduplication"] = "false"
		out["DeduplicationScope"] = "queue"
		out["FifoThroughputLimit"] = "perQueue"
	}
	if stored["KmsMasterKeyId"] == "" {
		out["SqsManagedSseEnabled"] = "true"
	} else {
		out["SqsManagedSseEnabled"] = "false"
		out["KmsDataKeyReusePeriodSeconds"] = "300"
	}
	for k, v := range stored {
		if v != "" {
			out[k] = normalizeAttr(k, v)
		}
	}
	return out
}

func normalizeAttr(name, v string) string {
	switch queueAttrSpecs[name].kind {
	case kindInt:
		if n, err := strconv.Atoi(v); err == nil {
			return strconv.Itoa(n)
		}
	case kindBool:
		return strings.ToLower(v)
	}
	return v
}

// attrDiff names the first provided attribute whose value differs from the
// queue's. CreateQueue on an existing queue succeeds only when none do.
func attrDiff(stored, provided map[string]string, fifo bool) string {
	have := effectiveAttrs(stored, fifo)
	for name, v := range provided {
		if v == "" {
			if _, set := stored[name]; set && stored[name] != "" {
				return name
			}
			continue
		}
		if have[name] != normalizeAttr(name, v) {
			return name
		}
	}
	return ""
}

var (
	standardName = regexp.MustCompile(`^[A-Za-z0-9_-]{1,80}$`)
	fifoName     = regexp.MustCompile(`^[A-Za-z0-9_-]{1,75}\.fifo$`)
	batchID      = regexp.MustCompile(`^[A-Za-z0-9_-]{1,80}$`)
)

// validQueueName checks the name against the queue's type.
func validQueueName(name string, fifo bool) error {
	if fifo {
		if !fifoName.MatchString(name) {
			return errInvalidParam("The name of a FIFO queue can only include alphanumeric characters, hyphens, or underscores, must end with .fifo suffix and be 1 to 80 in length.")
		}
		return nil
	}
	if !standardName.MatchString(name) {
		return errInvalidParam("Can only include alphanumeric characters, hyphens, or underscores. 1 to 80 in length")
	}
	return nil
}

// validBody reports whether every rune of s is one SQS accepts: tab, line
// feeds, and the XML 1.0 character ranges.
func validBody(s string) bool {
	if !utf8.ValidString(s) {
		return false
	}
	for _, r := range s {
		switch {
		case r == 0x9, r == 0xA, r == 0xD, r >= 0x20 && r <= 0xD7FF, r >= 0xE000 && r <= 0xFFFD, r >= 0x10000 && r <= 0x10FFFF:
		default:
			return false
		}
	}
	return true
}

func intOr(v *int, def int) int {
	if v == nil {
		return def
	}
	if *v > math.MaxInt32 {
		return math.MaxInt32
	}
	return *v
}
