package web_test

// Top list columns and order (owner, 2026-12-04), following Rudolph's ranker, which now orders the lists as:
//   - Blocked and allowed: by executions, then (first 100 rows, where Macs are counted) by Macs, then by SHA-256.
//   - Unknown: the first 100 rows ordered for deciding (no global rule first, then most Macs, then most executions,
//     then SHA-256); the rows past 100 by executions only.
//
// The pages follow:
//   - Unknown pages show File, SHA-256, Team ID, Signing ID, Global rule, Machines, Executions, Rudolph CLI: the rule
//     comes before the counts because it decides the order, then Macs before executions as the ranker sorts them.
//     Blocked and allowed pages keep File, SHA-256, Team ID, Signing ID, Executions, Machines, Rudolph CLI.
//   - One sentence per kind says the order. Unknown pages do not call their list "Binaries with the most
//     executions", and say what Machines counts once.
//   - An unknown list longer than 100 rows marks the boundary before row 101, since the rows below it follow a
//     different order; a list of 100 rows or fewer has no marker.
//   - The local demo's lists (fake.NewDemo) are ordered as the ranker orders them.

import (
	"context"
	"fmt"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/turquoise-turtle/rudolph-web/internal/store"
	"github.com/turquoise-turtle/rudolph-web/internal/store/fake"
)

var (
	topTheadRe = regexp.MustCompile(`(?s)<thead>(.*?)</thead>`)
	topThRe    = regexp.MustCompile(`(?s)<th[^>]*>(.*?)</th>`)
	topTdRe    = regexp.MustCompile(`(?s)<td[^>]*>(.*?)</td>`)
	hintRe     = regexp.MustCompile(`(?s)<p class="hint">(.*?)</p>`)
	topTbodyRe = regexp.MustCompile(`(?s)<tbody>(.*?)</tbody>`)
	sentenceRe = regexp.MustCompile(`[^.]*(?:\.\d[^.]*)*\.`)
)

func topHeadings(t *testing.T, page, body string) []string {
	t.Helper()
	m := topTheadRe.FindStringSubmatch(body)
	if m == nil {
		t.Fatalf("%s: no table heading", page)
	}
	var names []string
	for _, th := range topThRe.FindAllStringSubmatch(m[1], -1) {
		names = append(names, strings.TrimSpace(visibleText(th[1])))
	}
	return names
}

func rowCells(row string) []string {
	var cells []string
	for _, td := range topTdRe.FindAllStringSubmatch(row, -1) {
		cells = append(cells, strings.TrimSpace(visibleText(td[1])))
	}
	return cells
}

func hintText(body string) string {
	var parts []string
	for _, m := range hintRe.FindAllStringSubmatch(body, -1) {
		parts = append(parts, visibleText(m[1]))
	}
	return strings.Join(parts, " ")
}

// inOrder reports whether each of subs occurs in s after the one before it.
func inOrder(s string, subs ...string) bool {
	at := 0
	for _, sub := range subs {
		i := strings.Index(s[at:], sub)
		if i < 0 {
			return false
		}
		at += i + len(sub)
	}
	return true
}

