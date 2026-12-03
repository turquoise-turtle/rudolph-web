package web_test

// Each group's table on the machine page has an "On this Mac" column saying whether that rule is the one the Mac
// gets (owner approved), following Rudolph's precedence for one rule type and identifier on one Mac (Rudolph's
// docs/groups.md, "Precedence"):
//   - one of the Mac's own rules in force wins: every group rule for that key is overridden;
//   - otherwise the strongest rule among the Mac's groups wins (BLOCKLIST, SILENT_TTY_BLOCKLIST,
//     SILENT_GUI_BLOCKLIST, SILENT_BLOCKLIST, CEL, ALLOWLIST, ALLOWLIST_COMPILER), and for equal policies the rule of
//     the group whose name sorts first; the winner applies and each loser names the group and policy that beat it,
//     as "Beaten by group admins (BLOCKLIST)" (owner approved: no possessive, which reads oddly after a name ending
//     in s);
//   - a rule being removed or expired is no longer sent, so it neither wins nor beats another.
// Only the rules shown on the page are compared.

import (
	"html"
	"net/http"
	"regexp"
	"strings"
	"testing"

	"github.com/turquoise-turtle/rudolph-web/internal/store"
	"github.com/turquoise-turtle/rudolph-web/internal/store/fake"
)

const (
	onMacKey   = "eeee000000000000000000000000000000000000000000000000000000000005"
	onMacOther = "ffff000000000000000000000000000000000000000000000000000000000006"
)

var (
	onMacThRe    = regexp.MustCompile(`(?is)<th[^>]*>(.*?)</th>`)
	onMacSpaceRe = regexp.MustCompile(`\s+`)
	onMacApplies = regexp.MustCompile(`(?i)^applies\b`)
	onMacOverRe  = regexp.MustCompile(`(?i)overrid`)
	onMacBeatRe  = regexp.MustCompile(`(?i)beaten`)
)

// onMacText is an HTML fragment's text as a reader sees it: tags dropped, entities decoded (the template escapes
// apostrophes and parentheses may come escaped too), and runs of space collapsed.
func onMacText(s string) string {
	return strings.TrimSpace(onMacSpaceRe.ReplaceAllString(html.UnescapeString(gruleTagRe.ReplaceAllString(s, " ")), " "))
}

// onMacColumn returns the position of the "On this Mac" column among the headers of a group's table, or -1.
func onMacColumn(block string) int {
	for i, m := range onMacThRe.FindAllStringSubmatch(block, -1) {
		if strings.EqualFold(onMacText(m[1]), "On this Mac") {
			return i
		}
	}
	return -1
}

// onMacCell returns the text of the "On this Mac" cell in a group's row for identifier. It fails the test when the
// group's table has no such column or no such row, since every other check depends on reading that cell.
func onMacCell(t *testing.T, section, group, identifier string) string {
	t.Helper()
	block := groupRulesBlock(t, section, group)
	col := onMacColumn(block)
	if col < 0 {
		t.Fatalf("%s's rules table has no \"On this Mac\" column:\n%s", group, block)
	}
	row := groupRuleRow(block, identifier)
	if row == "" {
		t.Fatalf("no row for %s in %s's rules:\n%s", identifier, group, block)
	}
	cells := strings.Split(row, "<td")[1:]
	if col >= len(cells) {
		t.Fatalf("%s's row for %s has %d cells, no \"On this Mac\" cell at column %d:\n%s", group, identifier, len(cells), col+1, row)
	}
	cell := cells[col]
	if i := strings.Index(cell, ">"); i >= 0 {
		cell = cell[i+1:]
	}
	if i := strings.Index(cell, "</td>"); i >= 0 {
		cell = cell[:i]
	}
	return onMacText(cell)
}

// beatenBy matches a loser's cell naming the winning group and policy, as "Beaten by group admins (BLOCKLIST)".
func beatenBy(group string, policy store.Policy) *regexp.Regexp {
	return regexp.MustCompile(`(?i)^beaten by group\s+` + regexp.QuoteMeta(group) + `\s+\(` + regexp.QuoteMeta(string(policy)) + `\)\s*$`)
}

// onMacStore is groupRulesStore with a third effective group, ops (assigned), so three groups can compete; quiet and
// ghost still do not reach the Mac.
func onMacStore() *fake.Store {
	s := groupRulesStore()
	s.AddGroup(store.Group{Name: "ops", Description: "Operations"})
	s.SetMachineGroups(gruleMac, []string{"admins", "ghost", "ops"}, []string{"eng", "quiet"}, []string{"Eng", "Quiet"})
	return s
}

func onMacRule(policy store.Policy, identifier string, state store.RuleState) store.Rule {
	r := store.Rule{RuleType: store.RuleTypeBinary, Policy: policy, Identifier: identifier, State: state}
	if policy == store.PolicyCEL {
		r.CELExpr = "target.signing_time >= timestamp('2025-01-01T00:00:00Z')"
	}
	return r
}

