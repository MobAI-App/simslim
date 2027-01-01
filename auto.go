package simslim

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"
)

// `simslim auto` keeps every service of a slim iOS simulator available: each slimmed daemon's job is
// replaced by one that loads libauto and starts the daemon only when an installed app asks, and every
// other on-demand job by one that only adds the idle exit.

//go:embed autolib
var autoLibFiles embed.FS

// autoLibSource is every file of the library in name order: the cache key of a build, and what tests read.
var autoLibSource = func() []byte {
	var all []byte
	entries, _ := autoLibFiles.ReadDir("autolib")
	for _, e := range entries {
		b, _ := autoLibFiles.ReadFile("autolib/" + e.Name())
		all = append(append(all, e.Name()+"\n"...), b...)
	}
	return all
}()

// writeAutoLib writes the library's files to dir and returns its C sources.
func writeAutoLib(dir string) ([]string, error) {
	entries, err := autoLibFiles.ReadDir("autolib")
	if err != nil {
		return nil, err
	}
	var srcs []string
	for _, e := range entries {
		b, err := autoLibFiles.ReadFile("autolib/" + e.Name())
		if err != nil {
			return nil, err
		}
		path := filepath.Join(dir, e.Name())
		if err := os.WriteFile(path, b, 0o644); err != nil {
			return nil, err
		}
		if strings.HasSuffix(path, ".c") {
			srcs = append(srcs, path)
		}
	}
	return srcs, nil
}

// DefaultAutoIdle is how long a daemon stays up after an app last used it.
const DefaultAutoIdle = 30 * time.Second

const (
	autoJobPrefix = "dev.simslim.auto."
	autoStateFile = "auto.json"
	autoLibFile   = "libauto.dylib"
)

// autoKept are on-demand jobs auto leaves as they are: most wedge a simulator when they are missing, and
// nsurlsessiond keeps a background transfer going for a suspended app, which sends it no requests.
var autoKept = map[string]bool{
	"com.apple.nsurlsessiond": true,
	"com.apple.nanoregistryd": true, "com.apple.nanoregistrylaunchd": true, "com.apple.nanoprefsyncd.2": true,
	"com.apple.nanobackupd": true, "com.apple.sleepd": true, "com.apple.appprotectiond": true,
	"com.apple.ManagedSettingsAgent": true, "com.apple.managedconfiguration.profiled": true,
	"com.apple.mobiletimerd": true, "com.apple.routined": true, "com.apple.biomed": true,
	"com.apple.biomesyncd": true, "com.apple.dmd": true, "com.apple.donotdisturbd": true,
}

// autoOpen are slimmed daemons that start for anyone and keep their launch events, stopping when idle: swcd
// registers an app's universal links when the app is installed, which no app asks for, and SpringBoard
// asks liveactivitiesd for Live Activities once at boot and, if refused, never shows one.
var autoOpen = map[string]bool{"com.apple.swcd": true, "com.apple.liveactivitiesd": true}

// autoProxies names the system processes that ask a slimmed daemon on an app's behalf: SpringBoard registers
// apps for push with apsd, and SpringBoard and the widget renderer ask chronod for widgets. The daemon starts
// while an installed app that uses it runs or, for chronod, while one of its widgets is on the Home Screen.
var autoProxies = map[string][]string{
	"com.apple.apsd":    {"/SpringBoard.app/SpringBoard"},
	"com.apple.chronod": {"/SpringBoard.app/SpringBoard", "/WidgetRenderer_Default.app/WidgetRenderer_Default"},
}

// autoCallers names the system processes a slimmed daemon starts for, as for an app, and runs as long as:
// liveactivitiesd asks apsd for a Live Activity's push token. Refused, it loses the request; made to wait, it
// blocks, and every app launch with it.
var autoCallers = map[string][]string{"com.apple.apsd": {"/SessionCore.framework/Support/liveactivitiesd"}}

// autoWidgetProxied are the daemons whose proxies ask for widgets rather than push.
var autoWidgetProxied = map[string]bool{"com.apple.chronod": true}

// autoLaunchTriggers start a job without a request, so a slimmed daemon's replacement drops them.
var autoLaunchTriggers = []string{"LaunchEvents", "RunAtLoad", "KeepAlive", "StartInterval", "StartCalendarInterval", "WatchPaths", "QueueDirectories", "Sockets"}

// autoState is written to the device before it boots, so `auto off` and `off` can always undo auto.
type autoState struct {
	IdleSeconds int      `json:"idleSeconds"`
	Jobs        []string `json:"jobs"`     // the replacement jobs' labels
	Disabled    []string `json:"disabled"` // jobs outside the managed set that auto disabled
}

func autoDir(d Device) string     { return filepath.Join(d.DataPath, "Library", "simslim") }
func autoJobsDir(d Device) string { return filepath.Join(d.DataPath, "Library", "LaunchDaemons") }

// AutoEnabled reports whether `simslim auto` is set up on the device.
func AutoEnabled(d Device) bool {
	_, err := readAutoState(d)
	return err == nil
}

