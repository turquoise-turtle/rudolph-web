package web_test

// The machine page shows the rules the Mac gets from its groups (owner request: "add the group rules for a device
// shown on the machine page"), beside its machine-specific rules, so an admin can see everything Rudolph sends it.
//   - A section headed with "group rules" (any case) lists, for each effective group (assigned registered groups and
//     reported groups that count reported membership, as Rudolph works them out; the Ungrouped group's rules for a
//     Mac in none), that group's rules under its name linked to the group's page, with at least the type, policy,
//     identifier and description.
//   - Each group's rules are one bounded ListGroupRules read (at most 50); when the group has more, the section says
//     so and links to the group's page for the rest.
//   - A group rule that a machine-specific rule of the same type and identifier beats is marked as overridden.
//   - A group whose rules cannot be read gets a note and the rest of the page still renders.
//   - Read-only for viewers and admins alike: changing a group's rules belongs on the group's page.

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"testing"

	"github.com/turquoise-turtle/rudolph-web/internal/auth"
	"github.com/turquoise-turtle/rudolph-web/internal/store"
	"github.com/turquoise-turtle/rudolph-web/internal/store/fake"
)

const (
	gruleMac       = "F0F0F0F0-1111-4111-8111-F0F0F0F0F0F0"
	gruleLonely    = "F1F1F1F1-2222-4222-8222-F1F1F1F1F1F1"
	gruleEngSigned = "EQHXZ8M8AV:com.google.GeminiMacOS"
	gruleEngTeam   = "EQHXZ8M8AV"
	gruleAdminSHA  = "aaaa000000000000000000000000000000000000000000000000000000000001"
	gruleQuietSHA  = "bbbb000000000000000000000000000000000000000000000000000000000002"
	gruleUngrouped = "cccc000000000000000000000000000000000000000000000000000000000003"
	gruleUnregSHA  = "dddd000000000000000000000000000000000000000000000000000000000004"
)

// groupRulesStore has a Mac in two effective groups: admins (assigned) and eng (reported, and eng counts reported
// membership). It also reports quiet, which counts only assigned Macs, and is assigned ghost, which is not a
// registered group, so neither of their rules reaches it.
func groupRulesStore() *fake.Store {
	s := fake.New()
	s.AddGroup(store.Group{Name: "eng", Description: "Engineering", AcceptReported: true})
	s.AddGroup(store.Group{Name: "admins", Description: "Admin Macs"})
	s.AddGroup(store.Group{Name: "quiet", Description: "Assigned only"})
	s.AddGroup(store.Group{Name: store.UngroupedGroup})
	s.AddGroupRule("eng", store.Rule{RuleType: store.RuleTypeSigningID, Policy: store.PolicyBlocklist, Identifier: gruleEngSigned, Description: "No Gemini on Eng", State: store.RuleStateInForce})
	s.AddGroupRule("eng", store.Rule{RuleType: store.RuleTypeTeamID, Policy: store.PolicyAllowlist, Identifier: gruleEngTeam, Description: "Google team", State: store.RuleStateInForce})
	s.AddGroupRule("admins", store.Rule{RuleType: store.RuleTypeBinary, Policy: store.PolicyAllowlist, Identifier: gruleAdminSHA, Description: "Admin tool", State: store.RuleStateInForce})
	s.AddGroupRule("quiet", store.Rule{RuleType: store.RuleTypeBinary, Policy: store.PolicyBlocklist, Identifier: gruleQuietSHA, State: store.RuleStateInForce})
	s.AddGroupRule("ghost", store.Rule{RuleType: store.RuleTypeBinary, Policy: store.PolicyBlocklist, Identifier: gruleUnregSHA, State: store.RuleStateInForce})
	s.AddGroupRule(store.UngroupedGroup, store.Rule{RuleType: store.RuleTypeBinary, Policy: store.PolicyBlocklist, Identifier: gruleUngrouped, Description: "Ungrouped block", State: store.RuleStateInForce})
	s.AddMachine(store.Machine{MachineID: gruleMac, Hostname: "grouped-mac", LastSeen: fixedNow})
	s.AddMachine(store.Machine{MachineID: gruleLonely, Hostname: "lonely-mac", LastSeen: fixedNow})
	s.SetMachineGroups(gruleMac, []string{"admins", "ghost"}, []string{"eng", "quiet"}, []string{"Eng", "Quiet"})
	return s
}

