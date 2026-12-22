package santacel_test

// env_values (Santa 2026.11, northpolesec/protos 8ec6454, cel/v1.proto): ExecutionContext gains
// `map<string, google.protobuf.ListValue> env_values = 10`, every value of each environment variable passed to the
// new process, in order (a name given without "=" maps to an empty list), and `reserved 6, 7, 9`. Santa declares it to
// CEL as map(string, list(string)), not the proto's map(string, list(dyn)), so that a rule such as
// `env_values.X.exists(v, v == 1)` is refused when it is compiled (Santa 2026.11,
// Source/common/cel/ActivationImpl.h, Activation<F>::GetVariables). Reading it makes the result not cacheable
// (Activation<F>::IsResultCacheable). The 2026.11 release fixed "a CEL rule could test a different value of a
// repeated environment variable than the one the program reads", and env_values is how to write such a rule safely.
//
// Santa before 2026.11 has no env_values, so it cannot compile an expression that uses it. Such a Mac drops the rule
// when it syncs (Santa 2026.8, Source/santad/DataLayer/SNTRuleTable.mm, addExecutionRules: the rule is not stored,
// SNTErrorCodeRuleInvalidCELExpression is reported and the sync carries on with the other rules), so executions it
// would have decided fall to the Mac's other rules or its client mode, and an earlier version of the rule already on
// the Mac stays. Owner decision: the checker accepts env_values, with a warning, not an error, saying so.
//
// santacel.Warnings(expr) []string lists the warnings for an expression Santa 2026.11 can compile: today one, when
// the expression references the env_values variable (not a comprehension variable of the same name, nor the string
// 'env_values'), naming env_values, 2026.11 and what happens on older Macs. It is nil for every other expression.
// santacel.Context gains EnvValues map[string][]string, the sample execution's env_values, independent of Envs.

import (
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/turquoise-turtle/rudolph-web/internal/santacel"
)

// Santa's documented examples (northpole.dev, binary-authorization, "Variables set more than once").
const (
	envValuesNodeOptions = "has(env_values.NODE_OPTIONS) && (size(env_values.NODE_OPTIONS) > 1 || env_values.NODE_OPTIONS.exists(v, v.contains('--inspect'))) ? BLOCKLIST : ALLOWLIST"
	envValuesOnceSafe    = "has(env_values.X) && env_values.X == ['safe'] ? ALLOWLIST : BLOCKLIST"
	envValuesEverySafe   = "has(env_values.X) && size(env_values.X) > 0 && env_values.X.all(v, v == 'safe') ? ALLOWLIST : BLOCKLIST"
	envValuesAnyRepeated = "env_values.exists(k, size(env_values[k]) > 1) ? BLOCKLIST : ALLOWLIST"
)

var envValuesExprs = []string{
	envValuesNodeOptions,
	envValuesOnceSafe,
	envValuesEverySafe,
	envValuesAnyRepeated,
	"'DYLD_INSERT_LIBRARIES' in env_values ? BLOCKLIST : ALLOWLIST",
	"env_values['HOME'] == ['/Users/user']",
	"env_values.HOME[0].startsWith('/Users/')",
	"size(env_values) == 0",
	"target.team_id == 'A1B2C3D4E5' && !has(env_values.ELECTRON_RUN_AS_NODE)",
}

func TestEnvValues_CheckAccepts(t *testing.T) {
	for _, expr := range envValuesExprs {
		if err := santacel.Check(expr); err != nil {
			t.Errorf("Check(%q) = %v; Santa 2026.11 compiles it", expr, err)
		}
	}
}

// Santa declares env_values as map(string, list(string)), so an element is a string to the checker; under the
// proto's own map(string, list(dyn)) each of these would pass the check.
func TestEnvValues_ElementsAreStrings(t *testing.T) {
	for _, expr := range []string{
		"env_values.X.exists(v, v == 1)",
		"env_values['X'][0] + 1 == 2",
		"env_values.X.all(v, v > 0)",
		"env_values == {'X': 'a'}",
	} {
		err := santacel.Check(expr)
		if err == nil {
			t.Errorf("Check(%q) = nil; Santa types env_values as map(string, list(string)) and refuses it", expr)
			continue
		}
		if !strings.Contains(err.Error(), "no matching overload") {
			t.Errorf("Check(%q) = %q; want cel's no matching overload error for a string element, not %q", expr, err, err)
		}
		if strings.Contains(err.Error(), "undeclared") {
			t.Errorf("Check(%q) = %q; env_values must be declared", expr, err)
		}
	}
}

