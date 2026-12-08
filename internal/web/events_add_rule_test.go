package web_test

// "Add a rule" links on the events list (owner decision, 2026-12-08). With editing on, admins get an "Add a rule" link
// on each /events row with an identifier a rule can take, to the pre-filled GET /admin/rules/new, exactly as the top
// unknown rows already do (top_unknown_test.go): the query carries signing_id, team_id and sha256, each only when
// Rudolph would take it for its rule type (rudolphrules.ValidIdentifier), and nothing else (no CDHash, no machine). A
// row with no usable identifier has no link. Viewers never see it; with editing off there is no link (the CLI commands
// are there instead). The top blocked and top allowed lists do not get the link (owner decision).

import (
	"html"
	"net/url"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/turquoise-turtle/rudolph-web/internal/auth"
	"github.com/turquoise-turtle/rudolph-web/internal/store"
	"github.com/turquoise-turtle/rudolph-web/internal/store/fake"
)

var (
	evAllSHA  = strings.Repeat("a8", 32)
	evOnlySHA = strings.Repeat("b9", 32)

	addRuleLinkRe = regexp.MustCompile(`<a[^>]*href="(/admin/rules/new\?[^"]*)"[^>]*>([^<]*)</a>`)
)

func eventsLinkStore() *fake.Store {
	s := fake.New()
	add := func(name, sha, team, signing, cdhash string, d store.Decision, at time.Duration) {
		s.AddExecutionEvent(store.ExecutionEvent{MachineID: cliMachine, FileName: name, FileSHA256: sha, TeamID: team, SigningID: signing,
			CDHash: cdhash, Decision: d, ExecutionTime: fixedNow.Add(-at)})
	}
	add("all-ids", evAllSHA, "EQHXZ8M8AV", "EQHXZ8M8AV:com.example.all", strings.Repeat("c", 40), store.DecisionBlockUnknown, 0)
	add("sha-only", evOnlySHA, "", "", "", store.DecisionAllowUnknown, time.Second)
	add("team-only", "not-a-hash", "ABCDE12345", "", "", store.DecisionBlockUnknown, 2*time.Second)
	add("no-ids", "not-a-hash-either", "", "", "", store.DecisionBlockUnknown, 3*time.Second)
	return s
}

// addRuleLink returns the decoded query of the row's one add-rule link and its text, or ok false when it has none.
func addRuleLink(t *testing.T, row string) (url.Values, string, bool) {
	t.Helper()
	m := addRuleLinkRe.FindAllStringSubmatch(row, -1)
	if len(m) == 0 {
		return nil, "", false
	}
	if len(m) > 1 {
		t.Errorf("%d add-rule links in one row, want one", len(m))
	}
	u, err := url.Parse(html.UnescapeString(m[0][1]))
	if err != nil {
		t.Fatal(err)
	}
	return u.Query(), strings.TrimSpace(m[0][2]), true
}

func TestEventsAddRule_LinksForAdminsWithEditing(t *testing.T) {
	s := eventsLinkStore()
	a := newEditApp(t, s, true)
	body := a.get(t, "/events", a.cookie(t, auth.RoleAdmin)).Body.String()

	for _, c := range []struct {
		file string
		want url.Values
	}{
		{"all-ids", url.Values{"signing_id": {"EQHXZ8M8AV:com.example.all"}, "team_id": {"EQHXZ8M8AV"}, "sha256": {evAllSHA}}},
		{"sha-only", url.Values{"sha256": {evOnlySHA}}},
		{"team-only", url.Values{"team_id": {"ABCDE12345"}}},
	} {
		q, text, ok := addRuleLink(t, ruleRow(t, body, c.file))
		if !ok {
			t.Errorf("%s: no add-rule link on an event row with a usable identifier", c.file)
			continue
		}
		if text != "Add a rule" {
			t.Errorf("%s: the link reads %q, want \"Add a rule\"", c.file, text)
		}
		if q.Encode() != c.want.Encode() {
			t.Errorf("%s: the link pre-fills %v, want %v (as the top unknown rows: signing_id, team_id and sha256, valid ones only)", c.file, q, c.want)
		}
	}
	if _, _, ok := addRuleLink(t, ruleRow(t, body, "no-ids")); ok {
		t.Error("a row with no identifier a rule can take has an add-rule link")
	}

	// The link leads to the pre-filled page, which offers a form for each identifier.
	q, _, _ := addRuleLink(t, ruleRow(t, body, "all-ids"))
	rec := a.get(t, "/admin/rules/new?"+q.Encode(), a.cookie(t, auth.RoleAdmin))
	if rec.Code != 200 {
		t.Fatalf("the pre-filled page: status %d", rec.Code)
	}
	mustContain(t, rec.Body.String(), "EQHXZ8M8AV:com.example.all", evAllSHA)
}

func TestEventsAddRule_NoLinkForViewersOrWithEditingOff(t *testing.T) {
	s := eventsLinkStore()
	a := newEditApp(t, s, true)
	_, body := a.viewerGet(t, "/events")
	mustNotContain(t, body, "/admin/rules/new", "Add a rule")

	off := newEditApp(t, s, false)
	body = off.get(t, "/events", off.cookie(t, auth.RoleAdmin)).Body.String()
	mustNotContain(t, body, "/admin/rules/new", "Add a rule")
}

func TestEventsAddRule_NotOnTopBlockedOrAllowed(t *testing.T) {
	s := fake.New()
	gen := fixedNow.Add(-30 * time.Minute)
	for _, kind := range []store.TopKind{store.TopKindBlocked, store.TopKindAllowed} {
		s.SetTopList(kind, 7, gen, []store.TopBinary{{FileSHA256: evAllSHA, FileName: "tool", TeamID: "EQHXZ8M8AV", SigningID: "EQHXZ8M8AV:com.example.all", Count: 3}})
	}
	a := newEditApp(t, s, true)
	for _, page := range []string{"/events/top-blocked", "/events/top-allowed"} {
		body := a.get(t, page, a.cookie(t, auth.RoleAdmin)).Body.String()
		mustContain(t, body, "tool")
		mustNotContain(t, body, "/admin/rules/new", "Add a rule")
	}
}
