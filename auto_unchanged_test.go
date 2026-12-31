package simslim

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// stockFake is a booted stock simulator whose runtime has cloudd, which auto slims, and an on-demand com.apple.containermanagerd.
func stockFake(t *testing.T) (batchFake, *autoSetup) {
	t.Helper()
	needPlutil(t)
	useTestCategories(t)
	useTempStoreRoot(t)
	f := newBatchFake(t, "iOS-26-5", []string{"com.apple.cloudd", "com.apple.containermanagerd"}, "")
	t.Setenv("FAKE_DATA", t.TempDir())
	t.Setenv("HOME", t.TempDir())
	saved := compileAutoLib
	compileAutoLib = func(_ context.Context, _ []string, out, _ string) error {
		return os.WriteFile(out, []byte("lib"), 0o755)
	}
	t.Cleanup(func() { compileAutoLib = saved })
	root := filepath.Join(filepath.Dir(f.log), "RuntimeRoot/System/Library/LaunchDaemons")
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, l := range []string{"com.apple.cloudd", "com.apple.containermanagerd"} {
		j := job(l, map[string]any{"MachServices": map[string]any{l: true}, "EnablePressuredExit": true})
		if err := os.WriteFile(filepath.Join(root, l+".plist"), encodePlist(j), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	s, err := newAutoSetup(context.Background(), "default", f.udid, Profile{}, DefaultAutoIdle, nil)
	if err != nil {
		t.Fatal(err)
	}
	s.build(nil)
	if len(s.plan.slimmed) != 1 || len(s.plan.onDemand) != 1 {
		t.Fatalf("plan = %d slimmed, %d on demand; want one of each", len(s.plan.slimmed), len(s.plan.onDemand))
	}
	return f, s
}

// autoFake is stockFake after auto and a boot.
func autoFake(t *testing.T) (batchFake, *autoSetup) {
	t.Helper()
	f, s := stockFake(t)
	if err := s.write(); err != nil {
		t.Fatal(err)
	}
	disabled := append(sortedLabels(Profile{}.Desired()), "com.apple.containermanagerd")
	f.slimmed(t, disabled...)
	if err := writeDisabledStore(f.udid, disabled, nil); err != nil {
		t.Fatal(err)
	}
	files := []string{filepath.Join(autoDir(s.d), "ready")}
	for _, l := range s.state.Jobs {
		files = append(files, filepath.Join(f.loaded, l))
	}
	for _, name := range files {
		if err := os.WriteFile(name, nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return f, s
}

func TestEnableAutoLeavesTheSameSetupRunning(t *testing.T) {
	f, _ := autoFake(t)
	res, err := EnableAuto(context.Background(), "default", f.udid, Profile{}, DefaultAutoIdle, nil)
	if err != nil || res.Changed || res.Slimmed != 1 || res.OnDemand != 1 {
		t.Fatalf("EnableAuto = %+v, %v; want unchanged with one slimmed and one on demand", res, err)
	}
	for _, call := range xcrunCalls(t, f.log) {
		if strings.Contains(call, "shutdown") || strings.Contains(call, " launchctl unload") || strings.Contains(call, " launchctl load") {
			t.Errorf("unexpected call %q", call)
		}
	}
}

func TestAutoInstalledNoticesEveryDifference(t *testing.T) {
	for _, tc := range []struct {
		name   string
		idle   time.Duration
		p      Profile
		state  string
		change func(f batchFake, s *autoSetup) error
		want   bool
	}{
		{name: "the same, booted", want: true},
		{name: "the same, shut down", state: "Shutdown", want: true},
		{name: "still booting", state: "Booting"},
		{name: "another idle time", idle: time.Minute},
		{name: "another profile", p: Profile{ExceptCategories: map[string]bool{"cloud": true}}},
		{name: "an older library", change: func(_ batchFake, s *autoSetup) error {
			return os.WriteFile(filepath.Join(autoDir(s.d), autoLibFile), []byte("old"), 0o755)
		}},
		{name: "a changed job", change: func(_ batchFake, s *autoSetup) error {
			return os.WriteFile(s.jobPaths()[0], []byte("old"), 0o644)
		}},
		{name: "a job left from an older version", change: func(_ batchFake, s *autoSetup) error {
			return os.WriteFile(filepath.Join(autoJobsDir(s.d), autoJobPrefix+"com.example.gone.plist"), nil, 0o644)
		}},
		{name: "a job launchd leaves out on this platform", want: true, change: func(f batchFake, s *autoSetup) error {
			return os.Remove(filepath.Join(f.loaded, s.state.Jobs[0]))
		}},
		{name: "no job loaded", change: func(f batchFake, s *autoSetup) error {
			return errors.Join(os.Remove(filepath.Join(f.loaded, s.state.Jobs[0])), os.Remove(filepath.Join(f.loaded, s.state.Jobs[1])))
		}},
		{name: "a replaced job enabled again", change: func(f batchFake, _ *autoSetup) error {
			return os.Remove(filepath.Join(f.dis, "com.apple.containermanagerd"))
		}},
		{name: "a slimmed job enabled again while off", state: "Shutdown", change: func(f batchFake, _ *autoSetup) error {
			return writeDisabledStore(f.udid, nil, []string{"com.apple.cloudd"})
		}},
		{name: "a library that never loaded", change: func(_ batchFake, s *autoSetup) error {
			return os.Remove(filepath.Join(autoDir(s.d), "ready"))
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, s := autoFake(t)
			if tc.change != nil {
				if err := tc.change(f, s); err != nil {
					t.Fatal(err)
				}
			}
			if tc.state != "" {
				t.Setenv("FAKE_STATE", tc.state)
			}
			idle := DefaultAutoIdle
			if tc.idle != 0 {
				idle = tc.idle
			}
			again, err := newAutoSetup(context.Background(), "default", f.udid, tc.p, idle, nil)
			if err != nil {
				t.Fatal(err)
			}
			if got := again.installed(context.Background()); got != tc.want {
				t.Errorf("installed = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestEnableAutoNoRebootSwapsTheJobsLive(t *testing.T) {
	f, s := stockFake(t)
	t.Setenv("FAKE_SYSTEM", "*com.apple.containermanagerd")
	res, err := EnableAutoNoReboot(context.Background(), "default", f.udid, Profile{}, DefaultAutoIdle, nil)
	if err != nil || !res.Changed || res.Slimmed != 1 || res.OnDemand != 1 {
		t.Fatalf("EnableAutoNoReboot = %+v, %v; want changed with one slimmed and one on demand", res, err)
	}
	f.assertStopped(t, []string{"com.apple.cloudd", "com.apple.containermanagerd"})
	f.assertEnabled(t, s.state.Jobs, s.state.Jobs...)
	for _, call := range xcrunCalls(t, f.log) {
		if strings.Contains(call, "shutdown") {
			t.Errorf("unexpected call %q", call)
		}
	}
	if res, err = EnableAutoNoReboot(context.Background(), "default", f.udid, Profile{}, DefaultAutoIdle, nil); err != nil || res.Changed {
		t.Errorf("a second run = %+v, %v; want unchanged", res, err)
	}
	if _, err = EnableAutoNoReboot(context.Background(), "default", f.udid, Profile{}, time.Minute, nil); err == nil || !strings.Contains(err.Error(), "without --no-reboot") {
		t.Errorf("another idle time: err = %v, want a refusal", err)
	}
}

func TestEnableAutoNoRebootGoesBackToPlainSlim(t *testing.T) {
	f, s := stockFake(t)
	t.Setenv("FAKE_SYSTEM", "*com.apple.containermanagerd")
	if err := os.WriteFile(f.noload, []byte(s.state.Jobs[0]+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, err := EnableAutoNoReboot(context.Background(), "default", f.udid, Profile{}, DefaultAutoIdle, nil)
	if err == nil || !strings.Contains(err.Error(), "plainly slim instead") {
		t.Fatalf("err = %v, want the plain slim fallback", err)
	}
	f.assertStopped(t, []string{"com.apple.cloudd"})
	f.assertEnabled(t, []string{"com.apple.containermanagerd"}, "com.apple.containermanagerd")
	if AutoEnabled(s.d) {
		t.Error("auto's files are still on the device")
	}
	for _, l := range s.state.Jobs {
		if _, err := os.Stat(filepath.Join(f.loaded, l)); err == nil {
			t.Errorf("%s is still loaded", l)
		}
	}
}

func TestAnErasedAutoDeviceGetsItsJobsBack(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name  string
		erase func(f batchFake, s *autoSetup) error
		want  bool // com.apple.containermanagerd is enabled again
	}{
		{"simslim erase", func(f batchFake, _ *autoSetup) error { return EraseDevice(ctx, f.udid) }, true},
		{"another erase, then a boot", func(f batchFake, s *autoSetup) error {
			return errors.Join(os.RemoveAll(autoDir(s.d)), BootAndWait(ctx, "default", f.udid))
		}, true},
		{"a boot of a device that still has auto", func(f batchFake, _ *autoSetup) error {
			return BootAndWait(ctx, "default", f.udid)
		}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, s := autoFake(t)
			t.Setenv("FAKE_STATE", "Shutdown")
			if err := tc.erase(f, s); err != nil {
				t.Fatal(err)
			}
			disabled, err := readDisabledStore(f.udid)
			if err != nil || disabled["com.apple.containermanagerd"] == tc.want {
				t.Errorf("com.apple.containermanagerd disabled = %v, %v; want enabled again: %v", disabled["com.apple.containermanagerd"], err, tc.want)
			}
			if !disabled["com.apple.cloudd"] {
				t.Error("cloudd is enabled; an erase leaves a slim device slim")
			}
		})
	}
}

func TestJobsDisabledByHandStayDisabled(t *testing.T) {
	f, s := stockFake(t)
	t.Setenv("FAKE_STATE", "Shutdown")
	if err := writeDisabledStore(f.udid, []string{"com.example.byhand"}, nil); err != nil {
		t.Fatal(err)
	}
	if err := BootAndWait(context.Background(), s.d.Set, f.udid); err != nil {
		t.Fatal(err)
	}
	if disabled, err := readDisabledStore(f.udid); err != nil || !disabled["com.example.byhand"] {
		t.Errorf("disabled = %v, %v; want com.example.byhand left alone", disabled, err)
	}
}
