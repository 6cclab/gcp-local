// Package certmanager is a placeholder that pins the API's Go modules in go.mod for
// the build; replace it with the emulator.
package certmanager

import (
	_ "cloud.google.com/go/certificatemanager/apiv1"
	_ "cloud.google.com/go/certificatemanager/apiv1/certificatemanagerpb"
)