func onMacSection(t *testing.T, s *fake.Store) string {
	t.Helper()
	a := newApp(t, s, 10)
	code, body := a.viewerGet(t, "/machines/"+gruleMac)
	if code != http.StatusOK {
		t.Fatalf("status %d", code)
	}
	return groupRulesSection(t, body)
}

func wantApplies(t *testing.T, section, group, identifier string) {
	t.Helper()
	if cell := onMacCell(t, section, group, identifier); !onMacApplies.MatchString(cell) {
		t.Errorf("%s's rule for %s: On this Mac %q, want Applies", group, identifier, cell)
	}
}

func wantBeaten(t *testing.T, section, group, identifier, winner string, policy store.Policy) {
	t.Helper()
	if cell := onMacCell(t, section, group, identifier); !beatenBy(winner, policy).MatchString(cell) {
		t.Errorf("%s's rule for %s: On this Mac %q, want \"Beaten by group %s (%s)\"", group, identifier, cell, winner, policy)
	}
}

func TestMachineGroupRules_OnThisMac_ColumnAndUncontestedRulesApply(t *testing.T) {
	section := onMacSection(t, groupRulesStore())
	for _, g := range []string{"eng", "admins"} {
		if onMacColumn(groupRulesBlock(t, section, g)) < 0 {
			t.Errorf("%s's rules table has no \"On this Mac\" column header", g)
		}
	}
	// None of these has a competitor of the same type and identifier.
	wantApplies(t, section, "admins", gruleAdminSHA)
	wantApplies(t, section, "eng", gruleEngSigned)
	wantApplies(t, section, "eng", gruleEngTeam+"<")
}

// The block wins whichever group's name sorts first, so the result is not just the tie-break.
func TestMachineGroupRules_OnThisMac_BlockBeatsAllowInAnotherGroup(t *testing.T) {
	t.Run("block in the group sorting first", func(t *testing.T) {
		s := onMacStore()
		s.AddGroupRule("admins", onMacRule(store.PolicyBlocklist, onMacKey, store.RuleStateInForce))
		s.AddGroupRule("eng", onMacRule(store.PolicyAllowlist, onMacKey, store.RuleStateInForce))
		section := onMacSection(t, s)
		wantApplies(t, section, "admins", onMacKey)
		wantBeaten(t, section, "eng", onMacKey, "admins", store.PolicyBlocklist)
	})
	t.Run("block in the group sorting last", func(t *testing.T) {
		s := onMacStore()
		s.AddGroupRule("admins", onMacRule(store.PolicyAllowlist, onMacKey, store.RuleStateInForce))
		s.AddGroupRule("eng", onMacRule(store.PolicyBlocklist, onMacKey, store.RuleStateInForce))
		section := onMacSection(t, s)
		wantApplies(t, section, "eng", onMacKey)
		wantBeaten(t, section, "admins", onMacKey, "eng", store.PolicyBlocklist)
	})
}

func TestMachineGroupRules_OnThisMac_EqualPoliciesGoToTheGroupSortingFirst(t *testing.T) {
	s := onMacStore()
	for _, g := range []string{"ops", "eng", "admins"} {
		s.AddGroupRule(g, onMacRule(store.PolicyBlocklist, onMacKey, store.RuleStateInForce))
	}
	section := onMacSection(t, s)
	wantApplies(t, section, "admins", onMacKey)
	wantBeaten(t, section, "eng", onMacKey, "admins", store.PolicyBlocklist)
	wantBeaten(t, section, "ops", onMacKey, "admins", store.PolicyBlocklist)
}

func TestMachineGroupRules_OnThisMac_CELBeatsAllowButNotSilentBlock(t *testing.T) {
	t.Run("CEL beats ALLOWLIST", func(t *testing.T) {
		s := onMacStore()
		s.AddGroupRule("eng", onMacRule(store.PolicyCEL, onMacKey, store.RuleStateInForce))
		s.AddGroupRule("admins", onMacRule(store.PolicyAllowlist, onMacKey, store.RuleStateInForce))
		section := onMacSection(t, s)
		wantApplies(t, section, "eng", onMacKey)
		wantBeaten(t, section, "admins", onMacKey, "eng", store.PolicyCEL)
	})
	t.Run("SILENT_BLOCKLIST beats CEL and ALLOWLIST", func(t *testing.T) {
		s := onMacStore()
		s.AddGroupRule("admins", onMacRule(store.PolicyCEL, onMacKey, store.RuleStateInForce))
		s.AddGroupRule("eng", onMacRule(store.PolicyAllowlist, onMacKey, store.RuleStateInForce))
		s.AddGroupRule("ops", onMacRule(store.PolicySilentBlocklist, onMacKey, store.RuleStateInForce))
		section := onMacSection(t, s)
		wantApplies(t, section, "ops", onMacKey)
		wantBeaten(t, section, "admins", onMacKey, "ops", store.PolicySilentBlocklist)
		wantBeaten(t, section, "eng", onMacKey, "ops", store.PolicySilentBlocklist)
	})
}

