package web_test

// Export the global rules from the web view (owner approved). /rules offers admins "Download CSV" and "Download JSON":
// GET /admin/rules/export.csv and /admin/rules/export.json, a file download (Content-Disposition attachment, named
// rudolph-global-rules-<UTC date>.csv or .json) of every global rule in exactly the format of `rudolph rules export`,
// written with Rudolph's pkg/rulesfile, so `rudolph rules import` reads it. The files must be byte for byte the CLI's
// for the same rules: testdata/rulesfile holds the CLI's export of a fixture set of rules (vendored from Rudolph, whose
// tests write it with the CLI and import it again), and the store here holds the same rules.
//
// Viewers get 403; it works with editing on or off (a read). It is one store call, ExportGlobalRules, which reads the
// GlobalRules partition with paged Queries and refuses more than 10,000 rules (store.ErrTooManyRules); the page then
// says to use `rudolph rules export` (on /admin/cli) instead of sending a partial file. An export is a read and records
// no audit entry, as the CLI's records none.

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/turquoise-turtle/rudolph-web/internal/auth"
	"github.com/turquoise-turtle/rudolph-web/internal/store"
	"github.com/turquoise-turtle/rudolph-web/internal/store/fake"
	"github.com/turquoise-turtle/rudolph-web/internal/web"
)

// exportCap is the most rules the web view exports.
const exportCap = 10000

func rulesFileGolden(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("..", "..", "testdata", "rulesfile", name))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// goldenStore holds the rules of testdata/rulesfile/global-rules.json, read with this test's own decoder so that the
// test needs nothing new from Rudolph.
func goldenStore(t *testing.T) *fake.Store {
	t.Helper()
	var rules []struct {
		Type                   string `json:"type"`
		Policy                 string `json:"policy"`
		Identifier             string `json:"identifier"`
		CustomMsg              string `json:"custom_msg"`
		CustomURL              string `json:"custom_url"`
		EventDetailButtonLabel string `json:"event_detail_button_label"`
		NotificationAppName    string `json:"notification_app_name"`
		CELExpr                string `json:"cel_expr"`
		Description            string `json:"description"`
		CollectAllowedEvents   bool   `json:"collect_allowed_events"`
	}
	if err := json.Unmarshal(rulesFileGolden(t, "global-rules.json"), &rules); err != nil {
		t.Fatal(err)
	}
	if len(rules) < 5 {
		t.Fatalf("only %d rules in the golden", len(rules))
	}
	s := fake.New()
	for _, r := range rules {
		s.AddGlobalRule(store.Rule{RuleType: store.RuleType(r.Type), Policy: store.Policy(r.Policy), Identifier: r.Identifier,
			CustomMessage: r.CustomMsg, CustomURL: r.CustomURL, EventDetailButtonLabel: r.EventDetailButtonLabel,
			NotificationAppName: r.NotificationAppName, CELExpr: r.CELExpr, Description: r.Description,
			State: store.RuleStateInForce, CollectAllowedEvents: r.CollectAllowedEvents})
	}
	return s
}

// exportApp is the app at now, editing on or off.
func exportApp(t *testing.T, s *fake.Store, editing bool, now time.Time) *app {
	t.Helper()
	var w store.Writer
	if editing {
		w = s
	}
	return newFleetApp(t, s, w, func(o *web.Options) { o.Now = func() time.Time { return now } })
}

