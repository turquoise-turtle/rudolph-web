package web_test

// env_values in CEL rules (owner decision): Santa 2026.11 adds env_values, every value of each environment variable,
// in order, as map(string, list(string)). The checker accepts it, so the add and edit forms save a rule that uses it
// as any other CEL rule (303, written). Santa before 2026.11 cannot compile such an expression and drops the rule
// when it syncs, so wherever an admin adds or edits a CEL rule the web view warns, without refusing: the row of each
// rule whose expression references env_values, on /rules, a Mac's page and a group's page (where the edit form is,
// and where the add form redirects back to), shows the warning from santacel.Warnings in an element with the class
// cel-warning. The try form on /rules/cel shows the same warning (class cel-warning) for such an expression, and its
// sample execution provides env_values from the envs lines: every NAME=value line, in order, adds value to
// env_values[NAME], so a name given twice has both values. /rules/cel lists env_values among the variables, with
// Santa 2026.11, and the answer for an expression reading it says it is not cached because of env_values.

import (
	"html"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"testing"

	"github.com/turquoise-turtle/rudolph-web/internal/auth"
	"github.com/turquoise-turtle/rudolph-web/internal/store"
)

const (
	celEnvValuesRule  = "has(env_values.NODE_OPTIONS) && (size(env_values.NODE_OPTIONS) > 1 || env_values.NODE_OPTIONS.exists(v, v.contains('--inspect'))) ? BLOCKLIST : ALLOWLIST"
	celEnvValuesOnce  = "has(env_values.X) && env_values.X == ['safe'] ? ALLOWLIST : BLOCKLIST"
	celEnvValuesTeam  = "F6G7H8J9K2"
	celEnvValuesGroup = "ABCDE67890"
)

var (
	celEnvValuesSHA     = strings.Repeat("e6", 32)
	celEnvValuesMachine = strings.Repeat("e7", 32)

	celWarningStart = regexp.MustCompile(`<([a-zA-Z][a-zA-Z0-9]*)\b[^>]*\bclass="[^"]*\bcel-warning\b[^"]*"[^>]*>`)
	celConsequence  = regexp.MustCompile(`(?i)skip|ignor|drop|discard|not (be )?(applied|stored|saved|added|used)|never (applied|reach|used)`)
)

// celWarnings returns the text of every element with the class cel-warning in body.
func celWarnings(body string) []string {
	var out []string
	for _, m := range celWarningStart.FindAllStringSubmatchIndex(body, -1) {
		tag := body[m[2]:m[3]]
		rest := body[m[1]:]
		end := strings.Index(rest, "</"+tag+">")
		if end < 0 {
			end = len(rest)
		}
		out = append(out, visibleText(rest[:end]))
	}
	return out
}

// wantEnvValuesWarning fails unless body has a cel-warning naming env_values, 2026.11 and what happens on older Macs.
func wantEnvValuesWarning(t *testing.T, where, body string) {
	t.Helper()
	ws := celWarnings(body)
	if len(ws) == 0 {
		t.Errorf("%s: no element with class cel-warning for an expression using env_values", where)
		return
	}
	w := strings.Join(ws, " ")
	for _, want := range []string{"env_values", "2026.11"} {
		if !strings.Contains(w, want) {
			t.Errorf("%s: the warning %q does not mention %s", where, w, want)
		}
	}
	if !celConsequence.MatchString(w) {
		t.Errorf("%s: the warning %q does not say what happens on older Macs (the rule is skipped, not applied)", where, w)
	}
}

