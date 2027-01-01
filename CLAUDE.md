# CLAUDE.md

This file provides guidance to Claude Code (claude.ai/code) when working with code in this repository.

## What this is

simslim runs many more iOS, tvOS, watchOS, and visionOS simulators on one Mac by disabling the background
daemons a simulator doesn't need, cutting each simulator's memory ~4x. It is a Go
CLI plus a SwiftUI macOS app that wraps it. Everything is driven through
`xcrun simctl`; the tool only ever touches the simulators you point it at, never
the host Mac. macOS-only.

## Commands

```sh
go build ./cmd/simslim          # build the CLI
go test ./...                   # run all tests (Makefile: make test)
go test -run TestName ./...     # run a single test
make check                      # full CI gate — must pass before a PR
make format                     # gofmt + swift-format (run before committing)
make app                        # build build/SimSlim.app (Go + swiftc, macOS only)
open build/SimSlim.app
```

`make check` runs `go test`, `go vet`, `swift-format lint --strict --recursive gui`,
`zsh -n scripts/build-app.sh`, and `plutil -lint gui/Info.plist`. CI (`.github/workflows/ci.yml`)
runs exactly this on macos-26 / Xcode 26.6, then builds and verifies the app bundle.

Tests are pure unit tests (parsing, delta logic, allowlist invariants) — they do
**not** boot real simulators, so they run anywhere. Only the app build and manual
runs need Xcode + an iOS runtime.

## Architecture

Two packages. The repo root is `package simslim`, an importable library holding
every piece of slimming logic and **no external dependencies**. `cmd/simslim/`
is `package main`, the CLI: `main.go` dispatches `os.Args[1]` to a `cmd*`
function per subcommand and enforces macOS-only up front.

Anything that talks to a terminal — printing, `--json` encoding via `writeJSON`,
the interactive wizard in `wizard.go`, `fatal()`, `usage()` — lives in
`cmd/simslim/`. The library never writes to stdout; it returns values and
reports progress through the `Reporter` callback the caller supplies.

Exported identifiers in the root package are the public API, so renaming one is
a breaking change for importers as well as for the CLI.

