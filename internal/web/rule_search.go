package web

import (
	"errors"
	"net/http"
	"net/url"
	"slices"
	"strings"

	"github.com/turquoise-turtle/rudolph-web/internal/store"
	"github.com/turquoise-turtle/rudolph-web/internal/store/rudolphrules"
)

// ruleSearch is a search for rules by identifier on /rules or a Mac's page. On is false when the page was asked for
// without an identifier, and it then shows its list as usual.
type ruleSearch struct {
	On         bool
	Identifier string
	RuleType   store.RuleType
	Found      []store.Rule
}

// findRules answers ?identifier=<id>[&type=<type>] with the store's point reads. The search is checked here with the
// store's own check first, so that what is refused costs no read, and the refusal says what an identifier looks
// like. ok is false when the response has been written.
func (s *server) findRules(w http.ResponseWriter, r *http.Request, target store.RuleTarget, q url.Values) (ruleSearch, bool) {
	// Surrounding spaces come with a pasted identifier; anything else odd is refused rather than tidied.
	identifier := strings.TrimSpace(q.Get("identifier"))
	if identifier == "" {
		return ruleSearch{}, true
	}
	ruleType := store.RuleType(q.Get("type"))
	if ruleType != "" && !slices.Contains(store.RuleTypes, ruleType) {
		s.renderError(w, r, http.StatusBadRequest, "Unknown rule type.")
		return ruleSearch{}, false
	}
	if _, _, err := rudolphrules.CheckFind(target, ruleType, identifier); err != nil {
		s.searchError(w, r, err)
		return ruleSearch{}, false
	}
	found, err := s.store.FindRules(r.Context(), target, ruleType, identifier)
	if err != nil {
		s.searchError(w, r, err)
		return ruleSearch{}, false
	}
	return ruleSearch{On: true, Identifier: identifier, RuleType: ruleType, Found: found}, true
}

// searchError shows the store's reason for refusing a search, which is written for the person searching (never an
// AWS error); anything else is a store error like any other.
func (s *server) searchError(w http.ResponseWriter, r *http.Request, err error) {
	if !errors.Is(err, store.ErrInvalidArgument) {
		s.storeError(w, r, err)
		return
	}
	msg := strings.TrimPrefix(err.Error(), store.ErrInvalidArgument.Error()+": ")
	s.renderError(w, r, http.StatusBadRequest, "Not searched: "+msg+".")
}
