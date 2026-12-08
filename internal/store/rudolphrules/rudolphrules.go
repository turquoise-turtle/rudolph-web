// Package rudolphrules checks web edits with Rudolph's own validation
// (github.com/airbnb/rudolph pkg/types, pkg/model/rules and pkg/model/groups),
// so the DynamoDB writer and the fake refuse exactly what Rudolph's CLI
// refuses, and builds the audit summaries the CLI writes.
package rudolphrules

import (
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/airbnb/rudolph/pkg/model/groups"
	"github.com/airbnb/rudolph/pkg/model/machineconfiguration"
	"github.com/airbnb/rudolph/pkg/model/rules"
	"github.com/airbnb/rudolph/pkg/types"

	"github.com/turquoise-turtle/rudolph-web/internal/santacel"
	"github.com/turquoise-turtle/rudolph-web/internal/store"
	"github.com/turquoise-turtle/rudolph-web/internal/textsafe"
)

// RuleType converts a rule type to Rudolph's.
func RuleType(t store.RuleType) (types.RuleType, error) {
	var rt types.RuleType
	if err := rt.UnmarshalText([]byte(t)); err != nil {
		return 0, store.Invalid("unknown rule type %q", t)
	}
	return rt, nil
}

// ClientMode converts a client mode to Rudolph's.
func ClientMode(m store.ClientMode) (types.ClientMode, error) {
	var cm types.ClientMode
	if err := cm.UnmarshalText([]byte(m)); err != nil {
		return 0, store.Invalid("unknown client mode %q", m)
	}
	return cm, nil
}

// MachineID refuses a machine ID that is not a UUID in its canonical form, as
// Rudolph's API and CLI do.
func MachineID(id string) error {
	if err := types.ValidateMachineID(id); err != nil {
		return store.Invalid("machine %q is not a machine UUID (8-4-4-4-12 hexadecimal digits)", id)
	}
	return nil
}

// Target checks a rule target and returns it with the group name normalised.
func Target(t store.RuleTarget) (store.RuleTarget, error) {
	switch t.Kind {
	case store.TargetGlobal:
		return store.RuleTarget{Kind: store.TargetGlobal}, nil
	case store.TargetMachine:
		if err := MachineID(t.MachineID); err != nil {
			return store.RuleTarget{}, err
		}
		return store.RuleTarget{Kind: store.TargetMachine, MachineID: t.MachineID}, nil
	case store.TargetGroup:
		name, err := targetName(t.Group)
		if err != nil {
			return store.RuleTarget{}, store.Invalid("group: %v", err)
		}
		return store.RuleTarget{Kind: store.TargetGroup, Group: name}, nil
	}
	return store.RuleTarget{}, store.Invalid("unknown rule target %q", t.Kind)
}

// Add is a checked rule to add.
type Add struct {
	Actor   string
	Target  store.RuleTarget
	Rule    rules.SantaRule
	SortKey string
	// Description is stored with the rule; Santa never sees it.
	Description string
	ExpiresAt   time.Time
}

