package simslim

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

// On a simulator with `simslim auto`, enable starts services for the running boot only: each one's on-demand job
// is unloaded and the runtime's own job loaded in its place, for every client and with no idle stop. The original
// keeps its disable override, so the next boot, or disable, brings the on-demand job back. auto's files never change.

// errAutoSave refuses --save on an auto simulator: a profile file is what `on` applies, not `auto`.
var errAutoSave = errors.New("--save records a profile for `simslim on`; on a simulator with services on demand pass the categories to `simslim auto --except` to keep them running")

// redisableTimeout bounds setting the overrides again after a start that was cancelled or failed.
const redisableTimeout = 2 * time.Minute

// autoLiveState is what a live change on an auto simulator reads first.
type autoLiveState struct {
	jobs     map[string]bool   // auto's replacement jobs
	plists   map[string]string // the runtime's job plist of each named label that has one
	disabled map[string]bool
	loaded   map[string]bool // in any domain
}

func readAutoLive(ctx context.Context, d Device, labels []string) (autoLiveState, error) {
	var s autoLiveState
	st, err := readAutoState(d)
	if err != nil {
		return s, err
	}
	s.jobs = setOf(st.Jobs)
	root, err := runtimeRoot(ctx, d.RuntimeID)
	if err != nil {
		return s, err
	}
	s.plists = launchdJobPlists(ctx, root, labels, readPlistLabel)
	if s.disabled, err = readDisabled(ctx, d.Set, d.UDID); err != nil {
		return s, err
	}
	s.loaded, err = loadedInAnyDomain(ctx, d)
	return s, err
}

// running reports a label whose original job runs in place of its on-demand one. A label the auto settings
// keep enabled has no override and is not auto's to change; one without a job plist has nothing to load.
func (s autoLiveState) running(l string) bool {
	return s.disabled[l] && s.loaded[l] && s.plists[l] != ""
}

// gate is the path of l's on-demand job, if auto replaced l and launchd loads that job on this platform.
func (s autoLiveState) gate(d Device, l string) string {
	if !s.jobs[autoJobPrefix+l] {
		return ""
	}
	return filepath.Join(autoJobsDir(d), autoJobPrefix+l+".plist")
}

// startAutoServices starts labels on a booted auto simulator for this boot and returns the ones running as their
// original jobs. A label whose on-demand job was loaded and whose original does not come up is an error, and its
// on-demand job is loaded again; one that had none and does not load (launchd leaves it out) is in notStarted.
func startAutoServices(ctx context.Context, d Device, labels []string, report Reporter) (running, notStarted []string, err error) {
	s, err := readAutoLive(ctx, d, labels)
	if err != nil {
		return nil, nil, err
	}
	var start []string
	gates := map[string]string{}
	for _, l := range labels {
		switch {
		case s.loaded[l] && (s.running(l) || !s.disabled[l]): // or kept running by auto's settings
			running = append(running, l)
		case s.disabled[l] && s.plists[l] != "":
			start = append(start, l)
			if g := s.gate(d, l); g != "" && s.loaded[autoJobPrefix+l] {
				gates[l] = g
			}
		}
	}
	if len(start) == 0 {
		report.report(fmt.Sprintf("  all %d services were already running", len(running)))
		return running, nil, nil
	}
	report.report(fmt.Sprintf("Starting %d services until the next boot...", len(start)))
	err = swapToOriginals(ctx, d, start, gates, s.plists)
	// launchd bootstraps only an enabled job, so the overrides were lifted: without them set again, the next boot
	// would load each original next to its on-demand job, both claiming the same services.
	rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), redisableTimeout)
	defer cancel()
	if derr := applyDelta(rctx, d.Set, d.UDID, start, nil, "disable", nil); derr != nil {
		err = errors.Join(err, derr)
	}
	after, rerr := readAutoLive(rctx, d, start)
	if rerr != nil {
		return running, nil, errors.Join(err, rerr)
	}
	var enabled, failed []string
	for _, l := range start {
		switch {
		case !after.disabled[l]:
			enabled = append(enabled, l)
		case after.loaded[l]:
			running = append(running, l)
		case gates[l] != "":
			failed = append(failed, l)
		default:
			notStarted = append(notStarted, l)
		}
	}
	if len(enabled) > 0 {
		return running, notStarted, errors.Join(fmt.Errorf("%s lost the disable override, so the next boot would start it next to its on-demand job: run `simslim auto %s` with its settings again before a reboot", strings.Join(enabled, ", "), d.UDID), err)
	}
	if len(failed) > 0 {
		back := map[string]string{}
		for _, l := range failed {
			back[l] = gates[l]
		}
		if gerr := loadGates(rctx, d, back); gerr != nil {
			err = errors.Join(err, gerr)
		}
		return running, notStarted, errors.Join(fmt.Errorf("%d of %d services did not start: %s (left on demand)", len(failed), len(start), strings.Join(failed, ", ")), err)
	}
	return running, notStarted, err
}

