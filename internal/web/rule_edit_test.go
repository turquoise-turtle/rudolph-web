package web_test

// Editing an existing rule from the web view (owner decision, 2026-12-08), admins with editing on.
//
// Rudolph's `rudolph rule update` (internal/cli/rule/rule-update.go, docs/rules.md) changes, of a global or machine
// rule, the policy (never to CEL or REMOVE), the four message fields (custom message, custom URL, event detail button
// label, notification app name), collection of allowed executions and, of a machine rule, its expiry (--expires or
// --permanent); of a group rule only collection. It never changes the description, and nothing changes a rule's type
// or identifier.
//
// The form: in each rule row's folded "Change" disclosure (<details class="edit rule-edit">, next to Remove and the
// collection button) on /rules, a Mac's page and a group's page, for rules in force, a form
// <form method="post" action="/admin/rules/edit"> with the hidden target, machine or group, type and identifier of the
// other rule forms, and the inputs policy (a select of store.AddablePolicies), custom_message, custom_url,
// event_detail_button_label, notification_app_name, description, cel_expr (a textarea) and, for a machine rule,
// expires (blank keeps the expiry; never, or a duration from 1h to 90d as on the add form, sets it from now), each
// filled in with the rule as stored. How the form remembers what it showed (orig_ fields, as the configuration forms
// do, or similar) is the implementation's; these tests submit the form as the page renders it, changing only the
// visible inputs named above.
//
// What a submission does (owner decision, 2026-12-09: every edit is one write):
//   - Nothing changed: nothing is written or recorded (303 back, or a page saying nothing changed).
//   - Anything else, of a global, machine or group rule (policy, CEL expression, the four message fields,
//     description, a machine rule's expiry): the whole row is written again in one write, through Rudolph's
//     one-write functions (pkg/model/globalrules.ReplaceGlobalRule, which also writes the rule to the rules feed;
//     machinerules.ReplaceMachineRule; groups.PutRule, which bumps the group's RulesVersion), or, for a policy change
//     alone, Rudolph's policy update as `rudolph rule update` does. Never a removal followed by an addition. (Rudolph's
//     groups.PutRule writes a group rule without its collection flag and takes it out of the collection index, so a
//     collecting group rule needs groups.SetCollectAllowedEvents after it to keep collecting; that is part of the same
//     edit and is not audited separately.)
//     Every field the form did not change is kept: policy, messages, URL, label, app name, description, CEL
//     expression, a machine rule's expiry (when expires is blank), and collection of allowed executions. A policy
//     change clears a CEL expression, as the CLI does. A group rule moved to a policy that cannot collect (anything
//     but ALLOWLIST and ALLOWLIST_COMPILER; Rudolph's groups.IsAllow) stops collecting, since Rudolph refuses to
//     flag it.
//   - One audit entry, rule.update on the target, by the web actor, and nothing else (no rule.remove, no rule.add).
//     Its summary is "<TYPE> rule <identifier> <new policy>" then, comma-separated, in this order, for what changed:
//     "policy was <old>" (the CLI's), "CEL expression changed" (the rule has an expression and it differs; not
//     written for an expression cleared by a policy change, as the CLI writes nothing for that), "rule options
//     changed" (the CLI's, for the four message fields), "description changed", "expires <RFC 3339 UTC|never>" (the
//     CLI's) and "collect allowed events false" (the CLI's, for a group rule whose collection ended with its policy).
//     Rudolph's CLI has no wording for a description or a CEL expression, since `rudolph rule update` changes
//     neither; these two are this view's, in the CLI's style.
//   - The write fails: the rule is as it was, nothing is recorded, and the page says the rule was not changed,
//     without the raw AWS error.
//   - Refused before anything is written: 400 for what the add form refuses (policies that cannot be added, CEL
//     without an expression or with one Santa would not compile, an expression with another policy, a description
//     over 1,024 bytes, expiries outside 1h to 90d or on a rule that is not a machine rule, unknown target or type);
//     400 naming that it has expired for a machine rule that expired since the form was drawn; 409 ("changed since")
//     when the rule was changed since the form was drawn; 404 (or 409) when it is gone. Viewers get 403, a
//     cross-origin POST 403, and without editing the route does not exist (404).

import (
	"context"
	"errors"
	"html"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/turquoise-turtle/rudolph-web/internal/auth"
	"github.com/turquoise-turtle/rudolph-web/internal/store"
	"github.com/turquoise-turtle/rudolph-web/internal/store/fake"
	"github.com/turquoise-turtle/rudolph-web/internal/web"
)

const (
	editRoute  = "/admin/rules/edit"
	webActor   = "web:vera@example.com (oid-vera)"
	celExample = "args.exists(a, a in ['remove', '-R', '-D']) ? BLOCKLIST : ALLOWLIST"
	celOther   = "args.exists(a, a == '--force') ? BLOCKLIST : ALLOWLIST"
)

var (
	reGlobalAllow = strings.Repeat("e1", 32)
	reGlobalCEL   = strings.Repeat("e2", 32)
	reMachine     = strings.Repeat("e3", 32)
	reMachinePerm = strings.Repeat("e4", 32)
	reMachineGone = strings.Repeat("e5", 32)
	reGroupTeam   = "ABCDE12345"

	reMachineExpiry = fixedNow.Add(48 * time.Hour)
)

func ruleEditStore() *fake.Store {
	s := fake.New()
	s.AddMachine(store.Machine{MachineID: editMachine, SerialNum: "C02EDIT", Hostname: "edit-mac", LastSeen: fixedNow})
	s.AddGlobalRule(store.Rule{RuleType: store.RuleTypeBinary, Policy: store.PolicyAllowlist, Identifier: reGlobalAllow, CustomMessage: "Approved",
		CustomURL: "https://help.example.com/approved", Description: "lab tool", State: store.RuleStateInForce, CollectAllowedEvents: true})
	s.AddGlobalRule(store.Rule{RuleType: store.RuleTypeBinary, Policy: store.PolicyCEL, Identifier: reGlobalCEL, CELExpr: celExample,
		CustomMessage: "Careful", Description: "cel tool", State: store.RuleStateInForce})
	s.AddMachineRule(editMachine, store.Rule{RuleType: store.RuleTypeBinary, Policy: store.PolicyAllowlist, Identifier: reMachine, CustomMessage: "Machine msg",
		Description: "one Mac", ExpiresAt: reMachineExpiry, State: store.RuleStateInForce, CollectAllowedEvents: true})
	s.AddMachineRule(editMachine, store.Rule{RuleType: store.RuleTypeBinary, Policy: store.PolicyBlocklist, Identifier: reMachinePerm, State: store.RuleStateInForce})
	s.AddMachineRule(editMachine, store.Rule{RuleType: store.RuleTypeBinary, Policy: store.PolicyBlocklist, Identifier: reMachineGone,
		ExpiresAt: fixedNow.Add(-time.Hour), State: store.RuleStateExpired})
	s.AddGroup(store.Group{Name: "eng", AcceptReported: true})
	s.AddGroupRule("eng", store.Rule{RuleType: store.RuleTypeTeamID, Policy: store.PolicyAllowlist, Identifier: reGroupTeam, CustomMessage: "Team msg",
		Description: "team tool", State: store.RuleStateInForce, CollectAllowedEvents: true})
	return s
}

