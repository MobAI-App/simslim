package simslim

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"
)

const ShutdownTimeout = 30 * time.Second

// BootTimeout bounds a full boot-and-reconfigure (boots twice on a first slim); a
// var, not a const, so `--boot-timeout` / SIMSLIM_BOOT_TIMEOUT can raise it for CI.
var BootTimeout = 10 * time.Minute

// Device is a simulator as reported by `simctl list`.
type Device struct {
	UDID      string `json:"udid"`
	Name      string `json:"name"`
	State     string `json:"state"`    // "Booted" or "Shutdown"
	Platform  string `json:"platform"` // "iOS", "tvOS", "watchOS", or "visionOS"
	OSVersion string `json:"osVersion"`
	Set       string `json:"set"`
	DataPath  string `json:"-"`
	RuntimeID string `json:"-"` // e.g. com.apple.CoreSimulator.SimRuntime.iOS-26-5; leads to the RuntimeRoot's job plists
}

// PlatformName preserves the iOS default for callers constructing Device values
// without platform metadata (as they did before multi-platform support).
func (d Device) PlatformName() string {
	if d.Platform == "" {
		return "iOS"
	}
	return d.Platform
}

// RuntimeName is the platform and version shown in human-readable output.
func (d Device) RuntimeName() string {
	return d.PlatformName() + " " + d.OSVersion
}

type deviceSetInfo struct {
	token string // "" for the default set; otherwise passed to `simctl --set`
	name  string
}

// extraDeviceSets are sets named explicitly with --set
var extraDeviceSets []deviceSetInfo

func knownDeviceSets() []deviceSetInfo {
	sets := []deviceSetInfo{
		{token: "", name: "default"},
		{token: "testing", name: "testing"},
	}
	return append(sets, extraDeviceSets...)
}

// registerDeviceSet adds a --set value to the scanned sets
// ignoring any that duplicate an already-known token.
func RegisterDeviceSet(value string) {
	for _, set := range knownDeviceSets() {
		if set.token == value {
			return
		}
	}
	extraDeviceSets = append(extraDeviceSets, deviceSetInfo{token: value, name: value})
}

// ExtraDeviceSetTokens returns the tokens registered with RegisterDeviceSet,
// beyond the well-known default and testing sets.
func ExtraDeviceSetTokens() []string {
	var tokens []string
	for _, set := range extraDeviceSets {
		tokens = append(tokens, set.token)
	}
	return tokens
}

// ResetDeviceSets drops every set registered with RegisterDeviceSet.
func ResetDeviceSets() {
	extraDeviceSets = nil
}

func deviceSetToken(name string) string {
	for _, set := range knownDeviceSets() {
		if set.name == name {
			return set.token
		}
	}
	return ""
}

// simctlArgs targets the named device set; deviceSetToken maps "default" to the
// empty --set token, "testing" and custom paths to themselves.
func simctlArgs(set string, sub ...string) []string {
	return simctlArgsForSet(deviceSetToken(set), sub...)
}

// The --set option must precede the subcommand.
func simctlArgsForSet(token string, sub ...string) []string {
	if token == "" {
		return append([]string{"simctl"}, sub...)
	}
	return append([]string{"simctl", "--set", token}, sub...)
}

