package capability

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Every preset but the default is a focused, safe subset: nothing destructive,
// and nothing that writes outside the communication preset.
func TestScopedPresets(t *testing.T) {
	for _, preset := range presets {
		if preset.name == DefaultPreset {
			continue
		}
		tools := preset.tools()
		require.NotEmpty(t, tools, preset.name)
		require.NoError(t, validate(tools), preset.name)
		for _, name := range tools {
			tool, _ := Lookup(name)
			assert.False(t, tool.Destructive, "%s exposes %s", preset.name, name)
			assert.True(t, tool.ReadOnly || preset.name == "communication", "%s exposes %s", preset.name, name)
		}
	}
}
