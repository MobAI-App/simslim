package simslim

import (
	"reflect"
	"strings"
	"testing"
)

// forbiddenLabels deadlock or wedge a simulator when disabled and must never be
// managed. nanoregistryd wedges CoreSimulator so every simctl operation hangs;
// sleepd makes SpringBoard retry-storm itself to death; the rest were observed
// to break boot. They are deliberately absent from Categories.
var forbiddenLabels = []string{
	"com.apple.nanoregistryd",
	"com.apple.nanoregistrylaunchd",
	"com.apple.nanoprefsyncd.2",
	"com.apple.nanotimekitcompaniond",
	"com.apple.nanobackupd",
	"com.apple.sleepd",
	"com.apple.appprotectiond",
	"com.apple.ManagedSettingsAgent",
	"com.apple.managedconfiguration.profiled",
	"com.apple.mobiletimerd",
	"com.apple.routined",
	"com.apple.biomed",
	"com.apple.biomesyncd",
	"com.apple.dmd",
	"com.apple.donotdisturbd",
}

func TestManagedExcludesForbidden(t *testing.T) {
	managed := managedSet()
	for _, l := range forbiddenLabels {
		if managed[l] {
			t.Errorf("forbidden daemon %q is in a category; it must never be managed", l)
		}
	}
}

// These are the launchd or bundle identifiers behind the live processes cited
// in issue #30. None is part of a full slim profile: required and unsafe
// services stay up, and system apps/extensions are not managed launchd labels.
func TestFullProfileDoesNotClaimUnmanagedProcesses(t *testing.T) {
	desired := (Profile{}).Desired()
	for _, label := range []string{
		"com.apple.routined",
		"com.apple.sharingd",
		"com.apple.locationd",
		"com.apple.eventkitsyncd",
		"com.apple.Spotlight",
		"com.apple.MercuryPoster",
		"com.apple.texttospeech.SiriAUSP",
	} {
		if desired[label] {
			t.Errorf("full profile claims live process %q is disabled", label)
		}
	}
}

// Labels may repeat across categories (a daemon can serve several features)
// but never within one category.
func TestNoDuplicateLabelsWithinCategory(t *testing.T) {
	for _, c := range Categories {
		seen := map[string]bool{}
		for _, l := range c.Labels {
			if seen[l] {
				t.Errorf("label %q appears twice in category %q", l, c.ID)
			}
			seen[l] = true
		}
	}
}

func TestDesiredKeepsSharedLabelsOfExceptedCategories(t *testing.T) {
	owners := map[string][]string{}
	for _, c := range Categories {
		for _, l := range c.Labels {
			owners[l] = append(owners[l], c.ID)
		}
	}
	sharedSeen := false
	for l, ids := range owners {
		if len(ids) < 2 {
			continue
		}
		sharedSeen = true
		for _, id := range ids {
			p := Profile{ExceptCategories: map[string]bool{id: true}, Keep: map[string]bool{}}
			if p.Desired()[l] {
				t.Errorf("--except %s should keep shared label %q enabled", id, l)
			}
		}
	}
	if !sharedSeen {
		t.Error("expected at least one shared label (the AMS payment-sheet daemons)")
	}
}

func TestEveryServiceHasShortDescription(t *testing.T) {
	known := map[string]bool{}
	for _, category := range Categories {
		if len(category.ServiceDescriptions) != len(category.Labels) {
			t.Errorf("category %q has %d labels but %d service descriptions", category.ID, len(category.Labels), len(category.ServiceDescriptions))
		}
		for _, label := range category.Labels {
			known[label] = true
			description, ok := category.ServiceDescriptions[label]
			if !ok || strings.TrimSpace(description) == "" {
				t.Errorf("service %q has no user-facing description", label)
			}
			if strings.ContainsAny(description, "\r\n") {
				t.Errorf("service %q description must stay on one logical line", label)
			}
			if len(description) > 90 {
				t.Errorf("service %q description is too long (%d characters)", label, len(description))
			}
		}
	}
	for label := range serviceDescriptionByLabel {
		if !known[label] {
			t.Errorf("description exists for unmanaged service %q", label)
		}
	}
}

func TestRequiredEnabledLabelsAreNeverSlimmed(t *testing.T) {
	slimmable := SlimmableSet()
	managed := managedSet()
	profile := Profile{ExceptCategories: map[string]bool{}, Keep: map[string]bool{}}
	desired := profile.Desired()
	for _, category := range Categories {
		for _, service := range category.AlwaysEnabled {
			if slimmable[service.Label] || desired[service.Label] {
				t.Errorf("required daemon %q is included in a slim profile", service.Label)
			}
			if !managed[service.Label] {
				t.Errorf("required daemon %q is missing from the repair allowlist", service.Label)
			}
			if service.Reason == "" {
				t.Errorf("required daemon %q has no user-facing reason", service.Label)
			}
		}
	}
}

func TestDeltaRepairsRequiredEnabledLabels(t *testing.T) {
	current := map[string]bool{"com.apple.sharingd": true}
	desired := Profile{ExceptCategories: map[string]bool{}, Keep: map[string]bool{}}.Desired()
	toDisable, toEnable := delta(current, desired, managedSet())
	if len(toDisable) == 0 {
		t.Fatal("full profile should still disable slimmable labels")
	}
	if !reflect.DeepEqual(toEnable, []string{"com.apple.sharingd"}) {
		t.Errorf("toEnable = %v, want [com.apple.sharingd]", toEnable)
	}
}

