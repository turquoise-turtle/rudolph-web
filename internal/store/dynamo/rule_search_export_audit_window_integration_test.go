//go:build integration

package dynamo_test

// The DynamoDB reads behind three owner-approved features, against DynamoDB Local with the web contract fixture:
//
//   - FindRules: the global rules, or one Mac's machine rules, with an identifier, by point reads only: one GetItem for
//     a type, at most one per rule type without one; never a Query or a Scan. No rule is an empty result, not an error.
//   - ExportGlobalRules(ctx, max): every global rule, in sort key order (the order of `rudolph rules export`), read with
//     paged Queries of the GlobalRules partition; more than max rules is store.ErrTooManyRules, after reading at most
//     max+1 rules. The web view passes 10,000; the tests a small cap.
//   - ListAuditPage with store.AuditFilter: the signed cursor is bound to the window (Days), so a 30-day cursor cannot
//     page the 90-day window; a window outside 1 to 90 days is store.ErrInvalidArgument.
//
// None of these needs an IAM change: the web role already has GetItem and Query on the table.

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awsdynamodb "github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"

	"github.com/turquoise-turtle/rudolph-web/internal/store"
	"github.com/turquoise-turtle/rudolph-web/internal/testutil/ddblocal"
)

var globalTarget = store.RuleTarget{Kind: store.TargetGlobal}

// pointReadsOnly checks that the calls since the last ResetCounts were between min and max GetItem calls and nothing
// else.
func pointReadsOnly(t *testing.T, min, max int) {
	t.Helper()
	counts := ddblocal.Counts()
	for op, c := range counts {
		if op != "GetItem" && c > 0 {
			t.Errorf("%d %s calls; a search may only GetItem (counts %v)", c, op, counts)
		}
	}
	if n := counts["GetItem"]; n < min || n > max {
		t.Errorf("%d GetItem calls, want %d to %d (counts %v)", n, min, max, counts)
	}
}

func TestFindRules_GlobalOneType(t *testing.T) {
	s := newStore(t)
	id := strings.Repeat("0", 63) + "1"
	got, err := s.FindRules(ctx, globalTarget, store.RuleTypeBinary, id)
	if err != nil {
		t.Fatal(err)
	}
	pointReadsOnly(t, 1, 1)
	if len(got) != 1 {
		t.Fatalf("got %+v, want the one binary rule", got)
	}
	r := got[0]
	if r.RuleType != store.RuleTypeBinary || r.Identifier != id || r.Policy != store.PolicyBlocklist ||
		r.CustomMessage != "Blocked" || r.EventDetailButtonLabel != "Get help" {
		t.Errorf("got %+v", r)
	}
}

func TestFindRules_GlobalEveryType(t *testing.T) {
	s := newStore(t)
	got, err := s.FindRules(ctx, globalTarget, "", "EQHXZ8M8AV")
	if err != nil {
		t.Fatal(err)
	}
	pointReadsOnly(t, 1, len(store.RuleTypes))
	if len(got) != 1 || got[0].RuleType != store.RuleTypeTeamID || got[0].Policy != store.PolicyAllowlist {
		t.Errorf("got %+v, want the team ID rule", got)
	}

	ddblocal.ResetCounts()
	got, err = s.FindRules(ctx, globalTarget, "", strings.Repeat("0", 63)+"2")
	if err != nil {
		t.Fatal(err)
	}
	pointReadsOnly(t, 1, len(store.RuleTypes))
	if len(got) != 1 || got[0].NotificationAppName != "Tool" {
		t.Errorf("got %+v, want the binary rule with its notification app name", got)
	}
}

func TestFindRules_NoneIsEmpty(t *testing.T) {
	s := newStore(t)
	got, err := s.FindRules(ctx, globalTarget, "", strings.Repeat("0", 62)+"ff")
	if err != nil || len(got) != 0 {
		t.Errorf("got %+v, %v; want nothing and no error", got, err)
	}
	pointReadsOnly(t, 1, len(store.RuleTypes))
}

func TestFindRules_MachineRules(t *testing.T) {
	s := newStore(t)
	target := store.RuleTarget{Kind: store.TargetMachine, MachineID: machineA}
	got, err := s.FindRules(ctx, target, store.RuleTypeBinary, strings.Repeat("0", 63)+"1")
	if err != nil {
		t.Fatal(err)
	}
	pointReadsOnly(t, 1, 1)
	if len(got) != 1 || got[0].State != store.RuleStateRemoving || got[0].EventDetailButtonLabel != "Get help" {
		t.Errorf("got %+v, want the machine rule being removed", got)
	}
	// Another Mac's rules are not this Mac's.
	ddblocal.ResetCounts()
	got, err = s.FindRules(ctx, store.RuleTarget{Kind: store.TargetMachine, MachineID: machineB}, store.RuleTypeBinary, strings.Repeat("0", 63)+"1")
	if err != nil || len(got) != 0 {
		t.Errorf("machine B: got %+v, %v; want nothing", got, err)
	}
}

