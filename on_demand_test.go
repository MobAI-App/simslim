package simslim

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

const (
	storekitd            = "com.apple.storekitd"
	apsd                 = "com.apple.apsd"
	intelligencecontextd = "com.apple.intelligencecontextd"
	intelligenceAgent    = "com.apple.uiintelligencesupport.agent"
	builtInPid           = 30000 // pids from here run from the shared runtime, like built-in apps
)

func TestParseLaunchdLine(t *testing.T) {
	cases := []struct {
		line string
		want launchdEvent
		ok   bool
	}{
		{
			line: "2026-12-14 12:07:20.289662 (user/501) <Warning>: failed lookup: name = com.apple.storekitd, requestor = Ice Cubes[79636], error = 3: No such process",
			want: launchdEvent{kind: launchdLookup, service: storekitd, proc: "Ice Cubes", pid: 79636}, ok: true,
		},
		{
			line: "2026-12-14 12:07:19.719268 (user/501) <Warning>: failed lookup: name = com.apple.uiintelligencesupport.agent, flags = 0x80, requestor = Ice Cubes[79636], error = 3: No such process",
			want: launchdEvent{kind: launchdLookup, service: "com.apple.uiintelligencesupport.agent", proc: "Ice Cubes", pid: 79636}, ok: true,
		},
		{
			line: "2026-12-14 12:07:20.1 (user/501) <Warning>: failed lookup: name = com.apple.metal.simulator.Ice Cubes, requestor = Ice Cubes[79636], error = 3: No such process",
			want: launchdEvent{kind: launchdLookup, service: "com.apple.metal.simulator.Ice Cubes", proc: "Ice Cubes", pid: 79636}, ok: true,
		},
		{
			line: "2026-12-14 17:48:02.919743 (user/501/UIKitApplication:run.mobai.IceCubesApp[2447][rb-legacy] [39633]) <Notice>: xpcproxy_sim spawned with pid 39633",
			want: launchdEvent{kind: launchdSpawn, app: "run.mobai.IceCubesApp", pid: 39633}, ok: true,
		},
		{
			line: "2026-12-14 17:49:17.464361 (user/501/UIKitApplication:run.mobai.IceCubesApp[2447][rb-legacy] [39633]) <Notice>: internal event: EXITED, code = 0",
			want: launchdEvent{kind: launchdExit, app: "run.mobai.IceCubesApp", pid: 39633}, ok: true,
		},
		{line: "2026-12-14 12:07:20.2 (user/501) <Warning>: failed lookup: name = com.apple.storekitd, requestor = Ice Cubes[79636], error = 1: Operation not permitted"},
		{line: "2026-12-14 17:48:03.058739 (user/501/UIKitApplication:run.mobai.IceCubesApp[2447][rb-legacy] [39633]) <Notice>: Successfully spawned Ice Cubes[39633] because launch job demand"},
		{line: "2026-12-14 17:32:23.697185 (user/501/com.apple.managedappdistributiond [30849]) <Notice>: exited due to exit(0), ran for 247ms"},
		{line: ""},
	}
	for _, c := range cases {
		got, ok := parseLaunchdLine(c.line)
		if ok != c.ok || got != c.want {
			t.Errorf("parseLaunchdLine(%q) = %+v, %v; want %+v, %v", c.line, got, ok, c.want, c.ok)
		}
	}
}

func appendFile(t *testing.T, path, text string) {
	t.Helper()
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if _, err := f.WriteString(text); err != nil {
		t.Fatal(err)
	}
}

func readLines(t *testing.T, f *logFollower) []string {
	t.Helper()
	lines, err := f.read()
	if err != nil {
		t.Fatal(err)
	}
	return lines
}

func TestLogFollowerReadsAppendedLines(t *testing.T) {
	path := filepath.Join(t.TempDir(), "launchd.log")
	appendFile(t, path, "before 1\nbefore 2\n")
	f := newLogFollower(path)
	defer f.close()
	if got := readLines(t, f); len(got) != 0 {
		t.Fatalf("first read = %q, want nothing logged before the follower started", got)
	}
	appendFile(t, path, "one\ntw")
	if got := readLines(t, f); !reflect.DeepEqual(got, []string{"one"}) {
		t.Fatalf("read = %q, want [one] with the partial line held back", got)
	}
	appendFile(t, path, "o\nthree\n")
	if got := readLines(t, f); !reflect.DeepEqual(got, []string{"two", "three"}) {
		t.Fatalf("read = %q, want [two three]", got)
	}
}

