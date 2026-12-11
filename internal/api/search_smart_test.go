package api

// Smart search with no embedding worker must still honour the query. It used to
// re-read the request body after it had already been parsed, which yields an
// empty request and therefore an unfiltered listing: asking for "cat" returned
// the whole library.

import (
	"net/http"
	"strings"
	"testing"
	"time"
)

func TestSmartSearchKeepsQueryWithoutWorker(t *testing.T) {
	srv, _ := newSearchTestServer(t)
	token, _ := signUpAdmin(t, srv.URL)

	for i, name := range []string{"kitchen-cat.jpg", "beach-sunset.jpg"} {
		resp, _ := w5MultipartUpload(t, srv.URL+"/api/assets", token, name,
			time.Now().UTC(), w5JPEG(t, uint8(20+40*i), 40, 80), nil)
		w5RequireStatus(t, "upload "+name, resp, http.StatusCreated, http.StatusOK)
	}

	for _, route := range []string{"/api/search/metadata", "/api/search/smart"} {
		resp, body := w5DoJSON(t, http.MethodPost, srv.URL+route, token,
			map[string]any{"query": "cat", "size": 10}, nil)
		w5RequireStatus(t, route, resp, http.StatusOK)
		assets := w5DecodeMap(t, body)["assets"].(map[string]any)
		total, _ := assets["total"].(float64)
		if total != 1 {
			t.Fatalf("%s total = %v, want 1 (query must survive the fallback): %s",
				route, total, body)
		}
		items, _ := assets["items"].([]any)
		if len(items) != 1 {
			t.Fatalf("%s items = %d, want 1", route, len(items))
		}
		first, _ := items[0].(map[string]any)
		if name, _ := first["originalFileName"].(string); !strings.Contains(name, "cat") {
			t.Fatalf("%s returned %q, want the cat", route, name)
		}
	}
}
