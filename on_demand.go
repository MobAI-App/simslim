package simslim

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// watch --on-demand: start a slimmed daemon when an app (never a daemon, which would
// undo the profile) fails to look up its Mach service, and keep it for the run.

// onDemandPollInterval is how often a device's launchd.log is read for new lines.
const onDemandPollInterval = 500 * time.Millisecond

// launchdLogReadLimit bounds one read of the log, so a burst of logging is
// consumed over several polls instead of in one large allocation.
const launchdLogReadLimit = 4 << 20

// onDemandAttempts bounds how often one boot tries to start the same daemon
// after its start failed, so a daemon that will not start does not loop.
const onDemandAttempts = 3

// onDemandIgnoredServices are looked up by every app at launch, so they are no sign the
// app needs their daemon: any SwiftUI app asks for intelligencecontextd's agent.
var onDemandIgnoredServices = map[string]bool{"com.apple.uiintelligencesupport.agent": true}

// onDemandReadFailures consecutive failed reads stop a follower; a missing log is not one.
const onDemandReadFailures = 3

// launchdLogPath is the host file launchd_sim logs to for a simulator, beside
// its disabled.plist store.
func launchdLogPath(udid string) string {
	return filepath.Join(disabledStoreDir(udid), "launchd.log")
}

// The launchd.log lines on-demand mode reads, in iOS 26's format; on_demand_test.go
// holds real examples.
var (
	failedLookupLine = regexp.MustCompile(`failed lookup: name = ([^,]+),.*\brequestor = ([^\[\]]+)\[(\d+)\], error = 3:`)
	appSpawnLine     = regexp.MustCompile(`\(\S*UIKitApplication:([^\[\s]+)\[[^)]*\) <\w+>: \S+ spawned with pid (\d+)\s*$`)
	appExitLine      = regexp.MustCompile(`\(\S*UIKitApplication:([^\[\s]+)\[[^)]* \[(\d+)\]\) <\w+>: internal event: EXITED\b`)
)

type launchdEventKind int

const (
	launchdLookup launchdEventKind = iota + 1 // a failed Mach service lookup
	launchdSpawn                              // an app process started
	launchdExit                               // an app process exited
)

// launchdEvent is one launchd.log line on-demand mode acts on.
type launchdEvent struct {
	kind    launchdEventKind
	service string // the Mach service, for a lookup
	proc    string // the requesting process name, for a lookup
	app     string // the app's bundle ID, for a spawn or an exit
	pid     int
}

// parseLaunchdLine reads one launchd.log line, reporting false for every line
// that is not a failed lookup, an app spawn, or an app exit.
func parseLaunchdLine(line string) (launchdEvent, bool) {
	if m := failedLookupLine.FindStringSubmatch(line); m != nil {
		pid, err := strconv.Atoi(m[3])
		return launchdEvent{kind: launchdLookup, service: m[1], proc: strings.TrimSpace(m[2]), pid: pid}, err == nil
	}
	if m := appSpawnLine.FindStringSubmatch(line); m != nil {
		pid, err := strconv.Atoi(m[2])
		return launchdEvent{kind: launchdSpawn, app: m[1], pid: pid}, err == nil
	}
	if m := appExitLine.FindStringSubmatch(line); m != nil {
		pid, err := strconv.Atoi(m[2])
		return launchdEvent{kind: launchdExit, app: m[1], pid: pid}, err == nil
	}
	return launchdEvent{}, false
}

// logFollower tails a file from its current end. launchd.log is appended across boots
// and rotated by rename, so the old file is read to its end before the new one.
type logFollower struct {
	path    string
	file    *os.File // the file being read; nil until the path exists
	offset  int64
	partial string // a trailing line without its newline yet
}

func newLogFollower(path string) *logFollower {
	f := &logFollower{path: path}
	if file, err := os.Open(path); err == nil {
		if info, err := file.Stat(); err == nil {
			f.file, f.offset = file, info.Size()
		} else {
			file.Close()
		}
	}
	return f
}

func (f *logFollower) close() {
	if f.file != nil {
		f.file.Close()
		f.file = nil
	}
}