var (
	machinePage = "/machines/" + editMachine
	groupPage   = "/groups/eng"
)

// ---- reading and submitting the form as a browser would ----

var (
	editFormRe   = regexp.MustCompile(`(?s)<form\b([^>]*)>(.*?)</form>`)
	inputTagRe   = regexp.MustCompile(`(?s)<input\b([^>]*)>`)
	selectTagRe  = regexp.MustCompile(`(?s)<select\b([^>]*)>(.*?)</select>`)
	optionTagRe  = regexp.MustCompile(`(?s)<option\b([^>]*)>(.*?)</option>`)
	textareaRe   = regexp.MustCompile(`(?s)<textarea\b([^>]*)>(.*?)</textarea>`)
	attrRe       = regexp.MustCompile(`([a-zA-Z_:][-a-zA-Z0-9_:.]*)(?:\s*=\s*"([^"]*)")?`)
	ruleEditOpen = regexp.MustCompile(`<details[^>]*class="[^"]*\brule-edit\b[^"]*"`)
)

func attrs(s string) map[string]string {
	out := map[string]string{}
	for _, m := range attrRe.FindAllStringSubmatch(s, -1) {
		out[strings.ToLower(m[1])] = html.UnescapeString(m[2])
	}
	return out
}

// editForm is a rule row's edit form: its action and the fields a browser would send.
type editForm struct {
	action string
	fields url.Values
	body   string
}

// findEditForm returns the edit form in the row of the rule with identifier on body, or ok false.
func findEditForm(t *testing.T, body, identifier string) (editForm, bool) {
	t.Helper()
	row := ruleRow(t, body, identifier)
	for _, m := range editFormRe.FindAllStringSubmatchIndex(row, -1) {
		a := attrs(row[m[2]:m[3]])
		if a["action"] != editRoute {
			continue
		}
		if strings.ToLower(a["method"]) != "post" {
			t.Errorf("the edit form of %s does not post", identifier[:8])
		}
		if d := ruleEditOpen.FindStringIndex(row); d == nil || d[0] > m[0] {
			t.Errorf("the edit form of %s is not inside the row's <details class=\"edit rule-edit\"> (Change)", identifier[:8])
		}
		inner := row[m[4]:m[5]]
		return editForm{action: a["action"], fields: browserFields(inner), body: inner}, true
	}
	return editForm{}, false
}

// browserFields is what a browser sends for a form left as it is drawn.
func browserFields(form string) url.Values {
	v := url.Values{}
	for _, m := range inputTagRe.FindAllStringSubmatch(form, -1) {
		a := attrs(m[1])
		name := a["name"]
		_, disabled := a["disabled"]
		if name == "" || disabled {
			continue
		}
		switch strings.ToLower(a["type"]) {
		case "submit", "button", "reset", "image", "file":
			continue
		case "checkbox", "radio":
			if _, checked := a["checked"]; !checked {
				continue
			}
			if _, ok := a["value"]; !ok {
				a["value"] = "on"
			}
		}
		v.Add(name, a["value"])
	}
	for _, m := range selectTagRe.FindAllStringSubmatch(form, -1) {
		a := attrs(m[1])
		if a["name"] == "" {
			continue
		}
		chosen, first := "", ""
		for i, o := range optionTagRe.FindAllStringSubmatch(m[2], -1) {
			oa := attrs(o[1])
			val, ok := oa["value"]
			if !ok {
				val = strings.TrimSpace(html.UnescapeString(o[2]))
			}
			if i == 0 {
				first = val
			}
			if _, sel := oa["selected"]; sel {
				chosen = val
			}
		}
		if chosen == "" {
			chosen = first
		}
		v.Add(a["name"], chosen)
	}
	for _, m := range textareaRe.FindAllStringSubmatch(form, -1) {
		a := attrs(m[1])
		if a["name"] == "" {
			continue
		}
		v.Add(a["name"], strings.TrimPrefix(html.UnescapeString(m[2]), "\n"))
	}
	return v
}

// renderEditForm loads page as an admin and returns the edit form of the rule, failing when there is none.
func renderEditForm(t *testing.T, a *app, page, identifier string) editForm {
	t.Helper()
	body := a.get(t, page, a.cookie(t, auth.RoleAdmin)).Body.String()
	f, ok := findEditForm(t, body, identifier)
	if !ok {
		t.Fatalf("%s: no form posting to %s in the row of %s", page, editRoute, identifier[:8])
	}
	return f
}

// submit posts the form with the changes applied (each replacing that field), as the admin, same-origin.
func (f editForm) submit(t *testing.T, a *app, changes map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	v := url.Values{}
	for k, vs := range f.fields {
		v[k] = slices.Clone(vs)
	}
	for k, val := range changes {
		if _, ok := v[k]; !ok {
			t.Errorf("the edit form has no field %q", k)
		}
		v.Set(k, val)
	}
	return a.post(t, f.action, v, a.cookie(t, auth.RoleAdmin), true)
}

// ---- reading the store ----

func ruleIn(t *testing.T, s *fake.Store, kind store.TargetKind, identifier string) (store.Rule, bool) {
	t.Helper()
	var p store.Page[store.Rule]
	var err error
	switch kind {
	case store.TargetGlobal:
		p, err = s.ListGlobalRules(context.Background(), store.RuleFilter{}, store.PageRequest{Limit: 100})
	case store.TargetMachine:
		p, err = s.ListMachineRules(context.Background(), editMachine, store.PageRequest{Limit: 100})
	case store.TargetGroup:
		p, err = s.ListGroupRules(context.Background(), "eng", store.PageRequest{Limit: 100})
	}
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range p.Items {
		if r.Identifier == identifier {
			return r, true
		}
	}
	return store.Rule{}, false
}

func mustRule(t *testing.T, s *fake.Store, kind store.TargetKind, identifier string) store.Rule {
	t.Helper()
	r, ok := ruleIn(t, s, kind, identifier)
	if !ok {
		t.Fatalf("no %s rule %s", kind, identifier[:8])
	}
	return r
}

// trail is the audit trail oldest first.
func trail(t *testing.T, s *fake.Store) []store.AuditEntry {
	t.Helper()
	e := auditOf(t, s)
	slices.Reverse(e)
	return e
}

// wantUpdate checks the trail is exactly one rule.update on target by the web actor with the summary.
func wantUpdate(t *testing.T, s *fake.Store, target, summary string) {
	t.Helper()
	e := trail(t, s)
	if len(e) != 1 || e[0].Action != "rule.update" || e[0].Target != target || e[0].Actor != webActor || e[0].Summary != summary {
		t.Errorf("audit trail %+v; want one rule.update on %s by %s: %q", e, target, webActor, summary)
	}
}

