package dynamo

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"time"

	rudolphdynamodb "github.com/airbnb/rudolph/pkg/dynamodb"
	"github.com/airbnb/rudolph/pkg/model/globalrules"
	"github.com/airbnb/rudolph/pkg/model/groups"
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

// UpdateRule implements store.Writer. Every edit is one write (owner
// decision, 2026-12-09): a policy change alone goes through Rudolph's policy
// update, as rudolph rule update does (Rudolph's
// internal/cli/rule/rule-update.go), and anything else writes the row again
// whole with Rudolph's conditional replace, which keeps the row's other
// attributes and does not bring back a rule removed meanwhile. A group rule
// has no conditional replace in Rudolph; updateGroupRule says what that
// costs.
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
	// Set when the rule was written but is not as the change meant it; the
	// write is recorded all the same.
	var after error
	switch u.Target.Kind {
	case store.TargetMachine:
		if u.Target.MachineID, err = s.storedMachineID(c, u.Target.MachineID); err != nil {
			return err
		}
		summary, err = s.updateMachineRule(c, u, identifier, now)
	case store.TargetGroup:
		summary, after, err = s.updateGroupRule(c, u)
	default:
		summary, err = s.updateGlobalRule(c, u, identifier)
	}
	if err != nil {
		return err
	}
	if err := s.record(ctx, c, u.Actor, store.ActionRuleUpdate, u.Target.AuditTarget(), summary); err != nil {
		return errors.Join(after, err)
	}
	return after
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
	applied, err := rudolphrules.Apply(storedFields(row.SantaRule, row.Description, 0, row.CollectAllowedEvents), u.Change, false)
	if err != nil {
		return "", err
	}
	if applied.Changes == "" {
		return "", store.ErrNothingToChange
	}
	updated, err := updatedRule(row.SantaRule, applied, u.Policy)
	if err != nil {
		return "", err
	}
	if applied.Rewrite {
		row.SantaRule, row.Description = updated, applied.Fields.Description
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
	applied, err := rudolphrules.Apply(storedFields(row.SantaRule, row.Description, row.ExpiresAfter, row.CollectAllowedEvents), u.Change, false)
	if err != nil {
		return "", err
	}
	if applied.Changes == "" {
		return "", store.ErrNothingToChange
	}
	updated, err := updatedRule(row.SantaRule, applied, u.Policy)
	if err != nil {
		return "", err
	}
	if applied.Rewrite {
		row.SantaRule, row.Description = updated, applied.Fields.Description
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

// updateGroupRule writes a group's rule again whole with Rudolph's
// groups.PutRule, the only write of a group rule that bumps the group's
// RulesVersion, so that member Macs download the change. It returns the
// audit summary and, when the rule was written but is no longer collecting
// against the change's intent, store.ErrCollectionNotKept.
//
// PutRule falls short of the global and machine replaces in two ways, and
// the bump it makes is built from unexported parts of Rudolph (the version
// counter and its condition), so this view cannot assemble a transaction of
// its own without copying Rudolph's storage layout:
//
//   - It writes the row without CollectAllowedEvents and takes the rule out
//     of the collection index. A rule that was collecting and still allows
//     is therefore flagged again with groups.SetCollectAllowedEvents, a
//     second transaction. Between the two the rule's allowed executions are
//     not stored, and if the second fails the rule stays changed and not
//     collecting.
//   - Its put is not conditional on the rule existing. The rule is read
//     immediately before it, and nothing but checks in memory sits between
//     that read and PutRule, but PutRule itself reads the registry, the
//     group's rule keys and the collection index before its transaction. A
//     rule removed in that moment (a few reads, tens of milliseconds) is
//     written again by the edit. Only a conditional replace in Rudolph's
//     groups package can close that.
func (s *Store) updateGroupRule(c RudolphClient, u rudolphrules.Update) (summary string, after, err error) {
	group := u.Target.Group
	row, err := groups.GetRule(c, group, u.SortKey)
	if err != nil {
		return "", nil, fmt.Errorf("dynamo: %w", err)
	}
	if row == nil {
		return "", nil, store.ErrNotFound
	}
	applied, err := rudolphrules.Apply(storedFields(row.SantaRule, row.Description, 0, row.CollectAllowedEvents), u.Change, true)
	if err != nil {
		return "", nil, err
	}
	if applied.Changes == "" {
		return "", nil, store.ErrNothingToChange
	}
	updated, err := updatedRule(row.SantaRule, applied, u.Policy)
	if err != nil {
		return "", nil, err
	}
	if err := groups.ValidateRule(updated); err != nil {
		return "", nil, store.Invalid("%v", err)
	}
	err = groups.PutRule(c, group, updated, applied.Fields.Description)
	switch {
	case err == nil:
	case errors.Is(err, groups.ErrGroupNotFound):
		return "", nil, store.ErrNotFound
	case errors.Is(err, groups.ErrRegistryChanged):
		// Other writers kept moving the registry; nothing was written.
		return "", nil, store.Invalid("the group's rules were being changed at the same time; try again")
	default:
		return "", nil, fmt.Errorf("dynamo: updating the group rule: %w", err)
	}
	changes := applied.Changes
	if applied.Fields.Collecting && !s.collectAgain(c, group, u.SortKey) {
		// The trail says what is stored, in the CLI's words for it.
		changes += ", collect allowed events false"
		after = store.ErrCollectionNotKept
	}
	return rudolphrules.Summary(updated.RuleType, updated.Identifier, updated.Policy, changes), after, nil
}

// collectAgain flags a group rule just written again, and reports whether
// it is collecting. A failed call may still have been applied (a timeout
// after DynamoDB took the write), so the row is read before the edit is
// reported and recorded as having ended collection. When that read fails
// too, the flag is unknown and is reported as off: the page then asks the
// person to look.
func (s *Store) collectAgain(c RudolphClient, group, sortKey string) bool {
	err := groups.SetCollectAllowedEvents(c, group, sortKey, true)
	if err == nil {
		return true
	}
	s.log.Error("group rule changed but not collecting again", "group", group, "rule", sortKey, "err", err)
	row, rerr := groups.GetRule(c, group, sortKey)
	return rerr == nil && row != nil && row.CollectAllowedEvents
}

// storedFields are the fields of a stored row an update can change;
// expiresAfter is a machine rule's ExpiresAfter, 0 for none.
func storedFields(rule rules.SantaRule, description string, expiresAfter int64, collecting bool) rudolphrules.RuleFields {
	policy, err := rule.Policy.MarshalText()
	if err != nil {
		// A policy this Rudolph does not name still differs from any it can be updated to.
		policy = []byte(fmt.Sprint(rule.Policy))
	}
	f := rudolphrules.RuleFields{
		Policy: store.Policy(policy), CustomMessage: rule.CustomMessage, CustomURL: rule.CustomURL,
		EventDetailButtonLabel: rule.EventDetailButtonLabel, NotificationAppName: rule.NotificationAppName,
		CELExpr: rule.CELExpr, Description: description, Collecting: collecting,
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
