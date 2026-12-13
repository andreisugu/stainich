package api

// The three session operations the app still calls and Stainich did not answer:
// POST /api/sessions (a child session, used for casting), PUT /api/sessions/{id}
// (clear the pending-sync flag) and POST /api/sessions/{id}/lock. Listing,
// revoking one and revoking all already worked.

import (
	"net/http"
	"testing"
)

func TestCreateSessionEndpoint(t *testing.T) {
	srv, st := newSearchTestServer(t)
	token, userID := signUpAdmin(t, srv.URL)

	before, err := st.ListSessions(userID)
	if err != nil {
		t.Fatalf("list sessions: %v", err)
	}

	resp, body := w5DoJSON(t, http.MethodPost, srv.URL+"/api/sessions", token,
		map[string]any{"deviceType": "Cast", "deviceOS": "webOS"}, nil)
	w5RequireStatus(t, "create session", resp, http.StatusCreated)
	created := w5DecodeMap(t, body)
	childToken := w5StringField(t, created, "token")
	childID := w5StringField(t, created, "id")
	if childToken == "" {
		t.Fatalf("created session has no token: %#v", created)
	}
	if childID == "" {
		t.Fatalf("created session has no id: %#v", created)
	}
	// The caller is still the parent session, so the child is not "current"
	// (Immich's mapSession is called without the child id here).
	if created["current"] != false {
		t.Fatalf("created session current = %#v, want false", created["current"])
	}
	if got := w5StringField(t, created, "deviceOS"); got != "webOS" {
		t.Fatalf("deviceOS = %q, want webOS", got)
	}
	if got := w5StringField(t, created, "deviceType"); got != "Cast" {
		t.Fatalf("deviceType = %q, want Cast", got)
	}

	// The handed-out token has to be a working credential, which is the whole
	// point of the endpoint: the TV only gets this string.
	resp, body = w5DoJSON(t, http.MethodGet, srv.URL+"/api/sessions", childToken, nil, nil)
	w5RequireStatus(t, "list sessions with child token", resp, http.StatusOK)
	rows := w5DecodeArray(t, body)
	if len(rows) != len(before)+1 {
		t.Fatalf("session count = %d, want %d", len(rows), len(before)+1)
	}
	currentID := ""
	for _, row := range rows {
		entry, _ := row.(map[string]any)
		if entry["current"] == true {
			if currentID != "" {
				t.Fatalf("more than one session reported as current")
			}
			currentID, _ = entry["id"].(string)
		}
	}
	if currentID != childID {
		t.Fatalf("current session = %q, want the child %q", currentID, childID)
	}

	// Unauthenticated callers cannot mint sessions.
	resp, _ = w5DoJSON(t, http.MethodPost, srv.URL+"/api/sessions", "",
		map[string]any{"deviceType": "Cast"}, nil)
	w5RequireStatus(t, "unauthenticated create session", resp, http.StatusUnauthorized)
}

func TestUpdateSessionPendingSync(t *testing.T) {
	srv, st := newSearchTestServer(t)
	token, userID := signUpAdmin(t, srv.URL)

	sessions, err := st.ListSessions(userID)
	if err != nil || len(sessions) == 0 {
		t.Fatalf("list sessions: %v (%d rows)", err, len(sessions))
	}
	id := sessions[0].ID

	// The flag is stored as sent: true marks the session so its next sync is a
	// full re-send (Immich answers the same by sending SyncResetV1).
	resp, body := w5DoJSON(t, http.MethodPut, srv.URL+"/api/sessions/"+id, token,
		map[string]any{"isPendingSyncReset": true}, nil)
	w5RequireStatus(t, "update session", resp, http.StatusOK)
	updated := w5DecodeMap(t, body)
	if got := w5StringField(t, updated, "id"); got != id {
		t.Fatalf("updated session id = %q, want %q", got, id)
	}
	if updated["isPendingSyncReset"] != true {
		t.Fatalf("isPendingSyncReset = %#v, want true", updated["isPendingSyncReset"])
	}
	after, err := st.ListSessions(userID)
	if err != nil {
		t.Fatalf("relist sessions: %v", err)
	}
	if !after[0].IsPendingSync {
		t.Fatalf("store did not record the pending sync reset")
	}

	// Sending false clears the mark again.
	resp, body = w5DoJSON(t, http.MethodPut, srv.URL+"/api/sessions/"+id, token,
		map[string]any{"isPendingSyncReset": false}, nil)
	w5RequireStatus(t, "clear pending sync", resp, http.StatusOK)
	if got := w5DecodeMap(t, body)["isPendingSyncReset"]; got != false {
		t.Fatalf("isPendingSyncReset = %#v after clearing, want false", got)
	}
	after, err = st.ListSessions(userID)
	if err != nil {
		t.Fatalf("relist sessions: %v", err)
	}
	if after[0].IsPendingSync {
		t.Fatalf("store still reports a pending sync after clearing it")
	}

	// No fields to update is refused, as Immich does.
	resp, _ = w5DoJSON(t, http.MethodPut, srv.URL+"/api/sessions/"+id, token, map[string]any{}, nil)
	w5RequireStatus(t, "update with no fields", resp, http.StatusBadRequest)

	// An unknown session is a 404, not a silent success.
	resp, _ = w5DoJSON(t, http.MethodPut, srv.URL+"/api/sessions/does-not-exist", token,
		map[string]any{"isPendingSyncReset": true}, nil)
	w5RequireStatus(t, "update unknown session", resp, http.StatusNotFound)

	// Unauthenticated callers cannot touch a session.
	resp, _ = w5DoJSON(t, http.MethodPut, srv.URL+"/api/sessions/"+id, "",
		map[string]any{"isPendingSyncReset": true}, nil)
	w5RequireStatus(t, "unauthenticated update", resp, http.StatusUnauthorized)
}

func TestLockSessionEndpoint(t *testing.T) {
	srv, st := newSearchTestServer(t)
	token, userID := signUpAdmin(t, srv.URL)

	sessions, err := st.ListSessions(userID)
	if err != nil || len(sessions) == 0 {
		t.Fatalf("list sessions: %v (%d rows)", err, len(sessions))
	}
	id := sessions[0].ID
	if err := st.SetSessionElevated(id, true); err != nil {
		t.Fatalf("elevate session: %v", err)
	}

	resp, _ := w5DoJSON(t, http.MethodPost, srv.URL+"/api/sessions/"+id+"/lock", token, nil, nil)
	w5RequireStatus(t, "lock session", resp, http.StatusNoContent)

	after, err := st.ListSessions(userID)
	if err != nil {
		t.Fatalf("relist sessions: %v", err)
	}
	if after[0].IsElevated {
		t.Fatalf("session is still elevated after locking it")
	}

	// Locking a session that does not exist is a 404.
	resp, _ = w5DoJSON(t, http.MethodPost, srv.URL+"/api/sessions/does-not-exist/lock", token, nil, nil)
	w5RequireStatus(t, "lock unknown session", resp, http.StatusNotFound)

	// Unauthenticated callers cannot lock anything.
	resp, _ = w5DoJSON(t, http.MethodPost, srv.URL+"/api/sessions/"+id+"/lock", "", nil, nil)
	w5RequireStatus(t, "unauthenticated lock", resp, http.StatusUnauthorized)
}
