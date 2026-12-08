package clicmd_test

// The commands of the "Useful CLI commands" page, /admin/cli (owner approved). Like every other command the web view
// shows, they are built here with the deployment's cli_env prefix and are lines of the contract
// (testdata/webcontract/cli-examples.txt), which Rudolph's webcommands test runs against its real command tree: reads
// as they are, writes with --dry-run, and `info` and a rule from a file (which need santactl on the Mac) parsed only.
// The values that could be typed or come from a Mac (machine ID, file path) are checked or quoted like the others; the
// file names and durations are the page's own and need no quoting.

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/turquoise-turtle/rudolph-web/internal/clicmd"
	"github.com/turquoise-turtle/rudolph-web/internal/store"
)

// examplePath is the placeholder application the page uses for a rule from a file.
const examplePath = "/Applications/Example.app"

// exportFile is the file name the page's bulk rules commands use.
const exportFile = "global-rules.csv"

// cliPageCommands renders every command of /admin/cli for the contract's example values.
func cliPageCommands(t *testing.T, b clicmd.Builder) []string {
	t.Helper()
	return []string{
		must(t)(b.Info()),
		must(t)(b.RuleFromFile("allow", store.RuleTypeSigningID, examplePath, clicmd.Global())),
		must(t)(b.RulesExport(exportFile)),
		must(t)(b.RulesImport(exportFile, true)),
		must(t)(b.RulesImport(exportFile, false)),
		must(t)(b.MachineForget(machine, true)),
		must(t)(b.MachineForget(machine, false)),
		must(t)(b.BackfillPolicyIndex()),
		must(t)(b.RebuildGroupMembers()),
		must(t)(b.Repair()),
		must(t)(b.AuditSince(400)),
	}
}

