package web_test

// Find a rule by its identifier (owner approved). /rules has an identifier box in its filter form, beside the type and
// policy filters: /rules?identifier=<id> shows the global rules with that identifier, of every type, and with
// &type=<type> of that type only. A Mac's page has the same box over that Mac's machine rules
// (/machines/<id>?identifier=<id>). The results show every field of a rule, including the event detail button label
// and the notification app name, which the rule tables leave out.
//
// It is a read: viewers can search, with editing on or off. It is point reads, not a list: one store.Reader FindRules
// call (the DynamoDB store makes one GetItem per rule type, or one for a type), and a search on /rules reads no page
// of the rule list. An identifier that no rule type can have, one of the wrong shape for the type asked for, or one
// with control or invisible characters is answered 400; a well-formed identifier without a rule says "No rule found".

import (
	"net/http"
	"regexp"
	"strings"
	"testing"

	"github.com/turquoise-turtle/rudolph-web/internal/store"
	"github.com/turquoise-turtle/rudolph-web/internal/store/fake"
)

var (
	searchSHA   = strings.Repeat("0", 62) + "5a"
	searchOther = strings.Repeat("0", 62) + "6b"
)

// searchStore holds a binary and a certificate rule with the same SHA-256, a team ID rule, an unrelated rule, and
// machine rules on two Macs.
func searchStore() *fake.Store {
	s := fake.New()
	s.AddGlobalRule(store.Rule{RuleType: store.RuleTypeBinary, Policy: store.PolicyBlocklist, Identifier: searchSHA,
		CustomMessage: "Blocked by IT", CustomURL: "https://help.example.com/blocked", EventDetailButtonLabel: "Ask for access",
		Description: "global binary rule", State: store.RuleStateInForce})
	s.AddGlobalRule(store.Rule{RuleType: store.RuleTypeCertificate, Policy: store.PolicyAllowlist, Identifier: searchSHA,
		NotificationAppName: "Example Signer", Description: "global certificate rule", State: store.RuleStateInForce})
	s.AddGlobalRule(store.Rule{RuleType: store.RuleTypeTeamID, Policy: store.PolicyAllowlist, Identifier: "ABCDE12345",
		Description: "global team rule", State: store.RuleStateInForce, CollectAllowedEvents: true})
	s.AddGlobalRule(store.Rule{RuleType: store.RuleTypeBinary, Policy: store.PolicyAllowlist, Identifier: searchOther,
		Description: "unrelated global rule", State: store.RuleStateInForce})

	s.AddMachine(store.Machine{MachineID: cliMachine, Hostname: "mac-one", LastSeen: fixedNow})
	s.AddMachine(store.Machine{MachineID: otherSearchMachine, Hostname: "mac-two", LastSeen: fixedNow})
	s.AddMachineRule(cliMachine, store.Rule{RuleType: store.RuleTypeBinary, Policy: store.PolicyAllowlist, Identifier: searchSHA,
		EventDetailButtonLabel: "Machine label", NotificationAppName: "Machine App", Description: "this Mac's rule",
		State: store.RuleStateExpired, ExpiresAt: fixedNow.Add(-1)})
	s.AddMachineRule(cliMachine, store.Rule{RuleType: store.RuleTypeBinary, Policy: store.PolicyBlocklist, Identifier: searchOther,
		Description: "this Mac's other rule", State: store.RuleStateInForce})
	s.AddMachineRule(otherSearchMachine, store.Rule{RuleType: store.RuleTypeBinary, Policy: store.PolicyBlocklist, Identifier: searchSHA,
		Description: "another Mac's rule", State: store.RuleStateInForce})
	return s
}

const otherSearchMachine = "BBBBBBBB-2222-4222-8222-BBBBBBBBBBBB"

func findRulesCalls(s *fake.Store) []fake.Call {
	var out []fake.Call
	for _, c := range s.Calls() {
		if c.Method == "FindRules" {
			out = append(out, c)
		}
	}
	return out
}

func callsNamed(s *fake.Store, method string) int {
	n := 0
	for _, c := range s.Calls() {
		if c.Method == method {
			n++
		}
	}
	return n
}

func TestRuleSearch_BoxBesideTheFilters(t *testing.T) {
	a := newApp(t, searchStore(), 10)
	_, body := a.viewerGet(t, "/rules")
	form := regexp.MustCompile(`(?s)<form class="filters" method="get" action="/rules">.*?</form>`).FindString(body)
	if form == "" {
		t.Fatal("/rules has no filter form")
	}
	mustContain(t, form, `name="identifier"`, `name="type"`, `name="policy"`)

	_, body = a.viewerGet(t, "/rules?identifier="+searchSHA)
	mustContain(t, body, `value="`+searchSHA+`"`)

	_, body = a.viewerGet(t, "/machines/"+cliMachine)
	if !regexp.MustCompile(`(?s)<form[^>]*method="get"[^>]*action="/machines/` + cliMachine + `"[^>]*>.*?name="identifier".*?</form>`).MatchString(body) {
		t.Error("a Mac's page has no identifier search form over its own rules")
	}
}

