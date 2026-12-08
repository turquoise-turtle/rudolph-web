package web

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/turquoise-turtle/rudolph-web/internal/auth"
	"github.com/turquoise-turtle/rudolph-web/internal/santacel"
	"github.com/turquoise-turtle/rudolph-web/internal/store"
	"github.com/turquoise-turtle/rudolph-web/internal/store/rudolphrules"
)

// Admin writes (plan F2). Every form is plain HTML (the CSP allows no
// script), posts to /admin/..., and redirects back with 303 to the page it
// came from. Validation is the store's, which is Rudolph's own; the handlers
// only check what the forms offer.

const (
	// maxFormBytes bounds a form body. The largest field, a CEL expression,
	// is at most 16 KiB in Rudolph, and URL encoding can triple that.
	maxFormBytes = 64 << 10
	// maxDescriptionBytes bounds a rule's description, which Rudolph stores
	// but never sends to Santa.
	maxDescriptionBytes = 1024

	// Rudolph's limits for a temporary client mode
	// (machineconfiguration.Min/MaxTemporaryClientModeDuration).
	minTemporaryMode = time.Minute
	maxTemporaryMode = 30 * 24 * time.Hour
	// A machine rule that expires before the Mac's next sync never reaches it, and one meant to last longer than
	// 90 days is a permanent exception that should say never (owner decision, 2026-12-02).
	minMachineRuleExpiry = time.Hour
	maxMachineRuleExpiry = 90 * 24 * time.Hour

	auditWindow = 30 * 24 * time.Hour
)

// canEdit reports whether the page should show edit forms: editing is on and
// the signed-in user is an admin.
func (s *server) canEdit(r *http.Request) bool {
	sess, _ := auth.SessionFromContext(r.Context())
	return s.writer != nil && sess.HasRole(auth.RoleAdmin)
}

// editForms is what a page needs to show its edit forms. On is false for
// viewers and when editing is off, and the page then shows none.
type editForms struct {
	On          bool
	RuleTypes   []store.RuleType
	Policies    []store.Policy
	ClientModes []store.ClientMode
}

func (s *server) editForms(r *http.Request) editForms {
	if !s.canEdit(r) {
		return editForms{}
	}
	return editForms{On: true, RuleTypes: store.RuleTypes, Policies: store.AddablePolicies, ClientModes: store.ClientModes}
}

// ruleFormData fills the "addrule" and "removerule" templates.
type ruleFormData struct {
	Title   string
	Target  string // global, machine or group
	Machine string
	Group   string
	Edit    editForms
	Rule    store.Rule
	// Type, Identifier and Policy pre-fill the add-rule form; Open shows it
	// unfolded.
	Type       store.RuleType
	Identifier string
	Policy     store.Policy
	Open       bool
	// Seen stands for Rule as the edit form shows it (ruleSeen).
	Seen string
}

var editFuncs = map[string]any{
	"addRuleForm": func(title, target, id string, e editForms) ruleFormData {
		d := ruleFormData{Title: title, Target: target, Edit: e, Policy: store.PolicyBlocklist}
		d.setID(id)
		return d
	},
	"removeRuleForm": func(target, id string, r store.Rule) ruleFormData {
		d := ruleFormData{Target: target, Rule: r}
		d.setID(id)
		return d
	},
	"editRuleForm": func(target, id string, r store.Rule, e editForms) ruleFormData {
		d := ruleFormData{Target: target, Rule: r, Edit: e, Seen: ruleSeen(r)}
		d.setID(id)
		return d
	},
	"canCollect":  canCollect,
	"canEditRule": canEditRule,
}

// canEditRule reports whether a rule row gets the edit form: a rule in
// force whose policy the form can show. A rule with any other policy (the
// legacy ALLOWLIST_TRANSITIVE) can only be removed.
func canEditRule(r store.Rule) bool {
	return r.State == store.RuleStateInForce && slices.Contains(store.AddablePolicies, r.Policy)
}

// ruleSeen stands for everything of a rule the edit form shows, in a hidden
// field. A form whose value no longer matches the stored rule was drawn
// before someone else changed the rule, and saving it would overwrite a
// change the person has not seen. It is not a secret and guards nothing
// else: each field is length-prefixed only so that no two rules share one.
func ruleSeen(r store.Rule) string {
	expires := int64(0)
	if !r.ExpiresAt.IsZero() {
		expires = r.ExpiresAt.Unix()
	}
	h := sha256.New()
	for _, v := range []string{
		string(r.Policy), r.CustomMessage, r.CustomURL, r.EventDetailButtonLabel, r.NotificationAppName,
		r.Description, r.CELExpr, strconv.FormatInt(expires, 10),
	} {
		fmt.Fprintf(h, "%d:%s,", len(v), v)
	}
	return hex.EncodeToString(h.Sum(nil)[:16])
}

