package web_test

// CLI commands only when editing is off (owner decision, 2026-12-08). The pages' folded copy-and-paste Rudolph CLI
// commands (internal/clicmd: <details class="cmds">, each command in <code class="cmd">) are for deployments where the
// web view cannot change anything. When the deployment's editing is on (enable_editing, so Options.Writer is set), no
// page shows them to anyone, admin or viewer:
//   - no <details class="cmds"> and no <code class="cmd">;
//   - no "Rudolph CLI" column: the heading goes, and so does the cell in every row, so each data row has as many
//     cells as the table has headings, and a row spanning the table (the top unknown list's boundary note before row
//     101) spans the columns that are left.
//
// The pages: /events, the top lists (/events/top-blocked, /events/top-allowed, /events/top-unknown),
// /machines/{id}/unknown, /rules, a Mac's page (the rule table's column and the header's "Rudolph CLI commands for
// this Mac"), a group's page (the header's file access commands and the rule table's column) and /admin/config (the
// minimum Santa version's commands; admins only). With editing off every page keeps its commands, for admins and
// viewers alike, as before (clicommands_test.go and the other command tests run with editing off).

import (
	"html"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/turquoise-turtle/rudolph-web/internal/auth"
	"github.com/turquoise-turtle/rudolph-web/internal/store"
	"github.com/turquoise-turtle/rudolph-web/internal/store/fake"
	"github.com/turquoise-turtle/rudolph-web/internal/web"
)

const hiddenCLIMac = "AAAAAAAA-1111-4111-8111-AAAAAAAAAAAA"

var (
	hiddenCLISHA     = strings.Repeat("c7", 32)
	hiddenCLIRuleSHA = strings.Repeat("0", 63) + "b"

	cliTableRe = regexp.MustCompile(`(?s)<table[^>]*>(.*?)</table>`)
	cliTheadRe = regexp.MustCompile(`(?s)<thead>(.*?)</thead>`)
	cliThRe    = regexp.MustCompile(`(?s)<th[\s>]`)
	cliRowRe   = regexp.MustCompile(`(?s)<tr data-row[^>]*>(.*?)</tr>`)
	cliTdRe    = regexp.MustCompile(`(?s)<td[\s>]`)
	colspanRe  = regexp.MustCompile(`colspan="(\d+)"`)
)

// cliPagesStore has something for every page that offers commands.
func cliPagesStore() *fake.Store {
	s := fake.New()
	s.AddMachine(store.Machine{MachineID: hiddenCLIMac, SerialNum: "C02CLI", Hostname: "cli-mac", LastSeen: fixedNow})
	s.AddExecutionEvent(store.ExecutionEvent{MachineID: hiddenCLIMac, FileSHA256: hiddenCLISHA, FileName: "tool", TeamID: "EQHXZ8M8AV",
		SigningID: "EQHXZ8M8AV:com.example.tool", Decision: store.DecisionBlockUnknown, ExecutionTime: fixedNow})
	s.AddUnknownBinary(hiddenCLIMac, store.UnknownBinary{FileSHA256: hiddenCLISHA, FileName: "tool", TeamID: "EQHXZ8M8AV",
		SigningID: "EQHXZ8M8AV:com.example.tool", LastDay: fixedNow})
	s.AddGlobalRule(store.Rule{RuleType: store.RuleTypeBinary, Policy: store.PolicyAllowlist, Identifier: strings.Repeat("0", 63) + "1", State: store.RuleStateInForce})
	s.AddMachineRule(hiddenCLIMac, store.Rule{RuleType: store.RuleTypeBinary, Policy: store.PolicyAllowlist, Identifier: hiddenCLIRuleSHA, State: store.RuleStateInForce})
	s.AddGroup(store.Group{Name: "eng", AcceptReported: true})
	s.AddGroupRule("eng", store.Rule{RuleType: store.RuleTypeTeamID, Policy: store.PolicyAllowlist, Identifier: "ABCDE12345", State: store.RuleStateInForce})
	gen := fixedNow.Add(-30 * time.Minute)
	for _, kind := range []store.TopKind{store.TopKindBlocked, store.TopKindAllowed, store.TopKindUnknown} {
		s.SetTopList(kind, 7, gen, []store.TopBinary{{FileSHA256: hiddenCLISHA, FileName: "tool", TeamID: "EQHXZ8M8AV",
			SigningID: "EQHXZ8M8AV:com.example.tool", Count: 4, Machines: 2, MachinesKnown: true}})
	}
	return s
}

