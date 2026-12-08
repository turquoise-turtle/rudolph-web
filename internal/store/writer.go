package store

import (
	"context"
	"errors"
	"fmt"
	"time"
)

// ErrNotAudited is returned when a write succeeded but its audit entry could
// not be recorded. The change is not rolled back, as with Rudolph's CLI.
var ErrNotAudited = errors.New("store: the change was made but not recorded in the audit trail")

// Invalid returns an error wrapping ErrInvalidArgument whose message, after
// the ErrInvalidArgument prefix, is fit to show the person who sent the value.
func Invalid(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrInvalidArgument, fmt.Sprintf(format, args...))
}

type consistentKey struct{}

// Consistent asks the readers that can (GetMachine, GlobalClientMode,
// GlobalConfig and ListGroups on DynamoDB) for a strongly consistent read. A
// form checks the stored config against what it showed before it saves, and
// an eventually consistent read could miss a change made a moment ago. It needs no IAM of
// its own: GetItem and Query take ConsistentRead as a parameter.
func Consistent(ctx context.Context) context.Context {
	return context.WithValue(ctx, consistentKey{}, true)
}

// IsConsistent says whether ctx asks for a strongly consistent read.
func IsConsistent(ctx context.Context) bool {
	v, _ := ctx.Value(consistentKey{}).(bool)
	return v
}

// PartialMoveError is MoveMachineRules' error when it failed after writing
// something: Copied rules were written on the new Mac and Removed taken off
// the old one before Err stopped it. A retry is safe, since a rule the new
// Mac already has exactly as stored is not copied again, and a rule already
// removed from the old Mac is no longer in force there.
type PartialMoveError struct {
	Copied, Removed int
	Err             error
}

func (e *PartialMoveError) Error() string {
	return fmt.Sprintf("move failed part-way after copying %d and removing %d rules: %v", e.Copied, e.Removed, e.Err)
}

func (e *PartialMoveError) Unwrap() error { return e.Err }

// Audit actions, exactly as Rudolph's CLI records them.
const (
	ActionRuleAdd             = "rule.add"
	ActionRuleRemove          = "rule.remove"
	ActionRuleUpdate          = "rule.update"
	ActionTemporaryMode       = "config.temporary-mode"
	ActionEndTemporaryMode    = "config.end-temporary-mode"
	ActionConfigUpdate        = "config.update"
	ActionGroupCreate         = "group.create"
	ActionGroupUpdate         = "group.update"
	ActionGroupDelete         = "group.delete"
	ActionGroupAdd            = "group.add"
	ActionGroupRemove         = "group.remove"
	auditActorPrefix          = "web:"
	maxActorUsernameBytes     = 256
	maxActorSubjectBytes      = 128
	auditTargetGlobal         = "global"
	auditTargetMachinePrefix  = "machine:"
	auditTargetGroupPrefix    = "group:"
	auditTargetUngroupedGroup = "ungrouped"
)

// ErrCollectionNotKept is UpdateRule's error when a group rule was changed
// but collection of its allowed executions, which Rudolph's write of a group
// rule switches off, could not be switched back on. The change stands and is
// recorded as having ended collection.
var ErrCollectionNotKept = errors.New("store: the rule was changed but collecting its allowed executions could not be switched back on")

// ErrNothingToChange is the refusal of a change that is already in place or
// asks for nothing: UpdateGroup when the group already has the description and
// reported membership asked for, SetRuleCollection when the rule is already
// collected (or not) as asked, UpdateRule when the rule already is as the
// change asks, and UpdateMachineConfig and UpdateGlobalConfig for an empty
// ConfigChange. It wraps ErrInvalidArgument, so a caller that
// does not tell it apart refuses it like any other invalid change.
var ErrNothingToChange = Invalid("nothing to change: it already is as asked")

// Actor is the signed-in person a write is made for, from the Entra session.
type Actor struct {
	Username string // preferred_username
	Name     string
	Subject  string // Entra object ID
}

// AuditName is how the audit trail names the actor: "web:<username>
// (<object ID>)". The username is what people recognise; the object ID stays
// the same when the username changes.
func (a Actor) AuditName() (string, error) {
	switch {
	case a.Username == "":
		return "", Invalid("a change needs a signed-in user with a username")
	case len(a.Username) > maxActorUsernameBytes || len(a.Subject) > maxActorSubjectBytes || hasControl(a.Username) || hasControl(a.Subject):
		return "", Invalid("the signed-in user's username or object ID is not usable")
	case a.Subject == "":
		return auditActorPrefix + a.Username, nil
	}
	return fmt.Sprintf("%s%s (%s)", auditActorPrefix, a.Username, a.Subject), nil
}