// canCollect reports whether a rule gets a button to collect its allowed
// executions, or to stop: an allowing rule in force, or one collecting
// already. Blocked executions are always stored, so blocking rules have
// nothing to collect.
func canCollect(r store.Rule) bool {
	if r.State != store.RuleStateInForce {
		return false
	}
	return r.CollectAllowedEvents || r.Policy == store.PolicyAllowlist || r.Policy == store.PolicyAllowlistCompiler
}

func (d *ruleFormData) setID(id string) {
	switch d.Target {
	case "machine":
		d.Machine = id
	case "group":
		d.Group = id
	}
}

func actorOf(r *http.Request) store.Actor {
	sess, _ := auth.SessionFromContext(r.Context())
	return store.Actor{Username: sess.Username, Name: sess.Name, Subject: sess.Subject}
}

func (s *server) parseForm(w http.ResponseWriter, r *http.Request) bool {
	r.Body = http.MaxBytesReader(w, r.Body, maxFormBytes)
	if err := r.ParseForm(); err != nil {
		s.renderError(w, r, http.StatusBadRequest, "The form could not be read.")
		return false
	}
	return true
}

// parseDuration reads a Go duration such as 90m or 2h, or a whole number of
// days or weeks such as 7d or 2w.
func parseDuration(v string) (time.Duration, bool) {
	v = strings.TrimSpace(v)
	for suffix, unit := range map[string]time.Duration{"d": 24 * time.Hour, "w": 7 * 24 * time.Hour} {
		if n, ok := strings.CutSuffix(v, suffix); ok {
			k, err := strconv.Atoi(n)
			if err != nil || k < 0 || k > 3650 {
				return 0, false
			}
			return time.Duration(k) * unit, true
		}
	}
	d, err := time.ParseDuration(v)
	return d, err == nil
}

// formTarget reads the rule target of a form and the page to go back to.
func formTarget(f url.Values) (store.RuleTarget, string, bool) {
	switch f.Get("target") {
	case "global":
		return store.RuleTarget{Kind: store.TargetGlobal}, "/rules", true
	case "machine":
		id := strings.TrimSpace(f.Get("machine"))
		return store.RuleTarget{Kind: store.TargetMachine, MachineID: id}, "/machines/" + url.PathEscape(id), true
	case "group":
		name := f.Get("group")
		return store.RuleTarget{Kind: store.TargetGroup, Group: name}, groupURL(name), true
	}
	return store.RuleTarget{}, "", false
}