func readAutoState(d Device) (autoState, error) {
	var st autoState
	if d.DataPath == "" {
		return st, fs.ErrNotExist
	}
	b, err := os.ReadFile(filepath.Join(autoDir(d), autoStateFile))
	if err != nil {
		return st, err
	}
	return st, json.Unmarshal(b, &st)
}

// EnableAuto slims an iOS simulator so that its services start on demand: slimmed daemons when an
// installed app asks, and every daemon stops once no app has used it for idle. It boots the device;
// one that already has exactly this setup is only booted if needed, never restarted.
func EnableAuto(ctx context.Context, set, udid string, p Profile, idle time.Duration, report Reporter) (AutoResult, error) {
	res := AutoResult{Action: "auto", UDID: udid, IdleSeconds: int(idle / time.Second)}
	s, err := newAutoSetup(ctx, set, udid, p, idle, report)
	if err != nil {
		return res, err
	}
	d := s.d
	same := s.installed(ctx)
	res.Slimmed, res.OnDemand = len(s.plan.slimmed), len(s.plan.onDemand)
	if same && d.State == "Booted" {
		n, err := s.backOnDemand(ctx, report)
		res.Changed = n > 0
		return res, err
	}
	if same {
		os.Remove(filepath.Join(autoDir(d), "ready")) // checkAuto waits for this boot's
	} else {
		if err := shutDownForAuto(ctx, d, report); err != nil {
			return res, err
		}
		if err := repairErasedAuto(ctx, d.Set, udid); err != nil {
			return res, err
		}
		entries, err := readStoreEntries(udid)
		if err != nil {
			return res, err
		}
		s.build(entries)
		if err := s.write(); err != nil {
			return res, err
		}
		if err := writeDisabledStore(udid, s.plan.open, s.restore()); err != nil {
			return res, err
		}
		res.Changed = true
		res.Slimmed, res.OnDemand = len(s.plan.slimmed), len(s.plan.onDemand)
		report.report(fmt.Sprintf("%d slimmed daemons will start when an app asks; %d more on-demand daemons will stop when idle.", res.Slimmed, res.OnDemand))
	}
	logStart := launchdLogSize(udid)
	if _, err := ensureDevice(ctx, d.Set, udid, autoDesired(p, s.plan.open), report, true); err != nil {
		return res, err
	}
	if err := checkAuto(ctx, d, s.plan.open, logStart); err != nil {
		res.Changed = true
		report.report("On-demand services did not come up; going back to a plain slim simulator...")
		if _, rerr := EnableSlim(ctx, d.Set, udid, p, report); rerr != nil {
			return res, fmt.Errorf("%v; restoring a plain slim simulator also failed: %w", err, rerr)
		}
		return res, fmt.Errorf("on-demand services do not work on %s (%v); the simulator is plainly slim instead", d.RuntimeName(), err)
	}
	return res, nil
}

// EnableAutoNoReboot is EnableAuto in the running boot session: each daemon auto replaces is stopped and its
// on-demand job loaded in its place. A simulator that is not booted takes the EnableAuto route, with one boot.
func EnableAutoNoReboot(ctx context.Context, set, udid string, p Profile, idle time.Duration, report Reporter) (AutoResult, error) {
	d, err := FindDevice(ctx, udid, set)
	if err != nil {
		return AutoResult{Action: "auto", UDID: udid}, err
	}
	if d.State != "Booted" {
		return EnableAuto(ctx, set, udid, p, idle, report)
	}
	res := AutoResult{Action: "auto", UDID: udid, IdleSeconds: int(idle / time.Second)}
	s, err := newAutoSetup(ctx, set, udid, p, idle, report)
	if err != nil {
		return res, err
	}
	same := s.installed(ctx)
	res.Slimmed, res.OnDemand = len(s.plan.slimmed), len(s.plan.onDemand)
	if same {
		n, err := s.backOnDemand(ctx, report)
		res.Changed = n > 0
		return res, err
	}
	if AutoEnabled(d) {
		return res, errors.New("this simulator already has on-demand services with other settings, which only a reboot can change; run `simslim auto` without --no-reboot")
	}
	disabled, err := readDisabled(ctx, d.Set, udid)
	if err != nil {
		return res, err
	}
	s.build(disabled)
	res.Slimmed, res.OnDemand = len(s.plan.slimmed), len(s.plan.onDemand)
	if err := s.write(); err != nil {
		return res, err
	}
	res.Changed = true
	if err := s.swapLive(ctx, report); err != nil {
		report.report("On-demand services did not come up; going back to a plain slim simulator...")
		if rerr := s.undoLive(ctx); rerr != nil {
			return res, fmt.Errorf("%v; restoring a plain slim simulator also failed: %w", err, rerr)
		}
		return res, fmt.Errorf("on-demand services could not start without a reboot (%v); the simulator is plainly slim instead", err)
	}
	return res, nil
}

