package web_test

// Rule expiries in the audit trail (Rudolph, owner approved 2026-12-08): Rudolph's daily fleet job records one
// `rule.expire` entry for each machine rule that expired, actor `system:fleet-job`, target `machine:<machine ID>`,
// dated at the expiry. /admin/audit shows it like any other entry: the actor as stored (as for cli:… and web:…, so it
// reads the same as `rudolph audit` and can be searched for), the action, and the target linking to the Mac's page.
// The page's hint, which names who records entries, names the fleet job too, so `system:fleet-job` is not a mystery.

import (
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
)

const expireMachine = "AAAAAAAA-1111-4111-8111-AAAAAAAAAAAA"

func TestAuditPage_ShowsRuleExpire(t *testing.T) {
	s := fake.New()
	s.AddAuditEntry(store.AuditEntry{Time: fixedNow.Add(-26 * time.Hour), Actor: "system:fleet-job", Action: "rule.expire",
		Target: "machine:" + expireMachine, Summary: "SIGNINGID rule EQHXZ8M8AV:com.example.tool ALLOWLIST, expired 2026-09-16T10:00:00Z"})
	for _, editing := range []bool{true, false} {
		a := newEditApp(t, s, editing)
		rec := a.get(t, "/admin/audit", a.cookie(t, auth.RoleAdmin))
		if rec.Code != http.StatusOK {
			t.Fatalf("editing %v: status %d", editing, rec.Code)
		}
		body := rec.Body.String()
		mustContain(t, body,
			"<td>system:fleet-job</td>",
			"<code>rule.expire</code>",
			`<a href="/machines/`+expireMachine+`">machine:`+expireMachine+`</a>`,
			"SIGNINGID rule EQHXZ8M8AV:com.example.tool ALLOWLIST, expired 2026-09-16T10:00:00Z",
		)
		hint := regexp.MustCompile(`(?s)<p class="hint">(.*?)</p>`).FindStringSubmatch(body)
		if hint == nil {
			t.Fatalf("editing %v: /admin/audit has no hint paragraph", editing)
		}
		if !strings.Contains(hint[1], "system:") || !regexp.MustCompile(`(?i)fleet job`).MatchString(hint[1]) {
			t.Errorf("editing %v: the hint names the CLI and the web view but not Rudolph's fleet job (system:…), which records rule expiries: %q", editing, hint[1])
		}
		if !regexp.MustCompile(`(?i)expir`).MatchString(hint[1]) {
			t.Errorf("editing %v: the hint does not say the fleet job's entries are machine rule expiries: %q", editing, hint[1])
		}
	}
}

// docs/deploy.md, "The audit trail", lists the actions the page shows and who records them.
func TestDocs_AuditTrailMentionsRuleExpire(t *testing.T) {
	b, err := os.ReadFile(filepath.Join("..", "..", "docs", "deploy.md"))
	if err != nil {
		t.Fatal(err)
	}
	doc := string(b)
	start := strings.Index(doc, "\n### The audit trail\n")
	if start < 0 {
		t.Fatal("docs/deploy.md has no \"### The audit trail\" section")
	}
	section := doc[start+1:]
	if end := regexp.MustCompile(`\n#{1,3} `).FindStringIndex(section[1:]); end != nil {
		section = section[:end[0]+1]
	}
	for _, want := range []string{"`rule.expire`", "`system:fleet-job`"} {
		if !strings.Contains(section, want) {
			t.Errorf("docs/deploy.md's audit trail section does not mention %s", want)
		}
	}
	if !regexp.MustCompile(`(?i)fleet job`).MatchString(section) || !regexp.MustCompile(`(?i)dated at (the|its) (rule's )?expiry|when the rule expired|at the time (the rule|it) expired`).MatchString(section) {
		t.Error("docs/deploy.md's audit trail section does not say Rudolph's fleet job records machine rule expiries, dated at the expiry")
	}
}
