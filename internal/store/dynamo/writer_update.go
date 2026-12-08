package dynamo

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"time"

	rudolphdynamodb "github.com/airbnb/rudolph/pkg/dynamodb"
	"github.com/airbnb/rudolph/pkg/model/globalrules"
	"github.com/airbnb/rudolph/pkg/model/machinerules"
	"github.com/airbnb/rudolph/pkg/model/rules"
	"github.com/airbnb/rudolph/pkg/types"
	"github.com/aws/aws-sdk-go-v2/feature/dynamodb/attributevalue"

	"github.com/turquoise-turtle/rudolph-web/internal/store"
	"github.com/turquoise-turtle/rudolph-web/internal/store/rudolphrules"
)

// GetRule implements store.Writer. The read is strongly consistent: the edit
// form compares it with what the page showed, and a change made a moment ago
// must not be missed.
func (s *Store) GetRule(ctx context.Context, target store.RuleTarget, ruleType store.RuleType, identifier string) (store.Rule, error) {
	ex, err := rudolphrules.CheckExisting(target, ruleType, identifier)
	if err != nil {
		return store.Rule{}, err
	}
	c, err := s.rudolph(ctx)
	if err != nil {
		return store.Rule{}, err
	}
	key := rudolphdynamodb.PrimaryKey{PartitionKey: globalrules.Partition, SortKey: ex.SortKey}
	switch ex.Target.Kind {
	case store.TargetMachine:
		id, err := s.storedMachineID(c, ex.Target.MachineID)
		if err != nil {
			return store.Rule{}, err
		}
		key.PartitionKey = machinerules.MachineRulesPK(id)
	case store.TargetGroup:
		key.PartitionKey = "GroupRules#" + ex.Target.Group
	}
	out, err := c.GetItem(key, true)
	if err != nil {
		return store.Rule{}, fmt.Errorf("dynamo: reading the rule: %w", err)
	}
	if len(out.Item) == 0 {
		return store.Rule{}, store.ErrNotFound
	}
	return decodeStoredRule(out.Item, s.now())
}

// UpdateRule implements store.Writer, as rudolph rule update does (Rudolph's
// internal/cli/rule/rule-update.go): a policy change alone goes through
// Rudolph's policy update, and anything else writes the row again with
// Rudolph's conditional replace, which keeps the row's other attributes and
// does not bring back a rule removed meanwhile.
func (s *Store) UpdateRule(ctx context.Context, actor store.Actor, target store.RuleTarget, ruleType store.RuleType, identifier string, change store.RuleChange) error {
	u, err := rudolphrules.CheckUpdate(actor, target, ruleType, identifier, change)
	if err != nil {
		return err
	}
	now := s.writeClock.Now()
	if e := u.Change.ExpiresAt; e != nil && !e.IsZero() && !e.After(now) {
		return store.Invalid("the expiry %s is not in the future", rudolphrules.ExpiryText(*e))
	}
	c, err := s.rudolph(ctx)
	if err != nil {
		return err
	}
	var summary string
	if u.Target.Kind == store.TargetMachine {
		if u.Target.MachineID, err = s.storedMachineID(c, u.Target.MachineID); err != nil {
			return err
		}
		summary, err = s.updateMachineRule(c, u, identifier, now)
	} else {
		summary, err = s.updateGlobalRule(c, u, identifier)
	}
	if err != nil {
		return err
	}
	return s.record(ctx, c, u.Actor, store.ActionRuleUpdate, u.Target.AuditTarget(), summary)
}

func (s *Store) updateGlobalRule(c RudolphClient, u rudolphrules.Update, identifier string) (string, error) {
	// Strongly consistent: the row may be written again whole, and a change
	// made a moment ago must not be undone by an older copy.
	out, err := c.GetItem(rudolphdynamodb.PrimaryKey{PartitionKey: globalrules.Partition, SortKey: u.SortKey}, true)
	if err != nil {
		return "", fmt.Errorf("dynamo: reading the global rule: %w", err)
	}
	if len(out.Item) == 0 {
		return "", store.ErrNotFound
	}
	var row globalrules.GlobalRuleRow
	if err := attributevalue.UnmarshalMap(out.Item, &row); err != nil {
		return "", fmt.Errorf("dynamo: reading the global rule: %w", err)
	}
	// Rows written by the original Rudolph carry the identifier as SHA256.
	row.Identifier = cmp.Or(row.Identifier, row.SHA256)
	applied := rudolphrules.Apply(storedFields(row.SantaRule, 0), u.Change)
	if applied.Changes == "" {
		return "", store.ErrNothingToChange
	}
	updated, err := updatedRule(row.SantaRule, applied, u.Policy)
	if err != nil {
		return "", err
	}
	if applied.Rewrite {
		row.SantaRule = updated
		err = globalrules.ReplaceGlobalRule(s.writeClock, c, row)
		if errors.Is(err, globalrules.ErrRuleGone) {
			return "", store.ErrNotFound
		}
	} else {
		err = globalrules.UpdateGlobalRule(s.writeClock, c, identifier, u.RuleType, updated.Policy)
	}
	if err != nil {
		return "", fmt.Errorf("dynamo: updating the global rule: %w", err)
	}
	return rudolphrules.Summary(updated.RuleType, updated.Identifier, updated.Policy, applied.Changes), nil
}