func (s *server) addRule(w http.ResponseWriter, r *http.Request) {
	if !s.parseForm(w, r) {
		return
	}
	f := r.PostForm
	target, back, ok := formTarget(f)
	if !ok {
		s.renderError(w, r, http.StatusBadRequest, "Not saved: unknown target; choose global, a machine or a group.")
		return
	}
	rule := store.NewRule{
		RuleType:      store.RuleType(f.Get("type")),
		Identifier:    strings.TrimSpace(f.Get("identifier")),
		Policy:        store.Policy(f.Get("policy")),
		CustomMessage: strings.TrimSpace(f.Get("custom_message")),
		CELExpr:       strings.TrimSpace(f.Get("cel_expr")),
		Description:   strings.TrimSpace(f.Get("description")),
	}
	if !slices.Contains(store.RuleTypes, rule.RuleType) {
		s.renderError(w, r, http.StatusBadRequest, "Not saved: unknown rule type.")
		return
	}
	if !slices.Contains(store.AddablePolicies, rule.Policy) {
		s.renderError(w, r, http.StatusBadRequest, "Not saved: a rule cannot be added with this policy. To take a rule away, remove it.")
		return
	}
	// The store checks all of this again; here the messages can point at the
	// form's fields and show the whole of Santa's complaint.
	switch {
	case rule.Policy == store.PolicyCEL && rule.CELExpr == "":
		s.renderError(w, r, http.StatusBadRequest, "Not saved: a CEL rule needs an expression in the CEL expression box.")
		return
	case rule.Policy != store.PolicyCEL && rule.CELExpr != "":
		s.renderError(w, r, http.StatusBadRequest, "Not saved: a CEL expression goes only with the CEL policy; choose CEL, or empty the CEL expression box for a "+string(rule.Policy)+" rule.")
		return
	case rule.Policy == store.PolicyCEL:
		if err := santacel.Check(rule.CELExpr); err != nil {
			s.renderError(w, r, http.StatusBadRequest, "Not saved: Santa would not accept this CEL expression: "+err.Error())
			return
		}
	}
	if len(rule.Description) > maxDescriptionBytes {
		s.renderError(w, r, http.StatusBadRequest, "Not saved: the description is longer than "+strconv.Itoa(maxDescriptionBytes)+" bytes.")
		return
	}
	expires := strings.TrimSpace(f.Get("expires"))
	switch {
	case target.Kind != store.TargetMachine && expires != "":
		s.renderError(w, r, http.StatusBadRequest, "Not saved: only machine rules expire.")
		return
	case target.Kind == store.TargetMachine && expires == "never":
	case target.Kind == store.TargetMachine && expires == "":
		// The box starts filled in with 24h, so it is blank only when cleared on purpose. Blank is refused rather
		// than read as 24h or as never: either reading surprises someone (owner decision, 2026-12-02).
		s.renderError(w, r, http.StatusBadRequest, "Not saved: enter when the rule expires, a duration such as 2h or 7d, or never.")
		return
	case target.Kind == store.TargetMachine:
		d, ok := parseDuration(expires)
		if !ok || d < minMachineRuleExpiry || d > maxMachineRuleExpiry {
			s.renderError(w, r, http.StatusBadRequest, "Not saved: expires must be from 1h to 90d, such as 90m, 2h, 3d or 1w, or never.")
			return
		}
		rule.ExpiresAt = s.now().Add(d).UTC()
	}
	if err := s.writer.AddRule(r.Context(), actorOf(r), target, rule); err != nil {
		s.writeError(w, r, err, "Not saved: Rudolph has nothing for this machine (no sync, configuration or rules), so a rule for it would never reach a Mac.")
		return
	}
	http.Redirect(w, r, back, http.StatusSeeOther)
}

// oneLine is a value as a single-line input shows and posts it: browsers
// drop line breaks from such an input, so a stored value with one would
// otherwise look changed by a form nobody touched.
func oneLine(v string) string {
	return strings.TrimSpace(strings.NewReplacer("\r", "", "\n", "").Replace(v))
}

// manyLines is a textarea's value with the line breaks browsers post (CRLF)
// read as the ones stored.
func manyLines(v string) string {
	return strings.TrimSpace(strings.NewReplacer("\r\n", "\n", "\r", "\n").Replace(v))
}

