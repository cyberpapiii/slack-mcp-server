package capability

import (
	"os"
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