// swapLive stops the daemons auto replaces in the running boot session and loads the replacement jobs.
func (s *autoSetup) swapLive(ctx context.Context, report Reporter) error {
	stop := sortedKeys(withAutoOpen(s.p.DesiredForDevice(s.d), s.plan.open))
	for _, l := range s.plan.open {
		if !slices.Contains(stop, l) {
			stop = append(stop, l)
		}
	}
	before, err := loadedInAnyDomain(ctx, s.d)
	if err != nil {
		return err
	}
	s.before = before
	report.report(fmt.Sprintf("Stopping %d background services in this boot session...", len(stop)))
	if err := stopServices(ctx, s.d, stop, report); err != nil {
		return err
	}
	report.report(fmt.Sprintf("Loading %d on-demand jobs...", len(s.plists)))
	// Without -w: that would leave an override for auto's own labels.
	batchJobs(ctx, s.d.Set, s.d.UDID, []string{"load"}, s.jobPaths())
	paths := map[string]string{}
	for _, l := range s.state.Jobs {
		if label := strings.TrimPrefix(l, autoJobPrefix); before[label] && !plistDisabled(s.jobs[label]) {
			paths[l] = filepath.Join(autoJobsDir(s.d), l+".plist")
		}
	}
	if err := bootstrapMissing(ctx, s.d, paths); err != nil {
		return err
	}
	return checkAuto(ctx, s.d, s.plan.open, launchdLogSize(s.d.UDID))
}

// undoLive unloads the replacement jobs, starts the jobs auto alone stopped, and deletes auto's files.
func (s *autoSetup) undoLive(ctx context.Context) error {
	batchJobs(ctx, s.d.Set, s.d.UDID, []string{"unload"}, s.jobPaths())
	left, err := loadedInAnyDomain(ctx, s.d)
	if err != nil {
		return err
	}
	for _, l := range s.state.Jobs {
		if left[l] { // one in the system domain
			spawnCtx, cancel := context.WithTimeout(ctx, SpawnTimeout)
			_ = launchctlCmd(spawnCtx, s.d.Set, s.d.UDID, "bootout", "system/"+l).Run()
			cancel()
		}
	}
	var paths []string
	loaded := map[string]string{}
	for _, l := range s.plan.open {
		paths = append(paths, s.paths[l])
		if s.before[l] {
			loaded[l] = s.paths[l]
		}
	}
	loadJobs(ctx, s.d.Set, s.d.UDID, paths)
	disabled, err := readDisabled(ctx, s.d.Set, s.d.UDID)
	if err != nil {
		return err
	}
	for _, l := range s.plan.open {
		if disabled[l] {
			return fmt.Errorf("%s is still disabled", l)
		}
	}
	if err := bootstrapMissing(ctx, s.d, loaded); err != nil {
		return err
	}
	if err := removeAutoJobs(s.d); err != nil {
		return err
	}
	return os.RemoveAll(autoDir(s.d))
}

// bootstrapMissing loads what a batch load left out: that reaches only the user domain, while a job of the
// system session, such as the container manager installd needs, goes into the system domain.
func bootstrapMissing(ctx context.Context, d Device, plists map[string]string) error {
	loaded, err := loadedInAnyDomain(ctx, d)
	if err != nil {
		return err
	}
	rest := map[string]string{}
	for l, path := range plists {
		if !loaded[l] {
			rest[l] = path
		}
	}
	if len(rest) == 0 {
		return nil
	}
	bootstrapJobs(ctx, d.Set, d.UDID, rest)
	if loaded, err = loadedInAnyDomain(ctx, d); err != nil {
		return err
	}
	for l := range rest {
		if !loaded[l] {
			return fmt.Errorf("launchd did not load %s", l)
		}
	}
	return nil
}

// loadedInAnyDomain adds the system domain's jobs to loadedLabels, which `launchctl list` leaves out.
func loadedInAnyDomain(ctx context.Context, d Device) (map[string]bool, error) {
	loaded, err := loadedLabels(ctx, d.Set, d.UDID)
	if err != nil {
		return nil, err
	}
	out, err := readLaunchd(ctx, d.Set, d.UDID, "print", "system")
	if err != nil {
		return nil, err
	}
	for l := range parseDomainServices(string(out)) {
		loaded[l] = true
	}
	return loaded, nil
}

// parseDomainServices reads the labels in the "services" block of `launchctl print <domain>`.
func parseDomainServices(out string) map[string]bool {
	labels := map[string]bool{}
	in := false
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		switch {
		case line == "services = {":
			in = true
		case line == "}":
			in = false
		case in:
			if f := strings.Fields(line); len(f) >= 3 {
				labels[f[len(f)-1]] = true
			}
		}
	}
	return labels
}

func (s *autoSetup) jobPaths() []string {
	paths := make([]string, 0, len(s.state.Jobs))
	for _, l := range s.state.Jobs {
		paths = append(paths, filepath.Join(autoJobsDir(s.d), l+".plist"))
	}
	return paths
}

// autoSetup is what auto puts on one device for a profile and idle time.
type autoSetup struct {
	d        Device
	p        Profile
	idle     int
	lib      string // the built library on the host
	jobs     map[string]map[string]any
	paths    map[string]string // the runtime's plist of each job; some file names differ from the label
	previous autoState
	before   map[string]bool // what was loaded before a live swap

	plan   autoPlan
	state  autoState
	plists map[string][]byte // the replacement jobs, by file name
}