// editRule changes an existing rule from its row's form (owner decision,
// 2026-12-08). What rudolph rule update can change of a global or machine
// rule (the policy, except to CEL; the four message fields; a machine rule's
// expiry) is updated in place through the store's UpdateRule. Rudolph cannot
// update the rest (a description, a CEL policy or expression, anything of a
// group rule), so for those the rule is removed and added again with every
// field the form did not change carried over, collection included.
//
// The remove and the add are two writes, each audited as the CLI would. If
// the add fails the rule is gone, and the page says so and what to do, so
// everything that could refuse the new rule is checked before the remove.
func (s *server) editRule(w http.ResponseWriter, r *http.Request) {
	if !s.parseForm(w, r) {
		return
	}
	f := r.PostForm
	target, back, ok := formTarget(f)
	if !ok {
		s.renderError(w, r, http.StatusBadRequest, "Not saved: unknown target.")
		return
	}
	ruleType := store.RuleType(f.Get("type"))
	if !slices.Contains(store.RuleTypes, ruleType) {
		s.renderError(w, r, http.StatusBadRequest, "Not saved: unknown rule type.")
		return
	}
	identifier := strings.TrimSpace(f.Get("identifier"))
	policy := store.Policy(f.Get("policy"))
	if !slices.Contains(store.AddablePolicies, policy) {
		s.renderError(w, r, http.StatusBadRequest, "Not saved: a rule cannot have this policy. To take a rule away, remove it.")
		return
	}
	// Blank keeps a machine rule's expiry; anything else sets it from now, as on the add form.
	var newExpiry *time.Time
	expires := strings.TrimSpace(f.Get("expires"))
	switch {
	case expires == "":
	case target.Kind != store.TargetMachine:
		s.renderError(w, r, http.StatusBadRequest, "Not saved: only machine rules expire.")
		return
	case expires == "never":
		newExpiry = &time.Time{}
	default:
		d, ok := parseDuration(expires)
		if !ok || d < minMachineRuleExpiry || d > maxMachineRuleExpiry {
			s.renderError(w, r, http.StatusBadRequest, "Not saved: the new expiry must be from 1h to 90d, such as 90m, 2h, 3d or 1w, or never; leave it blank to keep the rule's expiry.")
			return
		}
		at := s.now().Add(d).UTC()
		newExpiry = &at
	}

	const gone = "There is no such rule to change: it may have been removed, or Rudolph has nothing for this machine."
	actor := actorOf(r)
	cur, err := s.writer.GetRule(r.Context(), target, ruleType, identifier)
	if err != nil {
		s.writeError(w, r, err, gone)
		return
	}
	switch {
	case cur.State == store.RuleStateRemoving:
		s.renderError(w, r, http.StatusConflict, "Not saved: this rule is being removed. Add it again instead.")
		return
	case cur.State == store.RuleStateExpired, !cur.ExpiresAt.IsZero() && !cur.ExpiresAt.After(s.now()):
		// Changing it would look successful and change nothing on the Mac.
		s.renderError(w, r, http.StatusBadRequest, "Not saved: this rule has expired. Add it again with a new expiry.")
		return
	case f.Get("seen") != ruleSeen(cur):
		s.renderError(w, r, http.StatusConflict, "Not saved: this rule was changed since this page was loaded. Reload it to see the rule as it is now, and make your change again.")
		return
	}

	// The form showed the rule as it is stored, so a field differs only if the person changed it. An unchanged
	// field keeps its stored bytes; a changed one is trimmed, as on the add form.
	changed := func(posted, stored string) (string, bool) {
		if oneLine(posted) == oneLine(stored) {
			return stored, false
		}
		return strings.TrimSpace(posted), true
	}
	var change store.RuleChange
	next := store.NewRule{RuleType: ruleType, Identifier: identifier, Policy: policy, ExpiresAt: cur.ExpiresAt}
	inPlace := false
	if policy != cur.Policy {
		change.Policy, inPlace = &policy, true
	}
	for _, m := range []struct {
		name   string
		stored string
		next   *string
		change **string
	}{
		{"custom_message", cur.CustomMessage, &next.CustomMessage, &change.CustomMessage},
		{"custom_url", cur.CustomURL, &next.CustomURL, &change.CustomURL},
		{"event_detail_button_label", cur.EventDetailButtonLabel, &next.EventDetailButtonLabel, &change.EventDetailButtonLabel},
		{"notification_app_name", cur.NotificationAppName, &next.NotificationAppName, &change.NotificationAppName},
	} {
		v, differs := changed(f.Get(m.name), m.stored)
		*m.next = v
		if differs {
			*m.change, inPlace = &v, true
		}
	}
	if newExpiry != nil && !newExpiry.Equal(cur.ExpiresAt) {
		change.ExpiresAt, next.ExpiresAt, inPlace = newExpiry, *newExpiry, true
	}
	description, descriptionChanged := changed(f.Get("description"), cur.Description)
	next.Description = description
	if descriptionChanged && len(description) > maxDescriptionBytes {
		s.renderError(w, r, http.StatusBadRequest, "Not saved: the description is longer than "+strconv.Itoa(maxDescriptionBytes)+" bytes.")
		return
	}
	celPosted := strings.TrimSpace(f.Get("cel_expr"))
	celChanged := manyLines(celPosted) != manyLines(cur.CELExpr)
	// Rudolph can only update a rule away from CEL, clearing its expression; a rule becomes a CEL rule, or gets
	// another expression, by being added again.
	toCEL := false
	switch {
	case policy == store.PolicyCEL:
		next.CELExpr = cur.CELExpr
		if celChanged {
			next.CELExpr = celPosted
		}
		toCEL = celChanged || policy != cur.Policy
		if next.CELExpr == "" {
			s.renderError(w, r, http.StatusBadRequest, "Not saved: a CEL rule needs an expression in the CEL expression box.")
			return
		}
		if toCEL {
			if err := santacel.Check(next.CELExpr); err != nil {
				s.renderError(w, r, http.StatusBadRequest, "Not saved: Santa would not accept this CEL expression: "+err.Error())
				return
			}
		}
	case celChanged && celPosted != "":
		// Left as drawn, the expression of a rule changed away from CEL is dropped with the policy, as rudolph rule
		// update does; one typed in is a mistake to point out.
		s.renderError(w, r, http.StatusBadRequest, "Not saved: a CEL expression goes only with the CEL policy; choose CEL, or leave the CEL expression box as it was for a "+string(policy)+" rule.")
		return
	}

	readd := descriptionChanged || toCEL || (target.Kind == store.TargetGroup && inPlace)
	switch {
	case readd:
	case !inPlace:
		// Nothing differs from the stored rule, so nothing is written or recorded.
		http.Redirect(w, r, back, http.StatusSeeOther)
		return
	default:
		err := s.writer.UpdateRule(r.Context(), actor, target, ruleType, identifier, change)
		// A second click, or the same change made with the CLI meanwhile, leaves the rule as asked.
		if err != nil && !errors.Is(err, store.ErrNothingToChange) {
			s.writeError(w, r, err, gone)
			return
		}
		http.Redirect(w, r, back, http.StatusSeeOther)
		return
	}

	// Once the rule is removed, a refusal of the new one would leave the Mac without either, so the store's own
	// checks of the new rule run first.
	if _, err := rudolphrules.CheckAdd(actor, target, next); err != nil {
		s.writeError(w, r, err, gone)
		return
	}
	err = s.writer.RemoveRule(r.Context(), actor, target, ruleType, identifier)
	// A removal that could not be audited was still made, so the add must follow it.
	notAudited := errors.Is(err, store.ErrNotAudited)
	if err != nil && !notAudited {
		s.writeError(w, r, err, gone)
		return
	}
	err = s.writer.AddRule(r.Context(), actor, target, next)
	switch {
	case err == nil:
	case errors.Is(err, store.ErrNotAudited):
		notAudited = true
	default:
		s.log.Error("rule removed but not added again", "path", r.URL.Path, "target", target.AuditTarget(), "type", ruleType, "identifier", identifier, "err", err)
		// The store's refusals are Rudolph's validation, fit to show; anything else may be an AWS error and is not.
		status, why := http.StatusInternalServerError, ""
		if errors.Is(err, store.ErrInvalidArgument) {
			status = http.StatusBadRequest
			why = " Rudolph refused the new rule: " + strings.TrimPrefix(err.Error(), store.ErrInvalidArgument.Error()+": ") + "."
		}
		s.renderError(w, r, status, fmt.Sprintf("The %s rule %s was removed and was not added again, because saving the new rule failed, so it is no longer in force.%s Add the rule again with the add-rule form on the page you came from, with the %s policy and the values you entered. The audit trail shows the removal.", ruleType, identifier, why, policy))
		return
	}
	// Adding a rule starts it without collection, so a rule that was collecting is switched on again. A group rule
	// that no longer allows cannot collect.
	if cur.CollectAllowedEvents && (target.Kind != store.TargetGroup || rudolphrules.GroupRuleCollectable(policy)) {
		err := s.writer.SetRuleCollection(r.Context(), actor, target, ruleType, identifier, true)
		switch {
		case err == nil, errors.Is(err, store.ErrNothingToChange):
		case errors.Is(err, store.ErrNotAudited):
			notAudited = true
		default:
			s.log.Error("rule changed but its collection not carried over", "path", r.URL.Path, "target", target.AuditTarget(), "err", err)
			s.renderError(w, r, http.StatusInternalServerError, "The rule was changed, but collecting its allowed executions could not be turned on again. Turn it on from the rule's Change fold.")
			return
		}
	}
	if notAudited {
		s.writeError(w, r, store.ErrNotAudited, "")
		return
	}
	http.Redirect(w, r, back, http.StatusSeeOther)
}

