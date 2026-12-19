package provider

import "testing"

func TestCacheScope(t *testing.T) {
	base := cacheScope("T", "U", ModeUserOAuth)
	if base != cacheScope("T", "U", ModeUserOAuth) {
		t.Fatal("unstable cache scope")
	}
	for _, other := range []string{cacheScope("T", "V", ModeUserOAuth), cacheScope("S", "U", ModeUserOAuth), cacheScope("T", "U", ModeBrowser)} {
		if base == other {
			t.Fatal("shared cache")
		}
	}
	if cacheScope("T", "", ModeBrowser) == cacheScope("T", "", ModeBrowser) {
		t.Fatal("unknown actor reused cache")
	}
}
