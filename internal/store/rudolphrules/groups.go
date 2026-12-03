package rudolphrules

import (
	"fmt"
	"slices"
	"strconv"
	"strings"
	"unicode"

	"github.com/airbnb/rudolph/pkg/model/groups"
	"github.com/airbnb/rudolph/pkg/model/machineconfiguration"
	"github.com/airbnb/rudolph/pkg/model/rules"
	"github.com/airbnb/rudolph/pkg/types"
	dynamotypes "github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
	"golang.org/x/text/unicode/norm"

	"github.com/turquoise-turtle/rudolph-web/internal/store"
	"github.com/turquoise-turtle/rudolph-web/internal/textsafe"
)

// MaxGroups is how many groups Rudolph registers, the reserved group of Macs
// in no group not included.
const MaxGroups = groups.MaxGroups

// GroupName normalises the name of a new group as Rudolph's groups.Normalise
// does (Unicode NFC, trimmed, lower case), refusing what it refuses: empty,
// "." or "..", control characters, over 128 bytes, or the reserved "rudolph:"
// prefix. It also refuses every character that renders as nothing or hides or
// reorders text (textsafe.HasHidden: default-ignorable code points, variation
// selectors including the emoji presentation selector, and blank-looking
// characters such as the Hangul fillers), keeping only the zero-width
// (non-)joiners. "ops" with a variation selector after it looks like "ops"
// while being another group (stored-XSS review, 2026-11-18; owner approved
// 2026-11-19). It checks them itself so the view refuses them whatever Rudolph
// version it is built against.
func GroupName(name string) (string, error) {
	if isUngrouped(name) {
		return "", store.Invalid("the group of Macs in no group is Rudolph's own: a Mac is in it while it is in no other group")
	}
	// Rudolph trims the name before refusing what is left, so white space round it ("ops\n" from a Mac) is not a
	// hidden character in the name.
	if textsafe.HasHidden(strings.TrimSpace(norm.NFC.String(name))) {
		return "", store.Invalid("a group name cannot contain invisible or blank-looking characters (such as bidi, zero-width or variation selector characters)")
	}
	n, err := groups.Normalise(name)
	if err != nil {
		return "", store.Invalid("%v", err)
	}
	return n, nil
}

// ExistingGroupName normalises the name of a registered group to update or
// delete, as the CLI's groups.NormaliseTarget does, but refuses the group of
// Macs in no group, which has no settings and is never deleted from here.
func ExistingGroupName(name, doing string) (string, error) {
	if isUngrouped(name) {
		return "", store.Invalid("the group of Macs in no group cannot be %s", doing)
	}
	return RegisteredGroupName(name)
}

// RegisteredGroupName normalises the name of a group that should already be
// registered (to assign, unassign, change or delete it, or to target its
// rules) as GroupName does, except that it accepts the characters GroupName
// refuses: a group registered before they were refused must still be
// managed, and a name that is not registered is refused by the write itself.
//
// A Rudolph version that refuses such characters in groups.Normalise would
// refuse the name here too, so the rest of the name is checked without them
// and the name itself is only trimmed and lower-cased. That leaves out
// Unicode NFC, which the name already had when it was registered; it comes
// back from the page's forms as stored.
func RegisteredGroupName(name string) (string, error) {
	if isUngrouped(name) {
		return "", store.Invalid("the group of Macs in no group is Rudolph's own: a Mac is in it while it is in no other group")
	}
	n, err := registeredName(name)
	if err != nil {
		return "", store.Invalid("%v", err)
	}
	return n, nil
}

func registeredName(name string) (string, error) {
	if !textsafe.HasHidden(name) {
		return groups.Normalise(name)
	}
	if _, err := groups.Normalise(strings.Map(dropHidden, name)); err != nil {
		return "", err
	}
	n := strings.ToLower(strings.TrimSpace(name))
	if len(n) > groups.MaxNameBytes {
		return "", fmt.Errorf("a group name is at most %d bytes", groups.MaxNameBytes)
	}
	return n, nil
}

// dropHidden drops what GroupName refuses and every format character,
// joiners included, in case groups.Normalise refuses them all. Control
// characters are kept for groups.Normalise to refuse, as a registered name
// never had one.
func dropHidden(r rune) rune {
	if !unicode.IsControl(r) && (textsafe.Hidden(r) || unicode.Is(unicode.Cf, r)) {
		return -1
	}
	return r
}

func isUngrouped(name string) bool {
	return strings.ToLower(strings.TrimSpace(name)) == groups.Ungrouped
}