// prefillChoice is one identifier the pre-filled add-rule page may offer: the
// query parameter it comes in and the rule type it makes.
type prefillChoice struct {
	Param      string
	Label      string
	Type       store.RuleType
	Identifier string
}

// prefillChoices lists a binary's identifiers in the order the pre-filled
// page offers them: a signing ID rule survives updates and is narrower than
// a team ID, and a binary rule breaks on the next update, so it comes last.
func prefillChoices(signingID, teamID, sha256 string) []prefillChoice {
	return []prefillChoice{
		{"signing_id", "Signing ID", store.RuleTypeSigningID, signingID},
		{"team_id", "Team ID", store.RuleTypeTeamID, teamID},
		{"sha256", "Binary", store.RuleTypeBinary, sha256},
	}
}

// newRule shows one global add-rule form for each identifier in the query
// that Rudolph would take for its type, pre-filled, for the "Add a rule"
// links of the top unknown page. Each form posts to addRule like the one on
// the rules page, which checks everything again. The policy defaults to
// ALLOWLIST because unknown binaries are mostly ones to let run.
func (s *server) newRule(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	edit := s.editForms(r)
	var forms []ruleFormData
	for _, c := range prefillChoices(q.Get("signing_id"), q.Get("team_id"), q.Get("sha256")) {
		id := strings.TrimSpace(c.Identifier)
		if !rudolphrules.ValidIdentifier(c.Type, id) {
			continue
		}
		forms = append(forms, ruleFormData{
			Title: "Add a global " + c.Label + " rule", Target: "global", Edit: edit,
			Type: c.Type, Identifier: id, Policy: store.PolicyAllowlist, Open: true,
		})
	}
	if len(forms) == 0 {
		s.renderError(w, r, http.StatusBadRequest, "No identifier here would make a valid rule: a signing ID such as TEAMID:signing.id, a Team ID such as EQHXZ8M8AV, or a SHA-256 of 64 lower-case hexadecimal digits.")
		return
	}
	s.render(w, r, http.StatusOK, "newrule", "Add a rule", "rules", struct {
		Forms []ruleFormData
	}{forms})
}