// CheckAdd checks a rule to add: the actor, the target, and the rule as
// Rudolph validates it when it writes one. A CEL expression is trimmed and
// checked as Santa's CEL v1 compiles it.
func CheckAdd(actor store.Actor, target store.RuleTarget, r store.NewRule) (Add, error) {
	name, err := actor.AuditName()
	if err != nil {
		return Add{}, err
	}
	target, err = Target(target)
	if err != nil {
		return Add{}, err
	}
	ruleType, err := RuleType(r.RuleType)
	if err != nil {
		return Add{}, err
	}
	if !slices.Contains(store.AddablePolicies, r.Policy) {
		return Add{}, store.Invalid("a rule cannot be added with the policy %q", r.Policy)
	}
	var policy types.Policy
	if err := policy.UnmarshalText([]byte(r.Policy)); err != nil {
		return Add{}, store.Invalid("unknown policy %q", r.Policy)
	}
	celExpr := strings.TrimSpace(r.CELExpr)
	if r.Policy == store.PolicyCEL {
		if celExpr == "" {
			return Add{}, store.Invalid("a CEL rule needs an expression")
		}
		// Santa refuses an expression it cannot compile and falls back to its
		// default for the binary, so a bad one must never be written.
		if err := santacel.Check(celExpr); err != nil {
			return Add{}, store.Invalid("the CEL expression is not valid: %v", err)
		}
	} else if celExpr != "" {
		return Add{}, store.Invalid("only a rule with the CEL policy takes a CEL expression, not one with %s", r.Policy)
	}
	rule := rules.SantaRule{
		RuleType: ruleType, Policy: policy, Identifier: r.Identifier, CELExpr: celExpr,
		CustomMessage: r.CustomMessage, CustomURL: r.CustomURL,
		EventDetailButtonLabel: r.EventDetailButtonLabel, NotificationAppName: r.NotificationAppName,
	}
	if !rules.ValidIdentifier(ruleType, r.Identifier) {
		return Add{}, store.Invalid("identifier %q is not a valid %s identifier (%s)", r.Identifier, r.RuleType, identifierShape(ruleType))
	}
	if err := rules.ValidatePolicy(rule); err != nil {
		return Add{}, store.Invalid("%v", err)
	}
	if err := rules.ValidateFieldSizes(rule); err != nil {
		return Add{}, store.Invalid("%v", err)
	}
	if target.Kind == store.TargetGroup {
		if err := groups.ValidateRule(rule); err != nil {
			return Add{}, store.Invalid("%v", err)
		}
	}
	if !r.ExpiresAt.IsZero() && target.Kind != store.TargetMachine {
		return Add{}, store.Invalid("only machine rules expire; global and group rules never do")
	}
	if !r.ExpiresAt.IsZero() && r.ExpiresAt.Unix() <= 0 {
		return Add{}, store.Invalid("the expiry is not a valid time")
	}
	return Add{
		Actor:       name,
		Target:      target,
		Rule:        rule,
		SortKey:     rules.RuleSortKeyFromTypeIdentifier(r.Identifier, ruleType),
		Description: r.Description,
		ExpiresAt:   r.ExpiresAt,
	}, nil
}

// ValidIdentifier reports whether Rudolph would take the identifier for a
// rule of this type, as CheckAdd does, so a page can offer only the rules
// that would save.
func ValidIdentifier(t store.RuleType, identifier string) bool {
	rt, err := RuleType(t)
	return err == nil && rules.ValidIdentifier(rt, identifier)
}

// RuleFromSortKey returns the rule type and identifier of a rule sort key,
// such as the GlobalRule the ranker writes on a top list row; ok is false
// for anything else.
func RuleFromSortKey(sortKey string) (t store.RuleType, identifier string, ok bool) {
	rt, id, ok := rules.RuleTypeIdentifierFromSortKey(sortKey)
	if !ok {
		return "", "", false
	}
	text, err := rt.MarshalText()
	if err != nil {
		return "", "", false
	}
	return store.RuleType(text), id, true
}

func identifierShape(t types.RuleType) string {
	switch t {
	case types.RuleTypeBinary, types.RuleTypeCertificate:
		return "64 lower-case hexadecimal digits"
	case types.RuleTypeTeamID:
		return "up to 10 upper-case letters and digits"
	case types.RuleTypeSigningID:
		return "a Team ID or platform, a colon, then the signing ID"
	case types.RuleTypeCDHash:
		return "40 lower-case hexadecimal digits"
	}
	return "unknown rule type"
}

// Summary describes the added rule for the audit trail, as the CLI does.
func (a Add) Summary() string {
	if a.Target.Kind == store.TargetMachine {
		return Summary(a.Rule.RuleType, a.Rule.Identifier, a.Rule.Policy, "expires "+ExpiryText(a.ExpiresAt))
	}
	return Summary(a.Rule.RuleType, a.Rule.Identifier, a.Rule.Policy, "")
}

// Remove is a checked rule to remove.
type Remove struct {
	Actor    string
	Target   store.RuleTarget
	RuleType types.RuleType
	// Identifier as given: removal also accepts the identifiers older Rudolph
	// versions stored, such as an upper-case SHA-256.
	Identifier string
	SortKey    string
}

// CheckRemove checks a rule to remove.
func CheckRemove(actor store.Actor, target store.RuleTarget, ruleType store.RuleType, identifier string) (Remove, error) {
	name, err := actor.AuditName()
	if err != nil {
		return Remove{}, err
	}
	rm, err := CheckExisting(target, ruleType, identifier)
	if err != nil {
		return Remove{}, err
	}
	rm.Actor = name
	return rm, nil
}