// Rudolph keys precedence on type and identifier together, so a certificate rule never competes with a binary rule
// even when the hashes match.
func TestMachineGroupRules_OnThisMac_DifferentTypesDoNotCompete(t *testing.T) {
	s := onMacStore()
	s.AddGroupRule("admins", onMacRule(store.PolicyBlocklist, onMacKey, store.RuleStateInForce))
	cert := onMacRule(store.PolicyAllowlist, onMacKey, store.RuleStateInForce)
	cert.RuleType = store.RuleTypeCertificate
	s.AddGroupRule("eng", cert)
	section := onMacSection(t, s)
	wantApplies(t, section, "admins", onMacKey)
	wantApplies(t, section, "eng", onMacKey)
}

func TestMachineGroupRules_OnThisMac_MachineRuleOverridesEveryGroup(t *testing.T) {
	s := onMacStore()
	s.AddGroupRule("admins", onMacRule(store.PolicyBlocklist, onMacKey, store.RuleStateInForce))
	s.AddGroupRule("eng", onMacRule(store.PolicyAllowlist, onMacKey, store.RuleStateInForce))
	s.AddGroupRule("ops", onMacRule(store.PolicyCEL, onMacKey, store.RuleStateInForce))
	s.AddGroupRule("ops", onMacRule(store.PolicyBlocklist, onMacOther, store.RuleStateInForce))
	s.AddMachineRule(gruleMac, onMacRule(store.PolicyAllowlist, onMacKey, store.RuleStateInForce))
	section := onMacSection(t, s)
	for _, g := range []string{"admins", "eng", "ops"} {
		cell := onMacCell(t, section, g, onMacKey)
		if !onMacOverRe.MatchString(cell) {
			t.Errorf("%s's rule for %s: On this Mac %q, want overridden by this Mac's rule", g, onMacKey, cell)
		}
		if onMacApplies.MatchString(cell) || onMacBeatRe.MatchString(cell) {
			t.Errorf("%s's rule for %s: On this Mac %q; the Mac's own rule decides it, not a group's", g, onMacKey, cell)
		}
	}
	wantApplies(t, section, "ops", onMacOther)
}

// A machine rule being removed or expired is no longer sent, so the groups' precedence decides again.
func TestMachineGroupRules_OnThisMac_MachineRuleNotInForceDoesNotOverride(t *testing.T) {
	for _, state := range []store.RuleState{store.RuleStateRemoving, store.RuleStateExpired} {
		t.Run(string(state), func(t *testing.T) {
			s := onMacStore()
			s.AddGroupRule("admins", onMacRule(store.PolicyBlocklist, onMacKey, store.RuleStateInForce))
			s.AddGroupRule("eng", onMacRule(store.PolicyAllowlist, onMacKey, store.RuleStateInForce))
			s.AddMachineRule(gruleMac, onMacRule(store.PolicyAllowlist, onMacKey, state))
			section := onMacSection(t, s)
			for _, g := range []string{"admins", "eng"} {
				if cell := onMacCell(t, section, g, onMacKey); onMacOverRe.MatchString(cell) {
					t.Errorf("%s's rule for %s: On this Mac %q, overridden by a %s machine rule", g, onMacKey, cell, state)
				}
			}
			wantApplies(t, section, "admins", onMacKey)
			wantBeaten(t, section, "eng", onMacKey, "admins", store.PolicyBlocklist)
		})
	}
}

// A group rule being removed or expired is not sent, so it must not read as applying nor push an in-force rule of
// another group aside.
func TestMachineGroupRules_OnThisMac_GroupRuleNotInForceNeitherWinsNorBeats(t *testing.T) {
	for _, state := range []store.RuleState{store.RuleStateRemoving, store.RuleStateExpired} {
		t.Run(string(state), func(t *testing.T) {
			s := onMacStore()
			s.AddGroupRule("admins", onMacRule(store.PolicyBlocklist, onMacKey, state))
			s.AddGroupRule("eng", onMacRule(store.PolicyAllowlist, onMacKey, store.RuleStateInForce))
			section := onMacSection(t, s)
			if cell := onMacCell(t, section, "admins", onMacKey); onMacApplies.MatchString(cell) {
				t.Errorf("admins' %s rule for %s: On this Mac %q; a rule not sent does not apply", state, onMacKey, cell)
			}
			wantApplies(t, section, "eng", onMacKey)
		})
	}
}