func hasControl(s string) bool {
	for _, r := range s {
		if r < 0x20 || r == 0x7f {
			return true
		}
	}
	return false
}

// TargetKind is what a rule applies to.
type TargetKind string

const (
	TargetGlobal  TargetKind = "global"
	TargetMachine TargetKind = "machine"
	TargetGroup   TargetKind = "group"
)

// RuleTarget is where a rule is added or removed: every Mac, one Mac (by its
// stored machine ID) or a device group (UngroupedGroup for the Macs in none).
type RuleTarget struct {
	Kind      TargetKind
	MachineID string
	Group     string
}

// AuditTarget is the target as Rudolph's CLI records it: "global",
// "machine:<machine ID>", "group:<name>", or "ungrouped". The group name must
// already be normalised.
func (t RuleTarget) AuditTarget() string {
	switch t.Kind {
	case TargetMachine:
		return auditTargetMachinePrefix + t.MachineID
	case TargetGroup:
		if t.Group == UngroupedGroup {
			return auditTargetUngroupedGroup
		}
		return auditTargetGroupPrefix + t.Group
	}
	return auditTargetGlobal
}

// MachineAuditTarget is the audit target of a machine's configuration.
func MachineAuditTarget(machineID string) string {
	return auditTargetMachinePrefix + machineID
}

// NewRule is a rule to add. ExpiresAt is for machine rules only; zero means
// the rule never expires. CELExpr is the expression of a CEL rule, and only
// of one. The four message fields are Rudolph's (rules.SantaRule).
type NewRule struct {
	RuleType               RuleType
	Identifier             string
	Policy                 Policy
	CustomMessage          string
	CustomURL              string
	EventDetailButtonLabel string
	NotificationAppName    string
	CELExpr                string
	Description            string
	ExpiresAt              time.Time
}

// RuleChange is a change to an existing rule. A nil field is kept; a message
// field or description pointing at "" is cleared. Policy is never REMOVE, and
// is CEL only for a rule that has, or gets with CELExpr, an expression.
// CELExpr is for a rule whose policy is, or becomes, CEL. ExpiresAt is for
// machine rules only, and the zero time makes the rule permanent.
type RuleChange struct {
	Policy                 *Policy
	CustomMessage          *string
	CustomURL              *string
	EventDetailButtonLabel *string
	NotificationAppName    *string
	CELExpr                *string
	Description            *string
	ExpiresAt              *time.Time
}

// AddablePolicies are the policies a rule can be added with from the web
// view. REMOVE is what removing a rule sends and ALLOWLIST_TRANSITIVE is never
// sent to Santa. CEL comes with an expression, checked as Santa's CEL v1
// compiles it.
var AddablePolicies = []Policy{
	PolicyAllowlist, PolicyAllowlistCompiler, PolicyBlocklist, PolicySilentBlocklist,
	PolicySilentGUIBlocklist, PolicySilentTTYBlocklist, PolicyCEL,
}

// MaxMovedRules is the most rules MoveMachineRules moves in one request;
// bulk work is the CLI's. A move makes its DynamoDB calls one after another,
// up to about nine for each rule (the copy, collection, the removal's two
// reads and update, uncollecting, and two audit entries), at roughly 10 ms
// each from the Lambda. The function's timeout defaults to 10 seconds, so
// 50 rules take about 4.5 seconds and leave the rest for the reads before the
// writes and a slow DynamoDB; 500 could take 45 seconds and be cut off
// part-way.
const MaxMovedRules = 50

// ClientModes lists every valid ClientMode.
var ClientModes = []ClientMode{ClientModeMonitor, ClientModeLockdown, ClientModeStandalone}

