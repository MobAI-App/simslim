package simslim

import (
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"
)

const reportApp = "/Users/me/Library/Developer/CoreSimulator/Devices/U/data/Containers/Bundle/Application/1A2B/Probe.app/Probe"
const reportSystem = "/Library/Developer/CoreSimulator/Volumes/iOS 27.3.simruntime/RuntimeRoot/usr/libexec/sharingd"

func TestParseAutoLogLine(t *testing.T) {
	cases := []struct {
		line   string
		kind   string
		client string
	}{
		{"100 [7] dev.simslim.auto.com.apple.apsd started for " + reportApp + " (com.apple.apsd)", "started", reportApp},
		{"100 [7] dev.simslim.auto.com.apple.apsd started for " + reportApp + " (via /x/SpringBoard)", "started", reportApp},
		{"100 [7] dev.simslim.auto.com.apple.chronod started for a widget on the Home Screen (via /x/SpringBoard)", "started", "a widget on the Home Screen"},
		{"100 [7] dev.simslim.auto.com.apple.geod used by " + reportApp, "used", reportApp},
		{"100 [7] dev.simslim.auto.com.apple.rapportd refused " + reportSystem + " (retrying, slowed down)", "refused", reportSystem},
		{"100 [7] dev.simslim.auto.com.apple.apsd parked /x/SpringBoard (com.apple.apsd)", "parked", "/x/SpringBoard"},
		{"100 [7] dev.simslim.auto.com.apple.apsd kept for " + reportApp, "kept", reportApp},
		{"100 [7] dev.simslim.auto.com.apple.apsd idle for 30 s, exiting", "idle", ""},
	}
	for _, c := range cases {
		e, ok := parseAutoLogLine(c.line)
		if !ok || e.kind != c.kind || e.client != c.client || e.pid != 7 || e.at.Unix() != 100 {
			t.Errorf("%q: got %+v, %v", c.line, e, ok)
		}
	}
	for _, bad := range []string{
		"",
		"garbage",
		"100 [7] com.apple.x started for y",
		"100 [7] dev.simslim.auto.x something else",
		"100 [7] dev.simslim.auto.com.apple.apsd idle for ",
		"100 [7] dev.simslim.auto.com.apple.apsd idle for   ",
		"100 [7] dev.simslim.auto.com.apple.apsd idle for abc",
	} {
		if _, ok := parseAutoLogLine(bad); ok {
			t.Errorf("%q parsed", bad)
		}
	}
}

func TestBuildAutoReport(t *testing.T) {
	var lines []string
	add := func(at int, pid int, label, msg string) {
		lines = append(lines, strings.Join([]string{strconv.Itoa(at), "[" + strconv.Itoa(pid) + "]", autoJobPrefix + label, msg}, " "))
	}
	add(50, 1, "com.apple.apsd", "started for "+reportApp+" (com.apple.apsd)") // before since
	add(100, 2, "com.apple.apsd", "started for "+reportApp+" (com.apple.apsd)")
	add(101, 2, "com.apple.apsd", "used by "+reportApp)
	add(160, 2, "com.apple.apsd", "idle for 30 s, exiting")
	add(110, 3, "com.apple.geod", "used by "+reportApp)
	add(120, 4, "com.apple.rapportd", "refused "+reportSystem+" (com.apple.CompanionLink)")
	add(130, 5, "com.apple.mobileassetd", "idle for 30 s, exiting")
	path := filepath.Join(t.TempDir(), "auto.log")
	if err := os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	st := autoState{IdleSeconds: 30, Disabled: []string{"com.apple.geod", "com.apple.mobileassetd"}}
	rep := buildAutoReport(parseAutoLog(f), st, time.Unix(60, 0), map[string]bool{autoJobPrefix + "com.apple.geod": true})

	if rep.From != time.Unix(100, 0).Format(time.RFC3339) || !rep.Booted || rep.IdleSeconds != 30 {
		t.Fatalf("report header: %+v", rep)
	}
	byLabel := map[string]AutoService{}
	for _, s := range rep.Services {
		byLabel[s.Label] = s
	}
	apsd := byLabel["com.apple.apsd"]
	if !apsd.Slimmed || apsd.Runs != 1 || apsd.IdleExits != 1 || apsd.Running || apsd.LastUsed != time.Unix(130, 0).Format(time.RFC3339) {
		t.Errorf("apsd: %+v", apsd)
	}
	want := []AutoClient{{Name: "Probe.app", Path: reportApp, App: true}}
	if !reflect.DeepEqual(apsd.StartedFor, want) || !reflect.DeepEqual(apsd.UsedBy, want) {
		t.Errorf("apsd clients: %+v %+v", apsd.StartedFor, apsd.UsedBy)
	}
	if !reflect.DeepEqual(apsd.Categories, labelCategories()["com.apple.apsd"]) {
		t.Errorf("apsd categories: %v", apsd.Categories)
	}
	geod := byLabel["com.apple.geod"]
	if geod.Slimmed || !geod.Running || len(geod.Categories) != 0 || !reflect.DeepEqual(geod.UsedBy, want) {
		t.Errorf("geod: %+v", geod)
	}
	rapportd := byLabel["com.apple.rapportd"]
	if rapportd.Runs != 0 || rapportd.LastUsed != "" || len(rapportd.Refused) != 1 || rapportd.Refused[0].Name != "sharingd" || rapportd.Refused[0].App {
		t.Errorf("rapportd: %+v", rapportd)
	}
	if !reflect.DeepEqual(rep.Except, exceptFor([]string{"com.apple.apsd"}, labelCategories())) || len(rep.Except) == 0 {
		t.Errorf("except: %v", rep.Except)
	}
}

