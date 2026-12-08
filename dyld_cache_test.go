package simslim

import (
	"os"
	"path/filepath"
	"testing"
)

func TestDyldCacheMissing(t *testing.T) {
	sysDir, userDir := t.TempDir(), t.TempDir()
	old := hostDyldCacheDirs
	hostDyldCacheDirs = []string{sysDir, userDir}
	t.Cleanup(func() { hostDyldCacheDirs = old })

	const id = "com.apple.CoreSimulator.SimRuntime.iOS-26-3"
	touch := func(dir, name string) {
		t.Helper()
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, name), nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	img := runtimeImage{root: t.TempDir(), build: "23D8133"}
	missing := func(images ...runtimeImage) bool {
		t.Helper()
		m, err := dyldCacheMissing(images, id, "26A428")
		if m && err != nil {
			t.Fatalf("missing with an error: %v", err)
		}
		return m
	}

	// No folder for this macOS build at all: cannot tell, so no warning.
	if m, err := dyldCacheMissing([]runtimeImage{img}, id, "26A428"); m || err == nil {
		t.Fatalf("no host folder: missing %v err %v, want false with an error", m, err)
	}

	// The macOS build's folder exists, but only another runtime build and
	// another macOS build have a cache, and this one has only build logs.
	touch(filepath.Join(sysDir, "26B131", id+".23D8133"), "dyld_sim_shared_cache_arm64")
	touch(filepath.Join(sysDir, "26A428", id+".23D8000"), "dyld_sim_shared_cache_arm64")
	touch(filepath.Join(sysDir, "26A428", id+".23D8133"), "update_dyld_sim_shared_cache-stdout.txt")
	if !missing(img) {
		t.Fatal("a cache for another build, or build logs, count as this runtime's cache")
	}

	// Built in the per-user folder older Xcode versions use.
	touch(filepath.Join(userDir, "26A428", id+".23D8133"), "dyld_sim_shared_cache_arm64")
	if missing(img) {
		t.Error("the per-user cache is not found")
	}
	if err := os.RemoveAll(filepath.Join(userDir, "26A428")); err != nil {
		t.Fatal(err)
	}

	// A second image of the runtime that has its cache inside it.
	shipped := runtimeImage{root: t.TempDir(), build: "23D9000"}
	touch(filepath.Join(shipped.root, "System/Library/Caches/com.apple.dyld"), "dyld_sim_shared_cache_x86_64")
	if missing(img, shipped) {
		t.Error("the image with its own cache is not found")
	}

	// A runtime root that cannot be read: cannot tell.
	gone := runtimeImage{root: filepath.Join(t.TempDir(), "unmounted"), build: "23D8133"}
	if m, err := dyldCacheMissing([]runtimeImage{gone}, id, "26A428"); m || err == nil {
		t.Errorf("unreadable runtime: missing %v err %v, want false with an error", m, err)
	}

	// A path with glob characters is read as it is.
	bracket := runtimeImage{root: filepath.Join(t.TempDir(), "Runtimes [beta]"), build: "24A1"}
	touch(filepath.Join(bracket.root, "System/Library/Caches/com.apple.dyld"), "dyld_sim_shared_cache_arm64")
	if missing(bracket) {
		t.Error("a runtime path with brackets reads as missing")
	}
}

func TestParseRuntimeImages(t *testing.T) {
	out := []byte(`{"runtimes":[
		{"identifier":"com.apple.CoreSimulator.SimRuntime.iOS-26-3","buildversion":"23D0001","runtimeRoot":"/stale","isAvailable":false},
		{"identifier":"com.apple.CoreSimulator.SimRuntime.iOS-18-6","buildversion":"22G86","runtimeRoot":"/a","isAvailable":true},
		{"identifier":"com.apple.CoreSimulator.SimRuntime.iOS-26-3","buildversion":"23D8133","runtimeRoot":"/b","isAvailable":true}
	]}`)
	got, err := parseRuntimeImages(out, "com.apple.CoreSimulator.SimRuntime.iOS-26-3")
	if err != nil || len(got) != 1 || got[0] != (runtimeImage{root: "/b", build: "23D8133"}) {
		t.Fatalf("got %+v %v, want only the available image", got, err)
	}
	if _, err := parseRuntimeImages(out, "com.apple.CoreSimulator.SimRuntime.iOS-99-0"); err == nil {
		t.Error("an unknown runtime has no error")
	}
}

func TestRuntimeDisplayName(t *testing.T) {
	for id, want := range map[string]string{
		"com.apple.CoreSimulator.SimRuntime.iOS-26-3":   "iOS 26.3",
		"com.apple.CoreSimulator.SimRuntime.xrOS-2-5":   "visionOS 2.5",
		"com.apple.CoreSimulator.SimRuntime.macOS-15-0": "com.apple.CoreSimulator.SimRuntime.macOS-15-0",
	} {
		if got := RuntimeDisplayName(id); got != want {
			t.Errorf("%s: got %q, want %q", id, got, want)
		}
	}
}

func TestDyldCacheUpdateCommand(t *testing.T) {
	got := DyldCacheUpdateCommand("com.apple.CoreSimulator.SimRuntime.iOS-26-3")
	if got != "xcrun simctl runtime dyld_shared_cache update com.apple.CoreSimulator.SimRuntime.iOS-26-3" {
		t.Errorf("got %q", got)
	}
}