func TestGamedStaysEnabledForXCTest(t *testing.T) {
	const label = "com.apple.gamed"
	desired := (Profile{}).Desired()
	if SlimmableSet()[label] || desired[label] {
		t.Error("gamed must stay enabled: disabling it delays XCUITest app launches")
	}
	apps, ok := CategoryByID("apps")
	if !ok {
		t.Fatal("apps category is missing")
	}
	found := false
	for _, service := range apps.AlwaysEnabled {
		if service.Label == label && strings.TrimSpace(service.Reason) != "" {
			found = true
		}
	}
	if !found {
		t.Error("apps must explain why gamed stays enabled")
	}
	_, toEnable := delta(map[string]bool{label: true}, desired, managedSet())
	if !reflect.DeepEqual(toEnable, []string{label}) {
		t.Errorf("legacy disabled gamed repair = %v, want [%s]", toEnable, label)
	}
	for _, other := range []string{"com.apple.gamesaved", "com.apple.GameController.gamecontrollerd"} {
		if !desired[other] {
			t.Errorf("unrelated game service %q should remain slimmable", other)
		}
	}
}

func TestAssistantdStaysEnabledForSpotlight(t *testing.T) {
	const label = "com.apple.assistantd"
	desired := (Profile{}).Desired()
	if SlimmableSet()[label] || desired[label] {
		t.Error("assistantd must stay enabled: without its dictation service Spotlight leaks memory")
	}
	siri, ok := CategoryByID("siri")
	if !ok {
		t.Fatal("siri category is missing")
	}
	found := false
	for _, service := range siri.AlwaysEnabled {
		if service.Label == label && strings.TrimSpace(service.Reason) != "" {
			found = true
		}
	}
	if !found {
		t.Error("siri must explain why assistantd stays enabled")
	}
	_, toEnable := delta(map[string]bool{label: true}, desired, managedSet())
	if !reflect.DeepEqual(toEnable, []string{label}) {
		t.Errorf("legacy disabled assistantd repair = %v, want [%s]", toEnable, label)
	}
	for _, other := range []string{"com.apple.assistant_service", "com.apple.corespeechd", "com.apple.siriknowledged"} {
		if !desired[other] {
			t.Errorf("other Siri service %q should remain slimmable", other)
		}
	}
}

func TestWidgetsKeepNavdForMapsWidget(t *testing.T) {
	const label = "com.apple.navd"
	widgets := Profile{ExceptCategories: map[string]bool{"widgets": true}, Keep: map[string]bool{}}
	if widgets.Desired()[label] {
		t.Error("--except widgets must keep navd enabled: the Maps widget spins without it")
	}
	if !(Profile{}).Desired()[label] {
		t.Error("navd should remain slimmable when widgets are disabled")
	}
}

func TestWidgetsKeepLinkdForWidgetButtons(t *testing.T) {
	const label = "com.apple.linkd"
	widgets := Profile{ExceptCategories: map[string]bool{"widgets": true}, Keep: map[string]bool{}}
	if widgets.Desired()[label] {
		t.Error("--except widgets must keep linkd enabled: a widget button's App Intent fails without it")
	}
	if !(Profile{}).Desired()[label] {
		t.Error("linkd should remain slimmable when widgets are disabled")
	}
}

func TestCategoriesHaveUserImpactMetadata(t *testing.T) {
	for _, c := range Categories {
		if c.Downside == "" {
			t.Errorf("category %q has no downside description", c.ID)
		}
		if c.ApproxMemoryMB <= 0 {
			t.Errorf("category %q has invalid approximate memory %d MB", c.ID, c.ApproxMemoryMB)
		}
	}
}

func TestCategoryByID(t *testing.T) {
	for _, c := range Categories {
		got, ok := CategoryByID(c.ID)
		if !ok {
			t.Errorf("CategoryByID(%q) not found", c.ID)
			continue
		}
		if got.ID != c.ID {
			t.Errorf("CategoryByID(%q) returned category %q", c.ID, got.ID)
		}
	}
	if _, ok := CategoryByID("nope"); ok {
		t.Error("CategoryByID(\"nope\") should not resolve an unknown ID")
	}
}

func TestDelta(t *testing.T) {
	managed := map[string]bool{"a": true, "b": true, "c": true}
	cases := []struct {
		name             string
		current, desired map[string]bool
		wantDisable      []string
		wantEnable       []string
	}{
		{
			name:        "enable all from stock",
			current:     map[string]bool{},
			desired:     map[string]bool{"a": true, "b": true, "c": true},
			wantDisable: []string{"a", "b", "c"},
		},
		{
			name:       "restore all to stock",
			current:    map[string]bool{"a": true, "b": true, "c": true},
			desired:    map[string]bool{},
			wantEnable: []string{"a", "b", "c"},
		},
		{
			name:    "already in desired state",
			current: map[string]bool{"a": true, "b": true},
			desired: map[string]bool{"a": true, "b": true},
		},
		{
			name:        "profile edit adds and removes",
			current:     map[string]bool{"a": true, "b": true},
			desired:     map[string]bool{"b": true, "c": true},
			wantDisable: []string{"c"},
			wantEnable:  []string{"a"},
		},
		{
			name:    "unmanaged desired label is ignored",
			current: map[string]bool{},
			desired: map[string]bool{"x": true},
		},
		{
			name:    "unmanaged disabled label is left alone",
			current: map[string]bool{"x": true},
			desired: map[string]bool{},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			gotDisable, gotEnable := delta(tc.current, tc.desired, managed)
			if !equalSlices(gotDisable, tc.wantDisable) {
				t.Errorf("toDisable = %v, want %v", gotDisable, tc.wantDisable)
			}
			if !equalSlices(gotEnable, tc.wantEnable) {
				t.Errorf("toEnable = %v, want %v", gotEnable, tc.wantEnable)
			}
		})
	}
}

func equalSlices(a, b []string) bool {
	if len(a) == 0 && len(b) == 0 {
		return true
	}
	return reflect.DeepEqual(a, b)
}