func TestLogFollowerStartsOverAfterTruncation(t *testing.T) {
	path := filepath.Join(t.TempDir(), "launchd.log")
	appendFile(t, path, "old line that is long\n")
	f := newLogFollower(path)
	defer f.close()
	if err := os.WriteFile(path, []byte("new\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := readLines(t, f); !reflect.DeepEqual(got, []string{"new"}) {
		t.Fatalf("read after truncation = %q, want [new]", got)
	}
}

// TestLogFollowerFollowsRotation covers launchd_sim's rotation: the log is
// renamed to launchd.log.1 and a new launchd.log started. What was still
// unread in the old file is read before the new file.
func TestLogFollowerFollowsRotation(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "launchd.log")
	appendFile(t, path, "before\n")
	f := newLogFollower(path)
	defer f.close()
	appendFile(t, path, "last of old\n")
	if err := os.Rename(path, path+".1"); err != nil {
		t.Fatal(err)
	}
	appendFile(t, path, "first of new\n")
	if got := readLines(t, f); !reflect.DeepEqual(got, []string{"last of old"}) {
		t.Fatalf("read = %q, want the rest of the rotated file first", got)
	}
	if got := readLines(t, f); !reflect.DeepEqual(got, []string{"first of new"}) {
		t.Fatalf("read = %q, want the new file from its start", got)
	}
}

func TestLogFollowerMissingFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "launchd.log")
	f := newLogFollower(path)
	defer f.close()
	if _, err := f.read(); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("read of a missing log = %v, want fs.ErrNotExist", err)
	}
	appendFile(t, path, "created\n")
	if got := readLines(t, f); !reflect.DeepEqual(got, []string{"created"}) {
		t.Fatalf("read = %q, want a log created later read from its start", got)
	}
}

