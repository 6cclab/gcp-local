package sns

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"regexp"
	"strings"

	"gcp-local/pkg/aws/awslocal"
	"gcp-local/pkg/aws/protocol"
)

const mobileSchema = `CREATE TABLE sns_mobile (
	arn TEXT PRIMARY KEY, region TEXT NOT NULL, parent TEXT NOT NULL,
	attributes TEXT NOT NULL
);
CREATE INDEX sns_mobile_parent ON sns_mobile(region, parent);
CREATE TABLE sns_sms (
	region TEXT PRIMARY KEY, attributes TEXT NOT NULL
);
CREATE TABLE sns_opted_out (
	region TEXT NOT NULL, phone TEXT NOT NULL, PRIMARY KEY(region, phone)
)`

type mobileIn struct {
	Name, Platform, PlatformApplicationArn, EndpointArn, Token, CustomUserData string
	Attributes                                                                 map[string]string `query:"Attributes,key=key,value=value"`
	NextToken                                                                  string
}
type mobileResource struct {
	PlatformApplicationArn string `json:",omitempty"`
	EndpointArn            string `json:",omitempty"`
	Attributes             map[string]string
}
type mobileOut struct {
	PlatformApplicationArn string            `json:",omitempty"`
	EndpointArn            string            `json:",omitempty"`
	Attributes             map[string]string `json:",omitempty"`
	PlatformApplications   []mobileResource  `json:",omitempty"`
	Endpoints              []mobileResource  `json:",omitempty"`
	NextToken              string            `json:",omitempty"`
}
type smsIn struct {
	Attributes  map[string]string `json:"attributes"`
	PhoneNumber string            `json:"phoneNumber"`
	NextToken   string            `json:"nextToken"`
}

type smsOut struct {
	Attributes   map[string]string `json:"attributes,omitempty"`
	IsOptedOut   *bool             `json:"isOptedOut,omitempty"`
	PhoneNumbers []string          `json:"phoneNumbers,omitempty"`
	NextToken    string            `json:"nextToken,omitempty"`
}

type getSMSIn struct {
	Attributes []string `json:"attributes"`
}

type sandboxStatus struct {
	IsInSandbox bool
}

func (s *Service) registerMobile() {
	for _, op := range []string{"CreatePlatformApplication", "GetPlatformApplicationAttributes", "SetPlatformApplicationAttributes", "ListPlatformApplications", "DeletePlatformApplication", "CreatePlatformEndpoint", "GetEndpointAttributes", "SetEndpointAttributes", "ListEndpointsByPlatformApplication", "DeleteEndpoint"} {
		protocol.Register(s.table, op, func(ctx context.Context, in *mobileIn) (*mobileOut, error) {
			return s.mobile(ctx, op, in)
		})
	}
	for _, op := range []string{"SetSMSAttributes", "CreateSMSSandboxPhoneNumber", "DeleteSMSSandboxPhoneNumber", "VerifySMSSandboxPhoneNumber", "OptInPhoneNumber", "CheckIfPhoneNumberIsOptedOut", "ListPhoneNumbersOptedOut"} {
		protocol.Register(s.table, op, func(ctx context.Context, in *smsIn) (*smsOut, error) {
			return s.sms(ctx, op, in)
		})
	}
	protocol.Register(s.table, "GetSMSAttributes", func(ctx context.Context, in *getSMSIn) (*smsOut, error) {
		out, err := s.sms(ctx, "GetSMSAttributes", &smsIn{})
		if err != nil || len(in.Attributes) == 0 {
			return out, err
		}
		filtered := map[string]string{}
		for _, key := range in.Attributes {
			if value, ok := out.Attributes[key]; ok {
				filtered[key] = value
			}
		}
		out.Attributes = filtered
		return out, nil
	})
	protocol.Register(s.table, "ListSMSSandboxPhoneNumbers", func(context.Context, *struct{}) (*struct{ PhoneNumbers []struct{} }, error) {
		return &struct{ PhoneNumbers []struct{} }{PhoneNumbers: []struct{}{}}, nil
	})
	protocol.Register(s.table, "GetSMSSandboxAccountStatus", func(context.Context, *struct{}) (*sandboxStatus, error) {
		return &sandboxStatus{}, nil
	})
}

