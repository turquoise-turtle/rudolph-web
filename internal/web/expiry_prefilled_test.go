package web_test

// A machine rule's expiry box starts filled in with 24h, the expiry a blank box gives, rather than showing it only as
// a placeholder: the owner (2026-12-02) read the empty box as "never expires". Every add-rule form for one Mac
// has it, and the box can still be cleared or set to never.

import (
	"net/http"
	"net/url"
	"regexp"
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
