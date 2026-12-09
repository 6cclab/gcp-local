package secretsmanager

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"math/big"
	"slices"
	"strings"

	"github.com/6cclab/stackyard/pkg/aws/protocol"
)

// publicPolicy reports whether a resource policy lets anyone in: a principal
// of "*" with no condition. PutResourcePolicy with BlockPublicPolicy refuses
// it, and ValidateResourcePolicy reports it.
func publicPolicy(doc string) bool {
	var p struct {
		Statement json.RawMessage `json:"Statement"`
	}
	if json.Unmarshal([]byte(doc), &p) != nil {
		return false
	}
	var stmts []struct {
		Effect    string          `json:"Effect"`
		Principal json.RawMessage `json:"Principal"`
		Condition json.RawMessage `json:"Condition"`
	}
	if json.Unmarshal(p.Statement, &stmts) != nil {
		var one struct {
			Effect    string          `json:"Effect"`
			Principal json.RawMessage `json:"Principal"`
			Condition json.RawMessage `json:"Condition"`
		}
		if json.Unmarshal(p.Statement, &one) != nil {
			return false
		}
		stmts = append(stmts, one)
	}
	for _, st := range stmts {
		if st.Effect != "Allow" || len(st.Condition) > 0 {
			continue
		}
		var any string
		var obj map[string]json.RawMessage
		if json.Unmarshal(st.Principal, &any) == nil && any == "*" {
			return true
		}
		if json.Unmarshal(st.Principal, &obj) == nil {
			var aws string
			if json.Unmarshal(obj["AWS"], &aws) == nil && aws == "*" {
				return true
			}
		}
	}
	return false
}

func checkPolicy(doc string) error {
	var p struct {
		Statement json.RawMessage `json:"Statement"`
	}
	if err := json.Unmarshal([]byte(doc), &p); err != nil || len(p.Statement) == 0 {
		return smerr("MalformedPolicyDocumentException", "This resource policy is not valid JSON, or has no Statement.")
	}
	return nil
}

// Character classes of GetRandomPassword.
const (
	lowerChars = "abcdefghijklmnopqrstuvwxyz"
	upperChars = "ABCDEFGHIJKLMNOPQRSTUVWXYZ"
	digitChars = "0123456789"
	punctChars = "!\"#$%&'()*+,-./:;<=>?@[\\]^_`{|}~"
	spaceChars = " "
)

// passwordOptions are GetRandomPassword's request members.
type passwordOptions struct {
	PasswordLength          int64  `json:"PasswordLength"`
	ExcludeCharacters       string `json:"ExcludeCharacters"`
	ExcludeNumbers          bool   `json:"ExcludeNumbers"`
	ExcludePunctuation      bool   `json:"ExcludePunctuation"`
	ExcludeUppercase        bool   `json:"ExcludeUppercase"`
	ExcludeLowercase        bool   `json:"ExcludeLowercase"`
	IncludeSpace            bool   `json:"IncludeSpace"`
	RequireEachIncludedType *bool  `json:"RequireEachIncludedType"`
}

// randomPassword draws a password. By default it has at least one character
// of every type that isn't excluded.
func randomPassword(o passwordOptions, pick func(n int) int) (string, error) {
	length := int(o.PasswordLength)
	if length == 0 {
		length = 32
	}
	if length < 1 || length > 4096 {
		return "", invalidParam("PasswordLength must be between 1 and 4096.")
	}
	var classes []string
	for _, c := range []struct {
		chars string
		skip  bool
	}{{lowerChars, o.ExcludeLowercase}, {upperChars, o.ExcludeUppercase}, {digitChars, o.ExcludeNumbers},
		{punctChars, o.ExcludePunctuation}, {spaceChars, !o.IncludeSpace}} {
		if c.skip {
			continue
		}
		chars := strings.Map(func(r rune) rune {
			if strings.ContainsRune(o.ExcludeCharacters, r) {
				return -1
			}
			return r
		}, c.chars)
		if chars != "" {
			classes = append(classes, chars)
		}
	}
	if len(classes) == 0 {
		return "", invalidReq("The password can't be made: every character type is excluded.")
	}
	require := o.RequireEachIncludedType == nil || *o.RequireEachIncludedType
	if require && length < len(classes) {
		return "", invalidParam("PasswordLength must be at least %d to include each character type.", len(classes))
	}
	all := strings.Join(classes, "")
	out := make([]byte, length)
	for i := range out {
		out[i] = all[pick(len(all))]
	}
	if require {
		// Put one character of each type at a random position.
		pos := make([]int, length)
		for i := range pos {
			pos[i] = i
		}
		for i := range classes {
			j := i + pick(length-i)
			pos[i], pos[j] = pos[j], pos[i]
			out[pos[i]] = classes[i][pick(len(classes[i]))]
		}
	}
	return string(out), nil
}

