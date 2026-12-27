package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/mattn/go-isatty"
	"github.com/mobai-app/simslim"
	cli "github.com/urfave/cli/v3"
)

// version is overwritten at build time via -ldflags "-X main.version=...".
var version = "dev"

func main() {
	if len(os.Args) < 2 {
		usage()
		os.Exit(2)
	}

	switch os.Args[1] {
	case "-v", "--version", "version":
		fmt.Printf("simslim %s\n", version)
		return
	case "-h", "--help", "help":
		usage()
		return
	}

	if runtime.GOOS != "darwin" {
		fatal("simslim only works on macOS (it drives Apple's simulators).")
	}

	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt)
	defer cancel()

	if err := newApp().Run(ctx, os.Args); err != nil {
		fatal(err.Error())
	}
}

func cmdList(ctx context.Context, cmd *cli.Command) error {
	jsonOutput := cmd.Bool("json")
	if cmd.Args().Len() != 0 {
		return fmt.Errorf("list takes no arguments")
	}
	devices, err := simslim.ListDevices(ctx)
	if err != nil {
		return err
	}
	if cmd.Bool("booted") {
		booted := devices[:0]
		for _, d := range devices {
			if d.State == "Booted" {
				booted = append(booted, d)
			}
		}
		devices = booted
	}
	sort.Slice(devices, func(i, j int) bool {
		if devices[i].PlatformName() != devices[j].PlatformName() {
			return devices[i].PlatformName() < devices[j].PlatformName()
		}
		if devices[i].OSVersion != devices[j].OSVersion {
			return devices[i].OSVersion > devices[j].OSVersion
		}
		return devices[i].Name < devices[j].Name
	})
	memoryByUDID := map[string]simslim.Measurement{}
	memoryErrors := map[string]string{}
	if jsonOutput {
		bootedUDIDs := make([]string, 0)
		for _, device := range devices {
			if device.State == "Booted" {
				bootedUDIDs = append(bootedUDIDs, device.UDID)
			}
		}
		memoryByUDID, memoryErrors = simslim.MeasureMany(ctx, bootedUDIDs)
	}
	summaries := make([]simslim.DeviceSummary, 0, len(devices))
	for _, d := range devices {
		managed := len((simslim.Profile{}).DesiredForDevice(d))
		tag := "shutdown"
		summary := simslim.DeviceSummary{Device: d, ManagedTotal: managed}
		if d.State == "Booted" {
			tag = "booted"
			if measurement, ok := memoryByUDID[d.UDID]; ok {
				measured := measurement
				summary.Memory = &measured
			}
			summary.MemoryError = memoryErrors[d.UDID]
			if st, _, err := simslim.ReadStatusForDevice(ctx, d); err == nil {
				tag = fmt.Sprintf("booted · %d/%d slim", st.ManagedDisabled, managed)
				disabled := st.ManagedDisabled
				summary.ManagedDisabled = &disabled
			} else {
				summary.StatusError = err.Error()
			}
		}
		summaries = append(summaries, summary)
		if !jsonOutput {
			line := fmt.Sprintf("%s  %-22s %-14s %s", d.UDID, truncate(d.Name, 22), d.RuntimeName(), tag)
			if d.Set != "" && d.Set != "default" {
				line += "  (" + d.Set + ")"
			}
			fmt.Println(line)
		}
	}
	if jsonOutput {
		return writeJSON(summaries)
	}
	return nil
}

func cmdProfiles(_ context.Context, cmd *cli.Command) error {
	jsonOutput := cmd.Bool("json")
	args := cmd.Args().Slice()
	if len(args) > 1 {
		return fmt.Errorf("profiles takes at most one category ID (see `simslim profiles`)")
	}
	if len(args) == 1 {
		c, ok := simslim.CategoryByID(args[0])
		if !ok {
			return fmt.Errorf("unknown category %q (see `simslim profiles`)", args[0])
		}
		if jsonOutput {
			return writeJSON(c)
		}
		fmt.Printf("%-14s %s\n", c.ID, c.Name)
		fmt.Printf("               %s\n", c.Description)
		fmt.Printf("               %d daemons · ~%d MB idle footprint when enabled\n", len(c.Labels), c.ApproxMemoryMB)
		fmt.Printf("               When disabled: %s\n", c.Downside)
		fmt.Println("\nDaemons:")
		for _, l := range c.Labels {
			if desc := c.ServiceDescriptions[l]; desc != "" {
				fmt.Printf("  %-44s %s\n", l, desc)
			} else {
				fmt.Printf("  %s\n", l)
			}
		}
		for _, service := range c.AlwaysEnabled {
			fmt.Printf("  %-44s Always on — %s\n", service.Label, service.Reason)
		}
		return nil
	}
	if jsonOutput {
		return writeJSON(simslim.Categories)
	}
	for _, c := range simslim.Categories {
		fmt.Printf("%-14s %s\n", c.ID, c.Name)
		fmt.Printf("               %d daemons · ~%d MB idle footprint when enabled\n", len(c.Labels), c.ApproxMemoryMB)
		fmt.Printf("               When disabled: %s\n", c.Downside)
		for _, service := range c.AlwaysEnabled {
			fmt.Printf("               Always on: %s — %s\n", service.Label, service.Reason)
		}
	}
	fmt.Printf("\n%d daemons across %d categories. Core workflow and deadlock-prone daemons are never disabled.\n",
		len(simslim.SlimmableSet()), len(simslim.Categories))
	fmt.Println("Memory estimates are iOS 26.5 clean-boot measurements; they vary by runtime and workload and are not additive.")
	return nil
}