func TestFindRules_InvalidInput(t *testing.T) {
	s := newStore(t)
	for name, c := range map[string]struct {
		target store.RuleTarget
		typ    store.RuleType
		id     string
	}{
		"no identifier":        {globalTarget, "", ""},
		"no type fits":         {globalTarget, "", "hello"},
		"wrong shape for type": {globalTarget, store.RuleTypeTeamID, strings.Repeat("0", 64)},
		"unknown type":         {globalTarget, store.RuleType("NOPE"), "EQHXZ8M8AV"},
		"invisible character":  {globalTarget, "", "EQHXZ\u200b8M8AV"},
		"group target":         {store.RuleTarget{Kind: store.TargetGroup, Group: "eng"}, store.RuleTypeTeamID, "EQHXZ8M8AV"},
		"machine not a UUID":   {store.RuleTarget{Kind: store.TargetMachine, MachineID: "not-a-uuid"}, store.RuleTypeTeamID, "EQHXZ8M8AV"},
	} {
		ddblocal.ResetCounts()
		if _, err := s.FindRules(ctx, c.target, c.typ, c.id); !errors.Is(err, store.ErrInvalidArgument) {
			t.Errorf("%s: %v, want ErrInvalidArgument", name, err)
		}
		if counts := ddblocal.Counts(); len(counts) != 0 {
			t.Errorf("%s: read DynamoDB for invalid input: %v", name, counts)
		}
	}
}

// globalRuleKeys returns the sort keys of the fixture's global rules, in order.
func globalRuleKeys(t *testing.T) []string {
	t.Helper()
	var keys []string
	for _, it := range loadRows(t) {
		if pk, ok := it["PK"].(*types.AttributeValueMemberS); ok && pk.Value == "GlobalRules" {
			keys = append(keys, it["SK"].(*types.AttributeValueMemberS).Value)
		}
	}
	return keys
}

func ruleSortKey(r store.Rule) string {
	prefix := map[store.RuleType]string{store.RuleTypeBinary: "Binary", store.RuleTypeCertificate: "Cert", store.RuleTypeTeamID: "TeamID",
		store.RuleTypeSigningID: "SigningID", store.RuleTypeCDHash: "CDHash"}[r.RuleType]
	return prefix + "#" + r.Identifier
}

func TestExportGlobalRules_EveryRuleInSortKeyOrder(t *testing.T) {
	s := newStore(t)
	want := globalRuleKeys(t)
	if len(want) < 5 {
		t.Fatalf("only %d global rules in the fixture", len(want))
	}
	limits := limitsUsed(t)
	got, err := s.ExportGlobalRules(ctx, 10000)
	if err != nil {
		t.Fatal(err)
	}
	var keys []string
	for _, r := range got {
		keys = append(keys, ruleSortKey(r))
	}
	// The fixture's rows are listed in sort key order, as DynamoDB returns them.
	if strings.Join(keys, "\n") != strings.Join(want, "\n") {
		t.Errorf("exported\n%s\nwant\n%s", strings.Join(keys, "\n"), strings.Join(want, "\n"))
	}
	counts := ddblocal.Counts()
	if counts["Scan"] != 0 || counts["Query"] < 1 {
		t.Errorf("counts %v: want Queries only", counts)
	}
	for _, l := range *limits {
		if l < 1 || l > 1000 {
			t.Errorf("a Query with Limit %d: every page must be bounded", l)
		}
	}
	for _, r := range got {
		if r.Identifier == strings.Repeat("0", 63)+"1" && (r.CustomMessage != "Blocked" || r.EventDetailButtonLabel != "Get help") {
			t.Errorf("the export lost fields: %+v", r)
		}
	}
}

// Only the GlobalRules partition: the feed, machine rules and group rules are not exported.
func TestExportGlobalRules_QueriesOnlyTheGlobalRules(t *testing.T) {
	s := newStore(t)
	var partitions []string
	ddblocal.AddHook(t, ddblocal.Hook{Before: func(c *ddblocal.Call) *ddblocal.Fault {
		if c.Op == "Query" {
			b, _ := json.Marshal(c.Input["ExpressionAttributeValues"])
			partitions = append(partitions, string(b))
		}
		if c.Op == "Scan" {
			partitions = append(partitions, "Scan")
		}
		return nil
	}})
	if _, err := s.ExportGlobalRules(ctx, 10000); err != nil {
		t.Fatal(err)
	}
	for _, p := range partitions {
		if !strings.Contains(p, `"GlobalRules"`) {
			t.Errorf("a read outside the GlobalRules partition: %s", p)
		}
	}
}

