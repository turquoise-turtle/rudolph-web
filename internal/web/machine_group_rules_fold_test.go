package web_test

// Each group's part of the machine page's group rules is folded (owner approved), so a Mac in several groups with
// many rules does not bury its machine-specific rules:
//   - each group's part is a <details> whose <summary> names the group and counts the rules shown ("12 rules",
//     "1 rule"; a group with more than the 50 shown says so with 50) and breaks them down by On this Mac, listing only
//     the outcomes that occur, as "9 apply, 2 beaten, 1 overridden, 1 not sent";
//   - a group showing more than 5 rules starts closed; one showing 5 or fewer, none, or whose rules could not be read
//     starts open;
//   - the section stays read-only.
// A beaten rule names its winner without a possessive (owner approved), as "Beaten by group admins (BLOCKLIST)".

import (
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"testing"

	"github.com/turquoise-turtle/rudolph-web/internal/auth"
	"github.com/turquoise-turtle/rudolph-web/internal/store"
	"github.com/turquoise-turtle/rudolph-web/internal/store/fake"
)

var (
	foldSummaryRe = regexp.MustCompile(`(?is)<summary[^>]*>(.*?)</summary>`)
	foldOpenTagRe = regexp.MustCompile(`(?is)^<details[^>]*>`)
	foldOpenAttr  = regexp.MustCompile(`(?i)\sopen(\s|=|/|>)`)
)

// groupDetails returns the <details> element holding a group's part of the section: the one around the group's first
// link to its page. It fails the test when that link is not inside a <details>.
func groupDetails(t *testing.T, section, group string) string {
	t.Helper()
	own := `href="/groups/` + group + `"`
	at := strings.Index(section, own)
	if at < 0 {
		t.Fatalf("group rules section has no link to group %q", group)
	}
	start := strings.LastIndex(section[:at], "<details")
	if start < 0 || strings.Contains(section[start:at], "</details>") {
		t.Fatalf("%s's part of the group rules is not folded in a <details>:\n%s", group, section)
	}
	end := strings.Index(section[start:], "</details>")
	if end < 0 {
		t.Fatalf("%s's <details> is not closed:\n%s", group, section[start:])
	}
	return section[start : start+end+len("</details>")]
}

// foldIsOpen reports whether a group's <details> starts open.
func foldIsOpen(details string) bool {
	return foldOpenAttr.MatchString(foldOpenTagRe.FindString(details))
}

// foldSummary returns the text of a group's <summary>, or fails the test when it has none.
func foldSummary(t *testing.T, group, details string) string {
	t.Helper()
	m := foldSummaryRe.FindStringSubmatch(details)
	if m == nil {
		t.Fatalf("%s's <details> has no <summary>:\n%s", group, details)
	}
	return onMacText(m[1])
}

// wantCount checks that a summary gives n for an outcome, written as any of forms (e.g. "apply" or "applies").
func wantCount(t *testing.T, group, summary string, n int, forms string) {
	t.Helper()
	re := regexp.MustCompile(fmt.Sprintf(`(?i)\b%d\s+(%s)\b`, n, forms))
	if !re.MatchString(summary) {
		t.Errorf("%s's summary %q does not give %d %s", group, summary, n, forms)
	}
}

// wantNoCount checks that a summary does not list an outcome that does not occur.
func wantNoCount(t *testing.T, group, summary, forms string) {
	t.Helper()
	if regexp.MustCompile(`(?i)\b\d+\s+(` + forms + `)\b`).MatchString(summary) {
		t.Errorf("%s's summary %q lists %s, but none of its rules is", group, summary, forms)
	}
}

// foldExtraRules adds n more in-force BINARY allow rules to group, none sharing a key with another group's rule, so
// each of them applies.
func foldExtraRules(s *fake.Store, group string, n int) {
	for i := 0; i < n; i++ {
		s.AddGroupRule(group, store.Rule{RuleType: store.RuleTypeBinary, Policy: store.PolicyAllowlist, Identifier: fmt.Sprintf("%s%060d", "fade", i), State: store.RuleStateInForce})
	}
}

func foldSection(t *testing.T, s *fake.Store) string {
	t.Helper()
	a := newApp(t, s, 10)
	code, body := a.viewerGet(t, "/machines/"+gruleMac)
	if code != http.StatusOK {
		t.Fatalf("status %d", code)
	}
	return groupRulesSection(t, body)
}