func cmdNewProfile(_ context.Context, cmd *cli.Command) error {
	args := cmd.Args().Slice()
	if len(args) > 1 {
		return fmt.Errorf("profile takes an optional output path")
	}
	var dest string
	if len(args) == 1 {
		dest = args[0]
	}

	intoDir := false
	if dest != "" {
		if info, err := os.Stat(dest); err == nil {
			if info.IsDir() {
				intoDir = true
			} else {
				return fmt.Errorf("refusing to overwrite %s", dest)
			}
		}
	}
	if !stdinIsTerminal() {
		return fmt.Errorf("profile is interactive; run it in a terminal")
	}

	sp, err := runProfileWizard(os.Stdin, os.Stderr, enterRawMode)
	if err != nil {
		if errors.Is(err, errWizardCancelled) {
			fmt.Fprintln(os.Stderr, "Cancelled; no profile written.")
			return nil
		}
		return err
	}
	data, err := simslim.MarshalProfile(sp)
	if err != nil {
		return err
	}
	fmt.Fprintf(os.Stderr, "Keeping %d feature(s) fully enabled and %d individual daemon(s); slimming the rest.\n", len(sp.Except), len(sp.Keep))

	path := dest
	if intoDir {
		path = filepath.Join(dest, simslim.ProfileFileName(sp.Name))
	}
	if path == "" {
		_, err = os.Stdout.Write(data)
		return err
	}

	if intoDir {
		if _, err := os.Stat(path); err == nil {
			os.Stdout.Write(data)
			return fmt.Errorf("%s already exists; printed the profile above instead of overwriting it", path)
		}
	}
	if err := os.WriteFile(path, data, 0o644); err != nil {
		return fmt.Errorf("write %s: %w", path, err)
	}
	fmt.Fprintf(os.Stderr, "Wrote %s. Apply it with `simslim on <udid> --profile %s`.\n", path, path)
	return nil
}

func cmdStatus(ctx context.Context, cmd *cli.Command) error {
	jsonOutput := cmd.Bool("json")
	showDropped := cmd.Bool("dropped")
	udid, err := oneUDID(cmd.Args().Slice())
	if err != nil {
		return err
	}
	st, disabled, err := simslim.ReadStatus(ctx, udid)
	if err != nil {
		return err
	}
	verdict := "stock"
	switch {
	case st.ManagedDisabled == st.ManagedTotal:
		verdict = "slim"
	case st.ManagedDisabled > 0:
		verdict = "partially slim"
	}
	var dropped []simslim.DroppedCategory
	if showDropped {
		dropped = simslim.DroppedCategories(disabled)
	}
	if jsonOutput {
		return writeJSON(simslim.StatusOutput{Status: st, Verdict: verdict, Dropped: dropped})
	}
	fmt.Printf("%s: %d/%d managed launchd labels disabled (%s)\n", udid, st.ManagedDisabled, st.ManagedTotal, verdict)
	if st.Auto {
		fmt.Println("  Services start on demand (`simslim auto`): an installed app that needs a slimmed service starts it.")
	}
	if st.ManagedDisabled > 0 && !st.Persistent {
		fmt.Println("  This runtime cannot persist launchd overrides: the state reverts to stock at the next reboot.")
	}
	if showDropped {
		if len(dropped) == 0 {
			fmt.Println("  Nothing dropped; every managed launchd label is enabled.")
		}
		for _, c := range dropped {
			fmt.Printf("  %-14s %s — %s\n", c.ID, c.Name, c.Downside)
			for _, l := range c.Labels {
				fmt.Printf("    %s\n", l)
			}
		}
	}
	return nil
}

func cmdVerify(ctx context.Context, cmd *cli.Command) error {
	jsonOutput := cmd.Bool("json")
	udid, err := oneUDID(cmd.Args().Slice())
	if err != nil {
		return err
	}
	p, err := simslim.BuildProfile(cmd.String("profile"), cmd.String("except"), cmd.String("keep"))
	if err != nil {
		return err
	}
	r, err := simslim.VerifyProfile(ctx, udid, p)
	if err != nil {
		return err
	}
	if jsonOutput {
		if err := writeJSON(r); err != nil {
			return err
		}
	} else if r.OK {
		fmt.Printf("%s matches the profile: all expected disable overrides are applied.\n", udid)
	} else {
		fmt.Printf("%s does not match the profile (%d missing, %d extra):\n", udid, len(r.Missing), len(r.Extra))
		for _, l := range r.Missing {
			fmt.Printf("  missing %s (should be disabled, is enabled)\n", l)
		}
		for _, l := range r.Extra {
			fmt.Printf("  extra   %s (disabled beyond the profile)\n", l)
		}
		fmt.Println("Re-run `simslim on` with the same profile to repair.")
	}
	if !r.OK {
		os.Exit(1)
	}
	return nil
}

func cmdDoctor(ctx context.Context, cmd *cli.Command) error {
	jsonOutput := cmd.Bool("json")
	if cmd.Bool("list") {
		if cmd.Args().Len() != 0 {
			return fmt.Errorf("doctor --list takes no arguments")
		}
		if jsonOutput {
			return writeJSON(simslim.Features)
		}
		for _, f := range simslim.Features {
			fmt.Printf("%-16s %-38s %s\n", f.ID, f.Name, strings.Join(f.Labels, ", "))
		}
		return nil
	}

	udid, err := oneUDID(cmd.Args().Slice())
	if err != nil {
		return err
	}
	features, err := simslim.ResolveFeatures(simslim.SplitList(cmd.String("requires")))
	if err != nil {
		return err
	}
	if len(features) == 0 {
		return fmt.Errorf("doctor needs at least one feature via --requires (see `simslim doctor --list`)")
	}

	_, disabled, err := simslim.ReadStatus(ctx, udid)
	if err != nil {
		return err
	}
	report := simslim.DiagnoseFeatures(features, disabled)
	report.UDID = udid

	if jsonOutput {
		if err := writeJSON(report); err != nil {
			return err
		}
	} else {
		broken := 0
		for _, f := range report.Features {
			if !f.OK {
				broken++
			}
		}
		fmt.Printf("%s: %d/%d required features OK\n", udid, len(report.Features)-broken, len(report.Features))
		for _, f := range report.Features {
			if f.OK {
				fmt.Printf("  ok    %s\n", f.ID)
			} else {
				fmt.Printf("  BROKEN %s — %s disabled\n", f.ID, strings.Join(f.Disabled, ", "))
			}
		}
	}
	if !report.OK {
		os.Exit(1)
	}
	return nil
}