func TestMachServiceLabelsSkipsMismatchedAndMissingPlists(t *testing.T) {
	root := t.TempDir()
	for _, rel := range []string{
		"System/Library/LaunchDaemons/com.example.a.plist",
		"System/Library/LaunchAgents/com.example.b.plist",
		"System/Library/LaunchDaemons/com.example.wrong.plist",
	} {
		path := filepath.Join(root, rel)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	plists := map[string]struct {
		label    string
		services []string
	}{
		"com.example.a.plist":     {"com.example.a", []string{"com.example.a.xpc", "com.example.a.other"}},
		"com.example.b.plist":     {"com.example.b", []string{"com.example.b.xpc"}},
		"com.example.wrong.plist": {"com.example.someone-else", []string{"com.example.wrong.xpc"}},
	}
	read := func(_ context.Context, path string) (string, []string, error) {
		p := plists[filepath.Base(path)]
		return p.label, p.services, nil
	}
	got := machServiceLabels(context.Background(), root, []string{"com.example.a", "com.example.b", "com.example.wrong", "com.example.missing"}, read)
	want := map[string]string{
		"com.example.a.xpc":   "com.example.a",
		"com.example.a.other": "com.example.a",
		"com.example.b.xpc":   "com.example.b",
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("machServiceLabels = %v, want %v", got, want)
	}
}

// onDemandHarness runs one device's log follower against a temp launchd.log
// with fake service lookup, running apps and start.
type onDemandHarness struct {
	t       *testing.T
	w       *watcher
	d       Device
	log     string
	mu      sync.Mutex
	events  []WatchEvent
	batches [][]string
	starts  chan string
	failing map[string]bool
	hold    map[string]chan struct{} // a start of this label blocks until closed
	ready   chan struct{}
}

func newOnDemandHarness(t *testing.T, p Profile) *onDemandHarness {
	t.Helper()
	for _, l := range []string{storekitd, apsd, intelligencecontextd} {
		if !SlimmableSet()[l] {
			t.Fatalf("%s is no longer slimmable; pick another label for this test", l)
		}
	}
	old := disabledStoreRoot
	disabledStoreRoot = t.TempDir()
	t.Cleanup(func() { disabledStoreRoot = old })
	h := &onDemandHarness{
		t:       t,
		d:       Device{UDID: "AAAA", Set: "default", State: "Booted", RuntimeID: "com.apple.CoreSimulator.SimRuntime.iOS-26-1"},
		starts:  make(chan string, 64),
		failing: map[string]bool{},
		hold:    map[string]chan struct{}{},
		ready:   make(chan struct{}),
	}
	data := filepath.Join(t.TempDir(), "data")
	if err := os.MkdirAll(data, 0o755); err != nil {
		t.Fatal(err)
	}
	h.d.DataPath = data
	real, err := filepath.EvalSymlinks(data) // ps reports the resolved path
	if err != nil {
		t.Fatal(err)
	}
	h.log = launchdLogPath(h.d.UDID)
	if err := os.MkdirAll(filepath.Dir(h.log), 0o755); err != nil {
		t.Fatal(err)
	}
	appendFile(t, h.log, "logged before watch started\n")
	h.w = newTestWatcher(nil, nil)
	h.w.p = p
	h.w.onDemand = true
	h.w.pollInterval = 2 * time.Millisecond
	h.w.events = func(e WatchEvent) {
		h.mu.Lock()
		h.events = append(h.events, e)
		h.mu.Unlock()
	}
	h.w.machServices = func(context.Context, string) (map[string]string, error) {
		return map[string]string{
			storekitd: storekitd, apsd: apsd, "com.apple.apsd.other": apsd,
			intelligenceAgent: intelligencecontextd,
		}, nil
	}
	var once sync.Once
	h.w.apps = func(context.Context, Device) (map[int]string, error) {
		once.Do(func() { close(h.ready) }) // the follower has opened the log
		return map[int]string{7777: "com.example.running", builtInPid + 1: "com.apple.Preferences"}, nil
	}
	h.w.appPath = func(pid int) (string, error) {
		if pid >= builtInPid {
			return "/Library/Developer/CoreSimulator/Volumes/iOS/RuntimeRoot/Applications/Builtin.app/Builtin", nil
		}
		return filepath.Join(real, "Containers/Bundle/Application/1A2B/App.app/App"), nil
	}
	h.w.start = func(_ context.Context, _ Device, labels []string) ([]string, error) {
		h.mu.Lock()
		h.batches = append(h.batches, labels)
		h.mu.Unlock()
		var err error
		for _, l := range labels {
			h.starts <- l
			if hold := h.hold[l]; hold != nil {
				<-hold
			}
			if h.failing[l] {
				err = errors.New("launchctl failed")
			}
		}
		return nil, err
	}
	return h
}

func (h *onDemandHarness) run() {
	ctx, cancel := context.WithCancel(context.Background())
	h.t.Cleanup(func() {
		cancel()
		h.w.wg.Wait()
	})
	h.w.follow(ctx, h.d)
	select {
	case <-h.ready:
	case <-time.After(5 * time.Second):
		h.t.Fatal("follower never read the running apps")
	}
}

func (h *onDemandHarness) logLines(lines ...string) {
	appendFile(h.t, h.log, strings.Join(lines, "\n")+"\n")
}

// nextStart waits for the follower's next daemon start.
func (h *onDemandHarness) nextStart() string {
	h.t.Helper()
	select {
	case label := <-h.starts:
		return label
	case <-time.After(5 * time.Second):
		h.t.Fatal("no daemon was started")
		return ""
	}
}

// startAfter logs line again until it starts a daemon: a lookup that lands
// while an earlier start of the same daemon is still in flight is dropped.
func (h *onDemandHarness) startAfter(line string) string {
	h.t.Helper()
	deadline := time.After(5 * time.Second)
	for {
		h.logLines(line)
		select {
		case label := <-h.starts:
			return label
		case <-time.After(20 * time.Millisecond):
		case <-deadline:
			h.t.Fatal("no daemon was started")
		}
	}
}

// startsUntilSentinel returns the starts before the follower reaches a lookup
// of apsd from an app, which the test logs last, so everything logged before
// it has been handled.
func (h *onDemandHarness) startsUntilSentinel() []string {
	h.t.Helper()
	h.logLines(spawn("com.example.sentinel", 9999), lookup("com.apple.apsd.other", "Sentinel", 9999))
	var got []string
	for {
		label := h.nextStart()
		if label == apsd {
			return got
		}
		got = append(got, label)
	}
}

// eventsFor waits for n events about label and returns them.
func (h *onDemandHarness) eventsFor(label string, n int) []WatchEvent {
	h.t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		var got []WatchEvent
		h.mu.Lock()
		for _, e := range h.events {
			if e.Label == label {
				got = append(got, e)
			}
		}
		h.mu.Unlock()
		if len(got) >= n || time.Now().After(deadline) {
			return got
		}
		time.Sleep(2 * time.Millisecond)
	}
}

