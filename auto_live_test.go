package simslim

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

const cloudGate = autoJobPrefix + "com.apple.cloudd"

// autoFiles reads auto's files on the device, so a test can tell they did not change.
func autoFiles(t *testing.T, s *autoSetup) []byte {
	t.Helper()
	var all []byte
	for _, p := range append(s.jobPaths(), filepath.Join(autoDir(s.d), autoStateFile)) {
		b, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		all = append(all, b...)
	}
	return all
}

// assertOnDemand checks that cloudd is back behind its on-demand job: the original disabled and not loaded.
func assertOnDemand(t *testing.T, f batchFake) {
	t.Helper()
	f.assertStopped(t, []string{"com.apple.cloudd"})
	if _, err := os.Stat(filepath.Join(f.loaded, cloudGate)); err != nil {
		t.Errorf("%s is not loaded", cloudGate)
	}
}

// On an auto simulator, enable swaps the on-demand job for the original for this boot only: the original
// is loaded with its disable override set again, so the next boot comes up with plain auto.
func TestEnableServicesStartsOnDemandServicesForThisBoot(t *testing.T) {
	for _, system := range []string{"", "*com.apple.cloudd"} {
		t.Run("system domain "+system, func(t *testing.T) {
			f, s := autoFake(t)
			t.Setenv("FAKE_SYSTEM", system)
			before := autoFiles(t, s)
			out, err := EnableServices(context.Background(), f.udid, []string{"cloud"}, "", nil)
			if err != nil {
				t.Fatalf("EnableServices: %v", err)
			}
			if !out.Live || !out.Auto || !reflect.DeepEqual(out.Labels, []string{"com.apple.cloudd"}) {
				t.Errorf("EnableServices = %+v, want live auto with cloudd started", out)
			}
			if _, err := os.Stat(filepath.Join(f.loaded, "com.apple.cloudd")); err != nil {
				t.Error("cloudd is not loaded")
			}
			if _, err := os.Stat(filepath.Join(f.loaded, cloudGate)); err == nil {
				t.Errorf("%s is still loaded next to the original", cloudGate)
			}
			if _, err := os.Stat(filepath.Join(f.dis, "com.apple.cloudd")); err != nil {
				t.Error("cloudd lost its disable override: it would start next to its on-demand job at the next boot")
			}
			if _, err := os.Stat(filepath.Join(f.loaded, autoJobPrefix+"com.apple.containermanagerd")); err != nil {
				t.Error("an on-demand job outside the category was unloaded")
			}
			if !bytes.Equal(before, autoFiles(t, s)) {
				t.Error("auto's files changed")
			}
			for _, call := range xcrunCalls(t, f.log) {
				if strings.Contains(call, "shutdown") || strings.Contains(call, "-w "+filepath.Join(autoJobsDir(s.d))) {
					t.Errorf("unexpected call %q", call)
				}
			}

			if err := os.Remove(f.log); err != nil {
				t.Fatal(err)
			}
			if out, err = EnableServices(context.Background(), f.udid, []string{"cloud"}, "", nil); err != nil || !reflect.DeepEqual(out.Labels, []string{"com.apple.cloudd"}) {
				t.Errorf("a second enable = %+v, %v; want cloudd still running", out, err)
			}
			for _, verb := range []string{"load", "unload", "enable", "disable", "bootstrap", "bootout"} {
				if calls := f.spawns(t, verb); len(calls) > 0 {
					t.Errorf("a second enable ran %v", calls)
				}
			}
		})
	}
}

// disable puts a service enable started back on demand, and changes nothing the second time.
func TestDisableServicesPutsServicesBackOnDemand(t *testing.T) {
	for _, system := range []string{"", "*com.apple.cloudd"} {
		t.Run("system domain "+system, func(t *testing.T) {
			f, s := autoFake(t)
			t.Setenv("FAKE_SYSTEM", system)
			before := autoFiles(t, s)
			if _, err := EnableServices(context.Background(), f.udid, []string{"cloud"}, "", nil); err != nil {
				t.Fatal(err)
			}
			out, err := DisableServices(context.Background(), f.udid, []string{"cloud"}, "", nil)
			if err != nil {
				t.Fatalf("DisableServices: %v", err)
			}
			if !out.Live || !out.Auto || !reflect.DeepEqual(out.Labels, []string{"com.apple.cloudd"}) {
				t.Errorf("DisableServices = %+v, want cloudd back on demand", out)
			}
			assertOnDemand(t, f)
			if !bytes.Equal(before, autoFiles(t, s)) {
				t.Error("auto's files changed")
			}

			if err := os.Remove(f.log); err != nil {
				t.Fatal(err)
			}
			if out, err = DisableServices(context.Background(), f.udid, []string{"cloud"}, "", nil); err != nil || len(out.Labels) != 0 {
				t.Errorf("a second disable = %+v, %v; want nothing to do", out, err)
			}
			for _, verb := range []string{"load", "unload", "enable", "disable", "bootstrap", "bootout"} {
				if calls := f.spawns(t, verb); len(calls) > 0 {
					t.Errorf("a second disable ran %v", calls)
				}
			}
			assertOnDemand(t, f)
		})
	}
}

