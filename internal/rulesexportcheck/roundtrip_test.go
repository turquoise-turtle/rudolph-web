// Package rulesexportcheck_test reads the web view's rules download with Rudolph's own reader, pkg/rulesfile, the one
// `rudolph rules import` uses (owner approved): whatever an admin downloads from /rules can be imported again. It is a
// package of its own so that only it needs a Rudolph pin with pkg/rulesfile; the web package's tests compare the
// download with the CLI's export byte for byte (internal/web/rules_export_test.go).
package rulesexportcheck_test

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/airbnb/rudolph/pkg/rulesfile"

	"github.com/turquoise-turtle/rudolph-web/internal/auth"
	"github.com/turquoise-turtle/rudolph-web/internal/store"
	"github.com/turquoise-turtle/rudolph-web/internal/store/fake"
	"github.com/turquoise-turtle/rudolph-web/internal/testutil/fakeidp"
	"github.com/turquoise-turtle/rudolph-web/internal/web"
)

const (
	tenantID = "11111111-2222-3333-4444-555555555555"
	clientID = "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee"
	origin   = "https://rudolph-web.example.com"
)

var now = time.Date(2026, 9, 17, 12, 0, 0, 0, time.UTC)

// goldenRules are the rules of Rudolph's fixture export, read with Rudolph's reader.
func goldenRules(t *testing.T) []rulesfile.Rule {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("..", "..", "testdata", "rulesfile", "global-rules.json"))
	if err != nil {
		t.Fatal(err)
	}
	rules, err := rulesfile.ReadJSON(bytes.NewReader(b))
	if err != nil {
		t.Fatal(err)
	}
	return rules
}

func download(t *testing.T, rules []rulesfile.Rule, path string) []byte {
	t.Helper()
	s := fake.New()
	for _, r := range rules {
		typ, err := r.RuleType.MarshalText()
		if err != nil {
			t.Fatal(err)
		}
		pol, err := r.Policy.MarshalText()
		if err != nil {
			t.Fatal(err)
		}
		s.AddGlobalRule(store.Rule{RuleType: store.RuleType(typ), Policy: store.Policy(pol), Identifier: r.Identifier,
			CustomMessage: r.CustomMessage, CustomURL: r.CustomURL, EventDetailButtonLabel: r.EventDetailButtonLabel,
			NotificationAppName: r.NotificationAppName, CELExpr: r.CELExpr, Description: r.Description,
			State: store.RuleStateInForce, CollectAllowedEvents: r.CollectAllowedEvents})
	}
	idp := fakeidp.New(t, tenantID, clientID, "secret")
	a, err := auth.New(auth.Config{
		Issuer: idp.Issuer, TenantID: tenantID, ClientID: clientID, ClientSecret: "secret",
		RedirectURL: origin + "/auth/callback", CookieKey: []byte("0123456789abcdef0123456789abcdef"),
		SessionTTL: time.Hour, Now: func() time.Time { return now },
	})
	if err != nil {
		t.Fatal(err)
	}
	h, err := web.New(web.Options{Auth: a, Store: s, Now: func() time.Time { return now }})
	if err != nil {
		t.Fatal(err)
	}
	cookie, err := a.NewSessionCookie(auth.Session{Subject: "oid-ada", Name: "Ada Admin", Username: "ada@example.com", TenantID: tenantID, Roles: []string{auth.RoleAdmin}})
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodGet, origin+path, nil)
	req.AddCookie(cookie)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("%s: status %d\n%s", path, rec.Code, rec.Body)
	}
	return rec.Body.Bytes()
}

func withoutCollect(rules []rulesfile.Rule) []rulesfile.Rule {
	out := make([]rulesfile.Rule, len(rules))
	for i, r := range rules {
		r.CollectAllowedEvents = false
		out[i] = r
	}
	return out
}

func TestDownloadedCSVImportsAsTheRules(t *testing.T) {
	want := goldenRules(t)
	got, recordErrs, err := rulesfile.ReadCSV(bytes.NewReader(download(t, want, "/admin/rules/export.csv")))
	if err != nil || len(recordErrs) != 0 {
		t.Fatalf("Rudolph cannot read the download: %v %v", err, recordErrs)
	}
	if !reflect.DeepEqual(got, withoutCollect(want)) {
		t.Errorf("the download reads back as\n%+v\nwant\n%+v", got, withoutCollect(want))
	}
}

func TestDownloadedJSONImportsAsTheRules(t *testing.T) {
	want := goldenRules(t)
	got, err := rulesfile.ReadJSON(bytes.NewReader(download(t, want, "/admin/rules/export.json")))
	if err != nil {
		t.Fatalf("Rudolph cannot read the download: %v", err)
	}
	if !reflect.DeepEqual(withoutCollect(got), withoutCollect(want)) {
		t.Errorf("the download reads back as\n%+v\nwant\n%+v", got, want)
	}
}

// The download is what Rudolph's own writer makes of the same rules.
func TestDownloadIsRudolphsWriter(t *testing.T) {
	rules := goldenRules(t)
	var csvWant, jsonWant bytes.Buffer
	if err := rulesfile.WriteCSV(&csvWant, rules); err != nil {
		t.Fatal(err)
	}
	if err := rulesfile.WriteJSON(&jsonWant, rules); err != nil {
		t.Fatal(err)
	}
	if got := download(t, rules, "/admin/rules/export.csv"); !bytes.Equal(got, csvWant.Bytes()) {
		t.Errorf("CSV download differs from rulesfile.WriteCSV:\n%s", got)
	}
	if got := download(t, rules, "/admin/rules/export.json"); !bytes.Equal(got, jsonWant.Bytes()) {
		t.Errorf("JSON download differs from rulesfile.WriteJSON:\n%s", got)
	}
}