// newAutoSetup checks that the device can have auto, builds the library and reads the runtime's jobs.
func newAutoSetup(ctx context.Context, set, udid string, p Profile, idle time.Duration, report Reporter) (*autoSetup, error) {
	d, err := FindDevice(ctx, udid, set)
	if err != nil {
		return nil, err
	}
	if d.PlatformName() != "iOS" {
		return nil, fmt.Errorf("simslim auto supports iOS simulators only (this one runs %s)", d.RuntimeName())
	}
	if !d.SupportsPersistentOverrides() {
		return nil, fmt.Errorf("simslim auto needs iOS 18.5 or newer (this simulator runs %s)", d.RuntimeName())
	}
	if d.DataPath == "" {
		return nil, fmt.Errorf("cannot find the data directory of %s", udid)
	}
	report.report(fmt.Sprintf("Slimming %s with services on demand: a slimmed service starts when an installed app needs it, and every service stops after %s unused.", udid, idle))
	report.report("Building the on-demand library...")
	s := &autoSetup{d: d, p: p, idle: int(idle / time.Second)}
	if s.lib, err = buildAutoLib(ctx); err != nil {
		return nil, err
	}
	root, err := runtimeRoot(ctx, d.RuntimeID)
	if err != nil {
		return nil, err
	}
	report.report("Reading the runtime's launchd jobs...")
	s.jobs, s.paths = readJobs(ctx, root)
	s.previous, _ = readAutoState(d)
	return s, nil
}

// build plans the replacement jobs, given what is disabled on the device now.
func (s *autoSetup) build(disabled map[string]bool) {
	ours := setOf(s.previous.Disabled)
	s.plan = planAuto(s.jobs, s.p.DesiredForDevice(s.d), func(label string) bool { return disabled[label] && !ours[label] })
	dir := autoDir(s.d)
	env := autoEnv{lib: filepath.Join(dir, autoLibFile), dir: dir, idle: s.idle, categories: labelCategories()}
	s.state = autoState{IdleSeconds: s.idle, Disabled: s.plan.open}
	s.plists = map[string][]byte{}
	for _, j := range append(append([]autoJob{}, s.plan.slimmed...), s.plan.onDemand...) {
		s.state.Jobs = append(s.state.Jobs, autoJobPrefix+j.label)
		s.plists[autoJobPrefix+j.label+".plist"] = encodePlist(env.job(j))
	}
}

// installed reports whether the device already has exactly this setup: the same library, jobs and disabled
// labels, and on a booted device also in the running boot session. Any doubt means no.
func (s *autoSetup) installed(ctx context.Context) bool {
	var disabled, loaded map[string]bool
	var err error
	switch s.d.State {
	case "Booted":
		if err = BootAndWait(ctx, s.d.Set, s.d.UDID); err == nil {
			disabled, loaded, err = serviceState(ctx, s.d.Set, s.d.UDID)
		}
	case "Shutdown":
		disabled, err = readDisabledStore(s.d.UDID)
	default:
		return false
	}
	if err != nil {
		return false
	}
	s.build(disabled)
	if !s.filesMatch() {
		return false
	}
	for _, l := range s.plan.open {
		if !disabled[l] {
			return false
		}
	}
	if countLost(disabled, autoDesired(s.p, s.plan.open), managedSet()) > 0 {
		return false
	}
	if s.d.State == "Shutdown" {
		return true
	}
	// launchd leaves out jobs meant for other platforms, so not every job is loaded even right after a boot.
	if !slices.ContainsFunc(s.state.Jobs, func(l string) bool { return loaded[l] }) {
		return false
	}
	_, err = os.Stat(filepath.Join(autoDir(s.d), "ready"))
	return err == nil
}

// filesMatch compares auto's files on the device with the ones write would put there.
func (s *autoSetup) filesMatch() bool {
	if !slices.Equal(s.previous.Jobs, s.state.Jobs) || !slices.Equal(s.previous.Disabled, s.state.Disabled) || s.previous.IdleSeconds != s.state.IdleSeconds {
		return false
	}
	have, err := filepath.Glob(filepath.Join(autoJobsDir(s.d), autoJobPrefix+"*.plist"))
	if err != nil || len(have) != len(s.plists) {
		return false
	}
	for name, want := range s.plists {
		if got, err := os.ReadFile(filepath.Join(autoJobsDir(s.d), name)); err != nil || !bytes.Equal(got, want) {
			return false
		}
	}
	want, err := os.ReadFile(s.lib)
	if err != nil {
		return false
	}
	got, err := os.ReadFile(filepath.Join(autoDir(s.d), autoLibFile))
	return err == nil && bytes.Equal(got, want)
}

// write puts the library, the replacement jobs and the state file on the device.
func (s *autoSetup) write() error {
	dir := autoDir(s.d)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	if err := copyFile(s.lib, filepath.Join(dir, autoLibFile)); err != nil {
		return err
	}
	os.RemoveAll(filepath.Join(dir, "started"))
	os.Remove(filepath.Join(dir, "ready"))
	if err := removeAutoJobs(s.d); err != nil {
		return err
	}
	if err := os.MkdirAll(autoJobsDir(s.d), 0o755); err != nil {
		return err
	}
	for name, b := range s.plists {
		if err := os.WriteFile(filepath.Join(autoJobsDir(s.d), name), b, 0o644); err != nil {
			return err
		}
	}
	if err := writeAutoState(s.d, s.state); err != nil {
		return err
	}
	return makeServiceDirs(s.d)
}

