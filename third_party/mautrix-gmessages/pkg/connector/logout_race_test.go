package connector

import (
	"context"
	"testing"

	"maunium.net/go/mautrix/bridgev2/status"
)

// Pigeonhole: Google's "logged out" event for an unpair we asked for comes
// after logging out has already cleared the session.
func TestInvalidateSessionAfterLogout(t *testing.T) {
	gc := &GMClient{Meta: &UserLoginMetadata{}}
	gc.invalidateSession(context.Background(), status.BridgeState{StateEvent: status.StateBadCredentials}, true, false)
}