func xcrun(ctx context.Context, args ...string) ([]byte, error) {
	out, err := exec.CommandContext(ctx, "xcrun", args...).CombinedOutput()
	if err != nil {
		return out, fmt.Errorf("xcrun %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(string(out)))
	}
	return out, nil
}

func listDevicesInSet(ctx context.Context, set deviceSetInfo) ([]Device, error) {
	out, err := exec.CommandContext(ctx, "xcrun", simctlArgsForSet(set.token, "list", "devices", "-j")...).Output()
	if err != nil {
		return nil, listError(err)
	}
	var parsed struct {
		Devices map[string][]struct {
			UDID        string `json:"udid"`
			Name        string `json:"name"`
			State       string `json:"state"`
			IsAvailable bool   `json:"isAvailable"`
			DataPath    string `json:"dataPath"`
		} `json:"devices"`
	}
	if err := json.Unmarshal(out, &parsed); err != nil {
		return nil, fmt.Errorf("parse simctl list: %w", err)
	}
	var devices []Device
	for runtime, ds := range parsed.Devices {
		platform, version := parseRuntime(runtime)
		if platform == "" {
			continue
		}
		for _, d := range ds {
			if !d.IsAvailable {
				continue
			}
			devices = append(devices, Device{UDID: d.UDID, Name: d.Name, State: d.State, Platform: platform, OSVersion: version, Set: set.name, DataPath: d.DataPath, RuntimeID: runtime})
		}
	}
	return devices, nil
}

// listError surfaces xcrun's stderr, which Output (kept separate so stdout
// stays clean JSON) parks in ExitError.Stderr; without it a failed listing
// reports only an exit code.
func listError(err error) error {
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		return formatListError(err, string(exitErr.Stderr))
	}
	return fmt.Errorf("simctl list: %w", err)
}

// formatListError appends stderr to the listing error and, when xcrun cannot
// find simctl at all — xcode-select pointing at the Command Line Tools, which
// do not ship it — says how to select a full Xcode.
func formatListError(err error, stderr string) error {
	stderr = strings.TrimSpace(stderr)
	if stderr == "" {
		return fmt.Errorf("simctl list: %w", err)
	}
	if strings.Contains(stderr, `unable to find utility "simctl"`) {
		return fmt.Errorf("simctl list: %w: %s (simctl ships with full Xcode, not the Command Line Tools; select one with `sudo xcode-select -s /Applications/Xcode.app`)", err, stderr)
	}
	return fmt.Errorf("simctl list: %w: %s", err, stderr)
}

// The default set is mandatory; a secondary set that cannot be listed (e.g. it
// does not exist) is skipped rather than failing the whole listing.
func ListDevices(ctx context.Context) ([]Device, error) {
	var devices []Device
	for _, set := range knownDeviceSets() {
		found, err := listDevicesInSet(ctx, set)
		if err != nil {
			if set.token == "" {
				return nil, err
			}
			continue
		}
		devices = append(devices, found...)
	}
	return devices, nil
}

// parseRuntime accepts only the simulator platforms supported by slimming.
func parseRuntime(runtime string) (platform, version string) {
	name, ok := strings.CutPrefix(runtime, "com.apple.CoreSimulator.SimRuntime.")
	if !ok {
		return "", "?"
	}
	platform, version, ok = strings.Cut(name, "-")
	if !ok || version == "" {
		return "", "?"
	}
	switch platform {
	case "iOS", "tvOS", "watchOS":
		return platform, strings.ReplaceAll(version, "-", ".")
	case "xrOS":
		// CoreSimulator still names the visionOS runtime xrOS.
		return "visionOS", strings.ReplaceAll(version, "-", ".")
	default:
		return "", "?"
	}
}

// findDevice locates a simulator by UDID. An empty set searches every known set.
// A non-empty set looks only there, so repeated lookups need not rescan.
func FindDevice(ctx context.Context, udid, set string) (Device, error) {
	for _, s := range knownDeviceSets() {
		if set != "" && s.name != set {
			continue
		}
		found, err := listDevicesInSet(ctx, s)
		if err != nil {
			if s.token == "" {
				return Device{}, err
			}
			continue
		}
		for _, d := range found {
			if d.UDID == udid {
				return d, nil
			}
		}
	}
	return Device{}, fmt.Errorf("no simulator with udid %s", udid)
}

func NormalizeSimulatorName(name string) (string, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return "", fmt.Errorf("simulator name cannot be empty")
	}
	if utf8.RuneCountInString(name) > 128 {
		return "", fmt.Errorf("simulator name cannot exceed 128 characters")
	}
	for _, r := range name {
		if unicode.IsControl(r) {
			return "", fmt.Errorf("simulator name cannot contain control characters")
		}
	}
	return name, nil
}

