package keychain

import (
	"time"

	"go.uber.org/zap"
)

// PromptAfter is how long a Keychain read may take before startup
// says why it is stuck. A trusted read answers in milliseconds.
const PromptAfter = 3 * time.Second

// WarnWhileWaiting logs one warning if stop is not called within after.
//
// SecItemCopyMatching can block on a prompt past Plug’s initialize timeout.
func WarnWhileWaiting(logger *zap.Logger, after time.Duration, credential string) (stop func()) {
	timer := time.AfterFunc(after, func() {
		logger.Warn("Still waiting on macOS Keychain; macOS is likely showing an access prompt for this rebuilt binary. Click Always Allow on the Mac to continue",
			zap.String("credential", credential),
			zap.Duration("waited", after))
	})
	return func() { timer.Stop() }
}