// restore lists the jobs an earlier auto disabled that this one leaves alone.
func (s *autoSetup) restore() []string {
	var out []string
	for _, l := range s.previous.Disabled {
		if !slices.Contains(s.plan.open, l) {
			out = append(out, l)
		}
	}
	return out
}

// autoDesired is the profile's disabled labels plus the managed ones auto replaced with an open job:
// ensure re-enables any managed label it is not told to keep disabled.
func autoDesired(p Profile, open []string) map[string]bool {
	return withAutoOpen(p.Desired(), open)
}

func withAutoOpen(desired map[string]bool, open []string) map[string]bool {
	managed := managedSet()
	for _, l := range open {
		if managed[l] {
			desired[l] = true
		}
	}
	return desired
}

// carryAutoToClone keeps `simslim auto` on a shut-down clone, whose job plists already name the clone.
// launchd's overrides are kept per UDID outside the device, so auto's own disables are written again,
// and what the source's boots left (started daemons, the ready file, the log) is cleared. Auto state
// that is unreadable or incomplete is removed instead, leaving a plainly slim clone.
func carryAutoToClone(d Device) (autoState, bool, error) {
	dir := autoDir(d)
	if _, err := os.Stat(dir); errors.Is(err, fs.ErrNotExist) {
		return autoState{}, false, nil
	}
	st, err := readAutoState(d)
	if err != nil || !completeAuto(d, st) {
		return autoState{}, false, clearAuto(d, st)
	}
	if err := os.RemoveAll(filepath.Join(dir, "started")); err != nil {
		return st, false, err
	}
	for _, f := range []string{"ready", "auto.log", autoStateFile + ".tmp", autoLibFile + ".tmp"} {
		if err := os.Remove(filepath.Join(dir, f)); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return st, false, err
		}
	}
	return st, true, writeDisabledStore(d.UDID, st.Disabled, nil)
}

// withoutAutoOpen drops from a profile read back from d the jobs auto disabled only to replace them with
// on-demand ones: the profile keeps those enabled, so plain slim must not disable them.
func withoutAutoOpen(desired map[string]bool, d Device) map[string]bool {
	if st, err := readAutoState(d); err == nil {
		for _, l := range st.Disabled {
			delete(desired, l)
		}
	}
	return desired
}

// completeAuto reports whether the library and every disabled job's replacement are on the device,
// so carrying auto's disables never leaves a job with nothing in its place.
func completeAuto(d Device, st autoState) bool {
	if _, err := os.Stat(filepath.Join(autoDir(d), autoLibFile)); err != nil || len(st.Jobs) == 0 {
		return false
	}
	jobs := setOf(st.Jobs)
	for _, l := range st.Disabled {
		if autoKept[l] || !jobs[autoJobPrefix+l] {
			return false
		}
		if _, err := os.Stat(filepath.Join(autoJobsDir(d), autoJobPrefix+l+".plist")); err != nil {
			return false
		}
	}
	return true
}

// DisableAuto removes auto from a simulator and leaves it plainly slim, in the boot state it was in.
func DisableAuto(ctx context.Context, set, udid string, report Reporter) (bool, error) {
	d, err := FindDevice(ctx, udid, set)
	if err != nil {
		return false, err
	}
	if !AutoEnabled(d) {
		return false, nil
	}
	booted := d.State == "Booted"
	if err := removeAuto(ctx, d, report); err != nil {
		return true, err
	}
	if booted {
		report.report("Booting the simulator again...")
		return true, BootAndWait(ctx, d.Set, udid)
	}
	return true, nil
}

// removeAuto shuts the device down if needed, deletes auto's jobs and files, and re-enables the jobs
// it disabled. The managed labels stay as they are, so the simulator is plainly slim afterwards.
func removeAuto(ctx context.Context, d Device, report Reporter) error {
	st, err := readAutoState(d)
	if err != nil {
		return nil
	}
	if err := shutDownForAuto(ctx, d, report); err != nil {
		return err
	}
	report.report("Removing on-demand services...")
	return clearAuto(d, st)
}

// clearAuto deletes auto's jobs and files from a shut-down device and re-enables the jobs it disabled.
func clearAuto(d Device, st autoState) error {
	if err := removeAutoJobs(d); err != nil {
		return err
	}
	if err := writeDisabledStore(d.UDID, nil, st.Disabled); err != nil {
		return err
	}
	return os.RemoveAll(autoDir(d))
}

// makeServiceDirs creates the folder siriactionsd keeps its database in. A stock boot does, but under auto
// nothing has when an app first asks, and siriactionsd then answers with an error.
func makeServiceDirs(d Device) error {
	return os.MkdirAll(filepath.Join(d.DataPath, "Library", "Shortcuts"), 0o755)
}