// A service that does not come up is an error, and is left on demand: its override is set again and its
// on-demand job loaded back, so it is never left with nothing in its place.
func TestEnableServicesPutsBackAServiceThatDidNotStart(t *testing.T) {
	f, _ := autoFake(t)
	if err := os.WriteFile(f.noload, []byte("com.apple.cloudd\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, err := EnableServices(context.Background(), f.udid, []string{"cloud"}, "", nil)
	if err == nil || !strings.Contains(err.Error(), "com.apple.cloudd") {
		t.Fatalf("err = %v, want cloudd named as not started", err)
	}
	assertOnDemand(t, f)
}

// The disable override is set again even when the start ran out of time.
func TestEnableServicesDisablesAgainAfterACancel(t *testing.T) {
	f, _ := autoFake(t)
	ctx, cancel := context.WithCancel(context.Background())
	calls := 0
	report := Reporter(func(string) {
		if calls++; calls == 1 {
			cancel()
		}
	})
	if _, err := EnableServices(ctx, f.udid, []string{"cloud"}, "", report); err == nil {
		t.Fatal("a cancelled enable succeeded")
	}
	if _, err := os.Stat(filepath.Join(f.dis, "com.apple.cloudd")); err != nil {
		t.Error("cloudd lost its disable override")
	}
	if calls := f.spawns(t, "disable"); len(calls) != 1 {
		t.Errorf("disable spawns = %v, want the override set again once", calls)
	}
}

// --save records a profile for `on`, which an auto simulator does not use, and a shut-down auto
// simulator has nothing to change live: both are refused before anything changes.
func TestServicesOnAnAutoSimulatorRefuseWhatTheyCannotDo(t *testing.T) {
	f, _ := autoFake(t)
	profile := filepath.Join(t.TempDir(), "p.json")
	if _, err := EnableServices(context.Background(), f.udid, []string{"cloud"}, profile, nil); err == nil || !strings.Contains(err.Error(), "--save") {
		t.Errorf("enable --save: err = %v, want a refusal", err)
	}
	if _, err := os.Stat(profile); err == nil {
		t.Error("the profile was written")
	}
	t.Setenv("FAKE_STATE", "Shutdown")
	if _, err := DisableServices(context.Background(), f.udid, []string{"cloud"}, "", nil); err == nil || !strings.Contains(err.Error(), "not booted") {
		t.Errorf("disable on a shut-down simulator: err = %v, want a refusal", err)
	}
	for _, verb := range []string{"load", "unload", "enable", "disable", "bootstrap", "bootout"} {
		if calls := f.spawns(t, verb); len(calls) > 0 {
			t.Errorf("a refused command ran %v", calls)
		}
	}
}

// `simslim auto` with the same settings puts services enable started back on demand, without a reboot.
func TestEnableAutoPutsLiveEnabledServicesBackOnDemand(t *testing.T) {
	f, _ := autoFake(t)
	if _, err := EnableServices(context.Background(), f.udid, []string{"cloud"}, "", nil); err != nil {
		t.Fatal(err)
	}
	res, err := EnableAuto(context.Background(), "default", f.udid, Profile{}, DefaultAutoIdle, nil)
	if err != nil || !res.Changed {
		t.Fatalf("EnableAuto = %+v, %v; want changed", res, err)
	}
	assertOnDemand(t, f)
	for _, call := range xcrunCalls(t, f.log) {
		if strings.Contains(call, "shutdown") {
			t.Errorf("unexpected call %q", call)
		}
	}
}

// A label without an on-demand job that launchd does not load (it leaves some out on a platform) is reported,
// not an error, and keeps its override.
func TestEnableServicesReportsAServiceLaunchdLeavesOut(t *testing.T) {
	f, _ := autoFake(t)
	root := filepath.Join(filepath.Dir(f.log), "RuntimeRoot/System/Library/LaunchDaemons")
	writeJobPlist(t, filepath.Join(root, "com.apple.lazy.plist"), "com.apple.lazy")
	if err := os.WriteFile(f.noload, []byte("com.apple.lazy\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	out, err := EnableServices(context.Background(), f.udid, []string{"cloud"}, "", nil)
	if err != nil || !reflect.DeepEqual(out.Labels, []string{"com.apple.cloudd"}) || !reflect.DeepEqual(out.NotStarted, []string{"com.apple.lazy"}) {
		t.Fatalf("EnableServices = %+v, %v; want cloudd started and lazy not started", out, err)
	}
	f.assertStopped(t, []string{"com.apple.lazy"})
}

// A service the auto settings keep running (`auto --except`) counts as running, with nothing to change.
func TestEnableServicesCountsWhatAutoKeepsRunning(t *testing.T) {
	f, _ := autoFake(t)
	if err := os.Remove(filepath.Join(f.dis, "com.apple.cloudd")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(f.loaded, "com.apple.cloudd"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	out, err := EnableServices(context.Background(), f.udid, []string{"cloud"}, "", nil)
	if err != nil || !reflect.DeepEqual(out.Labels, []string{"com.apple.cloudd"}) {
		t.Fatalf("EnableServices = %+v, %v; want cloudd counted as running", out, err)
	}
	for _, verb := range []string{"load", "unload", "enable", "disable", "bootstrap", "bootout"} {
		if calls := f.spawns(t, verb); len(calls) > 0 {
			t.Errorf("enable ran %v", calls)
		}
	}
}