func parseClonedUDID(output []byte) (string, error) {
	udid := strings.TrimSpace(string(output))
	if len(udid) != 36 {
		return "", fmt.Errorf("simctl clone returned an invalid UDID %q", udid)
	}
	for i, r := range udid {
		if i == 8 || i == 13 || i == 18 || i == 23 {
			if r != '-' {
				return "", fmt.Errorf("simctl clone returned an invalid UDID %q", udid)
			}
			continue
		}
		if !((r >= '0' && r <= '9') || (r >= 'a' && r <= 'f') || (r >= 'A' && r <= 'F')) {
			return "", fmt.Errorf("simctl clone returned an invalid UDID %q", udid)
		}
	}
	return udid, nil
}

// shutdownIfBooted resolves an exact device before any destructive command,
// preventing simctl aliases such as "all" from entering these code paths. It
// returns the device's set so the caller can target its own simctl call there.
func shutdownIfBooted(ctx context.Context, udid string) (set string, wasBooted bool, err error) {
	device, err := FindDevice(ctx, udid, "")
	if err != nil {
		return "", false, err
	}
	if device.State != "Booted" {
		return device.Set, false, nil
	}
	if err := Shutdown(ctx, device.Set, udid); err != nil {
		return device.Set, true, err
	}
	if err := WaitShutdown(ctx, device.Set, udid, ShutdownTimeout); err != nil {
		return device.Set, true, err
	}
	return device.Set, true, nil
}

func RenameDevice(ctx context.Context, udid, name string) error {
	device, err := FindDevice(ctx, udid, "")
	if err != nil {
		return err
	}
	name, err = NormalizeSimulatorName(name)
	if err != nil {
		return err
	}
	_, err = xcrun(ctx, simctlArgs(device.Set, "rename", udid, name)...)
	return err
}

// EraseDevice erases the device's data. launchd's overrides survive that, so the ones `simslim auto` made are undone.
func EraseDevice(ctx context.Context, udid string) error {
	d, err := FindDevice(ctx, udid, "")
	if err != nil {
		return err
	}
	set, _, err := shutdownIfBooted(ctx, udid)
	if err != nil {
		return err
	}
	st, autoErr := readAutoState(d)
	if _, err = xcrun(ctx, simctlArgs(set, "erase", udid)...); err != nil {
		return err
	}
	if autoErr == nil {
		return writeDisabledStore(udid, nil, st.Disabled)
	}
	return repairErasedAuto(ctx, set, udid)
}

func DeleteDevice(ctx context.Context, udid string) error {
	set, _, err := shutdownIfBooted(ctx, udid)
	if err != nil {
		return err
	}
	_, err = xcrun(ctx, simctlArgs(set, "delete", udid)...)
	return err
}

// bootAndWait boots the device (tolerating an already-booted one) and blocks on
// bootstatus until its services are ready.
func BootAndWait(ctx context.Context, set, udid string) error {
	_ = repairErasedAuto(ctx, set, udid) // best effort: the store is a private CoreSimulator detail
	out, err := exec.CommandContext(ctx, "xcrun", simctlArgs(set, "boot", udid)...).CombinedOutput()
	if err != nil {
		msg := strings.TrimSpace(string(out))
		if !strings.Contains(msg, "already booted") && !strings.Contains(msg, "current state: Booted") {
			return fmt.Errorf("simctl boot: %w: %s", err, msg)
		}
	}
	_, err = xcrun(ctx, simctlArgs(set, "bootstatus", udid, "-b")...)
	return err
}