func wantNothingWritten(t *testing.T, s *fake.Store, what string, kind store.TargetKind, before store.Rule) {
	t.Helper()
	if n := len(auditOf(t, s)); n != 0 {
		t.Errorf("%s: %d audit entries, want none", what, n)
	}
	after, ok := ruleIn(t, s, kind, before.Identifier)
	if !ok || !reflect.DeepEqual(after, before) {
		t.Errorf("%s: the rule is now %+v (found %v), want it unchanged: %+v", what, after, ok, before)
	}
}

func see303To(t *testing.T, rec *httptest.ResponseRecorder, want string) {
	t.Helper()
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("status %d, want 303\n%s", rec.Code, visibleText(rec.Body.String()))
	}
	if u, err := url.Parse(rec.Header().Get("Location")); err != nil || u.Path != want {
		t.Errorf("redirect to %q, want %s", rec.Header().Get("Location"), want)
	}
}

// ---- the form ----

func TestRuleEdit_FormInEachRuleRowForAdminsWithEditing(t *testing.T) {
	s := ruleEditStore()
	a := newEditApp(t, s, true)
	for _, c := range []struct {
		page, id, target string
		hidden           url.Values
		machine          bool
	}{
		{"/rules", reGlobalAllow, "global", url.Values{"type": {"BINARY"}, "identifier": {reGlobalAllow}}, false},
		{machinePage, reMachine, "machine", url.Values{"type": {"BINARY"}, "identifier": {reMachine}, "machine": {editMachine}}, true},
		{groupPage, reGroupTeam, "group", url.Values{"type": {"TEAMID"}, "identifier": {reGroupTeam}, "group": {"eng"}}, false},
	} {
		f := renderEditForm(t, a, c.page, c.id)
		if got := f.fields.Get("target"); got != c.target {
			t.Errorf("%s: target %q, want %q", c.page, got, c.target)
		}
		for k, v := range c.hidden {
			if got := f.fields.Get(k); got != v[0] {
				t.Errorf("%s: %s %q, want %q", c.page, k, got, v[0])
			}
		}
		for _, name := range []string{"policy", "custom_message", "custom_url", "event_detail_button_label", "notification_app_name", "description", "cel_expr"} {
			if _, ok := f.fields[name]; !ok {
				t.Errorf("%s: the edit form has no %s field", c.page, name)
			}
		}
		if _, ok := f.fields["expires"]; ok != c.machine {
			t.Errorf("%s: expires field present %v, want %v (machine rules only)", c.page, ok, c.machine)
		}
	}

	// Rules not in force have nothing to edit.
	body := a.get(t, machinePage, a.cookie(t, auth.RoleAdmin)).Body.String()
	if _, ok := findEditForm(t, body, reMachineGone); ok {
		t.Error("an expired machine rule has an edit form")
	}

	for _, page := range []string{"/rules", machinePage, groupPage} {
		_, body := a.viewerGet(t, page)
		mustNotContain(t, body, editRoute)
	}
	off := newEditApp(t, s, false)
	for _, page := range []string{"/rules", machinePage, groupPage} {
		mustNotContain(t, off.get(t, page, off.cookie(t, auth.RoleAdmin)).Body.String(), editRoute)
	}
}

func TestRuleEdit_FormShowsTheRuleAsStored(t *testing.T) {
	s := ruleEditStore()
	a := newEditApp(t, s, true)
	f := renderEditForm(t, a, "/rules", reGlobalAllow)
	for k, want := range map[string]string{
		"policy": "ALLOWLIST", "custom_message": "Approved", "custom_url": "https://help.example.com/approved", "description": "lab tool", "cel_expr": "",
	} {
		if got := f.fields.Get(k); got != want {
			t.Errorf("global rule: %s shows %q, want %q", k, got, want)
		}
	}
	f = renderEditForm(t, a, "/rules", reGlobalCEL)
	if f.fields.Get("policy") != "CEL" || f.fields.Get("cel_expr") != celExample {
		t.Errorf("CEL rule: policy %q and expression %q, want CEL and %q", f.fields.Get("policy"), f.fields.Get("cel_expr"), celExample)
	}
	if !strings.Contains(f.body, `value="CEL"`) {
		t.Error("the policy choices do not include CEL; a rule can be changed to CEL")
	}
	for _, p := range []string{"REMOVE", "ALLOWLIST_TRANSITIVE"} {
		if strings.Contains(f.body, `value="`+p+`"`) {
			t.Errorf("the policy choices include %s", p)
		}
	}
	f = renderEditForm(t, a, groupPage, reGroupTeam)
	if f.fields.Get("custom_message") != "Team msg" || f.fields.Get("description") != "team tool" {
		t.Errorf("group rule: message %q and description %q", f.fields.Get("custom_message"), f.fields.Get("description"))
	}
}

// ---- in place, as rudolph rule update ----

func TestRuleEdit_GlobalPolicyUpdatedInPlace(t *testing.T) {
	s := ruleEditStore()
	a := newEditApp(t, s, true)
	rec := renderEditForm(t, a, "/rules", reGlobalAllow).submit(t, a, map[string]string{"policy": "BLOCKLIST"})
	see303To(t, rec, "/rules")
	r := mustRule(t, s, store.TargetGlobal, reGlobalAllow)
	if r.Policy != store.PolicyBlocklist || r.CustomMessage != "Approved" || r.CustomURL != "https://help.example.com/approved" ||
		r.Description != "lab tool" || !r.CollectAllowedEvents || r.State != store.RuleStateInForce {
		t.Errorf("rule after a policy update %+v; want BLOCKLIST with its messages, URL, description and collection kept", r)
	}
	wantUpdate(t, s, "global", "BINARY rule "+reGlobalAllow+" BLOCKLIST, policy was ALLOWLIST")
}

func TestRuleEdit_GlobalMessagesUpdatedInPlace(t *testing.T) {
	s := ruleEditStore()
	a := newEditApp(t, s, true)
	rec := renderEditForm(t, a, "/rules", reGlobalAllow).submit(t, a, map[string]string{"custom_message": "Approved by IT", "custom_url": ""})
	see303To(t, rec, "/rules")
	r := mustRule(t, s, store.TargetGlobal, reGlobalAllow)
	if r.Policy != store.PolicyAllowlist || r.CustomMessage != "Approved by IT" || r.CustomURL != "" || r.Description != "lab tool" || !r.CollectAllowedEvents {
		t.Errorf("rule %+v; want the new message, no URL, and the rest kept", r)
	}
	wantUpdate(t, s, "global", "BINARY rule "+reGlobalAllow+" ALLOWLIST, rule options changed")

	s = ruleEditStore()
	a = newEditApp(t, s, true)
	rec = renderEditForm(t, a, "/rules", reGlobalAllow).submit(t, a, map[string]string{"policy": "SILENT_BLOCKLIST", "custom_message": "No"})
	see303To(t, rec, "/rules")
	if r := mustRule(t, s, store.TargetGlobal, reGlobalAllow); r.Policy != store.PolicySilentBlocklist || r.CustomMessage != "No" {
		t.Errorf("rule %+v", r)
	}
	wantUpdate(t, s, "global", "BINARY rule "+reGlobalAllow+" SILENT_BLOCKLIST, policy was ALLOWLIST, rule options changed")
}

