package web_test

// "Useful CLI commands", /admin/cli (owner approved): a reference page of the Rudolph CLI commands an admin needs that
// the web view does not offer. Admins only (viewers get the 403 of the rest of /admin), with editing on or off, linked
// from /admin and the admin navigation. Sections, in order: Set up the CLI, Before you run anything, Commands that need
// your Mac, Bulk rules, Retiring a Mac, After upgrading Rudolph, Maintenance, Not on this page. Every command is built
// by internal/clicmd with the deployment's cli_env prefix, in a <code> element, and is a line of the contract
// (testdata/webcontract/cli-examples.txt, the block after "# The /admin/cli page"), which Rudolph runs against its real
// CLI. A Mac's page links admins to /admin/cli?machine=<id>#retire, whose retire section then names that Mac; a machine
// parameter that is not a machine UUID is answered 400. The page is static: it reads nothing from the store.

import (
	"bufio"
	"html"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/turquoise-turtle/rudolph-web/internal/auth"
	"github.com/turquoise-turtle/rudolph-web/internal/store"
	"github.com/turquoise-turtle/rudolph-web/internal/store/fake"
	"github.com/turquoise-turtle/rudolph-web/internal/web"
)

// cliPageSections are the page's section headings, in order, with the id the page gives the ones other pages link to.
var cliPageSections = []struct{ heading, id string }{
	{"Set up the CLI", ""},
	{"Before you run anything", ""},
	{"Commands that need your Mac", ""},
	{"Bulk rules", "bulk-rules"},
	{"Retiring a Mac", "retire"},
	{"After upgrading Rudolph", ""},
	{"Maintenance", "maintenance"},
	{"Not on this page", ""},
}

// cliPageApp is the app with the CLI environment env, editing on or off.
func cliPageApp(t *testing.T, s *fake.Store, env string, editing bool) *app {
	t.Helper()
	var w store.Writer
	if editing {
		w = s
	}
	return newFleetApp(t, s, w, func(o *web.Options) { o.CLIEnv = env })
}

// cliPageExamples returns the contract's lines for /admin/cli: those after the comment that starts its block.
func cliPageExamples(t *testing.T) []string {
	t.Helper()
	f, err := os.Open(filepath.Join("..", "..", "testdata", "webcontract", "cli-examples.txt"))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	var lines []string
	in := false
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		l := strings.TrimSpace(sc.Text())
		if strings.HasPrefix(l, "# The /admin/cli page") {
			in = true
			continue
		}
		if in && l != "" && !strings.HasPrefix(l, "#") {
			lines = append(lines, l)
		}
	}
	if len(lines) == 0 {
		t.Fatal("cli-examples.txt has no block for the /admin/cli page")
	}
	return lines
}

var headingRe = regexp.MustCompile(`<h([23])([^>]*)>(.*?)</h[23]>`)

// cliSections splits the page body by its section headings, in the order of cliPageSections.
func cliSections(t *testing.T, body string) map[string]string {
	t.Helper()
	type found struct {
		heading string
		start   int
	}
	var hs []found
	for _, m := range headingRe.FindAllStringSubmatchIndex(body, -1) {
		text := html.UnescapeString(regexp.MustCompile(`<[^>]+>`).ReplaceAllString(body[m[6]:m[7]], ""))
		for _, s := range cliPageSections {
			if strings.TrimSpace(text) == s.heading {
				hs = append(hs, found{s.heading, m[0]})
				if s.id != "" && !strings.Contains(body[m[4]:m[5]], `id="`+s.id+`"`) {
					t.Errorf("the %q heading has no id=%q", s.heading, s.id)
				}
			}
		}
	}
	if len(hs) != len(cliPageSections) {
		t.Fatalf("found the headings %v, want each of %v once", hs, cliPageSections)
	}
	out := map[string]string{}
	for i, h := range hs {
		if h.heading != cliPageSections[i].heading {
			t.Errorf("section %d is %q, want %q", i+1, h.heading, cliPageSections[i].heading)
		}
		end := len(body)
		if i+1 < len(hs) {
			end = hs[i+1].start
		}
		out[h.heading] = body[h.start:end]
	}
	return out
}

func codeBlockWith(cmd string) *regexp.Regexp {
	return regexp.MustCompile(`<(code|pre)[^>]*>` + regexp.QuoteMeta(html.EscapeString(cmd)) + `</(code|pre)>`)
}

func mustHaveCommand(t *testing.T, where, body, cmd string) {
	t.Helper()
	if !codeBlockWith(cmd).MatchString(body) {
		t.Errorf("%s lacks the command, alone in a <code> or <pre> element: %s", where, cmd)
	}
}