func spawn(app string, pid int) string {
	return "2026-12-14 17:48:02.9 (user/501/UIKitApplication:" + app + "[2447][rb-legacy] [" + strconv.Itoa(pid) + "]) <Notice>: xpcproxy_sim spawned with pid " + strconv.Itoa(pid)
}

func exitLine(app string, pid int) string {
	return "2026-12-14 17:49:17.4 (user/501/UIKitApplication:" + app + "[2447][rb-legacy] [" + strconv.Itoa(pid) + "]) <Notice>: internal event: EXITED, code = 0"
}

func lookup(service, proc string, pid int) string {
	return "2026-12-14 17:48:03.1 (user/501) <Warning>: failed lookup: name = " + service + ", requestor = " + proc + "[" + strconv.Itoa(pid) + "], error = 3: No such process"
}

func TestFollowLogStartsADaemonAnAppNeedsOnce(t *testing.T) {
	h := newOnDemandHarness(t, Profile{})
	h.run()
	h.logLines(
		lookup(storekitd, "storekitagent", 100), // a daemon, not an app
		spawn("com.example.app", 4242),
		lookup(storekitd, "Example", 4242),
	)
	if got := h.nextStart(); got != storekitd {
		t.Fatalf("started %s, want %s", got, storekitd)
	}
	h.logLines(lookup(storekitd, "Example", 4242)) // already started this boot
	if extra := h.startsUntilSentinel(); len(extra) != 0 {
		t.Fatalf("extra starts %v, want none", extra)
	}

	events := h.eventsFor(storekitd, 1)
	want := WatchEvent{Event: WatchEnabled, UDID: "AAAA", Set: "default", Label: storekitd, Service: storekitd, App: "com.example.app"}
	if len(events) != 1 || events[0] != want {
		t.Fatalf("events = %+v, want [%+v]", events, want)
	}
	if p := h.w.profile(); !p.Keep[storekitd] {
		t.Fatalf("learned daemon is not kept: %v", p.Keep)
	}
}

// TestFollowLogFollowsAppsAlreadyRunning covers an app launched before the
// follower started: launchd's list of running apps stands in for its spawn line.
func TestFollowLogFollowsAppsAlreadyRunning(t *testing.T) {
	h := newOnDemandHarness(t, Profile{})
	h.run()
	h.logLines(lookup(storekitd, "Running", 7777))
	if got := h.nextStart(); got != storekitd {
		t.Fatalf("started %s, want %s", got, storekitd)
	}
	if e := h.eventsFor(storekitd, 1); len(e) != 1 || e[0].App != "com.example.running" {
		t.Fatalf("events = %+v, want one for com.example.running", e)
	}
}

func TestFollowLogIgnoresBuiltInAndExitedAppsKeptDaemonsAndEveryAppsLookups(t *testing.T) {
	h := newOnDemandHarness(t, Profile{Keep: map[string]bool{storekitd: true}})
	h.run()
	h.logLines(
		spawn("com.example.app", 4242),
		lookup(storekitd, "Example", 4242),         // kept by the profile, so never slimmed
		lookup(intelligenceAgent, "Example", 4242), // every SwiftUI app asks for it
		spawn("com.apple.mobilecal", builtInPid),
		lookup("com.apple.apsd.other", "MobileCal", builtInPid),     // a built-in app, not one installed
		lookup("com.apple.apsd.other", "Preferences", builtInPid+1), // one already running
		spawn("com.example.gone", 5151),
		exitLine("com.example.gone", 5151),
		lookup("com.apple.apsd.other", "gone", 5151), // that pid is no app any more
	)
	if extra := h.startsUntilSentinel(); len(extra) != 0 {
		t.Fatalf("started %v, want nothing before the sentinel", extra)
	}
}

