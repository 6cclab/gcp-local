package sns

import (
	"context"
	"database/sql"
	"encoding/json"
	"slices"
	"strings"

	"github.com/6cclab/stackyard/pkg/aws/awslocal"
)

type removePermissionIn struct {
	TopicArn string
	Label    string
}

type addPermissionIn struct {
	removePermissionIn
	AWSAccountId []string
	ActionName   []string
}

func permissionStatement(in *addPermissionIn, arn string) (map[string]any, error) {
	if len(in.AWSAccountId) == 0 {
		return nil, errInvalid("AWSAccountId")
	}
	if len(in.ActionName) == 0 {
		return nil, errInvalid("ActionName")
	}
	for _, account := range in.AWSAccountId {
		if !awslocal.ValidAccount(account) {
			return nil, errInvalid("AWSAccountId: %s", account)
		}
	}
	actions := make([]string, 0, len(in.ActionName))
	for _, action := range in.ActionName {
		switch strings.ToLower(action) {
		case "addpermission", "confirmsubscription", "deletetopic", "gettopicattributes",
			"listsubscriptionsbytopic", "listtagsforresource", "publish", "removepermission",
			"settopicattributes", "subscribe", "tagresource", "untagresource",
			"putdataprotectionpolicy", "getdataprotectionpolicy":
			actions = append(actions, "sns:"+action)
		default:
			return nil, errInvalid("Policy statement action out of service scope!")
		}
	}
	var principal any = in.AWSAccountId
	if len(in.AWSAccountId) == 1 {
		principal = in.AWSAccountId[0]
	}
	return map[string]any{
		"Sid": in.Label, "Effect": "Allow", "Principal": map[string]any{"AWS": principal},
		"Action": actions, "Resource": arn,
	}, nil
}

// Raw fields preserve existing policy conditions and any document-level extensions.
func editPermission(raw, label string, statement map[string]any) (string, error) {
	var doc map[string]json.RawMessage
	if err := json.Unmarshal([]byte(raw), &doc); err != nil || doc == nil {
		return "", errInvalid("Policy")
	}
	var entries []json.RawMessage
	if rawStatements := doc["Statement"]; len(rawStatements) != 0 {
		if rawStatements[0] == '{' {
			entries = []json.RawMessage{rawStatements}
		} else if err := json.Unmarshal(rawStatements, &entries); err != nil {
			return "", errInvalid("Policy: Statement")
		}
	}
	match := func(raw json.RawMessage) bool {
		var entry struct{ Sid string }
		return json.Unmarshal(raw, &entry) == nil && entry.Sid == label
	}
	exists := slices.ContainsFunc(entries, match)
	if statement == nil {
		if !exists {
			return "", errInvalid("Label: %s does not exist", label)
		}
		entries = slices.DeleteFunc(entries, match)
	} else {
		if exists {
			return "", errInvalid("Label: %s already exists", label)
		}
		entry, err := json.Marshal(statement)
		if err != nil {
			return "", err
		}
		entries = append(entries, entry)
	}
	doc["Statement"], _ = json.Marshal(entries)
	policy, err := json.Marshal(doc)
	return string(policy), err
}

func (s *Service) changePermission(ctx context.Context, ref topicRef, label string, statement map[string]any) (*struct{}, error) {
	if strings.TrimSpace(label) == "" {
		return nil, errInvalid("Label")
	}
	return nil, s.inTopic(ctx, ref, func(tx *sql.Tx, t *topic) error {
		policy := t.attrs["Policy"]
		if policy == "" {
			policy = defaultTopicPolicy(ref.arn(), ref.account)
		}
		updated, err := editPermission(policy, label, statement)
		if err != nil {
			return err
		}
		t.attrs["Policy"] = updated
		return t.save(ctx, tx)
	})
}

func (s *Service) addPermission(ctx context.Context, in *addPermissionIn) (*struct{}, error) {
	ref, err := parseTopicARN(in.TopicArn)
	if err != nil {
		return nil, err
	}
	statement, err := permissionStatement(in, ref.arn())
	if err != nil {
		return nil, err
	}
	return s.changePermission(ctx, ref, in.Label, statement)
}

func (s *Service) removePermission(ctx context.Context, in *removePermissionIn) (*struct{}, error) {
	ref, err := parseTopicARN(in.TopicArn)
	if err != nil {
		return nil, err
	}
	return s.changePermission(ctx, ref, in.Label, nil)
}
