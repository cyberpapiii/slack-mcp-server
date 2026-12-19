package capability

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSelectPrefersFlagsOverTheEnvironment(t *testing.T) {
	env := map[string]string{EnvEnabledTools: DNDGet, EnvToolPreset: PresetLegacyFull}
	getenv := func(key string) string { return env[key] }

	tools, err := Select("", "", getenv)
	require.NoError(t, err)
	assert.Equal(t, []string{DNDGet}, tools, "the environment list beats the environment preset")

	tools, err = Select(ConversationsHistory, "", getenv)
	require.NoError(t, err)
	assert.Equal(t, []string{ConversationsHistory}, tools)

	tools, err = Select("", PresetDailyPower, getenv)
	require.NoError(t, err)
	assert.Equal(t, DailyPowerNames(), tools, "a preset flag beats an inherited tool list")

	tools, err = Select("", "", func(string) string { return "" })
	require.NoError(t, err)
	assert.Equal(t, Names(), tools, "every tool by default")
}

func TestExplicitSelection(t *testing.T) {
	empty := func(string) string { return "" }
	tools, err := Select("channels_list, users_search", PresetDailyPower, empty)
	require.NoError(t, err)
	assert.Equal(t, []string{"channels_list", "users_search"}, tools)
	tools, err = Select("   ", "", empty)
	require.NoError(t, err)
	assert.Equal(t, Names(), tools)
	_, err = Select("  , , ", PresetDailyPower, empty)
	assert.ErrorContains(t, err, "no tool names")
	_, err = Select("channels_list,no_such_tool", "", empty)
	assert.ErrorContains(t, err, "no_such_tool")
}
