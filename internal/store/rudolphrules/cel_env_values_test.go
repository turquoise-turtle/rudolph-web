package rudolphrules_test

import (
	"testing"

	"github.com/turquoise-turtle/rudolph-web/internal/store"
	"github.com/turquoise-turtle/rudolph-web/internal/store/rudolphrules"
)

// The writer checks a CEL expression with santacel.Check as the web forms do, so an expression using env_values
// (Santa 2026.11) is written: the warning about older Macs is the web view's, not a refusal.
func TestCheckAdd_AcceptsEnvValues(t *testing.T) {
	actor := store.Actor{Username: "admin@example.com", Name: "Admin", Subject: "oid-admin"}
	global := store.RuleTarget{Kind: store.TargetGlobal}
	for _, expr := range []string{
		"args.exists(a, a in ['remove', '-R', '-D']) ? BLOCKLIST : ALLOWLIST",
		"has(env_values.X) && env_values.X == ['safe'] ? ALLOWLIST : BLOCKLIST",
		"env_values.exists(k, size(env_values[k]) > 1) ? BLOCKLIST : ALLOWLIST",
	} {
		r := store.NewRule{RuleType: store.RuleTypeSigningID, Identifier: "A1B2C3D4E5:com.example.tool", Policy: store.PolicyCEL, CELExpr: expr}
		if _, err := rudolphrules.CheckAdd(actor, global, r); err != nil {
			t.Errorf("CheckAdd(%q) = %v, want nil", expr, err)
		}
	}
	r := store.NewRule{RuleType: store.RuleTypeSigningID, Identifier: "A1B2C3D4E5:com.example.tool", Policy: store.PolicyCEL, CELExpr: "env_values.X.exists(v, v == 1)"}
	if _, err := rudolphrules.CheckAdd(actor, global, r); err == nil {
		t.Error("CheckAdd accepted env_values.X.exists(v, v == 1); env_values holds strings")
	}
}
