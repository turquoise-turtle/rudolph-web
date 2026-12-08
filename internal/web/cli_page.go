package web

import (
	"net/http"

	"github.com/turquoise-turtle/rudolph-web/internal/clicmd"
	"github.com/turquoise-turtle/rudolph-web/internal/store"
	"github.com/turquoise-turtle/rudolph-web/internal/store/rudolphrules"
)

const (
	// cliExampleApp stands for the application an admin would name in a rule made from a file.
	cliExampleApp = "/Applications/Example.app"
	// cliRulesFile is the file the bulk rules commands write and read. The CLI takes the format from the extension.
	cliRulesFile = "global-rules.csv"
	// cliAuditDays is how far back `rudolph audit` reads (Rudolph's audit.MaxLookback).
	cliAuditDays = 400
)

// cliPageData is the commands of /admin/cli. One the builder refuses is "", and the page leaves it out.
type cliPageData struct {
	Info           string
	RuleFromFile   string
	Export         string
	ImportDryRun   string
	Import         string
	Machine        string
	ForgetDryRun   string
	Forget         string
	Backfill       string
	RebuildMembers string
	Repair         string
	Audit          string
	AuditDays      int
	WebAuditDays   int
	ExportMax      string
}

// cliPage is the reference of the CLI commands the web view has no page for (Rudolph.Admin, with editing on or off:
// none of them can be run from here). It reads nothing from the store: with ?machine=<id>, from a Mac's page, the
// retire commands name that Mac as given, and the CLI finds the spelling it is stored under.
func (s *server) cliPage(w http.ResponseWriter, r *http.Request) {
	machines := r.URL.Query()["machine"]
	var machine string
	if len(machines) > 0 {
		machine = machines[0]
	}
	// The value goes into a command for a shell, so nothing but one machine UUID is echoed back, even quoted.
	if len(machines) > 1 || (machine != "" && rudolphrules.MachineID(machine) != nil) {
		s.renderError(w, r, http.StatusBadRequest, "That is not a machine ID. Open this page from a Mac's page, with its Retire this Mac link.")
		return
	}
	str := func(cmd string, ok bool) string {
		if !ok {
			return ""
		}
		return cmd
	}
	b := s.cli
	d := cliPageData{
		Info:           str(b.Info()),
		RuleFromFile:   str(b.RuleFromFile("allow", store.RuleTypeSigningID, cliExampleApp, clicmd.Global())),
		Export:         str(b.RulesExport(cliRulesFile)),
		ImportDryRun:   str(b.RulesImport(cliRulesFile, true)),
		Import:         str(b.RulesImport(cliRulesFile, false)),
		Machine:        machine,
		Backfill:       str(b.BackfillPolicyIndex()),
		RebuildMembers: str(b.RebuildGroupMembers()),
		Repair:         str(b.Repair()),
		Audit:          str(b.AuditSince(cliAuditDays)),
		AuditDays:      cliAuditDays,
		WebAuditDays:   store.MaxAuditWindowDays,
		ExportMax:      thousands(store.MaxExportRules),
	}
	if machine != "" {
		d.ForgetDryRun = str(b.MachineForget(machine, true))
		d.Forget = str(b.MachineForget(machine, false))
	}
	s.render(w, r, http.StatusOK, "cli", "Useful CLI commands", "cli", d)
}