// read returns the complete lines appended since the last read. A file that
// does not exist yet returns an error wrapping fs.ErrNotExist.
func (f *logFollower) read() ([]string, error) {
	if f.file == nil {
		file, err := os.Open(f.path)
		if err != nil {
			return nil, err
		}
		f.file, f.offset, f.partial = file, 0, ""
	}
	info, err := f.file.Stat()
	if err != nil {
		return nil, err
	}
	if info.Size() < f.offset { // truncated in place
		f.offset, f.partial = 0, ""
	}
	if info.Size() == f.offset {
		// The open file is read to its end; switch once the path names a new one.
		if current, err := os.Stat(f.path); err == nil && !os.SameFile(info, current) {
			f.close()
			file, err := os.Open(f.path)
			if err != nil {
				return nil, err
			}
			f.file, f.offset, f.partial = file, 0, ""
			if info, err = file.Stat(); err != nil {
				return nil, err
			}
		}
	}
	n := min(info.Size()-f.offset, launchdLogReadLimit)
	if n <= 0 {
		return nil, nil
	}
	buf := make([]byte, n)
	read, err := f.file.ReadAt(buf, f.offset)
	if err != nil && !errors.Is(err, io.EOF) {
		return nil, err
	}
	f.offset += int64(read)
	lines := strings.Split(f.partial+string(buf[:read]), "\n")
	f.partial = lines[len(lines)-1]
	return lines[:len(lines)-1], nil
}

// machServiceLabels maps each Mach service of the labels' job plists to its label,
// using a plist only when its own Label matches, as launchdJobPlists does.
func machServiceLabels(ctx context.Context, root string, labels []string, read func(context.Context, string) (string, []string, error)) map[string]string {
	var mu sync.Mutex
	services := map[string]string{}
	work := make(chan string)
	var wg sync.WaitGroup
	for i := 0; i < spawnWorkers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for label := range work {
				for _, dir := range launchdJobDirs {
					path := filepath.Join(root, dir, label+".plist")
					if _, err := os.Stat(path); err != nil {
						continue
					}
					got, names, err := read(ctx, path)
					if err != nil || got != label {
						continue
					}
					mu.Lock()
					for _, name := range names {
						services[name] = label
					}
					mu.Unlock()
					break
				}
			}
		}()
	}
	for _, label := range labels {
		if ctx.Err() != nil {
			break
		}
		work <- label
	}
	close(work)
	wg.Wait()
	return services
}

// readMachServices reads a job plist's Label and the names of its MachServices
// with the host's plutil. A job that registers no Mach service has none.
func readMachServices(ctx context.Context, path string) (string, []string, error) {
	label, err := readPlistLabel(ctx, path)
	if err != nil {
		return "", nil, err
	}
	out, err := exec.CommandContext(ctx, "plutil", "-extract", "MachServices", "json", "-o", "-", path).Output()
	if err != nil {
		return label, nil, nil // no MachServices key
	}
	var services map[string]json.RawMessage
	if err := json.Unmarshal(out, &services); err != nil {
		return label, nil, nil
	}
	names := make([]string, 0, len(services))
	for name := range services {
		names = append(names, name)
	}
	sort.Strings(names)
	return label, names, nil
}

// runtimeMachServices maps the Mach services of every slimmable daemon on a
// runtime to its label.
func runtimeMachServices(ctx context.Context, runtimeID string) (map[string]string, error) {
	if runtimeID == "" {
		return nil, fmt.Errorf("the simulator's runtime is unknown")
	}
	root, err := runtimeRoot(ctx, runtimeID)
	if err != nil {
		return nil, err
	}
	services := machServiceLabels(ctx, root, sortedKeys(SlimmableSet()), readMachServices)
	if err := ctx.Err(); err != nil {
		return nil, err // a partial map must not be cached
	}
	if len(services) == 0 {
		return nil, fmt.Errorf("no slimmable daemon's Mach services were found under %s", root)
	}
	return services, nil
}

// startOnDemand starts daemons in a booted simulator, returning those launchd
// will only load at the next boot.
func startOnDemand(ctx context.Context, d Device, labels []string) ([]string, error) {
	return startServices(ctx, d, labels, nil)
}

