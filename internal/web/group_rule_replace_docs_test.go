package web_test

// A group rule edit is one conditional write (owner approved, 2026-12-09): Rudolph's groups.ReplaceRule replaces the
// rule, bumps the group's rules version and keeps or ends collection in one transaction that only succeeds while the
// rule exists. The docs must stop describing the gaps of the groups.PutRule edit it replaces: a second transaction
// (groups.SetCollectAllowedEvents) that could fail and leave collection off, the page that then said collection
// "could not be switched back on", and a group rule removed during the edit being written again.

import (
	"regexp"
	"strings"
	"testing"
)

// twoWritesRe matches the old description of a group rule edit.
var twoWritesRe = regexp.MustCompile(`(?i)no conditional replace for group rules|second transaction|switched back on|written again by the edit|` +
	"`groups\\.PutRule`" + `|PutRule` + "`?" + ` does not check that the rule still exists`)

func TestDocs_GroupRuleEditIsOneConditionalWrite(t *testing.T) {
	section := docSection(t, readDoc(t, "docs", "deploy.md"), "## Editing")
	for _, m := range twoWritesRe.FindAllString(section, -1) {
		t.Errorf("docs/deploy.md's Editing section still describes a group rule edit as two writes or one that can bring back a removed rule: %q", m)
	}
	if !sentenceWith(section, func(s string) bool {
		l := strings.ToLower(s)
		return strings.Contains(s, "groups.ReplaceRule") && (strings.Contains(l, "one transaction") || singleWriteRe.MatchString(l))
	}) {
		t.Error("docs/deploy.md's Editing section does not say that a group rule edit is one transaction with Rudolph's groups.ReplaceRule")
	}
	if !sentenceWith(section, func(s string) bool {
		l := strings.ToLower(s)
		return strings.Contains(l, "group rule") && regexp.MustCompile(`removed (meanwhile|since|during)|no longer exists|still exists`).MatchString(l) &&
			regexp.MustCompile(`not (brought|written) (back|again)|(never|not|neither) brings? back|refused|not found|nothing is written`).MatchString(l)
	}) {
		t.Error("docs/deploy.md's Editing section does not say that a group rule removed during an edit is not brought back")
	}
}

func TestDocs_ReadmeGroupRuleEditIsOneWrite(t *testing.T) {
	readme := readDoc(t, "README.md")
	for _, m := range twoWritesRe.FindAllString(readme, -1) {
		t.Errorf("README.md still describes a group rule edit as two writes or one that can bring back a removed rule: %q", m)
	}
}
