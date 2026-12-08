// Package clicmd builds Rudolph CLI commands for operators to copy from the web
// view. The strings are a contract with Rudolph's CLI: Rudolph runs every line of
// testdata/webcontract/cli-examples.txt through its command tree (a read as it
// is, a write as a dry run, a command that needs santactl parsed only).
//
// Identifiers come from Macs, so each is checked against its type's shape and no
// command is built for one that does not fit; every argument from a Mac is
// single-quoted as well, so a shell never splits or expands it.
package clicmd

import (
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/airbnb/rudolph/pkg/model/fleethealth"

	"github.com/turquoise-turtle/rudolph-web/internal/store"
	"github.com/turquoise-turtle/rudolph-web/internal/textsafe"
)

var (
	sha256Re       = regexp.MustCompile(`^[0-9a-f]{64}$`)
	cdhashRe       = regexp.MustCompile(`^[0-9a-f]{40}$`)
	teamIDRe       = regexp.MustCompile(`^[A-Z0-9]{10}$`)
	signingIDRe    = regexp.MustCompile(`^(?:[A-Z0-9]{10}|platform):[A-Za-z0-9][A-Za-z0-9._-]{0,254}$`)
	machineRe      = regexp.MustCompile(`^[0-9A-Fa-f]{8}-[0-9A-Fa-f]{4}-[0-9A-Fa-f]{4}-[0-9A-Fa-f]{4}-[0-9A-Fa-f]{12}$`)
	durationRe     = regexp.MustCompile(`^[1-9][0-9]{0,4}[smh]$`)
	plainReleaseRe = regexp.MustCompile(`^[0-9.]+$`)
	// The environment name is written unquoted after ENV=, so it must not need quoting.
	envRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,63}$`)
	// A rules file is named by the page, never by a person, and is written
	// unquoted: a plain name in the working directory, .csv or .json as the
	// CLI tells the format from the extension.
	rulesFileRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,63}\.(csv|json)$`)
)

// maxAuditDays is how far back `rudolph audit` reads (Rudolph's
// audit.MaxLookback, 400 days); it refuses an older --since.
const maxAuditDays = 400

// Builder renders commands for one Rudolph environment.
type Builder struct {
	prefix string
	ok     bool
}

// New returns a Builder whose commands start with ENV=<env>, or with plain
// `rudolph` when env is empty. An env that would need quoting builds nothing.
func New(env string) Builder {
	switch {
	case env == "":
		return Builder{prefix: "rudolph", ok: true}
	case envRe.MatchString(env):
		return Builder{prefix: "ENV=" + env + " rudolph", ok: true}
	default:
		return Builder{}
	}
}

// Target is where a rule applies: globally, on one Mac, or in a group.
type Target struct {
	kind    string // "global", "machine" or "group"
	value   string
	expires string
}

// Global targets every Mac.
func Global() Target { return Target{kind: "global"} }

// Machine targets one Mac; expires (a duration such as "24h") is added to
// rules it creates, and may be empty.
func Machine(id, expires string) Target { return Target{kind: "machine", value: id, expires: expires} }

// Group targets a registered group, or Macs in no group for store.UngroupedGroup.
func Group(name string) Target { return Target{kind: "group", value: name} }

// quote single-quotes s for a POSIX shell.
func quote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

func validMachine(id string) bool { return machineRe.MatchString(id) }

// validGroup refuses an empty group name, and one with characters the page
// shows as escapes: a copied command would no longer name the group.
func validGroup(name string) bool {
	return name != "" && strings.IndexFunc(name, textsafe.Invisible) < 0
}

// ruleTypeArg returns the CLI's name for t and the identifier normalised for
// it, or ok=false when the identifier does not have the type's shape.
func ruleTypeArg(t store.RuleType, id string) (string, string, bool) {
	switch t {
	case store.RuleTypeBinary, store.RuleTypeCertificate:
		id = strings.ToLower(id)
		if !sha256Re.MatchString(id) {
			return "", "", false
		}
		if t == store.RuleTypeBinary {
			return "binary", id, true
		}
		return "certificate", id, true
	case store.RuleTypeCDHash:
		id = strings.ToLower(id)
		return "cdhash", id, cdhashRe.MatchString(id)
	case store.RuleTypeTeamID:
		return "teamid", id, teamIDRe.MatchString(id)
	case store.RuleTypeSigningID:
		return "signingid", id, signingIDRe.MatchString(id)
	}
	return "", "", false
}