func cryptoPick(n int) int {
	v, _ := rand.Int(rand.Reader, big.NewInt(int64(n)))
	return int(v.Int64())
}

type batchGetIn struct {
	SecretIdList []string `json:"SecretIdList"`
	Filters      []Filter `json:"Filters"`
	MaxResults   int      `json:"MaxResults"`
	NextToken    string   `json:"NextToken"`
}

type batchError struct {
	SecretId  string `json:"SecretId"`
	ErrorCode string `json:"ErrorCode"`
	Message   string `json:"Message"`
}

type rotateIn struct {
	SecretId           string         `json:"SecretId"`
	ClientRequestToken string         `json:"ClientRequestToken"`
	RotationLambdaARN  string         `json:"RotationLambdaARN"`
	RotationRules      *RotationRules `json:"RotationRules"`
	RotateImmediately  *bool          `json:"RotateImmediately"`
}

type rotateOut struct {
	ARN       string `json:"ARN"`
	Name      string `json:"Name"`
	VersionId string `json:"VersionId,omitempty"`
}

func (s *Service) registerMisc() {
	t := s.table
	protocol.Register(t, "BatchGetSecretValue", func(ctx context.Context, in *batchGetIn) (*struct {
		SecretValues []SecretValue `json:"SecretValues"`
		Errors       []batchError  `json:"Errors,omitempty"`
		NextToken    string        `json:"NextToken,omitempty"`
	}, error) {
		type out = struct {
			SecretValues []SecretValue `json:"SecretValues"`
			Errors       []batchError  `json:"Errors,omitempty"`
			NextToken    string        `json:"NextToken,omitempty"`
		}
		if (len(in.SecretIdList) > 0) == (len(in.Filters) > 0) {
			return nil, invalidParam("Give SecretIdList or Filters, not both and not neither.")
		}
		res := &out{SecretValues: []SecretValue{}}
		ids := in.SecretIdList
		if len(in.Filters) > 0 {
			all, err := s.listAll(ctx, in.Filters, false, false)
			if err != nil {
				return nil, err
			}
			page, next, err := pageOf(all, in.MaxResults, in.NextToken, 20, 20)
			if err != nil {
				return nil, err
			}
			res.NextToken = next
			for _, r := range page {
				ids = append(ids, r.ARN)
			}
		} else if len(ids) > 20 {
			return nil, invalidParam("SecretIdList can have at most 20 secrets.")
		}
		for _, id := range ids {
			v, err := s.getValue(ctx, &getValueIn{SecretId: id})
			if err != nil {
				pe := protocol.AsError(err)
				res.Errors = append(res.Errors, batchError{SecretId: id, ErrorCode: pe.Code, Message: pe.Message})
				continue
			}
			res.SecretValues = append(res.SecretValues, *v)
		}
		return res, nil
	})
	protocol.Register(t, "GetResourcePolicy", func(ctx context.Context, in *secretIDIn) (*struct {
		ARN            string `json:"ARN"`
		Name           string `json:"Name"`
		ResourcePolicy string `json:"ResourcePolicy,omitempty"`
	}, error) {
		r, err := s.read(ctx, in.SecretId)
		if err != nil {
			return nil, err
		}
		return &struct {
			ARN            string `json:"ARN"`
			Name           string `json:"Name"`
			ResourcePolicy string `json:"ResourcePolicy,omitempty"`
		}{r.ARN, r.Name, r.Policy}, nil
	})
	protocol.Register(t, "PutResourcePolicy", func(ctx context.Context, in *struct {
		SecretId          string `json:"SecretId"`
		ResourcePolicy    string `json:"ResourcePolicy"`
		BlockPublicPolicy bool   `json:"BlockPublicPolicy"`
	}) (*secretRef, error) {
		if err := checkPolicy(in.ResourcePolicy); err != nil {
			return nil, err
		}
		if in.BlockPublicPolicy && publicPolicy(in.ResourcePolicy) {
			return nil, smerr("MalformedPolicyDocumentException", "This resource policy allows public access, and BlockPublicPolicy is set.")
		}
		r, err := s.modify(ctx, in.SecretId, false, func(_ protocol.Caller, r *secretRec) error {
			r.Policy = in.ResourcePolicy
			return nil
		})
		if err != nil {
			return nil, err
		}
		return &secretRef{ARN: r.ARN, Name: r.Name}, nil
	})
	protocol.Register(t, "DeleteResourcePolicy", func(ctx context.Context, in *secretIDIn) (*secretRef, error) {
		r, err := s.modify(ctx, in.SecretId, false, func(_ protocol.Caller, r *secretRec) error {
			r.Policy = ""
			return nil
		})
		if err != nil {
			return nil, err
		}
		return &secretRef{ARN: r.ARN, Name: r.Name}, nil
	})
	protocol.Register(t, "ValidateResourcePolicy", func(ctx context.Context, in *struct {
		SecretId       string `json:"SecretId"`
		ResourcePolicy string `json:"ResourcePolicy"`
	}) (*struct {
		PolicyValidationPassed bool `json:"PolicyValidationPassed"`
		ValidationErrors       []struct {
			CheckName    string `json:"CheckName"`
			ErrorMessage string `json:"ErrorMessage"`
		} `json:"ValidationErrors,omitempty"`
	}, error) {
		if in.SecretId != "" {
			if _, err := s.read(ctx, in.SecretId); err != nil {
				return nil, err
			}
		}
		if err := checkPolicy(in.ResourcePolicy); err != nil {
			return nil, err
		}
		type res = struct {
			PolicyValidationPassed bool `json:"PolicyValidationPassed"`
			ValidationErrors       []struct {
				CheckName    string `json:"CheckName"`
				ErrorMessage string `json:"ErrorMessage"`
			} `json:"ValidationErrors,omitempty"`
		}
		out := &res{PolicyValidationPassed: true}
		if publicPolicy(in.ResourcePolicy) {
			out.PolicyValidationPassed = false
			out.ValidationErrors = append(out.ValidationErrors, struct {
				CheckName    string `json:"CheckName"`
				ErrorMessage string `json:"ErrorMessage"`
			}{"PUBLIC_ACCESS", "The policy allows access to any principal (*) with no condition."})
		}
		return out, nil
	})
	protocol.Register(t, "RotateSecret", func(ctx context.Context, in *rotateIn) (*rotateOut, error) {
		token, err := checkToken(in.ClientRequestToken)
		if err != nil {
			return nil, err
		}
		if err := checkRules(in.RotationRules); err != nil {
			return nil, err
		}
		var already bool
		r, err := s.modify(ctx, in.SecretId, false, func(_ protocol.Caller, r *secretRec) error {
			if in.RotationLambdaARN != "" {
				r.RotationLambda = in.RotationLambdaARN
			}
			if r.RotationLambda == "" {
				return invalidReq("No Lambda rotation function ARN is associated with this secret.")
			}
			if err := s.authorizeInvoke(ctx, r); err != nil {
				return err
			}
			r.RotationEnabled, r.RotationEver = true, true
			if in.RotationRules != nil {
				r.RotationRules = in.RotationRules
			}
			r.NextRotation = nextRotation(r.RotationRules, s.now())
			// The same token again is the same request: the version exists
			// and isn't waiting on a rotation.
			if v, ok := r.Versions[token]; ok && !slices.Contains(v.Stages, pending) {
				already = true
			}
			return nil
		})
		if err != nil {
			return nil, err
		}
		if !already && (in.RotateImmediately == nil || *in.RotateImmediately) {
			s.rotate(ctx, r.ARN, token)
		}
		return &rotateOut{ARN: r.ARN, Name: r.Name, VersionId: token}, nil
	})
	protocol.Register(t, "CancelRotateSecret", func(ctx context.Context, in *secretIDIn) (*secretRef, error) {
		r, err := s.modify(ctx, in.SecretId, false, func(_ protocol.Caller, r *secretRec) error {
			r.RotationEnabled, r.NextRotation, r.RetryAfter = false, nil, nil
			return nil
		})
		if err != nil {
			return nil, err
		}
		return &secretRef{ARN: r.ARN, Name: r.Name}, nil
	})
	protocol.Register(t, "TagResource", func(ctx context.Context, in *struct {
		SecretId string `json:"SecretId"`
		Tags     []Tag  `json:"Tags"`
	}) (*struct{}, error) {
		_, err := s.modify(ctx, in.SecretId, false, func(_ protocol.Caller, r *secretRec) error {
			tags, err := mergeTags(r.Tags, in.Tags)
			r.Tags = tags
			return err
		})
		return nil, err
	})
	protocol.Register(t, "UntagResource", func(ctx context.Context, in *struct {
		SecretId string   `json:"SecretId"`
		TagKeys  []string `json:"TagKeys"`
	}) (*struct{}, error) {
		_, err := s.modify(ctx, in.SecretId, false, func(_ protocol.Caller, r *secretRec) error {
			r.Tags = slices.DeleteFunc(r.Tags, func(t Tag) bool { return slices.Contains(in.TagKeys, t.Key) })
			return nil
		})
		return nil, err
	})
	protocol.Register(t, "GetRandomPassword", func(_ context.Context, in *passwordOptions) (*struct {
		RandomPassword string `json:"RandomPassword"`
	}, error) {
		p, err := randomPassword(*in, cryptoPick)
		if err != nil {
			return nil, err
		}
		return &struct {
			RandomPassword string `json:"RandomPassword"`
		}{p}, nil
	})
}
