package capability

import (
	"errors"
	"fmt"
	"strings"
)

// The tool presets. DefaultPreset applies when neither an enabled-tools list
// nor a preset is configured.
const (
	PresetDailyPower = "daily-power"
	PresetLegacyFull = "legacy-full"
	DefaultPreset    = PresetLegacyFull
)

var presets = []struct {
	name  string
	tools func() []string
}{
	{PresetLegacyFull, Names},
	{PresetDailyPower, DailyPowerNames},
	{"triage", func() []string {
		return []string{SlackAuthStatus, ActivityUnreads, ConversationsUnreads, SavedList, ConversationsGetMessage, ConversationsReplies, ChannelsMe}
	}},
	{"research", func() []string {
		return []string{SlackAuthStatus, ConversationsSearchMessages, ConversationsGetMessage, ConversationsHistory, ConversationsReplies, UsersSearch, ChannelsList, FilesList, CanvasesRead}
	}},
	{"communication", func() []string {
		return []string{SlackAuthStatus, UsersSearch, ChannelsList, ConversationsGetMessage, ConversationsReplies, ConversationsDraftMessage, ConversationsAddMessage, FilesUpload, ReactionsAdd}
	}},
	{"workspace", func() []string {
		return []string{SlackAuthStatus, ChannelsList, ChannelsMe, ChannelsStarred, UsersSearch, UsergroupsList, UsergroupsMine}
	}},
}

func Preset(name string) ([]string, error) {
	for _, preset := range presets {
		if preset.name == name {
			return preset.tools(), nil
		}
	}
	return nil, fmt.Errorf("unknown tool preset %q (valid: %s)", name, strings.Join(PresetNames(), ", "))
}

func PresetNames() []string {
	names := make([]string, len(presets))
	for i, preset := range presets {
		names[i] = preset.name
	}
	return names
}

func PresetHelp() string {
	names := PresetNames()
	for i, name := range names {
		if name == DefaultPreset {
			names[i] += " (default, every tool)"
		}
	}
	return strings.Join(names, " or ")
}

const (
	EnvEnabledTools = "SLACK_MCP_ENABLED_TOOLS"
	EnvToolPreset   = "SLACK_MCP_TOOL_PRESET"
)

// Select resolves the tools from command-line values over the environment: a
// flag beats its variable, and a preset given as a flag beats an enabled-tools
// list inherited from the environment.
func Select(flagTools, flagPreset string, getenv func(string) string) ([]string, error) {
	tools, preset := flagTools, flagPreset
	if tools == "" && preset == "" {
		tools = getenv(EnvEnabledTools)
	}
	if preset == "" {
		preset = getenv(EnvToolPreset)
	}
	if strings.TrimSpace(tools) == "" {
		if preset == "" {
			preset = DefaultPreset
		}
		return Preset(preset)
	}
	var selected []string
	for _, tool := range strings.Split(tools, ",") {
		if tool = strings.TrimSpace(tool); tool != "" {
			selected = append(selected, tool)
		}
	}
	if len(selected) == 0 {
		return nil, errors.New("the enabled-tools list is set but contains no tool names")
	}
	if err := Validate(selected); err != nil {
		return nil, err
	}
	return selected, nil
}

// Validate reports every name that is not a tool in the table.
func Validate(names []string) error {
	var invalid []string
	for _, name := range names {
		if _, ok := Lookup(name); !ok {
			invalid = append(invalid, name)
		}
	}
	if len(invalid) > 0 {
		return fmt.Errorf("invalid tool name(s): %s. Valid tools are: %s",
			strings.Join(invalid, ", "), strings.Join(Names(), ", "))
	}
	return nil
}