func TestRulesExport_IsTheCLIsFile(t *testing.T) {
	for _, editing := range []bool{false, true} {
		for _, c := range []struct{ path, golden, contentType string }{
			{"/admin/rules/export.csv", "global-rules.csv", "text/csv"},
			{"/admin/rules/export.json", "global-rules.json", "application/json"},
		} {
			s := goldenStore(t)
			a := exportApp(t, s, editing, fixedNow)
			s.ResetCalls()
			rec := a.get(t, c.path, a.cookie(t, auth.RoleAdmin))
			if rec.Code != http.StatusOK {
				t.Fatalf("editing %v, %s: status %d\n%s", editing, c.path, rec.Code, rec.Body)
			}
			if want := rulesFileGolden(t, c.golden); !bytes.Equal(rec.Body.Bytes(), want) {
				t.Errorf("editing %v, %s differs from the CLI's export\n got:\n%s\nwant:\n%s", editing, c.path, rec.Body, want)
			}
			h := rec.Header()
			if ct := h.Get("Content-Type"); !strings.HasPrefix(ct, c.contentType) {
				t.Errorf("%s: Content-Type %q, want %s", c.path, ct, c.contentType)
			}
			ext := filepath.Ext(c.path)
			if cd := h.Get("Content-Disposition"); cd != `attachment; filename="rudolph-global-rules-2026-09-17`+ext+`"` {
				t.Errorf("%s: Content-Disposition %q", c.path, cd)
			}
			if cc := h.Get("Cache-Control"); !strings.Contains(cc, "no-store") {
				t.Errorf("%s: Cache-Control %q, want no-store", c.path, cc)
			}
			if got := h.Get("X-Content-Type-Options"); got != "nosniff" {
				t.Errorf("%s: X-Content-Type-Options %q", c.path, got)
			}
			var exports, lists int
			for _, call := range s.Calls() {
				switch call.Method {
				case "ExportGlobalRules":
					exports++
				case "ListGlobalRules":
					lists++
				}
			}
			if exports != 1 || lists != 0 {
				t.Errorf("%s: %d ExportGlobalRules and %d ListGlobalRules calls, want 1 and 0: %+v", c.path, exports, lists, s.Calls())
			}
		}
	}
}

// No rules: what the CLI writes for an empty table, the header alone and `null`.
func TestRulesExport_NoRules(t *testing.T) {
	a := exportApp(t, fake.New(), false, fixedNow)
	rec := a.get(t, "/admin/rules/export.csv", a.cookie(t, auth.RoleAdmin))
	if want := "identifier,type,policy,custom_msg,custom_url,event_detail_button_label,notification_app_name,cel_expr,description,collect_allowed_events\n"; rec.Code != http.StatusOK || rec.Body.String() != want {
		t.Errorf("empty CSV: status %d, %q", rec.Code, rec.Body)
	}
	rec = a.get(t, "/admin/rules/export.json", a.cookie(t, auth.RoleAdmin))
	if rec.Code != http.StatusOK || rec.Body.String() != "null" {
		t.Errorf("empty JSON: status %d, %q", rec.Code, rec.Body)
	}
}

// The file is named with the UTC date, whatever the time zone of the clock.
func TestRulesExport_FileNameHasTheUTCDate(t *testing.T) {
	evening := time.Date(2026, 9, 17, 22, 30, 0, 0, time.FixedZone("UTC-4", -4*60*60)) // 2026-09-18 02:30 UTC
	a := exportApp(t, goldenStore(t), false, evening)
	rec := a.get(t, "/admin/rules/export.json", a.cookie(t, auth.RoleAdmin))
	if cd := rec.Header().Get("Content-Disposition"); cd != `attachment; filename="rudolph-global-rules-2026-09-18.json"` {
		t.Errorf("Content-Disposition %q, want the UTC date 2026-09-18", cd)
	}
}

func TestRulesExport_ViewersForbidden(t *testing.T) {
	for _, editing := range []bool{false, true} {
		s := goldenStore(t)
		a := exportApp(t, s, editing, fixedNow)
		for _, path := range []string{"/admin/rules/export.csv", "/admin/rules/export.json"} {
			s.ResetCalls()
			rec := a.get(t, path, a.cookie(t, auth.RoleViewer))
			if rec.Code != http.StatusForbidden {
				t.Errorf("editing %v: viewer on %s: status %d, want 403", editing, path, rec.Code)
			}
			if strings.Contains(rec.Body.String(), "ABCDE12345") || rec.Header().Get("Content-Disposition") != "" {
				t.Errorf("editing %v: viewer on %s got rules", editing, path)
			}
			if n := len(s.Calls()); n != 0 {
				t.Errorf("editing %v: viewer on %s: %d store calls", editing, path, n)
			}
			if rec := a.get(t, path, nil); rec.Code != http.StatusFound {
				t.Errorf("signed out on %s: status %d, want 302 to the login", path, rec.Code)
			}
		}
	}
}

