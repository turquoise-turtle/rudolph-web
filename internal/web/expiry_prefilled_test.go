package web_test

// A machine rule's expiry box starts filled in with 24h, the CLI's default, rather than showing it only as
// a placeholder: the owner (2026-12-02) read the empty box as "never expires". Every add-rule form for one Mac
// has it. A box cleared on purpose is refused (owner, 2026-12-02: "Refuse it") rather than read as 24h or as never,
// since either reading surprises someone; never stays one word to type.

import (
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"testing"

	"github.com/turquoise-turtle/rudolph-web/internal/auth"
)

func TestExpiryPrefilled_MachineFormsStartAt24h(t *testing.T) {
	a := newEditApp(t, celStore(), true)
	admin := a.cookie(t, auth.RoleAdmin)
	input := regexp.MustCompile(`<input[^>]*name="expires"[^>]*>`)
	value := regexp.MustCompile(`\svalue="24h"`)
	for _, path := range []string{"/machines/" + editMachine, "/admin/rules/new?signing_id=" + url.QueryEscape(celProfiles)} {
		rec := a.get(t, path, admin)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s: status %d", path, rec.Code)
		}
		boxes := input.FindAllString(rec.Body.String(), -1)
		if path == "/machines/"+editMachine && len(boxes) == 0 {
			t.Fatalf("%s: no expires box", path)
		}
		for _, b := range boxes {
			if !value.MatchString(b) {
				t.Errorf("%s: expires box %s does not start filled in with 24h", path, b)
			}
		}
	}
}

func TestExpiryPrefilled_BlankExpiryIsRefused(t *testing.T) {
	s := celStore()
	a := newEditApp(t, s, true)
	admin := a.cookie(t, auth.RoleAdmin)
	for _, blank := range []string{"", "   "} {
		form := url.Values{"target": {"machine"}, "machine": {editMachine}, "type": {"BINARY"}, "identifier": {editSHA},
			"policy": {"ALLOWLIST"}, "expires": {blank}}
		rec := a.post(t, "/admin/rules", form, admin, true)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("expires %q: status %d, want 400", blank, rec.Code)
		}
		if body := rec.Body.String(); !strings.Contains(body, "never") || !strings.Contains(body, "2h") {
			t.Errorf("expires %q: the refusal does not say to enter a duration or never:\n%s", blank, body)
		}
		if got := rulesOf(t, s, "machine"); len(got) != 0 {
			t.Fatalf("expires %q: a refused rule was written: %+v", blank, got)
		}
	}
	// A missing field, as from a client that never sent the box, is refused the same way.
	form := url.Values{"target": {"machine"}, "machine": {editMachine}, "type": {"BINARY"}, "identifier": {editSHA}, "policy": {"ALLOWLIST"}}
	if rec := a.post(t, "/admin/rules", form, admin, true); rec.Code != http.StatusBadRequest {
		t.Errorf("no expires field: status %d, want 400", rec.Code)
	}
	// 24h, as the box starts, and never still work.
	for _, ok := range []string{"24h", "never"} {
		form.Set("expires", ok)
		form.Set("identifier", strings.Repeat(map[string]string{"24h": "cd", "never": "ef"}[ok], 32))
		if rec := a.post(t, "/admin/rules", form, admin, true); rec.Code != http.StatusSeeOther {
			t.Errorf("expires %q: status %d, want 303\n%s", ok, rec.Code, rec.Body.String())
		}
	}
}