func TestTopListColumns_UnknownHeadingsAndCells(t *testing.T) {
	a := newApp(t, unknownStore(), 10)
	_, body := a.viewerGet(t, "/events/top-unknown")
	want := []string{"File", "SHA-256", "Team ID", "Signing ID", "Global rule", "Machines", "Executions", "Rudolph CLI"}
	if got := topHeadings(t, "/events/top-unknown", body); strings.Join(got, "|") != strings.Join(want, "|") {
		t.Errorf("unknown headings %q, want %q", got, want)
	}

	// zoom-helper: 40 executions on 12 Macs, no global rule. covered-tool: 90 on 1, with one.
	cells := rowCells(ruleRow(t, body, unkSHA))
	if len(cells) != len(want) {
		t.Fatalf("zoom-helper row has %d cells, want %d: %q", len(cells), len(want), cells)
	}
	if cells[4] != "—" && !strings.Contains(cells[4], "Add a rule") {
		t.Errorf("Global rule cell %q, want the rule column's content (none for this viewer)", cells[4])
	}
	if cells[5] != "12" || cells[6] != "40" {
		t.Errorf("Machines cell %q and Executions cell %q, want 12 and 40", cells[5], cells[6])
	}
	cells = rowCells(ruleRow(t, body, coveredSHA))
	if len(cells) != len(want) {
		t.Fatalf("covered-tool row has %d cells, want %d: %q", len(cells), len(want), cells)
	}
	if !strings.Contains(cells[4], "now has a global rule") || cells[5] != "1" || cells[6] != "90" {
		t.Errorf("covered-tool cells %q; want the global rule, then 1 Mac, then 90 executions", cells[4:7])
	}
}

func TestTopListColumns_BlockedAllowedUnchanged(t *testing.T) {
	s := fake.New()
	gen := fixedNow.Add(-30 * time.Minute)
	for _, kind := range []store.TopKind{store.TopKindBlocked, store.TopKindAllowed} {
		s.SetTopList(kind, 7, gen, []store.TopBinary{{FileSHA256: unkSHA, FileName: "tool", Count: 40, Machines: 12, MachinesKnown: true}})
	}
	a := newApp(t, s, 10)
	want := []string{"File", "SHA-256", "Team ID", "Signing ID", "Executions", "Machines", "Rudolph CLI"}
	for _, page := range []string{"/events/top-blocked", "/events/top-allowed"} {
		_, body := a.viewerGet(t, page)
		if got := topHeadings(t, page, body); strings.Join(got, "|") != strings.Join(want, "|") {
			t.Errorf("%s headings %q, want %q", page, got, want)
		}
		cells := rowCells(ruleRow(t, body, unkSHA))
		if len(cells) != len(want) || cells[4] != "40" || cells[5] != "12" {
			t.Errorf("%s cells %q; want 40 executions then 12 Macs", page, cells)
		}
		mustNotContain(t, body, "Global rule")
	}
}

func TestTopListColumns_BlockedAllowedHint(t *testing.T) {
	s := fake.New()
	gen := fixedNow.Add(-30 * time.Minute)
	for _, kind := range []store.TopKind{store.TopKindBlocked, store.TopKindAllowed} {
		s.SetTopList(kind, 7, gen, []store.TopBinary{{FileSHA256: unkSHA, FileName: "tool", Count: 40, Machines: 12, MachinesKnown: true}})
	}
	a := newApp(t, s, 10)
	for _, page := range []string{"/events/top-blocked", "/events/top-allowed"} {
		_, body := a.viewerGet(t, page)
		hints := hintText(body)
		var order []string
		for _, sentence := range sentenceRe.FindAllString(hints, -1) {
			if strings.Contains(sentence, "SHA-256") {
				order = append(order, sentence)
			}
		}
		if len(order) != 1 {
			t.Errorf("%s: %d hint sentences name SHA-256, want one sentence giving the order; hints read %q", page, len(order), hints)
			continue
		}
		if !inOrder(order[0], "executions", "100", "Macs", "SHA-256") {
			t.Errorf("%s: order sentence %q; want executions, then (first 100) Macs, then SHA-256", page, order[0])
		}
		if n := strings.Count(hints, "Machines counts the Macs"); n != 1 {
			t.Errorf("%s: %q appears %d times, want once", page, "Machines counts the Macs", n)
		}
	}
}

