package simslim

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
)

// ReportAuto reads what a simulator's on-demand services did from its auto log: what each one started
// for, which apps used it, and whom it refused. Entries before since are left out (zero: the whole log).
func ReportAuto(ctx context.Context, set, udid string, since time.Time) (AutoReport, error) {
	d, err := FindDevice(ctx, udid, set)
	if err != nil {
		return AutoReport{}, err
	}
	st, err := readAutoState(d)
	if errors.Is(err, fs.ErrNotExist) {
		return AutoReport{}, fmt.Errorf("services on %s do not start on demand (see `simslim auto`)", udid)
	}
	if err != nil {
		return AutoReport{}, err
	}
	f, err := os.Open(filepath.Join(autoDir(d), "auto.log"))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return AutoReport{}, err
	}
	var entries []autoLogEntry
	if f != nil {
		entries = parseAutoLog(f)
		f.Close()
	}
	var running map[string]bool
	if d.State == "Booted" {
		if out, err := readLaunchd(ctx, d.Set, udid, "list"); err == nil {
			running = runningLabels(string(out))
		}
	}
	rep := buildAutoReport(entries, st, since, running)
	rep.UDID = udid
	return rep, nil
}

type autoLogEntry struct {
	at     time.Time
	pid    int
	label  string // the replaced job's own label
	kind   string // started, used, refused, parked, kept, idle
	client string // the process path, or a description such as "a widget on the Home Screen"
	idle   int    // seconds, for idle
}

// parseAutoLog reads libauto's lines: "<unix time> [<pid>] dev.simslim.auto.<label> <message>".
func parseAutoLog(f *os.File) []autoLogEntry {
	var out []autoLogEntry
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 64*1024), 1<<20)
	for sc.Scan() {
		if e, ok := parseAutoLogLine(sc.Text()); ok {
			out = append(out, e)
		}
	}
	return out
}

func parseAutoLogLine(line string) (autoLogEntry, bool) {
	var e autoLogEntry
	ts, rest, ok := strings.Cut(line, " [")
	pid, rest, ok2 := strings.Cut(rest, "] ")
	label, msg, ok3 := strings.Cut(rest, " ")
	sec, err := strconv.ParseInt(ts, 10, 64)
	if !ok || !ok2 || !ok3 || err != nil || !strings.HasPrefix(label, autoJobPrefix) {
		return e, false
	}
	e.at = time.Unix(sec, 0)
	e.pid, _ = strconv.Atoi(pid)
	e.label = strings.TrimPrefix(label, autoJobPrefix)
	// The client is a path, which may hold spaces, followed by " (<service or reason>)".
	withoutReason := func(s string) string {
		if i := strings.LastIndex(s, " ("); i >= 0 && strings.HasSuffix(s, ")") {
			return s[:i]
		}
		return s
	}
	switch {
	case strings.HasPrefix(msg, "started for "):
		e.kind, e.client = "started", withoutReason(strings.TrimPrefix(msg, "started for "))
	case strings.HasPrefix(msg, "used by "):
		e.kind, e.client = "used", strings.TrimPrefix(msg, "used by ")
	case strings.HasPrefix(msg, "refused "):
		e.kind, e.client = "refused", withoutReason(strings.TrimPrefix(msg, "refused "))
	case strings.HasPrefix(msg, "parked "):
		e.kind, e.client = "parked", withoutReason(strings.TrimPrefix(msg, "parked "))
	case strings.HasPrefix(msg, "kept for "):
		e.kind, e.client = "kept", strings.TrimPrefix(msg, "kept for ")
	case strings.HasPrefix(msg, "idle for "):
		fields := strings.Fields(strings.TrimPrefix(msg, "idle for "))
		if len(fields) == 0 {
			return e, false
		}
		sec, err := strconv.Atoi(fields[0])
		if err != nil {
			return e, false
		}
		e.kind, e.idle = "idle", sec
	default:
		return e, false
	}
	return e, true
}

