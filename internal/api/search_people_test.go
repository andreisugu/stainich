package api

// Person search and random search. Both are additive endpoints the mobile app
// calls from the search tab (type a person's name, or shuffle the timeline), and
// both were absent while /people listing and smart search already worked.

import (
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/andreisugu/stainich/internal/config"
	"github.com/andreisugu/stainich/internal/media"
	"github.com/andreisugu/stainich/internal/storage"
	"github.com/andreisugu/stainich/internal/store"
)

// newSearchTestServer builds the same stack api_test.go uses: real HTTP, SQLite
// on disk, in-memory WebDAV.
func newSearchTestServer(t *testing.T) (*httptest.Server, *store.Store) {
	t.Helper()
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "stainich.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	cfg := &config.Config{
		DataDir:           dir,
		UploadPrefix:      "immich/library",
		StreamBaseURL:     "https://media.example.com/stream",
		StreamTTLSeconds:  21600,
		DefaultStreamMode: "auto",
	}
	secrets := config.Secrets{WebDAVUser: "stainich", WebDAVPass: "secret"}
	if err := cfg.SaveSecrets(secrets); err != nil {
		t.Fatalf("save secrets: %v", err)
	}
	mock := w5NewMockDAV()
	t.Cleanup(mock.close)
	dav, err := storage.NewClient(mock.srv.URL, secrets.WebDAVUser, secrets.WebDAVPass,
		cfg.StreamBaseURL, "test-stream-secret", 6*time.Hour)
	if err != nil {
		t.Fatalf("new webdav client: %v", err)
	}
	handler := New(Deps{
		Config:  cfg,
		Secrets: &secrets,
		Store:   st,
		Storage: dav,
		Thumbs:  media.NewThumbCache(filepath.Join(dir, "thumbs")),
	})
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	return srv, st
}

func signUpAdmin(t *testing.T, base string) (token, userID string) {
	t.Helper()
	resp, _ := w5DoJSON(t, http.MethodPost, base+"/api/auth/admin-sign-up", "",
		map[string]any{"email": "search@example.com", "password": "password123", "name": "Search"}, nil)
	w5RequireStatus(t, "admin sign up", resp, http.StatusCreated, http.StatusOK)
	resp, body := w5DoJSON(t, http.MethodPost, base+"/api/auth/login", "",
		map[string]any{"email": "search@example.com", "password": "password123"}, nil)
	w5RequireStatus(t, "login", resp, http.StatusOK, http.StatusCreated)
	payload := w5DecodeMap(t, body)
	token, _ = payload["accessToken"].(string)
	userID, _ = payload["userId"].(string)
	if token == "" || userID == "" {
		t.Fatalf("login payload = %#v", payload)
	}
	return token, userID
}

func TestSearchPersonByName(t *testing.T) {
	srv, st := newSearchTestServer(t)
	token, userID := signUpAdmin(t, srv.URL)

	mk := func(name string, hidden bool) {
		t.Helper()
		if err := st.UpsertPerson(&store.Person{OwnerID: userID, Name: name, IsHidden: hidden}); err != nil {
			t.Fatalf("upsert person %q: %v", name, err)
		}
	}
	mk("Alessandra Liceu", false)
	mk("Zinedine Zidane", false)
	mk("Hidden Person", true)

	// Case-insensitive substring, as Immich's search box expects.
	resp, body := w5Do(t, http.MethodGet, srv.URL+"/api/search/person?name=zidane", token, nil, nil)
	w5RequireStatus(t, "search person", resp, http.StatusOK)
	got := w5DecodeArray(t, body)
	if len(got) != 1 {
		t.Fatalf("search person returned %d rows, want 1: %s", len(got), body)
	}
	first, _ := got[0].(map[string]any)
	if first["name"] != "Zinedine Zidane" {
		t.Fatalf("row = %#v", first)
	}
	for _, field := range []string{"id", "name", "isHidden", "isFavorite", "thumbnailPath", "updatedAt"} {
		if _, ok := first[field]; !ok {
			t.Fatalf("person row missing %q: %#v", field, first)
		}
	}

	// Hidden people stay out unless the caller asks for them.
	resp, body = w5Do(t, http.MethodGet, srv.URL+"/api/search/person?name=hidden", token, nil, nil)
	w5RequireStatus(t, "search person hidden default", resp, http.StatusOK)
	if rows := w5DecodeArray(t, body); len(rows) != 0 {
		t.Fatalf("hidden person leaked into default search: %s", body)
	}
	resp, body = w5Do(t, http.MethodGet,
		srv.URL+"/api/search/person?name=hidden&withHidden=true", token, nil, nil)
	w5RequireStatus(t, "search person withHidden", resp, http.StatusOK)
	if rows := w5DecodeArray(t, body); len(rows) != 1 {
		t.Fatalf("withHidden search returned %d rows, want 1: %s", len(rows), body)
	}

	// The query parameter is required by the spec.
	resp, _ = w5Do(t, http.MethodGet, srv.URL+"/api/search/person", token, nil, nil)
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("missing name = %d, want 400", resp.StatusCode)
	}
}