func TestCELEnvValues_AddSavesAndTheRowWarns(t *testing.T) {
	back := map[string]string{"global": "/rules", "machine": "/machines/" + editMachine, "group": "/groups/eng"}
	for _, target := range []string{"global", "machine", "group"} {
		s := celStore()
		a := newEditApp(t, s, true)
		admin := a.cookie(t, auth.RoleAdmin)
		rec := a.post(t, "/admin/rules", celForm(target, celEnvValuesRule), admin, true)
		if rec.Code != http.StatusSeeOther {
			t.Errorf("%s: status %d, want 303: a warning does not stop the rule being saved\n%s", target, rec.Code, visibleText(rec.Body.String()))
			continue
		}
		rules := rulesOf(t, s, target)
		if len(rules) != 1 || rules[0].Policy != store.PolicyCEL || rules[0].CELExpr != celEnvValuesRule {
			t.Errorf("%s rules %+v; want the CEL rule with the env_values expression", target, rules)
		}
		if u, err := url.Parse(rec.Header().Get("Location")); err != nil || u.Path != back[target] {
			t.Errorf("%s: redirect to %q, want %s", target, rec.Header().Get("Location"), back[target])
		}
		body := a.get(t, back[target], admin).Body.String()
		wantEnvValuesWarning(t, target+" page, row of the rule just added", ruleRow(t, body, celProfiles))
	}
}

func TestCELEnvValues_EditSavesAndTheRowWarns(t *testing.T) {
	s := ruleEditStore()
	a := newEditApp(t, s, true)
	admin := a.cookie(t, auth.RoleAdmin)
	before := a.get(t, "/rules", admin).Body.String()
	if w := celWarnings(ruleRow(t, before, reGlobalCEL)); len(w) != 0 {
		t.Errorf("the row of a CEL rule without env_values warns: %q", w)
	}

	rec := renderEditForm(t, a, "/rules", reGlobalCEL).submit(t, a, map[string]string{"cel_expr": celEnvValuesRule})
	see303To(t, rec, "/rules")
	if r := mustRule(t, s, store.TargetGlobal, reGlobalCEL); r.CELExpr != celEnvValuesRule {
		t.Errorf("rule %+v; want the env_values expression saved", r)
	}
	wantUpdate(t, s, "global", "BINARY rule "+reGlobalCEL+" CEL, CEL expression changed")
	wantEnvValuesWarning(t, "/rules, row of the edited rule", ruleRow(t, a.get(t, "/rules", admin).Body.String(), reGlobalCEL))

	// A rule changed to CEL with an env_values expression is saved and warns too.
	rec = renderEditForm(t, a, "/rules", reGlobalAllow).submit(t, a, map[string]string{"policy": "CEL", "cel_expr": celEnvValuesOnce})
	see303To(t, rec, "/rules")
	if r := mustRule(t, s, store.TargetGlobal, reGlobalAllow); r.Policy != store.PolicyCEL || r.CELExpr != celEnvValuesOnce {
		t.Errorf("rule %+v; want CEL with the env_values expression", r)
	}
	wantEnvValuesWarning(t, "/rules, row of the rule changed to CEL", ruleRow(t, a.get(t, "/rules", admin).Body.String(), reGlobalAllow))
}

func TestCELEnvValues_EveryRulesPageWarnsOnTheRuleOnly(t *testing.T) {
	s := ruleEditStore()
	s.AddGlobalRule(store.Rule{RuleType: store.RuleTypeBinary, Policy: store.PolicyCEL, Identifier: celEnvValuesSHA, CELExpr: celEnvValuesRule, State: store.RuleStateInForce})
	s.AddMachineRule(editMachine, store.Rule{RuleType: store.RuleTypeBinary, Policy: store.PolicyCEL, Identifier: celEnvValuesMachine, CELExpr: celEnvValuesOnce, State: store.RuleStateInForce})
	s.AddMachineRule(editMachine, store.Rule{RuleType: store.RuleTypeTeamID, Policy: store.PolicyCEL, Identifier: celEnvValuesTeam, CELExpr: celExample, State: store.RuleStateInForce})
	s.AddGroupRule("eng", store.Rule{RuleType: store.RuleTypeTeamID, Policy: store.PolicyCEL, Identifier: celEnvValuesGroup, CELExpr: celEnvValuesRule, State: store.RuleStateInForce})
	a := newEditApp(t, s, true)
	admin := a.cookie(t, auth.RoleAdmin)

	for _, tc := range []struct{ page, warns, quiet string }{
		{"/rules", celEnvValuesSHA, reGlobalCEL},
		{machinePage, celEnvValuesMachine, celEnvValuesTeam},
		{groupPage, celEnvValuesGroup, reGroupTeam},
	} {
		rec := a.get(t, tc.page, admin)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s: status %d", tc.page, rec.Code)
		}
		body := rec.Body.String()
		wantEnvValuesWarning(t, tc.page, ruleRow(t, body, tc.warns))
		if w := celWarnings(ruleRow(t, body, tc.quiet)); len(w) != 0 {
			t.Errorf("%s: the row of %s, which does not use env_values, warns: %q", tc.page, tc.quiet, w)
		}
	}
}