// CheckExisting checks what names an existing rule (its target, type and
// identifier) and returns it with its sort key and no actor, for a read.
func CheckExisting(target store.RuleTarget, ruleType store.RuleType, identifier string) (Remove, error) {
	target, err := Target(target)
	if err != nil {
		return Remove{}, err
	}
	rt, err := RuleType(ruleType)
	if err != nil {
		return Remove{}, err
	}
	if !rules.ValidRemovalIdentifier(rt, identifier) {
		return Remove{}, store.Invalid("identifier %q is not a valid %s identifier", identifier, ruleType)
	}
	return Remove{Target: target, RuleType: rt, Identifier: identifier, SortKey: rules.RuleSortKeyFromTypeIdentifier(identifier, rt)}, nil
}

// SortKey is the sort key Rudolph stores a rule under, in any of its rule
// partitions: the order rules are listed and exported in.
func SortKey(t types.RuleType, identifier string) string {
	return rules.RuleSortKeyFromTypeIdentifier(identifier, t)
}

// Find is one point read of a rule search: a rule type and the sort key of
// the rule with the identifier searched for.
type Find struct {
	RuleType store.RuleType
	SortKey  string
}

// maxFindIdentifier is longer than any identifier Rudolph stores (a signing
// ID is the longest), so nothing longer needs to be matched against five
// expressions.
const maxFindIdentifier = 512

// CheckFind checks a search for rules by identifier and returns the target
// and the reads it takes: one for ruleType, or with ruleType "" one for each
// rule type the identifier has the shape of, in the order of
// store.RuleTypes. The shapes are the ones Rudolph writes today
// (rules.ValidIdentifier), not the looser ones it still removes: those
// accept almost any short word as a Team ID, and a search has to be able to
// say that what was typed is no identifier. The store and the page both
// call this, so a search the page refuses reads nothing.
func CheckFind(target store.RuleTarget, ruleType store.RuleType, identifier string) (store.RuleTarget, []Find, error) {
	switch target.Kind {
	case store.TargetGlobal, store.TargetMachine:
	default:
		return store.RuleTarget{}, nil, store.Invalid("rules are searched globally or on one Mac")
	}
	target, err := Target(target)
	if err != nil {
		return store.RuleTarget{}, nil, err
	}
	if identifier == "" {
		return store.RuleTarget{}, nil, store.Invalid("no identifier to search for")
	}
	if len(identifier) > maxFindIdentifier || strings.IndexFunc(identifier, textsafe.Hidden) >= 0 {
		return store.RuleTarget{}, nil, store.Invalid("that is not a rule identifier")
	}
	candidates := store.RuleTypes
	if ruleType != "" {
		candidates = []store.RuleType{ruleType}
	}
	var finds []Find
	for _, t := range candidates {
		rt, err := RuleType(t)
		if err != nil {
			return store.RuleTarget{}, nil, err
		}
		if rules.ValidIdentifier(rt, identifier) {
			finds = append(finds, Find{RuleType: t, SortKey: rules.RuleSortKeyFromTypeIdentifier(identifier, rt)})
		}
	}
	if len(finds) == 0 {
		if ruleType != "" {
			return store.RuleTarget{}, nil, store.Invalid("that is not a %s identifier (%s)", ruleType, IdentifierShape(ruleType))
		}
		return store.RuleTarget{}, nil, store.Invalid("that has the shape of no rule identifier: a SHA-256 (64 lower-case hexadecimal digits), a CDHash (40), a Team ID such as EQHXZ8M8AV, or a signing ID such as EQHXZ8M8AV:com.example.app or platform:com.apple.ls")
	}
	return target, finds, nil
}

// IdentifierShape describes the identifiers of a rule type, for a message
// about one that does not fit.
func IdentifierShape(t store.RuleType) string {
	rt, err := RuleType(t)
	if err != nil {
		return "unknown rule type"
	}
	return identifierShape(rt)
}

// Update is a checked change to an existing rule.
type Update struct {
	Actor    string
	Target   store.RuleTarget
	RuleType types.RuleType
	SortKey  string
	// Policy is the new policy in Rudolph's terms; meaningful only when
	// Change.Policy is set.
	Policy types.Policy
	// Change is the change with its expiry in whole seconds, as Rudolph
	// stores it.
	Change store.RuleChange
}

