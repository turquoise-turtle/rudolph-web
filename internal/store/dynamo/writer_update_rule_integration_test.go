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
//   - Refused with store.ErrInvalidArgument, nothing written: the REMOVE policy, the CEL policy without an
//     expression, an expression with any other policy, an expiry on a global rule, and a machine rule that has
//     expired (the message says so) or is being removed. No such rule: store.ErrNotFound.
//
// Every edit is one write (owner decision, 2026-12-09; internal/web/rule_edit_test.go has the summaries' wording).
// UpdateRule also changes, in the same single write, what `rudolph rule update` cannot:
//
//	type RuleChange struct {
//		...
//		Description *string // any rule
//		CELExpr     *string // with the CEL policy, given or kept; Policy may now be CEL when an expression comes with it
//	}
//
// (reached by reflection here, so that the rest of this package compiles before they exist), and it takes group
// targets: a group rule (the Macs in no group's included) is written again whole with Rudolph's groups.ReplaceRule
// (owner approved, 2026-12-09), one transaction conditional on the rule existing. So:
//   - A global rule is written with Rudolph's globalrules.ReplaceGlobalRule (or its policy update, for a policy change
//     alone): the rules feed gets the rewritten rule, never a REMOVE, and the row keeps CollectAllowedEvents and its
//     place in the collection index's Global set.
//   - A machine rule is written with machinerules.ReplaceMachineRule (or its policy update): the row stays in force
//     (no DeleteOnNextSync, not REMOVE), keeps its expiry unless the change gives one, and keeps collection.
//   - A group rule's write bumps the group's RulesVersion, so member Macs download it. It is ONE TransactWriteItems
//     call (the audit entry aside): an allowing rule (ALLOWLIST, ALLOWLIST_COMPILER) that was collecting keeps its
//     flag and its index entry in that transaction, with no separate groups.SetCollectAllowedEvents afterwards, so
//     there is no second write to fail and no store.ErrCollectionNotKept. A rule moved to any other policy stops
//     collecting in the same transaction, as Rudolph flags only allowing group rules, and the summary then ends
//     "collect allowed events false". A group rule removed at any moment during the edit, even between Rudolph's
//     reads and its transaction, is not written again: store.ErrNotFound, nothing recorded.
//   - Still one rule.update, never rule.remove or rule.add. Summaries add "CEL expression changed" (after "policy
//     was"; only when the new rule has an expression that differs) and "description changed" (after "rule options
//     changed", before "expires").
//   - A rule removed since it was read is not brought back: store.ErrNotFound, nothing written.

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/airbnb/rudolph/pkg/model/feedrules"
	"github.com/airbnb/rudolph/pkg/model/machinerules"
	rtypes "github.com/airbnb/rudolph/pkg/types"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/feature/dynamodb/attributevalue"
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
		"CEL without an expression": {Policy: ptr(store.PolicyCEL)},
		"REMOVE":                    {Policy: ptr(store.PolicyRemove)},
		"expiry":                    {ExpiresAt: ptr(time.Now().Add(2 * time.Hour))},
		"expression, not CEL":       withString(t, store.RuleChange{}, "CELExpr", "args.exists(a, a == '--force') ? BLOCKLIST : ALLOWLIST"),
	} {
		if err := st.UpdateRule(ctx, writerActor, global, store.RuleTypeBinary, writerSHA, change); !errors.Is(err, store.ErrInvalidArgument) {
			t.Errorf("%s: %v, want ErrInvalidArgument", name, err)
		}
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

// withString returns change with its *string field name set to v. RuleChange's Description and CELExpr are reached
// by reflection, so that the rest of this package compiles before they exist.
func withString(t *testing.T, change store.RuleChange, name, v string) store.RuleChange {
	t.Helper()
	f := reflect.ValueOf(&change).Elem().FieldByName(name)
	if !f.IsValid() || f.Kind() != reflect.Pointer || f.Type().Elem().Kind() != reflect.String {
		t.Fatalf("store.RuleChange has no *string field %s: every rule edit is one UpdateRule", name)
	}
	f.Set(reflect.ValueOf(&v))
	return change
}

// feedRows returns the rules feed's rows for writerSHA, oldest first (the feed's sort key starts with the time).
func feedRows(t *testing.T) []feedrules.FeedRuleRow {
	t.Helper()
	out, err := ddblocal.Raw(t).Query(ctx, &awsdynamodb.QueryInput{
		TableName:                 aws.String(ddblocal.TableName),
		KeyConditionExpression:    aws.String("PK = :pk"),
		ExpressionAttributeValues: map[string]types.AttributeValue{":pk": s(feedrules.Partition)},
		ConsistentRead:            aws.Bool(true),
	})
	if err != nil {
		t.Fatal(err)
	}
	var rows []feedrules.FeedRuleRow
	if err := attributevalue.UnmarshalListOfMaps(out.Items, &rows); err != nil {
		t.Fatal(err)
	}
	return slices.DeleteFunc(rows, func(r feedrules.FeedRuleRow) bool { return r.Identifier != writerSHA })
}

// newestFeedRule checks that the rules feed never told Macs to remove the rule, and returns its newest row.
func newestFeedRule(t *testing.T) feedrules.FeedRuleRow {
	t.Helper()
	rows := feedRows(t)
	if len(rows) == 0 {
		t.Fatal("the rules feed has no row for the rule")
	}
	for _, r := range rows {
		if r.Policy == rtypes.RulePolicyRemove {
			t.Errorf("the rules feed has a REMOVE row for the rule (%s): an edit must not remove it from the Macs", r.SortKey)
		}
	}
	return rows[len(rows)-1]
}

func rawMachineRule(t *testing.T) machinerules.MachineRuleRow {
	t.Helper()
	out, err := ddblocal.Raw(t).GetItem(ctx, &awsdynamodb.GetItemInput{
		TableName:      aws.String(ddblocal.TableName),
		Key:            map[string]types.AttributeValue{"PK": s("MachineRules#" + machineA), "SK": s("Binary#" + writerSHA)},
		ConsistentRead: aws.Bool(true),
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(out.Item) == 0 {
		t.Fatal("the machine rule's row is gone")
	}
	var row machinerules.MachineRuleRow
	if err := attributevalue.UnmarshalMap(out.Item, &row); err != nil {
		t.Fatal(err)
	}
	return row
}

func groupRule(t *testing.T, st *dynamo.Store, group string) (store.Rule, bool) {
	t.Helper()
	p, err := st.ListGroupRules(ctx, group, store.PageRequest{Limit: 100})
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range p.Items {
		if r.RuleType == store.RuleTypeBinary && r.Identifier == writerSHA {
			return r, true
		}
	}
	return store.Rule{}, false
}

func TestWriter_UpdateRule_GlobalDescriptionAndCELInOneWrite(t *testing.T) {
	st := newStore(t)
	global := store.RuleTarget{Kind: store.TargetGlobal}
	key := "Binary#" + writerSHA
	expr := "args.exists(a, a == '--force') ? BLOCKLIST : ALLOWLIST"
	other := "args.exists(a, a in ['remove', '-R']) ? BLOCKLIST : ALLOWLIST"
	if err := st.AddRule(ctx, writerActor, global, store.NewRule{RuleType: store.RuleTypeBinary, Identifier: writerSHA, Policy: store.PolicyAllowlist,
		CustomMessage: "Approved", CustomURL: "https://help.example.com/approved", EventDetailButtonLabel: "Ask IT", NotificationAppName: "Lab Tool",
		Description: "lab tool"}); err != nil {
		t.Fatal(err)
	}
	if err := st.SetRuleCollection(ctx, writerActor, global, store.RuleTypeBinary, writerSHA, true); err != nil {
		t.Fatal(err)
	}
	kept := func(what string, r store.Rule) {
		t.Helper()
		if r.CustomMessage != "Approved" || r.CustomURL != "https://help.example.com/approved" || r.EventDetailButtonLabel != "Ask IT" ||
			r.NotificationAppName != "Lab Tool" || !r.CollectAllowedEvents || r.State != store.RuleStateInForce {
			t.Errorf("after %s %+v; want the messages, URL, label, app name and collection kept, in force", what, r)
		}
		if !slices.Contains(collectionIndex(t, "Global"), key) {
			t.Errorf("after %s the collection index's Global set %v lacks %s", what, collectionIndex(t, "Global"), key)
		}
	}

	// A description.
	if err := st.UpdateRule(ctx, writerActor, global, store.RuleTypeBinary, writerSHA, withString(t, store.RuleChange{}, "Description", "lab tool, approved")); err != nil {
		t.Fatal(err)
	}
	r := mustFindRule(t, st, global)
	if r.Description != "lab tool, approved" || r.Policy != store.PolicyAllowlist {
		t.Errorf("after a description update %+v; want ALLOWLIST with the new description", r)
	}
	kept("a description update", r)
	lastUpdate(t, st, 3, "global", "BINARY rule "+writerSHA+" ALLOWLIST, description changed")
	if f := newestFeedRule(t); f.Policy != rtypes.RulePolicyAllowlist || f.CustomMessage != "Approved" {
		t.Errorf("the feed's newest row for the rule %+v; want the rule as rewritten (ALLOWLIST, its message)", f)
	}

	// To CEL.
	change := withString(t, store.RuleChange{Policy: ptr(store.PolicyCEL)}, "CELExpr", expr)
	if err := st.UpdateRule(ctx, writerActor, global, store.RuleTypeBinary, writerSHA, change); err != nil {
		t.Fatal(err)
	}
	r = mustFindRule(t, st, global)
	if r.Policy != store.PolicyCEL || r.CELExpr != expr || r.Description != "lab tool, approved" {
		t.Errorf("after a change to CEL %+v; want CEL with the expression and the description kept", r)
	}
	kept("a change to CEL", r)
	if _, ok := findRule(t, st, global, store.RuleFilter{Policy: store.PolicyCEL}); !ok {
		t.Error("the rule is not listed under CEL: the policy index did not follow")
	}
	lastUpdate(t, st, 4, "global", "BINARY rule "+writerSHA+" CEL, policy was ALLOWLIST, CEL expression changed")
	if f := newestFeedRule(t); f.Policy != rtypes.RulePolicyCEL || f.CELExpr != expr || f.CustomMessage != "Approved" {
		t.Errorf("the feed's newest row for the rule %+v; want the CEL rule with its expression and message", f)
	}

	// A new expression.
	if err := st.UpdateRule(ctx, writerActor, global, store.RuleTypeBinary, writerSHA, withString(t, store.RuleChange{}, "CELExpr", other)); err != nil {
		t.Fatal(err)
	}
	if r = mustFindRule(t, st, global); r.Policy != store.PolicyCEL || r.CELExpr != other {
		t.Errorf("after a new expression %+v", r)
	}
	kept("a new expression", r)
	lastUpdate(t, st, 5, "global", "BINARY rule "+writerSHA+" CEL, CEL expression changed")
	if f := newestFeedRule(t); f.CELExpr != other {
		t.Errorf("the feed's newest row for the rule has the expression %q, want %q", f.CELExpr, other)
	}

	// Unchanged.
	if err := st.UpdateRule(ctx, writerActor, global, store.RuleTypeBinary, writerSHA, withString(t, store.RuleChange{}, "Description", "lab tool, approved")); !errors.Is(err, store.ErrNothingToChange) {
		t.Errorf("the stored description again: %v, want ErrNothingToChange", err)
	}
	if n := len(auditTrail(t, st)); n != 5 {
		t.Errorf("%d audit entries, want 5", n)
	}

	// Removed since: not brought back.
	if err := st.RemoveRule(ctx, writerActor, global, store.RuleTypeBinary, writerSHA); err != nil {
		t.Fatal(err)
	}
	if err := st.UpdateRule(ctx, writerActor, global, store.RuleTypeBinary, writerSHA, withString(t, store.RuleChange{}, "Description", "back")); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("a description for a removed rule: %v, want ErrNotFound", err)
	}
	if r, ok := findRule(t, st, global, store.RuleFilter{}); ok {
		t.Errorf("a removed rule was written again: %+v", r)
	}
	if n := len(auditTrail(t, st)); n != 6 {
		t.Errorf("%d audit entries, want 6 (the rule.remove the last)", n)
	}
}

func TestWriter_UpdateRule_MachineDescriptionAndCELInOneWrite(t *testing.T) {
	st := newStore(t)
	machine := store.RuleTarget{Kind: store.TargetMachine, MachineID: machineA}
	target := "machine:" + machineA
	key := "Binary#" + writerSHA
	expr := "args.exists(a, a == '--force') ? BLOCKLIST : ALLOWLIST"
	expires := time.Unix(time.Now().Add(2*time.Hour).Unix(), 0).UTC()
	if err := st.AddRule(ctx, writerActor, machine, store.NewRule{RuleType: store.RuleTypeBinary, Identifier: writerSHA, Policy: store.PolicyAllowlist,
		CustomMessage: "One Mac", Description: "lab week", ExpiresAt: expires}); err != nil {
		t.Fatal(err)
	}
	if err := st.SetRuleCollection(ctx, writerActor, machine, store.RuleTypeBinary, writerSHA, true); err != nil {
		t.Fatal(err)
	}
	inForce := func(what string) machinerules.MachineRuleRow {
		t.Helper()
		row := rawMachineRule(t)
		if row.DeleteOnNextSync || row.Policy == rtypes.RulePolicyRemove || row.ExpiresAfter != expires.Unix() || !row.CollectAllowedEvents || row.CustomMessage != "One Mac" {
			t.Errorf("after %s the row %+v; want it in force (no DeleteOnNextSync, not REMOVE), expiring at %s, collecting, with its message", what, row, expires)
		}
		if !slices.Contains(collectionIndex(t, "Machine#"+machineA), key) {
			t.Errorf("after %s the collection index lacks %s", what, key)
		}
		return row
	}

	if err := st.UpdateRule(ctx, writerActor, machine, store.RuleTypeBinary, writerSHA, withString(t, store.RuleChange{}, "Description", "lab fortnight")); err != nil {
		t.Fatal(err)
	}
	if row := inForce("a description update"); row.Description != "lab fortnight" || row.Policy != rtypes.RulePolicyAllowlist {
		t.Errorf("after a description update %+v; want ALLOWLIST with the new description", row)
	}
	if r := mustFindRule(t, st, machine); r.State != store.RuleStateInForce || r.Description != "lab fortnight" {
		t.Errorf("read back as %+v; want in force with the new description", r)
	}
	lastUpdate(t, st, 3, target, "BINARY rule "+writerSHA+" ALLOWLIST, description changed")

	change := withString(t, store.RuleChange{Policy: ptr(store.PolicyCEL)}, "CELExpr", expr)
	if err := st.UpdateRule(ctx, writerActor, machine, store.RuleTypeBinary, writerSHA, change); err != nil {
		t.Fatal(err)
	}
	if row := inForce("a change to CEL"); row.Policy != rtypes.RulePolicyCEL || row.CELExpr != expr || row.Description != "lab fortnight" {
		t.Errorf("after a change to CEL %+v; want CEL with the expression and the description kept", row)
	}
	lastUpdate(t, st, 4, target, "BINARY rule "+writerSHA+" CEL, policy was ALLOWLIST, CEL expression changed")

	// Being removed: refused, and the row stays marked for removal.
	if err := st.RemoveRule(ctx, writerActor, machine, store.RuleTypeBinary, writerSHA); err != nil {
		t.Fatal(err)
	}
	if err := st.UpdateRule(ctx, writerActor, machine, store.RuleTypeBinary, writerSHA, withString(t, store.RuleChange{}, "Description", "back")); !errors.Is(err, store.ErrInvalidArgument) && !errors.Is(err, store.ErrNotFound) {
		t.Errorf("a description for a rule being removed: %v, want it refused (ErrInvalidArgument or ErrNotFound)", err)
	}
	if row := rawMachineRule(t); !row.DeleteOnNextSync && row.Policy != rtypes.RulePolicyRemove {
		t.Errorf("the rule being removed was brought back: %+v", row)
	}
	if n := len(auditTrail(t, st)); n != 5 {
		t.Errorf("%d audit entries, want 5 (the rule.remove the last)", n)
	}
}

func TestWriter_UpdateRule_GroupRuleInOneWrite(t *testing.T) {
	st := newStore(t)
	if _, err := st.CreateGroup(ctx, writerActor, "editors", "", true); err != nil {
		t.Fatal(err)
	}
	editors := store.RuleTarget{Kind: store.TargetGroup, Group: "editors"}
	key := "Binary#" + writerSHA
	expr := "args.exists(a, a == '--force') ? BLOCKLIST : ALLOWLIST"
	if err := st.AddRule(ctx, writerActor, editors, store.NewRule{RuleType: store.RuleTypeBinary, Identifier: writerSHA, Policy: store.PolicyAllowlist,
		CustomMessage: "Team msg", CustomURL: "https://help.example.com/team", Description: "team tool"}); err != nil {
		t.Fatal(err)
	}
	if err := st.SetRuleCollection(ctx, writerActor, editors, store.RuleTypeBinary, writerSHA, true); err != nil {
		t.Fatal(err)
	}
	version := rulesVersionOf(t, "editors")
	bumped := func(what string) {
		t.Helper()
		got := rulesVersionOf(t, "editors")
		if got <= version {
			t.Errorf("after %s editors' RulesVersion is %d, was %d: member Macs would not download the change", what, got, version)
		}
		version = got
	}
	collecting := func(what string, want bool) {
		t.Helper()
		r, ok := groupRule(t, st, "editors")
		if !ok {
			t.Fatalf("after %s editors has no rule %s", what, writerSHA)
		}
		if r.CollectAllowedEvents != want || slices.Contains(collectionIndex(t, "Group#editors"), key) != want {
			t.Errorf("after %s the rule collects %v and the index Group#editors is %v; want collecting %v in both", what, r.CollectAllowedEvents, collectionIndex(t, "Group#editors"), want)
		}
	}

	if err := st.UpdateRule(ctx, writerActor, editors, store.RuleTypeBinary, writerSHA, store.RuleChange{CustomMessage: ptr("Team approved")}); err != nil {
		t.Fatal(err)
	}
	if r, _ := groupRule(t, st, "editors"); r.CustomMessage != "Team approved" || r.CustomURL != "https://help.example.com/team" || r.Description != "team tool" || r.Policy != store.PolicyAllowlist {
		t.Errorf("after a message update %+v; want the new message with the rest kept", r)
	}
	collecting("a message update", true)
	bumped("a message update")
	lastUpdate(t, st, 4, "group:editors", "BINARY rule "+writerSHA+" ALLOWLIST, rule options changed")

	if err := st.UpdateRule(ctx, writerActor, editors, store.RuleTypeBinary, writerSHA, withString(t, store.RuleChange{}, "Description", "team tools")); err != nil {
		t.Fatal(err)
	}
	if r, _ := groupRule(t, st, "editors"); r.Description != "team tools" || r.CustomMessage != "Team approved" || r.Policy != store.PolicyAllowlist {
		t.Errorf("after a description update %+v", r)
	}
	collecting("a description update", true)
	bumped("a description update")
	lastUpdate(t, st, 5, "group:editors", "BINARY rule "+writerSHA+" ALLOWLIST, description changed")

	// A policy that cannot collect: Rudolph flags only allowing group rules.
	if err := st.UpdateRule(ctx, writerActor, editors, store.RuleTypeBinary, writerSHA, store.RuleChange{Policy: ptr(store.PolicyBlocklist)}); err != nil {
		t.Fatal(err)
	}
	if r, _ := groupRule(t, st, "editors"); r.Policy != store.PolicyBlocklist || r.Description != "team tools" || r.CustomMessage != "Team approved" {
		t.Errorf("after a policy update %+v", r)
	}
	collecting("a change to BLOCKLIST", false)
	bumped("a change to BLOCKLIST")
	lastUpdate(t, st, 6, "group:editors", "BINARY rule "+writerSHA+" BLOCKLIST, policy was ALLOWLIST, collect allowed events false")

	change := withString(t, store.RuleChange{Policy: ptr(store.PolicyCEL)}, "CELExpr", expr)
	if err := st.UpdateRule(ctx, writerActor, editors, store.RuleTypeBinary, writerSHA, change); err != nil {
		t.Fatal(err)
	}
	if r, _ := groupRule(t, st, "editors"); r.Policy != store.PolicyCEL || r.CELExpr != expr || r.Description != "team tools" || r.CustomMessage != "Team approved" {
		t.Errorf("after a change to CEL %+v", r)
	}
	bumped("a change to CEL")
	lastUpdate(t, st, 7, "group:editors", "BINARY rule "+writerSHA+" CEL, policy was BLOCKLIST, CEL expression changed")

	// The Macs in no group.
	ungrouped := store.RuleTarget{Kind: store.TargetGroup, Group: store.UngroupedGroup}
	if err := st.AddRule(ctx, writerActor, ungrouped, store.NewRule{RuleType: store.RuleTypeBinary, Identifier: writerSHA, Policy: store.PolicyAllowlistCompiler}); err != nil {
		t.Fatal(err)
	}
	if err := st.UpdateRule(ctx, writerActor, ungrouped, store.RuleTypeBinary, writerSHA, withString(t, store.RuleChange{}, "Description", "compilers")); err != nil {
		t.Fatal(err)
	}
	if r, ok := groupRule(t, st, store.UngroupedGroup); !ok || r.Description != "compilers" || r.Policy != store.PolicyAllowlistCompiler {
		t.Errorf("the ungrouped rule after a description update %+v (found %v)", r, ok)
	}
	lastUpdate(t, st, 9, "ungrouped", "BINARY rule "+writerSHA+" ALLOWLIST_COMPILER, description changed")

	// Removed since: not brought back.
	if err := st.RemoveRule(ctx, writerActor, editors, store.RuleTypeBinary, writerSHA); err != nil {
		t.Fatal(err)
	}
	if err := st.UpdateRule(ctx, writerActor, editors, store.RuleTypeBinary, writerSHA, withString(t, store.RuleChange{}, "Description", "back")); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("a description for a removed group rule: %v, want ErrNotFound", err)
	}
	if r, ok := groupRule(t, st, "editors"); ok {
		t.Errorf("a removed group rule was written again: %+v", r)
	}
	if n := len(auditTrail(t, st)); n != 10 {
		t.Errorf("%d audit entries, want 10 (the rule.remove the last)", n)
	}
}

// setUpCollectingGroupRule adds an ALLOWLIST rule for writerSHA to a new group "editors" and turns collection on.
func setUpCollectingGroupRule(t *testing.T) (*dynamo.Store, store.RuleTarget) {
	t.Helper()
	st := newStore(t)
	if _, err := st.CreateGroup(ctx, writerActor, "editors", "", true); err != nil {
		t.Fatal(err)
	}
	editors := store.RuleTarget{Kind: store.TargetGroup, Group: "editors"}
	if err := st.AddRule(ctx, writerActor, editors, store.NewRule{RuleType: store.RuleTypeBinary, Identifier: writerSHA, Policy: store.PolicyAllowlist,
		CustomMessage: "Team msg", Description: "team tool"}); err != nil {
		t.Fatal(err)
	}
	if err := st.SetRuleCollection(ctx, writerActor, editors, store.RuleTypeBinary, writerSHA, true); err != nil {
		t.Fatal(err)
	}
	return st, editors
}

func TestWriter_UpdateRule_GroupRuleEditIsOneTransaction(t *testing.T) {
	st, editors := setUpCollectingGroupRule(t)
	key := "Binary#" + writerSHA
	entries := len(auditTrail(t, st))
	oneTransaction := func(what string, change store.RuleChange, collecting bool, summary string) {
		t.Helper()
		version := rulesVersionOf(t, "editors")
		ddblocal.ResetCounts()
		if err := st.UpdateRule(ctx, writerActor, editors, store.RuleTypeBinary, writerSHA, change); err != nil {
			t.Fatalf("%s: %v", what, err)
		}
		c := ddblocal.Counts()
		// The one PutItem is the audit entry.
		if c["TransactWriteItems"] != 1 || c["UpdateItem"] != 0 || c["DeleteItem"] != 0 || c["BatchWriteItem"] != 0 || c["PutItem"] != 1 {
			t.Errorf("%s made %v; want one TransactWriteItems call for the rule (no separate collection write) and the audit PutItem", what, c)
		}
		if got := rulesVersionOf(t, "editors"); got <= version {
			t.Errorf("after %s editors' RulesVersion is %d, was %d", what, got, version)
		}
		r, ok := groupRule(t, st, "editors")
		if !ok {
			t.Fatalf("after %s editors has no rule %s", what, writerSHA)
		}
		if r.CollectAllowedEvents != collecting || slices.Contains(collectionIndex(t, "Group#editors"), key) != collecting {
			t.Errorf("after %s the rule collects %v and the index Group#editors is %v; want collecting %v in both", what, r.CollectAllowedEvents, collectionIndex(t, "Group#editors"), collecting)
		}
		entries++
		lastUpdate(t, st, entries, "group:editors", summary)
	}

	oneTransaction("a message update", store.RuleChange{CustomMessage: ptr("Team approved")}, true,
		"BINARY rule "+writerSHA+" ALLOWLIST, rule options changed")
	oneTransaction("a change to ALLOWLIST_COMPILER", store.RuleChange{Policy: ptr(store.PolicyAllowlistCompiler)}, true,
		"BINARY rule "+writerSHA+" ALLOWLIST_COMPILER, policy was ALLOWLIST")
	oneTransaction("a description update", withString(t, store.RuleChange{}, "Description", "team tools"), true,
		"BINARY rule "+writerSHA+" ALLOWLIST_COMPILER, description changed")
	oneTransaction("a change to BLOCKLIST", store.RuleChange{Policy: ptr(store.PolicyBlocklist)}, false,
		"BINARY rule "+writerSHA+" BLOCKLIST, policy was ALLOWLIST_COMPILER, collect allowed events false")
	if r, _ := groupRule(t, st, "editors"); r.CustomMessage != "Team approved" || r.Description != "team tools" {
		t.Errorf("after the edits the rule is %+v; want the message and description kept", r)
	}
}

func TestWriter_UpdateRule_GroupRuleCollectingMovedToCELIsOneTransaction(t *testing.T) {
	st, editors := setUpCollectingGroupRule(t)
	expr := "args.exists(a, a == '--force') ? BLOCKLIST : ALLOWLIST"
	entries := len(auditTrail(t, st))
	ddblocal.ResetCounts()
	if err := st.UpdateRule(ctx, writerActor, editors, store.RuleTypeBinary, writerSHA, withString(t, store.RuleChange{Policy: ptr(store.PolicyCEL)}, "CELExpr", expr)); err != nil {
		t.Fatal(err)
	}
	if c := ddblocal.Counts(); c["TransactWriteItems"] != 1 || c["UpdateItem"] != 0 {
		t.Errorf("a change to CEL made %v; want one TransactWriteItems call", c)
	}
	if r, _ := groupRule(t, st, "editors"); r.Policy != store.PolicyCEL || r.CollectAllowedEvents || slices.Contains(collectionIndex(t, "Group#editors"), "Binary#"+writerSHA) {
		t.Errorf("after a change to CEL the rule is %+v and the index Group#editors %v; want CEL and not collecting in either", r, collectionIndex(t, "Group#editors"))
	}
	lastUpdate(t, st, entries+1, "group:editors", "BINARY rule "+writerSHA+" CEL, policy was ALLOWLIST, CEL expression changed, collect allowed events false")
}

// The rule is removed after UpdateRule and Rudolph have read it and before the write's transaction runs. Only a write
// conditional on the rule existing refuses it there.
func TestWriter_UpdateRule_GroupRuleRemovedDuringTheEditIsNotRecreated(t *testing.T) {
	st, editors := setUpCollectingGroupRule(t)
	entries := len(auditTrail(t, st))
	version := rulesVersionOf(t, "editors")
	pause := ddblocal.PauseFirst(t, func(c *ddblocal.Call) bool {
		return c.Op == "TransactWriteItems" && strings.Contains(c.InputJSON(), "GroupRules#editors")
	})
	done := make(chan error, 1)
	go func() {
		done <- st.UpdateRule(ctx, writerActor, editors, store.RuleTypeBinary, writerSHA, store.RuleChange{CustomMessage: ptr("meanwhile")})
	}()
	select {
	case <-pause.Reached:
	case err := <-done:
		t.Fatalf("UpdateRule returned %v before writing the rule", err)
	case <-time.After(30 * time.Second):
		t.Fatal("UpdateRule made no transaction")
	}
	if _, err := ddblocal.Raw(t).DeleteItem(context.Background(), &awsdynamodb.DeleteItemInput{
		TableName: aws.String(ddblocal.TableName),
		Key: map[string]types.AttributeValue{
			"PK": &types.AttributeValueMemberS{Value: "GroupRules#editors"}, "SK": &types.AttributeValueMemberS{Value: "Binary#" + writerSHA},
		},
	}); err != nil {
		t.Fatal(err)
	}
	pause.Release()
	var err error
	select {
	case err = <-done:
	case <-time.After(30 * time.Second):
		t.Fatal("UpdateRule did not return")
	}
	if !errors.Is(err, store.ErrNotFound) {
		t.Errorf("an edit of a group rule removed during it: %v, want ErrNotFound", err)
	}
	if r, ok := groupRule(t, st, "editors"); ok {
		t.Errorf("the edit wrote the removed group rule again: %+v", r)
	}
	if got := rulesVersionOf(t, "editors"); got != version {
		t.Errorf("a refused edit moved editors' RulesVersion from %d to %d", version, got)
	}
	if n := len(auditTrail(t, st)); n != entries {
		t.Errorf("%d audit entries after a refused edit, want %d: nothing is recorded", n, entries)
	}
}
