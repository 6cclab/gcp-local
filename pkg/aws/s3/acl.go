package s3

import (
	"bytes"
	"context"
	"encoding/xml"
	"net/http"
	"regexp"
	"strings"
)

const (
	allUsers           = "http://acs.amazonaws.com/groups/global/AllUsers"
	authenticatedUsers = "http://acs.amazonaws.com/groups/global/AuthenticatedUsers"
	objectACL          = "x-amz-acl-policy"
	objectOwner        = "x-amz-acl-owner"
)

type aclPolicy struct {
	XMLName   xml.Name `xml:"AccessControlPolicy"`
	Namespace string   `xml:"xmlns,attr,omitempty"`
	Owner     owner
	Grants    []aclGrant `xml:"AccessControlList>Grant"`
}

type aclGrant struct {
	Grantee    aclGrantee
	Permission string
}

type aclGrantee struct {
	Namespace   string `xml:"xmlns:xsi,attr,omitempty"`
	Type        string `xml:"xsi:type,attr,omitempty"`
	ID          string `xml:",omitempty"`
	URI         string `xml:",omitempty"`
	DisplayName string `xml:",omitempty"`
}

func canonicalGrant(id, permission string) aclGrant {
	return aclGrant{Grantee: aclGrantee{Namespace: "http://www.w3.org/2001/XMLSchema-instance", Type: "CanonicalUser", ID: id}, Permission: permission}
}

var grantHeader = regexp.MustCompile(`^\s*(id|uri|emailAddress)\s*=\s*"([^"]+)"\s*$`)

var grantHeaders = []struct{ header, permission string }{
	{"X-Amz-Grant-Read", "READ"}, {"X-Amz-Grant-Write", "WRITE"},
	{"X-Amz-Grant-Read-Acp", "READ_ACP"}, {"X-Amz-Grant-Write-Acp", "WRITE_ACP"},
	{"X-Amz-Grant-Full-Control", "FULL_CONTROL"},
}

func hasACL(r *http.Request) bool {
	if r.Header.Get("X-Amz-Acl") != "" {
		return true
	}
	for _, h := range grantHeaders {
		if r.Header.Get(h.header) != "" {
			return true
		}
	}
	return false
}

func aclNotSupported() error {
	return s3Errorf(400, "AccessControlListNotSupported", "The bucket does not allow ACLs")
}