// CheckUpdate checks a change to an existing rule before the rule is read:
// the actor, the target, a policy a rule can have, and an expiry only for a
// machine rule. What depends on the stored rule (a CEL expression and its
// policy) is Apply's to check.
func CheckUpdate(actor store.Actor, target store.RuleTarget, ruleType store.RuleType, identifier string, change store.RuleChange) (Update, error) {
	rm, err := CheckRemove(actor, target, ruleType, identifier)
	if err != nil {
		return Update{}, err
	}
	u := Update{Actor: rm.Actor, Target: rm.Target, RuleType: rm.RuleType, SortKey: rm.SortKey, Change: change}
	if change.Policy != nil {
		if !slices.Contains(store.AddablePolicies, *change.Policy) {
			return Update{}, store.Invalid("a rule cannot be updated to the policy %q", *change.Policy)
		}
		if err := u.Policy.UnmarshalText([]byte(*change.Policy)); err != nil {
			return Update{}, store.Invalid("unknown policy %q", *change.Policy)
		}
	}
	if change.ExpiresAt != nil {
		if rm.Target.Kind != store.TargetMachine {
			return Update{}, store.Invalid("only machine rules expire; global and group rules never do")
		}
		expires := *change.ExpiresAt
		if !expires.IsZero() {
			if expires.Unix() <= 0 {
				return Update{}, store.Invalid("the expiry is not a valid time")
			}
			expires = time.Unix(expires.Unix(), 0).UTC()
		}
		u.Change.ExpiresAt = &expires
	}
	return u, nil
}

// RuleFields are the parts of a stored rule an update can change.
// Collecting is whether the rule's allowed executions are collected, which
// an update only ever ends (see Apply).
type RuleFields struct {
	Policy                 store.Policy
	CustomMessage          string
	CustomURL              string
	EventDetailButtonLabel string
	NotificationAppName    string
	CELExpr                string
	Description            string
	ExpiresAt              time.Time
	Collecting             bool
}

// FieldsOf returns the parts of a rule an update can change.
func FieldsOf(r store.Rule) RuleFields {
	return RuleFields{
		Policy: r.Policy, CustomMessage: r.CustomMessage, CustomURL: r.CustomURL,
		EventDetailButtonLabel: r.EventDetailButtonLabel, NotificationAppName: r.NotificationAppName,
		CELExpr: r.CELExpr, Description: r.Description, ExpiresAt: r.ExpiresAt, Collecting: r.CollectAllowedEvents,
	}
}

// Applied is a rule's fields after a change, and what the change did.
type Applied struct {
	Fields RuleFields
	// PolicyChanged says the policy differs. Rewrite says something a policy
	// update alone does not store differs (a message field, the description,
	// a CEL expression or the expiry), so the whole row is written again.
	PolicyChanged, Rewrite bool
	// Changes is the end of the audit summary; empty when the rule already
	// is as asked.
	Changes string
}

