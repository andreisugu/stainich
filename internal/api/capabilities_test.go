package api

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

// serverFeatureFlags is ServerFeaturesDto from the legacy reference, in schema
// order. The client decodes the object as a whole, so every key must be present
// and boolean; v4's feature-level additions are checked separately below.
var serverFeatureFlags = []string{
	"smartSearch", "duplicateDetection", "configFile", "facialRecognition",
	"map", "backups", "trash", "reverseGeocoding", "importFaces", "oauth",
	"oauthAutoLaunch", "passwordLogin", "sidecar", "search", "email", "ocr",
	"realtimeTranscoding",
}

// getServerJSON drives the discovery endpoints through the real mux. They need
// no store, storage or auth, so the capability advert is tested exactly as a
// client sees it.
func getServerJSON(t *testing.T, h http.Handler, path string) map[string]any {
	t.Helper()
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET %s: status = %d, want %d", path, rec.Code, http.StatusOK)
	}
	return w5DecodeMap(t, rec.Body.Bytes())
}

// TestServerFeaturesReportsImplementedCapabilities pins the advert the mobile
// app reads. duplicateDetection drives the pre-upload bulk check; passwordLogin
// must stay true because the feature level is deliberately password-only.
func TestServerFeaturesReportsImplementedCapabilities(t *testing.T) {
	h := New(Deps{})
	features := getServerJSON(t, h, "/api/server/features")
	for _, name := range serverFeatureFlags {
		value, ok := features[name]
		if !ok {
			t.Errorf("features missing %q", name)
			continue
		}
		if _, isBool := value.(bool); !isBool {
			t.Errorf("features[%q] = %#v, want bool", name, value)
		}
	}
	if len(features) != len(serverFeatureFlags) {
		t.Errorf("features has %d keys, want %d", len(features), len(serverFeatureFlags))
	}
	if features["duplicateDetection"] != true {
		t.Errorf("duplicateDetection = %#v, want true: POST /api/assets/bulk-upload-check answers per asset",
			features["duplicateDetection"])
	}
	if features["passwordLogin"] != true {
		t.Errorf("passwordLogin = %#v, want true", features["passwordLogin"])
	}
	// Worker-backed capabilities are advertised only now that a worker can
	// actually produce the data they promise.
	for _, name := range []string{"facialRecognition", "smartSearch", "ocr"} {
		if features[name] != true {
			t.Errorf("%s = %#v, want true: worker queue + endpoints are implemented", name, features[name])
		}
	}

	version := getServerJSON(t, h, "/api/server/version")
	if version["featureLevel"] != float64(ImmichFeatureLevel) {
		t.Errorf("version featureLevel = %#v, want %d", version["featureLevel"], ImmichFeatureLevel)
	}
	if version["major"] != float64(ImmichMajor) ||
		version["minor"] != float64(ImmichMinor) ||
		version["patch"] != float64(ImmichPatch) {
		t.Errorf("version = %#v, want %d.%d.%d", version, ImmichMajor, ImmichMinor, ImmichPatch)
	}
}

// TestAdvertisedCapabilitiesHaveRoutes keeps every advertised capability tied
// to the route it promises. Adding passkey routes without raising featureLevel
// hides a working feature; raising it without the routes makes the app call a
// 404. duplicateDetection is held to the same rule against the bulk check.
func TestAdvertisedCapabilitiesHaveRoutes(t *testing.T) {
	h := New(Deps{})
	features := getServerJSON(t, h, "/api/server/features")

	duplicateFlag, _ := features["duplicateDetection"].(bool)
	hasBulkCheck := h.mux.hasPattern("POST /api/assets/bulk-upload-check")
	if duplicateFlag != hasBulkCheck {
		t.Fatalf("features.duplicateDetection = %t but bulk-upload-check route present = %t",
			duplicateFlag, hasBulkCheck)
	}

	claimsPasskeys := ImmichFeatureLevel >= ServerFeatureLevelPasskeys
	passkeyRoutes := append(h.mux.patternContains("passkey"), h.mux.patternContains("webauthn")...)
	if claimsPasskeys != (len(passkeyRoutes) > 0) {
		t.Fatalf("featureLevel = %d (claims passkeys = %t) but passkey routes = %v",
			ImmichFeatureLevel, claimsPasskeys, passkeyRoutes)
	}
	claimsAlbumPinning := ImmichFeatureLevel >= ServerFeatureLevelAlbumPinning
	hasAlbumPatch := h.mux.hasPattern("PATCH /api/albums/{id}")
	if claimsAlbumPinning && !hasAlbumPatch {
		t.Fatalf("featureLevel = %d advertises album pinning without PATCH /api/albums/{id}", ImmichFeatureLevel)
	}
	if ImmichFeatureLevel > ServerFeatureLevelResumableUploads {
		t.Fatalf("featureLevel = %d is above the highest defined level %d",
			ImmichFeatureLevel, ServerFeatureLevelResumableUploads)
	}
}
