// Package acm manages certificates issued by a local CA and imported certificates.
package acm

import (
	"context"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"database/sql"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"net/http"
	"path/filepath"
	"slices"
	"strconv"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/6cclab/stackyard/pkg/aws/awslocal"
	"github.com/6cclab/stackyard/pkg/aws/protocol"
	"github.com/6cclab/stackyard/pkg/seal"
)

const TargetPrefix = "CertificateManager"

type Options struct {
	Random    io.Reader
	HasCNAME  func(account, name, value string) bool
	LockUsers func(context.Context, string) ([]string, func())
}

type Service struct {
	mu     sync.Mutex
	dir    string
	sealer *seal.Sealer
	closed bool
	dbs    *awslocal.DBs
	now    func() time.Time
	table  *protocol.Table
	opts   Options
}

type tag struct{ Key, Value string }
type record struct {
	ARN, Method, Token, KeyAlgorithm string
	Names                            []string
	Options                          map[string]string
	Tags                             []tag
	Validation                       []validation
	Certificate, Chain               string
	EncryptedKey                     []byte
	Created, Issued, Imported        time.Time
	Renewed                          time.Time
}
type validation struct {
	DomainName, ValidationMethod, ValidationStatus string
	ResourceRecord                                 *dnsRecord `json:",omitempty"`
}
type dnsRecord struct{ Name, Type, Value string }
type input struct {
	CertificateArn, DomainName, ValidationMethod, IdempotencyToken, KeyAlgorithm, NextToken string
	SubjectAlternativeNames, CertificateStatuses                                            []string
	Options                                                                                 map[string]string
	Tags                                                                                    []tag
	Certificate, PrivateKey, CertificateChain                                               []byte
	MaxItems                                                                                int
	Includes                                                                                struct {
		KeyTypes, KeyUsage, ExtendedKeyUsage []string
		ExportOption, ManagedBy              string
	}
	SortBy, SortOrder string
}
type output map[string]any

func Open(dir string, now func() time.Time, options ...Options) *Service {
	if now == nil {
		now = time.Now
	}
	s := &Service{dir: dir, now: now, table: protocol.NewTable("acm"), dbs: awslocal.NewDBs(dir, "acm", []string{
		`CREATE TABLE certificates (region TEXT NOT NULL, arn TEXT NOT NULL, body BLOB NOT NULL, PRIMARY KEY(region,arn)); CREATE TABLE authority (id INTEGER PRIMARY KEY, body BLOB NOT NULL)`,
	})}
	if len(options) != 0 {
		s.opts = options[0]
	}
	if s.opts.Random == nil {
		s.opts.Random = rand.Reader
	}
	for _, action := range []string{"ImportCertificate", "RequestCertificate", "DescribeCertificate", "ListCertificates",
		"GetCertificate", "DeleteCertificate", "AddTagsToCertificate", "RemoveTagsFromCertificate", "ListTagsForCertificate",
		"RenewCertificate", "UpdateCertificateOptions", "ResendValidationEmail"} {
		protocol.Register(s.table, action, func(ctx context.Context, in *input) (*output, error) {
			var users []string
			if s.opts.LockUsers != nil && in.CertificateArn != "" && (action == "DeleteCertificate" || action == "DescribeCertificate") {
				var unlock func()
				users, unlock = s.opts.LockUsers(ctx, in.CertificateArn)
				if action == "DeleteCertificate" {
					defer unlock()
				} else {
					unlock()
				}
			}
			s.mu.Lock()
			defer s.mu.Unlock()
			if s.closed {
				return nil, errors.New("ACM is closed")
			}
			c := protocol.CallerFrom(ctx)
			db, err := s.dbs.For(c.Account)
			if err != nil {
				return nil, err
			}
			out, err := s.call(db, c, action, in, users)
			return &out, err
		})
	}
	return s
}

func (s *Service) Table() *protocol.Table { return s.table }
func (s *Service) Handler() http.Handler  { return protocol.JSONHandler(s.table, TargetPrefix, "1.1") }
func (s *Service) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.closed = true
	return s.dbs.Close()
}
func fault(code, msg string, args ...any) error { return protocol.Errorf(400, code, msg, args...) }