func TestEnvValues_Evaluate(t *testing.T) {
	for _, tc := range []struct {
		name string
		expr string
		vals map[string][]string
		want string
	}{
		{"NODE_OPTIONS once, harmless", envValuesNodeOptions, map[string][]string{"NODE_OPTIONS": {"--max-old-space-size=4096"}}, "ALLOWLIST"},
		{"NODE_OPTIONS twice", envValuesNodeOptions, map[string][]string{"NODE_OPTIONS": {"--max-old-space-size=4096", "--max-old-space-size=8192"}}, "BLOCKLIST"},
		{"NODE_OPTIONS inspector", envValuesNodeOptions, map[string][]string{"NODE_OPTIONS": {"--inspect=0.0.0.0:9229"}}, "BLOCKLIST"},
		{"no NODE_OPTIONS", envValuesNodeOptions, nil, "ALLOWLIST"},
		{"X once, safe", envValuesOnceSafe, map[string][]string{"X": {"safe"}}, "ALLOWLIST"},
		{"X twice, both safe", envValuesOnceSafe, map[string][]string{"X": {"safe", "safe"}}, "BLOCKLIST"},
		{"X safe then not", envValuesOnceSafe, map[string][]string{"X": {"safe", "other"}}, "BLOCKLIST"},
		{"X without =", envValuesOnceSafe, map[string][]string{"X": {}}, "BLOCKLIST"},
		{"no X", envValuesOnceSafe, nil, "BLOCKLIST"},
		{"every X safe", envValuesEverySafe, map[string][]string{"X": {"safe", "safe"}}, "ALLOWLIST"},
		{"X without =, every", envValuesEverySafe, map[string][]string{"X": {}}, "BLOCKLIST"},
		{"a name repeated", envValuesAnyRepeated, map[string][]string{"A": {"1"}, "B": {"2", "3"}}, "BLOCKLIST"},
		{"no name repeated", envValuesAnyRepeated, map[string][]string{"A": {"1"}, "B": {"2"}}, "ALLOWLIST"},
		{"a name without = maps to an empty list", "has(env_values.X) && size(env_values.X) == 0", map[string][]string{"X": {}}, "ALLOWLIST"},
		{"in order", "env_values.X == ['first', 'second']", map[string][]string{"X": {"first", "second"}}, "ALLOWLIST"},
		{"in order, reversed", "env_values.X == ['second', 'first']", map[string][]string{"X": {"first", "second"}}, "BLOCKLIST"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := santacel.Evaluate(tc.expr, santacel.Context{EnvValues: tc.vals})
			if err != nil || got != tc.want {
				t.Errorf("Evaluate(%q, EnvValues %v) = %q, %v; want %s", tc.expr, tc.vals, got, err, tc.want)
			}
		})
	}
}

// Santa fills envs and env_values separately; the sample execution does too.
func TestEnvValues_IndependentOfEnvs(t *testing.T) {
	c := santacel.Context{Envs: map[string]string{"X": "a"}}
	if got, err := santacel.Evaluate("has(env_values.X) ? BLOCKLIST : ALLOWLIST", c); err != nil || got != "ALLOWLIST" {
		t.Errorf("env_values with only Envs set: %q, %v; want ALLOWLIST (env_values empty)", got, err)
	}
	c = santacel.Context{EnvValues: map[string][]string{"X": {"a"}}}
	if got, err := santacel.Evaluate("'X' in envs ? BLOCKLIST : ALLOWLIST", c); err != nil || got != "ALLOWLIST" {
		t.Errorf("envs with only EnvValues set: %q, %v; want ALLOWLIST (envs empty)", got, err)
	}
	c = santacel.Context{Envs: map[string]string{"X": "b"}, EnvValues: map[string][]string{"X": {"a", "b"}}}
	if got, err := santacel.Evaluate("envs.X == 'b' && env_values.X == ['a', 'b']", c); err != nil || got != "ALLOWLIST" {
		t.Errorf("both set: %q, %v; want ALLOWLIST", got, err)
	}
}

// Reading a name that is not set is an error, as in Santa, which then skips the rule.
func TestEnvValues_MissingNameIsAnError(t *testing.T) {
	_, err := santacel.Evaluate("env_values.X == []", santacel.Context{EnvValues: map[string][]string{"Y": {"1"}}})
	if err == nil {
		t.Error("reading env_values.X when X is not set gave no error")
	} else if strings.Contains(err.Error(), "undeclared") {
		t.Errorf("error %q; env_values must be declared", err)
	}
}