var gruleH2Re = regexp.MustCompile(`(?is)<h2[^>]*>(.*?)</h2>`)
var gruleTagRe = regexp.MustCompile(`<[^>]*>`)

// groupRulesSection returns the page's group rules section: from the <h2> whose text mentions group rules to the
// next <h2>, or to the end of the page. It fails the test when there is none.
func groupRulesSection(t *testing.T, body string) string {
	t.Helper()
	for _, m := range gruleH2Re.FindAllStringSubmatchIndex(body, -1) {
		text := strings.ToLower(gruleTagRe.ReplaceAllString(body[m[2]:m[3]], ""))
		if !strings.Contains(text, "group rules") {
			continue
		}
		rest := body[m[1]:]
		if end := strings.Index(rest, "<h2"); end >= 0 {
			rest = rest[:end]
		}
		return body[m[0]:m[1]] + rest
	}
	t.Fatalf("no <h2> mentioning group rules on the machine page")
	return ""
}

// groupRulesBlock returns the part of the section for one group: from its first link to the group's page to the first
// link to another group's page, so a group's rules can be told from the next group's. When the groups are folded,
// the block stops at the next group's <details>, so that group's summary counts are not read as this group's
// whether the link sits inside its <summary> or after it.
func groupRulesBlock(t *testing.T, section, group string) string {
	t.Helper()
	own := `href="/groups/` + group + `"`
	start := strings.Index(section, own)
	if start < 0 {
		t.Fatalf("group rules section has no link to group %q", group)
	}
	rest := section[start+len(own):]
	pos := 0
	for {
		i := strings.Index(rest[pos:], `href="/groups/`)
		if i < 0 {
			return section[start:]
		}
		at := pos + i
		target := rest[at+len(`href="/groups/`):]
		if !strings.HasPrefix(target, group+`"`) && !strings.HasPrefix(target, group+`/`) && !strings.HasPrefix(target, group+`?`) {
			block := section[start : start+len(own)+at]
			// Only an unclosed <details> is the next group's opening; this group's own closes before it.
			if d := strings.LastIndex(block, "<details"); d > 0 && d > strings.LastIndex(block, "</details>") {
				block = block[:d]
			}
			return block
		}
		pos = at + 1
	}
}

// groupRuleRow returns the table row in s that shows identifier, or "" when none does.
func groupRuleRow(s, identifier string) string {
	for _, row := range strings.Split(s, "<tr")[1:] {
		if end := strings.Index(row, "</tr>"); end >= 0 {
			row = row[:end]
		}
		if strings.Contains(row, identifier) {
			return row
		}
	}
	return ""
}

func TestMachineGroupRules_ShowsEachEffectiveGroupsRules(t *testing.T) {
	a := newApp(t, groupRulesStore(), 10)
	code, body := a.viewerGet(t, "/machines/"+gruleMac)
	if code != http.StatusOK {
		t.Fatalf("status %d", code)
	}
	section := groupRulesSection(t, body)
	for _, col := range []string{"Type", "Policy", "Identifier", "Description"} {
		if !regexp.MustCompile(`(?i)<th[^>]*>\s*` + col + `\b`).MatchString(section) {
			t.Errorf("group rules section has no %s column", col)
		}
	}

	eng := groupRulesBlock(t, section, "eng")
	mustContain(t, eng, gruleEngSigned, "SIGNINGID", "BLOCKLIST", "No Gemini on Eng", gruleEngTeam, "TEAMID", "ALLOWLIST", "Google team")
	mustNotContain(t, eng, gruleAdminSHA)

	admins := groupRulesBlock(t, section, "admins")
	mustContain(t, admins, gruleAdminSHA, "BINARY", "ALLOWLIST", "Admin tool")
	mustNotContain(t, admins, gruleEngSigned, gruleEngTeam)

	// quiet counts only assigned Macs and ghost is not a registered group, so Rudolph sends neither's rules; the
	// Mac is in groups, so it does not get the Ungrouped rules either.
	mustNotContain(t, section, gruleQuietSHA, `href="/groups/quiet"`, gruleUnregSHA, gruleUngrouped, `href="/groups/rudolph:ungrouped"`)
}