func cmdMeasure(ctx context.Context, cmd *cli.Command) error {
	jsonOutput := cmd.Bool("json")
	udid, err := oneUDID(cmd.Args().Slice())
	if err != nil {
		return err
	}
	m, err := simslim.Measure(ctx, udid)
	if err != nil {
		return err
	}
	if jsonOutput {
		return writeJSON(m)
	}
	fmt.Printf("%s: %d processes, %s memory footprint (phys_footprint)\n", udid, m.Processes, humanBytes(m.Bytes))
	if m.DyldCacheMissing {
		fmt.Fprint(os.Stderr, dyldCacheWarning(m.RuntimeID))
	} else if m.SharedCacheUnshared {
		fmt.Fprintln(os.Stderr, "warning: this simulator's processes do not share the dyld cache (__DATA_CONST); memory is ~4x higher than normal. If you just built the dyld cache, reboot the simulator. Otherwise this is a host macOS issue, not slimming: https://github.com/MobAI-App/simslim/issues/73")
	}
	return nil
}

func cmdTop(ctx context.Context, cmd *cli.Command) error {
	args := cmd.Args().Slice()
	if len(args) > 1 {
		return fmt.Errorf("top takes at most one simulator UDID")
	}
	var udid string
	if len(args) == 1 {
		udid = args[0]
	}

	// --json and piped output are one-shot; the live TUI needs a real terminal.
	if cmd.Bool("json") {
		if udid != "" {
			procs, err := simslim.MeasureProcesses(ctx, udid)
			if err != nil {
				return err
			}
			out := simslim.TopProcesses{UDID: udid, Name: deviceName(ctx, udid), Processes: procs}
			for _, p := range procs {
				out.TotalBytes += p.Bytes
			}
			return writeJSON(out)
		}
		out, err := simslim.FleetSnapshot(ctx, true)
		if err != nil {
			return err
		}
		return writeJSON(out)
	}

	if !isTerminal(os.Stdout) {
		if udid != "" {
			procs, err := simslim.MeasureProcesses(ctx, udid)
			if err != nil {
				return err
			}
			fmt.Print(staticProcs(simslim.TopProcesses{UDID: udid, Name: deviceName(ctx, udid), Processes: procs}))
			return nil
		}
		out, err := simslim.FleetSnapshot(ctx, false)
		if err != nil {
			return err
		}
		fmt.Print(staticFleet(out))
		return nil
	}

	return runTopTUI(ctx, udid, deviceName(ctx, udid))
}

// deviceName resolves a friendly name for a UDID, falling back to empty on error
// so the caller can degrade to the short UDID.
func deviceName(ctx context.Context, udid string) string {
	if udid == "" {
		return ""
	}
	if d, err := simslim.FindDevice(ctx, udid, ""); err == nil {
		return d.Name
	}
	return ""
}

// isTerminal reports whether f is an interactive terminal, so `top` can fall
// back to a one-shot dump when piped, redirected, or run under a non-tty like
// /dev/null (which is a character device but not a terminal).
func isTerminal(f *os.File) bool {
	return isatty.IsTerminal(f.Fd()) || isatty.IsCygwinTerminal(f.Fd())
}

func cmdSize(ctx context.Context, cmd *cli.Command) error {
	jsonOutput := cmd.Bool("json")
	udid, err := oneUDID(cmd.Args().Slice())
	if err != nil {
		return err
	}
	tctx, cancel := context.WithTimeout(ctx, simslim.BootTimeout)
	defer cancel()
	measurement, err := simslim.DeviceDiskUsage(tctx, udid)
	if err != nil {
		return err
	}
	if jsonOutput {
		return writeJSON(measurement)
	}
	fmt.Printf("%s: %s on disk\n", udid, humanBytes(measurement.Bytes))
	return nil
}

func cmdDiskCategories(_ context.Context, cmd *cli.Command) error {
	jsonOutput := cmd.Bool("json")
	if cmd.Args().Len() != 0 {
		return fmt.Errorf("disk-categories takes no arguments")
	}
	if jsonOutput {
		return writeJSON(simslim.DiskCleanupCategories)
	}
	for _, category := range simslim.DiskCleanupCategories {
		availability := "cleanable"
		if !category.CanClean {
			availability = "measured only"
		}
		fmt.Printf("%-22s %-28s %s · %s\n", category.ID, category.Name, category.Risk, availability)
		fmt.Printf("                       %s\n", category.Downside)
	}
	return nil
}

func cmdDiskPlan(ctx context.Context, cmd *cli.Command) error {
	jsonOutput := cmd.Bool("json")
	udid, err := oneUDID(cmd.Args().Slice())
	if err != nil {
		return err
	}
	tctx, cancel := context.WithTimeout(ctx, simslim.BootTimeout)
	defer cancel()
	plan, err := simslim.PlanDiskCleanup(tctx, udid)
	if err != nil {
		return err
	}
	if jsonOutput {
		return writeJSON(plan)
	}
	fmt.Printf("%s: %s currently cleanable\n", udid, humanBytes(plan.CleanableBytes))
	for _, category := range plan.Categories {
		availability := ""
		if !category.CanClean {
			availability = " (iOS-managed; measured only)"
		}
		fmt.Printf("  %-22s %8s%s\n", category.ID, humanBytes(category.Bytes), availability)
	}
	if len(plan.Storage) > 0 {
		fmt.Println("  Stored data (read only)")
		for _, storage := range plan.Storage {
			fmt.Printf("    %-20s %8s\n", storage.ID, humanBytes(storage.Bytes))
		}
	}
	return nil
}

func cmdDiskClean(ctx context.Context, cmd *cli.Command) error {
	jsonOutput := cmd.Bool("json")
	udid, err := oneUDID(cmd.Args().Slice())
	if err != nil {
		return err
	}
	if !cmd.Bool("confirm") {
		return fmt.Errorf("disk-clean permanently deletes data; pass --confirm after reviewing `simslim disk-plan %s`", udid)
	}
	categoryIDs := simslim.SplitList(cmd.String("categories"))
	if _, err := simslim.ValidateDiskCleanupSelection(categoryIDs); err != nil {
		return err
	}
	tctx, cancel := context.WithTimeout(ctx, simslim.BootTimeout)
	defer cancel()
	result, err := simslim.CleanDeviceDisk(tctx, udid, categoryIDs, cmd.Bool("preserve-boot-state"))
	if err != nil {
		return err
	}
	if jsonOutput {
		return writeJSON(result)
	}
	fmt.Printf("Cleaned %s and reclaimed %s. Generated contents stay deleted; on-demand assets may download again when needed.\n", udid, humanBytes(result.ReclaimedBytes))
	return nil
}