// targetArgs renders the target flags; withExpiry adds a machine target's
// --expires.
func targetArgs(tg Target, withExpiry bool) (string, bool) {
	switch tg.kind {
	case "global":
		return "--global", true
	case "machine":
		if !validMachine(tg.value) {
			return "", false
		}
		s := "--machine " + quote(tg.value)
		if withExpiry && tg.expires != "" {
			if !durationRe.MatchString(tg.expires) {
				return "", false
			}
			s += " --expires " + tg.expires
		}
		return s, true
	case "group":
		if tg.value == store.UngroupedGroup {
			return "--ungrouped", true
		}
		if !validGroup(tg.value) {
			return "", false
		}
		return "--group " + quote(tg.value), true
	}
	return "", false
}

func (b Builder) join(parts ...string) (string, bool) {
	if !b.ok {
		return "", false
	}
	return b.prefix + " " + strings.Join(parts, " "), true
}

func (b Builder) rule(verb string, t store.RuleType, id string, tg Target, withExpiry bool, extra ...string) (string, bool) {
	typ, id, ok := ruleTypeArg(t, id)
	if !ok {
		return "", false
	}
	target, ok := targetArgs(tg, withExpiry)
	if !ok {
		return "", false
	}
	parts := append([]string{"rule", verb, "-t", typ, "-i", quote(id), target}, extra...)
	return b.join(append(parts, "--yes")...)
}

// Rule creates a rule: verb is "allow" or "deny".
func (b Builder) Rule(verb string, t store.RuleType, id string, tg Target) (string, bool) {
	if verb != "allow" && verb != "deny" {
		return "", false
	}
	return b.rule(verb, t, id, tg, true)
}

// CollectAllowedEvents turns collection of allowed executions on or off for an
// existing global, machine or group rule.
func (b Builder) CollectAllowedEvents(t store.RuleType, id string, tg Target, on bool) (string, bool) {
	flag := "--collect-allowed-events=false"
	if on {
		flag = "--collect-allowed-events=true"
	}
	return b.rule("update", t, id, tg, false, flag)
}

// Remove removes a global, group or machine rule.
func (b Builder) Remove(t store.RuleType, id string, tg Target) (string, bool) {
	return b.rule("remove", t, id, tg, false)
}

// MachineRules lists one Mac's rules.
func (b Builder) MachineRules(machineID string) (string, bool) {
	if !validMachine(machineID) {
		return "", false
	}
	return b.join("rules", "--machine", quote(machineID))
}

// ConfigGet shows one Mac's configuration.
func (b Builder) ConfigGet(machineID string) (string, bool) {
	if !validMachine(machineID) {
		return "", false
	}
	return b.join("config", "get", "--machine", quote(machineID))
}

// TemporaryMode puts one Mac in mode for a duration such as "2h".
func (b Builder) TemporaryMode(machineID string, mode store.ClientMode, duration string) (string, bool) {
	var m string
	switch mode {
	case store.ClientModeMonitor:
		m = "monitor"
	case store.ClientModeLockdown:
		m = "lockdown"
	case store.ClientModeStandalone:
		m = "standalone"
	default:
		return "", false
	}
	if !validMachine(machineID) || !durationRe.MatchString(duration) {
		return "", false
	}
	return b.join("config", "update", "--machine", quote(machineID), "-c", m, "--for", duration, "--yes")
}

// EndTemporaryMode returns one Mac to its usual mode.
func (b Builder) EndTemporaryMode(machineID string) (string, bool) {
	if !validMachine(machineID) {
		return "", false
	}
	return b.join("config", "update", "--machine", quote(machineID), "--end-temporary-mode", "--yes")
}

// GroupAdd assigns one Mac to a group.
func (b Builder) GroupAdd(machineID, group string) (string, bool) {
	if !validMachine(machineID) || !validGroup(group) || group == store.UngroupedGroup {
		return "", false
	}
	return b.join("group", "add", "--machine", quote(machineID), quote(group), "--yes")
}

// GroupFileAccessOverride sets a group's file access override (one of
// store.FileAccessActions), or removes it when action is "", so the group's
// Macs follow their own or the global override again. Rudolph's
// cli-examples.txt has no line for it; the format is its docs/cli.md's, with
// the value in lower case as there.
func (b Builder) GroupFileAccessOverride(group, action string) (string, bool) {
	target, ok := targetArgs(Group(group), false)
	if !ok {
		return "", false
	}
	if action == "" {
		return b.join("config", "update", target, "--inherit", "override-file-access-action", "--yes")
	}
	if !slices.Contains(store.FileAccessActions, action) {
		return "", false
	}
	return b.join("config", "update", target, "--override-file-access-action", strings.ToLower(action), "--yes")
}