func TestTopListColumns_UnknownHint(t *testing.T) {
	a := newApp(t, unknownStore(), 10)
	_, body := a.viewerGet(t, "/events/top-unknown")
	hints := hintText(body)
	if strings.Contains(hints, "Binaries with the most") {
		t.Errorf("unknown hints call the list %q, but it is ordered for deciding; hints read %q", "Binaries with the most", hints)
	}
	if n := strings.Count(hints, "Machines counts the Macs"); n != 1 {
		t.Errorf("%q appears %d times on the unknown page, want once; hints read %q", "Machines counts the Macs", n, hints)
	}
	var order []string
	for _, sentence := range sentenceRe.FindAllString(hints, -1) {
		if strings.Contains(sentence, "global rule") && strings.Contains(sentence, "100") {
			order = append(order, sentence)
		}
	}
	if len(order) != 1 {
		t.Fatalf("%d hint sentences give the first 100's order, want 1; hints read %q", len(order), hints)
	}
	if !inOrder(order[0], "100", "global rule", "Macs", "executions", "executions") {
		t.Errorf("order sentence %q; want the first 100 by global rule, Macs, executions, and the rest by executions", order[0])
	}
}

// rankedStore holds an unknown list of n rows named bin-001 … in rank order.
func rankedStore(n int) *fake.Store {
	s := fake.New()
	items := make([]store.TopBinary, n)
	for i := range items {
		items[i] = store.TopBinary{FileSHA256: fmt.Sprintf("%064x", i+1), FileName: fmt.Sprintf("bin-%03d", i+1), Count: 1000 - i}
		if i < 100 {
			items[i].Machines, items[i].MachinesKnown = 1, true
		}
	}
	s.SetTopList(store.TopKindUnknown, 7, fixedNow.Add(-30*time.Minute), items)
	return s
}

// topPages walks a list through its next links and returns every page's body.
func topPages(t *testing.T, a *app, first string) []string {
	t.Helper()
	var bodies []string
	for target := first; target != ""; {
		_, body := a.viewerGet(t, target)
		bodies = append(bodies, body)
		target = nextLink(t, body)
		if len(bodies) > 50 {
			t.Fatal("more than 50 pages")
		}
	}
	return bodies
}

// rowGaps splits a page's table body around its data rows: gaps[0] comes before the first row, gaps[i] after row i.
// names[i] is row i+1's file name.
func rowGaps(t *testing.T, body string) (names, gaps []string) {
	t.Helper()
	m := topTbodyRe.FindStringSubmatch(body)
	if m == nil {
		t.Fatal("no table body")
	}
	parts := strings.Split(m[1], "<tr data-row")
	gaps = append(gaps, parts[0])
	for _, p := range parts[1:] {
		end := strings.Index(p, "</tr>")
		if end < 0 {
			t.Fatal("data row without </tr>")
		}
		names = append(names, regexp.MustCompile(`bin-\d{3}`).FindString(p[:end]))
		gaps = append(gaps, p[end+len("</tr>"):])
	}
	return names, gaps
}

func isBoundaryNote(gap string) bool {
	text := strings.ToLower(visibleText(gap))
	return strings.Contains(text, "101") || (strings.Contains(text, "below") && strings.Contains(text, "executions"))
}

func TestTopListColumns_BoundaryMarkerInsidePage(t *testing.T) {
	// 30 a page puts rows 91 to 120 on page 4, so the boundary falls inside it.
	a := newApp(t, rankedStore(150), 30)
	bodies := topPages(t, a, "/events/top-unknown")
	found := false
	for pi, body := range bodies {
		names, gaps := rowGaps(t, body)
		if n := rows(body); n != len(names) {
			t.Fatalf("page %d: %d data rows, %d parsed", pi+1, n, len(names))
		}
		for i, gap := range gaps {
			after := ""
			if i > 0 {
				after = names[i-1]
			}
			if after == "bin-100" && i < len(names) {
				if !isBoundaryNote(gap) {
					t.Errorf("page %d: no note between rows 100 and 101 saying the rows below are ordered by executions; the gap reads %q", pi+1, visibleText(gap))
				}
				found = true
			} else if strings.TrimSpace(visibleText(gap)) != "" {
				t.Errorf("page %d: text %q after row %q; only the row-100 boundary has a note", pi+1, visibleText(gap), after)
			}
		}
	}
	if !found {
		t.Fatal("rows 100 and 101 were not found on one page")
	}
}