**The slimming model (the core idea).** `profiles.go` defines `Categories`, an
allowlist of launchd daemon labels grouped by user-facing feature (siri, search,
icloud, …). Categories may overlap — a label lives in every category whose
feature needs it (e.g. the AMS payment-sheet daemons are in both `store` and
`icloud`), and `Profile.Desired()` keeps a label enabled when **any** excepted
category lists it. `SlimmableSet()` is the deduplicated union of every label in
`Categories`.
`managedSet()` adds each category's `AlwaysEnabled` compatibility services,
which simslim may only repair back to enabled; these are **the only labels the
tool may ever disable or enable.** Anything outside those sets is never touched.
`service_descriptions.go` supplies the short per-daemon explanations shown by
the GUI; its coverage and length are enforced in `profiles_test.go`.
`profile_file.go` loads a committed JSON profile (`simslim on --profile <path>`)
whose `except`/`keep` arrays mirror the flags of the same name, validates it
against the allowlist, and resolves it to a `Profile`. The dependency-free
`profile` command's interactive wizard lives in `cmd/simslim/wizard.go`.
`features.go` defines `Features`, a finer-grained catalog than `Categories`:
each feature (push, storekit, universal-links, …) names just the daemons one
testable capability needs. `doctor` reads a booted simulator's disabled labels
and reports any required feature whose daemons are down, exiting non-zero — a CI
preflight. `features_test.go` asserts every feature label is managed, including
required services that earlier versions could have disabled.
`CreateDevice` (`create`) picks the newest available runtime that lists the device type in its
`supportedDeviceTypes`, since the newest installed runtime can be one bundled for a single new device.
`slim.go`'s `ensure()` rejects a non-empty slim profile on runtimes older than
iOS/tvOS 18.5, watchOS 11.5, or visionOS 2.5 before booting or mutating the device, then reads the currently disabled
labels, computes a `delta` against the desired set, and applies the changes with
`launchctl disable/enable` run inside the simulator via `simctl spawn`, a pool of
`spawnWorkers` (8) at a time. It reboots
and reads the state back before reporting persistence. `on` disables the profile;
`off` remains available on every runtime and re-enables the whole managed set.
`Profile.DesiredForDevice` keeps `com.apple.homed` enabled on watchOS, which
re-enables that service after startup, and `com.apple.mobileassetd` on visionOS,
whose simulated surroundings are mobile assets. Slimming, verification, and per-device
status totals use this platform-specific profile; `Profile.Desired` remains the
platform-independent catalog for profile editors. `Device.Platform` identifies
iOS, tvOS, watchOS, or visionOS (CoreSimulator's `xrOS` runtimes); an empty platform defaults to iOS for library callers.
`EnableSlimNoReboot` (`on --no-reboot`) skips the reboot: it runs `launchctl
disable` + `launchctl bootout` per label so the daemon stops in the current boot
session, which is the only slimming possible on runtimes older than iOS 18.5.
Before that per-label pass, `unloadInBatch` stops most labels at once: it finds
each label's job plist under the runtime's RuntimeRoot (`Device.RuntimeID` →
`runtimeRoot`, used only when the plist's own `Label` matches) and passes them to
one `launchctl unload -w` per 64 plists, which writes the same override as
`disable` and removes the job like `bootout`. It then reads `print-disabled` and
`launchctl list` back, and only labels still enabled or loaded take the
per-label path; any failure in the batch just means more labels do.

`EnableSlimNoBoot` (`on --no-boot`) writes the same offline store as
`ensureOffline` below, to a shutdown device only, and never boots it, so it
cannot read the result back: the caller boots the device and runs `verify`.

**The offline fast path.** On a runtime with persistent overrides `ensureOffline`
takes over: `disabled_store.go` writes the overrides directly and boots the
device once, already slim, skipping every `launchctl` spawn *and* the reboot that
would apply them (measured 2m14s → 33s for 170 labels). A **booted** device gets
there too — an override only takes effect at the next boot, so `ensure` reads its
live state, returns early when the profile already matches, and otherwise spends
the shutdown the device already owed before handing off. There is no shell inside
any iOS runtime (`RuntimeRoot/bin` holds only `df` and `launchctl`), so batching
transitions through a spawned `/bin/sh` is not an option; the offline path uses
the pool. `launchd_sim` is a *host* process, so that store is not in the
device's data directory — it sits beside the device's `launchd.log` in
`/private/var/tmp/com.apple.CoreSimulator.SimDevice.<UDID>/disabled.plist`, keyed
only by UDID. It is an undocumented CoreSimulator detail, so treat it as
best-effort: writes **merge** (the runtime keeps its own explicit-enable entries
there, and unmanaged labels are never simslim's business), the booted device is
always read back with `print-disabled` rather than trusted, and anything that
does not work out returns `errOfflineIneffective` so `ensure` falls back to the
`launchctl` path. A store problem must never surface as a command failure.
`watch.go` uses the same store to slim a shut-down device before it boots
(`preslimDevice`): it only adds the profile's disables, to every shut-down
device on startup. A kqueue `NOTE_WRITE` watch on each device-set directory
(`watch_dirs_darwin.go`, re-attached each scan interval while a set directory is
missing) seeds a new device from its `device.plist` in its own goroutine
(`seedNew`), since a `simctl list` on a loaded host takes longer than a script
waits between `simctl create` and boot. A boot that starts first is logged and
caught by the no-reboot slim at boot, which stays as the read-back and fallback.
Each boot's after-boot pass has its own cancel (`slimPass`), called when the
device shuts down or is deleted, so a pass never retries into the next boot; a
superseded pass reports `stopped`, never `slimmed`. `WatchWithEvents` emits
`WatchEvent`s, which `watch --json` prints one per line as a stable contract.

**Live enable/disable.** `live.go` holds `EnableServices`/`DisableServices`
(`simslim enable`/`disable`), which act on a booted simulator only and keep no
state, like `on --no-reboot`: the profile stays the only description of a slim
simulator. `startServices` runs one `launchctl load -w` per chunk via
`loadJobs`, then per-label `enable` and `bootstrapJobs` for what is left;
`stopServices` is the unload/disable/bootout path `on --no-reboot` uses.
Everything is read back; a label that loads only at the next boot is reported in
`notStarted`, not as an error. `disable` keeps a label a named category shares
with another category whose labels are all enabled right now
(`enabledNeighbours`), and reports it in `stillEnabled`; a label named on its
own is always stopped. A simulator that is not booted is an error unless
`--save` is given. On an `auto` simulator `auto_live.go` takes over: enable
unloads each label's `dev.simslim.auto.*` job, lifts the override, loads the
runtime's job and sets the override again (always, even after a failure or a
cancel, or the next boot would load both jobs), so the change lasts one boot and
auto's files never change; a label that does not come up gets its on-demand job
back and fails the command. disable stops the originals and reloads those jobs,
and `auto` with the same settings does the same (`backOnDemand`). `--save` is
refused there. `profile_save.go`'s `SaveServices` (`--save <file>`) adds or
removes categories in a profile file's `except` and labels in its `keep`,
keeping order and other fields, skipping duplicates, starting a missing file
from the default (empty) profile, and writing atomically; the file is validated
first and written only after the live change succeeded. Launchd reads
(`readLaunchd`) retry launchd_sim's error 124 ("Domain is tearing down",
answered for a few seconds around a boot or reboot) and an attempt that ran out
of `SpawnTimeout`, on `launchdRetryDelays`, and nothing else; later
`applyDelta` passes pause on the same delays. Reads and per-label
transitions go through `launchctlCmd`, whose `WaitDelay` abandons the output
pipe a killed xcrun's simctl child would otherwise hold open forever.

**Services on demand.** `auto.go`'s `EnableAuto` (`simslim auto`, iOS 18.5+ only) slims a
simulator and keeps its services available. It writes a replacement job into the device's
`data/Library/LaunchDaemons` (`dev.simslim.auto.<label>`) for every runtime job with Mach services
that is slimmed or that launchd starts on demand, and loads the library in `autolib/` into it with
`DYLD_INSERT_LIBRARIES`: `gate.c` is the gate, `idle.c` the idle exit, `proxy.c` the proxy checks,
`push.c` a shorter wait before apsd connects to Apple (10 quiet seconds, or 16-24 s for a first push token), and `auto.h` what they share. The folder is embedded with `go:embed`, compiled with the iOS simulator SDK
into one dylib on first use and cached under `~/Library/Caches/simslim/auto/`. A replacement job that would be
`Adaptive` (in `POSIXSpawnType` or `ProcessType`, or has neither) is `Interactive`: the gate hands the request's port back to launchd, which
drops the boost an Adaptive daemon starts with, and healthd then loaded its plugins throttled (30-80 s, not 1 s). A slimmed daemon's job holds its Mach
services and starts the daemon only when an installed app (or a daemon started for one, sharing a
category, or a system screen the app opened, `isAppScreen`: the photo picker is an extension of the runtime) asks; anyone else is refused, as if it were disabled. The exception is a proxy in
`autoProxies` (SpringBoard for apsd, which registers apps for push): a refusal sends its client into a
growing reconnect backoff that drops the app's request, so its message is parked (taken off the port and held, so the senders behind it are still refused)
until an installed app with `aps-environment` runs; at hand-over the held request fails once, and the proxy
reconnects 0.1 s later to the daemon now serving. apsd then
starts with that app as its parent and lives as long as it, plus `--idle`. `liveactivitiesd`, which asks apsd for a Live Activity's push token, is in
`autoCallers` instead: apsd starts for it as for an app and lives as long as it. Refused, it loses the token request, and parked,
it blocks, and SpringBoard's app launches with it. chronod's proxies (SpringBoard,
the widget renderer) are refused instead, and the gate looks once a second while one waits on a kept connection, until an installed app with a
WidgetKit extension runs or has a widget in SpringBoard's `IconState.plist`; the same test keeps chronod up,
so start and idle exit never loop. A refusal reaches the caller as an interrupted connection, as if the daemon had crashed, so one
that keeps a listening connection (`sharingd`, `locationd` to rapportd) reconnects at once and for ever. After `loopDenies`
refusals `keep` holds its connection open instead, with nothing to retry; a request on it that wants a reply still fails
after `holdMs`, so no caller blocks for long, and a hand-over closes the kept ones so they reconnect to the daemon. The library links CoreFoundation to read those plists. An open job (every other on-demand job with `EnablePressuredExit`)
starts for anyone, and so does a slimmed one in `autoOpen` (`swcd`, which the install of an app starts to
register its universal links, and `liveactivitiesd`, which SpringBoard subscribes to once at boot and never again if refused). Either way the daemon exits after `--idle` (30s) with no app request and no open
app connection, which the library sees by interposing `xpc_connection_set_event_handler`; it also
never exits before the daemon has set its first XPC handler (a slow start under DYLD_INSERT, capped at
2 minutes), before it has read the request of the app that started it while that app runs (healthd loads its
plugins for 10-60 s first; also capped at 2 minutes), or while it holds more send-once (reply) rights than at rest. It ends with SIGTERM,
so the daemon saves what it has not written yet (swcd otherwise lost an app's links on every reinstall), and `_exit` 5 s later if the daemon ignores that. Never take rights to the
daemon's service ports: they merge with the receive right it checks in, and its services stop replying. A request from
CoreSimulator's helper (`simctl addmedia`) counts as an app's, but its open connection does not: it never closes. **This is
the one exception to "only managed labels are mutated"**: auto disables the unmanaged on-demand jobs
it replaces, listed in `data/Library/simslim/auto.json` before boot, so `auto off`, `on`, `off`
(`ensureDevice` removes auto unless asked to keep it) and a failed setup restore exactly those. `makeServiceDirs` creates the folder `siriactionsd`
needs for its database, which only a stock boot makes.
An erase deletes the replacements and `auto.json` but not launchd's overrides, and without the unmanaged jobs
(`containermanagerd`, `installd`) the device never finishes booting. `EraseDevice` undoes them from `auto.json`; after any
other erase `repairErasedAuto`, which `BootAndWait` calls, finds them itself: `containermanagerd`
is disabled and there is no auto folder (a stock store disables nothing). A boot without simslim still hangs.
A `simslim clone` keeps auto (`restoreCloneProfile`): the clone's job plists are already rebased to its
UDID, so `carryAutoToClone` writes those disables to the clone's store, clears the source's boot files
(`started/`, `ready`, the log), and the clone is checked with `checkAuto`. Auto state that is unreadable or
has a disabled job without its replacement or library (`completeAuto`) is removed instead, and a failed
check falls back to plain slim, so a clone is never deleted for auto alone. `repair-clone` leaves a clone
plainly slim. A profile read back from a booted auto device shows the jobs auto replaced with open ones as
disabled; `withoutAutoOpen` drops them, so plain slim keeps them enabled as the profile does.
An open job must have `EnablePressuredExit`: launchd never stops a job without it, so plain slim leaves
it up, and some (VoiceOver, kbd) work with no request to show for it. `autoKept` (the forbidden labels
except `nanotimekitcompaniond`, plus `nsurlsessiond`, whose idle exit would cut a suspended app's
background download) and jobs the runtime disables itself, in its overrides or in the job's own plist (`plistDisabled`),
are never replaced. `readJobs` skips a label with more than one plist (launchd picks one by OS variant). A `MultipleInstances`
job (`GSSCred`) stays as it is too: it crashes with the library loaded. After boot
`checkAuto` reads the disables back, scans the launchd.log written since the boot for replacement
jobs launchd refused, and waits for the library's `ready` file; if any fails the device falls back
to plain slim. Before touching anything `autoSetup.installed` compares the device with what `EnableAuto`
would write (library, jobs, state, overrides and, when booted, the loaded jobs), and an identical one is
never restarted; anything it cannot confirm counts as different. `EnableAutoNoReboot` (`auto --no-reboot`)
stops the replaced jobs with `stopServices` and loads the replacements in the running session: `launchctl load`
(without `-w`, which would leave overrides for auto's own labels) reaches only the user domain and `launchctl list`
shows only that one, so `bootstrapMissing` puts the `LimitLoadToSessionType` System jobs into the system domain
(installs fail without `containermanagerd.system`); jobs launchd did not have loaded before are not expected
after. A failure is undone live (`undoLive`), leaving it plainly slim. `enable`/`disable` refuse an auto
device and `watch` skips it.
The library logs to `data/Library/simslim/auto.log` (`<unix time> [<pid>] <job label> <message>`, started
over past 1 MiB): `started for`, `parked`, `refused`, `kept for`, `idle for … exiting`, and `used by` for
the first XPC request each app sends a daemon run. `auto_report.go`'s `ReportAuto` (`auto report`) parses
those lines, so keep their wording; its `AutoReport` JSON is a contract like the others.

**simctl wrapper.** `simctl.go` is the only place that shells out to
`xcrun simctl` (list/boot/shutdown/clone/erase/delete/spawn). `measure.go` sums
`phys_footprint` across the simulator's launchd process tree (via `pgrep`/`ps`/`top`)
— that's the memory figure that decides how many simulators fit. `MeasureProcesses`
keeps the per-process detail (footprint + cpu, from the same snapshot) for the
`top` drill-down. `fleet.go`'s `FleetSnapshot` composes booted devices + slim
status + `MeasureMany` into the fleet view; the live TUI is `cmd/simslim/top.go`
(Bubble Tea), which also has a `--json`/non-TTY one-shot fallback. `disk.go`,
`disk_cleanup.go`, and `disk_inventory.go` handle disk measurement and the
separate, permanent disk-cleanup feature.

**JSON is a contract.** Every read-only and management command supports `--json`.
The structs in `output.go` (`DeviceSummary`, `StatusOutput`,
`SimulatorMutationOutput`, `ServicesOutput`, etc.) plus the category/plan
structs are the stable interface the SwiftUI app decodes. Changing a JSON
field breaks the GUI in `gui/*.swift` — keep them in sync. `gui/Backend.swift`
invokes the bundled CLI with `--json` and decodes these types; there is no
other IPC.

**The SwiftUI app** (`gui/`) has no Xcode project. `scripts/build-app.sh` compiles
the Swift sources directly with `swiftc`, cross-builds the Go CLI, bundles it into
`SimSlim.app/Contents/Resources/simslim`, generates the icon, and ad-hoc codesigns.
The app is a thin front end that shells out to that bundled binary.

## Safety invariants — preserve these

- **Never add a deadlock-prone daemon to `Categories`.** A handful of daemons wedge
  a simulator when disabled. `profiles_test.go` holds a `forbiddenLabels` list and
  asserts none appear in any category; if you add labels, keep that test green.
- **Only managed labels are ever mutated.** `delta()` is scoped to `managedSet()`
  on both sides. Compatibility labels are omitted from every desired slim state,
  so they can only be repaired to enabled.
  `simslim auto` is the exception: it also disables the unmanaged on-demand jobs
  it replaces, records them in `auto.json`, and re-enables exactly those.
- **Destructive/management commands resolve the exact UDID first** (`findDevice` /
  `shutdownIfBooted`) so a `simctl` alias like `all` can never fan out a boot,
  erase, delete, or filesystem path across every simulator.
- **Disk cleanup only removes allowlisted per-device directories**, refuses to run
  without `--confirm`, and never touches the shared, signed iOS runtime (built-in
  apps, core OS language resources). `disk-plan` is strictly read-only. Durable
  storage (Documents, app bundles, user media) is measured but never deletable.

## Conventions

- CLI parsing uses `github.com/urfave/cli/v3`; the `top` command's live TUI uses
  `github.com/charmbracelet/bubbletea` + `lipgloss`. These are the CLI's only
  dependencies — the root library still has none, so importers never inherit a
  terminal stack. The command tree lives in `cmd/simslim/app.go` (`newApp`);
  each subcommand's `Action` is a `cmd*` function in `cmd/simslim/main.go` that
  reads flags via `cmd.Bool/String(...)` and positionals via `cmd.Args()`. Flags may appear before or after positional args
  (e.g. `simslim on <udid> --except search`) — v3 parses flags anywhere by default.
  `--set` is a global flag (inherited by every subcommand) registered in its flag
  `Action`. `main.go` still owns `version`/`help`/no-args and the macOS-only guard
  before handing off to the tree, and routes every command error through `fatal()`
  for the stable `simslim: <msg>` (exit 1); unknown commands exit 2 with usage.
- Two timeouts live in `simctl.go`: `ShutdownTimeout` (30s, a const) and `BootTimeout`
  (10min, because a first slim reconfigure boots twice). `BootTimeout` is a package var,
  not a const, so the CLI's global `--boot-timeout` flag (env `SIMSLIM_BOOT_TIMEOUT`,
  wired in `app.go` like `--set`) can raise it for slow CI runners where the per-daemon
  `launchctl` transitions would otherwise blow the deadline mid-reconfigure.
- Progress for multi-minute operations goes to **stderr** via the `Reporter` callback;
  machine-readable JSON goes to **stdout**. Under `--json`, suppress the stderr
  chatter so consumers reading a combined stream still get clean JSON.
- Memory estimates (`ApproxMemoryMB`) are iOS-26.5 clean-boot medians and are
  **not additive**. Every category must have a positive measured estimate.

## Git

Never add a `Co-Authored-By: Claude` trailer or any "Generated with Claude" footer
to commit messages.