func mobileARN(arn, kind string) (awslocal.ARN, error) {
	a, err := awslocal.ParseARN(arn)
	if err != nil || a.Service != "sns" || !strings.HasPrefix(a.Resource, kind+"/") {
		return a, errInvalid("Invalid ARN: %s", arn)
	}
	return a, nil
}

func (s *Service) mobile(ctx context.Context, op string, in *mobileIn) (*mobileOut, error) {
	c := protocol.CallerFrom(ctx)
	arn := in.PlatformApplicationArn
	if op == "ListPlatformApplications" {
		arn = ""
	}
	kind := "app"
	if strings.Contains(op, "Endpoint") && op != "CreatePlatformEndpoint" && op != "ListEndpointsByPlatformApplication" {
		arn, kind = in.EndpointArn, "endpoint"
	}
	if op == "CreatePlatformApplication" {
		if !mobileName.MatchString(in.Name) || !mobileName.MatchString(in.Platform) {
			return nil, errInvalid("Platform or Name")
		}
		arn = awslocal.MakeARN("sns", c.Region, c.Account, "app/"+in.Platform+"/"+in.Name)
	}
	if op != "ListPlatformApplications" {
		a, err := mobileARN(arn, kind)
		if err != nil {
			return nil, err
		}
		if a.Account != c.Account || a.Region != c.Region {
			return nil, errNotFound("Resource")
		}
	}
	out := &mobileOut{}
	err := s.inTx(ctx, c.Account, func(tx *sql.Tx) error {
		switch op {
		case "CreatePlatformApplication":
			out.PlatformApplicationArn = arn
			return saveMobile(ctx, tx, arn, c.Region, "", in.Attributes)
		case "DeletePlatformApplication", "DeleteEndpoint":
			_, err := tx.ExecContext(ctx, `DELETE FROM sns_mobile WHERE arn = ? OR parent = ?`, arn, arn)
			return err
		case "ListPlatformApplications", "ListEndpointsByPlatformApplication":
			if arn != "" {
				if _, err := loadMobile(ctx, tx, arn); err != nil {
					return err
				}
			}
			rows, err := tx.QueryContext(ctx, `SELECT arn, attributes FROM sns_mobile
				WHERE region = ? AND parent = ? AND arn > ? ORDER BY arn LIMIT 101`, c.Region, arn, in.NextToken)
			if err != nil {
				return err
			}
			defer rows.Close()
			var last string
			for i := 0; rows.Next(); i++ {
				if i == 100 {
					out.NextToken = last
					break
				}
				var id, raw string
				var item mobileResource
				if err := rows.Scan(&id, &raw); err != nil {
					return err
				}
				last = id
				if err := json.Unmarshal([]byte(raw), &item.Attributes); err != nil {
					return err
				}
				if arn == "" {
					item.PlatformApplicationArn = id
					out.PlatformApplications = append(out.PlatformApplications, item)
				} else {
					item.EndpointArn = id
					out.Endpoints = append(out.Endpoints, item)
				}
			}
			return rows.Err()
		}
		attrs, err := loadMobile(ctx, tx, arn)
		if err != nil {
			return err
		}
		switch op {
		case "CreatePlatformEndpoint":
			if in.Token == "" {
				return errInvalid("Token")
			}
			_, resource, _ := strings.Cut(arn, ":app/")
			id := awslocal.MakeARN("sns", c.Region, c.Account, "endpoint/"+resource+"/"+newID())
			wanted := map[string]string{"Enabled": "true"}
			for k, v := range in.Attributes {
				wanted[k] = v
			}
			wanted["Token"] = in.Token
			if in.CustomUserData != "" {
				wanted["CustomUserData"] = in.CustomUserData
			}
			var existingID string
			err := tx.QueryRowContext(ctx, `SELECT arn FROM sns_mobile WHERE parent = ? AND json_extract(attributes,'$.Token') = ?`, arn, in.Token).Scan(&existingID)
			if err == nil {
				existing, err := loadMobile(ctx, tx, existingID)
				if err != nil {
					return err
				}
				for key, value := range wanted {
					if key != "Enabled" && existing[key] != value {
						return errInvalid("Endpoint %s already exists with the same Token, but different attributes.", existingID)
					}
				}
				if existing["CustomUserData"] != wanted["CustomUserData"] {
					return errInvalid("Endpoint %s already exists with the same Token, but different attributes.", existingID)
				}
				out.EndpointArn = existingID
				return nil
			}
			if !errors.Is(err, sql.ErrNoRows) {
				return err
			}
			out.EndpointArn = id
			return saveMobile(ctx, tx, id, c.Region, arn, wanted)
		case "GetPlatformApplicationAttributes", "GetEndpointAttributes":
			out.Attributes = attrs
			return nil
		default:
			for k, v := range in.Attributes {
				attrs[k] = v
			}
			raw, err := json.Marshal(attrs)
			if err != nil {
				return err
			}
			_, err = tx.ExecContext(ctx, `UPDATE sns_mobile SET attributes = ? WHERE arn = ?`, raw, arn)
			return err
		}
	})
	if errors.Is(err, sql.ErrNoRows) {
		return nil, errNotFound("Resource")
	}
	return out, err
}