func cmdCreate(ctx context.Context, cmd *cli.Command) error {
	jsonOutput := cmd.Bool("json")
	args := cmd.Args().Slice()
	if len(args) != 1 {
		return fmt.Errorf("create expects one device type, such as \"iPhone 17 Pro\" (see `xcrun simctl list devicetypes`)")
	}
	tctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	udid, runtimeID, err := simslim.CreateDevice(tctx, args[0], cmd.String("runtime"), cmd.String("name"))
	if err != nil {
		return err
	}
	name := cmd.String("name")
	if name == "" {
		name = strings.TrimSpace(args[0])
	}
	result := simslim.SimulatorMutationOutput{Action: "create", UDID: udid, Name: name, Runtime: runtimeID}
	if jsonOutput {
		return writeJSON(result)
	}
	fmt.Printf("Created %q (%s) on %s.\n", name, udid, runtimeID)
	return nil
}

func cmdClone(ctx context.Context, cmd *cli.Command) error {
	jsonOutput := cmd.Bool("json")
	args := cmd.Args().Slice()
	if len(args) != 2 {
		return fmt.Errorf("clone expects a simulator UDID and a new name")
	}
	name, err := simslim.NormalizeSimulatorName(args[1])
	if err != nil {
		return err
	}

	tctx, cancel := context.WithTimeout(ctx, simslim.CloneOperationTimeout())
	defer cancel()
	newUDID, err := simslim.CloneDevice(tctx, args[0], name)
	if err != nil {
		return err
	}
	result := simslim.SimulatorMutationOutput{Action: "clone", UDID: newUDID, Name: name, SourceUDID: args[0]}
	if jsonOutput {
		return writeJSON(result)
	}
	fmt.Printf("Cloned %s as %q (%s).\n", args[0], name, newUDID)
	return nil
}

func cmdRepairClone(ctx context.Context, cmd *cli.Command) error {
	jsonOutput := cmd.Bool("json")
	args := cmd.Args().Slice()
	if len(args) != 2 {
		return fmt.Errorf("repair-clone expects the source UDID and cloned simulator UDID")
	}

	tctx, cancel := context.WithTimeout(ctx, simslim.CloneOperationTimeout())
	defer cancel()
	if err := simslim.RepairClonedDevice(tctx, args[0], args[1]); err != nil {
		return err
	}
	result := simslim.SimulatorMutationOutput{
		Action:     "repair-clone",
		UDID:       args[1],
		SourceUDID: args[0],
	}
	if jsonOutput {
		return writeJSON(result)
	}
	fmt.Printf(
		"Repaired clone %s and verified no links or open files into specified source %s.\n",
		args[1],
		args[0],
	)
	return nil
}

func cmdRename(ctx context.Context, cmd *cli.Command) error {
	jsonOutput := cmd.Bool("json")
	args := cmd.Args().Slice()
	if len(args) != 2 {
		return fmt.Errorf("rename expects a simulator UDID and a new name")
	}
	name, err := simslim.NormalizeSimulatorName(args[1])
	if err != nil {
		return err
	}

	tctx, cancel := context.WithTimeout(ctx, simslim.ShutdownTimeout)
	defer cancel()
	if err := simslim.RenameDevice(tctx, args[0], name); err != nil {
		return err
	}
	result := simslim.SimulatorMutationOutput{Action: "rename", UDID: args[0], Name: name}
	if jsonOutput {
		return writeJSON(result)
	}
	fmt.Printf("Renamed %s to %q.\n", args[0], name)
	return nil
}

func cmdErase(ctx context.Context, cmd *cli.Command) error {
	jsonOutput := cmd.Bool("json")
	udid, err := oneUDID(cmd.Args().Slice())
	if err != nil {
		return err
	}

	tctx, cancel := context.WithTimeout(ctx, simslim.BootTimeout)
	defer cancel()
	if err := simslim.EraseDevice(tctx, udid); err != nil {
		return err
	}
	result := simslim.SimulatorMutationOutput{Action: "erase", UDID: udid}
	if jsonOutput {
		return writeJSON(result)
	}
	fmt.Printf("Erased simulator %s.\n", udid)
	return nil
}

func cmdDelete(ctx context.Context, cmd *cli.Command) error {
	jsonOutput := cmd.Bool("json")
	udid, err := oneUDID(cmd.Args().Slice())
	if err != nil {
		return err
	}

	tctx, cancel := context.WithTimeout(ctx, simslim.BootTimeout)
	defer cancel()
	if err := simslim.DeleteDevice(tctx, udid); err != nil {
		return err
	}
	result := simslim.SimulatorMutationOutput{Action: "delete", UDID: udid}
	if jsonOutput {
		return writeJSON(result)
	}
	fmt.Printf("Deleted simulator %s.\n", udid)
	return nil
}

func cmdBoot(ctx context.Context, cmd *cli.Command) error {
	jsonOutput := cmd.Bool("json")
	udid, err := oneUDID(cmd.Args().Slice())
	if err != nil {
		return err
	}

	// Resolve the exact device first so a simctl alias such as "all" can never
	// enter the boot path, consistent with erase/delete.
	device, err := simslim.FindDevice(ctx, udid, "")
	if err != nil {
		return err
	}
	result := simslim.SimulatorMutationOutput{Action: "boot", UDID: udid}
	if device.State == "Booted" {
		if jsonOutput {
			return writeJSON(result)
		}
		fmt.Printf("Simulator %s is already booted.\n", udid)
		return nil
	}

	// Booting and waiting for services can take ~a minute; keep an interactive
	// caller informed. Suppressed under --json so machine consumers that read a
	// combined stdout/stderr stream get clean JSON.
	if !jsonOutput {
		warnMissingDyldCache(ctx, device)
		fmt.Fprintf(os.Stderr, "Booting %s...\n", udid)
	}
	tctx, cancel := context.WithTimeout(ctx, simslim.BootTimeout)
	defer cancel()
	if err := simslim.BootAndWait(tctx, device.Set, udid); err != nil {
		return err
	}
	if jsonOutput {
		return writeJSON(result)
	}
	fmt.Printf("Booted %s.\n", udid)
	return nil
}