func TestRuleEdit_PolicyChangeClearsCELInPlace(t *testing.T) {
	s := ruleEditStore()
	a := newEditApp(t, s, true)
	// The expression box is left as drawn: a policy update clears it, as rudolph rule update -p does.
	rec := renderEditForm(t, a, "/rules", reGlobalCEL).submit(t, a, map[string]string{"policy": "BLOCKLIST"})
	see303To(t, rec, "/rules")
	r := mustRule(t, s, store.TargetGlobal, reGlobalCEL)
	if r.Policy != store.PolicyBlocklist || r.CELExpr != "" || r.CustomMessage != "Careful" || r.Description != "cel tool" {
		t.Errorf("rule %+v; want BLOCKLIST without an expression, the rest kept", r)
	}
	wantUpdate(t, s, "global", "BINARY rule "+reGlobalCEL+" BLOCKLIST, policy was CEL")
}

func TestRuleEdit_MachineRuleUpdatedInPlace(t *testing.T) {
	// A policy change with expires left blank keeps the expiry.
	s := ruleEditStore()
	a := newEditApp(t, s, true)
	rec := renderEditForm(t, a, machinePage, reMachine).submit(t, a, map[string]string{"policy": "BLOCKLIST", "expires": ""})
	see303To(t, rec, machinePage)
	r := mustRule(t, s, store.TargetMachine, reMachine)
	if r.Policy != store.PolicyBlocklist || !r.ExpiresAt.Equal(reMachineExpiry) || r.CustomMessage != "Machine msg" || r.Description != "one Mac" || !r.CollectAllowedEvents {
		t.Errorf("rule %+v; want BLOCKLIST with its expiry (%s), message, description and collection kept", r, reMachineExpiry)
	}
	wantUpdate(t, s, "machine:"+editMachine, "BINARY rule "+reMachine+" BLOCKLIST, policy was ALLOWLIST")

	// A new expiry, from now.
	s = ruleEditStore()
	a = newEditApp(t, s, true)
	rec = renderEditForm(t, a, machinePage, reMachine).submit(t, a, map[string]string{"expires": "7d"})
	see303To(t, rec, machinePage)
	want := fixedNow.Add(7 * 24 * time.Hour)
	if r := mustRule(t, s, store.TargetMachine, reMachine); !r.ExpiresAt.Equal(want) || r.Policy != store.PolicyAllowlist {
		t.Errorf("rule %+v; want it to expire at %s", r, want)
	}
	wantUpdate(t, s, "machine:"+editMachine, "BINARY rule "+reMachine+" ALLOWLIST, expires 2026-09-24T12:00:00Z")

	// Permanent.
	s = ruleEditStore()
	a = newEditApp(t, s, true)
	rec = renderEditForm(t, a, machinePage, reMachine).submit(t, a, map[string]string{"expires": "never"})
	see303To(t, rec, machinePage)
	if r := mustRule(t, s, store.TargetMachine, reMachine); !r.ExpiresAt.IsZero() {
		t.Errorf("rule %+v; want no expiry", r)
	}
	wantUpdate(t, s, "machine:"+editMachine, "BINARY rule "+reMachine+" ALLOWLIST, expires never")

	// A permanent rule given an expiry.
	s = ruleEditStore()
	a = newEditApp(t, s, true)
	rec = renderEditForm(t, a, machinePage, reMachinePerm).submit(t, a, map[string]string{"expires": "2h"})
	see303To(t, rec, machinePage)
	if r := mustRule(t, s, store.TargetMachine, reMachinePerm); !r.ExpiresAt.Equal(fixedNow.Add(2 * time.Hour)) {
		t.Errorf("rule %+v; want it to expire in 2 hours", r)
	}
	wantUpdate(t, s, "machine:"+editMachine, "BINARY rule "+reMachinePerm+" BLOCKLIST, expires 2026-09-17T14:00:00Z")
}

func TestRuleEdit_ExpiredMachineRuleRefused(t *testing.T) {
	s := ruleEditStore()
	s.AddMachineRule(editMachine, store.Rule{RuleType: store.RuleTypeBinary, Policy: store.PolicyAllowlist, Identifier: reMachinePerm,
		ExpiresAt: fixedNow.Add(time.Hour), State: store.RuleStateInForce})
	c := &clock{now: fixedNow}
	a := newFleetApp(t, s, s, func(o *web.Options) { o.Now = c.Now })
	f := renderEditForm(t, a, machinePage, reMachinePerm)
	before := mustRule(t, s, store.TargetMachine, reMachinePerm)
	c.advance(2 * time.Hour)
	for _, change := range []map[string]string{{"policy": "BLOCKLIST"}, {"expires": "1d"}, {"description": "new"}} {
		rec := f.submit(t, a, change)
		if rec.Code != http.StatusBadRequest {
			t.Errorf("%v on a rule that expired since the form was drawn: status %d, want 400", change, rec.Code)
		}
		if !strings.Contains(strings.ToLower(visibleText(rec.Body.String())), "expired") {
			t.Errorf("%v: the page does not say the rule has expired: %q", change, visibleText(rec.Body.String()))
		}
		wantNothingWritten(t, s, "expired rule", store.TargetMachine, before)
	}
}

// ---- one write for what `rudolph rule update` cannot change ----

func TestRuleEdit_DescriptionInOneWrite(t *testing.T) {
	s := ruleEditStore()
	a := newEditApp(t, s, true)
	rec := renderEditForm(t, a, "/rules", reGlobalAllow).submit(t, a, map[string]string{"description": "lab tool, approved 2026"})
	see303To(t, rec, "/rules")
	r := mustRule(t, s, store.TargetGlobal, reGlobalAllow)
	if r.Description != "lab tool, approved 2026" || r.Policy != store.PolicyAllowlist || r.CustomMessage != "Approved" ||
		r.CustomURL != "https://help.example.com/approved" || !r.CollectAllowedEvents || r.State != store.RuleStateInForce {
		t.Errorf("rule %+v; want the new description with every other field (policy, message, URL, collection) kept", r)
	}
	wantUpdate(t, s, "global", "BINARY rule "+reGlobalAllow+" ALLOWLIST, description changed")
}