// Without a type, every global rule with the identifier, whatever its type, with every field; nothing else.
func TestRuleSearch_GlobalEveryType(t *testing.T) {
	for _, editing := range []bool{false, true} {
		s := searchStore()
		a := newEditApp(t, s, editing)
		s.ResetCalls()
		code, body := a.viewerGet(t, "/rules?identifier="+searchSHA)
		if code != http.StatusOK {
			t.Fatalf("editing %v: status %d", editing, code)
		}
		mustContain(t, body, "global binary rule", "global certificate rule", "Blocked by IT", "https://help.example.com/blocked",
			"Ask for access", "Example Signer", "BLOCKLIST", "ALLOWLIST", "BINARY", "CERTIFICATE",
			"Event detail button label", "Notification app name")
		mustNotContain(t, body, "unrelated global rule", "global team rule")

		calls := findRulesCalls(s)
		if len(calls) != 1 || calls[0].MachineID != "" {
			t.Errorf("editing %v: FindRules calls %+v, want one for the global rules", editing, calls)
		}
		if n := callsNamed(s, "ListGlobalRules"); n != 0 {
			t.Errorf("editing %v: a search also read %d pages of the rule list", editing, n)
		}
	}
}

func TestRuleSearch_GlobalOneType(t *testing.T) {
	s := searchStore()
	a := newApp(t, s, 10)
	s.ResetCalls()
	code, body := a.viewerGet(t, "/rules?type=CERTIFICATE&identifier="+searchSHA)
	if code != http.StatusOK {
		t.Fatalf("status %d", code)
	}
	mustContain(t, body, "global certificate rule", "Example Signer")
	mustNotContain(t, body, "global binary rule", "Ask for access")
	if calls := findRulesCalls(s); len(calls) != 1 {
		t.Errorf("FindRules calls %+v, want 1", calls)
	}

	_, body = a.viewerGet(t, "/rules?type=TEAMID&identifier=ABCDE12345")
	mustContain(t, body, "global team rule")
	if !strings.Contains(strings.ToLower(body), "collecting allowed executions") {
		t.Error("the result does not say the rule collects allowed executions")
	}
}

func TestRuleSearch_NoRuleFound(t *testing.T) {
	a := newApp(t, searchStore(), 10)
	for _, target := range []string{
		"/rules?identifier=" + strings.Repeat("0", 62) + "ff",
		"/rules?type=TEAMID&identifier=ZZZZZ99999",
		"/machines/" + cliMachine + "?identifier=ABCDE12345",
	} {
		code, body := a.viewerGet(t, target)
		if code != http.StatusOK {
			t.Errorf("%s: status %d, want 200", target, code)
			continue
		}
		mustContain(t, body, "No rule found")
	}
}

func TestRuleSearch_InvalidInputIs400(t *testing.T) {
	s := searchStore()
	a := newApp(t, s, 10)
	for _, target := range []string{
		"/rules?identifier=hello",                        // no rule type has this shape
		"/rules?type=BINARY&identifier=ABCDE12345",       // not a SHA-256
		"/rules?type=TEAMID&identifier=" + searchSHA,     // not a team ID
		"/rules?type=NOPE&identifier=ABCDE12345",         // no such type
		"/rules?identifier=ABCDE%E2%80%8B12345",          // a zero-width space
		"/rules?identifier=ABCDE%0012345",                // a NUL
		"/rules?identifier=" + strings.Repeat("a", 2000), // longer than any identifier
		"/machines/" + cliMachine + "?identifier=hello",
		"/machines/" + cliMachine + "?type=CDHASH&identifier=" + searchSHA,
	} {
		s.ResetCalls()
		code, _ := a.viewerGet(t, target)
		if code != http.StatusBadRequest {
			t.Errorf("%s: status %d, want 400", target, code)
		}
		if n := len(findRulesCalls(s)); n != 0 {
			t.Errorf("%s: %d FindRules calls for invalid input", target, n)
		}
	}
}

// An empty box is no search: the list as before.
func TestRuleSearch_EmptyIdentifierIsTheList(t *testing.T) {
	s := searchStore()
	a := newApp(t, s, 10)
	s.ResetCalls()
	_, body := a.viewerGet(t, "/rules?identifier=&type=&policy=")
	mustContain(t, body, "unrelated global rule", "global team rule")
	if n := len(findRulesCalls(s)); n != 0 {
		t.Errorf("%d FindRules calls for an empty identifier", n)
	}
}

// On a Mac's page, the search covers that Mac's machine rules only, and shows every field, state and expiry.
func TestRuleSearch_MachineRules(t *testing.T) {
	for _, editing := range []bool{false, true} {
		s := searchStore()
		a := newEditApp(t, s, editing)
		s.ResetCalls()
		code, body := a.viewerGet(t, "/machines/"+cliMachine+"?identifier="+searchSHA)
		if code != http.StatusOK {
			t.Fatalf("editing %v: status %d", editing, code)
		}
		mustContain(t, body, "this Mac&#39;s rule", "Machine label", "Machine App", "EXPIRED",
			"Event detail button label", "Notification app name")
		mustNotContain(t, body, "another Mac&#39;s rule", "global binary rule", "global certificate rule")
		calls := findRulesCalls(s)
		if len(calls) != 1 || calls[0].MachineID != cliMachine {
			t.Errorf("editing %v: FindRules calls %+v, want one for %s", editing, calls, cliMachine)
		}
	}
}