func TestMachineGroupRules_UngroupedMacGetsUngroupedRules(t *testing.T) {
	a := newApp(t, groupRulesStore(), 10)
	code, body := a.viewerGet(t, "/machines/"+gruleLonely)
	if code != http.StatusOK {
		t.Fatalf("status %d", code)
	}
	section := groupRulesSection(t, body)
	block := groupRulesBlock(t, section, "rudolph:ungrouped")
	mustContain(t, block, "Ungrouped", gruleUngrouped, "BLOCKLIST", "Ungrouped block")
	mustNotContain(t, section, gruleEngSigned, gruleAdminSHA, gruleQuietSHA)
}

func TestMachineGroupRules_NoGroupRulesApply(t *testing.T) {
	s := fake.New()
	s.AddGroup(store.Group{Name: "eng", AcceptReported: true})
	s.AddGroupRule("eng", store.Rule{RuleType: store.RuleTypeSigningID, Policy: store.PolicyBlocklist, Identifier: gruleEngSigned, State: store.RuleStateInForce})
	s.AddMachine(store.Machine{MachineID: gruleLonely, Hostname: "lonely-mac", LastSeen: fixedNow})
	a := newApp(t, s, 10)
	code, body := a.viewerGet(t, "/machines/"+gruleLonely)
	if code != http.StatusOK {
		t.Fatalf("status %d", code)
	}
	section := groupRulesSection(t, body)
	if strings.Contains(section, "<td") {
		t.Errorf("group rules section has table cells for a Mac no group rule reaches:\n%s", section)
	}
	mustNotContain(t, section, gruleEngSigned)
	if !regexp.MustCompile(`(?i)\bno\b[^<]*\brules\b|\bnone\b`).MatchString(gruleTagRe.ReplaceAllString(section, " ")) {
		t.Errorf("group rules section does not say that no group rules apply:\n%s", section)
	}
}

func TestMachineGroupRules_GroupWithNoRulesSaysSo(t *testing.T) {
	s := groupRulesStore()
	s.AddGroup(store.Group{Name: "empty", Description: "No rules yet"})
	s.SetMachineGroups(gruleMac, []string{"admins", "empty"}, []string{"eng"}, []string{"Eng"})
	a := newApp(t, s, 10)
	code, body := a.viewerGet(t, "/machines/"+gruleMac)
	if code != http.StatusOK {
		t.Fatalf("status %d", code)
	}
	section := groupRulesSection(t, body)
	empty := groupRulesBlock(t, section, "empty")
	if strings.Contains(empty, "<td") {
		t.Errorf("a group with no rules has table cells:\n%s", empty)
	}
	if !regexp.MustCompile(`(?i)\bno\b[^<]*\brules\b|\bnone\b`).MatchString(gruleTagRe.ReplaceAllString(empty, " ")) {
		t.Errorf("the group with no rules does not say so:\n%s", empty)
	}
	mustContain(t, groupRulesBlock(t, section, "admins"), gruleAdminSHA)
}