// GroupExists is the refusal to create a group that is already registered.
func GroupExists(name string) error {
	return store.Invalid("there is already a group %q", name)
}

// TooManyGroups is the refusal to create a group beyond Rudolph's limit.
func TooManyGroups() error {
	return store.Invalid("at most %d groups can be registered; delete one first", MaxGroups)
}

// GroupHasRules is the refusal to delete a group with rules without force.
func GroupHasRules(name string, rules int) error {
	return store.Invalid("group %q has %d rules; remove them first, or tick \"also delete its rules\" to delete them with the group", name, rules)
}

// NotRegistered is the refusal to assign a group that is not registered.
func NotRegistered(name string) error {
	return store.Invalid("there is no group %q; create it first", name)
}

// GroupChanges keeps the fields of an update that differ from the group as
// it is; both nil means nothing would change.
func GroupChanges(current store.Group, description *string, acceptReported *bool) (*string, *bool) {
	if description != nil && *description == current.Description {
		description = nil
	}
	if acceptReported != nil && *acceptReported == current.AcceptReported {
		acceptReported = nil
	}
	return description, acceptReported
}

// reportedText says whether Macs that report a group are members, in the
// CLI's words.
func reportedText(accept bool) string {
	if accept {
		return "count as members"
	}
	return "are ignored (only assigned Macs are members)"
}

// CreateGroupSummary is the CLI's audit summary of group create.
func CreateGroupSummary(name, description string, acceptReported bool) string {
	return fmt.Sprintf("created group %s, description %q, Macs that report it %s", name, description, reportedText(acceptReported))
}

// UpdateGroupSummary is the CLI's audit summary of group update, naming the
// fields that are not nil.
func UpdateGroupSummary(name string, description *string, acceptReported *bool) string {
	var changes []string
	if description != nil {
		changes = append(changes, fmt.Sprintf("description %q", *description))
	}
	if acceptReported != nil {
		changes = append(changes, "Macs that report it "+reportedText(*acceptReported))
	}
	return fmt.Sprintf("updated group %s: %s", name, strings.Join(changes, ", "))
}

// DeleteGroupSummary is the CLI's audit summary of group delete; with force
// it says the rules went too, as the CLI does whether or not there were any.
func DeleteGroupSummary(name string, force bool) string {
	summary := "deleted group " + name
	if force {
		summary += " and its rules"
	}
	return summary
}

// PartialDeleteGroupSummary is the CLI's audit summary of a forced group
// delete that failed after deleting some of the group's rules.
func PartialDeleteGroupSummary(name, cause string) string {
	return fmt.Sprintf("deleting group %s and its rules (failed part-way: %s)", name, cause)
}

// AssignGroupSummary is the CLI's audit summary of group add.
func AssignGroupSummary(name string) string { return "assigned group " + name }

// UnassignGroupSummary is the CLI's audit summary of group remove.
func UnassignGroupSummary(name string) string { return "removed assigned group " + name }

// GroupConfigName normalises the name of a group whose client mode is set,
// as the CLI's --group does, or accepts the group of Macs in no group, as its
// --ungrouped does.
func GroupConfigName(name string) (string, error) {
	return GroupTargetName(name)
}

// GroupTargetName normalises a group a rule or setting targets, as the CLI's
// groups.NormaliseTarget does: the group of Macs in no group, or a registered
// group (RegisteredGroupName).
func GroupTargetName(name string) (string, error) {
	n, err := targetName(name)
	if err != nil {
		return "", store.Invalid("%v", err)
	}
	return n, nil
}

func targetName(name string) (string, error) {
	if isUngrouped(name) {
		return groups.NormaliseTarget(name)
	}
	return registeredName(name)
}

// GroupClientMode checks a group's client mode as the CLI's config update
// --group does; "" is nil, removing the group's mode.
func GroupClientMode(mode store.ClientMode) (*types.ClientMode, error) {
	if mode == "" {
		return nil, nil
	}
	m, err := ClientMode(mode)
	if err != nil {
		return nil, err
	}
	return &m, nil
}

// GroupSettings is a checked change to a group's settings.
type GroupSettings struct {
	Actor string
	// Group is the group's name, normalised.
	Group string
	// Change is the change as Rudolph's groups.ChangeSettings takes it.
	Change groups.SettingsChange
}