func TestMachineGroupRules_Fold_MoreThanFiveRulesStartsClosedWithCounts(t *testing.T) {
	s := groupRulesStore()
	foldExtraRules(s, "admins", 5) // with its own rule, 6
	section := foldSection(t, s)
	admins := groupDetails(t, section, "admins")
	if foldIsOpen(admins) {
		t.Errorf("admins shows 6 rules, so its <details> starts closed:\n%s", foldOpenTagRe.FindString(admins))
	}
	summary := foldSummary(t, "admins", admins)
	if !strings.Contains(summary, "admins") {
		t.Errorf("admins' summary %q does not name the group", summary)
	}
	wantCount(t, "admins", summary, 6, "rules")
	wantCount(t, "admins", summary, 6, "apply|applies")
	// The rules are still on the page, only folded.
	mustContain(t, admins, gruleAdminSHA, "fade"+fmt.Sprintf("%060d", 4))
}

func TestMachineGroupRules_Fold_FiveOrFewerStartOpen(t *testing.T) {
	t.Run("five rules", func(t *testing.T) {
		s := groupRulesStore()
		foldExtraRules(s, "admins", 4) // with its own rule, 5
		section := foldSection(t, s)
		admins := groupDetails(t, section, "admins")
		if !foldIsOpen(admins) {
			t.Errorf("admins shows 5 rules, so its <details> starts open:\n%s", foldOpenTagRe.FindString(admins))
		}
		wantCount(t, "admins", foldSummary(t, "admins", admins), 5, "rules")
		eng := groupDetails(t, section, "eng")
		if !foldIsOpen(eng) {
			t.Errorf("eng shows 2 rules, so its <details> starts open:\n%s", foldOpenTagRe.FindString(eng))
		}
	})
	t.Run("no rules", func(t *testing.T) {
		s := groupRulesStore()
		s.AddGroup(store.Group{Name: "empty", Description: "No rules yet"})
		s.SetMachineGroups(gruleMac, []string{"admins", "empty"}, []string{"eng"}, []string{"Eng"})
		empty := groupDetails(t, foldSection(t, s), "empty")
		if !foldIsOpen(empty) {
			t.Errorf("empty has no rules, so its <details> starts open and its note shows:\n%s", empty)
		}
	})
	t.Run("rules unread", func(t *testing.T) {
		s := groupRulesStore()
		foldExtraRules(s, "admins", 10)
		a := newFleetApp(t, groupRulesFailing{Store: s, group: "admins"}, nil, nil)
		code, body := a.viewerGet(t, "/machines/"+gruleMac)
		if code != http.StatusOK {
			t.Fatalf("status %d", code)
		}
		admins := groupDetails(t, groupRulesSection(t, body), "admins")
		if !foldIsOpen(admins) {
			t.Errorf("admins' rules could not be read, so its <details> starts open and its note shows:\n%s", admins)
		}
	})
}

func TestMachineGroupRules_Fold_SingularRule(t *testing.T) {
	admins := groupDetails(t, foldSection(t, groupRulesStore()), "admins")
	summary := foldSummary(t, "admins", admins)
	if !regexp.MustCompile(`(?i)\b1\s+rule\b`).MatchString(summary) {
		t.Errorf("admins' summary %q does not say \"1 rule\"", summary)
	}
	if regexp.MustCompile(`(?i)\b1\s+rules\b`).MatchString(summary) {
		t.Errorf("admins' summary %q says \"1 rules\"", summary)
	}
}

