package main

import (
	"context"
	"fmt"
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
	res, operationErr := simslim.EnableAuto(tctx, device.Set, udid, p, idle, report)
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