// repairErasedAuto re-enables the jobs auto disabled on a device that was erased since: an erase deletes auto's
// replacements and its record but not launchd's overrides, and without those jobs the device never finishes booting.
func repairErasedAuto(ctx context.Context, set, udid string) error {
	disabled, err := readDisabledStore(udid)
	if err != nil {
		return err
	}
	if !disabled["com.apple.containermanagerd"] { // only auto turns it off: no device boots without it
		return nil
	}
	d, err := FindDevice(ctx, udid, set)
	if err != nil || d.DataPath == "" || d.PlatformName() != "iOS" {
		return err
	}
	if _, err := os.Stat(autoDir(d)); !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	root, err := runtimeRoot(ctx, d.RuntimeID)
	if err != nil {
		return err
	}
	jobs, _ := readJobs(ctx, root)
	open := planAuto(jobs, SlimmableSet(), func(string) bool { return false }).open
	left := slices.DeleteFunc(slices.Clone(open), func(l string) bool { return !disabled[l] })
	if err := shutDownForAuto(ctx, d, nil); err != nil {
		return err
	}
	return writeDisabledStore(udid, nil, left)
}

func shutDownForAuto(ctx context.Context, d Device, report Reporter) error {
	cur, err := FindDevice(ctx, d.UDID, d.Set)
	if err != nil || cur.State == "Shutdown" {
		return err
	}
	report.report("Shutting the simulator down to reconfigure it...")
	if err := Shutdown(ctx, d.Set, d.UDID); err != nil {
		return fmt.Errorf("shutdown before reconfigure: %w", err)
	}
	return WaitShutdown(ctx, d.Set, d.UDID, ShutdownTimeout)
}

func removeAutoJobs(d Device) error {
	names, err := filepath.Glob(filepath.Join(autoJobsDir(d), autoJobPrefix+"*.plist"))
	if err != nil {
		return err
	}
	for _, n := range names {
		if err := os.Remove(n); err != nil {
			return err
		}
	}
	return nil
}

func writeAutoState(d Device, st autoState) error {
	b, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return err
	}
	path := filepath.Join(autoDir(d), autoStateFile)
	if err := os.WriteFile(path+".tmp", b, 0o644); err != nil {
		return err
	}
	return os.Rename(path+".tmp", path)
}

// checkAuto confirms on the booted device that auto took: the jobs it replaced are disabled and
// libauto loaded into at least one daemon, which writes the ready file.
func checkAuto(ctx context.Context, d Device, disabledByAuto []string, logStart int64) error {
	disabled, err := readDisabled(ctx, d.Set, d.UDID)
	if err != nil {
		return err
	}
	for _, l := range disabledByAuto {
		if !disabled[l] {
			return fmt.Errorf("launchd did not disable %s", l)
		}
	}
	if refused := refusedAutoJobs(d.UDID, logStart); len(refused) > 0 {
		return fmt.Errorf("launchd refused %s", strings.Join(refused, ", "))
	}
	ready := filepath.Join(autoDir(d), "ready")
	deadline := time.Now().Add(autoReadyTimeout)
	for {
		if _, err := os.Stat(ready); err == nil {
			return nil
		}
		if time.Now().After(deadline) {
			return errors.New("no daemon loaded the on-demand library")
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Second):
		}
	}
}

var autoReadyTimeout = time.Minute

// launchdLogSize is where the simulator's launchd.log ends now, so a check reads only what comes after.
func launchdLogSize(udid string) int64 {
	fi, err := os.Stat(filepath.Join(disabledStoreDir(udid), "launchd.log"))
	if err != nil {
		return 0
	}
	return fi.Size()
}

// refusedAutoJobs reads the launchd.log written since from for auto jobs launchd would not load.
func refusedAutoJobs(udid string, from int64) []string {
	f, err := os.Open(filepath.Join(disabledStoreDir(udid), "launchd.log"))
	if err != nil {
		return nil
	}
	defer f.Close()
	if fi, err := f.Stat(); err != nil || fi.Size() < from {
		from = 0 // the log was rotated
	}
	if _, err := f.Seek(from, io.SeekStart); err != nil {
		return nil
	}
	var refused []string
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 64*1024), 1024*1024)
	for sc.Scan() {
		line := sc.Text()
		if !strings.Contains(line, "Failed to bootstrap path") {
			continue
		}
		if i := strings.Index(line, "/"+autoJobPrefix); i >= 0 {
			name := line[i+1:]
			if j := strings.Index(name, ".plist"); j >= 0 {
				refused = append(refused, strings.TrimPrefix(name[:j], autoJobPrefix))
			}
		}
	}
	return refused
}

// ErrAutoEnabled is returned by slimming without a boot or a reboot on a simulator whose services start on demand.
var ErrAutoEnabled = errors.New("services on this simulator start on demand (`simslim auto`); run `simslim auto off` first")

// autoJob is one runtime job auto replaces.
type autoJob struct {
	label string
	job   map[string]any
	open  bool // starts for anyone; only the idle exit is added
}

type autoPlan struct {
	slimmed, onDemand []autoJob
	open              []string // the onDemand labels, which auto itself disables
}

