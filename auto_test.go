package simslim

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func job(label string, extra map[string]any) map[string]any {
	j := map[string]any{"Label": label, "Program": "/usr/libexec/" + label, "MachServices": map[string]any{label + ".xpc": true}}
	for k, v := range extra {
		j[k] = v
	}
	return j
}

func TestPlanAutoPicksSlimmedAndOnDemandJobs(t *testing.T) {
	jobs := map[string]map[string]any{
		"slimmed":          job("slimmed", map[string]any{"RunAtLoad": true}),
		"slimmed.noports":  {"Label": "slimmed.noports", "Program": "/x"},
		"ondemand":         job("ondemand", map[string]any{"LaunchEvents": map[string]any{}, "EnablePressuredExit": true}),
		"keepalive.false":  job("keepalive.false", map[string]any{"KeepAlive": false, "EnablePressuredExit": true}),
		"never.stopped":    job("never.stopped", map[string]any{"EnableTransactions": true}),
		"runatload":        job("runatload", map[string]any{"RunAtLoad": true}),
		"instances":        job("instances", map[string]any{"MultipleInstances": true, "EnablePressuredExit": true}),
		"keepalive":        job("keepalive", map[string]any{"KeepAlive": map[string]any{"SuccessfulExit": false}}),
		"flag.disabled":    job("flag.disabled", map[string]any{"EnablePressuredExit": true, "Disabled": map[string]any{"#Then": true}}),
		"plist.enabled":    job("plist.enabled", map[string]any{"EnablePressuredExit": true, "Disabled": false}),
		"stock.disabled":   job("stock.disabled", map[string]any{"EnablePressuredExit": true}),
		"com.apple.sleepd": job("com.apple.sleepd", map[string]any{"EnablePressuredExit": true}),
	}
	desired := map[string]bool{"slimmed": true, "slimmed.noports": true}
	plan := planAuto(jobs, desired, func(l string) bool { return l == "stock.disabled" })
	var slimmed, onDemand []string
	for _, j := range plan.slimmed {
		slimmed = append(slimmed, j.label)
	}
	for _, j := range plan.onDemand {
		onDemand = append(onDemand, j.label)
	}
	if want := []string{"slimmed"}; !reflect.DeepEqual(slimmed, want) {
		t.Errorf("slimmed = %v, want %v", slimmed, want)
	}
	if want := []string{"keepalive.false", "ondemand", "plist.enabled"}; !reflect.DeepEqual(onDemand, want) || !reflect.DeepEqual(plan.open, want) {
		t.Errorf("onDemand = %v, open = %v, want %v", onDemand, plan.open, want)
	}
}

func TestSlimmedOpenServicesStartForAnyone(t *testing.T) {
	for _, label := range []string{"com.apple.swcd", "com.apple.liveactivitiesd"} {
		jobs := map[string]map[string]any{label: job(label, map[string]any{"LaunchEvents": map[string]any{"installed": true}})}
		plan := planAuto(jobs, map[string]bool{label: true}, func(string) bool { return false })
		if len(plan.slimmed) != 1 || !plan.slimmed[0].open || len(plan.open) != 0 {
			t.Fatalf("plan = %+v, want %s slimmed, open and not disabled by auto itself", plan, label)
		}
		if got := (autoEnv{}).job(plan.slimmed[0]); got["LaunchEvents"] == nil {
			t.Errorf("%s's job lost its launch events", label)
		}
	}
}