func (s *server) removeRule(w http.ResponseWriter, r *http.Request) {
	if !s.parseForm(w, r) {
		return
	}
	f := r.PostForm
	target, back, ok := formTarget(f)
	if !ok {
		s.renderError(w, r, http.StatusBadRequest, "Not removed: unknown target.")
		return
	}
	ruleType := store.RuleType(f.Get("type"))
	if !slices.Contains(store.RuleTypes, ruleType) {
		s.renderError(w, r, http.StatusBadRequest, "Not removed: unknown rule type.")
		return
	}
	err := s.writer.RemoveRule(r.Context(), actorOf(r), target, ruleType, strings.TrimSpace(f.Get("identifier")))
	if err != nil {
		s.writeError(w, r, err, "There is no such rule to remove: it may have been removed already, or Rudolph has nothing for this machine.")
		return
	}
	http.Redirect(w, r, back, http.StatusSeeOther)
}

func (s *server) setRuleCollection(w http.ResponseWriter, r *http.Request) {
	if !s.parseForm(w, r) {
		return
	}
	f := r.PostForm
	target, back, ok := formTarget(f)
	if !ok {
		s.renderError(w, r, http.StatusBadRequest, "Not changed: unknown target.")
		return
	}
	ruleType := store.RuleType(f.Get("type"))
	if !slices.Contains(store.RuleTypes, ruleType) {
		s.renderError(w, r, http.StatusBadRequest, "Not changed: unknown rule type.")
		return
	}
	var collect bool
	switch f.Get("collect") {
	case "on":
		collect = true
	case "off":
	default:
		s.renderError(w, r, http.StatusBadRequest, "Not changed: collect must be on or off.")
		return
	}
	err := s.writer.SetRuleCollection(r.Context(), actorOf(r), target, ruleType, strings.TrimSpace(f.Get("identifier")), collect)
	// A second click, or a change made with the CLI meanwhile, leaves the rule as asked.
	if err != nil && !errors.Is(err, store.ErrNothingToChange) {
		s.writeError(w, r, err, "There is no such rule: it may have been removed, the machine rule may have expired, or the group may have been deleted.")
		return
	}
	http.Redirect(w, r, back, http.StatusSeeOther)
}

