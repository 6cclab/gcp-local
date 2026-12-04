package secretsmanager

import (
	"slices"
	"strings"
)

// Staging labels Secrets Manager moves itself.
const (
	current  = "AWSCURRENT"
	previous = "AWSPREVIOUS"
	pending  = "AWSPENDING"
)

type versionRec struct {
	// Value is the secret value, sealed: first under the secret's KMS key
	// when it has one, then at rest with the seal key.
	Value        []byte   `json:"value"`
	Binary       bool     `json:"binary,omitempty"`
	KeyID        string   `json:"key_id,omitempty"`
	Created      Time     `json:"created"`
	LastAccessed *Time    `json:"last_accessed,omitempty"`
	Stages       []string `json:"stages,omitempty"`
}

// holder is the version a label is attached to, or "".
func holder(vers map[string]*versionRec, stage string) string {
	for id, v := range vers {
		if slices.Contains(v.Stages, stage) {
			return id
		}
	}
	return ""
}

// attach puts a label on a version. A label sits on one version at a time,
// so it leaves the version that had it; when AWSCURRENT moves, the version
// that lost it becomes AWSPREVIOUS, as in Secrets Manager.
func attach(vers map[string]*versionRec, stage, to string) {
	from := holder(vers, stage)
	if from == to {
		return
	}
	if from != "" {
		vers[from].Stages = slices.DeleteFunc(vers[from].Stages, func(s string) bool { return s == stage })
	}
	vers[to].Stages = append(vers[to].Stages, stage)
	if stage == current && from != "" {
		attach(vers, previous, from)
	}
}

// detach takes a label off a version.
func detach(vers map[string]*versionRec, stage, from string) {
	vers[from].Stages = slices.DeleteFunc(vers[from].Stages, func(s string) bool { return s == stage })
}

func stagesOf(vers map[string]*versionRec) map[string][]string {
	out := map[string][]string{}
	for id, v := range vers {
		if len(v.Stages) > 0 {
			out[id] = v.Stages
		}
	}
	return out
}

// addVersion stores a new version. With no stages it becomes AWSCURRENT.
func addVersion(vers map[string]*versionRec, id string, v *versionRec, stages []string) {
	if len(stages) == 0 {
		stages = []string{current}
	}
	vers[id] = v
	for _, st := range stages {
		attach(vers, st, id)
	}
}

// checkStages validates the labels of a request.
func checkStages(stages []string) error {
	for _, s := range stages {
		if s == "" || len(s) > 256 {
			return invalidParam("A staging label must be 1 to 256 characters.")
		}
	}
	return nil
}

func isDeleted(r *secretRec) bool { return r.DeletedDate != nil }

// matchWord reports whether value is a prefix of any word of text, ignoring
// case: how ListSecrets filters description and "all".
func matchWord(text, value string) bool {
	value = strings.ToLower(value)
	for _, w := range strings.FieldsFunc(strings.ToLower(text), func(r rune) bool { return !(r >= 'a' && r <= 'z' || r >= '0' && r <= '9') }) {
		if strings.HasPrefix(w, value) {
			return true
		}
	}
	return strings.HasPrefix(strings.ToLower(text), value)
}

// Filter is a ListSecrets filter.
type Filter struct {
	Key    string   `json:"Key"`
	Values []string `json:"Values"`
}

// matches reports whether a secret passes every filter. A filter's values
// are alternatives; a value starting with "!" excludes what matches it.
func matches(r *secretRec, filters []Filter) bool {
	for _, f := range filters {
		var pos, neg []string
		for _, v := range f.Values {
			if rest, ok := strings.CutPrefix(v, "!"); ok {
				neg = append(neg, rest)
			} else {
				pos = append(pos, v)
			}
		}
		hit := func(v string) bool {
			switch f.Key {
			case "name":
				return strings.HasPrefix(r.Name, v)
			case "description":
				return matchWord(r.Description, v)
			case "tag-key":
				return slices.ContainsFunc(r.Tags, func(t Tag) bool { return strings.HasPrefix(t.Key, v) })
			case "tag-value":
				return slices.ContainsFunc(r.Tags, func(t Tag) bool { return strings.HasPrefix(t.Value, v) })
			case "primary-region":
				return strings.HasPrefix(r.region(), v)
			case "owning-service":
				return false
			case "all":
				return matchWord(r.Name, v) || matchWord(r.Description, v) ||
					slices.ContainsFunc(r.Tags, func(t Tag) bool { return matchWord(t.Key, v) || matchWord(t.Value, v) })
			}
			return false
		}
		if len(pos) > 0 && !slices.ContainsFunc(pos, hit) {
			return false
		}
		if slices.ContainsFunc(neg, hit) {
			return false
		}
	}
	return true
}
