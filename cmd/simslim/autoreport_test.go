package main

import (
	"bytes"
	"strings"
	"testing"

	"github.com/mobai-app/simslim"
)

func TestPrintAutoReport(t *testing.T) {
	app := simslim.AutoClient{Name: "Probe.app", Path: "/d/Probe.app/Probe", App: true}
	rep := simslim.AutoReport{UDID: "U", Booted: true, From: "2026-12-17T10:00:00Z", Except: []string{"store"}, Services: []simslim.AutoService{
		{Label: "com.apple.apsd", Slimmed: true, StartedFor: []simslim.AutoClient{app}, UsedBy: []simslim.AutoClient{app}, Runs: 1, LastUsed: "2026-12-17T10:01:00Z"},
		{Label: "com.apple.geod", UsedBy: []simslim.AutoClient{app}, Runs: 2, Running: true},
		{Label: "com.apple.mobileassetd", IdleExits: 3},
		{Label: "com.apple.rapportd", Slimmed: true, Refused: []simslim.AutoClient{{Name: "sharingd"}, {Name: "locationd"}}},
	}}
	var b bytes.Buffer
	printAutoReport(&b, rep)
	out := b.String()
	for _, want := range []string{
		"com.apple.apsd (slimmed)  Probe.app  1",
		"stopped",
		"com.apple.geod            Probe.app  2",
		"running",
		"1 more on-demand services started for system processes",
		"1 slimmed services refused system processes",
		"simslim on U --except store",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in:\n%s", want, out)
		}
	}
	if strings.Contains(out, "mobileassetd") {
		t.Errorf("a service no app used is listed:\n%s", out)
	}
	b.Reset()
	printAutoReport(&b, simslim.AutoReport{})
	if !strings.Contains(b.String(), "Nothing logged") {
		t.Errorf("empty report: %q", b.String())
	}
}