func TestEnvValues_NotCacheable(t *testing.T) {
	for _, expr := range envValuesExprs {
		cacheable, err := santacel.Cacheable(expr)
		if err != nil || cacheable {
			t.Errorf("Cacheable(%q) = %v, %v; want false: Santa does not cache a result that read env_values", expr, cacheable, err)
		}
	}
	_, cacheable, err := santacel.Try(envValuesOnceSafe, santacel.Context{EnvValues: map[string][]string{"X": {"safe"}}})
	if err != nil || cacheable {
		t.Errorf("Try(%q) cacheable %v, %v; want false", envValuesOnceSafe, cacheable, err)
	}
	// A comprehension variable that shares the name reads nothing from the execution.
	expr := "[target.team_id].exists(env_values, env_values == 'A1B2C3D4E5')"
	if cacheable, err := santacel.Cacheable(expr); err != nil || !cacheable {
		t.Errorf("Cacheable(%q) = %v, %v; want true", expr, cacheable, err)
	}
}

// consequence is what the warning must say happens on a Mac that cannot compile the expression: Santa drops the
// rule when it syncs, so it is never applied there.
var consequence = regexp.MustCompile(`(?i)skip|ignor|drop|discard|not (be )?(applied|stored|saved|added|used)|never (applied|reach|used)`)

func TestEnvValues_Warning(t *testing.T) {
	for _, expr := range envValuesExprs {
		w := santacel.Warnings(expr)
		if len(w) != 1 {
			t.Errorf("Warnings(%q) = %q; want one warning", expr, w)
			continue
		}
		for _, want := range []string{"env_values", "2026.11"} {
			if !strings.Contains(w[0], want) {
				t.Errorf("Warnings(%q) = %q; want it to mention %s", expr, w[0], want)
			}
		}
		if !consequence.MatchString(w[0]) {
			t.Errorf("Warnings(%q) = %q; want it to say what happens on those Macs (the rule is skipped, not applied)", expr, w[0])
		}
		if err := santacel.Check(expr); err != nil {
			t.Errorf("Check(%q) = %v; a warning is not an error", expr, err)
		}
	}
}

func TestEnvValues_NoWarningOtherwise(t *testing.T) {
	for _, expr := range []string{
		"true",
		profilesBlock,
		"envs['HOME'].startsWith('/Users/') && 'SUDO_USER' in envs",
		"'env_values' in envs",
		"args.exists(a, a == 'env_values')",
		"[target.team_id].exists(env_values, env_values == 'A1B2C3D4E5')",
		"euid == 0 ? BLOCKLIST : ALLOWLIST",
	} {
		if w := santacel.Warnings(expr); len(w) != 0 {
			t.Errorf("Warnings(%q) = %q; want none", expr, w)
		}
	}
}

// A Workshop name next to env_values is still refused as needing Workshop, and env_values is not listed as one.
func TestEnvValues_WorkshopStillRefused(t *testing.T) {
	expr := "ancestors.size() > 0 && has(env_values.X)"
	err := santacel.Check(expr)
	if err == nil || !strings.Contains(err.Error(), "Workshop") {
		t.Fatalf("Check(%q) = %v; want the Workshop refusal", expr, err)
	}
	if strings.Contains(err.Error(), "env_values") {
		t.Errorf("Check(%q) = %q; env_values is not Workshop-only", expr, err)
	}
}

func TestEnvValues_PackageDocMentionsIt(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	var doc strings.Builder
	for _, name := range files {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		f, err := parser.ParseFile(token.NewFileSet(), name, nil, parser.PackageClauseOnly|parser.ParseComments)
		if err != nil {
			t.Fatal(err)
		}
		if f.Doc != nil {
			doc.WriteString(f.Doc.Text())
		}
	}
	for _, want := range []string{"env_values", "2026.11"} {
		if !strings.Contains(doc.String(), want) {
			t.Errorf("the package doc does not mention %s", want)
		}
	}
}

func TestEnvValues_ReadmeMentionsIt(t *testing.T) {
	b, err := os.ReadFile(filepath.Join("..", "..", "README.md"))
	if err != nil {
		t.Fatal(err)
	}
	var cel string
	for line := range strings.SplitSeq(string(b), "\n") {
		if strings.HasPrefix(line, "- **CEL rules**") {
			cel = line
		}
	}
	if cel == "" {
		t.Fatal("no CEL rules item in README.md")
	}
	for _, want := range []string{"env_values", "2026.11"} {
		if !strings.Contains(cel, want) {
			t.Errorf("the README's CEL rules item does not mention %s", want)
		}
	}
}