func parseACL(r *http.Request, account, bucketAccount string, body []byte, isBucket bool) ([]byte, error) {
	canned := r.Header.Get("X-Amz-Acl")
	var acl aclPolicy
	acl.Owner = ownerOf(account)
	acl.Namespace = XMLNS
	var grants []aclGrant
	for _, h := range grantHeaders {
		for _, line := range r.Header.Values(h.header) {
			for _, part := range strings.Split(line, ",") {
				matches := grantHeader.FindStringSubmatch(part)
				if matches == nil {
					return nil, invalidArgument("Invalid grant header %s", h.header)
				}
				switch matches[1] {
				case "id":
					grants = append(grants, canonicalGrant(matches[2], h.permission))
				case "uri":
					grants = append(grants, aclGrant{Grantee: aclGrantee{URI: matches[2]}, Permission: h.permission})
				case "emailAddress":
					return nil, s3Errorf(400, "UnresolvableGrantByEmailAddress", "The e-mail address you provided does not match any account on record.")
				}
			}
		}
	}
	switch {
	case len(bytes.TrimSpace(body)) > 0:
		if canned != "" || len(grants) > 0 {
			return nil, invalidArgument("Specifying both an ACL and grants is not allowed.")
		}
		if err := xml.Unmarshal(body, &acl); err != nil {
			return nil, malformedXML()
		}
		if acl.Owner.ID != ownerOf(account).ID {
			return nil, s3Errorf(403, "AccessDenied", "Access Denied")
		}
	case len(grants) > 0:
		if canned != "" {
			return nil, invalidArgument("Specifying both an ACL and grants is not allowed.")
		}
		acl.Grants = grants
	default:
		switch canned {
		case "", "private", "public-read", "public-read-write", "authenticated-read":
			return cannedACL(account, canned), nil
		case "log-delivery-write":
			if isBucket {
				return cannedACL(account, canned), nil
			}
		case "bucket-owner-read", "bucket-owner-full-control":
			if !isBucket {
				acl.Grants = []aclGrant{canonicalGrant(acl.Owner.ID, "FULL_CONTROL")}
				if account != bucketAccount {
					permission := "READ"
					if canned == "bucket-owner-full-control" {
						permission = "FULL_CONTROL"
					}
					acl.Grants = append(acl.Grants, canonicalGrant(ownerOf(bucketAccount).ID, permission))
				}
				return xml.Marshal(acl)
			}
		case "aws-exec-read":
			if !isBucket {
				return cannedACL(account, "private"), nil
			}
		}
		return nil, invalidArgument("The canned ACL is not valid for this resource.")
	}
	acl.Namespace = XMLNS
	if len(acl.Grants) > 100 {
		return nil, invalidArgument("The maximum number of grants per ACL is 100.")
	}
	for i := range acl.Grants {
		g := &acl.Grants[i]
		switch g.Permission {
		case "READ", "WRITE", "READ_ACP", "WRITE_ACP", "FULL_CONTROL":
		default:
			return nil, invalidArgument("Invalid ACL permission.")
		}
		g.Grantee.Namespace = "http://www.w3.org/2001/XMLSchema-instance"
		switch {
		case g.Grantee.ID != "" && g.Grantee.URI == "":
			g.Grantee.Type = "CanonicalUser"
		case g.Grantee.ID == "" && (g.Grantee.URI == allUsers || g.Grantee.URI == authenticatedUsers || g.Grantee.URI == "http://acs.amazonaws.com/groups/s3/LogDelivery"):
			g.Grantee.Type = "Group"
		default:
			return nil, invalidArgument("Invalid ACL grantee.")
		}
	}
	return xml.Marshal(acl)
}

func (s *Service) objectOwnership(ctx context.Context, bucket string) (string, error) {
	raw, _, err := s.st.config(ctx, s.st.db, bucket, "ownershipControls")
	var controls struct {
		Ownership string `xml:"Rule>ObjectOwnership"`
	}
	if len(raw) > 0 && err == nil {
		err = xml.Unmarshal(raw, &controls)
	}
	return controls.Ownership, err
}

func (s *Service) bucketPublicBlock(ctx context.Context, name string) (publicAccessBlock, error) {
	raw, _, err := s.st.config(ctx, s.st.db, name, "publicAccessBlock")
	var block publicAccessBlock
	if len(raw) > 0 && err == nil {
		err = xml.Unmarshal(raw, &block)
	}
	return block, err
}

func (s *Service) publicACLBlocked(rq *req) (bool, error) {
	block, err := s.bucketPublicBlock(rq.ctx, rq.bucket)
	return block.BlockPublicAcls || (rq.accessPoint != nil && rq.accessPoint.Block.BlockPublicAcls), err
}

func denyPublicACL(body []byte) error {
	var acl aclPolicy
	if err := xml.Unmarshal(body, &acl); err != nil {
		return err
	}
	for _, grant := range acl.Grants {
		if grant.Grantee.URI == allUsers || grant.Grantee.URI == authenticatedUsers {
			return s3Errorf(403, "AccessDenied", "Access Denied")
		}
	}
	return nil
}

func (s *Service) checkPublicACL(rq *req, body []byte) error {
	blocked, err := s.publicACLBlocked(rq)
	if err != nil || !blocked {
		return err
	}
	return denyPublicACL(body)
}