func TestTopListColumns_BoundaryMarkerAtPageBreak(t *testing.T) {
	// 50 a page, the default, ends page 2 on row 100; the note goes after it on page 2 or before row 101 on page 3.
	a := newApp(t, rankedStore(150), 50)
	bodies := topPages(t, a, "/events/top-unknown")
	if len(bodies) != 3 {
		t.Fatalf("%d pages, want 3", len(bodies))
	}
	names2, gaps2 := rowGaps(t, bodies[1])
	names3, gaps3 := rowGaps(t, bodies[2])
	if names2[len(names2)-1] != "bin-100" || names3[0] != "bin-101" {
		t.Fatalf("page 2 ends with %q and page 3 starts with %q, want bin-100 and bin-101", names2[len(names2)-1], names3[0])
	}
	end2, start3 := isBoundaryNote(gaps2[len(gaps2)-1]), isBoundaryNote(gaps3[0])
	if end2 == start3 {
		t.Errorf("boundary note after row 100 on page 2: %v; before row 101 on page 3: %v; want it in exactly one place", end2, start3)
	}
	if isBoundaryNote(gaps2[0]) || isBoundaryNote(strings.Join(gaps3[1:], "")) {
		t.Error("a boundary note away from rows 100 and 101")
	}
}

func TestTopListColumns_NoBoundaryMarkerUpTo100(t *testing.T) {
	for _, n := range []int{100, 40} {
		a := newApp(t, rankedStore(n), 30)
		for pi, body := range topPages(t, a, "/events/top-unknown") {
			names, gaps := rowGaps(t, body)
			for i, gap := range gaps {
				if text := strings.TrimSpace(visibleText(gap)); text != "" {
					t.Errorf("%d rows, page %d: text %q after row %d of %d; a list of 100 rows or fewer has no boundary note", n, pi+1, text, i, len(names))
				}
			}
		}
	}
}

// The demo lists follow the ranker's orders, so the local demo shows what a deployment would.
func TestTopListColumns_DemoOrder(t *testing.T) {
	s := fake.NewDemo(fixedNow)
	for _, kind := range store.TopKinds {
		for _, days := range store.TopWindowDays {
			var list []store.TopBinary
			cursor := ""
			for {
				page, err := s.TopBinaries(context.Background(), store.TopFilter{Kind: kind, WindowDays: days}, store.PageRequest{Limit: store.MaxPageSize, Cursor: cursor})
				if err != nil {
					t.Fatal(err)
				}
				list = append(list, page.Items...)
				if cursor = page.NextCursor; cursor == "" {
					break
				}
			}
			for i := 1; i < len(list); i++ {
				p, b := list[i-1], list[i]
				var ok bool
				switch {
				case i == 100:
					continue
				case kind.IsUnknown() && i < 100:
					ok = unknownHeadBefore(p, b)
				case i < 100:
					ok = p.Count > b.Count || p.Count == b.Count && (p.Machines > b.Machines || p.Machines == b.Machines && p.FileSHA256 < b.FileSHA256)
				default:
					ok = p.Count > b.Count || p.Count == b.Count && p.FileSHA256 < b.FileSHA256
				}
				if !ok {
					t.Errorf("%v, %d days: row %d %+v before row %d %+v is out of the ranker's order", kind, days, i, p, i+1, b)
				}
			}
		}
	}
}

func unknownHeadBefore(p, b store.TopBinary) bool {
	if (p.GlobalRule == "") != (b.GlobalRule == "") {
		return p.GlobalRule == ""
	}
	if p.Machines != b.Machines {
		return p.Machines > b.Machines
	}
	if p.Count != b.Count {
		return p.Count > b.Count
	}
	return p.FileSHA256 < b.FileSHA256
}