// A small cap: exactly the cap is exported; one more rule is ErrTooManyRules, after reading no more than needed to
// know.
func TestExportGlobalRules_Cap(t *testing.T) {
	s := newStore(t)
	n := len(globalRuleKeys(t))
	if got, err := s.ExportGlobalRules(ctx, n); err != nil || len(got) != n {
		t.Fatalf("cap %d with %d rules: %d rules, %v", n, n, len(got), err)
	}
	var read int
	ddblocal.AddHook(t, ddblocal.Hook{After: func(c *ddblocal.Call) {
		if c.Op == "Query" {
			if v, ok := c.Output["Count"].(json.Number); ok {
				k, _ := v.Int64()
				read += int(k)
			}
		}
	}})
	got, err := s.ExportGlobalRules(ctx, 3)
	if !errors.Is(err, store.ErrTooManyRules) {
		t.Fatalf("cap 3 with %d rules: %d rules, %v; want ErrTooManyRules", n, len(got), err)
	}
	if len(got) != 0 {
		t.Errorf("cap exceeded: %d rules returned with the error, want none", len(got))
	}
	if read > 4 {
		t.Errorf("read %d rules to find more than 3; want at most 4", read)
	}
	for _, max := range []int{0, -1} {
		if _, err := s.ExportGlobalRules(ctx, max); !errors.Is(err, store.ErrInvalidArgument) {
			t.Errorf("max %d: %v, want ErrInvalidArgument", max, err)
		}
	}
}

// A rule with a type or policy Rudolph has no name for cannot be written in the CLI's format: the export says so
// instead of leaving it out or writing a file import refuses.
func TestExportGlobalRules_UnknownTypeOrPolicy(t *testing.T) {
	s := newStore(t)
	item := map[string]types.AttributeValue{
		"PK": &types.AttributeValueMemberS{Value: "GlobalRules"}, "SK": &types.AttributeValueMemberS{Value: "Binary#" + strings.Repeat("0", 63) + "e"},
		"RuleType": &types.AttributeValueMemberN{Value: "1"}, "Policy": &types.AttributeValueMemberN{Value: "42"},
		"Identifier": &types.AttributeValueMemberS{Value: strings.Repeat("0", 63) + "e"},
	}
	if _, err := ddblocal.Raw(t).PutItem(ctx, &awsdynamodb.PutItemInput{TableName: aws.String(ddblocal.TableName), Item: item}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ExportGlobalRules(ctx, 10000); err == nil {
		t.Error("a rule with policy 42 exported without an error")
	}
}

// The audit cursor is bound to its window.
func TestListAuditPage_CursorBoundToTheWindow(t *testing.T) {
	st := newStore(t)
	for i := 0; i < 5; i++ {
		rule := store.NewRule{RuleType: store.RuleTypeBinary, Identifier: fmt.Sprintf("%064x", i+100), Policy: store.PolicyBlocklist}
		if err := st.AddRule(ctx, writerActor, globalTarget, rule); err != nil {
			t.Fatal(err)
		}
	}
	at := time.Now()
	f30 := store.AuditFilter{Since: at.Add(-30 * 24 * time.Hour), Days: 30}
	f90 := store.AuditFilter{Since: at.Add(-90 * 24 * time.Hour), Days: 90}
	p30, err := st.ListAuditPage(ctx, f30, store.PageRequest{Limit: 2})
	if err != nil || p30.NextCursor == "" {
		t.Fatalf("30 days: %+v, %v", p30, err)
	}
	p90, err := st.ListAuditPage(ctx, f90, store.PageRequest{Limit: 2})
	if err != nil || p90.NextCursor == "" {
		t.Fatalf("90 days: %+v, %v", p90, err)
	}
	if _, err := st.ListAuditPage(ctx, f90, store.PageRequest{Limit: 2, Cursor: p30.NextCursor}); !errors.Is(err, store.ErrInvalidCursor) {
		t.Errorf("a 30-day cursor on the 90-day window: %v, want ErrInvalidCursor", err)
	}
	if _, err := st.ListAuditPage(ctx, f30, store.PageRequest{Limit: 2, Cursor: p90.NextCursor}); !errors.Is(err, store.ErrInvalidCursor) {
		t.Errorf("a 90-day cursor on the 30-day window: %v, want ErrInvalidCursor", err)
	}
	if p, err := st.ListAuditPage(ctx, f90, store.PageRequest{Limit: 2, Cursor: p90.NextCursor}); err != nil || len(p.Items) != 2 {
		t.Errorf("the 90-day cursor on its own window: %d entries, %v", len(p.Items), err)
	}
	for _, days := range []int{0, -1, 91, 400} {
		f := store.AuditFilter{Since: at.Add(-time.Duration(days) * 24 * time.Hour), Days: days}
		if _, err := st.ListAuditPage(ctx, f, store.PageRequest{Limit: 2}); !errors.Is(err, store.ErrInvalidArgument) {
			t.Errorf("Days %d: %v, want ErrInvalidArgument", days, err)
		}
	}
}
