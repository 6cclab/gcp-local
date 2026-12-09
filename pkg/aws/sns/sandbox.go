package sns

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/6cclab/stackyard/pkg/aws/awslocal"
	"github.com/6cclab/stackyard/pkg/aws/protocol"
)

const sandboxSchema = `CREATE TABLE sns_sandbox (
	region TEXT NOT NULL, phone TEXT NOT NULL, status TEXT NOT NULL, otp TEXT NOT NULL,
	PRIMARY KEY(region, phone)
)`

// smsPriceUSD is what each SMS in the outbox adds to the month's spend. AWS
// prices by country and segment; one flat price keeps the spend limit
// predictable.
const smsPriceUSD = 0.01

// sandboxLimit is the most phone numbers an account can keep in the SMS sandbox.
const sandboxLimit = 10

// sandboxPhone is the format AWS accepts for sandbox numbers: E.164 with the plus sign.
var sandboxPhone = regexp.MustCompile(`^\+[1-9][0-9]{7,14}$`)

// SetSandbox puts every account in the SMS sandbox: SMS goes only to
// verified phone numbers. A new service is out of the sandbox, because
// existing users send to any number.
func (s *Service) SetSandbox(on bool) { s.sandbox = on }

// SetRandom sets where one-time passwords come from; nil is crypto/rand.
func (s *Service) SetRandom(r io.Reader) { s.random = r }

type sandboxIn struct {
	PhoneNumber     string `json:"PhoneNumber"`
	LanguageCode    string `json:"LanguageCode"`
	OneTimePassword string `json:"OneTimePassword"`
	NextToken       string `json:"NextToken"`
	MaxResults      int    `json:"MaxResults"`
}

type sandboxNumber struct {
	PhoneNumber string `json:"PhoneNumber"`
	Status      string `json:"Status"`
}

type sandboxOut struct {
	PhoneNumbers []sandboxNumber `json:"PhoneNumbers,omitempty"`
	NextToken    string          `json:"NextToken,omitempty"`
	Unused       string          `json:"Unused,omitempty"`
}

func errSandboxNotFound() *protocol.Error {
	return protocol.Errorf(http.StatusNotFound, "ResourceNotFound", "Resource not found")
}

func (s *Service) registerSandbox() {
	protocol.Register(s.table, "CreateSMSSandboxPhoneNumber", s.createSandboxNumber)
	protocol.Register(s.table, "VerifySMSSandboxPhoneNumber", s.verifySandboxNumber)
	protocol.Register(s.table, "DeleteSMSSandboxPhoneNumber", s.deleteSandboxNumber)
	protocol.Register(s.table, "ListSMSSandboxPhoneNumbers", s.listSandboxNumbers)
	protocol.Register(s.table, "GetSMSSandboxAccountStatus", func(context.Context, *struct{}) (*sandboxStatus, error) {
		return &sandboxStatus{IsInSandbox: s.sandbox}, nil
	})
}

func (s *Service) oneTimePassword() (string, error) {
	random := s.random
	if random == nil {
		random = rand.Reader
	}
	n, err := rand.Int(random, big.NewInt(1000000))
	return fmt.Sprintf("%06d", n), err
}

func (s *Service) requireSandbox() error {
	if !s.sandbox {
		return protocol.Errorf(http.StatusBadRequest, "UserError", "This account is not in the SMS sandbox.")
	}
	return nil
}

func (s *Service) createSandboxNumber(ctx context.Context, in *sandboxIn) (*sandboxOut, error) {
	if err := s.requireSandbox(); err != nil {
		return nil, err
	}
	if !sandboxPhone.MatchString(in.PhoneNumber) {
		return nil, errInvalid("PhoneNumber")
	}
	c := protocol.CallerFrom(ctx)
	otp, err := s.oneTimePassword()
	if err != nil {
		return nil, err
	}
	err = s.inTx(ctx, c.Account, func(tx *sql.Tx) error {
		var count int
		var existing string
		err := tx.QueryRowContext(ctx, `SELECT status FROM sns_sandbox WHERE region = ? AND phone = ?`, c.Region, in.PhoneNumber).Scan(&existing)
		if errors.Is(err, sql.ErrNoRows) {
			if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM sns_sandbox WHERE region = ?`, c.Region).Scan(&count); err != nil {
				return err
			}
			if count >= sandboxLimit {
				return protocol.Errorf(http.StatusBadRequest, "UserError", "The SMS sandbox allows %d phone numbers. Delete one before adding another.", sandboxLimit)
			}
		} else if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT OR REPLACE INTO sns_sandbox VALUES (?, ?, 'Pending', ?)`, c.Region, in.PhoneNumber, otp); err != nil {
			return err
		}
		return s.Record(ctx, tx, c.Region, awslocal.OutboxMessage{
			Kind: "sms", ID: newID(), Time: s.now().UTC(), Source: "sms-sandbox", Destination: in.PhoneNumber,
			Body:       "Your Amazon SNS verification code is " + otp,
			Attributes: map[string]string{"Type": "SMSSandboxVerification"},
		})
	})
	return &sandboxOut{}, err
}