func (s *server) setTemporaryMode(w http.ResponseWriter, r *http.Request) {
	if !s.parseForm(w, r) {
		return
	}
	id := r.PathValue("id")
	if _, err := s.store.GetMachine(r.Context(), id); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			s.renderError(w, r, http.StatusNotFound, "Machine not found.")
			return
		}
		s.storeError(w, r, err)
		return
	}
	mode := store.ClientMode(r.PostForm.Get("mode"))
	if !slices.Contains(store.ClientModes, mode) {
		s.renderError(w, r, http.StatusBadRequest, "Not saved: unknown client mode.")
		return
	}
	d, ok := parseDuration(r.PostForm.Get("for"))
	if !ok || d < minTemporaryMode || d > maxTemporaryMode {
		s.renderError(w, r, http.StatusBadRequest, "Not saved: for must be a duration from 1m to 30d, such as 2h or 3d.")
		return
	}
	if err := s.writer.SetTemporaryMode(r.Context(), actorOf(r), id, mode, s.now().Add(d).UTC()); err != nil {
		s.writeError(w, r, err, "Machine not found.")
		return
	}
	http.Redirect(w, r, "/machines/"+url.PathEscape(id), http.StatusSeeOther)
}

func (s *server) endTemporaryMode(w http.ResponseWriter, r *http.Request) {
	if !s.parseForm(w, r) {
		return
	}
	id := r.PathValue("id")
	if err := s.writer.EndTemporaryMode(r.Context(), actorOf(r), id); err != nil {
		s.writeError(w, r, err, "Machine not found.")
		return
	}
	http.Redirect(w, r, "/machines/"+url.PathEscape(id), http.StatusSeeOther)
}

// auditRow is one audit entry, with a link to what it changed when that has
// a page.
type auditRow struct {
	store.AuditEntry
	TargetURL string
}

func (s *server) audit(w http.ResponseWriter, r *http.Request) {
	pr, nav, ok := s.pageRequest(w, r, r.URL.Query())
	if !ok {
		return
	}
	page, err := s.store.ListAuditPage(r.Context(), s.now().Add(-auditWindow), pr)
	if err != nil {
		s.storeError(w, r, err)
		return
	}
	rows := make([]auditRow, len(page.Items))
	for i, e := range page.Items {
		rows[i] = auditRow{AuditEntry: e}
		switch {
		case e.Target == "global":
			rows[i].TargetURL = "/rules"
		case e.Target == "ungrouped":
			rows[i].TargetURL = groupURL(store.UngroupedGroup)
		case strings.HasPrefix(e.Target, "machine:"):
			// The CLI records whatever it was given; only an ID Rudolph would
			// accept names a Mac page, so anything else is shown as text.
			if id := strings.TrimPrefix(e.Target, "machine:"); rudolphrules.MachineID(id) == nil {
				rows[i].TargetURL = "/machines/" + url.PathEscape(id)
			}
		case strings.HasPrefix(e.Target, "group:"):
			rows[i].TargetURL = groupURL(strings.TrimPrefix(e.Target, "group:"))
		}
	}
	s.render(w, r, http.StatusOK, "audit", "Audit trail", "audit", struct {
		Entries []auditRow
		Days    int
		Pager   pager
	}{rows, int(auditWindow / (24 * time.Hour)), links("/admin/audit", url.Values{}, nav, page.NextCursor)})
}

// writeError maps a write's error to a response. Invalid input is the
// person's to fix, so its message (Rudolph's validation) is shown; anything
// else is logged and described without details.
func (s *server) writeError(w http.ResponseWriter, r *http.Request, err error, notFound string) {
	// Not audited comes first: a write that failed part-way and could not be
	// audited either may also carry an invalid-argument error, and the
	// unaudited change is what the person must hear about.
	switch {
	case errors.Is(err, store.ErrNotAudited):
		s.log.Error("write not audited", "path", r.URL.Path, "err", err)
		s.renderError(w, r, http.StatusInternalServerError, "The change was saved, at least in part, but it could not be recorded in the audit trail. Tell whoever looks after Rudolph.")
	case errors.Is(err, store.ErrInvalidArgument):
		// The store's own messages, from Rudolph's validation; never an AWS error.
		msg := strings.TrimPrefix(err.Error(), store.ErrInvalidArgument.Error()+": ")
		if len(msg) > 300 {
			msg = msg[:300] + "…"
		}
		s.renderError(w, r, http.StatusBadRequest, "Not saved: "+msg)
	case errors.Is(err, store.ErrNotFound):
		if notFound == "" {
			notFound = "Not found."
		}
		s.renderError(w, r, http.StatusNotFound, notFound)
	case errors.Is(err, store.ErrUnavailable):
		s.renderError(w, r, http.StatusServiceUnavailable, "The data store is not available.")
	default:
		s.log.Error("write failed", "path", r.URL.Path, "err", err)
		s.renderError(w, r, http.StatusInternalServerError, "Something went wrong while saving. Reload the page to see whether anything changed.")
	}
}