func buildAutoReport(entries []autoLogEntry, st autoState, since time.Time, running map[string]bool) AutoReport {
	rep := AutoReport{IdleSeconds: st.IdleSeconds, Booted: running != nil}
	open := setOf(st.Disabled)
	cats := labelCategories()
	type acc struct {
		svc  AutoService
		runs map[int]bool
		last time.Time
	}
	byLabel := map[string]*acc{}
	var order []string
	addClient := func(list []AutoClient, path string) []AutoClient {
		if slices.ContainsFunc(list, func(c AutoClient) bool { return c.Path == path || c.Name == path }) {
			return list
		}
		return append(list, autoClient(path))
	}
	for _, e := range entries {
		if e.at.Before(since) {
			continue
		}
		if rep.From == "" {
			rep.From = e.at.Format(time.RFC3339)
		}
		a := byLabel[e.label]
		if a == nil {
			slimmed := !open[e.label]
			a = &acc{svc: AutoService{Label: e.label, Slimmed: slimmed}, runs: map[int]bool{}}
			if slimmed {
				a.svc.Categories = cats[e.label]
			}
			byLabel[e.label] = a
			order = append(order, e.label)
		}
		used := e.at
		switch e.kind {
		case "started":
			a.svc.StartedFor = addClient(a.svc.StartedFor, e.client)
		case "used":
			a.svc.UsedBy = addClient(a.svc.UsedBy, e.client)
		case "refused", "parked":
			a.svc.Refused = addClient(a.svc.Refused, e.client)
			continue
		case "idle":
			a.svc.IdleExits++
			used = e.at.Add(-time.Duration(e.idle) * time.Second)
		}
		a.runs[e.pid] = true
		if used.After(a.last) {
			a.last = used
		}
	}
	var started []string
	for _, l := range order {
		a := byLabel[l]
		a.svc.Runs = len(a.runs)
		a.svc.Running = running[autoJobPrefix+l]
		if !a.last.IsZero() {
			a.svc.LastUsed = a.last.Format(time.RFC3339)
		}
		if a.svc.Slimmed && (len(a.svc.StartedFor) > 0 || len(a.svc.UsedBy) > 0) {
			started = append(started, l)
		}
		rep.Services = append(rep.Services, a.svc)
	}
	rep.Except = exceptFor(started, cats)
	return rep
}

// autoClient names a process: an installed app by its bundle path inside the app container
// (MyApp.app, or MyApp.app/PlugIns/Widget.appex), anything else by its executable.
func autoClient(path string) AutoClient {
	const apps = "/Containers/Bundle/Application/"
	if path == "" {
		return AutoClient{Name: "an exited process"}
	}
	if !strings.HasPrefix(path, "/") {
		return AutoClient{Name: path}
	}
	if i := strings.Index(path, apps); i >= 0 {
		rest := path[i+len(apps):]
		if _, inApp, ok := strings.Cut(rest, "/"); ok {
			return AutoClient{Name: filepath.Dir(inApp), Path: path, App: true}
		}
	}
	return AutoClient{Name: filepath.Base(path), Path: path}
}

// exceptFor picks the categories that keep every started label: one a label shares with a category
// already picked, otherwise its lightest.
func exceptFor(labels []string, cats map[string][]string) []string {
	mem := map[string]int{}
	for _, c := range Categories {
		mem[c.ID] = c.ApproxMemoryMB
	}
	labels = slices.Clone(labels)
	slices.SortStableFunc(labels, func(a, b string) int { return len(cats[a]) - len(cats[b]) })
	picked := map[string]bool{}
	for _, l := range labels {
		cs := cats[l]
		if len(cs) == 0 || slices.ContainsFunc(cs, func(c string) bool { return picked[c] }) {
			continue
		}
		best := cs[0]
		for _, c := range cs[1:] {
			if mem[c] < mem[best] {
				best = c
			}
		}
		picked[best] = true
	}
	out := []string{}
	for _, c := range Categories {
		if picked[c.ID] {
			out = append(out, c.ID)
		}
	}
	return out
}

// runningLabels reads `launchctl list` for the labels that have a process.
func runningLabels(out string) map[string]bool {
	running := map[string]bool{}
	for _, line := range strings.Split(out, "\n") {
		f := strings.Fields(line)
		if len(f) == 3 && f[0] != "-" && f[0] != "PID" {
			running[f[2]] = true
		}
	}
	return running
}