func cmdShutdown(ctx context.Context, cmd *cli.Command) error {
	jsonOutput := cmd.Bool("json")
	udid, err := oneUDID(cmd.Args().Slice())
	if err != nil {
		return err
	}

	// Resolve the exact device first so a simctl alias such as "all" can never
	// enter the shutdown path, consistent with erase/delete.
	device, err := simslim.FindDevice(ctx, udid, "")
	if err != nil {
		return err
	}
	result := simslim.SimulatorMutationOutput{Action: "shutdown", UDID: udid}
	if device.State != "Booted" {
		if jsonOutput {
			return writeJSON(result)
		}
		fmt.Printf("Simulator %s is already shut down.\n", udid)
		return nil
	}

	tctx, cancel := context.WithTimeout(ctx, simslim.ShutdownTimeout)
	defer cancel()
	if err := simslim.Shutdown(tctx, device.Set, udid); err != nil {
		return err
	}
	if err := simslim.WaitShutdown(tctx, device.Set, udid, simslim.ShutdownTimeout); err != nil {
		return err
	}
	if jsonOutput {
		return writeJSON(result)
	}
	fmt.Printf("Shut down %s.\n", udid)
	return nil
}

func cmdOn(ctx context.Context, cmd *cli.Command) error {
	preserveBootState := cmd.Bool("preserve-boot-state")
	noReboot := cmd.Bool("no-reboot")
	noBoot := cmd.Bool("no-boot")
	if noBoot && (noReboot || preserveBootState) {
		return fmt.Errorf("--no-boot cannot be combined with --no-reboot or --preserve-boot-state: it never boots the simulator")
	}
	if noReboot && preserveBootState {
		return fmt.Errorf("--no-reboot cannot be combined with --preserve-boot-state: shutting the simulator down discards a no-reboot slim")
	}
	udid, err := oneUDID(cmd.Args().Slice())
	if err != nil {
		return err
	}

	p, err := simslim.BuildProfile(cmd.String("profile"), cmd.String("except"), cmd.String("keep"))
	if err != nil {
		return err
	}
	// Resolve once: this pins the device's set (routing every simctl call below,
	// including a parallel-testing clone), fails fast on an unknown UDID, and
	// tells us whether to restore a shutdown state afterward.
	device, err := simslim.FindDevice(ctx, udid, "")
	if err != nil {
		return err
	}
	report := simslim.Reporter(func(msg string) { fmt.Fprintln(os.Stderr, msg) })
	warnMissingDyldCache(ctx, device)
	tctx, cancel := context.WithTimeout(ctx, simslim.BootTimeout)
	defer cancel()
	if noReboot {
		return onNoReboot(tctx, device, p, report)
	}
	if noBoot {
		return onNoBoot(tctx, device, p, report)
	}
	startedShutdown := device.State == "Shutdown"
	originallyShutdown := preserveBootState && startedShutdown

	if startedShutdown {
		fmt.Fprintf(os.Stderr, "Slimming %s: disabling %d background services while it is off, then booting it slim.\n", udid, len(p.DesiredForDevice(device)))
	} else {
		fmt.Fprintf(os.Stderr, "Slimming %s: disabling %d background services. The simulator will reboot to apply the changes.\n", udid, len(p.DesiredForDevice(device)))
	}
	changed, operationErr := simslim.EnableSlim(tctx, device.Set, udid, p, report)
	if originallyShutdown {
		shutdownErr := returnToShutdown(ctx, device.Set, udid)
		if operationErr != nil && shutdownErr != nil {
			return fmt.Errorf("%v; additionally could not restore original shutdown state: %w", operationErr, shutdownErr)
		}
		if shutdownErr != nil {
			return shutdownErr
		}
	}
	if operationErr != nil {
		return operationErr
	}
	if changed {
		switch {
		case originallyShutdown:
			fmt.Println("Done. Simulator reconfigured slim and returned to shutdown.")
		case startedShutdown:
			fmt.Println("Done. Simulator reconfigured slim and booted.")
		default:
			fmt.Println("Done. Simulator reconfigured and rebooted slim.")
		}
	} else {
		if originallyShutdown {
			fmt.Println("Already slim. Original shutdown state restored.")
		} else {
			fmt.Println("Already slim. Nothing to change.")
		}
	}
	return nil
}

// onNoBoot is `on --no-boot`: store the profile in a shut-down simulator and
// leave it off, for a tool that does its own boot.
func onNoBoot(ctx context.Context, device simslim.Device, p simslim.Profile, report simslim.Reporter) error {
	changed, err := simslim.EnableSlimNoBoot(ctx, device.Set, device.UDID, p, report)
	if err != nil {
		return err
	}
	if changed {
		fmt.Println("Done. The simulator is still shut down; its next boot comes up slim. `simslim verify` confirms it once booted.")
	} else {
		fmt.Println("Already configured. The simulator is still shut down.")
	}
	return nil
}

// onNoReboot is `on --no-reboot`: stop the profile's daemons now, no reboot.
// The closing line says what the next boot brings, since on iOS < 18.5 the
// state is gone after a reboot and someone will otherwise report that as a bug.
func onNoReboot(ctx context.Context, device simslim.Device, p simslim.Profile, report simslim.Reporter) error {
	fmt.Fprintf(os.Stderr, "Slimming %s for this boot session: stopping %d background services without a reboot.\n", device.UDID, len(p.DesiredForDevice(device)))
	changed, err := simslim.EnableSlimNoReboot(ctx, device.Set, device.UDID, p, report)
	if err != nil {
		return err
	}
	if changed {
		fmt.Println("Done. Simulator slimmed for this boot session without a reboot.")
	} else {
		fmt.Println("Already slim. Confirmed every profiled daemon is stopped for this boot session.")
	}
	if device.SupportsPersistentOverrides() {
		fmt.Println("The disable overrides are also stored, so the next boot should come up slim; `simslim verify` after a reboot confirms it.")
	} else {
		fmt.Printf("%s cannot persist overrides: the simulator returns to stock at its next boot, so re-run this command after every boot.\n", device.RuntimeName())
	}
	return nil
}

