package main

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"text/tabwriter"
	"time"

	cli "github.com/urfave/cli/v3"

	"github.com/mobai-app/simslim"
)

// cmdAuto slims an iOS simulator so its services start on demand and stop when idle.
func cmdAuto(ctx context.Context, cmd *cli.Command) error {
	jsonOutput := cmd.Bool("json")
	udid, err := oneUDID(cmd.Args().Slice())
	if err != nil {
		return err
	}
	idle := cmd.Duration("idle")
	if idle != 0 && idle < time.Second {
		return fmt.Errorf("--idle must be 0 (never stop) or at least 1s")
	}
	p, err := simslim.BuildProfile(cmd.String("profile"), cmd.String("except"), cmd.String("keep"))
	if err != nil {
		return err
	}
	device, err := simslim.FindDevice(ctx, udid, "")
	if err != nil {
		return err
	}
	report := progress(jsonOutput)
	warnMissingDyldCache(ctx, device)
	tctx, cancel := context.WithTimeout(ctx, simslim.BootTimeout)
	defer cancel()
	enable := simslim.EnableAuto
	if cmd.Bool("no-reboot") {
		enable = simslim.EnableAutoNoReboot
	}
	res, operationErr := enable(tctx, device.Set, udid, p, idle, report)
	if err := restoreShutdown(ctx, cmd, device, operationErr); err != nil {
		return err
	}
	if jsonOutput {
		return writeJSON(res)
	}
	fmt.Printf("Done. %d slimmed services start when an app needs them, and %d more on-demand services stop when idle.\n", res.Slimmed, res.OnDemand)
	return nil
}

// cmdAutoOff takes on-demand services off a simulator and leaves it plainly slim.
func cmdAutoOff(ctx context.Context, cmd *cli.Command) error {
	jsonOutput := cmd.Bool("json")
	udid, err := oneUDID(cmd.Args().Slice())
	if err != nil {
		return err
	}
	device, err := simslim.FindDevice(ctx, udid, "")
	if err != nil {
		return err
	}
	tctx, cancel := context.WithTimeout(ctx, simslim.BootTimeout)
	defer cancel()
	changed, err := simslim.DisableAuto(tctx, device.Set, udid, progress(jsonOutput))
	if err != nil {
		return err
	}
	if jsonOutput {
		return writeJSON(simslim.AutoResult{Action: "auto-off", UDID: udid, Changed: changed})
	}
	if changed {
		fmt.Println("Done. Services no longer start on demand; the simulator is plainly slim (`simslim off` restores it to stock).")
	} else {
		fmt.Println("Services on this simulator do not start on demand. Nothing to change.")
	}
	return nil
}

// restoreShutdown returns a simulator that started shut down to shutdown under --preserve-boot-state.
func restoreShutdown(ctx context.Context, cmd *cli.Command, device simslim.Device, operationErr error) error {
	if cmd.Bool("preserve-boot-state") && device.State == "Shutdown" {
		shutdownErr := returnToShutdown(ctx, device.Set, device.UDID)
		if operationErr != nil && shutdownErr != nil {
			return fmt.Errorf("%v; additionally could not restore original shutdown state: %w", operationErr, shutdownErr)
		}
		if shutdownErr != nil {
			return shutdownErr
		}
	}
	return operationErr
}

// cmdAutoReport shows what a simulator's on-demand services did: which ones apps started or used.
func cmdAutoReport(ctx context.Context, cmd *cli.Command) error {
	udid, err := oneUDID(cmd.Args().Slice())
	if err != nil {
		return err
	}
	var since time.Time
	if d := cmd.Duration("since"); d > 0 {
		since = time.Now().Add(-d)
	}
	rep, err := simslim.ReportAuto(ctx, "", udid, since)
	if err != nil {
		return err
	}
	if cmd.Bool("json") {
		return writeJSON(rep)
	}
	printAutoReport(os.Stdout, rep)
	return nil
}

func printAutoReport(w io.Writer, rep simslim.AutoReport) {
	if rep.From == "" {
		fmt.Fprintln(w, "Nothing logged yet.")
		return
	}
	from, _ := time.Parse(time.RFC3339, rep.From)
	fmt.Fprintf(w, "On-demand services since %s:\n", from.Local().Format("Jan 2 15:04:05"))
	var table bytes.Buffer
	tw := tabwriter.NewWriter(&table, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "SERVICE\tFOR\tRUNS\tLAST USED\tNOW")
	var rows, rest, refused int
	for _, s := range rep.Services {
		if len(s.Refused) > 0 {
			refused++
		}
		var names []string
		for _, c := range append(append([]simslim.AutoClient{}, s.StartedFor...), s.UsedBy...) {
			if !slices.Contains(names, c.Name) {
				names = append(names, c.Name)
			}
		}
		if len(names) == 0 {
			if !s.Slimmed && s.IdleExits > 0 {
				rest++
			}
			continue
		}
		label, now, last := s.Label, "stopped", ""
		if s.Slimmed {
			label += " (slimmed)"
		}
		if s.Running {
			now = "running"
		} else if !rep.Booted {
			now = "-"
		}
		if t, err := time.Parse(time.RFC3339, s.LastUsed); err == nil {
			last = t.Local().Format("15:04:05")
		}
		fmt.Fprintf(tw, "%s\t%s\t%d\t%s\t%s\n", label, strings.Join(names, ", "), s.Runs, last, now)
		rows++
	}
	tw.Flush()
	if rows > 0 {
		fmt.Fprintf(w, "%s\n", table.Bytes())
	} else {
		fmt.Fprintln(w, "No installed app started or used a service.")
	}
	if rest > 0 {
		fmt.Fprintf(w, "%d more on-demand services started for system processes and stopped when idle.\n", rest)
	}
	if refused > 0 {
		fmt.Fprintf(w, "%d slimmed services refused system processes, as if off (--json lists them).\n", refused)
	}
	if len(rep.Except) > 0 {
		fmt.Fprintf(w, "\nTo keep the slimmed services that started on a plainly slim simulator: simslim on %s --except %s\n", rep.UDID, strings.Join(rep.Except, ","))
	}
}
