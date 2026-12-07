package simslim

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// A simulator process maps its system libraries from the runtime's dyld
// shared cache. Without one, every process loads each library on its own and
// keeps a private, dirty copy of its data (~90 MB a process), so a slim
// simulator costs ~10 GB instead of ~1 GB (GitHub issue #46). Newer runtimes
// ship the cache inside the runtime; older ones need the copy CoreSimulator
// builds on the Mac, which can be missing after a macOS or Xcode update.
// simslim only reports a missing cache: building it is a host change, and
// the command for it is in DyldCacheUpdateCommand.

// hostDyldCacheDirs are where CoreSimulator builds the caches of runtimes
// that do not ship one, in a folder per macOS build: the system location and
// the per-user one older Xcode versions used. A var so tests can move them.
var hostDyldCacheDirs = func() []string {
	dirs := []string{"/Library/Developer/CoreSimulator/Caches/dyld"}
	if home, err := os.UserHomeDir(); err == nil {
		dirs = append(dirs, filepath.Join(home, "Library/Developer/CoreSimulator/Caches/dyld"))
	}
	return dirs
}()

// dyldCachePrefix starts the name of every simulator dyld cache file,
// whatever its architecture (dyld_sim_shared_cache_arm64, ..._x86_64).
const dyldCachePrefix = "dyld_sim_shared_cache_"

// MissingDyldCache reports whether the runtime has no dyld shared cache on
// this Mac, neither inside the runtime nor built by CoreSimulator. It says so
// only on positive evidence: when anything cannot be read, or this Mac has no
// cache folder for its macOS build to look in, it is false with an error.
func MissingDyldCache(ctx context.Context, runtimeID string) (bool, error) {
	out, err := exec.CommandContext(ctx, "xcrun", "simctl", "list", "runtimes", "-j").Output()
	if err != nil {
		return false, listError(err)
	}
	images, err := parseRuntimeImages(out, runtimeID)
	if err != nil {
		return false, err
	}
	host, err := exec.CommandContext(ctx, "sw_vers", "-buildVersion").Output()
	if err != nil {
		return false, fmt.Errorf("read the macOS build: %w", err)
	}
	return dyldCacheMissing(images, runtimeID, strings.TrimSpace(string(host)))
}

// runtimeImage is one installed image of a runtime: the same identifier can
// be installed in more than one build.
type runtimeImage struct {
	root, build string
}

// dyldCacheMissing tells whether no image of the runtime has a cache, either
// under its RuntimeRoot or built by CoreSimulator for this macOS build.
func dyldCacheMissing(images []runtimeImage, runtimeID, hostBuild string) (bool, error) {
	if hostBuild == "" {
		return false, errors.New("no macOS build")
	}
	hostFolder := false
	for _, base := range hostDyldCacheDirs {
		if info, err := os.Stat(filepath.Join(base, hostBuild)); err == nil && info.IsDir() {
			hostFolder = true
		}
	}
	for _, img := range images {
		if _, err := os.Stat(img.root); err != nil {
			return false, fmt.Errorf("read the runtime: %w", err)
		}
		dirs := []string{filepath.Join(img.root, "System/Library/Caches/com.apple.dyld")}
		for _, base := range hostDyldCacheDirs {
			dirs = append(dirs, filepath.Join(base, hostBuild, runtimeID+"."+img.build))
		}
		for _, dir := range dirs {
			found, err := hasDyldCache(dir)
			if err != nil {
				return false, err
			}
			if found {
				return false, nil
			}
		}
	}
	if !hostFolder {
		// CoreSimulator keeps no caches for this macOS build where simslim
		// looks, so their absence proves nothing.
		return false, fmt.Errorf("no dyld cache folder for macOS build %s", hostBuild)
	}
	return true, nil
}

// hasDyldCache tells whether dir holds a simulator dyld cache file. A folder
// that does not exist holds none; one that cannot be read is an error.
func hasDyldCache(dir string) (bool, error) {
	entries, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("read %s: %w", dir, err)
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), dyldCachePrefix) {
			return true, nil
		}
	}
	return false, nil
}

// DyldCacheUpdateCommand is the command that builds a runtime's missing dyld
// shared cache.
func DyldCacheUpdateCommand(runtimeID string) string {
	return "xcrun simctl runtime dyld_shared_cache update " + runtimeID
}

// RuntimeDisplayName names a runtime id for people, such as "iOS 26.3" for
// com.apple.CoreSimulator.SimRuntime.iOS-26-3, or returns the id as it is.
func RuntimeDisplayName(runtimeID string) string {
	platform, version := parseRuntime(runtimeID)
	if platform == "" {
		return runtimeID
	}
	return platform + " " + version
}

// parseRuntimeImages reads the RuntimeRoot and build of every installed
// image of a runtime from `simctl list runtimes -j`, available ones first.
func parseRuntimeImages(out []byte, runtimeID string) ([]runtimeImage, error) {
	var parsed struct {
		Runtimes []struct {
			Identifier   string `json:"identifier"`
			RuntimeRoot  string `json:"runtimeRoot"`
			BuildVersion string `json:"buildversion"`
			IsAvailable  bool   `json:"isAvailable"`
		} `json:"runtimes"`
	}
	if err := json.Unmarshal(out, &parsed); err != nil {
		return nil, fmt.Errorf("parse simctl list runtimes: %w", err)
	}
	var available, other []runtimeImage
	for _, r := range parsed.Runtimes {
		if r.Identifier != runtimeID || r.RuntimeRoot == "" || r.BuildVersion == "" {
			continue
		}
		img := runtimeImage{root: r.RuntimeRoot, build: r.BuildVersion}
		if r.IsAvailable {
			available = append(available, img)
		} else {
			other = append(other, img)
		}
	}
	if len(available) > 0 {
		return available, nil
	}
	if len(other) > 0 {
		return other, nil
	}
	return nil, fmt.Errorf("runtime %s has no runtimeRoot or build", runtimeID)
}
