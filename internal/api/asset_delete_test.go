package api

// The asset-file delete: trash-only, idempotent, and flagged offline afterwards.

import (
	"net/http"
	"testing"
)

func TestDeleteAssetFile(t *testing.T) {
	srv, _ := newSearchTestServer(t)
	token, _ := signUpAdmin(t, srv.URL)
	assetID := w5UploadAsset(t, srv.URL, token, "delete-me.jpg", 39)

	// A live asset refuses: this endpoint is for reclaiming space in the trash.
	resp, _ := w5DoJSON(t, http.MethodDelete, srv.URL+"/api/asset-files/"+assetID, token, nil, nil)
	w5RequireStatus(t, "delete file of a live asset", resp, http.StatusConflict)

	// Trash it, then the file can go.
	resp, _ = w5DoJSON(t, http.MethodDelete, srv.URL+"/api/assets", token,
		map[string]any{"ids": []string{assetID}}, nil)
	w5RequireStatus(t, "trash the asset", resp, http.StatusNoContent, http.StatusOK)

	resp, _ = w5DoJSON(t, http.MethodDelete, srv.URL+"/api/asset-files/"+assetID, token, nil, nil)
	w5RequireStatus(t, "delete the file", resp, http.StatusNoContent)

	// The asset is now flagged offline, which is how the app learns the file is
	// gone while the row stays for trash, albums and faces.
	resp, body := w5DoJSON(t, http.MethodGet, srv.URL+"/api/assets/"+assetID, token, nil, nil)
	w5RequireStatus(t, "asset after file delete", resp, http.StatusOK)
	if offline, _ := w5DecodeMap(t, body)["isOffline"].(bool); !offline {
		t.Fatalf("asset not flagged offline after its file was deleted")
	}

	// Repeating the call is not an error: the file is already absent.
	resp, _ = w5DoJSON(t, http.MethodDelete, srv.URL+"/api/asset-files/"+assetID, token, nil, nil)
	w5RequireStatus(t, "delete the file twice", resp, http.StatusNoContent)

	// The edited variant resolves to the same asset and deletes the same object.
	resp, _ = w5DoJSON(t, http.MethodDelete, srv.URL+"/api/asset-files/"+assetID+"-edited", token, nil, nil)
	w5RequireStatus(t, "delete via the edited id", resp, http.StatusNoContent)

	// Guards.
	resp, _ = w5DoJSON(t, http.MethodDelete,
		srv.URL+"/api/asset-files/00000000-0000-4000-8000-000000000000", token, nil, nil)
	w5RequireStatus(t, "delete unknown file", resp, http.StatusNotFound)
	resp, _ = w5DoJSON(t, http.MethodDelete, srv.URL+"/api/asset-files/"+assetID, "", nil, nil)
	w5RequireStatus(t, "unauthenticated delete", resp, http.StatusUnauthorized)
}