func TestAutoClientNames(t *testing.T) {
	base := "/d/data/Containers/Bundle/Application/1A2B/"
	cases := map[string]AutoClient{
		base + "Probe.app/Probe":                       {Name: "Probe.app", Path: base + "Probe.app/Probe", App: true},
		base + "Probe.app/PlugIns/Widget.appex/Widget": {Name: "Probe.app/PlugIns/Widget.appex", Path: base + "Probe.app/PlugIns/Widget.appex/Widget", App: true},
		"/x/RuntimeRoot/usr/libexec/sharingd":          {Name: "sharingd", Path: "/x/RuntimeRoot/usr/libexec/sharingd"},
		"a widget on the Home Screen":                  {Name: "a widget on the Home Screen"},
		"":                                             {Name: "an exited process"},
	}
	for path, want := range cases {
		if got := autoClient(path); got != want {
			t.Errorf("%s: got %+v, want %+v", path, got, want)
		}
	}
}

func TestExceptForPicksSharedThenLightestCategory(t *testing.T) {
	cats := map[string][]string{"a": {"store"}, "b": {"icloud", "store"}, "c": {"widgets", "search"}}
	got := exceptFor([]string{"b", "c", "a"}, cats)
	// b shares store with a; c takes search, lighter than widgets. Output follows Categories.
	if want := []string{"search", "store"}; !reflect.DeepEqual(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
	if got := exceptFor(nil, cats); got == nil || len(got) != 0 {
		t.Errorf("no labels: %#v", got)
	}
}

func TestRunningLabels(t *testing.T) {
	out := "PID\tStatus\tLabel\n12\t0\tdev.simslim.auto.com.apple.geod\n-\t0\tdev.simslim.auto.com.apple.apsd\n"
	if got := runningLabels(out); !reflect.DeepEqual(got, map[string]bool{"dev.simslim.auto.com.apple.geod": true}) {
		t.Errorf("got %v", got)
	}
}

func TestBuildAutoReportExceptIncludesUsedSlimmedServices(t *testing.T) {
	entries := []autoLogEntry{
		// com.apple.swcd runs open under auto (logs "used by", never "started for") while remaining slimmed.
		{at: time.Unix(100, 0), pid: 2, label: "com.apple.swcd", kind: "used", client: reportApp},
		// com.apple.apsd started before since, then used within the window.
		{at: time.Unix(50, 0), pid: 3, label: "com.apple.apsd", kind: "started", client: reportApp},
		{at: time.Unix(105, 0), pid: 3, label: "com.apple.apsd", kind: "used", client: reportApp},
		// com.apple.geod is open/not-slimmed (listed in st.Disabled), so it must not be added to Except.
		{at: time.Unix(110, 0), pid: 4, label: "com.apple.geod", kind: "used", client: reportApp},
	}
	st := autoState{IdleSeconds: 30, Disabled: []string{"com.apple.geod"}}
	rep := buildAutoReport(entries, st, time.Unix(60, 0), nil)
	want := exceptFor([]string{"com.apple.swcd", "com.apple.apsd"}, labelCategories())
	if !reflect.DeepEqual(rep.Except, want) {
		t.Errorf("Except = %v, want %v", rep.Except, want)
	}
}