// admins shows 7 rules, one of each outcome and more than one of some; eng's 4 all apply, so its summary lists only
// that outcome.
func TestMachineGroupRules_Fold_SummaryCountsEachOutcome(t *testing.T) {
	s := onMacStore()
	foldExtraRules(s, "admins", 2)
	const beatenA = "beef000000000000000000000000000000000000000000000000000000000001"
	const beatenB = "beef000000000000000000000000000000000000000000000000000000000002"
	const overridden = "beef000000000000000000000000000000000000000000000000000000000003"
	const removing = "beef000000000000000000000000000000000000000000000000000000000004"
	for _, k := range []string{beatenA, beatenB} {
		s.AddGroupRule("admins", onMacRule(store.PolicyAllowlist, k, store.RuleStateInForce))
		s.AddGroupRule("eng", onMacRule(store.PolicyBlocklist, k, store.RuleStateInForce))
	}
	s.AddGroupRule("admins", onMacRule(store.PolicyBlocklist, overridden, store.RuleStateInForce))
	s.AddMachineRule(gruleMac, onMacRule(store.PolicyAllowlist, overridden, store.RuleStateInForce))
	s.AddGroupRule("admins", onMacRule(store.PolicyBlocklist, removing, store.RuleStateRemoving))
	section := foldSection(t, s)

	admins := groupDetails(t, section, "admins")
	if foldIsOpen(admins) {
		t.Errorf("admins shows 7 rules, so its <details> starts closed")
	}
	summary := foldSummary(t, "admins", admins)
	wantCount(t, "admins", summary, 7, "rules")
	wantCount(t, "admins", summary, 3, "apply|applies")
	wantCount(t, "admins", summary, 2, "beaten")
	wantCount(t, "admins", summary, 1, "overridden")
	wantCount(t, "admins", summary, 1, "not sent")

	eng := groupDetails(t, section, "eng")
	if !foldIsOpen(eng) {
		t.Errorf("eng shows 4 rules, so its <details> starts open")
	}
	summary = foldSummary(t, "eng", eng)
	wantCount(t, "eng", summary, 4, "rules")
	wantCount(t, "eng", summary, 4, "apply|applies")
	wantNoCount(t, "eng", summary, "beaten")
	wantNoCount(t, "eng", summary, "overridden")
	wantNoCount(t, "eng", summary, "not sent")
}

func TestMachineGroupRules_Fold_MoreThanShownSaysFiftyAndLinks(t *testing.T) {
	s := groupRulesStore()
	for i := 0; i < 60; i++ {
		s.AddGroupRule("eng", store.Rule{RuleType: store.RuleTypeBinary, Policy: store.PolicyBlocklist, Identifier: fmt.Sprintf("%064d", i), State: store.RuleStateInForce})
	}
	eng := groupDetails(t, foldSection(t, s), "eng")
	if foldIsOpen(eng) {
		t.Errorf("eng shows 50 rules, so its <details> starts closed")
	}
	summary := foldSummary(t, "eng", eng)
	if !strings.Contains(summary, "50") {
		t.Errorf("eng's summary %q does not say it shows 50 of more rules", summary)
	}
	if strings.Contains(summary, "62") {
		t.Errorf("eng's summary %q counts rules the page did not read", summary)
	}
	if strings.Count(eng, `href="/groups/eng"`) < 2 {
		t.Errorf("eng's <details> has no link to its group page for the rest besides its name:\n%s", eng)
	}
}

func TestMachineGroupRules_Fold_StillReadOnly(t *testing.T) {
	s := groupRulesStore()
	foldExtraRules(s, "admins", 6)
	a := newEditApp(t, s, true)
	for _, role := range []string{auth.RoleViewer, auth.RoleAdmin} {
		rec := a.get(t, "/machines/"+gruleMac, a.cookie(t, role))
		if rec.Code != http.StatusOK {
			t.Fatalf("%s: status %d", role, rec.Code)
		}
		section := groupRulesSection(t, rec.Body.String())
		for _, g := range []string{"admins", "eng"} {
			details := groupDetails(t, section, g)
			for _, change := range []string{"<form", `method="post"`, "<button", "<input"} {
				if strings.Contains(details, change) {
					t.Errorf("%s: %s's folded rules have %q; they are read-only", role, g, change)
				}
			}
		}
	}
}

func TestMachineGroupRules_OnThisMac_NoPossessive(t *testing.T) {
	cases := []struct {
		name          string
		winner, loser string
		winPolicy     store.Policy
	}{
		{"winner ending in s", "admins", "eng", store.PolicyBlocklist},
		{"winner not ending in s", "eng", "admins", store.PolicyCEL},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			s := onMacStore()
			s.AddGroupRule(c.winner, onMacRule(c.winPolicy, onMacKey, store.RuleStateInForce))
			s.AddGroupRule(c.loser, onMacRule(store.PolicyAllowlist, onMacKey, store.RuleStateInForce))
			section := foldSection(t, s)
			cell := onMacCell(t, section, c.loser, onMacKey)
			want := fmt.Sprintf("Beaten by group %s (%s)", c.winner, c.winPolicy)
			if cell != want {
				t.Errorf("%s's rule for %s: On this Mac %q, want %q", c.loser, onMacKey, cell, want)
			}
			for _, possessive := range []string{"'s ", "’s ", c.winner + "'", c.winner + "’"} {
				if strings.Contains(cell, possessive) {
					t.Errorf("%s's rule for %s: On this Mac %q has the possessive %q", c.loser, onMacKey, cell, possessive)
				}
			}
		})
	}
}
