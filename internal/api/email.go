package api

import (
	"errors"
	"net/http"
	"strings"

	"github.com/andreisugu/stainich/internal/mailer"
)

// Optional outbound mail.
//
// The only mail route the API exposes is the admin page's "send test message"
// button. Everything else this server would mail — a scanner alert, a weekly
// digest — is a scheduled job, and both land on this same mailer.Config.
//
// The answer distinguishes three failures because an operator fixes them
// differently: no relay configured is a configuration mistake (400), a header
// value the mailer refused is a bad request (400), and a relay that would not
// take the message is 502 — the server is fine, the thing it talked to is not.

// handleAdminTestEmail answers POST /api/admin/notifications/test-email.
func (h *Handler) handleAdminTestEmail(w http.ResponseWriter, r *http.Request) {
	auth := h.requireAdmin(w, r)
	if auth == nil {
		return
	}
	if h.mailer == nil || !h.mailer.Enabled() {
		writeError(w, http.StatusBadRequest, "SMTP email is not configured")
		return
	}
	var body struct {
		To string `json:"to"`
	}
	// An omitted body is the normal case: the button reads the address off the
	// caller's own account. A body that is present but malformed is refused so a
	// typo does not silently mail the wrong person.
	if r.ContentLength != 0 {
		if err := readJSON(r, &body); err != nil {
			writeError(w, http.StatusBadRequest, "invalid request body")
			return
		}
	}
	to := strings.TrimSpace(body.To)
	if to == "" {
		if auth.User == nil {
			writeError(w, http.StatusBadRequest, "recipient is required")
			return
		}
		to = strings.TrimSpace(auth.User.Email)
	}
	if to == "" {
		writeError(w, http.StatusBadRequest, "recipient is required")
		return
	}
	if err := h.mailer.SendTest(r.Context(), to); err != nil {
		switch {
		case errors.Is(err, mailer.ErrHeaderInjection), errors.Is(err, mailer.ErrDisabled):
			writeError(w, http.StatusBadRequest, err.Error())
		default:
			writeError(w, http.StatusBadGateway, err.Error())
		}
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"message": "Test email sent", "to": to})
}