// newCLIApp is the app with the CLI environment "prod", editing on or off.
func newCLIApp(t *testing.T, s *fake.Store, editing bool, configure func(*web.Options)) *app {
	t.Helper()
	var w store.Writer
	if editing {
		w = s
	}
	return newFleetApp(t, s, w, func(o *web.Options) {
		o.CLIEnv = "prod"
		if configure != nil {
			configure(o)
		}
	})
}

// cliPages are the pages that offer commands with editing off; adminOnly pages are not open to viewers.
var cliPages = []struct {
	path      string
	adminOnly bool
}{
	{"/events", false},
	{"/events/top-blocked", false},
	{"/events/top-allowed", false},
	{"/events/top-unknown", false},
	{"/machines/" + hiddenCLIMac + "/unknown", false},
	{"/rules", false},
	{"/machines/" + hiddenCLIMac, false},
	{"/groups/eng", false},
	{"/admin/config", true},
}

// checkColumns checks that every table with a heading has as many cells in each data row as it has headings, and
// that a cell spanning columns spans no more than there are.
func checkColumns(t *testing.T, who, path, body string) {
	t.Helper()
	for _, table := range cliTableRe.FindAllStringSubmatch(body, -1) {
		head := cliTheadRe.FindStringSubmatch(table[1])
		if head == nil {
			continue
		}
		headings := len(cliThRe.FindAllString(head[1], -1))
		for _, row := range cliRowRe.FindAllStringSubmatch(table[1], -1) {
			if cells := len(cliTdRe.FindAllString(row[1], -1)); cells != headings {
				t.Errorf("%s, %s: a row has %d cells under %d headings", who, path, cells, headings)
				break
			}
		}
		for _, m := range colspanRe.FindAllStringSubmatch(table[1], -1) {
			if n, _ := strconv.Atoi(m[1]); n != headings {
				t.Errorf("%s, %s: colspan=%s in a table of %d columns", who, path, m[1], headings)
			}
		}
	}
}

func TestCLIHidden_NoCommandsOnAnyPageWithEditingOn(t *testing.T) {
	s := cliPagesStore()
	a := newCLIApp(t, s, true, nil)
	for _, role := range []string{auth.RoleAdmin, auth.RoleViewer} {
		for _, p := range cliPages {
			if p.adminOnly && role == auth.RoleViewer {
				continue
			}
			rec := a.get(t, p.path, a.cookie(t, role))
			if rec.Code != http.StatusOK {
				t.Errorf("%s, %s: status %d", role, p.path, rec.Code)
				continue
			}
			body := rec.Body.String()
			for _, bad := range []string{`class="cmds"`, `class="cmd"`, "ENV=prod rudolph", ">Rudolph CLI<", "Rudolph CLI commands"} {
				if strings.Contains(body, bad) {
					t.Errorf("%s with editing on, %s: the page has %q; no page shows CLI commands when editing is on", role, p.path, bad)
				}
			}
			for _, h := range headingsOf(body) {
				if h == "Rudolph CLI" {
					t.Errorf("%s with editing on, %s: a \"Rudolph CLI\" column heading", role, p.path)
				}
			}
			checkColumns(t, role+" with editing on", p.path, body)
		}
	}
}

func TestCLIHidden_CommandsStayWithEditingOff(t *testing.T) {
	s := cliPagesStore()
	a := newCLIApp(t, s, false, nil)
	for _, role := range []string{auth.RoleAdmin, auth.RoleViewer} {
		for _, p := range cliPages {
			if p.adminOnly && role == auth.RoleViewer {
				continue
			}
			rec := a.get(t, p.path, a.cookie(t, role))
			if rec.Code != http.StatusOK {
				t.Errorf("%s, %s: status %d", role, p.path, rec.Code)
				continue
			}
			body := rec.Body.String()
			if !strings.Contains(body, `class="cmds"`) || !strings.Contains(body, "ENV=prod rudolph") {
				t.Errorf("%s with editing off, %s: no folded CLI commands; with editing off every page keeps them", role, p.path)
			}
			checkColumns(t, role+" with editing off", p.path, body)
		}
	}
	// The tables that had the column keep it.
	for _, path := range []string{"/events", "/events/top-blocked", "/events/top-unknown", "/machines/" + hiddenCLIMac + "/unknown", "/rules", "/machines/" + hiddenCLIMac, "/groups/eng"} {
		_, body := a.viewerGet(t, path)
		found := false
		for _, h := range headingsOf(body) {
			found = found || h == "Rudolph CLI"
		}
		if !found {
			t.Errorf("viewer with editing off, %s: no \"Rudolph CLI\" column", path)
		}
	}
}