func TestAutoJobReplacesTheRuntimeJob(t *testing.T) {
	env := autoEnv{lib: "/d/libauto.dylib", dir: "/d", idle: 30, categories: map[string][]string{"x": {"icloud", "store"}}}
	base := job("x", map[string]any{
		"RunAtLoad": true, "LaunchEvents": map[string]any{"e": true}, "StartInterval": json.Number("60"),
		"EnvironmentVariables": map[string]any{"KEEP": "1"},
	})
	base["MachServices"] = map[string]any{"b.xpc": true, "a.xpc": map[string]any{"ResetAtClose": true}}

	slimmed := env.job(autoJob{label: "x", job: base})
	if slimmed["Label"] != "dev.simslim.auto.x" {
		t.Errorf("Label = %v", slimmed["Label"])
	}
	for _, k := range []string{"RunAtLoad", "LaunchEvents", "StartInterval"} {
		if _, ok := slimmed[k]; ok {
			t.Errorf("slimmed job keeps %s, which would start it without a request", k)
		}
	}
	got := slimmed["EnvironmentVariables"].(map[string]any)
	want := map[string]any{
		"KEEP": "1", "DYLD_INSERT_LIBRARIES": "/d/libauto.dylib", "SIMSLIM_AUTO_DIR": "/d", "SIMSLIM_AUTO_LABEL": "dev.simslim.auto.x",
		"SIMSLIM_AUTO_SERVICES": "a.xpc,b.xpc", "SIMSLIM_AUTO_CATS": "icloud,store", "SIMSLIM_AUTO_IDLE": "30",
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("environment = %v, want %v", got, want)
	}
	if base["Label"] != "x" || base["RunAtLoad"] != true {
		t.Error("the runtime's job was modified")
	}
	// The gate drops an Adaptive daemon's boost, so it would start throttled; Background stays as it is.
	for in, want := range map[string]string{"": "Interactive", "Adaptive": "Interactive", "Interactive": "Interactive", "Background": "Background"} {
		b := job("x", map[string]any{})
		if in != "" {
			b["POSIXSpawnType"] = in
		}
		if got := env.job(autoJob{label: "x", job: b})["POSIXSpawnType"]; got != want {
			t.Errorf("POSIXSpawnType %q became %v, want %s", in, got, want)
		}
	}
	// contactsd and remindd name their type with ProcessType instead.
	adaptive := env.job(autoJob{label: "x", job: job("x", map[string]any{"ProcessType": "Adaptive"})})
	if _, ok := adaptive["ProcessType"]; ok || adaptive["POSIXSpawnType"] != "Interactive" {
		t.Errorf("ProcessType Adaptive became %v / %v, want only POSIXSpawnType Interactive", adaptive["ProcessType"], adaptive["POSIXSpawnType"])
	}
	for _, kind := range []string{"App", "Background"} {
		got := env.job(autoJob{label: "x", job: job("x", map[string]any{"ProcessType": kind})})
		if _, ok := got["POSIXSpawnType"]; ok || got["ProcessType"] != kind {
			t.Errorf("ProcessType %s became %v / %v, want it kept", kind, got["ProcessType"], got["POSIXSpawnType"])
		}
	}

	if _, ok := got["SIMSLIM_AUTO_PROXIES"]; ok {
		t.Error("a daemon without proxies must not get SIMSLIM_AUTO_PROXIES")
	}
	aps := env.job(autoJob{label: "com.apple.apsd", job: base})["EnvironmentVariables"].(map[string]any)
	if aps["SIMSLIM_AUTO_PROXIES"] != "/SpringBoard.app/SpringBoard" {
		t.Errorf("apsd proxies = %v, want SpringBoard, which registers an app for push", aps["SIMSLIM_AUTO_PROXIES"])
	}
	if aps["SIMSLIM_AUTO_CALLERS"] != "/SessionCore.framework/Support/liveactivitiesd" {
		t.Errorf("apsd callers = %v, want liveactivitiesd, which asks for a Live Activity's push token", aps["SIMSLIM_AUTO_CALLERS"])
	}
	if _, ok := aps["SIMSLIM_AUTO_PROXY_WIDGETS"]; ok {
		t.Error("apsd's proxy asks for push, not widgets")
	}
	chrono := env.job(autoJob{label: "com.apple.chronod", job: base})["EnvironmentVariables"].(map[string]any)
	if chrono["SIMSLIM_AUTO_PROXY_WIDGETS"] != "1" || !strings.Contains(chrono["SIMSLIM_AUTO_PROXIES"].(string), "WidgetRenderer_Default") {
		t.Errorf("chronod env = %v, want the widget renderer as a proxy asking for widgets", chrono)
	}

	open := env.job(autoJob{label: "x", job: base, open: true})
	if _, ok := open["LaunchEvents"]; !ok {
		t.Error("an open job must keep its launch events: it still starts the way it does on stock")
	}
	if _, ok := open["RunAtLoad"]; ok {
		t.Error("an open job must not run at load")
	}
	if open["EnvironmentVariables"].(map[string]any)["SIMSLIM_AUTO_OPEN"] != "1" {
		t.Error("an open job must set SIMSLIM_AUTO_OPEN")
	}
}