func (s *Service) newObjectACL(rq *req, b *bucket, meta map[string]string) error {
	ownership, err := s.objectOwnership(rq.ctx, b.Name)
	if err != nil {
		return err
	}
	if ownership == "BucketOwnerEnforced" && hasACL(rq.r) {
		if rq.r.Header.Get("X-Amz-Acl") != "bucket-owner-full-control" || hasGrantHeaders(rq.r) {
			return aclNotSupported()
		}
		return nil
	}
	if ownership == "BucketOwnerEnforced" {
		return nil
	}
	account := rq.caller.Account
	if ownership == "BucketOwnerPreferred" && rq.r.Header.Get("X-Amz-Acl") == "bucket-owner-full-control" {
		account = b.Account
	}
	meta[objectOwner] = account
	if !hasACL(rq.r) {
		return nil
	}
	body, err := parseACL(rq.r, account, b.Account, nil, false)
	if err != nil {
		return err
	}
	if err := s.checkPublicACL(rq, body); err != nil {
		return err
	}
	meta[objectACL] = string(body)
	return nil
}

func hasGrantHeaders(r *http.Request) bool {
	for _, h := range grantHeaders {
		if r.Header.Get(h.header) != "" {
			return true
		}
	}
	return false
}

func objectACLAccount(o *object, b *bucket) string {
	if account := o.Meta[objectOwner]; account != "" {
		return account
	}
	return b.Account
}

func storedObjectACL(o *object, b *bucket) []byte {
	if body := o.Meta[objectACL]; body != "" {
		return []byte(body)
	}
	return cannedACL(objectACLAccount(o, b), o.Meta["x-amz-acl"])
}

func aclPermission(action string, object bool) string {
	if object {
		switch action {
		case "s3:GetObject", "s3:GetObjectVersion":
			return "READ"
		case "s3:GetObjectAcl", "s3:GetObjectVersionAcl":
			return "READ_ACP"
		case "s3:PutObjectAcl", "s3:PutObjectVersionAcl":
			return "WRITE_ACP"
		}
		return ""
	}
	switch action {
	case "s3:ListBucket", "s3:ListBucketVersions", "s3:ListBucketMultipartUploads":
		return "READ"
	case "s3:PutObject":
		return "WRITE"
	case "s3:GetBucketAcl":
		return "READ_ACP"
	case "s3:PutBucketAcl":
		return "WRITE_ACP"
	}
	return ""
}

// ACLAllows reports whether an ACL supplies the resource-side permission.
func (s *Service) ACLAllows(ctx context.Context, bucketName, key, version, action, account string) (bool, error) {
	bucketPermission, objectPermission := aclPermission(action, false), aclPermission(action, true)
	if bucketPermission == "" && (key == "" || objectPermission == "") {
		return false, nil
	}
	b, err := s.st.bucket(ctx, s.st.db, bucketName)
	if err != nil {
		return false, err
	}
	ownership, err := s.objectOwnership(ctx, bucketName)
	if err != nil || ownership == "BucketOwnerEnforced" {
		return false, err
	}
	block, err := s.bucketPublicBlock(ctx, bucketName)
	if err != nil {
		return false, err
	}
	ignorePublic := block.IgnorePublicAcls
	if bucketPermission != "" {
		body, _, err := s.st.config(ctx, s.st.db, bucketName, "acl")
		if err != nil {
			return false, err
		}
		if aclGrants(body, bucketPermission, account, b.Account, ignorePublic) {
			return true, nil
		}
	}
	if key != "" && objectPermission != "" {
		o, err := s.st.getObject(ctx, s.st.db, bucketName, key, version)
		if e, ok := err.(*s3Error); ok && (e.status == 404 || e.status == 405) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		if account != "" && account != b.Account && account == objectACLAccount(o, b) {
			return true, nil
		}
		return aclGrants(storedObjectACL(o, b), objectPermission, account, b.Account, ignorePublic), nil
	}
	return false, nil
}

func aclGrants(body []byte, permission, account, bucketAccount string, ignorePublic bool) bool {
	var acl aclPolicy
	if xml.Unmarshal(body, &acl) != nil {
		return false
	}
	for _, g := range acl.Grants {
		if g.Permission != permission && g.Permission != "FULL_CONTROL" {
			continue
		}
		if account != "" && account != bucketAccount && g.Grantee.ID == ownerOf(account).ID {
			return true
		}
		if !ignorePublic && (g.Grantee.URI == allUsers || (g.Grantee.URI == authenticatedUsers && account != "")) {
			return true
		}
	}
	return false
}