func TestRuleEdit_ToCELInOneWrite(t *testing.T) {
	s := ruleEditStore()
	a := newEditApp(t, s, true)
	rec := renderEditForm(t, a, "/rules", reGlobalAllow).submit(t, a, map[string]string{"policy": "CEL", "cel_expr": celExample})
	see303To(t, rec, "/rules")
	r := mustRule(t, s, store.TargetGlobal, reGlobalAllow)
	if r.Policy != store.PolicyCEL || r.CELExpr != celExample || r.CustomMessage != "Approved" || r.CustomURL != "https://help.example.com/approved" ||
		r.Description != "lab tool" || !r.CollectAllowedEvents || r.State != store.RuleStateInForce {
		t.Errorf("rule %+v; want CEL with the expression and every other field kept, collection included", r)
	}
	wantUpdate(t, s, "global", "BINARY rule "+reGlobalAllow+" CEL, policy was ALLOWLIST, CEL expression changed")
}

func TestRuleEdit_CELExpressionInOneWrite(t *testing.T) {
	s := ruleEditStore()
	a := newEditApp(t, s, true)
	rec := renderEditForm(t, a, "/rules", reGlobalCEL).submit(t, a, map[string]string{"cel_expr": celOther})
	see303To(t, rec, "/rules")
	r := mustRule(t, s, store.TargetGlobal, reGlobalCEL)
	if r.Policy != store.PolicyCEL || r.CELExpr != celOther || r.CustomMessage != "Careful" || r.Description != "cel tool" || r.CollectAllowedEvents {
		t.Errorf("rule %+v; want the new expression with the rest kept (and still not collecting)", r)
	}
	wantUpdate(t, s, "global", "BINARY rule "+reGlobalCEL+" CEL, CEL expression changed")
}

// Everything at once, to pin the order of the summary's parts.
func TestRuleEdit_SummaryNamesEveryChangeInOrder(t *testing.T) {
	s := ruleEditStore()
	a := newEditApp(t, s, true)
	rec := renderEditForm(t, a, "/rules", reGlobalAllow).submit(t, a, map[string]string{
		"policy": "CEL", "cel_expr": celExample, "custom_message": "Check the arguments", "description": "lab tool, CEL"})
	see303To(t, rec, "/rules")
	r := mustRule(t, s, store.TargetGlobal, reGlobalAllow)
	if r.Policy != store.PolicyCEL || r.CELExpr != celExample || r.CustomMessage != "Check the arguments" || r.Description != "lab tool, CEL" ||
		r.CustomURL != "https://help.example.com/approved" || !r.CollectAllowedEvents {
		t.Errorf("rule %+v", r)
	}
	wantUpdate(t, s, "global", "BINARY rule "+reGlobalAllow+" CEL, policy was ALLOWLIST, CEL expression changed, rule options changed, description changed")

	s = ruleEditStore()
	a = newEditApp(t, s, true)
	rec = renderEditForm(t, a, machinePage, reMachine).submit(t, a, map[string]string{
		"policy": "BLOCKLIST", "custom_message": "Blocked here", "description": "longer", "expires": "3d"})
	see303To(t, rec, machinePage)
	if r := mustRule(t, s, store.TargetMachine, reMachine); r.Policy != store.PolicyBlocklist || r.CustomMessage != "Blocked here" ||
		r.Description != "longer" || !r.ExpiresAt.Equal(fixedNow.Add(72*time.Hour)) || !r.CollectAllowedEvents {
		t.Errorf("rule %+v", r)
	}
	wantUpdate(t, s, "machine:"+editMachine,
		"BINARY rule "+reMachine+" BLOCKLIST, policy was ALLOWLIST, rule options changed, description changed, expires 2026-09-20T12:00:00Z")
}

func TestRuleEdit_MachineDescriptionAndCELInOneWrite(t *testing.T) {
	s := ruleEditStore()
	a := newEditApp(t, s, true)
	rec := renderEditForm(t, a, machinePage, reMachine).submit(t, a, map[string]string{"description": "for the lab week"})
	see303To(t, rec, machinePage)
	r := mustRule(t, s, store.TargetMachine, reMachine)
	if r.Description != "for the lab week" || r.Policy != store.PolicyAllowlist || r.CustomMessage != "Machine msg" ||
		!r.ExpiresAt.Equal(reMachineExpiry) || !r.CollectAllowedEvents || r.State != store.RuleStateInForce {
		t.Errorf("rule %+v; want the new description with policy, message, expiry (%s) and collection kept, in force", r, reMachineExpiry)
	}
	wantUpdate(t, s, "machine:"+editMachine, "BINARY rule "+reMachine+" ALLOWLIST, description changed")

	// A description and an expiry together.
	s = ruleEditStore()
	a = newEditApp(t, s, true)
	rec = renderEditForm(t, a, machinePage, reMachine).submit(t, a, map[string]string{"description": "longer", "expires": "3d"})
	see303To(t, rec, machinePage)
	if r := mustRule(t, s, store.TargetMachine, reMachine); r.Description != "longer" || !r.ExpiresAt.Equal(fixedNow.Add(72*time.Hour)) || !r.CollectAllowedEvents {
		t.Errorf("rule %+v; want the new description and an expiry 3 days from now", r)
	}
	wantUpdate(t, s, "machine:"+editMachine, "BINARY rule "+reMachine+" ALLOWLIST, description changed, expires 2026-09-20T12:00:00Z")

	// To CEL, expires left blank: the expiry is kept.
	s = ruleEditStore()
	a = newEditApp(t, s, true)
	rec = renderEditForm(t, a, machinePage, reMachine).submit(t, a, map[string]string{"policy": "CEL", "cel_expr": celExample, "expires": ""})
	see303To(t, rec, machinePage)
	if r := mustRule(t, s, store.TargetMachine, reMachine); r.Policy != store.PolicyCEL || r.CELExpr != celExample || !r.ExpiresAt.Equal(reMachineExpiry) ||
		r.CustomMessage != "Machine msg" || r.Description != "one Mac" || !r.CollectAllowedEvents || r.State != store.RuleStateInForce {
		t.Errorf("rule %+v; want CEL with the expiry, message, description and collection kept", r)
	}
	wantUpdate(t, s, "machine:"+editMachine, "BINARY rule "+reMachine+" CEL, policy was ALLOWLIST, CEL expression changed")
}