func Shutdown(ctx context.Context, set, udid string) error {
	out, err := exec.CommandContext(ctx, "xcrun", simctlArgs(set, "shutdown", udid)...).CombinedOutput()
	if err != nil {
		if strings.Contains(string(out), "current state: Shutdown") {
			return nil
		}
		return fmt.Errorf("simctl shutdown: %w: %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}

// readDisabled returns the labels currently disabled in the device's system
// domain. A label absent from the output is enabled.
func readDisabled(ctx context.Context, set, udid string) (map[string]bool, error) {
	out, err := readLaunchd(ctx, set, udid, "print-disabled", "system")
	if err != nil {
		return nil, err
	}
	return parseDisabled(string(out)), nil
}

// launchdRetryDelays are the pauses between attempts to read a simulator's
// launchd state. Right after a boot, and while a reboot tears the old boot
// session down, launchd_sim refuses spawns for a few seconds
// (LaunchdSimError 124, "Domain is tearing down"); a read that fails that way
// is retried rather than failing the whole command. A var so tests can shorten
// it.
var launchdRetryDelays = []time.Duration{time.Second, 2 * time.Second, 4 * time.Second, 8 * time.Second}

// spawnWaitDelay bounds how long a killed `simctl spawn` may keep its output
// pipe open. When a spawn times out only xcrun is killed; the simctl child it
// started still holds the pipe, and without this bound reading the output
// would never return. A var so tests can shorten it.
var spawnWaitDelay = 5 * time.Second

// launchctlCmd builds a `simctl spawn <udid> launchctl ...` command whose
// output is abandoned spawnWaitDelay after ctx ends.
func launchctlCmd(ctx context.Context, set, udid string, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, "xcrun", simctlArgs(set, append([]string{"spawn", udid, "launchctl"}, args...)...)...)
	cmd.WaitDelay = spawnWaitDelay
	return cmd
}

// readLaunchd runs a read-only launchctl command inside the simulator, each
// attempt bounded by SpawnTimeout. launchd_sim's transient error 124 and an
// attempt that ran out of time (a host so loaded that one read takes minutes)
// are retried, after each of launchdRetryDelays; any other failure is returned
// at once.
func readLaunchd(ctx context.Context, set, udid string, args ...string) ([]byte, error) {
	for attempt := 0; ; attempt++ {
		spawnCtx, cancel := context.WithTimeout(ctx, SpawnTimeout)
		out, err := launchctlCmd(spawnCtx, set, udid, args...).CombinedOutput()
		timedOut := errors.Is(spawnCtx.Err(), context.DeadlineExceeded)
		cancel()
		if err == nil {
			return out, nil
		}
		settling := launchdSettling(err, out) || timedOut
		err = fmt.Errorf("launchctl %s: %w: %s", args[0], err, strings.TrimSpace(string(out)))
		if !settling || attempt == len(launchdRetryDelays) || ctx.Err() != nil {
			return nil, err
		}
		select {
		case <-ctx.Done():
			return nil, err
		case <-time.After(launchdRetryDelays[attempt]):
		}
	}
}

// launchdSettling reports whether a spawn failed with launchd_sim's error 124,
// which it answers while a boot session starts or tears down.
func launchdSettling(err error, out []byte) bool {
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) && exitErr.ExitCode() == 124 {
		return true
	}
	return strings.Contains(string(out), "code=124") || strings.Contains(string(out), "Domain is tearing down")
}

// parseDisabled reads `launchctl print-disabled` lines. Recent launchd prints
// `"com.apple.x" => disabled`; older builds print `=> true`/`=> false`.
func parseDisabled(output string) map[string]bool {
	set := map[string]bool{}
	for _, line := range strings.Split(output, "\n") {
		open := strings.IndexByte(line, '"')
		if open < 0 {
			continue
		}
		rest := line[open+1:]
		closeQ := strings.IndexByte(rest, '"')
		if closeQ < 0 {
			continue
		}
		label := rest[:closeQ]
		arrow := strings.Index(rest[closeQ:], "=>")
		if arrow < 0 {
			continue
		}
		val := strings.TrimSpace(rest[closeQ+arrow+2:])
		if strings.HasPrefix(val, "disabled") || strings.HasPrefix(val, "true") {
			set[label] = true
		}
	}
	return set
}

// SpawnTimeout bounds a single `simctl spawn launchctl` transition. Right
// after a first boot — especially on older Intel hosts — the simulator is
// saturated by data migration and Spotlight indexing, and an individual spawn
// can stall for many minutes. A per-spawn bound turns one stuck spawn into a
// retryable failure instead of letting it consume the whole reconfigure
// budget; the label is retried on a later pass once the device has settled.
// A var, not a const, so SIMSLIM_SPAWN_TIMEOUT can raise it for slow hosts.
var SpawnTimeout = 2 * time.Minute

// applyPasses is how many times applyDelta walks the remaining labels.
// Disables are persistent, so each pass only retries what previous passes
// failed; on a freshly booted device the later passes run against a warm
// launchd and typically finish in seconds per label.
const applyPasses = 3

// spawnWorkers bounds how many `simctl spawn launchctl` transitions run at
// once. Overrides are independent launchd writes, so they parallelize cleanly,
// and a small pool hides most of the per-spawn simctl latency (~4x on an M1)
// without hammering a simulator that is still settling after its first boot.
const spawnWorkers = 8

// liveDisable is the applyDelta action that disables a label and then boots
// the running service out of launchd, so the daemon stops now and cannot
// respawn for the rest of the boot session. `disable` alone only blocks the
// next bootstrap; `bootout` is what removes the live job.
const liveDisable = "bootout"

// bootoutGone is launchctl's exit status when the service to boot out is not
// loaded ("No such process"), which is already the state liveDisable wants.
const bootoutGone = 3

// applyDelta disables then enables the given labels; disableAction is
// "disable" (override only, applied at the next boot) or liveDisable. Each
// transition is its own `simctl spawn launchctl`, run through a pool of
// spawnWorkers so the per-spawn simctl latency overlaps instead of adding up.
// launchctl exits 0 even when it prints the benign "switch to user/foreground"
// note, so a non-zero exit is a real failure; failures are collected and
// retried on later passes rather than aborting the whole profile.
func applyDelta(ctx context.Context, set, udid string, toDisable, toEnable []string, disableAction string, report Reporter) error {
	type transition struct{ action, label string }
	pending := make([]transition, 0, len(toDisable)+len(toEnable))
	for _, l := range toDisable {
		pending = append(pending, transition{disableAction, l})
	}
	for _, l := range toEnable {
		pending = append(pending, transition{"enable", l})
	}
	total := len(pending)
	launchctl := func(verb, label string) ([]byte, error) {
		spawnCtx, cancel := context.WithTimeout(ctx, SpawnTimeout)
		defer cancel()
		return launchctlCmd(spawnCtx, set, udid, verb, "system/"+label).CombinedOutput()
	}
	run := func(action, label string) error {
		verb := action
		if action == liveDisable {
			verb = "disable"
		}
		out, err := launchctl(verb, label)
		if err != nil {
			return fmt.Errorf("%s %s: %w: %s", verb, label, err, strings.TrimSpace(string(out)))
		}
		if action != liveDisable {
			return nil
		}
		out, err = launchctl("bootout", label)
		var exitErr *exec.ExitError
		if err != nil && !(errors.As(err, &exitErr) && exitErr.ExitCode() == bootoutGone) {
			return fmt.Errorf("bootout %s: %w: %s", label, err, strings.TrimSpace(string(out)))
		}
		return nil
	}

	done := 0
	var failures []string
	for pass := 1; pass <= applyPasses && len(pending) > 0; pass++ {
		if pass > 1 {
			report.report(fmt.Sprintf("  retrying %d failed services (pass %d/%d)...",
				len(pending), pass, applyPasses))
			// Give a launchd that refused the spawns (still starting, or
			// briefly unavailable) a moment before asking it again.
			if n := len(launchdRetryDelays); n > 0 {
				select {
				case <-ctx.Done():
				case <-time.After(launchdRetryDelays[min(pass-2, n-1)]):
				}
			}
		}
		type result struct {
			t   transition
			err error
		}
		// Buffered for every transition, so a worker never blocks on the
		// reader and the pool keeps draining even while progress is printed.
		results := make(chan result, len(pending))
		sem := make(chan struct{}, spawnWorkers)
		var wg sync.WaitGroup
		for _, t := range pending {
			if ctx.Err() != nil {
				break
			}
			sem <- struct{}{}
			wg.Add(1)
			go func() {
				defer wg.Done()
				defer func() { <-sem }()
				results <- result{t, run(t.action, t.label)}
			}()
		}
		go func() {
			wg.Wait()
			close(results)
		}()

		var failed []transition
		failures = failures[:0]
		// Reporting happens here, on the one goroutine that owns Reporter.
		for r := range results {
			if r.err != nil {
				failed = append(failed, r.t)
				failures = append(failures, r.err.Error())
				continue
			}
			done++
			if done == total || done%20 == 0 {
				report.report(fmt.Sprintf("  %d/%d services updated", done, total))
			}
		}
		if ctx.Err() != nil {
			// The overall reconfigure budget is exhausted; stop instead of
			// burning through the rest of the labels.
			return fmt.Errorf("%d/%d launchctl transitions incomplete: %w",
				total-done, total, ctx.Err())
		}
		pending = failed
	}
	if len(pending) > 0 {
		return fmt.Errorf("%d/%d launchctl transitions failed after %d passes: %s",
			len(pending), total, applyPasses, strings.Join(failures, "; "))
	}
	return nil
}

func WaitShutdown(ctx context.Context, set, udid string, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		d, err := FindDevice(ctx, udid, set)
		if err != nil {
			return err
		}
		if d.State == "Shutdown" {
			return nil
		}
		time.Sleep(500 * time.Millisecond)
	}
	return fmt.Errorf("timed out waiting for %s to shut down", udid)
}

