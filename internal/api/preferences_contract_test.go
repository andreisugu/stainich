package api

import (
	"reflect"
	"testing"
)

// TestDefaultPreferencesMatchImmichV400 pins the response shape of
// GET /api/users/me/preferences to the Immich v4.0.0 defaults
// (server/src/utils/preferences.ts getDefaultPreferences).
//
// The generated Dart UserPreferencesResponseDto marks every top-level section
// and many nested fields as required. A missing required key makes the mobile
// app fail to deserialize the response, so this is a hard contract.
func TestDefaultPreferencesMatchImmichV342(t *testing.T) {
	prefs := defaultPreferences()

	wantTop := []string{
		"albums", "appriseNotifications", "cast", "download", "emailNotifications", "folders", "memories",
		"people", "purchase", "ratings", "recentlyAdded", "sharedLinks", "tags",
	}
	if len(prefs) != len(wantTop) {
		t.Fatalf("top-level keys = %d, want %d: %v", len(prefs), len(wantTop), prefs)
	}
	for _, key := range wantTop {
		if _, ok := prefs[key].(map[string]any); !ok {
			t.Fatalf("missing or non-object section %q: %#v", key, prefs[key])
		}
	}

	want := map[string]map[string]any{
		"albums": {"defaultAssetOrder": "desc"},
		"appriseNotifications": {
			"enabled": false, "tags": []any{}, "albumInvite": false, "albumUpdate": false,
			"tag": "", "urls": []any{}, "useServerConfig": false,
		},
		"cast":               {"gCastEnabled": false},
		"download":           {"archiveSize": int64(4 * 1024 * 1024 * 1024), "includeEmbeddedVideos": false},
		"emailNotifications": {"enabled": true, "albumInvite": true, "albumUpdate": true},
		"folders":            {"enabled": false, "sidebarWeb": false},
		"memories":           {"enabled": true, "sidebarWeb": false, "duration": 5},
		"people":             {"enabled": true, "sidebarWeb": false, "minimumFaces": 3, "updateStrategy": "everyone"},
		"purchase":           {"showSupportBadge": true, "hideBuyButtonUntil": "2022-02-12T00:00:00.000Z"},
		"ratings":            {"enabled": false},
		"recentlyAdded":      {"sidebarWeb": false},
		"sharedLinks":        {"enabled": true, "sidebarWeb": false},
		"tags":               {"enabled": false, "sidebarWeb": false},
	}

	for section, fields := range want {
		got := prefs[section].(map[string]any)
		for key, value := range fields {
			gotValue, ok := got[key]
			if !ok {
				t.Errorf("%s.%s is missing", section, key)
				continue
			}
			if !reflect.DeepEqual(gotValue, value) {
				t.Errorf("%s.%s = %#v, want %#v", section, key, gotValue, value)
			}
		}
	}

	// Fields that must not be advertised: these were the old Stainich-only keys.
	for _, stale := range []string{"sharing", "avatar"} {
		if _, ok := prefs[stale]; ok {
			t.Errorf("stale non-Immich preference section %q is present", stale)
		}
	}
}