// Apply works out a rule's fields after change, as rudolph rule update does
// for what it can change (Rudolph's internal/cli/rule/rule-update.go): a
// policy that differs clears the CEL expression, and only what differs from
// the stored rule counts as a change. The CLI changes neither a description
// nor a CEL expression, so "CEL expression changed" and "description changed"
// are this view's wording, in the CLI's style; the order of the parts is
// fixed. groupRule says the rule is a group's: Rudolph flags only allowing
// group rules, so one moved to any other policy stops collecting.
//
// It refuses, with ErrInvalidArgument, a CEL rule left without an
// expression, an expression for a rule with another policy, and a new
// expression Santa would not compile.
func Apply(current RuleFields, change store.RuleChange, groupRule bool) (Applied, error) {
	updated := current
	var changes []string
	policyChanged := change.Policy != nil && *change.Policy != current.Policy
	if policyChanged {
		updated.Policy = *change.Policy
		// Only CEL rules may have an expression.
		updated.CELExpr = ""
		changes = append(changes, fmt.Sprintf("policy was %s", current.Policy))
	}
	if change.CELExpr != nil {
		expr := strings.TrimSpace(*change.CELExpr)
		switch {
		case updated.Policy == store.PolicyCEL:
			updated.CELExpr = expr
		case expr != "":
			return Applied{}, store.Invalid("only a rule with the CEL policy takes a CEL expression, not one with %s", updated.Policy)
		}
	}
	celChanged := false
	if updated.Policy == store.PolicyCEL {
		if updated.CELExpr == "" {
			return Applied{}, store.Invalid("a CEL rule needs an expression")
		}
		if celChanged = updated.CELExpr != current.CELExpr; celChanged {
			// Santa refuses an expression it cannot compile and falls back to its
			// default for the binary, so a bad one must never be written.
			if err := santacel.Check(updated.CELExpr); err != nil {
				return Applied{}, store.Invalid("the CEL expression is not valid: %v", err)
			}
			changes = append(changes, "CEL expression changed")
		}
	}
	beforeOptions := updated
	for _, f := range []struct {
		to   *string
		from *string
	}{
		{&updated.CustomMessage, change.CustomMessage},
		{&updated.CustomURL, change.CustomURL},
		{&updated.EventDetailButtonLabel, change.EventDetailButtonLabel},
		{&updated.NotificationAppName, change.NotificationAppName},
	} {
		if f.from != nil {
			*f.to = *f.from
		}
	}
	optionsChanged := updated != beforeOptions
	if optionsChanged {
		changes = append(changes, "rule options changed")
	}
	descriptionChanged := change.Description != nil && *change.Description != current.Description
	if descriptionChanged {
		updated.Description = *change.Description
		changes = append(changes, "description changed")
	}
	expiryChanged := change.ExpiresAt != nil && !change.ExpiresAt.Equal(current.ExpiresAt)
	if expiryChanged {
		updated.ExpiresAt = *change.ExpiresAt
		changes = append(changes, "expires "+ExpiryText(updated.ExpiresAt))
	}
	if groupRule && current.Collecting && !GroupRuleCollectable(updated.Policy) {
		updated.Collecting = false
		changes = append(changes, "collect allowed events false")
	}
	return Applied{
		Fields:        updated,
		PolicyChanged: policyChanged,
		Rewrite:       celChanged || optionsChanged || descriptionChanged || expiryChanged,
		Changes:       strings.Join(changes, ", "),
	}, nil
}

// CheckFieldSizes refuses updated fields longer than Rudolph's limits, in
// its words, before anything is written.
func CheckFieldSizes(f RuleFields) error {
	err := rules.ValidateFieldSizes(rules.SantaRule{
		CustomMessage: f.CustomMessage, CustomURL: f.CustomURL, CELExpr: f.CELExpr,
		EventDetailButtonLabel: f.EventDetailButtonLabel, NotificationAppName: f.NotificationAppName,
	})
	if err != nil {
		return store.Invalid("%v", err)
	}
	return nil
}

// RuleExpired refuses an update of a machine rule that has expired, in the
// CLI's words: it would look successful and change nothing on any Mac.
func RuleExpired(ruleType store.RuleType, identifier string, expired time.Time) error {
	return store.Invalid("the %s rule %s has expired (%s); add it again with a new expiry", ruleType, identifier, ExpiryText(expired))
}

// RuleBeingRemoved refuses a change to a machine rule the Mac is being told
// to drop: updating it would bring it back.
func RuleBeingRemoved() error {
	return store.Invalid("the rule is being removed from the Mac; add it again instead")
}

// TemporaryMode is a checked temporary client mode to set.
type TemporaryMode struct {
	Actor string
	Mode  types.ClientMode
}

// CheckTemporaryMode checks a temporary mode for a Mac. With a non-zero now
// it also checks, as Rudolph does, that until is between a minute and 30
// days after now.
func CheckTemporaryMode(actor store.Actor, machineID string, mode store.ClientMode, until, now time.Time) (TemporaryMode, error) {
	name, err := actor.AuditName()
	if err != nil {
		return TemporaryMode{}, err
	}
	if err := MachineID(machineID); err != nil {
		return TemporaryMode{}, err
	}
	cm, err := ClientMode(mode)
	if err != nil {
		return TemporaryMode{}, err
	}
	if until.IsZero() {
		return TemporaryMode{}, store.Invalid("a temporary client mode needs an end")
	}
	if !now.IsZero() {
		if err := machineconfiguration.ValidateTemporaryClientMode(cm, until, now); err != nil {
			return TemporaryMode{}, store.Invalid("%v", err)
		}
	}
	return TemporaryMode{Actor: name, Mode: cm}, nil
}

// TemporaryModeSummary describes a temporary mode for the audit trail, as the
// CLI does.
func TemporaryModeSummary(mode store.ClientMode, until time.Time) string {
	return fmt.Sprintf("temporary client mode %s until %s", mode, until.UTC().Format(time.RFC3339))
}