// swapToOriginals unloads the on-demand jobs and loads the runtime's jobs, lifting their overrides.
func swapToOriginals(ctx context.Context, d Device, labels []string, gates, plists map[string]string) error {
	if err := unloadGates(ctx, d, gates); err != nil {
		return err
	}
	paths := make([]string, 0, len(labels))
	for _, l := range labels {
		paths = append(paths, plists[l])
	}
	loadJobs(ctx, d.Set, d.UDID, paths)
	disabled, err := readDisabled(ctx, d.Set, d.UDID)
	if err != nil {
		return err
	}
	var toEnable []string
	for _, l := range labels {
		if disabled[l] {
			toEnable = append(toEnable, l)
		}
	}
	if err := applyDelta(ctx, d.Set, d.UDID, nil, toEnable, "disable", nil); err != nil {
		return err
	}
	// A batch load reaches only the user domain; the caller reads back what came up.
	loaded, err := loadedInAnyDomain(ctx, d)
	if err != nil {
		return err
	}
	rest := map[string]string{}
	for _, l := range labels {
		if !loaded[l] {
			rest[l] = plists[l]
		}
	}
	bootstrapJobs(ctx, d.Set, d.UDID, rest)
	return nil
}

// stopAutoServices puts labels running as their original jobs back on demand: each original is stopped, its
// override still set, and its on-demand job loaded again.
func stopAutoServices(ctx context.Context, d Device, labels []string, report Reporter) error {
	s, err := readAutoLive(ctx, d, labels)
	if err != nil {
		return err
	}
	gates, plists := map[string]string{}, map[string]string{}
	for _, l := range labels {
		if g := s.gate(d, l); g != "" {
			gates[l] = g
		}
		if p := s.plists[l]; p != "" {
			plists[l] = p
		}
	}
	report.report(fmt.Sprintf("Putting %d services back on demand...", len(labels)))
	// A batch unload reaches only the user domain; what is left gets a per-label disable and bootout.
	unloadJobs(ctx, d.Set, d.UDID, sortedValues(plists))
	loaded, err := loadedInAnyDomain(ctx, d)
	if err != nil {
		return err
	}
	if err := applyDelta(ctx, d.Set, d.UDID, stillLoaded(labels, loaded), nil, liveDisable, report); err != nil {
		return err
	}
	if err := loadGates(ctx, d, gates); err != nil {
		return err
	}
	if loaded, err = loadedInAnyDomain(ctx, d); err != nil {
		return err
	}
	if still := stillLoaded(labels, loaded); len(still) > 0 {
		return fmt.Errorf("%s did not stop", strings.Join(still, ", "))
	}
	return nil
}

func stillLoaded(labels []string, loaded map[string]bool) []string {
	var out []string
	for _, l := range labels {
		if loaded[l] {
			out = append(out, l)
		}
	}
	return out
}

// loadGates loads on-demand jobs, by label, without -w: that would leave an override for auto's own labels.
func loadGates(ctx context.Context, d Device, gates map[string]string) error {
	if len(gates) == 0 {
		return nil
	}
	batchJobs(ctx, d.Set, d.UDID, []string{"load"}, sortedValues(gates))
	jobs := map[string]string{}
	for l, p := range gates {
		jobs[autoJobPrefix+l] = p
	}
	return bootstrapMissing(ctx, d, jobs)
}