// The specific commands each page offered before, still there with editing off and gone with it on.
func TestCLIHidden_PageCommands(t *testing.T) {
	cmds := map[string][]string{
		"/events":                   {"ENV=prod rudolph rule allow -t binary -i '" + hiddenCLISHA + "' --machine '" + hiddenCLIMac + "' --expires 24h --yes"},
		"/events/top-blocked":       {"ENV=prod rudolph rule allow -t binary -i '" + hiddenCLISHA + "' --global --yes"},
		"/events/top-unknown":       {"ENV=prod rudolph rule deny -t binary -i '" + hiddenCLISHA + "' --global --yes"},
		"/rules":                    {"ENV=prod rudolph rule remove -t binary -i '" + strings.Repeat("0", 63) + "1' --global --yes"},
		"/machines/" + hiddenCLIMac: {"ENV=prod rudolph config get --machine '" + hiddenCLIMac + "'", "ENV=prod rudolph rule remove -t binary -i '" + hiddenCLIRuleSHA + "' --machine '" + hiddenCLIMac + "' --yes"},
		"/groups/eng":               {"ENV=prod rudolph rule deny -t teamid -i 'ABCDE12345' --group 'eng' --yes", "ENV=prod rudolph config update --group 'eng' --override-file-access-action"},
	}
	s := cliPagesStore()
	off := newCLIApp(t, s, false, nil)
	on := newCLIApp(t, s, true, nil)
	for path, want := range cmds {
		_, body := off.viewerGet(t, path)
		for _, c := range want {
			mustContainCommand(t, body, c)
		}
		for _, role := range []string{auth.RoleAdmin, auth.RoleViewer} {
			body := on.get(t, path, on.cookie(t, role)).Body.String()
			for _, c := range want {
				if strings.Contains(body, html.EscapeString(c)) {
					t.Errorf("%s with editing on, %s: the page has the command %s", role, path, c)
				}
			}
		}
	}
	_, body := adminGet(t, off, "/admin/config")
	mustContain(t, body, "rudolph fleet min-santa-version off --yes")
	_, body = adminGet(t, on, "/admin/config")
	mustNotContain(t, body, "rudolph fleet min-santa-version off --yes", "rudolph fleet min-santa-version --default --yes")
}

// The top unknown list's boundary note before row 101 spans the table, which is one column narrower with editing on.
func TestCLIHidden_TopUnknownBoundarySpansTheColumnsLeft(t *testing.T) {
	for _, editing := range []bool{true, false} {
		s := rankedStore(150)
		// 30 a page puts rows 91 to 120 on page 4, so the boundary falls inside it.
		a := newCLIApp(t, s, editing, func(o *web.Options) { o.PageSize = 30 })
		for _, role := range []string{auth.RoleAdmin, auth.RoleViewer} {
			c := a.cookie(t, role)
			found := false
			for target, pages := "/events/top-unknown", 0; target != "" && pages < 10; pages++ {
				body := a.get(t, target, c).Body.String()
				if strings.Contains(body, `class="boundary"`) {
					found = true
					head := cliTheadRe.FindStringSubmatch(body)
					m := colspanRe.FindStringSubmatch(body)
					if head == nil || m == nil {
						t.Fatalf("editing %v, %s: no heading or no colspan on the page with the boundary", editing, role)
					}
					headings := len(cliThRe.FindAllString(head[1], -1))
					if m[1] != strconv.Itoa(headings) {
						t.Errorf("editing %v, %s: the boundary note spans %s columns of %d", editing, role, m[1], headings)
					}
					want := 8
					if editing {
						want = 7
					}
					if headings != want {
						t.Errorf("editing %v, %s: %d columns, want %d", editing, role, headings, want)
					}
				}
				target = nextLink(t, body)
			}
			if !found {
				t.Errorf("editing %v, %s: no boundary note found", editing, role)
			}
		}
	}
}

var cliHeadingRe = regexp.MustCompile(`(?s)<th[^>]*>(.*?)</th>`)

func headingsOf(body string) []string {
	var out []string
	for _, m := range cliHeadingRe.FindAllStringSubmatch(body, -1) {
		out = append(out, strings.TrimSpace(visibleText(m[1])))
	}
	return out
}