func TestRuleEdit_GroupRuleInOneWrite(t *testing.T) {
	// A message: collection of an allowing group rule is kept.
	s := ruleEditStore()
	a := newEditApp(t, s, true)
	rec := renderEditForm(t, a, groupPage, reGroupTeam).submit(t, a, map[string]string{"custom_message": "Team approved"})
	see303To(t, rec, groupPage)
	r := mustRule(t, s, store.TargetGroup, reGroupTeam)
	if r.CustomMessage != "Team approved" || r.Policy != store.PolicyAllowlist || r.Description != "team tool" || !r.CollectAllowedEvents {
		t.Errorf("rule %+v; want the new message with policy, description and collection kept", r)
	}
	wantUpdate(t, s, "group:eng", "TEAMID rule "+reGroupTeam+" ALLOWLIST, rule options changed")

	// A description, and ALLOWLIST_COMPILER, which can still collect.
	s = ruleEditStore()
	a = newEditApp(t, s, true)
	rec = renderEditForm(t, a, groupPage, reGroupTeam).submit(t, a, map[string]string{"policy": "ALLOWLIST_COMPILER", "description": "team compilers"})
	see303To(t, rec, groupPage)
	if r := mustRule(t, s, store.TargetGroup, reGroupTeam); r.Policy != store.PolicyAllowlistCompiler || r.Description != "team compilers" ||
		r.CustomMessage != "Team msg" || !r.CollectAllowedEvents {
		t.Errorf("rule %+v; want ALLOWLIST_COMPILER, the new description, the message and collection kept", r)
	}
	wantUpdate(t, s, "group:eng", "TEAMID rule "+reGroupTeam+" ALLOWLIST_COMPILER, policy was ALLOWLIST, description changed")

	// To a policy that cannot collect: Rudolph flags only allowing group rules, so collection ends, and the summary
	// says so in the CLI's words.
	s = ruleEditStore()
	a = newEditApp(t, s, true)
	rec = renderEditForm(t, a, groupPage, reGroupTeam).submit(t, a, map[string]string{"policy": "BLOCKLIST", "description": "now blocked"})
	see303To(t, rec, groupPage)
	if r := mustRule(t, s, store.TargetGroup, reGroupTeam); r.Policy != store.PolicyBlocklist || r.Description != "now blocked" ||
		r.CustomMessage != "Team msg" || r.CollectAllowedEvents {
		t.Errorf("rule %+v; want BLOCKLIST, the new description, the message kept, and not collecting", r)
	}
	wantUpdate(t, s, "group:eng", "TEAMID rule "+reGroupTeam+" BLOCKLIST, policy was ALLOWLIST, description changed, collect allowed events false")

	// To CEL.
	s = ruleEditStore()
	a = newEditApp(t, s, true)
	rec = renderEditForm(t, a, groupPage, reGroupTeam).submit(t, a, map[string]string{"policy": "CEL", "cel_expr": celExample})
	see303To(t, rec, groupPage)
	if r := mustRule(t, s, store.TargetGroup, reGroupTeam); r.Policy != store.PolicyCEL || r.CELExpr != celExample || r.Description != "team tool" ||
		r.CustomMessage != "Team msg" || r.CollectAllowedEvents {
		t.Errorf("rule %+v; want CEL with the expression, the rest kept, and not collecting", r)
	}
	wantUpdate(t, s, "group:eng", "TEAMID rule "+reGroupTeam+" CEL, policy was ALLOWLIST, CEL expression changed, collect allowed events false")
}

// writeFails is a writer whose every rule write is refused by DynamoDB, so an edit's one write fails and nothing is
// written. Reads, GetRule among them, go to the fake store.
type writeFails struct{ *fake.Store }

var errDynamoRefused = errors.New("dynamo: updating the rule: operation error DynamoDB: TransactWriteItems, https response error StatusCode: 400, " +
	"RequestID: REQ0000, ProvisionedThroughputExceededException: The level of configured provisioned throughput for the table was exceeded")

func (writeFails) AddRule(context.Context, store.Actor, store.RuleTarget, store.NewRule) error {
	return errDynamoRefused
}

func (writeFails) RemoveRule(context.Context, store.Actor, store.RuleTarget, store.RuleType, string) error {
	return errDynamoRefused
}

func (writeFails) UpdateRule(context.Context, store.Actor, store.RuleTarget, store.RuleType, string, store.RuleChange) error {
	return errDynamoRefused
}

func (writeFails) SetRuleCollection(context.Context, store.Actor, store.RuleTarget, store.RuleType, string, bool) error {
	return errDynamoRefused
}

func (writeFails) MoveMachineRules(context.Context, store.Actor, string, string, bool) (int, error) {
	return 0, errDynamoRefused
}

func TestRuleEdit_WriteFailsLeavesTheRuleUnchanged(t *testing.T) {
	for name, c := range map[string]struct {
		page, id string
		kind     store.TargetKind
		change   map[string]string
	}{
		"global description": {"/rules", reGlobalAllow, store.TargetGlobal, map[string]string{"description": "changed"}},
		"global policy":      {"/rules", reGlobalAllow, store.TargetGlobal, map[string]string{"policy": "BLOCKLIST"}},
		"global to CEL":      {"/rules", reGlobalAllow, store.TargetGlobal, map[string]string{"policy": "CEL", "cel_expr": celExample}},
		"machine expiry":     {machinePage, reMachine, store.TargetMachine, map[string]string{"description": "changed", "expires": "3d"}},
		"group message":      {groupPage, reGroupTeam, store.TargetGroup, map[string]string{"custom_message": "changed"}},
	} {
		s := ruleEditStore()
		a := newFleetApp(t, s, writeFails{s}, nil)
		before := mustRule(t, s, c.kind, c.id)
		rec := renderEditForm(t, a, c.page, c.id).submit(t, a, c.change)
		if rec.Code < 500 {
			t.Errorf("%s: status %d; a failed write must not look like success or like a refusal of the input", name, rec.Code)
		}
		text := visibleText(rec.Body.String())
		if !regexp.MustCompile(`(?i)\bnot (been )?(changed|saved|updated)\b|\bunchanged\b|nothing was (changed|saved|written)|could not (be )?(saved|changed|updated|save|change|update)\b`).MatchString(text) {
			t.Errorf("%s: the page does not say the change was not saved: %q", name, text)
		}
		if !strings.Contains(text, c.id) {
			t.Errorf("%s: the page does not name the rule %s: %q", name, c.id, text)
		}
		if regexp.MustCompile(`(?i)\bremoved\b|add (it|the rule) again`).MatchString(text) {
			t.Errorf("%s: the page talks of a removal or of adding the rule again; the edit is one write: %q", name, text)
		}
		mustNotContain(t, rec.Body.String(), "operation error", "TransactWriteItems", "StatusCode", "ProvisionedThroughput")
		wantNothingWritten(t, s, name, c.kind, before)
	}
}

// ---- nothing to change, refusals, stale forms, access ----

func TestRuleEdit_NothingChangedWritesNothing(t *testing.T) {
	for _, c := range []struct {
		page, id string
		kind     store.TargetKind
	}{
		{"/rules", reGlobalAllow, store.TargetGlobal},
		{"/rules", reGlobalCEL, store.TargetGlobal},
		{machinePage, reMachine, store.TargetMachine},
		{groupPage, reGroupTeam, store.TargetGroup},
	} {
		s := ruleEditStore()
		a := newEditApp(t, s, true)
		before := mustRule(t, s, c.kind, c.id)
		rec := renderEditForm(t, a, c.page, c.id).submit(t, a, nil)
		if rec.Code != http.StatusSeeOther && rec.Code != http.StatusOK {
			t.Errorf("%s %s submitted unchanged: status %d, want 303 or 200", c.page, c.id[:8], rec.Code)
		}
		wantNothingWritten(t, s, c.page+" unchanged", c.kind, before)
	}
}

