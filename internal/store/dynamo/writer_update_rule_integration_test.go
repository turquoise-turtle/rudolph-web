//go:build integration

package dynamo_test

// Editing a rule in place (owner decision, 2026-12-08; internal/web/rule_edit_test.go), as `rudolph rule update`
// does (Rudolph's internal/cli/rule/rule-update.go): store.Writer.UpdateRule changes what a store.RuleChange gives of
// an existing global or machine rule, through Rudolph's own pkg/model/globalrules and machinerules functions, and
// keeps everything else.
//
// New in the store (this file and internal/web/rule_edit_test.go are the only tests that name them; the web tests
// reach the two new store.Rule fields by reflection):
//
//	type RuleChange struct {
//		Policy                 *Policy    // never CEL or REMOVE
//		CustomMessage          *string    // "" clears
//		CustomURL              *string
//		EventDetailButtonLabel *string
//		NotificationAppName    *string
//		ExpiresAt              *time.Time // machine rules only; the zero time makes the rule permanent
//	}
//	UpdateRule(ctx, actor Actor, target RuleTarget, ruleType RuleType, identifier string, change RuleChange) error
//
// and store.Rule and store.NewRule carry Rudolph's four message fields (CustomMessage, CustomURL,
// EventDetailButtonLabel, NotificationAppName), so that a rule removed and added again keeps them.
//
// As the CLI:
//   - A nil field is kept. A policy change clears a CEL expression and keeps the rest (messages, description,
//     collection of allowed executions, a machine rule's expiry); the global policy index (GlobalRulePolicy) follows.
//   - Audited once as rule.update on the target with the CLI's summary: "<TYPE> rule <identifier> <new policy>" then
//     "policy was <old>", "rule options changed", "expires <RFC 3339 UTC|never>" for what changed, comma-separated.
//   - Nothing different from the rule as stored: store.ErrNothingToChange, nothing written or recorded.
//   - Refused with store.ErrInvalidArgument, nothing written: the CEL or REMOVE policy, an expiry on a global rule, a
//     group rule (Rudolph updates only a group rule's collection, SetRuleCollection), and a machine rule that has
//     expired (the message says so) or is being removed. No such rule: store.ErrNotFound.

import (
	"errors"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awsdynamodb "github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"

	"github.com/turquoise-turtle/rudolph-web/internal/store"
	"github.com/turquoise-turtle/rudolph-web/internal/store/dynamo"
	"github.com/turquoise-turtle/rudolph-web/internal/testutil/ddblocal"
)

func findRule(t *testing.T, st *dynamo.Store, target store.RuleTarget, f store.RuleFilter) (store.Rule, bool) {
	t.Helper()
	var p store.Page[store.Rule]
	var err error
	if target.Kind == store.TargetGlobal {
		p, err = st.ListGlobalRules(ctx, f, store.PageRequest{Limit: store.MaxPageSize})
	} else {
		p, err = st.ListMachineRules(ctx, target.MachineID, store.PageRequest{Limit: store.MaxPageSize})
	}
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range p.Items {
		if r.Identifier == writerSHA && r.RuleType == store.RuleTypeBinary {
			return r, true
		}
	}
	return store.Rule{}, false
}

func mustFindRule(t *testing.T, st *dynamo.Store, target store.RuleTarget) store.Rule {
	t.Helper()
	r, ok := findRule(t, st, target, store.RuleFilter{})
	if !ok {
		t.Fatalf("no rule %s for %+v", writerSHA, target)
	}
	return r
}

func auditTrail(t *testing.T, st *dynamo.Store) []store.AuditEntry {
	t.Helper()
	e, err := st.ListAudit(ctx, time.Now().Add(-time.Hour), 50)
	if err != nil {
		t.Fatal(err)
	}
	return e
}

// lastUpdate checks the newest entry is a rule.update on target by the web actor with summary, and that there are n
// entries in all.
func lastUpdate(t *testing.T, st *dynamo.Store, n int, target, summary string) {
	t.Helper()
	e := auditTrail(t, st)
	if len(e) != n {
		t.Fatalf("%d audit entries, want %d: %+v", len(e), n, e)
	}
	if x := e[0]; x.Action != "rule.update" || x.Target != target || !strings.HasPrefix(x.Actor, "web:admin@example.com") || x.Summary != summary {
		t.Errorf("audit entry %+v; want rule.update on %s by the web actor: %q", x, target, summary)
	}
}