func cliPage(t *testing.T, a *app, target string) string {
	t.Helper()
	code, body := adminGet(t, a, target)
	if code != http.StatusOK {
		t.Fatalf("%s: status %d", target, code)
	}
	return body
}

func TestCLIPage_AdminsOnlyWithEditingOnOrOff(t *testing.T) {
	for _, editing := range []bool{false, true} {
		s := fake.New()
		a := cliPageApp(t, s, "prod", editing)
		for _, target := range []string{"/admin/cli", "/admin/cli?machine=" + cliMachine} {
			s.ResetCalls()
			if code, _ := adminGet(t, a, target); code != http.StatusOK {
				t.Errorf("editing %v: admin on %s: status %d, want 200", editing, target, code)
			}
			if calls := s.Calls(); len(calls) != 0 {
				t.Errorf("editing %v: %s read the store: %+v", editing, target, calls)
			}
			rec := a.get(t, target, a.cookie(t, auth.RoleViewer))
			if rec.Code != http.StatusForbidden {
				t.Errorf("editing %v: viewer on %s: status %d, want 403", editing, target, rec.Code)
			}
			mustNotContain(t, rec.Body.String(), "machine forget")
			if rec := a.get(t, target, nil); rec.Code != http.StatusFound {
				t.Errorf("editing %v: signed out on %s: status %d, want 302 to the login", editing, target, rec.Code)
			}
		}
	}
}

func TestCLIPage_SectionsInOrder(t *testing.T) {
	a := cliPageApp(t, fake.New(), "prod", false)
	cliSections(t, cliPage(t, a, "/admin/cli?machine="+cliMachine))
}

// Every command of the contract's block is on the page, built with the deployment's prefix.
func TestCLIPage_EveryContractCommand(t *testing.T) {
	for _, editing := range []bool{false, true} {
		a := cliPageApp(t, fake.New(), "prod", editing)
		body := cliPage(t, a, "/admin/cli?machine="+cliMachine)
		for _, cmd := range cliPageExamples(t) {
			mustHaveCommand(t, "/admin/cli", body, cmd)
		}
	}
	// With no cli_env, the commands start with `rudolph`, for an operator who sets ENV themselves.
	a := cliPageApp(t, fake.New(), "", false)
	body := cliPage(t, a, "/admin/cli?machine="+cliMachine)
	for _, cmd := range cliPageExamples(t) {
		mustHaveCommand(t, "/admin/cli without cli_env", body, strings.TrimPrefix(cmd, "ENV=prod "))
	}
	mustNotContain(t, body, "ENV=prod")
}

func TestCLIPage_SetUpTheCLI(t *testing.T) {
	a := cliPageApp(t, fake.New(), "prod", false)
	sec := cliSections(t, cliPage(t, a, "/admin/cli"))["Set up the CLI"]
	mustContain(t, sec, "make build", "ENV", "config.auto.tfvars.json")
	mustHaveCommand(t, "Set up the CLI", sec, "ENV=prod rudolph info")
	l := strings.ToLower(sec)
	for _, want := range []string{"aws credentials", "read-only operator", "rule administrator", "deployer", "cli-iam.md"} {
		if !strings.Contains(l, want) {
			t.Errorf("Set up the CLI does not mention %q", want)
		}
	}
}

// The page says which of the three roles each command needs: the read-only operator for the reads, the rule
// administrator for the writes.
func TestCLIPage_RoleOfEachCommand(t *testing.T) {
	a := cliPageApp(t, fake.New(), "prod", false)
	sections := cliSections(t, cliPage(t, a, "/admin/cli?machine="+cliMachine))
	for heading, role := range map[string]string{
		"Commands that need your Mac": "rule administrator",
		"Bulk rules":                  "rule administrator",
		"Retiring a Mac":              "rule administrator",
		"After upgrading Rudolph":     "rule administrator",
		"Maintenance":                 "read-only operator",
	} {
		if !strings.Contains(strings.ToLower(sections[heading]), role) {
			t.Errorf("%s does not say its commands need the %s role", heading, role)
		}
	}
}

func TestCLIPage_BeforeYouRunAnything(t *testing.T) {
	a := cliPageApp(t, fake.New(), "prod", false)
	sec := cliSections(t, cliPage(t, a, "/admin/cli"))["Before you run anything"]
	mustContain(t, sec, "--dry-run", "--yes", "Apply changes?", `href="/admin/audit"`)
	if !regexp.MustCompile(`(?i)every change[^.]*(audit|recorded)`).MatchString(sec) {
		t.Error("Before you run anything does not say that every change is recorded in the audit trail")
	}
}

