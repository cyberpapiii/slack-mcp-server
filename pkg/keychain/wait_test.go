package keychain

import (
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
)

func TestUnitWarnWhileWaitingLogsAStalledKeychainRead(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		core, logs := observer.New(zapcore.WarnLevel)

		stop := WarnWhileWaiting(zap.New(core), "oauth")
		time.Sleep(promptAfter)
		synctest.Wait()
		stop()

		entries := logs.All()
		if assert.Len(t, entries, 1) {
			assert.Contains(t, entries[0].Message, "Keychain")
			assert.Contains(t, entries[0].Message, "Always Allow")
			assert.Equal(t, "oauth", entries[0].ContextMap()["credential"])
		}
	})
}

func TestUnitWarnWhileWaitingStaysQuietForAFastRead(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		core, logs := observer.New(zapcore.DebugLevel)

		stop := WarnWhileWaiting(zap.New(core), "oauth")
		time.Sleep(promptAfter - time.Millisecond)
		stop()
		time.Sleep(time.Second)
		synctest.Wait()

		assert.Zero(t, logs.Len())
	})
}