func TestRuleEdit_RefusedLikeTheAddForm(t *testing.T) {
	for name, c := range map[string]struct {
		page, id string
		kind     store.TargetKind
		change   map[string]string
	}{
		"REMOVE":                   {"/rules", reGlobalAllow, store.TargetGlobal, map[string]string{"policy": "REMOVE"}},
		"ALLOWLIST_TRANSITIVE":     {"/rules", reGlobalAllow, store.TargetGlobal, map[string]string{"policy": "ALLOWLIST_TRANSITIVE"}},
		"unknown policy":           {"/rules", reGlobalAllow, store.TargetGlobal, map[string]string{"policy": "MAYBE"}},
		"CEL without expression":   {"/rules", reGlobalAllow, store.TargetGlobal, map[string]string{"policy": "CEL"}},
		"CEL Santa refuses":        {"/rules", reGlobalAllow, store.TargetGlobal, map[string]string{"policy": "CEL", "cel_expr": "this is not (( cel"}},
		"new expression, CEL rule": {"/rules", reGlobalCEL, store.TargetGlobal, map[string]string{"cel_expr": "this is not (( cel"}},
		"expression without CEL":   {"/rules", reGlobalAllow, store.TargetGlobal, map[string]string{"cel_expr": celExample}},
		"long description":         {"/rules", reGlobalAllow, store.TargetGlobal, map[string]string{"description": strings.Repeat("d", 1025)}},
		"expiry too long":          {machinePage, reMachine, store.TargetMachine, map[string]string{"expires": "100d"}},
		"expiry too short":         {machinePage, reMachine, store.TargetMachine, map[string]string{"expires": "30m"}},
		"expiry not a duration":    {machinePage, reMachine, store.TargetMachine, map[string]string{"expires": "soon"}},
		"group rule to bad CEL":    {groupPage, reGroupTeam, store.TargetGroup, map[string]string{"policy": "CEL", "cel_expr": "this is not (( cel"}},
		"unknown type":             {"/rules", reGlobalAllow, store.TargetGlobal, map[string]string{"type": "NOPE", "policy": "BLOCKLIST"}},
		"unknown target":           {"/rules", reGlobalAllow, store.TargetGlobal, map[string]string{"target": "everywhere", "policy": "BLOCKLIST"}},
	} {
		s := ruleEditStore()
		a := newEditApp(t, s, true)
		before := mustRule(t, s, c.kind, c.id)
		rec := renderEditForm(t, a, c.page, c.id).submit(t, a, c.change)
		if rec.Code != http.StatusBadRequest {
			t.Errorf("%s: status %d, want 400", name, rec.Code)
		}
		wantNothingWritten(t, s, name, c.kind, before)
	}

	// Only machine rules expire.
	s := ruleEditStore()
	a := newEditApp(t, s, true)
	before := mustRule(t, s, store.TargetGlobal, reGlobalAllow)
	f := renderEditForm(t, a, "/rules", reGlobalAllow)
	f.fields.Set("expires", "1d")
	if rec := f.submit(t, a, map[string]string{"policy": "BLOCKLIST"}); rec.Code != http.StatusBadRequest {
		t.Errorf("an expiry on a global rule: status %d, want 400", rec.Code)
	}
	wantNothingWritten(t, s, "global expiry", store.TargetGlobal, before)
}

func TestRuleEdit_RuleBeingRemovedIsRefused(t *testing.T) {
	s := ruleEditStore()
	a := newEditApp(t, s, true)
	f := renderEditForm(t, a, machinePage, reMachine)
	// Removed with the CLI after the form was drawn: Rudolph keeps it, marked for removal.
	if err := s.RemoveRule(context.Background(), store.Actor{Username: "cli@example.com"}, store.RuleTarget{Kind: store.TargetMachine, MachineID: editMachine}, store.RuleTypeBinary, reMachine); err != nil {
		t.Fatal(err)
	}
	before := mustRule(t, s, store.TargetMachine, reMachine)
	n := len(auditOf(t, s))
	for _, change := range []map[string]string{{"policy": "BLOCKLIST"}, {"description": "back again"}} {
		rec := f.submit(t, a, change)
		if rec.Code < 400 || rec.Code >= 500 {
			t.Errorf("%v on a rule being removed: status %d, want a 4xx refusal", change, rec.Code)
		}
		if after := mustRule(t, s, store.TargetMachine, reMachine); !reflect.DeepEqual(after, before) {
			t.Errorf("%v: the rule being removed was changed to %+v", change, after)
		}
		if len(auditOf(t, s)) != n {
			t.Errorf("%v: something was recorded", change)
		}
	}
}

func TestRuleEdit_StaleFormRefused(t *testing.T) {
	cli := store.Actor{Username: "cli@example.com"}
	for name, c := range map[string]struct {
		change  map[string]string
		meddle  func(*fake.Store)
		gone    bool
		changed string
	}{
		// In place: the message was changed with the CLI since the page was loaded; saving the policy must not put
		// the old message back without the admin seeing the new one.
		"message changed, policy saved": {map[string]string{"policy": "BLOCKLIST"}, func(s *fake.Store) {
			r := mustRuleNoT(s, reGlobalAllow)
			r.CustomMessage = "Changed with the CLI"
			s.AddGlobalRule(r)
		}, false, ""},
		// The policy was changed since; the description change must not bring the old policy back.
		"policy changed, description saved": {map[string]string{"description": "new"}, func(s *fake.Store) {
			r := mustRuleNoT(s, reGlobalAllow)
			r.Policy = store.PolicyBlocklist
			s.AddGlobalRule(r)
		}, false, ""},
		"removed since": {map[string]string{"policy": "BLOCKLIST"}, func(s *fake.Store) {
			if err := s.RemoveRule(context.Background(), cli, store.RuleTarget{Kind: store.TargetGlobal}, store.RuleTypeBinary, reGlobalAllow); err != nil {
				panic(err)
			}
		}, true, ""},
	} {
		s := ruleEditStore()
		a := newEditApp(t, s, true)
		f := renderEditForm(t, a, "/rules", reGlobalAllow)
		c.meddle(s)
		n := len(auditOf(t, s))
		before, _ := ruleIn(t, s, store.TargetGlobal, reGlobalAllow)
		rec := f.submit(t, a, c.change)
		switch {
		case c.gone && rec.Code != http.StatusNotFound && rec.Code != http.StatusConflict:
			t.Errorf("%s: status %d, want 404 or 409", name, rec.Code)
		case !c.gone && rec.Code != http.StatusConflict:
			t.Errorf("%s: status %d, want 409", name, rec.Code)
		case !c.gone && !strings.Contains(visibleText(rec.Body.String()), "changed since"):
			t.Errorf("%s: the page does not say the rule was changed since the page was loaded: %q", name, visibleText(rec.Body.String()))
		}
		after, ok := ruleIn(t, s, store.TargetGlobal, reGlobalAllow)
		if c.gone && ok {
			t.Errorf("%s: a rule removed since the form was drawn was written again: %+v", name, after)
		}
		if !c.gone && !reflect.DeepEqual(after, before) {
			t.Errorf("%s: the rule is now %+v, want it as it was changed meanwhile: %+v", name, after, before)
		}
		if len(auditOf(t, s)) != n {
			t.Errorf("%s: something was recorded", name)
		}
	}
}