func TestCLIPage_CommandsThatNeedYourMac(t *testing.T) {
	a := cliPageApp(t, fake.New(), "prod", false)
	sec := cliSections(t, cliPage(t, a, "/admin/cli"))["Commands that need your Mac"]
	mustHaveCommand(t, "Commands that need your Mac", sec, "ENV=prod rudolph rule allow -t signingid -f '/Applications/Example.app' --global --yes")
	mustHaveCommand(t, "Commands that need your Mac", sec, "ENV=prod rudolph info")
	mustContain(t, sec, "santactl")
}

func TestCLIPage_BulkRules(t *testing.T) {
	a := cliPageApp(t, fake.New(), "prod", false)
	sec := cliSections(t, cliPage(t, a, "/admin/cli"))["Bulk rules"]
	for _, cmd := range []string{
		"ENV=prod rudolph rules export -f global-rules.csv",
		"ENV=prod rudolph rules import -f global-rules.csv --dry-run",
		"ENV=prod rudolph rules import -f global-rules.csv --yes",
	} {
		mustHaveCommand(t, "Bulk rules", sec, cmd)
	}
	if strings.Index(sec, "--dry-run") > strings.Index(sec, "rules import -f global-rules.csv --yes") {
		t.Error("Bulk rules shows the import before its dry run")
	}
	// The web view's download is the same file.
	mustContain(t, sec, `href="/rules"`)
	if !regexp.MustCompile(`(?i)same (format|file)`).MatchString(sec) {
		t.Error("Bulk rules does not say that the download on /rules is in the same format")
	}
}

func TestCLIPage_RetiringAMac(t *testing.T) {
	a := cliPageApp(t, fake.New(), "prod", false)
	sec := cliSections(t, cliPage(t, a, "/admin/cli?machine="+cliMachine))["Retiring a Mac"]
	dry := "ENV=prod rudolph machine forget --machine '" + cliMachine + "' --dry-run"
	forReal := "ENV=prod rudolph machine forget --machine '" + cliMachine + "' --yes"
	mustHaveCommand(t, "Retiring a Mac", sec, dry)
	mustHaveCommand(t, "Retiring a Mac", sec, forReal)
	if strings.Index(sec, html.EscapeString(dry)) > strings.Index(sec, html.EscapeString(forReal)) {
		t.Error("Retiring a Mac shows forget before its dry run")
	}
	if !regexp.MustCompile(`(?i)santa profile`).MatchString(sec) {
		t.Error("Retiring a Mac does not advise removing the Santa profile first")
	}
	// Machine IDs are typed in any case; the CLI finds the stored spelling.
	lower := strings.ToLower(cliMachine)
	sec = cliSections(t, cliPage(t, a, "/admin/cli?machine="+lower))["Retiring a Mac"]
	mustHaveCommand(t, "Retiring a Mac", sec, "ENV=prod rudolph machine forget --machine '"+lower+"' --yes")
}

// Without a machine, the retire section names no Mac and sends the admin to a Mac's page.
func TestCLIPage_RetiringWithoutAMachine(t *testing.T) {
	a := cliPageApp(t, fake.New(), "prod", false)
	for _, target := range []string{"/admin/cli", "/admin/cli?machine="} {
		sec := cliSections(t, cliPage(t, a, target))["Retiring a Mac"]
		mustNotContain(t, sec, "machine forget --machine &#39;")
		mustContain(t, sec, `href="/machines"`, "Retire this Mac")
	}
}

// A machine parameter that is not a machine UUID is refused, whatever it holds: it would be pasted into a shell.
func TestCLIPage_InvalidMachineIs400(t *testing.T) {
	a := cliPageApp(t, fake.New(), "prod", false)
	for _, m := range []string{"not-a-uuid", "AAAA%27%3B%20rm%20-rf%20~", cliMachine + "%20", cliMachine + "x", "%E2%80%AE" + cliMachine} {
		code, body := adminGet(t, a, "/admin/cli?machine="+m)
		if code != http.StatusBadRequest {
			t.Errorf("machine=%s: status %d, want 400", m, code)
		}
		mustNotContain(t, body, "machine forget --machine")
	}
	if code, _ := adminGet(t, a, "/admin/cli?machine="+cliMachine+"&machine="+cliMachine); code != http.StatusBadRequest {
		t.Errorf("two machine parameters: status %d, want 400", code)
	}
}

func TestCLIPage_AfterUpgrading(t *testing.T) {
	a := cliPageApp(t, fake.New(), "prod", false)
	sec := cliSections(t, cliPage(t, a, "/admin/cli"))["After upgrading Rudolph"]
	mustHaveCommand(t, "After upgrading Rudolph", sec, "ENV=prod rudolph rules backfill-policy-index")
	mustHaveCommand(t, "After upgrading Rudolph", sec, "ENV=prod rudolph group members --rebuild --yes")
}