// runtimeRoot returns the host path of a CoreSimulator runtime's RuntimeRoot.
// Simulator processes see the host file system, so launchctl inside the
// simulator can read job plists by these paths.
func runtimeRoot(ctx context.Context, runtimeID string) (string, error) {
	out, err := exec.CommandContext(ctx, "xcrun", "simctl", "list", "runtimes", "-j").Output()
	if err != nil {
		return "", listError(err)
	}
	return parseRuntimeRoot(out, runtimeID)
}

// unloadJobs disables and unloads many jobs with one `launchctl unload -w`
// spawn per chunk of unloadChunk plists, instead of a disable and a bootout
// spawn per label. The exit status is not trusted: launchctl reports any single
// failure for the whole call, so the caller reads the state back and retries
// what is missing label by label. A chunk that runs out of time ends the
// batch, so a slow host keeps the rest of its budget for that per-label path.
func unloadJobs(ctx context.Context, set, udid string, paths []string) {
	batchJobs(ctx, set, udid, []string{"unload", "-w"}, paths)
}

// loadJobs is the mirror of unloadJobs: one `launchctl load -w` per chunk lifts
// each job's disable override and loads it into the running boot session, in
// whichever domain its plist belongs to. launchctl exits 0 even when a job
// fails to load, so the caller reads the state back here too.
func loadJobs(ctx context.Context, set, udid string, paths []string) {
	batchJobs(ctx, set, udid, []string{"load", "-w"}, paths)
}