// planAuto picks the jobs to replace. A slimmed (desired-disabled) job with Mach services starts only
// for apps. Any other job that launchd starts on demand, and may stop when idle (EnablePressuredExit),
// gets the idle exit, unless it is in autoKept or the runtime itself disabled it (stockDisabled).
// launchd never stops a job without EnablePressuredExit, so neither does auto: plain slim leaves it up.
func planAuto(jobs map[string]map[string]any, desired map[string]bool, stockDisabled func(string) bool) autoPlan {
	var plan autoPlan
	for _, label := range sortedJobLabels(jobs) {
		job := jobs[label]
		services, _ := job["MachServices"].(map[string]any)
		if len(services) == 0 {
			continue
		}
		switch {
		case desired[label]:
			plan.slimmed = append(plan.slimmed, autoJob{label: label, job: job, open: autoOpen[label]})
		case autoKept[label] || stockDisabled(label) || plistDisabled(job) || runsAlways(job) || job["EnablePressuredExit"] != true:
		default:
			plan.onDemand = append(plan.onDemand, autoJob{label: label, job: job, open: true})
			plan.open = append(plan.open, label)
		}
	}
	return plan
}

// plistDisabled reports a job whose own plist disables it, always or by a feature flag: launchd may never load
// it, and re-enabling it afterwards would start a daemon a stock simulator does not run.
func plistDisabled(job map[string]any) bool {
	v, ok := job["Disabled"]
	return ok && v != false
}

// runsAlways reports a job launchd keeps running rather than starting on demand, or runs once per client.
func runsAlways(job map[string]any) bool {
	// GSSCred runs an instance per client and crashes with a library loaded into it: Safari then waits on it forever.
	if v, ok := job["MultipleInstances"].(bool); ok && v {
		return true
	}
	if v, ok := job["RunAtLoad"].(bool); ok && v {
		return true
	}
	if v, ok := job["KeepAlive"]; ok && v != false {
		return true
	}
	return false
}

type autoEnv struct {
	lib, dir   string
	idle       int
	categories map[string][]string
}

// job writes the replacement for j: the runtime's own job under auto's label, loading libauto.
func (e autoEnv) job(j autoJob) map[string]any {
	out := make(map[string]any, len(j.job)+1)
	for k, v := range j.job {
		out[k] = v
	}
	drop := autoLaunchTriggers
	if j.open {
		drop = []string{"RunAtLoad", "KeepAlive"}
	}
	for _, k := range drop {
		delete(out, k)
	}
	env := map[string]any{}
	if old, ok := j.job["EnvironmentVariables"].(map[string]any); ok {
		for k, v := range old {
			env[k] = v
		}
	}
	services, _ := j.job["MachServices"].(map[string]any)
	env["DYLD_INSERT_LIBRARIES"] = e.lib
	env["SIMSLIM_AUTO_DIR"] = e.dir
	env["SIMSLIM_AUTO_LABEL"] = autoJobPrefix + j.label
	env["SIMSLIM_AUTO_SERVICES"] = strings.Join(sortedAnyKeys(services), ",")
	env["SIMSLIM_AUTO_CATS"] = strings.Join(e.categories[j.label], ",")
	env["SIMSLIM_AUTO_IDLE"] = fmt.Sprint(e.idle)
	if j.open {
		env["SIMSLIM_AUTO_OPEN"] = "1"
	} else if p := autoProxies[j.label]; len(p) > 0 {
		env["SIMSLIM_AUTO_PROXIES"] = strings.Join(p, ",")
		if autoWidgetProxied[j.label] {
			env["SIMSLIM_AUTO_PROXY_WIDGETS"] = "1"
		}
	}
	if c := autoCallers[j.label]; len(c) > 0 && !j.open {
		env["SIMSLIM_AUTO_CALLERS"] = strings.Join(c, ",")
	}
	out["EnvironmentVariables"] = env
	out["Label"] = autoJobPrefix + j.label
	// An Adaptive daemon runs throttled unless a pending request boosts it, and the gate hands the request's
	// port back to launchd, which drops the boost: healthd then loaded its plugins in 30-80 s instead of 1 s.
	// A job names its type with either key.
	kind, _ := out["ProcessType"].(string)
	if kind == "" {
		kind, _ = out["POSIXSpawnType"].(string)
	}
	if kind == "" || kind == "Adaptive" {
		delete(out, "ProcessType")
		out["POSIXSpawnType"] = "Interactive"
	}
	return out
}

// labelCategories maps each managed label to the categories that list it: a daemon started for an
// app may start other slimmed daemons of the same categories.
func labelCategories() map[string][]string {
	cats := map[string][]string{}
	for _, c := range Categories {
		for _, l := range c.Labels {
			cats[l] = append(cats[l], c.ID)
		}
	}
	return cats
}

// readJobs reads every job plist of a runtime, and its path, by label. A plist plutil cannot turn into JSON (one
// holding data or dates), or a label with several plists (launchd picks one by OS variant), is left as it is.
func readJobs(ctx context.Context, root string) (jobs map[string]map[string]any, jobPaths map[string]string) {
	var paths []string
	for _, dir := range launchdJobDirs {
		names, _ := filepath.Glob(filepath.Join(root, dir, "*.plist"))
		paths = append(paths, names...)
	}
	jobs, jobPaths = map[string]map[string]any{}, map[string]string{}
	seen := map[string]int{}
	var mu sync.Mutex
	work := make(chan string)
	var wg sync.WaitGroup
	for range spawnWorkers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for path := range work {
				job, err := readJob(ctx, path)
				label, _ := job["Label"].(string)
				if err != nil || label == "" {
					continue
				}
				mu.Lock()
				jobs[label], jobPaths[label] = job, path
				seen[label]++
				mu.Unlock()
			}
		}()
	}
	for _, p := range paths {
		work <- p
	}
	close(work)
	wg.Wait()
	for label, n := range seen {
		if n > 1 {
			delete(jobs, label)
		}
	}
	return jobs, jobPaths
}