func TestSearchRandomReturnsLibraryAsset(t *testing.T) {
	srv, _ := newSearchTestServer(t)
	token, _ := signUpAdmin(t, srv.URL)

	ids := make([]string, 0, 3)
	for i := 0; i < 3; i++ {
		resp, body := w5MultipartUpload(t, srv.URL+"/api/assets", token,
			"random-"+strings.Repeat("x", i+1)+".jpg", time.Now().UTC().Add(time.Duration(i)*time.Minute),
			w5JPEG(t, uint8(10*i), 40, 80), nil)
		w5RequireStatus(t, "upload", resp, http.StatusCreated)
		ids = append(ids, w5StringField(t, w5DecodeMap(t, body), "id"))
	}

	seen := map[string]bool{}
	for i := 0; i < 12; i++ {
		resp, body := w5DoJSON(t, http.MethodPost, srv.URL+"/api/search/random", token,
			map[string]any{"size": 1}, nil)
		w5RequireStatus(t, "random search", resp, http.StatusOK)
		asset := w5DecodeMap(t, body)
		id, _ := asset["id"].(string)
		if id == "" {
			t.Fatalf("random search row has no id: %s", body)
		}
		if _, ok := asset["originalFileName"]; !ok {
			t.Fatalf("random search row is not an asset: %s", body)
		}
		seen[id] = true
	}
	if len(seen) < 2 {
		t.Fatalf("12 random draws hit only %d assets, want variety: %v", len(seen), seen)
	}
	for id := range seen {
		found := false
		for _, want := range ids {
			if id == want {
				found = true
			}
		}
		if !found {
			t.Fatalf("random search returned foreign asset %q", id)
		}
	}

	// isFavorite narrows the draw to the favourite asset only.
	fav := ids[1]
	resp, _ := w5DoJSON(t, http.MethodPut, srv.URL+"/api/assets/"+fav, token,
		map[string]any{"isFavorite": true}, nil)
	w5RequireStatus(t, "favourite asset", resp, http.StatusOK)
	for i := 0; i < 6; i++ {
		resp, body := w5DoJSON(t, http.MethodPost, srv.URL+"/api/search/random", token,
			map[string]any{"size": 1, "isFavorite": true}, nil)
		w5RequireStatus(t, "random favourite", resp, http.StatusOK)
		if id, _ := w5DecodeMap(t, body)["id"].(string); id != fav {
			t.Fatalf("isFavorite random returned %q, want %q", id, fav)
		}
	}
}

// TestSearchPersonMatchesInSQL keeps the person search off the full-table read.
// The search box calls this on every keystroke, and the handler used to load
// every person the owner had and filter them in Go: 14k+ rows scanned,
// allocated, and thrown away per keystroke to answer with a handful of names.
func TestSearchPersonMatchesInSQL(t *testing.T) {
	log := installQueryCounter(t)
	fx := newHardeningServer(t)
	warmCaller(t, fx)

	for _, person := range []struct {
		name   string
		hidden bool
	}{
		{"Zinedine Zidane", false},
		{"Alessandra Liceu", false},
		{"Hidden Zidane", true},
	} {
		if err := fx.st.UpsertPerson(&store.Person{
			OwnerID: fx.userID, Name: person.name, IsHidden: person.hidden,
		}); err != nil {
			t.Fatalf("upsert person %q: %v", person.name, err)
		}
	}

	log.reset()
	resp, body := w5Do(t, http.MethodGet, fx.srv.URL+"/api/search/person?name=ZIDANE", fx.token, nil, nil)
	w5RequireStatus(t, "search person", resp, http.StatusOK)
	rows := w5DecodeArray(t, body)
	if len(rows) != 1 {
		t.Fatalf("case-insensitive substring search returned %d rows, want 1: %s", len(rows), body)
	}
	row, _ := rows[0].(map[string]any)
	if row["name"] != "Zinedine Zidane" {
		t.Fatalf("search row = %#v", row)
	}

	// The match and the cap both belong to the statement: a handler that still
	// read every person would issue the same number of statements but no
	// LIMIT and no name predicate.
	queries := log.statements()
	if got := countStatements(queries, "instr(lower(p.name)"); got != 2 {
		t.Fatalf("search issued %d name-filtered statements, want 2 (count + page): %v", got, queries)
	}
	if got := countStatements(queries, "LIMIT ? OFFSET ?"); got != 1 {
		t.Fatalf("search issued %d paged statements, want 1: %v", got, queries)
	}
	if got := countStatements(queries, "FROM people p"); got != 2 {
		t.Fatalf("search issued %d people statements, want 2: %v", got, queries)
	}

	// Hidden people stay out by default and come back when asked for.
	resp, body = w5Do(t, http.MethodGet, fx.srv.URL+"/api/search/person?name=zidane&withHidden=true", fx.token, nil, nil)
	w5RequireStatus(t, "search person with hidden", resp, http.StatusOK)
	if rows := w5DecodeArray(t, body); len(rows) != 2 {
		t.Fatalf("withHidden search returned %d rows, want 2: %s", len(rows), body)
	}

	// No match is an empty array, never null: the client iterates it directly.
	resp, body = w5Do(t, http.MethodGet, fx.srv.URL+"/api/search/person?name=nobody-here", fx.token, nil, nil)
	w5RequireStatus(t, "search person without matches", resp, http.StatusOK)
	if got := strings.TrimSpace(string(body)); got != "[]" {
		t.Fatalf("empty search body = %q, want []", got)
	}
}
