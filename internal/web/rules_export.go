package web

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"time"

	"github.com/airbnb/rudolph/pkg/rulesfile"
	rudolphtypes "github.com/airbnb/rudolph/pkg/types"

	"github.com/turquoise-turtle/rudolph-web/internal/auth"
	"github.com/turquoise-turtle/rudolph-web/internal/store"
)

const (
	// exportReadTimeout stops the read of an export that will not fit the request. The function has 10 seconds by
	// default and an alarm at 80% of that; ten thousand ordinary rules read in well under a second, so only a table
	// of very large rules, or a slow DynamoDB, gets here, and is told to use the CLI instead of timing out.
	exportReadTimeout = 6 * time.Second
	// maxExportResponse bounds the file as Lambda carries it. A function's response is at most 6 MB, and the file
	// travels in it as a JSON string, so what counts is its escaped length; the megabyte to spare is for the rest of
	// the response and for not sailing close to a limit that answers 502.
	maxExportResponse = 5 << 20
)

func (s *server) exportRulesCSV(w http.ResponseWriter, r *http.Request) {
	s.exportRules(w, r, "csv", "text/csv; charset=utf-8", rulesfile.WriteCSV)
}

func (s *server) exportRulesJSON(w http.ResponseWriter, r *http.Request) {
	s.exportRules(w, r, "json", "application/json", rulesfile.WriteJSON)
}

// exportRules sends every global rule as the file `rudolph rules export` writes, through Rudolph's own writers, so
// `rudolph rules import` reads it. It is all or nothing: a file with some of the rules would import as if the rest
// had been left out on purpose. It writes nothing, so like the CLI's export it records no audit entry.
func (s *server) exportRules(w http.ResponseWriter, r *http.Request, ext, contentType string, write func(io.Writer, []rulesfile.Rule) error) {
	ctx, cancel := context.WithTimeout(r.Context(), exportReadTimeout)
	defer cancel()
	stored, err := s.store.ExportGlobalRules(ctx, store.MaxExportRules)
	switch {
	case errors.Is(err, store.ErrTooManyRules):
		s.exportRefused(w, r, fmt.Sprintf("There are more than %s global rules, or more than fit in one download.", thousands(store.MaxExportRules)))
		return
	case errors.Is(err, context.DeadlineExceeded) && r.Context().Err() == nil:
		s.exportRefused(w, r, "Reading the global rules took too long for a download.")
		return
	case err != nil:
		s.storeError(w, r, err)
		return
	}
	// No rules stays a nil slice: the CLI writes `null` for an empty table, and so must this.
	var rules []rulesfile.Rule
	for _, rule := range stored {
		fr, err := fileRule(rule)
		if err != nil {
			s.log.Error("rule cannot be exported", "identifier", rule.Identifier, "err", err)
			s.renderError(w, r, http.StatusInternalServerError, "A global rule has a type or policy that a rules file cannot hold, so nothing was exported. Tell whoever looks after Rudolph.")
			return
		}
		rules = append(rules, fr)
	}
	var file bytes.Buffer
	if err := write(&file, rules); err != nil {
		s.log.Error("rules export failed", "err", err)
		s.renderError(w, r, http.StatusInternalServerError, "Something went wrong while writing the file.")
		return
	}
	if jsonStringLen(file.Bytes()) > maxExportResponse {
		s.exportRefused(w, r, "The global rules make a file too large for one download.")
		return
	}
	// The audit trail is for changes, so the one record of who took a copy of every rule is this line, with the
	// Entra object ID as the sign-in log has it.
	sess, _ := auth.SessionFromContext(r.Context())
	s.log.Info("global rules downloaded", "subject", sess.Subject, "format", ext, "rules", len(rules))
	h := w.Header()
	h.Set("Content-Type", contentType)
	// The date is UTC so the name does not depend on where the function runs.
	h.Set("Content-Disposition", fmt.Sprintf(`attachment; filename="rudolph-global-rules-%s.%s"`, s.now().UTC().Format(time.DateOnly), ext))
	// Every response already carries these two; a file of every rule states them itself, so that it stays out of
	// caches and is never sniffed into something a browser would run even if the shared headers change.
	h.Set("Cache-Control", "no-store")
	h.Set("X-Content-Type-Options", "nosniff")
	// No other site has a reason to embed the file.
	h.Set("Cross-Origin-Resource-Policy", "same-origin")
	_, _ = w.Write(file.Bytes())
}

// exportRefused answers an export the web view cannot make in one response and points to the CLI's, which has no
// such limits. It is the request's fault in no way, but the answer must not look like a failure to retry either: 422.
func (s *server) exportRefused(w http.ResponseWriter, r *http.Request, reason string) {
	s.render(w, r, http.StatusUnprocessableEntity, "exportrefused", "Download not available", "rules", struct{ Reason string }{reason})
}

// fileRule converts a rule to Rudolph's file rule. Types and policies cross as their names, the form both sides
// share; one Rudolph has no name for is an error.
func fileRule(r store.Rule) (rulesfile.Rule, error) {
	var ruleType rudolphtypes.RuleType
	if err := ruleType.UnmarshalText([]byte(r.RuleType)); err != nil {
		return rulesfile.Rule{}, fmt.Errorf("rule type %q: %w", r.RuleType, err)
	}
	var policy rudolphtypes.Policy
	if err := policy.UnmarshalText([]byte(r.Policy)); err != nil {
		return rulesfile.Rule{}, fmt.Errorf("policy %q: %w", r.Policy, err)
	}
	return rulesfile.Rule{
		RuleType:               ruleType,
		Policy:                 policy,
		Identifier:             r.Identifier,
		CustomMessage:          r.CustomMessage,
		CustomURL:              r.CustomURL,
		EventDetailButtonLabel: r.EventDetailButtonLabel,
		NotificationAppName:    r.NotificationAppName,
		CELExpr:                r.CELExpr,
		Description:            r.Description,
		CollectAllowedEvents:   r.CollectAllowedEvents,
	}, nil
}

// jsonStringLen is an upper bound on the length of b as a JSON string the way encoding/json writes one, which is how
// the Lambda runtime sends a response body: two bytes for a quote, a backslash or a newline, six for any other
// control character and for <, > and &. It counts as it goes rather than encoding megabytes a second time.
func jsonStringLen(b []byte) int {
	n := len(b)
	for _, c := range b {
		switch {
		case c == '"' || c == '\\' || c == '\n' || c == '\r' || c == '\t':
			n++
		case c < 0x20 || c == '<' || c == '>' || c == '&':
			n += 5
		}
	}
	return n
}