// unloadGates unloads on-demand jobs, by label: a batch unload reaches only the user domain, so what is left
// is booted out of the system domain.
func unloadGates(ctx context.Context, d Device, gates map[string]string) error {
	if len(gates) == 0 {
		return nil
	}
	batchJobs(ctx, d.Set, d.UDID, []string{"unload"}, sortedValues(gates))
	loaded, err := loadedInAnyDomain(ctx, d)
	if err != nil {
		return err
	}
	var left []string
	for l := range gates {
		if loaded[autoJobPrefix+l] {
			left = append(left, l)
		}
	}
	for _, l := range left {
		spawnCtx, cancel := context.WithTimeout(ctx, SpawnTimeout)
		_ = launchctlCmd(spawnCtx, d.Set, d.UDID, "bootout", "system/"+autoJobPrefix+l).Run()
		cancel()
	}
	if len(left) == 0 {
		return nil
	}
	if loaded, err = loadedInAnyDomain(ctx, d); err != nil {
		return err
	}
	for _, l := range left {
		if loaded[autoJobPrefix+l] {
			return fmt.Errorf("launchd did not unload %s", autoJobPrefix+l)
		}
	}
	return nil
}

// backOnDemand puts every service a live enable started back on demand: a replaced label whose original job
// runs while its on-demand job is not loaded. It returns how many there were.
func (s *autoSetup) backOnDemand(ctx context.Context, report Reporter) (int, error) {
	disabled, err := readDisabled(ctx, s.d.Set, s.d.UDID)
	if err != nil {
		return 0, err
	}
	loaded, err := loadedInAnyDomain(ctx, s.d)
	if err != nil {
		return 0, err
	}
	var back []string
	for _, j := range s.state.Jobs {
		if l := strings.TrimPrefix(j, autoJobPrefix); disabled[l] && loaded[l] && !loaded[j] {
			back = append(back, l)
		}
	}
	if len(back) == 0 {
		return 0, nil
	}
	return len(back), stopAutoServices(ctx, s.d, back, report)
}

func sortedValues(m map[string]string) []string {
	out := make([]string, 0, len(m))
	for _, k := range sortedKeys(setOfKeys(m)) {
		out = append(out, m[k])
	}
	return out
}

func setOfKeys(m map[string]string) map[string]bool {
	out := make(map[string]bool, len(m))
	for k := range m {
		out[k] = true
	}
	return out
}

// stopNamedAuto is stopNamed on an auto simulator: what the named categories and labels cover and a live enable
// started goes back on demand, except a label that another category, all of it started the same way, shares.
func stopNamedAuto(ctx context.Context, d Device, out *ServicesOutput, categories, labels []string, report Reporter) error {
	covered := coveredLabels(categories, labels)
	all := map[string]bool{}
	for l := range covered {
		all[l] = true
	}
	for _, c := range Categories {
		if shares := slices.ContainsFunc(c.Labels, func(l string) bool { return covered[l] }); shares && !slices.Contains(categories, c.ID) {
			for _, l := range c.Labels {
				all[l] = true
			}
		}
	}
	s, err := readAutoLive(ctx, d, sortedKeys(all))
	if err != nil {
		return err
	}
	// A label without a job plist never runs as its original, so it says nothing about a category.
	off := map[string]bool{}
	for l := range all {
		off[l] = s.disabled[l] && !s.loaded[l] && s.plists[l] != ""
	}
	kept := enabledNeighbours(categories, labels, off)
	for _, l := range sortedKeys(covered) {
		switch {
		case !s.running(l):
		case kept[l]:
			out.StillEnabled = append(out.StillEnabled, l)
		default:
			out.Labels = append(out.Labels, l)
		}
	}
	if len(out.Labels) == 0 {
		return nil
	}
	return stopAutoServices(ctx, d, out.Labels, report)
}