// EndTemporaryModeSummary is the CLI's audit summary of ending a temporary mode.
const EndTemporaryModeSummary = "ended the temporary client mode"

// Summary describes a rule for the audit trail as the CLI's ruleSummary does,
// e.g. "BINARY rule ab12... BLOCKLIST"; extra is appended after a comma.
func Summary(ruleType types.RuleType, identifier string, policy types.Policy, extra string) string {
	policyName, err := policy.MarshalText()
	if err != nil {
		policyName = []byte(fmt.Sprint(policy))
	}
	typeName, err := ruleType.MarshalText()
	if err != nil {
		typeName = []byte(fmt.Sprint(ruleType))
	}
	summary := fmt.Sprintf("%s rule %s %s", typeName, identifier, policyName)
	if extra != "" {
		summary += ", " + extra
	}
	return summary
}

// ExpiryText is how the CLI writes a machine rule's expiry; the zero time is
// never.
func ExpiryText(expires time.Time) string {
	if expires.IsZero() {
		return "never"
	}
	return expires.UTC().Format(time.RFC3339)
}

// SummaryOf is Summary for a rule in the store's terms, whose names are
// Santa's, as Rudolph's are.
func SummaryOf(ruleType store.RuleType, identifier string, policy store.Policy, extra string) string {
	summary := fmt.Sprintf("%s rule %s %s", ruleType, identifier, policy)
	if extra != "" {
		summary += ", " + extra
	}
	return summary
}

// Spellings are the spellings of a machine ID to look for, in the order the
// CLI's ResolveMachineID tries them: as given, upper case, lower case. Rudolph
// keeps a machine ID exactly as the Mac sends it and matches it exactly, so a
// rule or configuration under another spelling never reaches the Mac.
func Spellings(id string) []string {
	out := []string{id}
	for _, s := range []string{strings.ToUpper(id), strings.ToLower(id)} {
		if !slices.Contains(out, s) {
			out = append(out, s)
		}
	}
	return out
}

// UnknownMachine is the error for a machine ID Rudolph has nothing stored
// under in any spelling: no sensor data, configuration or machine rules.
func UnknownMachine(id string) error {
	return fmt.Errorf("%w: Rudolph has nothing for machine %s", store.ErrNotFound, id)
}

// CheckCollection checks a change to whether a rule's allowed executions are
// collected: a global, machine or group rule, as Rudolph's index of collected
// rules has all three scopes.
func CheckCollection(actor store.Actor, target store.RuleTarget, ruleType store.RuleType, identifier string) (Remove, error) {
	ch, err := CheckRemove(actor, target, ruleType, identifier)
	if err != nil {
		return Remove{}, err
	}
	// Global and machine rules may be stored under identifiers older Rudolph versions accepted. Group rules have
	// always been validated when written (groups.ValidateRule), so no group has a rule under any other.
	if ch.Target.Kind == store.TargetGroup && !rules.ValidIdentifier(ch.RuleType, identifier) {
		return Remove{}, store.Invalid("identifier %q is not a valid %s identifier", identifier, ruleType)
	}
	return ch, nil
}

// NotAnAllowRule is the refusal to collect the allowed executions of a group
// rule that allows nothing, in Rudolph's words (groups.ErrNotAnAllowRule).
func NotAnAllowRule() error {
	return store.Invalid("%v", groups.ErrNotAnAllowRule)
}

// GroupRuleCollectable reports whether a group rule's policy lets it be
// flagged, as Rudolph's groups.IsAllow does.
func GroupRuleCollectable(policy store.Policy) bool {
	return policy == store.PolicyAllowlist || policy == store.PolicyAllowlistCompiler
}

// CollectionSummary describes a change to a rule's collection for the audit
// trail, as the CLI's rule update does.
func CollectionSummary(ruleType types.RuleType, identifier string, policy types.Policy, collect bool) string {
	return Summary(ruleType, identifier, policy, fmt.Sprintf("collect allowed events %t", collect))
}

// CollectionSummaryOf is CollectionSummary for a rule in the store's terms.
func CollectionSummaryOf(ruleType store.RuleType, identifier string, policy store.Policy, collect bool) string {
	return SummaryOf(ruleType, identifier, policy, fmt.Sprintf("collect allowed events %t", collect))
}

