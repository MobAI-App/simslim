package main

import (
	"strings"
	"testing"
)

func TestDyldCacheWarning(t *testing.T) {
	got := dyldCacheWarning("com.apple.CoreSimulator.SimRuntime.iOS-26-3")
	for _, want := range []string{
		"the iOS 26.3 simulator runtime has no dyld shared cache",
		"\n  xcrun simctl runtime dyld_shared_cache update com.apple.CoreSimulator.SimRuntime.iOS-26-3\n",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("warning lacks %q:\n%s", want, got)
		}
	}
}