// Writer changes rules, temporary client modes, device groups and the fleet's holiday mode the way Rudolph's CLI does,
// and starts the fleet job, and records every change in Rudolph's audit trail with the actor. Invalid
// input is refused with ErrInvalidArgument before anything is written, and
// nothing is audited unless something was written.
type Writer interface {
	// AddRule creates or replaces a rule.
	AddRule(ctx context.Context, actor Actor, target RuleTarget, rule NewRule) error
	// RemoveRule removes a rule: a global or group rule is deleted, a machine
	// rule is marked so that the Mac drops it (or gets the global rule back)
	// at its next sync. ErrNotFound when there is no such rule.
	RemoveRule(ctx context.Context, actor Actor, target RuleTarget, ruleType RuleType, identifier string) error
	// GetRule reads one rule as it is stored now, with a strongly consistent
	// read, so that a form can check the rule against what it showed before
	// it saves. ErrNotFound when there is no such rule, or Rudolph has
	// nothing for the machine.
	GetRule(ctx context.Context, target RuleTarget, ruleType RuleType, identifier string) (Rule, error)
	// UpdateRule changes an existing global, machine or group rule in one
	// write and records one rule.update: the CLI's summary for what rudolph
	// rule update can change, plus "CEL expression changed" and "description
	// changed". A policy change clears a CEL expression; everything the change
	// does not name is kept, collection of allowed executions included,
	// except on a group rule moved to a policy that cannot collect (anything
	// but ALLOWLIST and ALLOWLIST_COMPILER), whose summary then ends "collect
	// allowed events false". A rule removed meanwhile is not brought back.
	// ErrNothingToChange, with nothing written or recorded, when the rule
	// already is as asked. ErrInvalidArgument for the REMOVE policy, the CEL
	// policy without an expression, an expression with any other policy or
	// one Santa would not compile, an expiry on a rule that is not a machine
	// rule, and a machine rule that has expired or is being removed.
	// ErrNotFound when there is no such rule. ErrCollectionNotKept when a
	// group rule was changed and recorded but is no longer collecting.
	UpdateRule(ctx context.Context, actor Actor, target RuleTarget, ruleType RuleType, identifier string, change RuleChange) error
	// SetRuleCollection sets or clears CollectAllowedEvents on a global,
	// machine or group rule, as rudolph rule update --collect-allowed-events
	// does, so that the allowed executions it matches are stored (or no
	// longer are). ErrNothingToChange when the rule already is as asked;
	// ErrNotFound when there is no such rule, the machine rule has expired or
	// the group is not registered. Only an allowing group rule (ALLOWLIST,
	// ALLOWLIST_COMPILER) can be flagged: any other is ErrInvalidArgument.
	// Clearing is accepted whatever the policy.
	SetRuleCollection(ctx context.Context, actor Actor, target RuleTarget, ruleType RuleType, identifier string, collect bool) error
	// MoveMachineRules copies every machine rule in force on one Mac to
	// another, as stored (policy, messages, CEL expression, description,
	// expiry and collection), recording rule.add on the new Mac for each, and
	// with remove then removes each from the old Mac as rudolph rule remove
	// does. A rule the new Mac already has exactly as stored (policy, expiry,
	// custom message and URL, CEL expression, notification app name and event
	// detail button label) is not copied again. It returns how many rules it
	// copied. Everything is checked before anything is written: the same Mac,
	// a Mac with no rules in force, more than MaxMovedRules of them, or a rule
	// the new Mac has that differs in any of those is ErrInvalidArgument
	// naming it; a new Mac Rudolph has nothing for is ErrNotFound. A failure
	// after something was written is a *PartialMoveError.
	MoveMachineRules(ctx context.Context, actor Actor, from, to string, remove bool) (int, error)
	// SetTemporaryMode sends mode to the Mac instead of its usual mode until
	// until, which must be between a minute and 30 days ahead.
	SetTemporaryMode(ctx context.Context, actor Actor, machineID string, mode ClientMode, until time.Time) error
	// EndTemporaryMode ends a Mac's temporary mode now. Nothing is written or
	// recorded when it has none.
	EndTemporaryMode(ctx context.Context, actor Actor, machineID string) error
	// CreateGroup registers a group, as rudolph group create does, and
	// returns its name normalised (lower case, trimmed). An empty or reserved
	// name, one over 128 bytes, an existing group and more than 64 groups are
	// refused with ErrInvalidArgument.
	CreateGroup(ctx context.Context, actor Actor, name, description string, acceptReported bool) (string, error)
	// UpdateGroup changes a group's description and whether Macs that report
	// it are members, as rudolph group update does. A nil field is left as it
	// is, and only the fields that differ from the group's are written and
	// recorded; when none do it is ErrNothingToChange. ErrNotFound when the
	// group is not registered.
	UpdateGroup(ctx context.Context, actor Actor, name string, description *string, acceptReported *bool) error
	// DeleteGroup deletes a group, as rudolph group delete does. A group with
	// rules is refused unless force, which deletes its rules too. ErrNotFound
	// when the group is not registered.
	DeleteGroup(ctx context.Context, actor Actor, name string, force bool) error
	// AssignGroup assigns a registered group to a Mac, as rudolph group add
	// does.
	AssignGroup(ctx context.Context, actor Actor, machineID, group string) error
	// UnassignGroup removes a group assigned to a Mac, as rudolph group
	// remove does. Groups the Mac reports are not affected.
	UnassignGroup(ctx context.Context, actor Actor, machineID, group string) error
	// UpdateMachineConfig changes a Mac's own configuration, as rudolph
	// config update --machine does: the given settings are written, even when
	// they equal the stored or global value, and the inherited ones removed,
	// so the Mac follows the global config for them again. A running
	// temporary mode is left alone. An empty change is ErrNothingToChange;
	// ErrNotFound when Rudolph has nothing for the Mac.
	UpdateMachineConfig(ctx context.Context, actor Actor, machineID string, change ConfigChange) error
	// UpdateGlobalConfig changes the global configuration, as rudolph config
	// update --global does. Nothing can be inherited, and clean syncs are per
	// Mac. A client mode other than MONITOR moves every Mac without its own:
	// the caller must have had it confirmed, as the store confirms it to
	// Rudolph. An empty change is ErrNothingToChange.
	UpdateGlobalConfig(ctx context.Context, actor Actor, change ConfigChange) error
	// SetGroupClientMode sets a group's client mode, or removes it when mode
	// is "", as rudolph config update --group (or --ungrouped) does, recording
	// config.update. UngroupedGroup is registered first when it is not, as
	// Rudolph does. The caller must have had LOCKDOWN and STANDALONE
	// confirmed, as the CLI's --confirm-group-lockdown does. ErrNotFound when
	// the group is not registered; ErrNothingToChange when it already has the
	// mode (or none, when removing).
	SetGroupClientMode(ctx context.Context, actor Actor, group string, mode ClientMode) error
	// SetGroupFileAccessOverride sets a group's file access override (one of
	// FileAccessActions), or removes it when action is "", as rudolph config
	// update --group (or --ungrouped) --override-file-access-action does,
	// recording config.update. The rest is as for SetGroupClientMode, and no
	// value needs confirming.
	SetGroupFileAccessOverride(ctx context.Context, actor Actor, group string, action string) error
	// UpdateGroupSettings changes a group's client mode, its file access
	// override or both in one write with one config.update entry, as a single
	// rudolph config update --group does, so a change to both is never half
	// applied or half recorded. A setting the group already has as asked is
	// left out of the write and the entry; when that leaves nothing it is
	// ErrNothingToChange. Otherwise as SetGroupClientMode and
	// SetGroupFileAccessOverride, which are this with one setting.
	UpdateGroupSettings(ctx context.Context, actor Actor, group string, change GroupSettingsChange) error
	// SetFleetHoliday raises the fleet job's stale threshold to staleDays
	// through until (a UTC date, YYYY-MM-DD, inclusive), replacing any
	// holiday stored, as rudolph fleet holiday does, recording
	// fleet.holiday. The normal threshold is left as it is. Rudolph's
	// refusals are ErrInvalidArgument with its message: days outside 1 to
	// 365 or below the normal threshold, or a last day that is not a date,
	// is in the past or is more than 366 days ahead.
	SetFleetHoliday(ctx context.Context, actor Actor, staleDays int, until string) error
	// EndFleetHoliday removes the stored holiday, in force or lapsed, as
	// rudolph fleet holiday --end does. ErrNothingToChange, with nothing
	// written or recorded, when none is stored.
	EndFleetHoliday(ctx context.Context, actor Actor) error
	// SetMinSantaVersion stores the minimum Santa version (a release, or
	// "off"), as rudolph fleet min-santa-version does, recording
	// fleet.min-santa-version on the fleet with the CLI's summary.
	// Rudolph's refusal is ErrInvalidArgument with its message.
	SetMinSantaVersion(ctx context.Context, actor Actor, version string) error
	// ClearMinSantaVersion removes the stored minimum Santa version, so
	// Rudolph's default applies again, as rudolph fleet min-santa-version
	// --default does. ErrNothingToChange, with nothing written or recorded,
	// when none is stored.
	ClearMinSantaVersion(ctx context.Context, actor Actor) error
	// AssignCohort assigns group to each of the Macs, which must be Ready in
	// the fleet's readiness list of snapshot, recording group.add for each as
	// AssignGroup does, and returns how many it assigned. Everything is
	// checked before anything is written: no Macs or more than MaxCohortMacs,
	// a snapshot ID that is not one, the reserved group, a group without a
	// LOCKDOWN or STANDALONE client mode, or a Mac that is not Ready in that
	// snapshot is ErrInvalidArgument (naming the Mac); a group that is not
	// registered is ErrNotFound; a snapshot older than MaxCohortSnapshotAge
	// is ErrSnapshotTooOld. A failure after a Mac was assigned is a
	// *PartialCohortError.
	AssignCohort(ctx context.Context, actor Actor, snapshot, group string, machineIDs []string) (int, error)
	// RequestFleetRun starts Rudolph's fleet job with start, at most once
	// every FleetRunInterval. It refuses with a *FleetRunTooSoonError, calling
	// no start and recording nothing, while the last request or the current
	// snapshot (FleetSummary.GeneratedAt) is younger than that at now; a
	// refusal for the snapshot writes nothing. Otherwise it marks the request
	// with a conditional write, which only one of several requests at once
	// wins, and the winner calls start, holding no lock meanwhile. When start
	// fails its error is returned wrapped with ErrFleetRunNotStarted; the
	// marker stays, so a job that cannot be started is not asked for again
	// and again, and nothing is recorded. A run that started is recorded as
	// fleet.run on the fleet.
	RequestFleetRun(ctx context.Context, actor Actor, now time.Time, start func(context.Context) error) error
	// RequestRankerRun starts Rudolph's ranker with start, at most once every
	// RankerRunInterval, exactly as RequestFleetRun starts the fleet job but
	// with a guard of its own, so neither run refuses the other. It refuses
	// with a *RankerRunTooSoonError while the last ranker request or the
	// current top lists (the GeneratedAt of the blocked list over 1 day, the
	// first pointer a ranker run moves) are younger than that at now. A start
	// that fails is wrapped with ErrRankerRunNotStarted and keeps the marker;
	// a run that started is recorded as ranker.run on the ranker.
	RequestRankerRun(ctx context.Context, actor Actor, now time.Time, start func(context.Context) error) error
}