func batchJobs(ctx context.Context, set, udid string, verb, paths []string) {
	for start := 0; start < len(paths); start += unloadChunk {
		end := min(start+unloadChunk, len(paths))
		args := simctlArgs(set, slices.Concat([]string{"spawn", udid, "launchctl"}, verb, paths[start:end])...)
		spawnCtx, cancel := context.WithTimeout(ctx, SpawnTimeout)
		_ = exec.CommandContext(spawnCtx, "xcrun", args...).Run()
		expired := spawnCtx.Err() != nil
		cancel()
		if expired {
			return
		}
	}
}

// bootstrapJobs loads each job into the running boot session with its own
// `launchctl bootstrap`, for the few the batch load left behind. launchd
// redirects the system domain to the one the job belongs in, as it does for
// every per-label transition. The exit status is not trusted either (an
// already-loaded job exits 37): the caller reads the state back.
func bootstrapJobs(ctx context.Context, set, udid string, plists map[string]string) {
	labels := make([]string, 0, len(plists))
	for label := range plists {
		labels = append(labels, label)
	}
	sort.Strings(labels)
	for _, label := range labels {
		spawnCtx, cancel := context.WithTimeout(ctx, SpawnTimeout)
		_ = exec.CommandContext(spawnCtx, "xcrun", simctlArgs(set, "spawn", udid,
			"launchctl", "bootstrap", "system", plists[label])...).Run()
		cancel()
	}
}