// CheckGroupSettings checks a change to a group's client mode and file access
// override as the CLI's config update --group does. The override must be one
// of store.FileAccessActions exactly: the legacy spellings Rudolph still
// reads are not written from here. A change that names no setting is
// store.ErrNothingToChange.
func CheckGroupSettings(actor store.Actor, group string, change store.GroupSettingsChange) (GroupSettings, error) {
	who, err := actor.AuditName()
	if err != nil {
		return GroupSettings{}, err
	}
	name, err := GroupConfigName(group)
	if err != nil {
		return GroupSettings{}, err
	}
	checked := GroupSettings{Actor: who, Group: name}
	if change.ClientMode != nil {
		mode, err := GroupClientMode(*change.ClientMode)
		if err != nil {
			return GroupSettings{}, err
		}
		checked.Change.ClientMode, checked.Change.RemoveClientMode = mode, mode == nil
	}
	if change.FileAccessOverride != nil {
		switch action := *change.FileAccessOverride; {
		case action == "":
			checked.Change.RemoveFileAccessAction = true
		case slices.Contains(store.FileAccessActions, action):
			a := types.FileAccessAction(action)
			checked.Change.FileAccessAction = &a
		default:
			return GroupSettings{}, store.Invalid("unknown file access action; must be NONE, AUDIT_ONLY or DISABLE")
		}
	}
	if change.ClientMode == nil && change.FileAccessOverride == nil {
		return GroupSettings{}, fmt.Errorf("%w: no group setting to change was given", store.ErrNothingToChange)
	}
	return checked, nil
}

// WithoutUnchanged leaves out of a change the settings the group already has
// as asked: mode and action are what it has now, and the has flags say
// whether anything is stored for each, decodable or not. A stored value
// Rudolph cannot decode counts as none, but is still worth removing or
// replacing. ok is false when nothing is left to change.
func (g GroupSettings) WithoutUnchanged(mode types.ClientMode, hasMode, modeStored bool, action types.FileAccessAction, hasAction, actionStored bool) (GroupSettings, bool) {
	c := &g.Change
	if (c.ClientMode != nil && hasMode && *c.ClientMode == mode) || (c.RemoveClientMode && !modeStored) {
		c.ClientMode, c.RemoveClientMode = nil, false
	}
	if (c.FileAccessAction != nil && hasAction && *c.FileAccessAction == action) || (c.RemoveFileAccessAction && !actionStored) {
		c.FileAccessAction, c.RemoveFileAccessAction = nil, false
	}
	return g, c.ClientMode != nil || c.RemoveClientMode || c.FileAccessAction != nil || c.RemoveFileAccessAction
}

// GroupSettingsSummary is the CLI's audit summary of a change to a group's
// settings (updateGroupConfig in internal/cli/config/config-group.go):
// "ClientMode=LOCKDOWN", "OverrideFileAccessAction inherited", or both in one
// entry, such as "ClientMode=MONITOR, OverrideFileAccessAction=DISABLE".
func GroupSettingsSummary(change groups.SettingsChange) string {
	request := machineconfiguration.MachineConfigurationUpdateRequest{ClientMode: change.ClientMode, OverrideFileAccessAction: change.FileAccessAction}
	if change.RemoveClientMode {
		request.Inherit = append(request.Inherit, "ClientMode")
	}
	if change.RemoveFileAccessAction {
		request.Inherit = append(request.Inherit, "OverrideFileAccessAction")
	}
	return ConfigUpdateSummary(request)
}

// MachineGroupClientMode is the client mode a Mac gets from its groups, and
// the group it comes from, as Rudolph's groups.MachineClientMode works it out
// from the registered groups: the strictest mode among the Mac's effective
// groups (assigned, and reported ones that count), or the ungrouped group's
// when it is in none. "" when none of them has a mode.
func MachineGroupClientMode(registered []store.Group, assigned, reported []string) (store.ClientMode, string) {
	registry := &groups.Registry{Groups: make(map[string]groups.Entry, len(registered))}
	modes := make(map[string]store.ClientMode, len(registered))
	for _, g := range registered {
		entry := groups.Entry{Description: g.Description, AcceptReported: g.AcceptReported}
		if m, err := ClientMode(g.ClientMode); err == nil {
			entry.ClientMode = &groups.StoredClientMode{}
			// Cannot fail: it only keeps the value.
			_ = entry.ClientMode.UnmarshalDynamoDBAttributeValue(&dynamotypes.AttributeValueMemberN{Value: strconv.Itoa(int(m))})
			modes[g.Name] = g.ClientMode
		}
		registry.Groups[g.Name] = entry
	}
	_, group, ok := groups.StrictestClientMode(registry, groups.Effective(registry, &groups.MachineGroups{Assigned: assigned, Reported: reported}))
	if !ok {
		return "", ""
	}
	return modes[group], group
}

