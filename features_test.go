package simslim

import (
	"reflect"
	"testing"
)

func TestFeatureLabelsAreManaged(t *testing.T) {
	managed := managedSet()
	for _, f := range Features {
		if len(f.Labels) == 0 {
			t.Errorf("feature %q has no labels", f.ID)
		}
		for _, l := range f.Labels {
			if !managed[l] {
				t.Errorf("feature %q names unmanaged daemon %q", f.ID, l)
			}
		}
	}
}

func TestFeatureIDsAreUniqueAndNamed(t *testing.T) {
	seen := map[string]bool{}
	for _, f := range Features {
		if f.ID == "" {
			t.Error("a feature has an empty ID")
		}
		if f.Name == "" {
			t.Errorf("feature %q has no name", f.ID)
		}
		if seen[f.ID] {
			t.Errorf("duplicate feature ID %q", f.ID)
		}
		seen[f.ID] = true
	}
}

func TestResolveFeatures(t *testing.T) {
	got, err := ResolveFeatures([]string{"push", "storekit"})
	if err != nil {
		t.Fatalf("ResolveFeatures() error = %v", err)
	}
	if len(got) != 2 || got[0].ID != "push" || got[1].ID != "storekit" {
		t.Errorf("resolveFeatures = %v, want [push storekit]", got)
	}
	if _, err := ResolveFeatures([]string{"push", "nope"}); err == nil {
		t.Error("ResolveFeatures(unknown) error = nil, want error")
	}
}

func TestGameCenterDiagnosesLegacyDisabledGamed(t *testing.T) {
	features, err := ResolveFeatures([]string{"game-center"})
	if err != nil {
		t.Fatalf("ResolveFeatures(game-center) error = %v", err)
	}
	if !DiagnoseFeatures(features, map[string]bool{}).OK {
		t.Error("game-center should be healthy with gamed enabled")
	}
	report := DiagnoseFeatures(features, map[string]bool{"com.apple.gamed": true})
	if report.OK || len(report.Features) != 1 || !reflect.DeepEqual(report.Features[0].Disabled, []string{"com.apple.gamed"}) {
		t.Errorf("doctor must still report legacy disabled gamed: %+v", report)
	}
}

func TestWidgetsDiagnoseDisabledNavd(t *testing.T) {
	features, err := ResolveFeatures([]string{"widgets"})
	if err != nil {
		t.Fatalf("ResolveFeatures(widgets) error = %v", err)
	}
	if !DiagnoseFeatures(features, map[string]bool{}).OK {
		t.Error("widgets should be healthy with navd enabled")
	}
	report := DiagnoseFeatures(features, map[string]bool{"com.apple.navd": true})
	if report.OK || len(report.Features) != 1 || !reflect.DeepEqual(report.Features[0].Disabled, []string{"com.apple.navd"}) {
		t.Errorf("doctor must report widgets kept without navd: %+v", report)
	}
	if DiagnoseFeatures(features, map[string]bool{"com.apple.linkd": true}).OK {
		t.Error("doctor must report widgets kept without linkd: widget buttons fail")
	}
}

func TestFilesRecentsDiagnoseDisabledSearchd(t *testing.T) {
	features, err := ResolveFeatures([]string{"files-recents"})
	if err != nil {
		t.Fatalf("ResolveFeatures(files-recents) error = %v", err)
	}
	if !DiagnoseFeatures(features, map[string]bool{"com.apple.searchtoold": true}).OK {
		t.Error("files-recents should be healthy with searchd enabled")
	}
	report := DiagnoseFeatures(features, map[string]bool{"com.apple.searchd": true})
	if report.OK || len(report.Features) != 1 || !reflect.DeepEqual(report.Features[0].Disabled, []string{"com.apple.searchd"}) {
		t.Errorf("doctor must report Files Recents without searchd: %+v", report)
	}
}

func TestSlimProfileReportsMDMAndAppClipsUntilExcepted(t *testing.T) {
	features, err := ResolveFeatures([]string{"mdm", "app-clips"})
	if err != nil {
		t.Fatalf("ResolveFeatures(mdm, app-clips) error = %v", err)
	}
	if report := DiagnoseFeatures(features, (Profile{}).Desired()); report.OK {
		t.Errorf("a full slim profile must break MDM and App Clips: %+v", report)
	}
	kept := Profile{ExceptCategories: map[string]bool{"mdm": true, "other": true}}
	if report := DiagnoseFeatures(features, kept.Desired()); !report.OK {
		t.Errorf("--except mdm,other must keep MDM and App Clips: %+v", report)
	}
}

func TestDiagnoseFeatures(t *testing.T) {
	features, err := ResolveFeatures([]string{"push", "storekit", "universal-links"})
	if err != nil {
		t.Fatalf("ResolveFeatures() error = %v", err)
	}

	t.Run("all healthy on a stock device", func(t *testing.T) {
		report := DiagnoseFeatures(features, map[string]bool{})
		if !report.OK {
			t.Errorf("OK = false, want true for %v", report.Features)
		}
	})

	t.Run("a disabled daemon breaks its feature", func(t *testing.T) {
		disabled := map[string]bool{"com.apple.storekitd": true}
		report := DiagnoseFeatures(features, disabled)
		if report.OK {
			t.Error("OK = true, want false when storekitd is disabled")
		}
		byID := map[string]FeatureStatus{}
		for _, f := range report.Features {
			byID[f.ID] = f
		}
		if byID["storekit"].OK {
			t.Error("storekit reported OK despite storekitd disabled")
		}
		if !reflect.DeepEqual(byID["storekit"].Disabled, []string{"com.apple.storekitd"}) {
			t.Errorf("storekit.Disabled = %v, want [com.apple.storekitd]", byID["storekit"].Disabled)
		}
		if !byID["push"].OK || !byID["universal-links"].OK {
			t.Error("unrelated features should stay OK")
		}
	})

	t.Run("any disabled backing daemon breaks a multi-daemon feature", func(t *testing.T) {
		spotlight, _ := ResolveFeatures([]string{"spotlight"})
		report := DiagnoseFeatures(spotlight, map[string]bool{"com.apple.searchtoold": true})
		if report.OK {
			t.Error("spotlight reported OK with searchtoold disabled")
		}
	})
}
