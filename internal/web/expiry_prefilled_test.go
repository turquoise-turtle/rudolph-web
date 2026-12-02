package web_test

// A machine rule's expiry box starts filled in with 24h, the CLI's default, rather than showing it only as
// a placeholder: the owner (2026-12-02) read the empty box as "never expires". Every add-rule form for one Mac
// has it. A box cleared on purpose is refused (owner, 2026-12-02: "Refuse it") rather than read as 24h or as never,
// since either reading surprises someone; never stays one word to type.

import (
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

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

// Machine rule expiries run from 1h (a rule that expires before the Mac's next sync never reaches it) to 90d (owner,
// 2026-12-02); anything longer is never. Durations take m, h, d or w, and the box says so in a visible hint and its
// tooltip.
func TestExpiryPrefilled_LimitsAndUnits(t *testing.T) {
	s := celStore()
	a := newEditApp(t, s, true)
	admin := a.cookie(t, auth.RoleAdmin)
	n := 0
	post := func(expires string) int {
		n++
		form := url.Values{"target": {"machine"}, "machine": {editMachine}, "type": {"BINARY"},
			"identifier": {strings.Repeat(string(rune('a'+n%6)), 1) + strings.Repeat("0", 63-len(strconv.Itoa(n))) + strconv.Itoa(n)},
			"policy":     {"ALLOWLIST"}, "expires": {expires}}
		return a.post(t, "/admin/rules", form, admin, true).Code
	}
	for _, ok := range []string{"1h", "60m", "90m", "2d", "1w", "12w", "90d", "2160h", "never"} {
		if code := post(ok); code != http.StatusSeeOther {
			t.Errorf("expires %q: status %d, want 303", ok, code)
		}
	}
	for _, bad := range []string{"59m", "30m", "1s", "91d", "13w", "2161h", "3650d", "0w", "-1w", "w", "1x"} {
		if code := post(bad); code != http.StatusBadRequest {
			t.Errorf("expires %q: status %d, want 400", bad, code)
		}
	}
	got := rulesOf(t, s, "machine")
	for _, r := range got {
		if !r.ExpiresAt.IsZero() && (r.ExpiresAt.Sub(fixedNow) < time.Hour || r.ExpiresAt.Sub(fixedNow) > 90*24*time.Hour) {
			t.Errorf("rule %s expires at %s, outside 1h to 90d from now", r.Identifier, r.ExpiresAt)
		}
	}
	week := false
	for _, r := range got {
		week = week || r.ExpiresAt.Sub(fixedNow) == 7*24*time.Hour
	}
	if !week {
		t.Errorf("no rule expires 1w (7 days) from now")
	}
	body := a.get(t, "/machines/"+editMachine, admin).Body.String()
	label := regexp.MustCompile(`(?s)<label>Expires after.*?</label>`).FindString(body)
	for _, want := range []string{"1h", "90d", "never", "1w"} {
		if !strings.Contains(label, want) {
			t.Errorf("the expiry label does not mention %q:\n%s", want, label)
		}
	}
	if !regexp.MustCompile(`<input[^>]*name="expires"[^>]*title="[^"]*week`).MatchString(label) {
		t.Errorf("the expiry box has no tooltip spelling out the units:\n%s", label)
	}
}