// cmdWatch slims every simulator until Ctrl-C: a shut-down one before it boots,
// by writing its launchd overrides, and every one no-reboot as it boots. It is
// also the hook for xcodebuild parallel-testing clones, which are created stock
// and deleted per run: point --set at the parallel-testing device set and run
// this alongside the test invocation.
func cmdWatch(ctx context.Context, cmd *cli.Command) error {
	p, err := simslim.BuildProfile(cmd.String("profile"), cmd.String("except"), cmd.String("keep"))
	if err != nil {
		return err
	}
	if cmd.Bool("json") {
		var mu sync.Mutex
		encoder := json.NewEncoder(os.Stdout)
		events := func(e simslim.WatchEvent) {
			mu.Lock()
			defer mu.Unlock()
			_ = encoder.Encode(e)
		}
		return simslim.WatchWithEvents(ctx, p, cmd.Duration("interval"), nil, events)
	}
	report := simslim.Reporter(func(msg string) { fmt.Fprintln(os.Stderr, msg) })
	sets := append([]string{"default", "testing"}, simslim.ExtraDeviceSetTokens()...)
	fmt.Fprintf(os.Stderr, "Watching device sets [%s]; slimming each simulator before it boots where its runtime allows, and no-reboot as it boots. Ctrl-C to stop.\n", strings.Join(sets, ", "))
	return simslim.Watch(ctx, p, cmd.Duration("interval"), report)
}

func cmdOff(ctx context.Context, cmd *cli.Command) error {
	preserveBootState := cmd.Bool("preserve-boot-state")
	udid, err := oneUDID(cmd.Args().Slice())
	if err != nil {
		return err
	}
	device, err := simslim.FindDevice(ctx, udid, "")
	if err != nil {
		return err
	}
	startedShutdown := device.State == "Shutdown"
	originallyShutdown := preserveBootState && startedShutdown
	if startedShutdown {
		fmt.Fprintf(os.Stderr, "Restoring %s to stock while it is off, then booting it.\n", udid)
	} else {
		fmt.Fprintf(os.Stderr, "Restoring %s to stock. The simulator will reboot to apply the changes.\n", udid)
	}
	report := simslim.Reporter(func(msg string) { fmt.Fprintln(os.Stderr, msg) })
	tctx, cancel := context.WithTimeout(ctx, simslim.BootTimeout)
	defer cancel()
	changed, operationErr := simslim.DisableSlim(tctx, device.Set, udid, report)
	if originallyShutdown {
		shutdownErr := returnToShutdown(ctx, device.Set, udid)
		if operationErr != nil && shutdownErr != nil {
			return fmt.Errorf("%v; additionally could not restore original shutdown state: %w", operationErr, shutdownErr)
		}
		if shutdownErr != nil {
			return shutdownErr
		}
	}
	if operationErr != nil {
		return operationErr
	}
	if changed {
		switch {
		case originallyShutdown:
			fmt.Println("Done. All daemons re-enabled and simulator returned to shutdown.")
		case startedShutdown:
			fmt.Println("Done. All daemons re-enabled and simulator booted.")
		default:
			fmt.Println("Done. All daemons re-enabled and simulator rebooted.")
		}
	} else {
		if originallyShutdown {
			fmt.Println("Already stock. Original shutdown state restored.")
		} else {
			fmt.Println("Already stock. Nothing to change.")
		}
	}
	return nil
}

// cmdEnable re-enables categories or daemons on a booted simulator without a
// reboot; --save also records them in a profile file.
func cmdEnable(ctx context.Context, cmd *cli.Command) error {
	jsonOutput := cmd.Bool("json")
	udid, ids, err := udidAndIDs(cmd.Args().Slice())
	if err != nil {
		return err
	}
	tctx, cancel := context.WithTimeout(ctx, simslim.BootTimeout)
	defer cancel()
	out, err := simslim.EnableServices(tctx, udid, ids, cmd.String("save"), progress(jsonOutput))
	if err != nil {
		return err
	}
	if jsonOutput {
		return writeJSON(out)
	}
	if out.Auto {
		fmt.Printf("%d services run on %s for every client until the next boot; `simslim disable` puts them back on demand sooner.\n", len(out.Labels), udid)
		if len(out.NotStarted) > 0 {
			fmt.Printf("  launchd does not load %d of them on this simulator: %s\n", len(out.NotStarted), strings.Join(out.NotStarted, ", "))
		}
		return nil
	}
	if out.Live {
		fmt.Printf("Enabled %d services on %s without a reboot.\n", len(out.Labels), udid)
	}
	if len(out.NotStarted) > 0 {
		fmt.Printf("  launchd starts %d of them at the next boot, not in this one: %s\n", len(out.NotStarted), strings.Join(out.NotStarted, ", "))
	}
	printSaved(out)
	return nil
}

// cmdDisable is the inverse of enable: it stops categories or daemons on a
// booted simulator now, without a reboot; --save also removes them from a
// profile file.
func cmdDisable(ctx context.Context, cmd *cli.Command) error {
	jsonOutput := cmd.Bool("json")
	udid, ids, err := udidAndIDs(cmd.Args().Slice())
	if err != nil {
		return err
	}
	tctx, cancel := context.WithTimeout(ctx, simslim.BootTimeout)
	defer cancel()
	out, err := simslim.DisableServices(tctx, udid, ids, cmd.String("save"), progress(jsonOutput))
	if err != nil {
		return err
	}
	if jsonOutput {
		return writeJSON(out)
	}
	if out.Auto {
		if len(out.Labels) == 0 {
			fmt.Printf("Nothing to put back on demand on %s.\n", udid)
		} else {
			fmt.Printf("%d services on %s start on demand again.\n", len(out.Labels), udid)
		}
		if len(out.StillEnabled) > 0 {
			fmt.Printf("  %d keep running for another category enabled the same way: %s\n", len(out.StillEnabled), strings.Join(out.StillEnabled, ", "))
		}
		return nil
	}
	switch {
	case !out.Live:
	case len(out.Labels) == 0:
		fmt.Printf("Nothing to stop on %s.\n", udid)
	default:
		fmt.Printf("Stopped %d services on %s without a reboot.\n", len(out.Labels), udid)
	}
	if len(out.StillEnabled) > 0 {
		fmt.Printf("  %d stay enabled for another fully enabled category or the platform: %s\n", len(out.StillEnabled), strings.Join(out.StillEnabled, ", "))
	}
	printSaved(out)
	return nil
}