func load(db *sql.DB, c protocol.Caller, arn string) (*record, error) {
	var raw []byte
	err := db.QueryRow("SELECT body FROM certificates WHERE region=? AND arn=?", c.Region, arn).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, fault("ResourceNotFoundException", "Certificate %s not found.", arn)
	}
	if err != nil {
		return nil, err
	}
	var r record
	return &r, json.Unmarshal(raw, &r)
}
func all(db *sql.DB, region string) ([]record, error) {
	rows, err := db.Query("SELECT body FROM certificates WHERE region=? ORDER BY arn", region)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var records []record
	for rows.Next() {
		var raw []byte
		var r record
		if err := rows.Scan(&raw); err != nil {
			return nil, err
		}
		if err := json.Unmarshal(raw, &r); err != nil {
			return nil, err
		}
		records = append(records, r)
	}
	return records, rows.Err()
}
func save(db *sql.DB, region string, r *record) error {
	raw, err := json.Marshal(r)
	if err != nil {
		return err
	}
	_, err = db.Exec("INSERT INTO certificates VALUES (?,?,?) ON CONFLICT(region,arn) DO UPDATE SET body=excluded.body", region, r.ARN, raw)
	return err
}
func (s *Service) next(db *sql.DB, c protocol.Caller, r *record) error {
	if r.Certificate != "" || r.Method != "DNS" {
		return nil
	}
	allValidated, changed := true, false
	for i, option := range r.Validation {
		if option.ValidationStatus == "SUCCESS" {
			continue
		}
		rr := option.ResourceRecord
		if s.opts.HasCNAME != nil && s.opts.HasCNAME(c.Account, rr.Name, rr.Value) {
			r.Validation[i].ValidationStatus = "SUCCESS"
			changed = true
		} else {
			allValidated = false
		}
	}
	if allValidated {
		if err := s.issue(db, c.Account, r); err != nil {
			return err
		}
	}
	if changed || allValidated {
		return save(db, c.Region, r)
	}
	return nil
}

func (s *Service) call(db *sql.DB, c protocol.Caller, action string, in *input, users []string) (output, error) {
	switch action {
	case "ListCertificates":
		return s.list(db, c, in)
	case "RequestCertificate":
		return s.request(db, c, in)
	case "ImportCertificate":
		return s.importCertificate(db, c, in)
	}
	r, err := load(db, c, in.CertificateArn)
	if err != nil {
		return nil, err
	}
	switch action {
	case "DeleteCertificate":
		if len(users) != 0 {
			return nil, fault("ResourceInUseException", "Certificate %s is in use.", r.ARN)
		}
		_, err := db.Exec("DELETE FROM certificates WHERE region=? AND arn=?", c.Region, r.ARN)
		return output{}, err
	case "DescribeCertificate":
		if err := s.next(db, c, r); err != nil {
			return nil, err
		}
		detail := r.summary(s.now())
		detail["CreatedAt"], detail["Type"], detail["Options"] = epoch(r.Created), "AMAZON_ISSUED", r.Options
		detail["InUseBy"] = append([]string{}, users...)
		if len(users) != 0 {
			detail["InUse"] = true
			if r.Method != "" {
				detail["RenewalEligibility"] = "ELIGIBLE"
			}
		}
		if r.Method != "" {
			detail["DomainValidationOptions"] = r.Validation
		}
		if !r.Issued.IsZero() {
			detail["IssuedAt"] = epoch(r.Issued)
		}
		if !r.Renewed.IsZero() {
			detail["RenewalSummary"] = output{"RenewalStatus": "SUCCESS", "UpdatedAt": epoch(r.Renewed), "DomainValidationOptions": r.Validation}
		}
		if !r.Imported.IsZero() {
			detail["Type"], detail["ImportedAt"] = "IMPORTED", epoch(r.Imported)
		}
		if leaf := r.leaf(); leaf != nil {
			detail["Subject"], detail["Issuer"], detail["Serial"] = leaf.Subject.String(), leaf.Issuer.String(), leaf.SerialNumber.Text(16)
			detail["SignatureAlgorithm"] = leaf.SignatureAlgorithm.String()
		}
		return output{"Certificate": detail}, nil
	case "GetCertificate":
		if err := s.next(db, c, r); err != nil {
			return nil, err
		}
		if r.Certificate == "" {
			return nil, fault("RequestInProgressException", "Certificate %s is still pending validation.", r.ARN)
		}
		return output{"Certificate": r.Certificate, "CertificateChain": r.Chain}, nil
	case "ListTagsForCertificate":
		return output{"Tags": append([]tag{}, r.Tags...)}, nil
	case "AddTagsToCertificate", "RemoveTagsFromCertificate":
		for _, entry := range in.Tags {
			r.Tags = slices.DeleteFunc(r.Tags, func(t tag) bool {
				return t.Key == entry.Key && (action == "AddTagsToCertificate" || entry.Value == "" || t.Value == entry.Value)
			})
			if action == "AddTagsToCertificate" {
				r.Tags = append(r.Tags, entry)
			}
		}
	case "RenewCertificate":
		if r.Method == "" || r.Certificate == "" {
			return nil, fault("InvalidStateException", "Certificate %s cannot be renewed.", r.ARN)
		}
		if err := s.issue(db, c.Account, r); err != nil {
			return nil, err
		}
		r.Renewed = s.now()
	case "UpdateCertificateOptions":
		for key, value := range in.Options {
			r.Options[key] = value
		}
	case "ResendValidationEmail":
		return output{}, nil
	}
	return output{}, save(db, c.Region, r)
}