// GroupSettingsChange is a change to a group's settings. A nil setting is left
// as it is; one pointing at "" is removed, so the group's Macs follow their
// own or the global setting again.
type GroupSettingsChange struct {
	ClientMode         *ClientMode
	FileAccessOverride *string
}

// ConfigChange is a change to a global or machine configuration. A nil
// setting is left as it is. Settings are named as in Config; Inherit lists
// settings by Rudolph's attribute names (as InheritableSettings), and only a
// Mac's configuration inherits. USB settings are left out, as in Config.
type ConfigChange struct {
	ClientMode                *ClientMode
	AllowedPathRegex          *string
	BlockedPathRegex          *string
	BatchSize                 *int
	EnableBundles             *bool
	EnableTransitiveRules     *bool
	FullSyncInterval          *int
	UploadLogsURL             *string
	EnableAllEventUpload      *bool
	DisableUnknownEventUpload *bool
	OverrideFileAccessAction  *string
	EventDetailURL            *string
	EventDetailText           *string
	// CleanSync true requests one clean sync of a Mac; false cancels a
	// request.
	CleanSync *bool
	Inherit   []string
}

// IsEmpty reports whether the change asks for nothing.
func (c ConfigChange) IsEmpty() bool {
	return c.ClientMode == nil && c.AllowedPathRegex == nil && c.BlockedPathRegex == nil && c.BatchSize == nil &&
		c.EnableBundles == nil && c.EnableTransitiveRules == nil && c.FullSyncInterval == nil && c.UploadLogsURL == nil &&
		c.EnableAllEventUpload == nil && c.DisableUnknownEventUpload == nil && c.OverrideFileAccessAction == nil &&
		c.EventDetailURL == nil && c.EventDetailText == nil && c.CleanSync == nil && len(c.Inherit) == 0
}

// InheritableSettings are the attribute names of the settings a Mac's
// configuration can inherit from here: Rudolph's, without the USB settings.
var InheritableSettings = []string{
	"ClientMode", "AllowedPathRegex", "BlockedPathRegex", "BatchSize", "EnableBundles", "EnableTransitiveRules",
	"FullSyncInterval", "UploadLogsUrl", "EnableAllEventUpload", "DisableUnknownEventUpload",
	"OverrideFileAccessAction", "EventDetailURL", "EventDetailText",
}

// FileAccessActions lists the override file access actions, as Santa names
// them.
var FileAccessActions = []string{"NONE", "AUDIT_ONLY", "DISABLE"}