// runningApps maps the pid of each app running in a booted simulator to its bundle ID.
func runningApps(ctx context.Context, d Device) (map[int]string, error) {
	out, err := readLaunchd(ctx, d.Set, d.UDID, "list")
	if err != nil {
		return nil, err
	}
	return parseRunningApps(string(out)), nil
}

// parseRunningApps reads the UIKitApplication jobs with a pid from `launchctl list`.
func parseRunningApps(output string) map[int]string {
	apps := map[int]string{}
	for _, line := range strings.Split(output, "\n") {
		fields := strings.Fields(line)
		if len(fields) != 3 {
			continue
		}
		pid, err := strconv.Atoi(fields[0])
		m := appJobLabel.FindStringSubmatch(fields[2])
		if err == nil && m != nil {
			apps[pid] = m[1]
		}
	}
	return apps
}

var appJobLabel = regexp.MustCompile(`^UIKitApplication:([^\[]+)\[`)

// installedAppCheck reports whether a pid runs an app installed on the device: its
// executable is in the device's own bundle container, never in the shared runtime
// with the built-in apps and system UI services. Without a data path, every app counts.
func installedAppCheck(d Device, path func(pid int) (string, error)) func(pid int) bool {
	if d.DataPath == "" {
		return func(int) bool { return true }
	}
	data := d.DataPath
	if real, err := filepath.EvalSymlinks(data); err == nil {
		data = real
	}
	root := filepath.Join(data, "Containers", "Bundle", "Application") + string(filepath.Separator)
	return func(pid int) bool {
		p, err := path(pid)
		return err == nil && strings.HasPrefix(p, root)
	}
}

// hostProcessPath is a running process's executable; simulator processes are host processes.
func hostProcessPath(pid int) (string, error) {
	out, err := exec.Command("ps", "-o", "comm=", "-p", strconv.Itoa(pid)).Output()
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}

// servicesFor returns the runtime's Mach service map, building it once per
// runtime for the whole watch.
func (w *watcher) servicesFor(ctx context.Context, runtimeID string) (map[string]string, error) {
	w.servicesMu.Lock()
	defer w.servicesMu.Unlock()
	if services, ok := w.serviceMaps[runtimeID]; ok {
		return services, nil
	}
	services, err := w.machServices(ctx, runtimeID)
	if err != nil {
		return nil, err
	}
	if w.serviceMaps == nil {
		w.serviceMaps = map[string]map[string]string{}
	}
	w.serviceMaps[runtimeID] = services
	return services, nil
}

// follow starts following a booted device's launchd.log, once per boot.
func (w *watcher) follow(ctx context.Context, d Device) {
	w.mu.Lock()
	if w.followers[d.UDID] != nil {
		w.mu.Unlock()
		return
	}
	fctx, cancel := context.WithCancel(ctx)
	w.followers[d.UDID] = cancel
	w.mu.Unlock()
	w.wg.Add(1)
	go func() {
		defer w.wg.Done()
		defer cancel()
		w.followLog(fctx, d)
	}()
}

// unfollow stops following a device whose boot ended.
func (w *watcher) unfollow(udid string) {
	if cancel := w.followers[udid]; cancel != nil {
		cancel()
		delete(w.followers, udid)
	}
}

// onDemandRequest is a slimmed daemon an app failed to reach.
type onDemandRequest struct {
	label, service, app string
}

