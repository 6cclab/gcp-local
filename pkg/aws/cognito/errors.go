package cognito

import (
	"net/http"

	"github.com/6cclab/stackyard/pkg/aws/protocol"
)

func fail(code, format string, args ...any) *protocol.Error {
	return protocol.Errorf(http.StatusBadRequest, code, format, args...)
}

func invalidParam(format string, args ...any) *protocol.Error {
	return fail("InvalidParameterException", format, args...)
}

func notAuthorized(format string, args ...any) *protocol.Error {
	return fail("NotAuthorizedException", format, args...)
}

func notFound(format string, args ...any) *protocol.Error {
	return fail("ResourceNotFoundException", format, args...)
}

func userNotFound() *protocol.Error {
	return fail("UserNotFoundException", "User does not exist.")
}

func poolNotFound(id string) *protocol.Error {
	return notFound("User pool %s does not exist.", id)
}

func clientNotFound(id string) *protocol.Error {
	return notFound("User pool client %s does not exist.", id)
}

func invalidPassword(msg string) *protocol.Error {
	return fail("InvalidPasswordException", "Password did not conform with policy: %s", msg)
}

func lambdaFailure(trigger string, err error) *protocol.Error {
	return fail("UserLambdaValidationException", "%s failed with error %s.", trigger, err.Error())
}