func TestCELEnvValues_TryForm(t *testing.T) {
	a := newEditApp(t, celStore(), false)
	try := func(q url.Values) string {
		t.Helper()
		code, body := a.viewerGet(t, "/rules/cel?"+q.Encode())
		if code != http.StatusOK {
			t.Fatalf("%v: status %d\n%s", q, code, visibleText(body))
		}
		return body
	}

	// Each NAME=value line adds a value to env_values[NAME], in order.
	body := try(url.Values{"expr": {celEnvValuesOnce}, "envs": {"HOME=/Users/user\r\nX=safe"}})
	if got := celOutput(t, body, "cel-result"); got != "ALLOWLIST" {
		t.Errorf("X set once to safe: %q, want ALLOWLIST", got)
	}
	if got := celOutput(t, body, "cel-cache"); got != "not cached" {
		t.Errorf("an expression reading env_values: %q, want not cached", got)
	}
	wantEnvValuesWarning(t, "try form", body)
	if m := regexp.MustCompile(`(?s)<p class="cel-answer"[^>]*>(.*?)</p>`).FindStringSubmatch(body); m == nil || !strings.Contains(html.UnescapeString(m[1]), "env_values") {
		t.Errorf("the answer does not name env_values among what the expression reads")
	}

	body = try(url.Values{"expr": {celEnvValuesOnce}, "envs": {"X=safe\nX=other"}})
	if got := celOutput(t, body, "cel-result"); got != "BLOCKLIST" {
		t.Errorf("X set twice: %q, want BLOCKLIST", got)
	}

	body = try(url.Values{"expr": {"env_values.X == ['first', 'second'] ? ALLOWLIST : BLOCKLIST"}, "envs": {"X=first\nY=1\nX=second"}})
	if got := celOutput(t, body, "cel-result"); got != "ALLOWLIST" {
		t.Errorf("X=first then X=second: %q, want ALLOWLIST (every value, in order)", got)
	}

	body = try(url.Values{"expr": {celEnvValuesOnce}})
	if got := celOutput(t, body, "cel-result"); got != "BLOCKLIST" {
		t.Errorf("no environment: %q, want BLOCKLIST", got)
	}

	// envs keeps working as before.
	body = try(url.Values{"expr": {"envs.X == 'safe' ? ALLOWLIST : BLOCKLIST"}, "envs": {"X=safe"}})
	if got := celOutput(t, body, "cel-result"); got != "ALLOWLIST" {
		t.Errorf("envs: %q, want ALLOWLIST", got)
	}
	if w := celWarnings(body); len(w) != 0 {
		t.Errorf("an expression without env_values warns: %q", w)
	}
	body = try(url.Values{"expr": {celExpr}, "args": {"/usr/bin/profiles\nlist"}})
	if w := celWarnings(body); len(w) != 0 {
		t.Errorf("an expression without env_values warns: %q", w)
	}
}

func TestCELEnvValues_HelpPageListsIt(t *testing.T) {
	a := newEditApp(t, celStore(), false)
	code, body := a.viewerGet(t, "/rules/cel")
	if code != http.StatusOK {
		t.Fatalf("status %d", code)
	}
	plain := visibleText(body)
	mustContain(t, plain, "env_values", "2026.11")
	if w := celWarnings(body); len(w) != 0 {
		t.Errorf("the page without a try shows a cel-warning: %q", w)
	}
}
