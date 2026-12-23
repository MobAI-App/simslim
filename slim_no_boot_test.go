package simslim

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestEnableSlimNoBootStoresTheProfileAndLeavesTheDeviceOff(t *testing.T) {
	const udid = "00000000-0000-0000-0000-0000000000F1"
	useTempStoreRoot(t)
	logPath := fakeSimctl(t, udid, "iOS-26-5", "Shutdown")
	kept := twoSlimmableLabels(t)[0]
	// A service the profile keeps, an unmanaged one, and the profile's own.
	if err := writeDisabledStore(udid, []string{kept, "com.example.other"}, nil); err != nil {
		t.Fatal(err)
	}
	p := Profile{Keep: map[string]bool{kept: true}}

	changed, err := EnableSlimNoBoot(context.Background(), "default", udid, p, nil)
	if err != nil || !changed {
		t.Fatalf("EnableSlimNoBoot = %v, %v; want true, nil", changed, err)
	}
	disabled, err := readDisabledStore(udid)
	if err != nil {
		t.Fatal(err)
	}
	if disabled[kept] {
		t.Errorf("kept label %q is still disabled", kept)
	}
	if !disabled["com.example.other"] {
		t.Error("an unmanaged label lost its override")
	}
	for l := range p.Desired() {
		if !disabled[l] {
			t.Errorf("label %q not disabled", l)
		}
	}
	if changed, err := EnableSlimNoBoot(context.Background(), "default", udid, p, nil); err != nil || changed {
		t.Errorf("second EnableSlimNoBoot = %v, %v; want false, nil", changed, err)
	}
	for _, call := range xcrunCalls(t, logPath) {
		if call != "simctl list devices -j" {
			t.Errorf("unexpected xcrun call %q: --no-boot may only look the device up", call)
		}
	}
}

func TestEnableSlimNoBootRefusesWhatItCannotSlim(t *testing.T) {
	const udid = "00000000-0000-0000-0000-0000000000F2"
	for _, tc := range []struct{ name, runtime, state, want string }{
		{"booted device", "iOS-26-5", "Booted", "must be shut down"},
		{"runtime without persistent overrides", "iOS-18-3", "Shutdown", "cannot persist"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			useTempStoreRoot(t)
			fakeSimctl(t, udid, tc.runtime, tc.state)
			changed, err := EnableSlimNoBoot(context.Background(), "default", udid, Profile{}, nil)
			if changed || err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("EnableSlimNoBoot = %v, %v; want an error containing %q", changed, err, tc.want)
			}
			if _, err := os.Stat(disabledStorePath(udid)); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("the store was written (stat: %v)", err)
			}
		})
	}
}

func TestEnableSlimNoBootReportsAStoreItCannotWrite(t *testing.T) {
	const udid = "00000000-0000-0000-0000-0000000000F3"
	blocked := filepath.Join(useTempStoreRoot(t), "blocked")
	if err := os.WriteFile(blocked, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	disabledStoreRoot = blocked
	fakeSimctl(t, udid, "iOS-26-5", "Shutdown")
	if _, err := EnableSlimNoBoot(context.Background(), "default", udid, Profile{}, nil); err == nil {
		t.Error("EnableSlimNoBoot succeeded without a store")
	}
}