func TestMachineGroupRules_CappedWithLinkToTheGroupPage(t *testing.T) {
	s := groupRulesStore()
	for i := 0; i < 60; i++ {
		s.AddGroupRule("eng", store.Rule{RuleType: store.RuleTypeBinary, Policy: store.PolicyBlocklist, Identifier: fmt.Sprintf("%064d", i), State: store.RuleStateInForce})
	}
	a := newApp(t, s, 10)
	s.ResetCalls()
	code, body := a.viewerGet(t, "/machines/"+gruleMac)
	if code != http.StatusOK {
		t.Fatalf("status %d", code)
	}
	section := groupRulesSection(t, body)
	eng := groupRulesBlock(t, section, "eng")
	shown := 0
	for i := 0; i < 60; i++ {
		if strings.Contains(eng, fmt.Sprintf("%064d", i)) {
			shown++
		}
	}
	if shown == 0 || shown > 50 {
		t.Errorf("eng shows %d of the 60 added rules, want at most 50 (and some)", shown)
	}
	text := gruleTagRe.ReplaceAllString(eng, " ")
	if !regexp.MustCompile(`(?i)\bmore\b|\bfirst \d+|\bonly \d+|\bof (its|the) rules\b`).MatchString(text) {
		t.Errorf("eng does not say it has more rules than shown:\n%s", text)
	}
	if strings.Count(eng, `href="/groups/eng"`) < 2 {
		t.Errorf("eng has no link to its group page for the rest besides its heading:\n%s", eng)
	}
	// admins has one rule, so it says nothing about more.
	if regexp.MustCompile(`(?i)\bmore\b`).MatchString(gruleTagRe.ReplaceAllString(groupRulesBlock(t, section, "admins"), " ")) {
		t.Errorf("admins, with one rule, says there are more")
	}

	reads := map[string]int{}
	for _, c := range s.Calls() {
		if c.Method != "ListGroupRules" {
			continue
		}
		g, _ := c.Filter.(string)
		reads[g]++
		if c.Page.Limit < 1 || c.Page.Limit > 50 {
			t.Errorf("ListGroupRules(%q) limit %d, want 1 to 50", g, c.Page.Limit)
		}
		if c.Page.Cursor != "" {
			t.Errorf("ListGroupRules(%q) read a later page; one bounded read a group", g)
		}
	}
	for _, g := range []string{"eng", "admins"} {
		if reads[g] != 1 {
			t.Errorf("%d ListGroupRules reads of %s, want 1", reads[g], g)
		}
	}
	for _, g := range []string{"quiet", "ghost", store.UngroupedGroup} {
		if reads[g] != 0 {
			t.Errorf("%d ListGroupRules reads of %s, which is not one of the Mac's effective groups", reads[g], g)
		}
	}
}

func TestMachineGroupRules_MachineRuleOverridesGroupRule(t *testing.T) {
	s := groupRulesStore()
	s.AddMachineRule(gruleMac, store.Rule{RuleType: store.RuleTypeSigningID, Policy: store.PolicyAllowlist, Identifier: gruleEngSigned, State: store.RuleStateInForce})
	// Same identifier, different type: this Mac's certificate rule does not beat eng's TEAMID rule.
	s.AddMachineRule(gruleMac, store.Rule{RuleType: store.RuleTypeCertificate, Policy: store.PolicyBlocklist, Identifier: gruleEngTeam, State: store.RuleStateInForce})
	a := newApp(t, s, 10)
	code, body := a.viewerGet(t, "/machines/"+gruleMac)
	if code != http.StatusOK {
		t.Fatalf("status %d", code)
	}
	eng := groupRulesBlock(t, groupRulesSection(t, body), "eng")
	overridden := regexp.MustCompile(`(?i)overrid`)
	if row := groupRuleRow(eng, gruleEngSigned); row == "" {
		t.Fatalf("no row for %s in eng's rules:\n%s", gruleEngSigned, eng)
	} else if !overridden.MatchString(row) {
		t.Errorf("eng's %s rule is not marked as overridden by this Mac's rule:\n%s", gruleEngSigned, row)
	}
	// Followed by "<" so the TEAMID row is not confused with the SIGNINGID one, whose identifier starts the same.
	if row := groupRuleRow(eng, gruleEngTeam+"<"); row == "" {
		t.Fatalf("no row for TEAMID %s in eng's rules:\n%s", gruleEngTeam, eng)
	} else if overridden.MatchString(row) {
		t.Errorf("eng's TEAMID rule is marked overridden, but no machine rule has its type and identifier:\n%s", row)
	}
	if row := groupRuleRow(groupRulesBlock(t, groupRulesSection(t, body), "admins"), gruleAdminSHA); overridden.MatchString(row) {
		t.Errorf("admins' rule is marked overridden:\n%s", row)
	}
}

