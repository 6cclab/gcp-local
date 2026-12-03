package storage

import (
	"errors"
	"fmt"
	"net/http"
)

// apiError is an error the API returns to the client, with the HTTP status and
// the GCS "reason" code.
type apiError struct {
	Code    int
	Reason  string
	Message string
	XMLCode string // error code on XML-API paths; derived from Code when empty
}

func (e *apiError) Error() string {
	return fmt.Sprintf("%d %s: %s", e.Code, e.Reason, e.Message)
}

func badRequest(reason, msg string) error {
	return &apiError{Code: http.StatusBadRequest, Reason: reason, Message: msg}
}

func bucketNotFound() error {
	return &apiError{http.StatusNotFound, "notFound", "The specified bucket does not exist.", "NoSuchBucket"}
}

func objectNotFound(bucket, name string) error {
	return &apiError{http.StatusNotFound, "notFound", fmt.Sprintf("No such object: %s/%s", bucket, name), "NoSuchKey"}
}

func notFound(msg string) error {
	return &apiError{Code: http.StatusNotFound, Reason: "notFound", Message: msg}
}

func conflict(msg string) error {
	return &apiError{Code: http.StatusConflict, Reason: "conflict", Message: msg}
}

func signedURLExpired() error {
	return &apiError{http.StatusBadRequest, "expiredToken", "The provided token has expired.", "ExpiredToken"}
}

func preconditionFailed() error {
	return &apiError{http.StatusPreconditionFailed, "conditionNotMet", "At least one of the pre-conditions you specified did not hold.", "PreconditionFailed"}
}

func notModified() error {
	return &apiError{Code: http.StatusNotModified, Reason: "notModified", Message: "Not Modified"}
}

// asAPIError converts any error to an apiError; unknown errors become a 500.
func asAPIError(err error) *apiError {
	var ae *apiError
	if errors.As(err, &ae) {
		return ae
	}
	return &apiError{Code: http.StatusInternalServerError, Reason: "internalError", Message: err.Error()}
}

// xmlCode returns the XML-API error code for the error.
func (e *apiError) xmlCode() string {
	if e.XMLCode != "" {
		return e.XMLCode
	}
	switch e.Code {
	case http.StatusBadRequest:
		return "InvalidArgument"
	case http.StatusNotFound:
		return "NotFound"
	case http.StatusConflict:
		return "Conflict"
	case http.StatusMethodNotAllowed:
		return "MethodNotAllowed"
	case http.StatusNotImplemented:
		return "NotImplemented"
	}
	return "InternalError"
}
