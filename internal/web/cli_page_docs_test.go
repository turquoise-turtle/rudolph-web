package web_test

// The README and docs/deploy.md describe the four owner-approved additions: the "Useful CLI commands" page
// (/admin/cli), finding a rule by its identifier, the audit trail's 90-day window, and the global rules download.

import (
	"regexp"
	"strings"
	"testing"
)

func TestDocs_CLIPageSearchAuditWindowAndExport(t *testing.T) {
	for _, doc := range []string{"README.md", "docs/deploy.md"} {
		text := readDoc(t, strings.Split(doc, "/")...)
		check := func(what string, match func(string) bool) {
			t.Helper()
			if !sentenceWith(text, match) {
				t.Errorf("%s does not describe %s", doc, what)
			}
		}
		check("the /admin/cli page for admins", func(s string) bool {
			l := strings.ToLower(s)
			return strings.Contains(s, "/admin/cli") && strings.Contains(l, "admin")
		})
		check("the Retire this Mac link to /admin/cli", func(s string) bool {
			return strings.Contains(s, "Retire this Mac") || (strings.Contains(s, "/admin/cli") && strings.Contains(s, "machine forget"))
		})
		check("the identifier search on /rules and a Mac's page, open to viewers", func(s string) bool {
			l := strings.ToLower(s)
			return strings.Contains(l, "identifier") && strings.Contains(l, "search") && strings.Contains(l, "viewer")
		})
		check("the audit trail's 30 or 90 days, and the CLI for older entries", func(s string) bool {
			l := strings.ToLower(s)
			return strings.Contains(l, "audit") && strings.Contains(l, "90 days") && (strings.Contains(l, "400 days") || strings.Contains(l, "rudolph audit"))
		})
		check("the CSV and JSON downloads of the global rules", func(s string) bool {
			return strings.Contains(s, "/admin/rules/export.csv") && strings.Contains(s, "export.json")
		})
		check("that a download is in the format of rudolph rules export and imports with rudolph rules import", func(s string) bool {
			return strings.Contains(s, "rules import") && regexp.MustCompile(`rules export|pkg/rulesfile`).MatchString(s)
		})
		check("the download's cap of 10,000 rules", func(s string) bool {
			return regexp.MustCompile(`10,000|10 000|10000`).MatchString(s) && strings.Contains(strings.ToLower(s), "rule")
		})
		check("that a download records no audit entry", func(s string) bool {
			l := strings.ToLower(s)
			return (strings.Contains(l, "download") || strings.Contains(l, "export")) && regexp.MustCompile(`no audit entry|not (recorded|audited)|records nothing`).MatchString(l)
		})
	}
}