// groupRulesFailing is the in-memory store whose read of one group's rules fails.
type groupRulesFailing struct {
	*fake.Store
	group string
}

func (f groupRulesFailing) ListGroupRules(ctx context.Context, group string, p store.PageRequest) (store.Page[store.Rule], error) {
	if group == f.group {
		return store.Page[store.Rule]{}, errors.New("operation error DynamoDB: Query, AccessDeniedException")
	}
	return f.Store.ListGroupRules(ctx, group, p)
}

func TestMachineGroupRules_OneGroupUnreadStillRenders(t *testing.T) {
	a := newFleetApp(t, groupRulesFailing{Store: groupRulesStore(), group: "admins"}, nil, nil)
	code, body := a.viewerGet(t, "/machines/"+gruleMac)
	if code != http.StatusOK {
		t.Fatalf("status %d; the machine page renders without one group's rules", code)
	}
	mustContain(t, body, "grouped-mac", "Machine-specific rules")
	mustNotContain(t, body, "AccessDenied", "DynamoDB")
	section := groupRulesSection(t, body)
	mustContain(t, groupRulesBlock(t, section, "eng"), gruleEngSigned)
	admins := groupRulesBlock(t, section, "admins")
	mustNotContain(t, admins, gruleAdminSHA)
	if !regexp.MustCompile(`(?i)could not be read|couldn't be read|could not read|cannot be read|unavailable|failed`).MatchString(gruleTagRe.ReplaceAllString(admins, " ")) {
		t.Errorf("admins, whose rules could not be read, has no note saying so:\n%s", admins)
	}
}

func TestMachineGroupRules_ReadOnlyForViewersAndAdmins(t *testing.T) {
	a := newEditApp(t, groupRulesStore(), true)
	for _, role := range []string{auth.RoleViewer, auth.RoleAdmin} {
		rec := a.get(t, "/machines/"+gruleMac, a.cookie(t, role))
		if rec.Code != http.StatusOK {
			t.Fatalf("%s: status %d", role, rec.Code)
		}
		section := groupRulesSection(t, rec.Body.String())
		mustContain(t, section, gruleEngSigned, gruleAdminSHA)
		for _, change := range []string{"<form", `method="post"`, "/admin/rules/remove"} {
			if strings.Contains(section, change) {
				t.Errorf("%s: the group rules section has %q; it is read-only", role, change)
			}
		}
	}
}

// A group rule that is being removed, or has expired, is still listed until Rudolph drops it, so its state shows;
// without it the rule would read as if it still applied to the Mac.
func TestMachineGroupRules_ShowsRuleState(t *testing.T) {
	s := groupRulesStore()
	const removing = "9999999999999999999999999999999999999999999999999999999999999999"
	s.AddGroupRule("admins", store.Rule{RuleType: store.RuleTypeBinary, Policy: store.PolicyBlocklist, Identifier: removing, State: store.RuleStateRemoving})
	a := newApp(t, s, 10)
	code, body := a.viewerGet(t, "/machines/"+gruleMac)
	if code != http.StatusOK {
		t.Fatalf("status %d", code)
	}
	section := groupRulesSection(t, body)
	if !regexp.MustCompile(`(?i)<th[^>]*>\s*State\b`).MatchString(section) {
		t.Errorf("group rules section has no State column")
	}
	admins := groupRulesBlock(t, section, "admins")
	if row := groupRuleRow(admins, removing); !strings.Contains(row, string(store.RuleStateRemoving)) {
		t.Errorf("a removing group rule does not show its state:\n%s", row)
	}
	if row := groupRuleRow(admins, gruleAdminSHA); !strings.Contains(row, string(store.RuleStateInForce)) {
		t.Errorf("an in-force group rule does not show its state:\n%s", row)
	}
}
