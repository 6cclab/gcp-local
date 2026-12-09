package edge

import (
	"encoding/xml"
	"net/http"
	"strings"
	"time"

	"github.com/6cclab/stackyard/pkg/aws/awslocal"
	"github.com/6cclab/stackyard/pkg/aws/protocol"
	signature "github.com/6cclab/stackyard/pkg/aws/sigv4"
)

func (e *Edge) VerifySignatures(clock func() time.Time) {
	e.signatureClock = clock
}

func (e *Edge) verify(r *http.Request, service string, id awslocal.Identity, issued bool) *signature.Error {
	q := r.URL.Query()
	auth := r.Header.Get("Authorization")
	// aws-local can't check SigV4A signatures (Multi-Region Access Points) or
	// directory bucket session signatures. Accepting them unchecked would let
	// any request through as any access key, so they're refused while
	// signatures are checked.
	if strings.HasPrefix(auth, protocol.SigV4A) || q.Get("X-Amz-Algorithm") == protocol.SigV4A || r.Header.Get("X-Amz-S3session-Token") != "" {
		return &signature.Error{Code: "AccessDenied", Message: "aws-local can't check SigV4A or S3 Express session signatures, so it refuses them while signature checking is on. Turn signature checking off to use Multi-Region Access Points and directory buckets."}
	}
	signed := strings.HasPrefix(auth, "AWS") || q.Has("X-Amz-Algorithm") || q.Has("X-Amz-Credential") || q.Has("AWSAccessKeyId")
	if !signed {
		return nil
	}
	credential := signature.Credential{Secret: "test"}
	if issued {
		credential = signature.Credential{Secret: id.Secret, Token: id.SessionToken, Expires: id.Expires}
	} else if len(id.AccessKey) == 20 && (strings.HasPrefix(id.AccessKey, "AKIA") || strings.HasPrefix(id.AccessKey, "ASIA")) {
		if service == "s3" {
			return &signature.Error{Code: "InvalidAccessKeyId", Message: "The AWS Access Key Id you provided does not exist in our records."}
		}
		return &signature.Error{Code: "InvalidClientTokenId", Message: "The security token included in the request is invalid."}
	}
	name := signingName(service)
	// S3 also answers to the names directory buckets and Object Lambda sign with.
	if scope, ok := protocol.SigningScope(r); ok && service == "s3" && (scope.Service == "s3express" || scope.Service == "s3-object-lambda") {
		name = scope.Service
	}
	return signature.Verify(r, name, credential, e.signatureClock())
}

// signingName is the service name clients sign a routed service's requests
// with. API Gateway HTTP APIs have their own table but sign as apigateway.
func signingName(service string) string {
	switch service {
	case "apigatewayv2":
		return "apigateway"
	case "sso-admin":
		return "sso"
	}
	return service
}

func writeSignatureError(w http.ResponseWriter, r *http.Request, service string, failure *signature.Error) {
	status := http.StatusForbidden
	switch failure.Code {
	case "IncompleteBody", "BadDigest", "XAmzContentSHA256Mismatch", "InvalidRequest":
		status = http.StatusBadRequest
	case "ExpiredToken", "InvalidToken":
		if service == "s3" {
			status = http.StatusBadRequest
		}
	}
	if service == "s3" {
		payload := struct {
			XMLName          xml.Name `xml:"Error"`
			Code, Message    string
			StringToSign     string `xml:",omitempty"`
			CanonicalRequest string `xml:",omitempty"`
			RequestId        string
		}{Code: failure.Code, Message: failure.Message, StringToSign: failure.StringToSign, CanonicalRequest: failure.CanonicalRequest, RequestId: protocol.RequestID()}
		w.Header().Set("Content-Type", "application/xml")
		w.Header().Set("x-amz-request-id", payload.RequestId)
		w.WriteHeader(status)
		if r.Method != http.MethodHead {
			w.Write([]byte(xml.Header))
			xml.NewEncoder(w).Encode(payload)
		}
		return
	}
	writeServiceError(w, r, service, protocol.Errorf(status, failure.Code, "%s", failure.Message))
}

func writeServiceError(w http.ResponseWriter, r *http.Request, service string, failure *protocol.Error) {
	if service == "ec2" {
		protocol.WriteEC2Error(w, failure)
		return
	}
	if service == "route53" {
		protocol.WriteRestXMLError(w, "https://route53.amazonaws.com/doc/2013-04-01/", failure)
		return
	}
	if r.Header.Get("Smithy-Protocol") == "rpc-v2-cbor" {
		protocol.WriteCBORError(w, r, failure)
		return
	}
	if strings.HasPrefix(r.Header.Get("Content-Type"), "application/x-www-form-urlencoded") || service == "iam" || service == "sts" || service == "rds" || service == "elasticloadbalancing" || service == "autoscaling" {
		namespace := map[string]string{
			"iam":                  "https://iam.amazonaws.com/doc/2010-05-08/",
			"sts":                  "https://sts.amazonaws.com/doc/2011-06-15/",
			"sqs":                  "http://queue.amazonaws.com/doc/2012-11-05/",
			"sns":                  "http://sns.amazonaws.com/doc/2010-03-31/",
			"rds":                  "http://rds.amazonaws.com/doc/2014-10-31/",
			"elasticloadbalancing": "http://elasticloadbalancing.amazonaws.com/doc/2015-12-01/",
			"autoscaling":          "http://autoscaling.amazonaws.com/doc/2011-01-01/",
		}[service]
		protocol.WriteQueryError(w, namespace, failure)
		return
	}
	contentType := strings.Split(r.Header.Get("Content-Type"), ";")[0]
	if contentType != "application/x-amz-json-1.0" && contentType != "application/x-amz-json-1.1" {
		contentType = "application/json"
	}
	if r.Header.Get("X-Amzn-Query-Mode") == "true" {
		w.Header().Set("X-Amzn-Query-Error", failure.Code+";"+failure.Fault())
	}
	protocol.WriteJSONError(w, contentType, failure)
}