func (s *Service) verifySandboxNumber(ctx context.Context, in *sandboxIn) (*sandboxOut, error) {
	if err := s.requireSandbox(); err != nil {
		return nil, err
	}
	c := protocol.CallerFrom(ctx)
	err := s.inTx(ctx, c.Account, func(tx *sql.Tx) error {
		var status, otp string
		err := tx.QueryRowContext(ctx, `SELECT status, otp FROM sns_sandbox WHERE region = ? AND phone = ?`, c.Region, in.PhoneNumber).Scan(&status, &otp)
		if errors.Is(err, sql.ErrNoRows) {
			return errSandboxNotFound()
		}
		if err != nil {
			return err
		}
		if status != "Verified" && in.OneTimePassword != otp {
			return protocol.Errorf(http.StatusBadRequest, "VerificationException", "The one-time password is wrong.")
		}
		_, err = tx.ExecContext(ctx, `UPDATE sns_sandbox SET status = 'Verified' WHERE region = ? AND phone = ?`, c.Region, in.PhoneNumber)
		return err
	})
	return &sandboxOut{}, err
}

func (s *Service) deleteSandboxNumber(ctx context.Context, in *sandboxIn) (*sandboxOut, error) {
	if err := s.requireSandbox(); err != nil {
		return nil, err
	}
	c := protocol.CallerFrom(ctx)
	err := s.inTx(ctx, c.Account, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `DELETE FROM sns_sandbox WHERE region = ? AND phone = ?`, c.Region, in.PhoneNumber)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return errSandboxNotFound()
		}
		return nil
	})
	return &sandboxOut{}, err
}

func (s *Service) listSandboxNumbers(ctx context.Context, in *sandboxIn) (*sandboxOut, error) {
	if err := s.requireSandbox(); err != nil {
		return nil, err
	}
	start, err := offset(in.NextToken)
	if err != nil {
		return nil, err
	}
	size := pageSize
	if in.MaxResults > 0 && in.MaxResults < size {
		size = in.MaxResults
	}
	c := protocol.CallerFrom(ctx)
	out := &sandboxOut{PhoneNumbers: []sandboxNumber{}}
	err = s.inTx(ctx, c.Account, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `SELECT phone, status FROM sns_sandbox WHERE region = ? ORDER BY phone LIMIT ? OFFSET ?`, c.Region, size+1, start)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var n sandboxNumber
			if err := rows.Scan(&n.PhoneNumber, &n.Status); err != nil {
				return err
			}
			out.PhoneNumbers = append(out.PhoneNumbers, n)
		}
		return rows.Err()
	})
	if len(out.PhoneNumbers) > size {
		out.PhoneNumbers = out.PhoneNumbers[:size]
		out.NextToken = strconv.Itoa(start + size)
	}
	return out, err
}

// sandboxAllows reports whether SMS can go to phone: always outside the
// sandbox, and only to verified numbers inside it.
func (s *Service) sandboxAllows(ctx context.Context, db querier, region, phone string) (bool, error) {
	if !s.sandbox {
		return true, nil
	}
	var verified bool
	err := db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM sns_sandbox WHERE region = ? AND phone = ? AND status = 'Verified')`,
		region, "+"+strings.TrimPrefix(phone, "+")).Scan(&verified)
	return verified, err
}

// withinSpendLimit reports whether one more SMS fits in MonthlySpendLimit.
// Without that attribute, there is no limit.
func (s *Service) withinSpendLimit(ctx context.Context, db querier, region string) (bool, error) {
	var raw []byte
	err := db.QueryRowContext(ctx, `SELECT attributes FROM sns_sms WHERE region = ?`, region).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	attrs := map[string]string{}
	if err := json.Unmarshal(raw, &attrs); err != nil {
		return false, err
	}
	limit, err := strconv.ParseFloat(attrs["MonthlySpendLimit"], 64)
	if attrs["MonthlySpendLimit"] == "" || err != nil {
		return true, nil
	}
	now := s.now().UTC()
	monthStart := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, time.UTC)
	var sent int
	err = db.QueryRowContext(ctx, `SELECT COUNT(*) FROM sns_outbox WHERE region = ? AND kind = 'sms' AND time >= ?`, region, monthStart.UnixNano()).Scan(&sent)
	return float64(sent+1)*smsPriceUSD <= limit+1e-9, err
}

// validateSMSAttributes checks the values SetSMSAttributes accepts.
func validateSMSAttributes(attrs map[string]string) error {
	for name, value := range attrs {
		if value == "" {
			// An empty value puts the setting back to its default, as Terraform's destroy does.
			continue
		}
		switch name {
		case "DefaultSMSType":
			if value != "Promotional" && value != "Transactional" {
				return errInvalid("DefaultSMSType")
			}
		case "MonthlySpendLimit":
			if n, err := strconv.ParseFloat(value, 64); err != nil || n < 0 {
				return errInvalid("MonthlySpendLimit")
			}
		case "DeliveryStatusSuccessSamplingRate":
			if n, err := strconv.Atoi(value); err != nil || n < 0 || n > 100 {
				return errInvalid("DeliveryStatusSuccessSamplingRate")
			}
		}
	}
	return nil
}
