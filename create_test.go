package simslim

import (
	"strings"
	"testing"
)

// The newest runtime is not always the one to create on: a runtime bundled for
// a new device supports only that device.
func TestNewestRuntimeForPicksTheNewestThatSupportsTheDevice(t *testing.T) {
	list := []byte(`{"runtimes": [
		{"identifier": "iOS-18-6", "version": "18.6", "isAvailable": true,
		 "supportedDeviceTypes": [{"name": "iPhone 16 Pro", "identifier": "com.apple.CoreSimulator.SimDeviceType.iPhone-16-Pro"}]},
		{"identifier": "iOS-27-0", "version": "27.0", "isAvailable": true,
		 "supportedDeviceTypes": [{"name": "iPhone 16 Pro", "identifier": "com.apple.CoreSimulator.SimDeviceType.iPhone-16-Pro"},
		                          {"name": "iPhone 17 Pro", "identifier": "com.apple.CoreSimulator.SimDeviceType.iPhone-17-Pro"}]},
		{"identifier": "iOS-27-1", "version": "27.1", "isAvailable": true,
		 "supportedDeviceTypes": [{"name": "iPhone Duo", "identifier": "com.apple.CoreSimulator.SimDeviceType.iPhone-Duo"}]},
		{"identifier": "iOS-28-0", "version": "28.0", "isAvailable": false,
		 "supportedDeviceTypes": [{"name": "iPhone 16 Pro", "identifier": "com.apple.CoreSimulator.SimDeviceType.iPhone-16-Pro"}]}
	]}`)
	for _, c := range []struct{ deviceType, want string }{
		{"iPhone 16 Pro", "iOS-27-0"},
		{"iphone 17 pro", "iOS-27-0"},
		{"com.apple.CoreSimulator.SimDeviceType.iPhone-Duo", "iOS-27-1"},
	} {
		if got, err := newestRuntimeFor(list, c.deviceType); err != nil || got != c.want {
			t.Errorf("newestRuntimeFor(%q) = %q, %v; want %q", c.deviceType, got, err, c.want)
		}
	}
	if _, err := newestRuntimeFor(list, "iPad 3"); err == nil || !strings.Contains(err.Error(), "no installed runtime supports") {
		t.Errorf("an unsupported device type: err = %v", err)
	}
	if _, err := newestRuntimeFor([]byte(`{"runtimes": []}`), "iPhone 16 Pro"); err == nil || !strings.Contains(err.Error(), "no simulator runtime is installed") {
		t.Errorf("no runtimes: err = %v", err)
	}
}

func TestVersionLessComparesNumerically(t *testing.T) {
	for _, c := range []struct {
		a, b string
		want bool
	}{
		{"18.6", "27.0", true}, {"27.0", "27.0.1", true}, {"9.3", "18.0", true},
		{"27.1", "27.0", false}, {"27.0", "27.0", false},
	} {
		if got := versionLess(c.a, c.b); got != c.want {
			t.Errorf("versionLess(%s, %s) = %v", c.a, c.b, got)
		}
	}
}
