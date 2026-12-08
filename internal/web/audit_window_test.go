package web_test

// The audit trail's window (owner approved): /admin/audit shows the last 30 days (the default, as before) or, with
// ?days=90, the last 90. Nothing else: any other value of days (60, 91, 400, text) is answered 400, not clamped. The
// page says that older entries, up to 400 days back, need the CLI, and links to the maintenance section of /admin/cli.
// Paging keeps the window: the next-page link carries days=90, and the store binds its signed cursor to the window
// (store.AuditFilter.Days), so a cursor from one window is refused (400) in the other instead of widening it.

import (
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/turquoise-turtle/rudolph-web/internal/auth"
	"github.com/turquoise-turtle/rudolph-web/internal/store"
	"github.com/turquoise-turtle/rudolph-web/internal/store/fake"
)

func auditAt(s *fake.Store, age time.Duration, summary string) {
	s.AddAuditEntry(store.AuditEntry{Time: fixedNow.Add(-age), Actor: "cli:ops@mac", Action: "rule.add", Target: "global", Summary: summary})
}

const day = 24 * time.Hour

// auditWindowStore holds entries 1, 29 and 31, 89 and 91, and 200 days old.
func auditWindowStore() *fake.Store {
	s := fake.New()
	for _, d := range []int{1, 29, 31, 89, 91, 200} {
		auditAt(s, time.Duration(d)*day, fmt.Sprintf("entry %d days old", d))
	}
	return s
}

func TestAuditWindow_DefaultIs30Days(t *testing.T) {
	for _, target := range []string{"/admin/audit", "/admin/audit?days=30", "/admin/audit?days="} {
		a := newEditApp(t, auditWindowStore(), false)
		code, body := adminGet(t, a, target)
		if code != http.StatusOK {
			t.Fatalf("%s: status %d", target, code)
		}
		mustContain(t, body, "entry 1 days old", "entry 29 days old")
		mustNotContain(t, body, "entry 31 days old", "entry 89 days old")
	}
}

func TestAuditWindow_90Days(t *testing.T) {
	for _, editing := range []bool{false, true} {
		a := newEditApp(t, auditWindowStore(), editing)
		code, body := adminGet(t, a, "/admin/audit?days=90")
		if code != http.StatusOK {
			t.Fatalf("editing %v: status %d", editing, code)
		}
		mustContain(t, body, "entry 1 days old", "entry 31 days old", "entry 89 days old")
		mustNotContain(t, body, "entry 91 days old", "entry 200 days old")
		if !regexp.MustCompile(`(?i)90 days`).MatchString(body) {
			t.Error("the page does not say it shows 90 days")
		}
	}
}

func TestAuditWindow_OtherValuesAre400(t *testing.T) {
	a := newEditApp(t, auditWindowStore(), false)
	for _, v := range []string{"60", "91", "400", "365", "0", "-30", "abc", "30d", "90.0", "1e2", " 90"} {
		code, body := adminGet(t, a, "/admin/audit?days="+url.QueryEscape(v))
		if code != http.StatusBadRequest {
			t.Errorf("days=%q: status %d, want 400", v, code)
		}
		mustNotContain(t, body, "entry 91 days old", "entry 200 days old")
	}
	if code, _ := adminGet(t, a, "/admin/audit?days=30&days=90"); code != http.StatusBadRequest {
		t.Errorf("two days parameters: status %d, want 400", code)
	}
	if rec := a.get(t, "/admin/audit?days=90", a.cookie(t, auth.RoleViewer)); rec.Code != http.StatusForbidden {
		t.Errorf("viewer: status %d, want 403", rec.Code)
	}
}