// CheckMove checks a move of machine rules from one Mac to another and
// returns the actor's audit name. Machine IDs that differ only in case are
// the same Mac to the person moving rules, whatever spellings Rudolph holds.
func CheckMove(actor store.Actor, from, to string) (string, error) {
	name, err := actor.AuditName()
	if err != nil {
		return "", err
	}
	if err := MachineID(from); err != nil {
		return "", err
	}
	if err := MachineID(to); err != nil {
		return "", err
	}
	if strings.EqualFold(from, to) {
		return "", store.Invalid("the rules are already on machine %s; choose another Mac", from)
	}
	return name, nil
}

// TooManyToMove refuses a move of more than store.MaxMovedRules rules.
func TooManyToMove(n int) error {
	return store.Invalid("this Mac has %d rules in force, more than the %d the web view moves at once; use the CLI", n, store.MaxMovedRules)
}

// NothingToMove refuses a move from a Mac with no rules in force.
func NothingToMove(machineID string) error {
	return store.Invalid("machine %s has no rules in force to move", machineID)
}

// MovedRuleFields are the parts of a machine rule a move compares with the
// copy the new Mac already has. Description and collection are left out: they
// are for people and for Rudolph, and Santa enforces the same rule either way.
type MovedRuleFields struct {
	Policy                 string
	ExpiresAt              time.Time
	CustomMessage          string
	CustomURL              string
	CELExpr                string
	NotificationAppName    string
	EventDetailButtonLabel string
}

// MoveDifference names what differs between the new Mac's copy of a rule and
// the old Mac's, or "" when they are the same rule.
func MoveDifference(has, moving MovedRuleFields) string {
	var diffs []string
	if has.Policy != moving.Policy {
		diffs = append(diffs, fmt.Sprintf("policy (%s here, %s on the new Mac)", moving.Policy, has.Policy))
	}
	if !has.ExpiresAt.Equal(moving.ExpiresAt) {
		diffs = append(diffs, fmt.Sprintf("expiry (%s here, %s on the new Mac)", ExpiryText(moving.ExpiresAt), ExpiryText(has.ExpiresAt)))
	}
	for _, f := range []struct{ name, has, moving string }{
		{"custom message", has.CustomMessage, moving.CustomMessage},
		{"custom URL", has.CustomURL, moving.CustomURL},
		{"CEL expression", has.CELExpr, moving.CELExpr},
		{"notification app name", has.NotificationAppName, moving.NotificationAppName},
		{"event detail button label", has.EventDetailButtonLabel, moving.EventDetailButtonLabel},
	} {
		if f.has != f.moving {
			diffs = append(diffs, f.name)
		}
	}
	return strings.Join(diffs, ", ")
}

// MoveDiffers refuses a move that would leave the new Mac with its own,
// different copy of a rule while the old Mac's copy is removed: which one
// should win is the person's call.
func MoveDiffers(ruleType, identifier, difference string) error {
	return store.Invalid("the new Mac already has the %s rule %s with a different %s; change or remove one of them first", ruleType, identifier, difference)
}

// CheckCopy checks a stored machine rule as Rudolph checks one it writes, so
// that a move is refused before anything is written rather than part-way.
func CheckCopy(rule rules.SantaRule) error {
	typeName, err := rule.RuleType.MarshalText()
	if err != nil {
		return store.Invalid("a rule of unknown type %d cannot be moved", rule.RuleType)
	}
	if !rules.ValidIdentifier(rule.RuleType, rule.Identifier) {
		return store.Invalid("the %s rule %q cannot be moved: its identifier is not one Rudolph accepts now (%s); add it again on the new Mac", typeName, rule.Identifier, identifierShape(rule.RuleType))
	}
	if err := rules.ValidatePolicy(rule); err != nil {
		return store.Invalid("the %s rule %s cannot be moved: %v", typeName, rule.Identifier, err)
	}
	if err := rules.ValidateFieldSizes(rule); err != nil {
		return store.Invalid("the %s rule %s cannot be moved: %v", typeName, rule.Identifier, err)
	}
	return nil
}

// CopiedExtra is the end of the audit summary of a rule copied to the new
// Mac: the CLI's rule add, saying where it came from.
func CopiedExtra(expires time.Time, from string) string {
	return "expires " + ExpiryText(expires) + ", copied from machine " + from
}

// MovedExtra is the end of the audit summary of a rule removed from the old
// Mac: the CLI's rule remove, saying where it went.
func MovedExtra(to string) string {
	return "moved to machine " + to
}