func epoch(t time.Time) float64 { return float64(t.UnixMilli()) / 1000 }
func (r *record) summary(now time.Time) output {
	status := "PENDING_VALIDATION"
	detail := output{"CertificateArn": r.ARN, "DomainName": r.Names[0], "Status": status, "KeyAlgorithm": r.KeyAlgorithm,
		"SubjectAlternativeNames": r.Names, "SubjectAlternativeNameSummaries": r.Names, "HasAdditionalSubjectAlternativeNames": false,
		"RenewalEligibility": "INELIGIBLE", "InUse": false}
	if r.KeyAlgorithm == "" {
		detail["KeyAlgorithm"] = "RSA-2048"
	}
	if r.Method == "" {
		detail["Type"], detail["CertificateKeyPairOrigin"] = "IMPORTED", "CUSTOMER_PROVIDED"
	} else {
		detail["Type"], detail["CertificateKeyPairOrigin"] = "AMAZON_ISSUED", "AWS_MANAGED"
	}
	if cert := r.leaf(); cert != nil {
		switch cert.PublicKeyAlgorithm {
		case x509.RSA:
			detail["KeyAlgorithm"] = rsaAlgorithm(cert)
		case x509.ECDSA:
			detail["KeyAlgorithm"] = ecAlgorithm(cert)
		}
		status = "ISSUED"
		if !now.Before(cert.NotAfter) {
			status = "EXPIRED"
		}
		detail["Status"], detail["NotBefore"], detail["NotAfter"] = status, epoch(cert.NotBefore), epoch(cert.NotAfter)
		detail["KeyUsages"], detail["ExtendedKeyUsages"] = certificateUsages(cert)
	}
	return detail
}