// /rules offers the downloads to admins, with editing on or off, and not to viewers.
func TestRulesExport_LinksOnTheRulesPage(t *testing.T) {
	for _, editing := range []bool{false, true} {
		a := exportApp(t, goldenStore(t), editing, fixedNow)
		_, body := adminGet(t, a, "/rules")
		for _, re := range []string{
			`<a href="/admin/rules/export\.csv"[^>]*>Download CSV</a>`,
			`<a href="/admin/rules/export\.json"[^>]*>Download JSON</a>`,
		} {
			if !regexp.MustCompile(re).MatchString(body) {
				t.Errorf("editing %v: /rules lacks %s for an admin", editing, re)
			}
		}
		_, body = a.viewerGet(t, "/rules")
		mustNotContain(t, body, "/admin/rules/export")
	}
}

// An export is a read: it records no audit entry.
func TestRulesExport_RecordsNoAuditEntry(t *testing.T) {
	s := goldenStore(t)
	a := exportApp(t, s, true, fixedNow)
	for _, path := range []string{"/admin/rules/export.csv", "/admin/rules/export.json"} {
		if rec := a.get(t, path, a.cookie(t, auth.RoleAdmin)); rec.Code != http.StatusOK {
			t.Fatalf("%s: status %d", path, rec.Code)
		}
	}
	entries, err := s.ListAudit(context.Background(), time.Time{}, store.MaxAuditEntries)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Errorf("the exports recorded audit entries: %+v", entries)
	}
}

func manyRules(n int) *fake.Store {
	s := fake.New()
	for i := 0; i < n; i++ {
		s.AddGlobalRule(store.Rule{RuleType: store.RuleTypeBinary, Policy: store.PolicyAllowlist, Identifier: fmt.Sprintf("%064x", i), State: store.RuleStateInForce})
	}
	return s
}

// Up to 10,000 rules are exported; above that the export is refused, without a partial file, with a pointer to the
// CLI's export on /admin/cli.
func TestRulesExport_Cap(t *testing.T) {
	a := exportApp(t, manyRules(exportCap), false, fixedNow)
	rec := a.get(t, "/admin/rules/export.csv", a.cookie(t, auth.RoleAdmin))
	if rec.Code != http.StatusOK {
		t.Fatalf("%d rules: status %d", exportCap, rec.Code)
	}
	if lines := strings.Count(rec.Body.String(), "\n"); lines != exportCap+1 {
		t.Errorf("%d rules: %d lines, want the header and %d rules", exportCap, lines, exportCap)
	}

	a = exportApp(t, manyRules(exportCap+1), false, fixedNow)
	for _, path := range []string{"/admin/rules/export.csv", "/admin/rules/export.json"} {
		rec := a.get(t, path, a.cookie(t, auth.RoleAdmin))
		if rec.Code < 400 {
			t.Errorf("%s with %d rules: status %d, want a refusal", path, exportCap+1, rec.Code)
		}
		if cd := rec.Header().Get("Content-Disposition"); cd != "" {
			t.Errorf("%s with %d rules: a download (%q) instead of a refusal", path, exportCap+1, cd)
		}
		body := rec.Body.String()
		mustContain(t, body, "rudolph rules export", `href="/admin/cli#bulk-rules"`)
		if strings.Contains(body, fmt.Sprintf("%064x", 1)) {
			t.Errorf("%s with %d rules: the refusal holds rules", path, exportCap+1)
		}
	}
}