// loadedLabels returns every label currently loaded in the simulator's launchd.
func loadedLabels(ctx context.Context, set, udid string) (map[string]bool, error) {
	out, err := readLaunchd(ctx, set, udid, "list")
	if err != nil {
		return nil, err
	}
	return parseLaunchctlList(string(out)), nil
}

// CreateDevice creates a simulator of deviceType, a device type name such as
// "iPhone 17 Pro" or its identifier, in the default device set, and returns
// its UDID and runtime. An empty runtime picks the newest available runtime
// that supports the device type. The newest installed runtime may not: one
// bundled for a new device supports only that device. An empty name is the
// device type.
func CreateDevice(ctx context.Context, deviceType, runtime, name string) (udid, runtimeID string, err error) {
	deviceType = strings.TrimSpace(deviceType)
	if deviceType == "" {
		return "", "", fmt.Errorf("name a device type (see `xcrun simctl list devicetypes`)")
	}
	if name == "" {
		name = deviceType
	}
	if name, err = NormalizeSimulatorName(name); err != nil {
		return "", "", err
	}
	runtimeID = runtime
	if runtimeID == "" {
		out, err := exec.CommandContext(ctx, "xcrun", "simctl", "list", "runtimes", "-j").Output()
		if err != nil {
			return "", "", listError(err)
		}
		if runtimeID, err = newestRuntimeFor(out, deviceType); err != nil {
			return "", "", err
		}
	}
	var stderr bytes.Buffer
	cmd := exec.CommandContext(ctx, "xcrun", simctlArgs("", "create", name, deviceType, runtimeID)...)
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return "", "", fmt.Errorf("simctl create: %w: %s", err, strings.TrimSpace(stderr.String()))
	}
	udid = strings.TrimSpace(string(out))
	if len(udid) != 36 {
		return "", "", fmt.Errorf("simctl create returned an invalid UDID %q", udid)
	}
	return udid, runtimeID, nil
}

// newestRuntimeFor picks, from `simctl list runtimes -j`, the newest available
// runtime that lists deviceType among its supported device types.
func newestRuntimeFor(listJSON []byte, deviceType string) (string, error) {
	var list struct {
		Runtimes []struct {
			Identifier     string `json:"identifier"`
			Version        string `json:"version"`
			IsAvailable    bool   `json:"isAvailable"`
			SupportedTypes []struct {
				Name       string `json:"name"`
				Identifier string `json:"identifier"`
			} `json:"supportedDeviceTypes"`
		} `json:"runtimes"`
	}
	if err := json.Unmarshal(listJSON, &list); err != nil {
		return "", fmt.Errorf("parse simctl list runtimes: %w", err)
	}
	best, bestVersion, available := "", "", false
	for _, rt := range list.Runtimes {
		if !rt.IsAvailable {
			continue
		}
		available = true
		for _, t := range rt.SupportedTypes {
			if (strings.EqualFold(t.Name, deviceType) || t.Identifier == deviceType) && (best == "" || versionLess(bestVersion, rt.Version)) {
				best, bestVersion = rt.Identifier, rt.Version
				break
			}
		}
	}
	if !available {
		return "", fmt.Errorf("no simulator runtime is installed; add one in Xcode > Settings > Components")
	}
	if best == "" {
		return "", fmt.Errorf("no installed runtime supports %q; `xcrun simctl list devicetypes` names the device types", deviceType)
	}
	return best, nil
}

// versionLess compares dotted versions such as 18.6 and 27.0.1 numerically.
func versionLess(a, b string) bool {
	pa, pb := strings.Split(a, "."), strings.Split(b, ".")
	for i := 0; i < len(pa) || i < len(pb); i++ {
		var x, y int
		if i < len(pa) {
			x, _ = strconv.Atoi(pa[i])
		}
		if i < len(pb) {
			y, _ = strconv.Atoi(pb[i])
		}
		if x != y {
			return x < y
		}
	}
	return false
}