var mobileName = regexp.MustCompile(`^[A-Za-z0-9_-]{1,256}$`)
var phonePattern = regexp.MustCompile(`^\+?[1-9][0-9]{1,14}$`)

func loadMobile(ctx context.Context, db querier, arn string) (map[string]string, error) {
	var raw []byte
	if err := db.QueryRowContext(ctx, `SELECT attributes FROM sns_mobile WHERE arn = ?`, arn).Scan(&raw); err != nil {
		return nil, err
	}
	attrs := map[string]string{}
	err := json.Unmarshal(raw, &attrs)
	return attrs, err
}

func saveMobile(ctx context.Context, tx *sql.Tx, arn, region, parent string, attrs map[string]string) error {
	if attrs == nil {
		attrs = map[string]string{}
	}
	raw, err := json.Marshal(attrs)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO sns_mobile VALUES (?, ?, ?, ?) ON CONFLICT(arn) DO NOTHING`, arn, region, parent, raw)
	return err
}

func (s *Service) sms(ctx context.Context, op string, in *smsIn) (*smsOut, error) {
	c := protocol.CallerFrom(ctx)
	out := &smsOut{}
	err := s.inTx(ctx, c.Account, func(tx *sql.Tx) error {
		switch op {
		case "SetSMSAttributes", "GetSMSAttributes":
			attrs := map[string]string{}
			var raw []byte
			err := tx.QueryRowContext(ctx, `SELECT attributes FROM sns_sms WHERE region = ?`, c.Region).Scan(&raw)
			if err == nil {
				if err := json.Unmarshal(raw, &attrs); err != nil {
					return err
				}
			} else if !errors.Is(err, sql.ErrNoRows) {
				return err
			}
			if op == "SetSMSAttributes" {
				for k, v := range in.Attributes {
					attrs[k] = v
				}
				raw, err := json.Marshal(attrs)
				if err != nil {
					return err
				}
				_, err = tx.ExecContext(ctx, `INSERT OR REPLACE INTO sns_sms VALUES (?, ?)`, c.Region, raw)
				return err
			}
			out.Attributes = attrs
			return nil
		case "CheckIfPhoneNumberIsOptedOut", "OptInPhoneNumber":
			if !phonePattern.MatchString(in.PhoneNumber) {
				return errInvalid("PhoneNumber")
			}
			phone := "+" + strings.TrimPrefix(in.PhoneNumber, "+")
			if op == "OptInPhoneNumber" {
				_, err := tx.ExecContext(ctx, `DELETE FROM sns_opted_out WHERE region = ? AND phone = ?`, c.Region, phone)
				return err
			}
			out.IsOptedOut = new(bool)
			return tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM sns_opted_out WHERE region = ? AND phone = ?)`, c.Region, phone).Scan(out.IsOptedOut)
		case "ListPhoneNumbersOptedOut":
			rows, err := tx.QueryContext(ctx, `SELECT phone FROM sns_opted_out WHERE region = ? AND phone > ? ORDER BY phone LIMIT 101`, c.Region, in.NextToken)
			if err != nil {
				return err
			}
			defer rows.Close()
			for rows.Next() {
				if len(out.PhoneNumbers) == 100 {
					out.NextToken = out.PhoneNumbers[99]
					break
				}
				var phone string
				if err := rows.Scan(&phone); err != nil {
					return err
				}
				out.PhoneNumbers = append(out.PhoneNumbers, phone)
			}
			return rows.Err()
		default:
			return protocol.Errorf(http.StatusBadRequest, "InvalidParameter", "This account is not in the SMS sandbox.")
		}
	})
	return out, err
}