func TestWriter_UpdateRule_GlobalInPlace(t *testing.T) {
	st := newStore(t)
	global := store.RuleTarget{Kind: store.TargetGlobal}
	if err := st.AddRule(ctx, writerActor, global, store.NewRule{RuleType: store.RuleTypeBinary, Identifier: writerSHA, Policy: store.PolicyAllowlist,
		CustomMessage: "Approved", CustomURL: "https://help.example.com/approved", EventDetailButtonLabel: "Ask IT", NotificationAppName: "Lab Tool",
		Description: "lab tool"}); err != nil {
		t.Fatal(err)
	}
	if err := st.SetRuleCollection(ctx, writerActor, global, store.RuleTypeBinary, writerSHA, true); err != nil {
		t.Fatal(err)
	}
	r := mustFindRule(t, st, global)
	if r.CustomURL != "https://help.example.com/approved" || r.EventDetailButtonLabel != "Ask IT" || r.NotificationAppName != "Lab Tool" {
		t.Fatalf("added rule read back as %+v; want its URL, event detail button label and notification app name", r)
	}

	if err := st.UpdateRule(ctx, writerActor, global, store.RuleTypeBinary, writerSHA, store.RuleChange{Policy: ptr(store.PolicyBlocklist)}); err != nil {
		t.Fatal(err)
	}
	r = mustFindRule(t, st, global)
	if r.Policy != store.PolicyBlocklist || r.CustomMessage != "Approved" || r.CustomURL != "https://help.example.com/approved" ||
		r.EventDetailButtonLabel != "Ask IT" || r.NotificationAppName != "Lab Tool" || r.Description != "lab tool" || !r.CollectAllowedEvents {
		t.Errorf("after a policy update %+v; want BLOCKLIST with everything else kept", r)
	}
	if _, ok := findRule(t, st, global, store.RuleFilter{Policy: store.PolicyBlocklist}); !ok {
		t.Error("the rule is not listed under BLOCKLIST: the policy index did not follow")
	}
	if _, ok := findRule(t, st, global, store.RuleFilter{Policy: store.PolicyAllowlist}); ok {
		t.Error("the rule is still listed under ALLOWLIST")
	}
	// rule.add and the collection's rule.update come first.
	lastUpdate(t, st, 3, "global", "BINARY rule "+writerSHA+" BLOCKLIST, policy was ALLOWLIST")

	if err := st.UpdateRule(ctx, writerActor, global, store.RuleTypeBinary, writerSHA, store.RuleChange{
		CustomMessage: ptr("Blocked by IT"), NotificationAppName: ptr("")}); err != nil {
		t.Fatal(err)
	}
	r = mustFindRule(t, st, global)
	if r.CustomMessage != "Blocked by IT" || r.NotificationAppName != "" || r.EventDetailButtonLabel != "Ask IT" || r.Policy != store.PolicyBlocklist ||
		r.Description != "lab tool" || !r.CollectAllowedEvents {
		t.Errorf("after a message update %+v", r)
	}
	lastUpdate(t, st, 4, "global", "BINARY rule "+writerSHA+" BLOCKLIST, rule options changed")

	if err := st.UpdateRule(ctx, writerActor, global, store.RuleTypeBinary, writerSHA, store.RuleChange{
		Policy: ptr(store.PolicyBlocklist), CustomMessage: ptr("Blocked by IT")}); !errors.Is(err, store.ErrNothingToChange) {
		t.Errorf("an update to what is stored: %v, want ErrNothingToChange", err)
	}
	for name, change := range map[string]store.RuleChange{
		"CEL":    {Policy: ptr(store.PolicyCEL)},
		"REMOVE": {Policy: ptr(store.PolicyRemove)},
		"expiry": {ExpiresAt: ptr(time.Now().Add(2 * time.Hour))},
	} {
		if err := st.UpdateRule(ctx, writerActor, global, store.RuleTypeBinary, writerSHA, change); !errors.Is(err, store.ErrInvalidArgument) {
			t.Errorf("%s: %v, want ErrInvalidArgument", name, err)
		}
	}
	if err := st.UpdateRule(ctx, writerActor, store.RuleTarget{Kind: store.TargetGroup, Group: store.UngroupedGroup}, store.RuleTypeBinary, writerSHA,
		store.RuleChange{Policy: ptr(store.PolicyBlocklist)}); !errors.Is(err, store.ErrInvalidArgument) {
		t.Errorf("a group rule: %v, want ErrInvalidArgument", err)
	}
	if err := st.UpdateRule(ctx, writerActor, global, store.RuleTypeBinary, strings.Repeat("cd", 32), store.RuleChange{Policy: ptr(store.PolicyBlocklist)}); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("a missing rule: %v, want ErrNotFound", err)
	}
	if n := len(auditTrail(t, st)); n != 4 {
		t.Errorf("%d audit entries after refused updates, want 4", n)
	}
	if r := mustFindRule(t, st, global); r.Policy != store.PolicyBlocklist || r.CustomMessage != "Blocked by IT" {
		t.Errorf("refused updates changed the rule to %+v", r)
	}
}