// Maintenance: repair folded away as rarely needed, and the audit trail beyond the web view's 90 days.
func TestCLIPage_Maintenance(t *testing.T) {
	a := cliPageApp(t, fake.New(), "prod", false)
	sec := cliSections(t, cliPage(t, a, "/admin/cli"))["Maintenance"]
	details := regexp.MustCompile(`(?s)<details[^>]*>.*?</details>`).FindAllString(sec, -1)
	folded := false
	for _, d := range details {
		if codeBlockWith("ENV=prod rudolph repair").MatchString(d) && strings.Contains(strings.ToLower(d), "rarely needed") {
			folded = true
		}
	}
	if !folded {
		t.Error("Maintenance does not fold `rudolph repair` into a <details> that says it is rarely needed")
	}
	mustHaveCommand(t, "Maintenance", sec, "ENV=prod rudolph audit --since 400d")
	mustContain(t, sec, "90 days", `href="/admin/audit"`)
}

// Each command says whether it scans the whole table: repair and the member index rebuild do.
func TestCLIPage_SaysWhichCommandsScanTheWholeTable(t *testing.T) {
	a := cliPageApp(t, fake.New(), "prod", false)
	sections := cliSections(t, cliPage(t, a, "/admin/cli"))
	scan := regexp.MustCompile(`(?i)scans? the whole table`)
	for _, heading := range []string{"After upgrading Rudolph", "Maintenance"} {
		if !scan.MatchString(sections[heading]) {
			t.Errorf("%s does not say which of its commands scan the whole table", heading)
		}
	}
}

// Not on this page: the USB settings (deprecated in Santa 2026.8) and `config set` (the configuration forms cover it),
// named with the reason, and offered as no command anywhere on the page.
func TestCLIPage_NotOnThisPage(t *testing.T) {
	a := cliPageApp(t, fake.New(), "prod", false)
	body := cliPage(t, a, "/admin/cli?machine="+cliMachine)
	sec := cliSections(t, body)["Not on this page"]
	mustContain(t, sec, "--block-usb-mount", "--remount-usb-mode", "2026.8", "config set", `href="/admin/config"`)
	if !strings.Contains(strings.ToLower(sec), "deprecated") {
		t.Error("Not on this page does not say why the USB settings are left out")
	}
	for _, m := range regexp.MustCompile(`(?s)<(?:code|pre)[^>]*>(.*?)</(?:code|pre)>`).FindAllStringSubmatch(body, -1) {
		c := html.UnescapeString(m[1])
		if strings.Contains(c, "rudolph ") && (strings.Contains(c, "usb") || strings.Contains(c, "config set")) {
			t.Errorf("the page offers a command it should leave out: %s", c)
		}
	}
}

var navCLI = regexp.MustCompile(`<nav>(?s:.*?)<a href="/admin/cli"[^>]*>CLI</a>(?s:.*?)</nav>`)

// Linked from /admin and the admin navigation, like Audit and Settings, for admins only.
func TestCLIPage_Links(t *testing.T) {
	for _, editing := range []bool{false, true} {
		a := cliPageApp(t, fake.New(), "prod", editing)
		body := cliPage(t, a, "/machines")
		if !navCLI.MatchString(body) {
			t.Errorf("editing %v: an admin has no CLI link in the navigation", editing)
		}
		mustContain(t, cliPage(t, a, "/admin"), `href="/admin/cli"`)
		mustContain(t, cliPage(t, a, "/admin/cli"), `<a href="/admin/cli" aria-current="page">CLI</a>`)

		_, body = a.viewerGet(t, "/machines")
		mustNotContain(t, body, `href="/admin/cli`)
	}
}

// A Mac's page offers admins "Retire this Mac", to the retire section for that Mac, with editing on or off.
func TestCLIPage_RetireLinkOnAMacsPage(t *testing.T) {
	for _, editing := range []bool{false, true} {
		s := fake.New()
		s.AddMachine(store.Machine{MachineID: cliMachine, Hostname: "mac", LastSeen: fixedNow})
		a := cliPageApp(t, s, "prod", editing)
		body := cliPage(t, a, "/machines/"+cliMachine)
		if !regexp.MustCompile(`<a href="/admin/cli\?machine=` + cliMachine + `#retire"[^>]*>Retire this Mac</a>`).MatchString(body) {
			t.Errorf("editing %v: the Mac's page offers an admin no Retire this Mac link to /admin/cli?machine=<id>#retire", editing)
		}
		_, body = a.viewerGet(t, "/machines/"+cliMachine)
		mustNotContain(t, body, "Retire this Mac", `href="/admin/cli`)
	}
}