// mustRuleNoT reads a global rule of the fixture outside a test's helpers.
func mustRuleNoT(s *fake.Store, identifier string) store.Rule {
	p, err := s.ListGlobalRules(context.Background(), store.RuleFilter{}, store.PageRequest{Limit: 100})
	if err != nil {
		panic(err)
	}
	for _, r := range p.Items {
		if r.Identifier == identifier {
			return r
		}
	}
	panic("no rule " + identifier)
}

func TestRuleEdit_AdminsOnlySameOriginEditingOn(t *testing.T) {
	s := ruleEditStore()
	a := newEditApp(t, s, true)
	f := renderEditForm(t, a, "/rules", reGlobalAllow)
	before := mustRule(t, s, store.TargetGlobal, reGlobalAllow)
	form := url.Values{}
	for k, v := range f.fields {
		form[k] = v
	}
	form.Set("policy", "BLOCKLIST")

	if rec := a.post(t, editRoute, form, a.cookie(t, auth.RoleViewer), true); rec.Code != http.StatusForbidden {
		t.Errorf("viewer: status %d, want 403", rec.Code)
	}
	if rec := a.post(t, editRoute, form, a.cookie(t, auth.RoleAdmin), false); rec.Code != http.StatusForbidden {
		t.Errorf("cross-origin admin: status %d, want 403", rec.Code)
	}
	if rec := a.get(t, editRoute, a.cookie(t, auth.RoleAdmin)); rec.Code != http.StatusMethodNotAllowed {
		t.Errorf("GET: status %d, want 405", rec.Code)
	}
	wantNothingWritten(t, s, "refused POSTs", store.TargetGlobal, before)

	off := newEditApp(t, s, false)
	if rec := off.post(t, editRoute, form, off.cookie(t, auth.RoleAdmin), true); rec.Code != http.StatusNotFound {
		t.Errorf("editing off: status %d, want 404", rec.Code)
	}
	wantNothingWritten(t, s, "editing off", store.TargetGlobal, before)

	// The admin's own POST goes through.
	if rec := a.post(t, editRoute, form, a.cookie(t, auth.RoleAdmin), true); rec.Code != http.StatusSeeOther {
		t.Errorf("admin: status %d, want 303", rec.Code)
	}
}

// ---- the event detail button label and notification app name ----

// Rudolph's rules carry four message fields (rules.SantaRule: CustomMessage, CustomURL, EventDetailButtonLabel,
// NotificationAppName), all of which rudolph rule update changes. store.Rule is to carry the last two under those
// names; they are reached by reflection so that the rest of this package compiles before they exist.
func setRuleField(t *testing.T, r *store.Rule, name, value string) {
	t.Helper()
	f := reflect.ValueOf(r).Elem().FieldByName(name)
	if !f.IsValid() || f.Kind() != reflect.String {
		t.Fatalf("store.Rule has no string field %s (Rudolph's rules.SantaRule.%s)", name, name)
	}
	f.SetString(value)
}

func ruleField(t *testing.T, r store.Rule, name string) string {
	t.Helper()
	f := reflect.ValueOf(r).FieldByName(name)
	if !f.IsValid() || f.Kind() != reflect.String {
		t.Fatalf("store.Rule has no string field %s (Rudolph's rules.SantaRule.%s)", name, name)
	}
	return f.String()
}

func detailedRuleStore(t *testing.T) *fake.Store {
	t.Helper()
	s := ruleEditStore()
	r := mustRule(t, s, store.TargetGlobal, reGlobalAllow)
	setRuleField(t, &r, "EventDetailButtonLabel", "Ask IT")
	setRuleField(t, &r, "NotificationAppName", "Lab Tool")
	s.AddGlobalRule(r)
	return s
}

func TestRuleEdit_EventDetailAndAppNameShownAndUpdatedInPlace(t *testing.T) {
	s := detailedRuleStore(t)
	a := newEditApp(t, s, true)
	f := renderEditForm(t, a, "/rules", reGlobalAllow)
	if f.fields.Get("event_detail_button_label") != "Ask IT" || f.fields.Get("notification_app_name") != "Lab Tool" {
		t.Errorf("the form shows event_detail_button_label %q and notification_app_name %q, want Ask IT and Lab Tool",
			f.fields.Get("event_detail_button_label"), f.fields.Get("notification_app_name"))
	}
	rec := f.submit(t, a, map[string]string{"event_detail_button_label": "More details", "notification_app_name": ""})
	see303To(t, rec, "/rules")
	r := mustRule(t, s, store.TargetGlobal, reGlobalAllow)
	if ruleField(t, r, "EventDetailButtonLabel") != "More details" || ruleField(t, r, "NotificationAppName") != "" ||
		r.CustomMessage != "Approved" || r.CustomURL != "https://help.example.com/approved" || r.Policy != store.PolicyAllowlist ||
		r.Description != "lab tool" || !r.CollectAllowedEvents {
		t.Errorf("rule %+v; want the new label, no app name, and the rest kept", r)
	}
	wantUpdate(t, s, "global", "BINARY rule "+reGlobalAllow+" ALLOWLIST, rule options changed")

	// A policy update keeps them.
	s = detailedRuleStore(t)
	a = newEditApp(t, s, true)
	see303To(t, renderEditForm(t, a, "/rules", reGlobalAllow).submit(t, a, map[string]string{"policy": "BLOCKLIST"}), "/rules")
	r = mustRule(t, s, store.TargetGlobal, reGlobalAllow)
	if ruleField(t, r, "EventDetailButtonLabel") != "Ask IT" || ruleField(t, r, "NotificationAppName") != "Lab Tool" {
		t.Errorf("rule %+v; a policy update lost the label or the app name", r)
	}
}

func TestRuleEdit_DescriptionKeepsEventDetailAndAppName(t *testing.T) {
	s := detailedRuleStore(t)
	a := newEditApp(t, s, true)
	see303To(t, renderEditForm(t, a, "/rules", reGlobalAllow).submit(t, a, map[string]string{"description": "renamed"}), "/rules")
	r := mustRule(t, s, store.TargetGlobal, reGlobalAllow)
	if r.Description != "renamed" || ruleField(t, r, "EventDetailButtonLabel") != "Ask IT" || ruleField(t, r, "NotificationAppName") != "Lab Tool" ||
		r.CustomURL != "https://help.example.com/approved" || r.CustomMessage != "Approved" || !r.CollectAllowedEvents {
		t.Errorf("rule %+v; want the new description with the message, URL, label, app name and collection kept", r)
	}
	wantUpdate(t, s, "global", "BINARY rule "+reGlobalAllow+" ALLOWLIST, description changed")
}