func TestCLIPage_ExactCommands(t *testing.T) {
	got := cliPageCommands(t, clicmd.New("prod"))
	want := []string{
		"ENV=prod rudolph info",
		"ENV=prod rudolph rule allow -t signingid -f '/Applications/Example.app' --global --yes",
		"ENV=prod rudolph rules export -f global-rules.csv",
		"ENV=prod rudolph rules import -f global-rules.csv --dry-run",
		"ENV=prod rudolph rules import -f global-rules.csv --yes",
		"ENV=prod rudolph machine forget --machine '" + machine + "' --dry-run",
		"ENV=prod rudolph machine forget --machine '" + machine + "' --yes",
		"ENV=prod rudolph rules backfill-policy-index",
		"ENV=prod rudolph group members --rebuild --yes",
		"ENV=prod rudolph repair",
		"ENV=prod rudolph audit --since 400d",
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("page commands\n got:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	// Without an environment, the operator's own ENV applies.
	if cmd, ok := clicmd.New("").Info(); !ok || cmd != "rudolph info" {
		t.Errorf("no environment: %q, %v", cmd, ok)
	}
	// An environment that would need quoting builds nothing, as for every other command.
	if cmd, ok := clicmd.New("prod; rm -rf ~").Repair(); ok {
		t.Errorf("hostile environment: built %q", cmd)
	}
}

func TestCLIPage_MachineForgetChecksTheMachineID(t *testing.T) {
	b := clicmd.New("prod")
	for _, id := range []string{"", "not-a-uuid", "AAAA'; rm -rf ~", machine + " ", machine + "\u202e"} {
		for _, dry := range []bool{true, false} {
			if cmd, ok := b.MachineForget(id, dry); ok {
				t.Errorf("MachineForget(%q, %v) built %q", id, dry, cmd)
			}
		}
	}
	// Machine IDs are UUIDs typed in any case; the CLI finds the stored spelling.
	lower := strings.ToLower(machine)
	if cmd, ok := b.MachineForget(lower, false); !ok || cmd != "ENV=prod rudolph machine forget --machine '"+lower+"' --yes" {
		t.Errorf("lower-case machine ID: %q, %v", cmd, ok)
	}
}

func TestCLIPage_RuleFromFile(t *testing.T) {
	b := clicmd.New("prod")
	// A path is quoted however odd it is, so the shell passes it whole.
	cmd, ok := b.RuleFromFile("deny", store.RuleTypeBinary, "/Applications/Bob's Tool.app", clicmd.Global())
	if !ok || cmd != `ENV=prod rudolph rule deny -t binary -f '/Applications/Bob'\''s Tool.app' --global --yes` {
		t.Errorf("path with a quote and a space: %q, %v", cmd, ok)
	}
	cmd, ok = b.RuleFromFile("allow", store.RuleTypeTeamID, examplePath, clicmd.Group("eng"))
	if !ok || cmd != "ENV=prod rudolph rule allow -t teamid -f '/Applications/Example.app' --group 'eng' --yes" {
		t.Errorf("group target: %q, %v", cmd, ok)
	}
	for name, c := range map[string]struct {
		verb string
		t    store.RuleType
		path string
	}{
		"unknown verb":       {"remove", store.RuleTypeBinary, examplePath},
		"unknown type":       {"allow", store.RuleType("NOPE"), examplePath},
		"empty path":         {"allow", store.RuleTypeBinary, ""},
		"relative path":      {"allow", store.RuleTypeBinary, "Example.app"},
		"invisible in path":  {"allow", store.RuleTypeBinary, "/Applications/Exa\u200bmple.app"},
		"control in path":    {"allow", store.RuleTypeBinary, "/Applications/Example\n.app"},
		"option as the path": {"allow", store.RuleTypeBinary, "--global"},
	} {
		if cmd, ok := b.RuleFromFile(c.verb, c.t, c.path, clicmd.Global()); ok {
			t.Errorf("%s: built %q", name, cmd)
		}
	}
}

// The file names are the page's own; one that would need quoting, or is not .csv or .json, builds nothing.
func TestCLIPage_RulesFileNames(t *testing.T) {
	b := clicmd.New("prod")
	if cmd, ok := b.RulesExport("rules.json"); !ok || cmd != "ENV=prod rudolph rules export -f rules.json" {
		t.Errorf("JSON export: %q, %v", cmd, ok)
	}
	for _, f := range []string{"", "rules.txt", "my rules.csv", "../rules.csv", "/tmp/rules.csv", "r'.csv", "-rules.csv", "$(id).csv"} {
		if cmd, ok := b.RulesExport(f); ok {
			t.Errorf("RulesExport(%q) built %q", f, cmd)
		}
		if cmd, ok := b.RulesImport(f, true); ok {
			t.Errorf("RulesImport(%q) built %q", f, cmd)
		}
	}
}

// `rudolph audit` reads at most 400 days back (Rudolph's audit.MaxLookback).
func TestCLIPage_AuditSince(t *testing.T) {
	b := clicmd.New("prod")
	if cmd, ok := b.AuditSince(90); !ok || cmd != "ENV=prod rudolph audit --since 90d" {
		t.Errorf("90 days: %q, %v", cmd, ok)
	}
	for _, days := range []int{0, -1, 401} {
		if cmd, ok := b.AuditSince(days); ok {
			t.Errorf("AuditSince(%d) built %q", days, cmd)
		}
	}
}

// The vendored contract is Rudolph's: when a Rudolph checkout is found (../rudolph or $RUDOLPH_DIR), the two copies
// must be the same, as for the other vendored files.
func TestVendoredContractMatchesRudolph(t *testing.T) {
	dir := os.Getenv("RUDOLPH_DIR")
	if dir == "" {
		dir = filepath.Join("..", "..", "..", "rudolph")
	}
	for _, f := range []string{
		filepath.Join("testdata", "webcontract", "cli-examples.txt"),
		filepath.Join("testdata", "rulesfile", "global-rules.csv"),
		filepath.Join("testdata", "rulesfile", "global-rules.json"),
	} {
		upstream, err := os.ReadFile(filepath.Join(dir, f))
		if err != nil {
			t.Skipf("Rudolph checkout not found (set RUDOLPH_DIR): %v", err)
		}
		vendored, err := os.ReadFile(filepath.Join("..", "..", f))
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(upstream, vendored) {
			t.Errorf("%s differs from Rudolph's copy in %s: copy it over and check what changed", f, dir)
		}
	}
}
