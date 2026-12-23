package main

import (
	"context"
	"fmt"
	"os"
	"strings"
	"time"

	cli "github.com/urfave/cli/v3"

	"github.com/mobai-app/simslim"
)

// newApp builds the command tree. It handles subcommand dispatch, the global
// --set flag, and per-command flag parsing.
func newApp() *cli.Command {
	jsonFlag := func() cli.Flag {
		return &cli.BoolFlag{Name: "json", Usage: "print machine-readable JSON", OnlyOnce: true}
	}
	preserveBootStateFlag := func(usage string) cli.Flag {
		return &cli.BoolFlag{Name: "preserve-boot-state", Usage: usage}
	}

	commands := []*cli.Command{
		{Name: "list", Flags: []cli.Flag{jsonFlag(), &cli.BoolFlag{Name: "booted", Usage: "only list booted simulators"}}, Action: cmdList},
		{Name: "profiles", Flags: []cli.Flag{jsonFlag()}, Action: cmdProfiles},
		{Name: "profile", Action: cmdNewProfile},
		{Name: "status", Flags: []cli.Flag{jsonFlag(), &cli.BoolFlag{Name: "dropped", Usage: "list the disabled launchd labels grouped by category"}}, Action: cmdStatus},
		{Name: "verify", Flags: []cli.Flag{
			jsonFlag(),
			&cli.StringFlag{Name: "profile", Usage: "verify against a JSON profile file (mutually exclusive with --except/--keep)"},
			&cli.StringFlag{Name: "except", Usage: "comma-separated category IDs the profile leaves fully enabled (see `simslim profiles`)"},
			&cli.StringFlag{Name: "keep", Usage: "comma-separated launchd labels the profile keeps running"},
		}, Action: cmdVerify},
		{Name: "doctor", Flags: []cli.Flag{
			jsonFlag(),
			&cli.StringFlag{Name: "requires", Usage: "comma-separated feature IDs the simulator must support (see `simslim doctor --list`)"},
			&cli.BoolFlag{Name: "list", Usage: "list every checkable feature and its backing daemons"},
		}, Action: cmdDoctor},
		{Name: "measure", Flags: []cli.Flag{jsonFlag()}, Action: cmdMeasure},
		{Name: "top", Flags: []cli.Flag{jsonFlag()}, Action: cmdTop},
		{Name: "size", Flags: []cli.Flag{jsonFlag()}, Action: cmdSize},
		{Name: "disk-categories", Flags: []cli.Flag{jsonFlag()}, Action: cmdDiskCategories},
		{Name: "disk-plan", Flags: []cli.Flag{jsonFlag()}, Action: cmdDiskPlan},
		{Name: "disk-clean", Flags: []cli.Flag{
			jsonFlag(),
			&cli.StringFlag{Name: "categories", Usage: "comma-separated cleanable disk category IDs"},
			&cli.BoolFlag{Name: "confirm", Usage: "confirm permanent deletion"},
			preserveBootStateFlag("reboot a simulator that was booted before cleanup"),
		}, Action: cmdDiskClean},
		{Name: "create", Flags: []cli.Flag{
			jsonFlag(),
			&cli.StringFlag{Name: "runtime", Usage: "runtime identifier (default: the newest installed runtime that supports the device type)"},
			&cli.StringFlag{Name: "name", Usage: "simulator name (default: the device type)"},
		}, Action: cmdCreate},
		{Name: "clone", Flags: []cli.Flag{jsonFlag()}, Action: cmdClone},
		{Name: "repair-clone", Flags: []cli.Flag{jsonFlag()}, Action: cmdRepairClone},
		{Name: "rename", Flags: []cli.Flag{jsonFlag()}, Action: cmdRename},
		{Name: "boot", Flags: []cli.Flag{jsonFlag()}, Action: cmdBoot},
		{Name: "shutdown", Flags: []cli.Flag{jsonFlag()}, Action: cmdShutdown},
		{Name: "erase", Flags: []cli.Flag{jsonFlag()}, Action: cmdErase},
		{Name: "delete", Flags: []cli.Flag{jsonFlag()}, Action: cmdDelete},
		{Name: "on", Flags: []cli.Flag{
			&cli.StringFlag{Name: "profile", Usage: "apply a JSON profile file (mutually exclusive with --except/--keep)"},
			&cli.StringFlag{Name: "except", Usage: "comma-separated category IDs to leave fully enabled (see `simslim profiles`)"},
			&cli.StringFlag{Name: "keep", Usage: "comma-separated launchd labels to keep running"},
			&cli.BoolFlag{Name: "no-reboot", Usage: "stop the daemons in the current boot session without a reboot (works on every runtime; lost at the next reboot on iOS/tvOS < 18.5, watchOS < 11.5, and visionOS < 2.5)"},
			&cli.BoolFlag{Name: "no-boot", Usage: "configure a shutdown simulator and leave it off; its next boot comes up slim"},
			preserveBootStateFlag("return an initially shutdown simulator to shutdown after reconfiguration"),
		}, Action: cmdOn},
		{Name: "off", Flags: []cli.Flag{
			preserveBootStateFlag("return an initially shutdown simulator to shutdown after reconfiguration"),
		}, Action: cmdOff},
		{Name: "auto", Flags: []cli.Flag{
			jsonFlag(),
			&cli.StringFlag{Name: "profile", Usage: "slim to a JSON profile file (mutually exclusive with --except/--keep)"},
			&cli.StringFlag{Name: "except", Usage: "comma-separated category IDs to leave fully enabled (see `simslim profiles`)"},
			&cli.StringFlag{Name: "keep", Usage: "comma-separated launchd labels to keep running"},
			&cli.DurationFlag{Name: "idle", Usage: "stop a service once no app has used it for this long (0 never stops it)", Value: simslim.DefaultAutoIdle},
			&cli.BoolFlag{Name: "no-reboot", Usage: "swap the services in the current boot session of a booted simulator, without a reboot"},
			preserveBootStateFlag("return an initially shutdown simulator to shutdown after reconfiguration"),
		}, Action: cmdAuto, Commands: []*cli.Command{
			{Name: "off", Flags: []cli.Flag{jsonFlag()}, Action: cmdAutoOff},
			{Name: "report", Flags: []cli.Flag{
				jsonFlag(),
				&cli.DurationFlag{Name: "since", Usage: "only what happened in this last stretch of time, e.g. 10m for a test run (default: the whole log)"},
			}, Action: cmdAutoReport},
		}},
		{Name: "enable", Flags: []cli.Flag{
			jsonFlag(),
			&cli.StringFlag{Name: "save", Usage: "also add the services to this profile file, creating it if needed"},
		}, Action: cmdEnable},
		{Name: "disable", Flags: []cli.Flag{
			jsonFlag(),
			&cli.StringFlag{Name: "save", Usage: "also remove the services from this profile file, creating it if needed"},
		}, Action: cmdDisable},
		{Name: "watch", Flags: []cli.Flag{
			&cli.BoolFlag{Name: "json", Usage: "print one JSON object per event on stdout (slimming, slimmed, failed, stopped, slimmed_before_boot) instead of log lines"},
			&cli.StringFlag{Name: "profile", Usage: "apply a JSON profile file (mutually exclusive with --except/--keep)"},
			&cli.StringFlag{Name: "except", Usage: "comma-separated category IDs to leave fully enabled (see `simslim profiles`)"},
			&cli.StringFlag{Name: "keep", Usage: "comma-separated launchd labels to keep running"},
			&cli.DurationFlag{Name: "interval", Usage: "how often to rescan for booting simulators", Value: simslim.DefaultWatchInterval},
		}, Action: cmdWatch},
	}

	onUsageError := func(_ context.Context, _ *cli.Command, err error, _ bool) error {
		if err != nil && strings.Contains(err.Error(), "flag needs an argument: --set") {
			return fmt.Errorf("--set requires a device set name (such as `testing`) or a path")
		}
		return err
	}
	for _, c := range commands {
		c.OnUsageError = onUsageError
	}

	return &cli.Command{
		Name:         "simslim",
		HideHelp:     true, // root help/usage is handled by main's usage()
		HideVersion:  true, // version output is handled by main
		OnUsageError: onUsageError,
		Flags: []cli.Flag{
			&cli.StringFlag{
				Name:  "set",
				Usage: "also scan these device sets (comma-separated name|path)",
				Action: func(_ context.Context, _ *cli.Command, value string) error {
					sets := simslim.SplitList(value)
					if len(sets) == 0 {
						return fmt.Errorf("--set requires a device set name (such as `testing`) or a path")
					}
					for _, set := range sets {
						simslim.RegisterDeviceSet(set)
					}
					return nil
				},
			},
			&cli.DurationFlag{
				Name:    "boot-timeout",
				Usage:   "max time for a simulator to boot and reconfigure (e.g. 10m, 15m); raise it for slow CI runners",
				Sources: cli.EnvVars("SIMSLIM_BOOT_TIMEOUT"),
				Value:   simslim.BootTimeout,
				Action: func(_ context.Context, _ *cli.Command, d time.Duration) error {
					if d <= 0 {
						return fmt.Errorf("--boot-timeout must be a positive duration (such as `15m`)")
					}
					simslim.BootTimeout = d
					return nil
				},
			},
			&cli.DurationFlag{
				Name:    "spawn-timeout",
				Usage:   "max time for a single launchctl transition inside the simulator (e.g. 2m, 5m); raise it for slow hosts",
				Sources: cli.EnvVars("SIMSLIM_SPAWN_TIMEOUT"),
				Value:   simslim.SpawnTimeout,
				Action: func(_ context.Context, _ *cli.Command, d time.Duration) error {
					if d <= 0 {
						return fmt.Errorf("--spawn-timeout must be a positive duration (such as `2m`)")
					}
					simslim.SpawnTimeout = d
					return nil
				},
			},
		},
		Action: func(_ context.Context, cmd *cli.Command) error {
			if args := cmd.Args().Slice(); len(args) > 0 {
				fmt.Fprintf(os.Stderr, "unknown command %q\n\n", args[0])
			}
			usage()
			os.Exit(2)
			return nil
		},
		ExitErrHandler: func(_ context.Context, _ *cli.Command, _ error) {},
		Commands:       commands,
	}
}
