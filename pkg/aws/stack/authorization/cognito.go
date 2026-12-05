package authorization

// CognitoTokenOperation reports operations that authenticate within Cognito,
// using an app client, access token, or event feedback token.
func CognitoTokenOperation(operation string) bool {
	switch operation {
	case "InitiateAuth", "RespondToAuthChallenge",
		"ConfirmDevice", "GetDevice", "ListDevices", "UpdateDeviceStatus", "ForgetDevice",
		"StartWebAuthnRegistration", "CompleteWebAuthnRegistration", "ListWebAuthnCredentials", "DeleteWebAuthnCredential",
		"UpdateAuthEventFeedback":
		return true
	default:
		return false
	}
}
