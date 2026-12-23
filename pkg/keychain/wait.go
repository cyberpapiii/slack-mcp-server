package keychain

import (
	"time"

	"go.uber.org/zap"
)

// promptAfter is how long a Keychain read may take before startup
// says why it is stuck. A trusted read answers in milliseconds.
const promptAfter = 3 * time.Second

// WarnWhileWaiting logs one warning if stop is not called within promptAfter.
//
// SecItemCopyMatching can block on a prompt past Plug's initialize timeout.
func WarnWhileWaiting(logger *zap.Logger, credential string) (stop func()) {
	timer := time.AfterFunc(promptAfter, func() {
		logger.Warn("Still waiting on macOS Keychain; macOS is likely showing an access prompt for this rebuilt binary. Click Always Allow on the Mac to continue",
			zap.String("credential", credential),
			zap.Duration("waited", promptAfter))
	})
	return func() { timer.Stop() }
}