// TestFollowLogStartsOnePollsRequestsTogether verifies the lookups read in one
// poll start in one call, and a later one does not wait for a slow start.
func TestFollowLogStartsOnePollsRequestsTogether(t *testing.T) {
	h := newOnDemandHarness(t, Profile{})
	release := make(chan struct{})
	h.hold[storekitd] = release
	h.run()
	h.logLines(
		spawn("com.example.app", 4242),
		lookup(storekitd, "Example", 4242),
		lookup("com.apple.apsd.other", "Example", 4242),
	)
	if got := h.nextStart(); got != storekitd {
		t.Fatalf("started %s first, want %s", got, storekitd)
	}
	close(release)
	if got := h.nextStart(); got != apsd {
		t.Fatalf("started %s second, want %s", got, apsd)
	}
	h.mu.Lock()
	batches := h.batches
	h.mu.Unlock()
	if want := [][]string{{storekitd, apsd}}; !reflect.DeepEqual(batches, want) {
		t.Fatalf("start calls = %v, want %v", batches, want)
	}

	slow := make(chan struct{})
	defer close(slow)
	h2 := newOnDemandHarness(t, Profile{})
	h2.hold[storekitd] = slow
	h2.run()
	h2.logLines(spawn("com.example.app", 4242), lookup(storekitd, "Example", 4242))
	if got := h2.nextStart(); got != storekitd {
		t.Fatalf("started %s, want %s", got, storekitd)
	}
	if extra := h2.startsUntilSentinel(); len(extra) != 0 { // apsd starts while storekitd hangs
		t.Fatalf("extra starts %v", extra)
	}
}

func TestFollowLogRetriesAFailedStartAtMostThreeTimes(t *testing.T) {
	h := newOnDemandHarness(t, Profile{})
	h.failing[storekitd] = true
	h.run()
	h.logLines(spawn("com.example.app", 4242))
	for i := range onDemandAttempts {
		if got := h.startAfter(lookup(storekitd, "Example", 4242)); got != storekitd {
			t.Fatalf("attempt %d started %s", i+1, got)
		}
		h.eventsFor(storekitd, i+1) // the failure is in before the next lookup
	}
	for range 5 {
		h.logLines(lookup(storekitd, "Example", 4242))
		time.Sleep(5 * time.Millisecond)
	}
	if extra := h.startsUntilSentinel(); len(extra) != 0 {
		t.Fatalf("start tried again after %d attempts: %v", onDemandAttempts, extra)
	}
	events := h.eventsFor(storekitd, onDemandAttempts)
	if len(events) != onDemandAttempts {
		t.Fatalf("%d events, want %d", len(events), onDemandAttempts)
	}
	for _, e := range events {
		if e.Event != WatchEnableFailed || e.App != "com.example.app" || e.Error == "" {
			t.Fatalf("event = %+v, want enable_failed with app and error", e)
		}
	}
}

// TestStartForAppsWaitsForTheBootsPass covers the after-boot pass that captured
// the profile before the daemon was learned: starting the daemon before that
// pass ends would let it stop the daemon again.
func TestStartForAppsWaitsForTheBootsPass(t *testing.T) {
	w := newTestWatcher(nil, nil)
	pass := &slimPass{cancel: func() {}, done: make(chan struct{})}
	w.passes["AAAA"] = pass
	started := make(chan struct{})
	w.start = func(context.Context, Device, []string) ([]string, error) {
		close(started)
		return nil, nil
	}
	go w.startForApps(context.Background(), Device{UDID: "AAAA"}, []onDemandRequest{{label: storekitd, service: storekitd, app: "com.example.app"}})
	select {
	case <-started:
		t.Fatal("daemon started while the boot's pass was still running")
	case <-time.After(50 * time.Millisecond):
	}
	if !w.profile().Keep[storekitd] {
		t.Fatal("daemon not learned before waiting for the pass")
	}
	close(pass.done)
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("daemon never started after the pass ended")
	}
}