// printSaved closes enable and disable with what persists: the saved profile,
// or a reminder that the next `on` or `watch` pass applies its profile again.
func printSaved(out simslim.ServicesOutput) {
	switch {
	case out.Saved == "":
		fmt.Println("This lasts until the next `on` or `watch` pass; pass --save <profile.json> to keep it in a profile.")
	case out.Live:
		fmt.Printf("Saved to %s. Apply it later with `simslim on %s --profile %s`.\n", out.Saved, out.UDID, out.Saved)
	default:
		fmt.Printf("Saved to %s; nothing was applied, the simulator is not booted. Apply it with `simslim on %s --profile %s`.\n", out.Saved, out.UDID, out.Saved)
	}
}

// udidAndIDs reads `<udid> [ids...]`, where each ID argument may itself be a
// comma-separated list, as in `simslim enable <udid> icloud,photos`. The
// library says when the IDs are missing.
func udidAndIDs(args []string) (string, []string, error) {
	if len(args) == 0 {
		return "", nil, fmt.Errorf("expected a simulator UDID (see `simslim list`), then category IDs or launchd labels (see `simslim profiles`)")
	}
	var ids []string
	for _, arg := range args[1:] {
		ids = append(ids, simslim.SplitList(arg)...)
	}
	return args[0], ids, nil
}

// progress reports to stderr, except under --json, where consumers reading a
// combined stream must get clean JSON.
func progress(jsonOutput bool) simslim.Reporter {
	if jsonOutput {
		return nil
	}
	return func(msg string) { fmt.Fprintln(os.Stderr, msg) }
}

func returnToShutdown(ctx context.Context, set, udid string) error {
	shutdownCtx, cancel := context.WithTimeout(ctx, simslim.ShutdownTimeout)
	defer cancel()
	if err := simslim.Shutdown(shutdownCtx, set, udid); err != nil {
		return fmt.Errorf("restore original shutdown state: %w", err)
	}
	if err := simslim.WaitShutdown(shutdownCtx, set, udid, simslim.ShutdownTimeout); err != nil {
		return fmt.Errorf("restore original shutdown state: %w", err)
	}
	return nil
}

func oneUDID(args []string) (string, error) {
	if len(args) != 1 {
		return "", fmt.Errorf("expected exactly one simulator UDID (see `simslim list`)")
	}
	return args[0], nil
}

func truncate(s string, n int) string {
	runes := []rune(s)
	if len(runes) <= n {
		return s
	}
	if n <= 1 {
		return "…"
	}
	return string(runes[:n-1]) + "…"
}

func humanBytes(b int64) string {
	switch {
	case b >= 1<<30:
		return fmt.Sprintf("%.2f GB", float64(b)/(1<<30))
	case b >= 1<<20:
		return fmt.Sprintf("%.0f MB", float64(b)/(1<<20))
	case b >= 1<<10:
		return fmt.Sprintf("%.0f KB", float64(b)/(1<<10))
	default:
		return fmt.Sprintf("%d B", b)
	}
}

func fatal(msg string) {
	fmt.Fprintln(os.Stderr, "simslim: "+msg)
	os.Exit(1)
}