func TestWriter_UpdateRule_PolicyClearsCEL(t *testing.T) {
	st := newStore(t)
	global := store.RuleTarget{Kind: store.TargetGlobal}
	expr := "args.exists(a, a == '--force') ? BLOCKLIST : ALLOWLIST"
	if err := st.AddRule(ctx, writerActor, global, store.NewRule{RuleType: store.RuleTypeBinary, Identifier: writerSHA, Policy: store.PolicyCEL,
		CELExpr: expr, CustomMessage: "Careful", Description: "cel"}); err != nil {
		t.Fatal(err)
	}
	if err := st.UpdateRule(ctx, writerActor, global, store.RuleTypeBinary, writerSHA, store.RuleChange{Policy: ptr(store.PolicyBlocklist)}); err != nil {
		t.Fatal(err)
	}
	if r := mustFindRule(t, st, global); r.Policy != store.PolicyBlocklist || r.CELExpr != "" || r.CustomMessage != "Careful" || r.Description != "cel" {
		t.Errorf("after a policy update %+v; want BLOCKLIST without the expression, the rest kept", r)
	}
	lastUpdate(t, st, 2, "global", "BINARY rule "+writerSHA+" BLOCKLIST, policy was CEL")
}

func TestWriter_UpdateRule_MachineExpiry(t *testing.T) {
	st := newStore(t)
	machine := store.RuleTarget{Kind: store.TargetMachine, MachineID: machineA}
	target := "machine:" + machineA
	expires := time.Unix(time.Now().Add(2*time.Hour).Unix(), 0).UTC()
	if err := st.AddRule(ctx, writerActor, machine, store.NewRule{RuleType: store.RuleTypeBinary, Identifier: writerSHA, Policy: store.PolicyAllowlist,
		CustomMessage: "One Mac", Description: "lab week", ExpiresAt: expires}); err != nil {
		t.Fatal(err)
	}

	if err := st.UpdateRule(ctx, writerActor, machine, store.RuleTypeBinary, writerSHA, store.RuleChange{Policy: ptr(store.PolicyBlocklist)}); err != nil {
		t.Fatal(err)
	}
	if r := mustFindRule(t, st, machine); r.Policy != store.PolicyBlocklist || !r.ExpiresAt.Equal(expires) || r.CustomMessage != "One Mac" || r.Description != "lab week" {
		t.Errorf("after a policy update %+v; want BLOCKLIST, still expiring at %s", r, expires)
	}
	lastUpdate(t, st, 2, target, "BINARY rule "+writerSHA+" BLOCKLIST, policy was ALLOWLIST")

	later := time.Unix(time.Now().Add(5*time.Hour).Unix(), 0).UTC()
	if err := st.UpdateRule(ctx, writerActor, machine, store.RuleTypeBinary, writerSHA, store.RuleChange{ExpiresAt: &later}); err != nil {
		t.Fatal(err)
	}
	if r := mustFindRule(t, st, machine); !r.ExpiresAt.Equal(later) || r.Policy != store.PolicyBlocklist {
		t.Errorf("after an expiry update %+v; want it to expire at %s", r, later)
	}
	lastUpdate(t, st, 3, target, "BINARY rule "+writerSHA+" BLOCKLIST, expires "+later.Format(time.RFC3339))

	if err := st.UpdateRule(ctx, writerActor, machine, store.RuleTypeBinary, writerSHA, store.RuleChange{ExpiresAt: &time.Time{}}); err != nil {
		t.Fatal(err)
	}
	if r := mustFindRule(t, st, machine); !r.ExpiresAt.IsZero() {
		t.Errorf("after --permanent %+v; want no expiry", r)
	}
	lastUpdate(t, st, 4, target, "BINARY rule "+writerSHA+" BLOCKLIST, expires never")
}