func TestParseRunningApps(t *testing.T) {
	out := "PID\tStatus\tLabel\n" +
		"12570\t0\tUIKitApplication:dev.simslim.healprobe[066e][rb-legacy]\n" +
		"-\t0\tUIKitApplication:com.example.stopped[1a2b][rb-legacy]\n" +
		"55457\t0\tcom.apple.storekitd\n"
	if got, want := parseRunningApps(out), map[int]string{12570: "dev.simslim.healprobe"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("parseRunningApps = %v, want %v", got, want)
	}
}

func followerCount(w *watcher) int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return len(w.followers)
}

// TestWatchOnDemandFollowsBootedDevices verifies the scan follows a booted
// device's log only in on-demand mode, and stops when it shuts down or is
// deleted.
func TestWatchOnDemandFollowsBootedDevices(t *testing.T) {
	old := disabledStoreRoot
	disabledStoreRoot = t.TempDir()
	t.Cleanup(func() { disabledStoreRoot = old })
	rewrite := fakeDeviceList(t, bootedClone)
	slim := func(context.Context, string, string, Profile, Reporter) (bool, error) { return true, nil }
	services := func(context.Context, string) (map[string]string, error) { return map[string]string{}, nil }
	apps := func(context.Context, Device) (map[int]string, error) { return map[int]string{}, nil }

	plain := newTestWatcher(slim, nil)
	plain.machServices = services
	plain.apps = apps
	plain.scan(context.Background())
	plain.wg.Wait()
	if n := followerCount(plain); n != 0 {
		t.Fatalf("plain watch follows %d logs, want 0", n)
	}

	for _, gone := range []string{shutdownClone, `{"devices":{}}`} {
		rewrite(bootedClone)
		w := newTestWatcher(slim, nil)
		w.onDemand = true
		w.machServices = services
		w.apps = apps
		w.pollInterval = time.Millisecond
		w.scan(context.Background())
		w.scan(context.Background())
		if n := followerCount(w); n != 1 {
			t.Fatalf("on-demand watch follows %d logs of one booted device, want 1", n)
		}
		rewrite(gone)
		w.scan(context.Background())
		if n := followerCount(w); n != 0 {
			t.Fatalf("still following %d logs after the device went away", n)
		}
		w.wg.Wait() // returns only once the follower has stopped
	}
}

// TestWatchSlimsWithLearnedDaemonsKept verifies a daemon an app needed is kept
// by every later slim of the watch, before and after boot.
func TestWatchSlimsWithLearnedDaemonsKept(t *testing.T) {
	fakeDeviceList(t, bootedAndStoppedPair)
	var mu sync.Mutex
	var slimmed, preslimmed Profile
	w := newTestWatcher(func(_ context.Context, _, _ string, p Profile, _ Reporter) (bool, error) {
		mu.Lock()
		slimmed = p
		mu.Unlock()
		return true, nil
	}, nil)
	w.p = Profile{Keep: map[string]bool{"com.example.kept": true}}
	w.preslim = func(_ Device, p Profile) (int, error) {
		preslimmed = p
		return 0, nil
	}
	w.learned[storekitd] = true
	w.scan(context.Background())
	w.wg.Wait()

	want := map[string]bool{"com.example.kept": true, storekitd: true}
	mu.Lock()
	defer mu.Unlock()
	if !reflect.DeepEqual(slimmed.Keep, want) {
		t.Fatalf("after-boot slim kept %v, want %v", slimmed.Keep, want)
	}
	if !reflect.DeepEqual(preslimmed.Keep, want) {
		t.Fatalf("before-boot slim kept %v, want %v", preslimmed.Keep, want)
	}
	if len(w.p.Keep) != 1 {
		t.Fatalf("the base profile changed: %v", w.p.Keep)
	}
}

func TestInstalledAppCheckWithoutDataPathCountsEveryApp(t *testing.T) {
	never := func(int) (string, error) { return "", errors.New("no such process") }
	if !installedAppCheck(Device{}, never)(42) {
		t.Fatal("an app on a device without a data path was not counted")
	}
	if installedAppCheck(Device{DataPath: t.TempDir()}, never)(42) {
		t.Fatal("a pid whose executable is unknown was counted")
	}
}
