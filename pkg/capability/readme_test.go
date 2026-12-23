package capability

import (
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// readmeRow returns the cells of the README table row that starts with name.
func readmeRow(t *testing.T, name string) []string {
	t.Helper()
	readme, err := os.ReadFile("../../README.md")
	require.NoError(t, err)
	for line := range strings.Lines(string(readme)) {
		if strings.HasPrefix(line, "| `"+name+"`") {
			return strings.Split(strings.Trim(strings.TrimSpace(line), "|"), "|")
		}
	}
	t.Fatalf("README has no table row for %s", name)
	return nil
}

func TestReadmeAllowlistRowsNameTheCatalogTools(t *testing.T) {
	quoted := regexp.MustCompile("`([a-z_]+)`")
	for _, variable := range ChannelAllowlists() {
		var documented []string
		for _, match := range quoted.FindAllStringSubmatch(readmeRow(t, variable)[2], -1) {
			documented = append(documented, match[1])
		}
		slices.Sort(documented)
		assert.Equal(t, names(func(tool Tool) bool { return tool.ChannelAllowlist == variable }), documented, variable)
	}
}

func TestReadmeListsEveryPresetAndItsSize(t *testing.T) {
	for _, preset := range presets {
		assert.Equal(t, strconv.Itoa(len(preset.tools())), strings.TrimSpace(readmeRow(t, preset.name)[1]), preset.name)
	}
}

// The family table lists every tool once.
func TestReadmeFamilyTableListsEveryTool(t *testing.T) {
	readme, err := os.ReadFile("../../README.md")
	require.NoError(t, err)
	_, table, found := strings.Cut(string(readme), "| Family | Tools |")
	require.True(t, found)
	table, _, _ = strings.Cut(table, "\n\n")
	var listed []string
	for _, match := range regexp.MustCompile("`([a-z_]+)`").FindAllStringSubmatch(table, -1) {
		listed = append(listed, match[1])
	}
	assert.ElementsMatch(t, Names(), listed)
}

// Every variable the code reads is documented.
func TestReadmeNamesEveryEnvironmentVariable(t *testing.T) {
	readme, err := os.ReadFile("../../README.md")
	require.NoError(t, err)
	quoted := regexp.MustCompile(`"(SLACK_MCP_[A-Z_]+)"`)
	for _, root := range []string{"../../pkg", "../../cmd"} {
		require.NoError(t, filepath.WalkDir(root, func(path string, _ fs.DirEntry, err error) error {
			if err != nil || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") || strings.Contains(path, "/pkg/test/") {
				return err
			}
			source, err := os.ReadFile(path)
			for _, match := range quoted.FindAllStringSubmatch(string(source), -1) {
				assert.Regexp(t, match[1]+`\b`, string(readme), path)
			}
			return err
		}))
	}
}