func (s *Store) updateMachineRule(c RudolphClient, u rudolphrules.Update, identifier string, now time.Time) (string, error) {
	row, err := machinerules.GetMachineRuleConsistently(c, u.Target.MachineID, u.SortKey)
	if err != nil {
		return "", fmt.Errorf("dynamo: reading the machine rule: %w", err)
	}
	if row == nil {
		return "", store.ErrNotFound
	}
	row.Identifier = cmp.Or(row.Identifier, row.SHA256)
	// As the CLI: an update cannot bring back a rule that has expired and
	// that DynamoDB has not deleted yet, or one the Mac is told to drop.
	if row.ExpiresAfter != 0 && row.ExpiresAfter <= now.Unix() {
		typeName, _ := row.RuleType.MarshalText()
		return "", rudolphrules.RuleExpired(store.RuleType(typeName), row.Identifier, time.Unix(row.ExpiresAfter, 0))
	}
	if row.DeleteOnNextSync || row.Policy == types.RulePolicyRemove {
		return "", rudolphrules.RuleBeingRemoved()
	}
	applied := rudolphrules.Apply(storedFields(row.SantaRule, row.ExpiresAfter), u.Change)
	if applied.Changes == "" {
		return "", store.ErrNothingToChange
	}
	updated, err := updatedRule(row.SantaRule, applied, u.Policy)
	if err != nil {
		return "", err
	}
	if applied.Rewrite {
		row.SantaRule = updated
		row.ExpiresAfter = 0
		if e := applied.Fields.ExpiresAt; !e.IsZero() {
			row.ExpiresAfter = e.Unix()
		}
		err = machinerules.ReplaceMachineRule(c, *row)
		if errors.Is(err, machinerules.ErrRuleChangedOrGone) {
			return "", store.ErrNotFound
		}
	} else {
		err = machinerules.UpdateMachineRulePolicyUnlessExpired(c, now, u.Target.MachineID, identifier, u.RuleType, updated.Policy)
		if errors.Is(err, machinerules.ErrRuleExpiredOrGone) {
			return "", store.ErrNotFound
		}
	}
	if err != nil {
		return "", fmt.Errorf("dynamo: updating the machine rule: %w", err)
	}
	return rudolphrules.Summary(updated.RuleType, updated.Identifier, updated.Policy, applied.Changes), nil
}

// storedFields are the fields of a stored row an update can change;
// expiresAfter is a machine rule's ExpiresAfter, 0 for none.
func storedFields(rule rules.SantaRule, expiresAfter int64) rudolphrules.RuleFields {
	policy, err := rule.Policy.MarshalText()
	if err != nil {
		// A policy this Rudolph does not name still differs from any it can be updated to.
		policy = []byte(fmt.Sprint(rule.Policy))
	}
	f := rudolphrules.RuleFields{
		Policy: store.Policy(policy), CustomMessage: rule.CustomMessage, CustomURL: rule.CustomURL,
		EventDetailButtonLabel: rule.EventDetailButtonLabel, NotificationAppName: rule.NotificationAppName,
		CELExpr: rule.CELExpr,
	}
	if expiresAfter != 0 {
		f.ExpiresAt = time.Unix(expiresAfter, 0).UTC()
	}
	return f
}

// updatedRule is the stored rule with the applied fields, checked as Rudolph
// checks a rule it writes, so a refusal names the field instead of failing
// the write.
func updatedRule(rule rules.SantaRule, applied rudolphrules.Applied, policy types.Policy) (rules.SantaRule, error) {
	if applied.PolicyChanged {
		rule.Policy = policy
	}
	f := applied.Fields
	rule.CustomMessage, rule.CustomURL, rule.CELExpr = f.CustomMessage, f.CustomURL, f.CELExpr
	rule.EventDetailButtonLabel, rule.NotificationAppName = f.EventDetailButtonLabel, f.NotificationAppName
	if err := rudolphrules.CheckFieldSizes(f); err != nil {
		return rules.SantaRule{}, err
	}
	if err := rules.ValidatePolicy(rule); err != nil {
		return rules.SantaRule{}, store.Invalid("%v", err)
	}
	if applied.Rewrite && !rules.ValidIdentifier(rule.RuleType, rule.Identifier) {
		return rules.SantaRule{}, store.Invalid("the rule's identifier %q is not one Rudolph accepts now; remove the rule and add it again", rule.Identifier)
	}
	return rule, nil
}
