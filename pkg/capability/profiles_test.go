package capability

import "testing"

func TestScopedPresets(t *testing.T) {
	for _, name := range []string{"triage", "research", "communication", "workspace"} {
		tools, err := presetTools(name)
		if err != nil || len(tools) == 0 || validate(tools) != nil {
			t.Fatalf("invalid profile %s", name)
		}
		for _, tool := range tools {
			meta, _ := Lookup(tool)
			if meta.Destructive || (name != "communication" && !meta.ReadOnly) {
				t.Fatalf("%s exposes %s", name, tool)
			}
		}
		tools[0] = ""
		again, _ := presetTools(name)
		if again[0] == "" {
			t.Fatal("shared profile slice")
		}
	}
}