func (s *Service) list(db *sql.DB, c protocol.Caller, in *input) (output, error) {
	records, err := all(db, c.Region)
	if err != nil {
		return nil, err
	}
	slices.SortStableFunc(records, func(a, b record) int {
		order := a.Created.Compare(b.Created)
		if in.SortOrder == "DESCENDING" {
			return -order
		}
		return order
	})
	items := []output{}
	keyTypes := in.Includes.KeyTypes
	if len(keyTypes) == 0 {
		keyTypes = []string{"RSA-1024", "RSA-2048"}
	}
	for _, r := range records {
		if err := s.next(db, c, &r); err != nil {
			return nil, err
		}
		item := r.summary(s.now())
		if len(in.CertificateStatuses) != 0 && !slices.Contains(in.CertificateStatuses, item["Status"].(string)) {
			continue
		}
		if !slices.Contains(keyTypes, item["KeyAlgorithm"].(string)) {
			continue
		}
		usages, _ := item["KeyUsages"].([]output)
		extended, _ := item["ExtendedKeyUsages"].([]output)
		if !includesAny(in.Includes.KeyUsage, usages) || !includesAny(in.Includes.ExtendedKeyUsage, extended) ||
			in.Includes.ExportOption != "" && r.Options["Export"] != in.Includes.ExportOption || in.Includes.ManagedBy != "" {
			continue
		}
		item["KeyUsages"], item["ExtendedKeyUsages"] = usageNames(usages), usageNames(extended)
		item["CreatedAt"], item["ExportOption"] = epoch(r.Created), r.Options["Export"]
		if !r.Issued.IsZero() {
			item["IssuedAt"] = epoch(r.Issued)
		}
		if !r.Imported.IsZero() {
			item["ImportedAt"] = epoch(r.Imported)
		}
		items = append(items, item)
	}
	offset := 0
	if in.NextToken != "" {
		offset, err = strconv.Atoi(in.NextToken)
		if err != nil || offset < 0 || offset > len(items) {
			return nil, fault("InvalidArgsException", "Invalid NextToken.")
		}
	}
	maxItems := in.MaxItems
	if maxItems <= 0 {
		maxItems = 1000
	}
	end := offset + min(maxItems, len(items)-offset)
	out := output{"CertificateSummaryList": items[offset:end]}
	if end < len(items) {
		out["NextToken"] = strconv.Itoa(end)
	}
	return out, nil
}

func usageNames(values []output) []string {
	names := make([]string, 0, len(values))
	for _, usage := range values {
		names = append(names, usage["Name"].(string))
	}
	return names
}

func includesAny(filter []string, values []output) bool {
	return len(filter) == 0 || slices.ContainsFunc(values, func(v output) bool { return slices.Contains(filter, v["Name"].(string)) })
}
func (s *Service) newRecord(c protocol.Caller, in *input) (*record, error) {
	id, err := uuid.NewRandomFromReader(s.opts.Random)
	if err != nil {
		return nil, err
	}
	options := map[string]string{"CertificateTransparencyLoggingPreference": "ENABLED", "Export": "DISABLED"}
	for key, value := range in.Options {
		options[key] = value
	}
	return &record{ARN: awslocal.MakeARN("acm", c.Region, c.Account, "certificate/"+id.String()), Created: s.now(),
		Tags: in.Tags, Options: options}, nil
}

// Certificate returns the currently issued key pair to a local listener.
func (s *Service) Certificate(c protocol.Caller, arn string) (*tls.Certificate, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil, errors.New("ACM is closed")
	}
	db, err := s.dbs.For(c.Account)
	if err != nil {
		return nil, err
	}
	r, err := load(db, c, arn)
	if err != nil {
		return nil, err
	}
	if err := s.next(db, c, r); err != nil {
		return nil, err
	}
	if r.Certificate == "" {
		return nil, fault("RequestInProgressException", "Certificate %s is pending validation.", arn)
	}
	sealer, err := s.keySealer()
	if err != nil {
		return nil, err
	}
	key, err := sealer.Open(r.EncryptedKey, r.ARN)
	if err != nil {
		return nil, err
	}
	pair, err := tls.X509KeyPair([]byte(r.Certificate+"\n"+r.Chain), key)
	return &pair, err
}

func (r *record) leaf() *x509.Certificate {
	block, _ := pem.Decode([]byte(r.Certificate))
	if block == nil {
		return nil
	}
	leaf, _ := x509.ParseCertificate(block.Bytes)
	return leaf
}

func (s *Service) keySealer() (*seal.Sealer, error) {
	if s.sealer != nil {
		return s.sealer, nil
	}
	var err error
	s.sealer, err = seal.FromFile(filepath.Join(awslocal.GlobalDir(s.dir), "seal.key"))
	return s.sealer, err
}