func usage() {
	fmt.Print(`simslim runs more iOS, tvOS, watchOS, and visionOS simulators on the same Mac by disabling the
background daemons a simulator does not need.

USAGE
  simslim <command> [args]

GLOBAL OPTIONS
  --set <name|path>    Also scan these device sets (comma-separated). The default
                       and Xcode ` + "`testing`" + ` (parallel-testing) sets are always
                       scanned; use this to add a set at a custom path.
  --boot-timeout dur   Max time to boot and reconfigure a simulator (default 10m;
                       e.g. ` + "`15m`" + `). Raise it for slow CI runners. Also settable
                       via the SIMSLIM_BOOT_TIMEOUT environment variable.
  --spawn-timeout dur  Max time for a single launchctl transition inside the
                       simulator (default 2m). Raise it for hosts where a busy
                       first boot makes individual spawns very slow. Also
                       settable via the SIMSLIM_SPAWN_TIMEOUT environment
                       variable.

COMMANDS
  list                 List available simulators and their slim status
      --booted         Only list booted simulators
  profiles [id]        Show the daemon categories a slim boot disables;
                       pass a category ID to list that category's daemons
  profile [path]       Interactively build a --profile JSON file (writes to
                       path or into a directory, or stdout when omitted)
  on <udid>            Slim a simulator (persist disables + reboot slim)
      --profile path   Apply a committed JSON profile (see below); mutually
                       exclusive with --except/--keep
      --except ids     Leave these categories enabled (comma-separated)
      --keep labels    Keep these individual daemons running (comma-separated)
      --no-reboot      Stop the daemons in the current boot session without a
                       reboot. Works on every runtime, including iOS 17.x and
                       18.3, where it is the only way to slim; there the state
                       is gone at the next reboot
      --no-boot        Configure a shutdown simulator and leave it off, for a
                       tool that boots it itself; ` + "`verify`" + ` after that boot
                       confirms it. Needs iOS/tvOS 18.5, watchOS 11.5, or
                       visionOS 2.5 or newer
      --preserve-boot-state
                       Return an initially shutdown simulator to shutdown
  off <udid>           Restore a simulator to stock (re-enable + reboot)
      --preserve-boot-state
                       Return an initially shutdown simulator to shutdown
  auto <udid>          Slim an iOS 18.5+ simulator with services on demand: a
                       slimmed service starts when an installed app needs it,
                       and every on-demand service stops once unused. Built-in
                       apps cannot start slimmed services. The first call to a
                       service that is not running can take several seconds
      --idle dur       Stop a service once no app has used it for this long
                       (default 30s; 0 never stops it)
      --no-reboot      Swap the services of a booted simulator without a reboot
      --profile, --except, --keep
                       Choose the slimmed services, as for ` + "`on`" + `
      --preserve-boot-state
                       Return an initially shutdown simulator to shutdown
  auto off <udid>      Stop starting services on demand; the simulator stays
                       plainly slim (` + "`off`" + ` restores it to stock)
  auto report <udid>   Show which on-demand services apps started or used,
                       when each was last used, and whom slimmed ones refused
      --since dur      Only this last stretch of time, e.g. 10m for a test run
  enable <udid> <ids>  Re-enable categories or individual daemons on a booted
                       simulator now, without a reboot. IDs are category IDs
                       or launchd labels, comma- or space-separated. Like
                       ` + "`on --no-reboot`" + `, it lasts until the next ` + "`on`" + ` or ` + "`watch`" + `
                       pass applies its profile again. With services on
                       demand (` + "`auto`" + `), it runs them for every client until
                       the next boot
      --save path      Also add them to this profile file ("except" for a
                       category, "keep" for a daemon), creating it from the
                       default profile if needed; on a simulator that is not
                       booted, only the file changes
  disable <udid> <ids> Stop categories or daemons on a booted simulator now,
                       without a reboot. A daemon shared with another category
                       that is fully enabled keeps running. To go back to a
                       profile, run ` + "`on <udid> --no-reboot --profile path`" + `.
                       With services on demand, it puts them back on demand
      --save path      Also remove them from this profile file
  watch                Slim every simulator until Ctrl-C: a shut-down one before
                       it boots (iOS/tvOS 18.5+, watchOS 11.5+, visionOS 2.5+),
                       so even its first boot starts none of the profile's
                       daemons, and every one no-reboot as it boots. The hook
                       for xcodebuild parallel-testing clones, which are
                       created stock and deleted per run; point --set at the
                       parallel-testing device set
      --profile path   Apply a committed JSON profile (see below); mutually
                       exclusive with --except/--keep
      --except ids     Leave these categories enabled (comma-separated)
      --keep labels    Keep these individual daemons running (comma-separated)
      --interval dur   How often to rescan for booting simulators (default 3s)
      --json           One JSON object per event on stdout, a stable interface
                       for wrappers: wait for "slimmed" after a boot before
                       enabling services on it
  status <udid>        Report how slim a booted simulator is
      --dropped        Also list the disabled daemons grouped by category
  verify <udid>        Check that a booted simulator's disable overrides still
                       match a profile exactly; exits non-zero and lists the
                       drift otherwise. Catches a silently stock recreated or
                       erased device; re-run ` + "`on`" + ` to repair
      --profile path   Verify against a committed JSON profile; mutually
                       exclusive with --except/--keep
      --except ids     The profile's enabled categories (comma-separated)
      --keep labels    The profile's kept daemons (comma-separated)
  doctor <udid>        Check required features against a booted simulator;
                       exits non-zero if slimming has broken any of them
      --requires ids   Comma-separated feature IDs to verify
      --list           List every checkable feature and its daemons
  measure <udid>       Report a booted simulator's memory footprint
  top [udid]           Live fleet monitor: booted simulators and their RAM,
                       CPU, and process counts. Enter a row to drill into a
                       simulator's per-daemon footprint. Pass a UDID to open
                       that drill-down directly. --json prints a one-shot snapshot
  size <udid>          Report a simulator's allocated disk footprint
  disk-categories      Show cleanup and protected system-asset categories
  disk-plan <udid>     Measure reclaimable and stored data without deleting
  disk-clean <udid>    Permanently delete selected per-device data
      --categories ids Comma-separated cleanable category IDs
      --confirm        Required acknowledgement of permanent deletion
      --preserve-boot-state
                       Reboot a simulator that was booted before cleanup
  create <device type> Create a simulator, such as "iPhone 17 Pro"
      --runtime id     Runtime identifier (default: the newest installed runtime
                       that supports the device type)
      --name name      Simulator name (default: the device type)
  clone <udid> <name>  Clone apps, data, settings, and the service profile
  repair-clone <source-udid> <clone-udid>
                       Repair source-bound state in an existing clone
  rename <udid> <name> Rename a simulator
  boot <udid>          Boot a simulator and wait for its services
  shutdown <udid>      Shut down a booted simulator
  erase <udid>         Erase a simulator's apps, data, and settings
  delete <udid>        Permanently delete a simulator
      --json           Print machine-readable JSON (also supported by list,
                       profiles, status, verify, doctor, enable, disable, and
                       simulator-management commands)
  version              Print the version

Disabling is persistent (stored in the simulator's launchd overrides) and fully
reversible with ` + "`simslim off`" + `. Deadlock-prone daemons are never touched.
` + "`simslim enable`" + ` and ` + "`simslim disable`" + ` change a booted simulator live and keep
no state; with --save they also edit a profile, the only record of a slim
simulator, which ` + "`on`" + `, ` + "`watch`" + `, and ` + "`verify`" + ` read back.

A ` + "`--profile`" + ` file is JSON you commit alongside your project and apply per run
(for example a ci.json and a dev.json). Its "except" and "keep" arrays match the
flags of the same name:

  { "name": "ci", "except": ["search", "store"], "keep": ["com.apple.apsd"] }

Cleanup permanently removes existing cache, log, diagnostic, and temporary-file
contents; Erase does not bring that history back, although new generated data
appears as iOS and apps run. Downloaded language data is opt-in and may return
when a feature needs it. Required Siri assets are informational only because iOS
restores them after deletion. simslim never modifies the shared iOS runtime.

  https://github.com/mobai-app/simslim · by MobAI (https://mobai.run)
`)
}

// writeJSON renders the machine-readable output the GUI and other integrations
// decode. It goes to stdout; progress chatter goes to stderr.
func writeJSON(value any) error {
	encoder := json.NewEncoder(os.Stdout)
	encoder.SetIndent("", "  ")
	return encoder.Encode(value)
}

// warnMissingDyldCache prints how to build the device's runtime's dyld shared
// cache when this Mac has none. Building it is a host change, so simslim only
// says how.
func warnMissingDyldCache(ctx context.Context, d simslim.Device) {
	if missing, err := simslim.MissingDyldCache(ctx, d.RuntimeID); err == nil && missing {
		fmt.Fprint(os.Stderr, dyldCacheWarning(d.RuntimeID))
	}
}

func dyldCacheWarning(runtimeID string) string {
	return fmt.Sprintf(`warning: the %s simulator runtime has no dyld shared cache on this Mac, so each simulator process
loads its own copy of the system libraries and a simulator uses about 10x more memory.
Build the cache once (about a minute), then reboot the simulators that are already booted:
  %s
`, simslim.RuntimeDisplayName(runtimeID), simslim.DyldCacheUpdateCommand(runtimeID))
}
