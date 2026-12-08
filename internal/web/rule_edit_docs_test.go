package web_test

// The documentation of rule editing and of the CLI commands shown only when editing is off (owner decision,
// 2026-12-08; rule_edit_test.go and cli_hidden_when_editing_test.go):
//   - docs/deploy.md's "## Editing" section lists editing a rule, as `rudolph rule update` does, and says that a
//     description, or any change to a group rule, is made by removing the rule and adding it again;
//   - README.md says the pages' copy-and-paste CLI commands appear only when editing is off;
//   - the admin page of a read-only deployment no longer says the commands stay "either way".

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/turquoise-turtle/rudolph-web/internal/auth"
	"github.com/turquoise-turtle/rudolph-web/internal/store/fake"
)

var docSentenceRe = regexp.MustCompile(`[^.]*(?:\.[^\s][^.]*)*\.`)

func readDoc(t *testing.T, parts ...string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(append([]string{"..", ".."}, parts...)...))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// docSection returns the section of doc from the heading line to the next heading of the same or a higher level.
func docSection(t *testing.T, doc, heading string) string {
	t.Helper()
	start := strings.Index(doc, "\n"+heading+"\n")
	if start < 0 {
		t.Fatalf("no %q section", heading)
	}
	level := strings.Count(strings.Fields(heading)[0], "#")
	section := doc[start+1:]
	if end := regexp.MustCompile(`\n#{1,` + string(rune('0'+level)) + `} `).FindStringIndex(section[1:]); end != nil {
		section = section[:end[0]+1]
	}
	return section
}

func sentenceWith(text string, match func(string) bool) bool {
	for _, line := range strings.Split(text, "\n") {
		for _, s := range docSentenceRe.FindAllString(line, -1) {
			if match(s) {
				return true
			}
		}
		if match(line) {
			return true
		}
	}
	return false
}

func TestDocs_EditingListsRuleEditing(t *testing.T) {
	section := docSection(t, readDoc(t, "docs", "deploy.md"), "## Editing")
	lineWith := func(subs ...string) bool {
		for _, line := range strings.Split(section, "\n") {
			l := strings.ToLower(line)
			all := true
			for _, sub := range subs {
				all = all && strings.Contains(l, sub)
			}
			if all {
				return true
			}
		}
		return false
	}
	if !lineWith("rudolph rule update", "policy", "message", "expir") {
		t.Error("docs/deploy.md's Editing section has no item on editing a rule's policy, messages and (machine rules) expiry as `rudolph rule update` does")
	}
	if !sentenceWith(section, func(s string) bool {
		l := strings.ToLower(s)
		return strings.Contains(l, "description") && strings.Contains(l, "group rule") && strings.Contains(l, "remov") && strings.Contains(l, "add")
	}) {
		t.Error("docs/deploy.md's Editing section does not say a description or a group rule is changed by removing the rule and adding it again")
	}
	if !lineWith("description", "group rule", "rule.remove", "rule.add") {
		t.Error("docs/deploy.md's Editing section does not say such a change is recorded as rule.remove then rule.add")
	}
}

func TestDocs_CommandsOnlyWithEditingOff(t *testing.T) {
	readme := readDoc(t, "README.md")
	if !sentenceWith(readme, func(s string) bool {
		l := strings.ToLower(s)
		return strings.Contains(l, "command") && regexp.MustCompile(`only (when|while) editing is off|only with editing off|only without editing`).MatchString(l)
	}) {
		t.Error("README.md does not say the CLI commands are shown only when editing is off")
	}
	deploy := docSection(t, readDoc(t, "docs", "deploy.md"), "## Editing")
	if !sentenceWith(deploy, func(s string) bool {
		l := strings.ToLower(s)
		return strings.Contains(l, "command") && regexp.MustCompile(`only (when|while) editing is off|only with editing off|only without editing`).MatchString(l)
	}) {
		t.Error("docs/deploy.md's Editing section does not say the pages' CLI commands are shown only when editing is off")
	}
}

func TestDocs_AdminPageNoLongerPromisesCommandsEitherWay(t *testing.T) {
	a := newEditApp(t, fake.New(), false)
	body := a.get(t, "/admin", a.cookie(t, auth.RoleAdmin)).Body.String()
	if strings.Contains(visibleText(body), "commands either way") {
		t.Error("the read-only admin page says the pages keep their CLI commands either way; they are shown only when editing is off")
	}
}