func TestWriter_UpdateRule_ExpiredMachineRuleRefused(t *testing.T) {
	st := newStore(t)
	machine := store.RuleTarget{Kind: store.TargetMachine, MachineID: machineA}
	if err := st.AddRule(ctx, writerActor, machine, store.NewRule{RuleType: store.RuleTypeBinary, Identifier: writerSHA, Policy: store.PolicyAllowlist,
		ExpiresAt: time.Now().Add(2 * time.Hour)}); err != nil {
		t.Fatal(err)
	}
	// Expired a minute ago, by the real clock that writes go by; DynamoDB has not deleted it yet.
	if _, err := ddblocal.Raw(t).UpdateItem(ctx, &awsdynamodb.UpdateItemInput{
		TableName:                 aws.String(ddblocal.TableName),
		Key:                       map[string]types.AttributeValue{"PK": s("MachineRules#" + machineA), "SK": s("Binary#" + writerSHA)},
		UpdateExpression:          aws.String("SET ExpiresAfter = :e"),
		ExpressionAttributeValues: map[string]types.AttributeValue{":e": &types.AttributeValueMemberN{Value: strconv.FormatInt(time.Now().Add(-time.Minute).Unix(), 10)}},
	}); err != nil {
		t.Fatal(err)
	}
	for name, change := range map[string]store.RuleChange{
		"policy": {Policy: ptr(store.PolicyBlocklist)},
		"expiry": {ExpiresAt: ptr(time.Now().Add(24 * time.Hour))},
	} {
		err := st.UpdateRule(ctx, writerActor, machine, store.RuleTypeBinary, writerSHA, change)
		if !errors.Is(err, store.ErrInvalidArgument) || !strings.Contains(err.Error(), "expired") {
			t.Errorf("%s on an expired rule: %v; want ErrInvalidArgument saying it has expired", name, err)
		}
	}
	if r := mustFindRule(t, st, machine); r.Policy != store.PolicyAllowlist {
		t.Errorf("the expired rule was changed to %+v", r)
	}
	if n := len(auditTrail(t, st)); n != 1 {
		t.Errorf("%d audit entries, want only the rule.add", n)
	}
}

func TestWriter_UpdateRule_MachineRuleBeingRemovedRefused(t *testing.T) {
	st := newStore(t)
	machine := store.RuleTarget{Kind: store.TargetMachine, MachineID: machineA}
	if err := st.AddRule(ctx, writerActor, machine, store.NewRule{RuleType: store.RuleTypeBinary, Identifier: writerSHA, Policy: store.PolicyAllowlist}); err != nil {
		t.Fatal(err)
	}
	if err := st.RemoveRule(ctx, writerActor, machine, store.RuleTypeBinary, writerSHA); err != nil {
		t.Fatal(err)
	}
	if err := st.UpdateRule(ctx, writerActor, machine, store.RuleTypeBinary, writerSHA, store.RuleChange{Policy: ptr(store.PolicyBlocklist)}); !errors.Is(err, store.ErrInvalidArgument) && !errors.Is(err, store.ErrNotFound) {
		t.Errorf("updating a rule being removed: %v, want it refused (ErrInvalidArgument or ErrNotFound)", err)
	}
	if n := len(auditTrail(t, st)); n != 2 {
		t.Errorf("%d audit entries, want the rule.add and rule.remove only", n)
	}
}