// The page offers both windows, marks the one shown, and sends older entries to the CLI.
func TestAuditWindow_ChoiceAndOlderEntries(t *testing.T) {
	a := newEditApp(t, auditWindowStore(), false)
	_, body := adminGet(t, a, "/admin/audit")
	offers90 := regexp.MustCompile(`href="/admin/audit\?days=90"|(?s)<select[^>]*name="days"[^>]*>.*?<option[^>]*value="90"`)
	if !offers90.MatchString(body) {
		t.Error("the 30-day page offers no 90-day window")
	}
	_, body = adminGet(t, a, "/admin/audit?days=90")
	offers30 := regexp.MustCompile(`href="/admin/audit(\?days=30)?"|(?s)<select[^>]*name="days"[^>]*>.*?<option[^>]*value="30"`)
	if !offers30.MatchString(body) {
		t.Error("the 90-day page offers no way back to 30 days")
	}
	for _, target := range []string{"/admin/audit", "/admin/audit?days=90"} {
		_, body := adminGet(t, a, target)
		mustContain(t, body, "400 days", `href="/admin/cli#maintenance"`)
	}
}

// 25 entries between 40 and 64 days old: none in the default window, three pages in the 90-day one, every next link
// keeping days=90.
func TestAuditWindow_PagingKeepsTheWindow(t *testing.T) {
	s := fake.New()
	for i := 0; i < 25; i++ {
		auditAt(s, time.Duration(40+i)*day, auditPagingID(i))
	}
	a := newEditApp(t, s, false) // page size 10
	_, body := adminGet(t, a, "/admin/audit")
	if rows(body) != 0 {
		t.Errorf("the 30-day window shows %d entries older than 30 days", rows(body))
	}

	target := "/admin/audit?days=90"
	var counts []int
	seen := map[string]bool{}
	for page := 0; page < 5 && target != ""; page++ {
		code, body := adminGet(t, a, target)
		if code != http.StatusOK {
			t.Fatalf("%s: status %d", target, code)
		}
		counts = append(counts, rows(body))
		for i := 0; i < 25; i++ {
			if strings.Contains(body, auditPagingID(i)) {
				seen[auditPagingID(i)] = true
			}
		}
		target = nextLink(t, body)
		if target != "" {
			u, err := url.Parse(target)
			if err != nil {
				t.Fatal(err)
			}
			if u.Path != "/admin/audit" || u.Query().Get("days") != "90" || u.Query().Get("cursor") == "" {
				t.Errorf("next link %q does not keep days=90", target)
			}
		}
	}
	if fmt.Sprint(counts) != "[10 10 5]" {
		t.Errorf("rows per page %v, want [10 10 5]", counts)
	}
	if len(seen) != 25 {
		t.Errorf("saw %d of 25 entries", len(seen))
	}
}

// A cursor is bound to its window: one from the 30-day pages does not page the 90-day window, nor the reverse.
func TestAuditWindow_CursorBoundToTheWindow(t *testing.T) {
	s := fake.New()
	for i := 0; i < 15; i++ {
		auditAt(s, time.Duration(1+i)*day, auditPagingID(i))
	}
	a := newEditApp(t, s, false) // page size 10
	cursorOf := func(target string) string {
		t.Helper()
		_, body := adminGet(t, a, target)
		next := nextLink(t, body)
		if next == "" {
			t.Fatalf("%s has no next page", target)
		}
		u, err := url.Parse(next)
		if err != nil {
			t.Fatal(err)
		}
		return u.Query().Get("cursor")
	}
	c30 := cursorOf("/admin/audit")
	c90 := cursorOf("/admin/audit?days=90")

	for _, target := range []string{
		"/admin/audit?days=90&cursor=" + url.QueryEscape(c30),
		"/admin/audit?cursor=" + url.QueryEscape(c90),
		"/admin/audit?days=30&cursor=" + url.QueryEscape(c90),
	} {
		if code, _ := adminGet(t, a, target); code != http.StatusBadRequest {
			t.Errorf("%s: status %d, want 400", target, code)
		}
	}
	// Each still pages its own window.
	for _, target := range []string{"/admin/audit?cursor=" + url.QueryEscape(c30), "/admin/audit?days=90&cursor=" + url.QueryEscape(c90)} {
		if code, body := adminGet(t, a, target); code != http.StatusOK || rows(body) != 5 {
			t.Errorf("%s: status %d, %d rows; want 200 and 5", target, code, rows(body))
		}
	}
}