// followLog starts each slimmed daemon an app fails to reach until ctx ends. Each
// poll's requests start together, in the background, so the log keeps being read.
func (w *watcher) followLog(ctx context.Context, d Device) {
	log := newLogFollower(launchdLogPath(d.UDID))
	defer log.close()
	services, err := w.servicesFor(ctx, d.RuntimeID)
	if err != nil {
		if ctx.Err() == nil {
			w.report.report(fmt.Sprintf("watch: %s: not following app requests: %v", d.UDID, err))
		}
		return
	}
	// The log is followed from here on, so apps already running are read from launchd.
	apps, err := w.apps(ctx, d)
	if err != nil {
		apps = map[int]string{}
		if ctx.Err() == nil {
			w.report.report(fmt.Sprintf("watch: %s: apps already running are followed from their next launch: %v", d.UDID, err))
		}
	}
	installed := installedAppCheck(d, w.appPath)
	for pid := range apps {
		if !installed(pid) {
			delete(apps, pid)
		}
	}
	slimmed := w.p.DesiredForDevice(d)
	started := map[string]bool{}
	inflight := map[string]bool{}
	attempts := map[string]int{}
	results := make(chan map[string]bool)
	var starts sync.WaitGroup
	defer starts.Wait()
	failures := 0
	ticker := time.NewTicker(w.pollInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case done := <-results:
			for label, ok := range done {
				delete(inflight, label)
				started[label] = ok
			}
			continue
		case <-ticker.C:
		}
		lines, err := log.read()
		switch {
		case errors.Is(err, fs.ErrNotExist):
			continue
		case err != nil:
			if failures++; failures >= onDemandReadFailures {
				w.report.report(fmt.Sprintf("watch: %s: stopped following app requests: %v", d.UDID, err))
				return
			}
			continue
		}
		failures = 0
		var batch []onDemandRequest
		for _, line := range lines {
			e, ok := parseLaunchdLine(line)
			if !ok {
				continue
			}
			switch e.kind {
			case launchdSpawn:
				if installed(e.pid) {
					apps[e.pid] = e.app
				}
			case launchdExit:
				if apps[e.pid] == e.app {
					delete(apps, e.pid)
				}
			case launchdLookup:
				app, ok := apps[e.pid]
				label := services[e.service]
				if !ok || label == "" || onDemandIgnoredServices[e.service] || !slimmed[label] ||
					started[label] || inflight[label] || attempts[label] >= onDemandAttempts {
					continue
				}
				attempts[label]++
				inflight[label] = true
				batch = append(batch, onDemandRequest{label: label, service: e.service, app: app})
			}
		}
		if len(batch) == 0 {
			continue
		}
		starts.Add(1)
		go func() {
			defer starts.Done()
			done := w.startForApps(ctx, d, batch)
			select {
			case results <- done:
			case <-ctx.Done():
			}
		}()
	}
}

// startForApps learns the labels, waits for the boot's pass (which could stop them
// again), then starts them, reporting which ones started.
func (w *watcher) startForApps(ctx context.Context, d Device, batch []onDemandRequest) map[string]bool {
	labels := make([]string, len(batch))
	w.mu.Lock()
	for i, r := range batch {
		labels[i] = r.label
		w.learned[r.label] = true
	}
	pass := w.passes[d.UDID]
	w.mu.Unlock()
	for _, r := range batch {
		w.report.report(fmt.Sprintf("watch: %s: %s asked for %s, which slimming turned off; starting %s and keeping it on for the rest of this watch", d.UDID, r.app, r.service, r.label))
	}
	done := map[string]bool{}
	if pass != nil {
		select {
		case <-pass.done:
		case <-ctx.Done():
			return done
		}
	}
	notStarted, err := w.start(ctx, d, labels)
	if ctx.Err() != nil {
		return done
	}
	later := map[string]bool{}
	for _, l := range notStarted {
		later[l] = true
	}
	for _, r := range batch {
		event := WatchEvent{UDID: d.UDID, Set: d.Set, Label: r.label, Service: r.service, App: r.app}
		switch {
		case err != nil:
			w.report.report(fmt.Sprintf("watch: %s: could not start %s: %v", d.UDID, r.label, err))
			event.Event, event.Error = WatchEnableFailed, err.Error()
		case later[r.label]:
			w.report.report(fmt.Sprintf("watch: %s: enabled %s; launchd starts it at the next boot", d.UDID, r.label))
			event.Event, event.NextBoot = WatchEnabled, true
		default:
			w.report.report(fmt.Sprintf("watch: %s: started %s", d.UDID, r.label))
			event.Event = WatchEnabled
		}
		done[r.label] = err == nil
		w.emit(event)
	}
	return done
}

// profileLocked is the watch's profile plus every daemon an app has needed so
// far. The caller holds mu.
func (w *watcher) profileLocked() Profile {
	if len(w.learned) == 0 {
		return w.p
	}
	keep := make(map[string]bool, len(w.p.Keep)+len(w.learned))
	for l := range w.p.Keep {
		keep[l] = true
	}
	for l := range w.learned {
		keep[l] = true
	}
	p := w.p
	p.Keep = keep
	return p
}

func (w *watcher) profile() Profile {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.profileLocked()
}