// MachineEffectiveGroups are the groups whose rules a Mac gets, sorted, as
// Rudolph's groups.Effective works them out from the registered groups: its
// assigned groups that are registered and its reported ones that are
// registered and count reported membership, or only the ungrouped group when
// there are none (even when that group is not registered and so has no
// rules).
func MachineEffectiveGroups(registered []store.Group, assigned, reported []string) []string {
	registry := &groups.Registry{Groups: make(map[string]groups.Entry, len(registered))}
	for _, g := range registered {
		registry.Groups[g.Name] = groups.Entry{Description: g.Description, AcceptReported: g.AcceptReported}
	}
	return groups.Effective(registry, &groups.MachineGroups{Assigned: assigned, Reported: reported})
}

// MachineGroupFileAccessOverride is the file access override a Mac gets from
// its groups, and the group it comes from, as Rudolph's
// groups.MachineFileAccessOverride works it out from the registered groups:
// the most relaxed override among the Mac's effective groups (between equal
// ones, the group whose name sorts first), or the ungrouped group's when it
// is in none. "" when none of them has an override.
func MachineGroupFileAccessOverride(registered []store.Group, assigned, reported []string) (string, string) {
	registry := &groups.Registry{Groups: make(map[string]groups.Entry, len(registered))}
	for _, g := range registered {
		entry := groups.Entry{Description: g.Description, AcceptReported: g.AcceptReported}
		if g.FileAccessOverride != "" {
			entry.OverrideFileAccessAction = &groups.StoredFileAccessAction{}
			// Cannot fail: it only keeps the value.
			_ = entry.OverrideFileAccessAction.UnmarshalDynamoDBAttributeValue(&dynamotypes.AttributeValueMemberS{Value: g.FileAccessOverride})
		}
		registry.Groups[g.Name] = entry
	}
	action, group, ok := groups.MachineFileAccessOverride(registry, &groups.MachineGroups{Assigned: assigned, Reported: reported})
	if !ok {
		return "", ""
	}
	return string(action), group
}

// GroupRuleSet is one of a Mac's groups and its rules in force, as
// ResolveGroupRules takes them.
type GroupRuleSet struct {
	Group string
	Rules []store.Rule
}

// RuleKey is what Rudolph's precedence works on: rules compete only when
// both their type and identifier match.
type RuleKey struct {
	RuleType   store.RuleType
	Identifier string
}

// GroupRuleWinner is the group whose rule a Mac gets for a key, and that
// rule's policy.
type GroupRuleWinner struct {
	Group  string
	Policy store.Policy
}

// ResolveGroupRules returns, for each type and identifier one of the groups
// has a rule for, the group whose rule the Mac gets, as Rudolph's
// groups.Resolve works it out: the strongest policy, and between equal
// policies the group whose name sorts first. A rule Rudolph would not send
// (a policy or type it does not know, a CEL rule without an expression) wins
// nothing, so a key with only such rules has no entry. The caller leaves out
// rules no longer in force and the keys the Mac's own rules decide.
func ResolveGroupRules(sets []GroupRuleSet) map[RuleKey]GroupRuleWinner {
	in := make([]groups.GroupRules, 0, len(sets))
	for _, set := range sets {
		g := groups.GroupRules{Group: set.Group}
		for _, r := range set.Rules {
			ruleType, err := RuleType(r.RuleType)
			if err != nil {
				continue
			}
			var policy types.Policy
			if err := policy.UnmarshalText([]byte(r.Policy)); err != nil {
				continue
			}
			row := groups.RuleRow{
				SantaRule: rules.SantaRule{RuleType: ruleType, Policy: policy, Identifier: r.Identifier, CELExpr: r.CELExpr},
				Group:     set.Group,
			}
			row.SortKey = rules.RuleSortKeyFromTypeIdentifier(r.Identifier, ruleType)
			g.Rules = append(g.Rules, row)
		}
		in = append(in, g)
	}
	out := map[RuleKey]GroupRuleWinner{}
	for sortKey, row := range groups.Resolve(in, func(string) bool { return false }) {
		ruleType, identifier, ok := RuleFromSortKey(sortKey)
		if !ok {
			continue
		}
		policy, err := row.Policy.MarshalText()
		if err != nil {
			continue
		}
		out[RuleKey{ruleType, identifier}] = GroupRuleWinner{Group: row.Group, Policy: store.Policy(policy)}
	}
	return out
}