// FleetMinSantaVersion sets the minimum Santa version: a release, off, or
// with version "" the default again (--default). The value is checked and
// normalised by Rudolph's own rule, so nothing is built for one its CLI would
// refuse. Rudolph's cli-examples.txt has no line for it; the format is its
// docs/cli.md's.
func (b Builder) FleetMinSantaVersion(version string) (string, bool) {
	if version == "" {
		return b.join("fleet", "min-santa-version", "--default", "--yes")
	}
	checked, err := fleethealth.ValidateMinSantaVersion(version)
	if err != nil {
		return "", false
	}
	// Rudolph accepts a release with a suffix in any printable ASCII, which a
	// shell could split or expand; plain digits and dots, and off, need no
	// quoting.
	if checked != fleethealth.MinSantaVersionOff && !plainReleaseRe.MatchString(checked) {
		checked = quote(checked)
	}
	return b.join("fleet", "min-santa-version", checked, "--yes")
}

// ruleTypeName is the CLI's name for t.
func ruleTypeName(t store.RuleType) (string, bool) {
	switch t {
	case store.RuleTypeBinary:
		return "binary", true
	case store.RuleTypeCertificate:
		return "certificate", true
	case store.RuleTypeCDHash:
		return "cdhash", true
	case store.RuleTypeTeamID:
		return "teamid", true
	case store.RuleTypeSigningID:
		return "signingid", true
	}
	return "", false
}

// Info shows what the CLI is pointed at and, on a Mac running Santa, that
// Mac's own state.
func (b Builder) Info() (string, bool) { return b.join("info") }

// RuleFromFile creates a rule (verb "allow" or "deny") for the application
// or binary at path on the Mac the command is run on: the CLI asks santactl
// there for the identifier of type t, which cannot be a CDHash (the CLI
// refuses one with a file). The path is quoted whatever it holds.
// Only an absolute path builds a command: a relative one would depend on
// where the command is pasted, and one starting with a dash would be read as
// an option. One with a character a page cannot show builds nothing either,
// as the copied command would not name the file the page appears to.
func (b Builder) RuleFromFile(verb string, t store.RuleType, path string, tg Target) (string, bool) {
	if verb != "allow" && verb != "deny" {
		return "", false
	}
	typ, ok := ruleTypeName(t)
	if !ok || t == store.RuleTypeCDHash || !strings.HasPrefix(path, "/") || strings.IndexFunc(path, textsafe.Invisible) >= 0 {
		return "", false
	}
	target, ok := targetArgs(tg, true)
	if !ok {
		return "", false
	}
	return b.join("rule", verb, "-t", typ, "-f", quote(path), target, "--yes")
}

// RulesExport writes the global rules to file, CSV or JSON by its extension.
func (b Builder) RulesExport(file string) (string, bool) {
	if !rulesFileRe.MatchString(file) {
		return "", false
	}
	return b.join("rules", "export", "-f", file)
}

// RulesImport creates or replaces the global rules in file; with dryRun it
// only lists what the import would do.
func (b Builder) RulesImport(file string, dryRun bool) (string, bool) {
	if !rulesFileRe.MatchString(file) {
		return "", false
	}
	return b.join("rules", "import", "-f", file, approval(dryRun))
}

// MachineForget removes everything Rudolph stores about one Mac; with dryRun
// it only lists what would be removed. The machine ID may be in either case:
// the CLI finds the spelling it is stored under.
func (b Builder) MachineForget(machineID string, dryRun bool) (string, bool) {
	if !validMachine(machineID) {
		return "", false
	}
	return b.join("machine", "forget", "--machine", quote(machineID), approval(dryRun))
}

// approval is the flag that makes a writing command list what it would do,
// or do it without asking.
func approval(dryRun bool) string {
	if dryRun {
		return "--dry-run"
	}
	return "--yes"
}

// BackfillPolicyIndex adds the policy index attribute to global rules written
// before it existed. It asks nothing and can be run again.
func (b Builder) BackfillPolicyIndex() (string, bool) {
	return b.join("rules", "backfill-policy-index")
}

// RebuildGroupMembers rebuilds the index of each group's Macs.
func (b Builder) RebuildGroupMembers() (string, bool) {
	return b.join("group", "members", "--rebuild", "--yes")
}

// Repair checks the table for rows left behind by interrupted writes; as
// built here it reports and changes nothing.
func (b Builder) Repair() (string, bool) { return b.join("repair") }

// AuditSince lists the audit trail of the last days days, at most 400.
func (b Builder) AuditSince(days int) (string, bool) {
	if days < 1 || days > maxAuditDays {
		return "", false
	}
	return b.join("audit", "--since", strconv.Itoa(days)+"d")
}