func needPlutil(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("plutil"); err != nil {
		t.Skip("plutil not available")
	}
}

func TestReadJobsAndEncodePlistRoundTrip(t *testing.T) {
	needPlutil(t)
	root := t.TempDir()
	want := map[string]any{
		"Label": "com.example.d", "ProgramArguments": []any{"/usr/libexec/d", "-v"},
		"MachServices": map[string]any{"com.example.d.xpc": true}, "Nice": json.Number("-5"),
		"KeepAlive": false, "Note": "a < b & c",
	}
	dir := filepath.Join(root, "System/Library/LaunchDaemons")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "com.example.d.plist")
	if err := os.WriteFile(path, encodePlist(want), 0o644); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("plutil", "-lint", path).CombinedOutput(); err != nil {
		t.Fatalf("encodePlist wrote an invalid plist: %s", out)
	}
	// Runtime plists are usually binary.
	if err := exec.Command("plutil", "-convert", "binary1", path).Run(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "bad.plist"), []byte("not a plist"), 0o644); err != nil {
		t.Fatal(err)
	}
	// iOS 26 ships systemstatusd twice, one plist per OS variant: neither is safe to copy.
	twin := map[string]any{"Label": "com.example.twin", "MachServices": map[string]any{"com.example.twin": true}}
	for _, name := range []string{"twin.plist", "twin-nonui.plist"} {
		if err := os.WriteFile(filepath.Join(dir, name), encodePlist(twin), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	jobs, _ := readJobs(context.Background(), root)
	if len(jobs) != 1 || !reflect.DeepEqual(jobs["com.example.d"], want) {
		t.Errorf("readJobs = %v, want only %v", jobs, want)
	}
}

func TestRefusedAutoJobsReadsOnlyThisBoot(t *testing.T) {
	useTempStoreRoot(t)
	udid := "AUTO-LOG"
	if err := os.MkdirAll(disabledStoreDir(udid), 0o755); err != nil {
		t.Fatal(err)
	}
	logPath := filepath.Join(disabledStoreDir(udid), "launchd.log")
	old := "x (user/501) <Error>: Failed to bootstrap path: path = /d/Library/LaunchDaemons/dev.simslim.auto.com.apple.old.plist, error = 158\n"
	if err := os.WriteFile(logPath, []byte(old), 0o644); err != nil {
		t.Fatal(err)
	}
	start := launchdLogSize(udid)
	f, err := os.OpenFile(logPath, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	f.WriteString("y (pid/1 [backboardd]) <Error>: Failed to bootstrap path: path = /RuntimeRoot/System/Library/LaunchDaemons/com.apple.x.plist, error = 1\n")
	f.WriteString("z (user/501) <Error>: Failed to bootstrap path: path = /d/Library/LaunchDaemons/dev.simslim.auto.com.apple.systemstatusd.plist, error = 158: Service cannot be loaded on current os variant\n")
	f.Close()
	if got := refusedAutoJobs(udid, start); !reflect.DeepEqual(got, []string{"com.apple.systemstatusd"}) {
		t.Errorf("refusedAutoJobs = %v, want only systemstatusd", got)
	}
	if got := refusedAutoJobs("NO-LOG", 0); got != nil {
		t.Errorf("no log: %v", got)
	}
}

func TestClearAutoRestoresOnlyItsOwnJobs(t *testing.T) {
	useTempStoreRoot(t)
	d := Device{UDID: "AUTO-1", DataPath: t.TempDir()}
	if err := writeDisabledStore(d.UDID, []string{"ours", "slimmed", "theirs"}, []string{"stock.enabled"}); err != nil {
		t.Fatal(err)
	}
	jobs := autoJobsDir(d)
	for _, name := range []string{autoJobPrefix + "ours.plist", "com.example.mine.plist"} {
		if err := os.MkdirAll(jobs, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(jobs, name), nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	st := autoState{IdleSeconds: 30, Jobs: []string{autoJobPrefix + "ours"}, Disabled: []string{"ours"}}
	if err := os.MkdirAll(autoDir(d), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := writeAutoState(d, st); err != nil {
		t.Fatal(err)
	}
	if !AutoEnabled(d) {
		t.Fatal("AutoEnabled is false after writing the state")
	}
	if err := clearAuto(d, st); err != nil {
		t.Fatal(err)
	}
	if AutoEnabled(d) {
		t.Error("AutoEnabled is still true")
	}
	entries, err := readStoreEntries(d.UDID)
	if err != nil {
		t.Fatal(err)
	}
	if want := map[string]bool{"ours": false, "slimmed": true, "theirs": true, "stock.enabled": false}; !reflect.DeepEqual(entries, want) {
		t.Errorf("store = %v, want %v", entries, want)
	}
	left, _ := os.ReadDir(jobs)
	if len(left) != 1 || left[0].Name() != "com.example.mine.plist" {
		t.Errorf("jobs left = %v, want only the job auto did not write", left)
	}
}

func TestBuildAutoLibCompilesOncePerSource(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	orig := compileAutoLib
	t.Cleanup(func() { compileAutoLib = orig })
	calls := 0
	compileAutoLib = func(_ context.Context, srcs []string, out, _ string) error {
		calls++
		var names []string
		for _, src := range srcs {
			b, err := os.ReadFile(src)
			if err != nil || !bytes.Contains(autoLibSource, b) {
				t.Errorf("compiled %q, not an embedded source", src)
			}
			names = append(names, filepath.Base(src))
		}
		if strings.Join(names, ",") != "gate.c,idle.c,proxy.c,push.c" {
			t.Errorf("compiled %v, want every C file of autolib", names)
		}
		return os.WriteFile(out, []byte("lib"), 0o644)
	}
	first, err := buildAutoLib(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	second, err := buildAutoLib(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if calls != 1 || first != second {
		t.Errorf("compiled %d times (%s, %s), want once", calls, first, second)
	}
}

func TestAutoLibCompilesForTheSimulator(t *testing.T) {
	if err := exec.Command("xcrun", "-sdk", "iphonesimulator", "--show-sdk-path").Run(); err != nil {
		t.Skip("no iOS simulator SDK")
	}
	dir := t.TempDir()
	srcs, err := writeAutoLib(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := compileAutoLib(context.Background(), srcs, filepath.Join(dir, "libauto.dylib"), "arm64"); err != nil {
		t.Fatal(err)
	}
}

func TestPlanAutoLeavesBackgroundTransfersAlone(t *testing.T) {
	jobs := map[string]map[string]any{"com.apple.nsurlsessiond": job("com.apple.nsurlsessiond", map[string]any{"EnablePressuredExit": true})}
	if plan := planAuto(jobs, nil, func(string) bool { return false }); len(plan.onDemand)+len(plan.slimmed) != 0 {
		t.Errorf("nsurlsessiond was replaced, so its idle exit would cut a suspended app's background download: %+v", plan)
	}
}

func TestAutoKeptAreNeverManaged(t *testing.T) {
	managed := managedSet()
	for l := range autoKept {
		if managed[l] {
			t.Errorf("%s is managed, so slimming would disable it; it cannot also be a job auto must keep", l)
		}
	}
	for _, l := range forbiddenLabels {
		if !autoKept[l] && l != "com.apple.nanotimekitcompaniond" {
			t.Errorf("forbidden label %s must stay as it is under auto too", l)
		}
	}
}

func TestAutoLibSourceUsesTheEnvironmentAutoWrites(t *testing.T) {
	env := autoEnv{}.job(autoJob{label: "x", job: job("x", nil), open: true})["EnvironmentVariables"].(map[string]any)
	aps := (autoEnv{}).job(autoJob{label: "com.apple.chronod", job: job("com.apple.chronod", nil)})["EnvironmentVariables"].(map[string]any)
	for k, v := range aps {
		env[k] = v
	}
	for k := range env {
		if strings.HasPrefix(k, "SIMSLIM_AUTO_") && !strings.Contains(string(autoLibSource), `"`+k+`"`) {
			t.Errorf("auto writes %s, but libauto never reads it", k)
		}
	}
}

func TestAutoDesiredKeepsManagedOpenJobsDisabled(t *testing.T) {
	// gamed is managed but always kept enabled by slimming; an open job replaces it under auto.
	got := autoDesired(Profile{}, []string{"com.apple.gamed", "com.example.unmanaged"})
	if !got["com.apple.gamed"] {
		t.Error("ensure would re-enable gamed and undo its open job")
	}
	if got["com.example.unmanaged"] {
		t.Error("an unmanaged label is auto's to restore, not ensure's")
	}
	for l := range (Profile{}).Desired() {
		if !got[l] {
			t.Errorf("profile label %s missing", l)
		}
	}
}

// autoCloneFixture writes a complete auto setup for open.one and open.two to a temp clone.
func TestWithoutAutoOpenKeepsTheProfilesEnabledJobs(t *testing.T) {
	d, _ := autoCloneFixture(t, "SRC")
	// Read back from a booted auto device, open.one looks slimmed: auto disabled it for its replacement.
	got := withoutAutoOpen(map[string]bool{"open.one": true, "slim.x": true}, d)
	if want := map[string]bool{"slim.x": true}; !reflect.DeepEqual(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
	plain := Device{UDID: "P", DataPath: t.TempDir()}
	if got := withoutAutoOpen(map[string]bool{"open.one": true}, plain); !got["open.one"] {
		t.Errorf("a device without auto lost a slimmed label: %v", got)
	}
}

func autoCloneFixture(t *testing.T, udid string) (Device, autoState) {
	t.Helper()
	clone := Device{UDID: udid, DataPath: t.TempDir()}
	for _, dir := range []string{filepath.Join(autoDir(clone), "started"), autoJobsDir(clone)} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	files := []string{
		filepath.Join(autoDir(clone), "started", "123"), filepath.Join(autoDir(clone), "ready"),
		filepath.Join(autoDir(clone), "auto.log"), filepath.Join(autoDir(clone), autoLibFile),
		filepath.Join(autoDir(clone), autoStateFile+".tmp"),
		filepath.Join(autoJobsDir(clone), autoJobPrefix+"open.one.plist"),
		filepath.Join(autoJobsDir(clone), autoJobPrefix+"open.two.plist"),
	}
	for _, f := range files {
		if err := os.WriteFile(f, nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	st := autoState{IdleSeconds: 30, Jobs: []string{autoJobPrefix + "open.one", autoJobPrefix + "open.two"}, Disabled: []string{"open.one", "open.two"}}
	if err := writeAutoState(clone, st); err != nil {
		t.Fatal(err)
	}
	return clone, st
}

func TestCarryAutoToCloneRewritesItsDisablesForTheClone(t *testing.T) {
	useTempStoreRoot(t)
	clone, st := autoCloneFixture(t, "CLONE-1")
	got, auto, err := carryAutoToClone(clone)
	if err != nil || !auto || !reflect.DeepEqual(got, st) {
		t.Fatalf("carryAutoToClone = %v, %v, %v; want the source's state", got, auto, err)
	}
	entries, err := readStoreEntries(clone.UDID)
	if err != nil {
		t.Fatal(err)
	}
	if want := map[string]bool{"open.one": true, "open.two": true}; !reflect.DeepEqual(entries, want) {
		t.Errorf("clone store = %v, want %v", entries, want)
	}
	for _, f := range []string{"started", "ready", "auto.log", autoStateFile + ".tmp"} {
		if _, err := os.Stat(filepath.Join(autoDir(clone), f)); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("%s from the source's boots is still in the clone", f)
		}
	}
	if _, err := os.Stat(filepath.Join(autoDir(clone), autoLibFile)); err != nil || !AutoEnabled(clone) {
		t.Errorf("the clone lost auto: library %v, enabled %v", err, AutoEnabled(clone))
	}

	plain := Device{UDID: "CLONE-2", DataPath: t.TempDir()}
	if _, auto, err := carryAutoToClone(plain); err != nil || auto {
		t.Errorf("carryAutoToClone on a plain clone = %v, %v; want nothing to carry", auto, err)
	}
	if _, err := os.Stat(disabledStorePath(plain.UDID)); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("a plain clone's store was written: %v", err)
	}
}

func TestCarryAutoToCloneRemovesIncompleteAuto(t *testing.T) {
	useTempStoreRoot(t)
	breakers := map[string]func(Device){
		"missing job":     func(d Device) { os.Remove(filepath.Join(autoJobsDir(d), autoJobPrefix+"open.two.plist")) },
		"missing library": func(d Device) { os.Remove(filepath.Join(autoDir(d), autoLibFile)) },
		"corrupt state":   func(d Device) { os.WriteFile(filepath.Join(autoDir(d), autoStateFile), []byte("{"), 0o644) },
		"kept job disabled": func(d Device) {
			writeAutoState(d, autoState{Jobs: []string{autoJobPrefix + "com.apple.sleepd"}, Disabled: []string{"com.apple.sleepd"}})
		},
	}
	for name, breakIt := range breakers {
		t.Run(name, func(t *testing.T) {
			clone, _ := autoCloneFixture(t, "CLONE-"+strings.ReplaceAll(name, " ", "-"))
			breakIt(clone)
			if _, auto, err := carryAutoToClone(clone); err != nil || auto {
				t.Fatalf("carryAutoToClone = %v, %v; want a plain clone", auto, err)
			}
			if _, err := os.Stat(autoDir(clone)); !errors.Is(err, fs.ErrNotExist) {
				t.Error("auto's files are still in the clone")
			}
			if jobs, _ := filepath.Glob(filepath.Join(autoJobsDir(clone), autoJobPrefix+"*")); len(jobs) > 0 {
				t.Errorf("auto's jobs are still in the clone: %v", jobs)
			}
			entries, err := readStoreEntries(clone.UDID)
			if err != nil {
				t.Fatal(err)
			}
			for l, disabled := range entries {
				if disabled {
					t.Errorf("the clone's store disables %s with no replacement", l)
				}
			}
		})
	}
}

func TestMakeServiceDirs(t *testing.T) {
	d := Device{DataPath: t.TempDir()}
	for range 2 {
		if err := makeServiceDirs(d); err != nil {
			t.Fatal(err)
		}
	}
	if st, err := os.Stat(filepath.Join(d.DataPath, "Library", "Shortcuts")); err != nil || !st.IsDir() {
		t.Errorf("no Shortcuts folder: %v", err)
	}
}