func readJob(ctx context.Context, path string) (map[string]any, error) {
	out, err := exec.CommandContext(ctx, "plutil", "-convert", "json", "-o", "-", path).Output()
	if err != nil {
		return nil, err
	}
	dec := json.NewDecoder(bytes.NewReader(out))
	dec.UseNumber()
	var job map[string]any
	return job, dec.Decode(&job)
}

// encodePlist writes a job read by readJob back as an XML plist.
func encodePlist(v any) []byte {
	var b bytes.Buffer
	b.WriteString(xml.Header)
	b.WriteString("<!DOCTYPE plist PUBLIC \"-//Apple//DTD PLIST 1.0//EN\" \"http://www.apple.com/DTDs/PropertyList-1.0.dtd\">\n<plist version=\"1.0\">\n")
	encodePlistValue(&b, v)
	b.WriteString("</plist>\n")
	return b.Bytes()
}

func encodePlistValue(b *bytes.Buffer, v any) {
	text := func(tag, s string) {
		b.WriteString("<" + tag + ">")
		xml.EscapeText(b, []byte(s))
		b.WriteString("</" + tag + ">\n")
	}
	switch v := v.(type) {
	case map[string]any:
		b.WriteString("<dict>\n")
		for _, k := range sortedAnyKeys(v) {
			text("key", k)
			encodePlistValue(b, v[k])
		}
		b.WriteString("</dict>\n")
	case []any:
		b.WriteString("<array>\n")
		for _, x := range v {
			encodePlistValue(b, x)
		}
		b.WriteString("</array>\n")
	case string:
		text("string", v)
	case bool:
		if v {
			b.WriteString("<true/>\n")
		} else {
			b.WriteString("<false/>\n")
		}
	case json.Number:
		if strings.ContainsAny(string(v), ".eE") {
			text("real", string(v))
		} else {
			text("integer", string(v))
		}
	}
}

// buildAutoLib compiles libauto for the host's simulator architecture with the iOS simulator SDK,
// once per source version: the result is cached under the user's cache directory.
func buildAutoLib(ctx context.Context) (string, error) {
	arch := "arm64"
	if runtime.GOARCH == "amd64" {
		arch = "x86_64"
	}
	sum := sha256.Sum256(append(append([]byte{}, autoLibSource...), arch...))
	cache, err := os.UserCacheDir()
	if err != nil {
		return "", err
	}
	dir := filepath.Join(cache, "simslim", "auto", arch+"-"+hex.EncodeToString(sum[:8]))
	lib := filepath.Join(dir, autoLibFile)
	if _, err := os.Stat(lib); err == nil {
		return lib, nil
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	tmp, err := os.MkdirTemp(dir, "build")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(tmp)
	srcs, err := writeAutoLib(tmp)
	if err != nil {
		return "", err
	}
	out := filepath.Join(tmp, autoLibFile)
	if err := compileAutoLib(ctx, srcs, out, arch); err != nil {
		return "", err
	}
	return lib, os.Rename(out, lib)
}

var compileAutoLib = func(ctx context.Context, srcs []string, out, arch string) error {
	args := []string{"-sdk", "iphonesimulator", "clang", "-arch", arch, "-mios-simulator-version-min=18.0", "-O2", "-fblocks",
		"-fvisibility=hidden", "-dynamiclib", "-framework", "CoreFoundation", "-lobjc"}
	cc := exec.CommandContext(ctx, "xcrun", append(append(args, srcs...), "-o", out)...)
	if b, err := cc.CombinedOutput(); err != nil {
		return fmt.Errorf("compile the on-demand library (needs Xcode's iOS simulator SDK): %v: %s", err, strings.TrimSpace(string(b)))
	}
	if b, err := exec.CommandContext(ctx, "codesign", "-s", "-", "-f", out).CombinedOutput(); err != nil {
		return fmt.Errorf("sign the on-demand library: %v: %s", err, strings.TrimSpace(string(b)))
	}
	return nil
}

func copyFile(src, dst string) error {
	b, err := os.ReadFile(src)
	if err != nil {
		return err
	}
	if err := os.WriteFile(dst+".tmp", b, 0o755); err != nil {
		return err
	}
	return os.Rename(dst+".tmp", dst)
}

func setOf(labels []string) map[string]bool {
	m := make(map[string]bool, len(labels))
	for _, l := range labels {
		m[l] = true
	}
	return m
}

func sortedAnyKeys(m map[string]any) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func sortedJobLabels(jobs map[string]map[string]any) []string {
	labels := make([]string, 0, len(jobs))
	for l := range jobs {
		labels = append(labels, l)
	}
	sort.Strings(labels)
	return labels
}
