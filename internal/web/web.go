// Package web serves rudolph-web's server-rendered pages.
package web

import (
	"bytes"
	"context"
	"crypto/sha256"
	"embed"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"html/template"
	"io/fs"
	"log/slog"
	"net/http"
	"net/url"
	"path"
	"strings"
	"time"

	"github.com/turquoise-turtle/rudolph-web/internal/auth"
	"github.com/turquoise-turtle/rudolph-web/internal/clicmd"
	"github.com/turquoise-turtle/rudolph-web/internal/macmodels"
	"github.com/turquoise-turtle/rudolph-web/internal/santacel"
	"github.com/turquoise-turtle/rudolph-web/internal/store"
)

// DefaultPageSize is used when Options.PageSize is zero.
const DefaultPageSize = 50

//go:embed templates/*.html
var templateFS embed.FS

//go:embed static
var staticFS embed.FS

// localTimeScript rewrites each <time datetime> element's text to show the time in the browser's zone beside UTC. No
// request header carries the browser's zone, so this is the one script the pages run; the CSP allows it by hash
// only. It is kept out of static so it is never served as a file the CSP would have to allow.
//
//go:embed localtime.js
var localTimeScript string

// localTimeScriptHash is the CSP source for localTimeScript. The layout inserts the script as template.JS, which
// html/template writes unchanged, so the hash matches the bytes the browser sees.
var localTimeScriptHash = func() string {
	sum := sha256.Sum256([]byte(localTimeScript))
	return "'sha256-" + base64.StdEncoding.EncodeToString(sum[:]) + "'"
}()

// staticFile is one embedded asset as served under a single URL.
type staticFile struct {
	name         string // the file's real name, which ServeContent uses for the content type
	data         []byte
	etag         string
	cacheControl string
}

// staticFiles maps each servable name to its file, and staticURLs maps each file's real name to the URL pages link.
//
// CloudFront's CachingOptimized policy ignores query strings, so a ?v= suffix would not reach the cache key; the
// content hash goes in the file name instead. That URL changes whenever the file does, so it can be cached for good
// and a deploy needs no invalidation. Any other hash is not served: caching it for good would pin whatever it
// returned. The plain name still works (old bookmarks, the cached HTML of an open tab) but is revalidated every time.
var staticFiles, staticURLs = loadStatic()

func loadStatic() (map[string]staticFile, map[string]string) {
	entries, err := fs.ReadDir(staticFS, "static")
	if err != nil {
		panic(err)
	}
	files := map[string]staticFile{}
	urls := map[string]string{}
	for _, e := range entries {
		// Only one path segment is ever served, so a subdirectory's files would be unreachable anyway.
		if e.IsDir() {
			continue
		}
		name := e.Name()
		data, err := fs.ReadFile(staticFS, "static/"+name)
		if err != nil {
			panic(err)
		}
		sum := sha256.Sum256(data)
		digest := hex.EncodeToString(sum[:])[:16]
		etag := `"` + digest + `"`
		ext := path.Ext(name)
		hashed := strings.TrimSuffix(name, ext) + "." + digest + ext
		files[name] = staticFile{name: name, data: data, etag: etag, cacheControl: "no-cache"}
		files[hashed] = staticFile{name: name, data: data, etag: etag, cacheControl: "public, max-age=31536000, immutable"}
		urls[name] = "/static/" + hashed
	}
	return files, urls
}

// Options configures the web handler.
type Options struct {
	Auth     *auth.Authenticator
	Store    store.Reader
	PageSize int              // 1..store.MaxPageSize; 0 means DefaultPageSize
	Now      func() time.Time // optional; for tests
	Logger   *slog.Logger     // optional
	// CLIEnv is the Rudolph environment the copy-and-paste CLI commands name
	// (ENV=<CLIEnv>); empty leaves ENV to the operator's shell.
	CLIEnv string
	// TopListStaleAfter is how old a top list may be before its page warns
	// that the ranker may have stopped; 0 means DefaultTopListStaleAfter.
	TopListStaleAfter time.Duration
	// Writer lets Rudolph.Admin add, change and remove rules, set temporary client
	// modes, the fleet's holiday mode and the minimum Santa version, and add Macs to a Lockdown group. Nil keeps the view read-only: no forms are shown and the write
	// routes do not exist. The audit trail is read through Store either way.
	Writer store.Writer
	// FleetStaleAfter is how old the fleet job's snapshot may be before the
	// fleet pages warn that the job may have stopped; 0 means
	// DefaultFleetStaleAfter.
	FleetStaleAfter time.Duration
	// FleetRunner lets Rudolph.Admin start Rudolph's fleet job from the admin
	// page. Nil, or without Writer, there is no button and no route: starting
	// the job is an admin action like the others, and its rerun guard and
	// audit entry are the Writer's.
	FleetRunner FleetRunner
	// RankerRunner does the same for Rudolph's ranker, which builds the top
	// lists. Either runner can be set without the other.
	RankerRunner RankerRunner
}

// FleetRunner starts one run of Rudolph's fleet job and returns without
// waiting for it; a run takes up to 15 minutes. In production it is an
// asynchronous Lambda invocation (internal/awslambda).
type FleetRunner interface {
	Start(ctx context.Context) error
}

// RankerRunner starts one run of Rudolph's ranker and returns without
// waiting for it; a run takes up to 5 minutes. It is a type of its own so
// that a runner of one function cannot be passed where the other's belongs
// by its field name alone.
type RankerRunner interface {
	Start(ctx context.Context) error
}

type server struct {
	auth     *auth.Authenticator
	store    store.Reader
	pageSize int
	now      func() time.Time
	log      *slog.Logger
	pages    map[string]*template.Template
	// cli builds the commands of /admin/cli with the deployment's cli_env; the other pages' commands are template
	// functions over the same builder (cliFuncs).
	cli clicmd.Builder

	topListStaleAfter time.Duration
	fleetStaleAfter   time.Duration
	writer            store.Writer
	// minVersionCache holds the minimum Santa version in force for the
	// machine pages; see minVersionInForce.
	minVersionCache minVersionCache
	// fleetRunner is nil unless the fleet job can be started: Options.FleetRunner
	// with a writer. rankerRunner is the same for the ranker.
	fleetRunner  FleetRunner
	rankerRunner RankerRunner
}

// New returns the complete application handler: auth routes, static assets
// and role-protected pages, wrapped with security headers and cross-origin
// protection for unsafe methods.
func New(opts Options) (http.Handler, error) {
	if opts.Auth == nil {
		return nil, errors.New("web: Auth is required")
	}
	if opts.Store == nil {
		return nil, errors.New("web: Store is required")
	}
	if opts.PageSize == 0 {
		opts.PageSize = DefaultPageSize
	}
	if opts.PageSize < 1 || opts.PageSize > store.MaxPageSize {
		return nil, fmt.Errorf("web: PageSize must be 1..%d", store.MaxPageSize)
	}
	if opts.TopListStaleAfter == 0 {
		opts.TopListStaleAfter = DefaultTopListStaleAfter
	}
	if opts.TopListStaleAfter < 0 {
		return nil, errors.New("web: TopListStaleAfter must not be negative")
	}
	if opts.FleetStaleAfter == 0 {
		opts.FleetStaleAfter = DefaultFleetStaleAfter
	}
	if opts.FleetStaleAfter < 0 {
		return nil, errors.New("web: FleetStaleAfter must not be negative")
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	if opts.Logger == nil {
		opts.Logger = slog.Default()
	}
	// The copy-and-paste commands are for deployments where the web view cannot make the change itself; with editing
	// on no page shows them, to admins or viewers (owner decision, 2026-12-08).
	showCLI := opts.Writer == nil
	cli := clicmd.New(opts.CLIEnv)
	pages, err := parseTemplates(cliFuncs(cli), template.FuncMap{"showCLI": func() bool { return showCLI }})
	if err != nil {
		return nil, err
	}
	s := &server{
		auth:     opts.Auth,
		store:    opts.Store,
		pageSize: opts.PageSize,
		now:      opts.Now,
		log:      opts.Logger,
		pages:    pages,
		cli:      cli,

		topListStaleAfter: opts.TopListStaleAfter,
		fleetStaleAfter:   opts.FleetStaleAfter,
		writer:            opts.Writer,
	}
	if opts.Writer != nil {
		s.fleetRunner = opts.FleetRunner
		s.rankerRunner = opts.RankerRunner
	}

	mux := http.NewServeMux()
	opts.Auth.Mount(mux)

	// Only known files are served, one path segment deep: no directory
	// listings, no redirects into the tree.
	mux.Handle("GET /static/{file}", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f, ok := staticFiles[r.PathValue("file")]
		if !ok {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Cache-Control", f.cacheControl)
		w.Header().Set("ETag", f.etag)
		http.ServeContent(w, r, f.name, time.Time{}, bytes.NewReader(f.data))
	}))

	// Browsers ask for /favicon.ico on their own, whatever the page links, so it answers with the PNG icon (browsers
	// read a PNG under that name) rather than a 404 or the sign-in redirect. Its name never changes, so it is
	// revalidated. Behind CloudFront it falls under the default, uncached behaviour, which is fine for one small file.
	favicon := staticFiles["favicon.png"]
	mux.Handle("GET /favicon.ico", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/png")
		w.Header().Set("Cache-Control", "no-cache")
		w.Header().Set("ETag", favicon.etag)
		http.ServeContent(w, r, "favicon.ico", time.Time{}, bytes.NewReader(favicon.data))
	}))

	viewer := func(h http.HandlerFunc) http.Handler { return opts.Auth.RequireOr(auth.RoleViewer, h, s.forbidden) }
	mux.Handle("GET /{$}", viewer(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/machines", http.StatusFound)
	}))
	mux.Handle("GET /machines", viewer(s.machines))
	mux.Handle("GET /machines/{id}", viewer(s.machineDetail))
	mux.Handle("GET /machines/{id}/unknown", viewer(s.machineUnknown))
	mux.Handle("GET /rules", viewer(s.rules))
	mux.Handle("GET /rules/cel", viewer(s.celRules))
	mux.Handle("GET /groups", viewer(s.groups))
	mux.Handle("GET /groups/{name}", viewer(s.groupDetail))
	mux.Handle("GET /groups/{name}/members", viewer(s.groupMembers))
	mux.Handle("GET /events", viewer(s.events))
	mux.Handle("GET /events/file-access", viewer(s.fileAccessEvents))
	mux.Handle("GET /events/top-blocked", viewer(s.topBlocked))
	mux.Handle("GET /events/top-allowed", viewer(s.topAllowed))
	mux.Handle("GET /events/top-unknown", viewer(s.topUnknown))
	mux.Handle("GET /fleet", viewer(s.fleet))
	mux.Handle("GET /fleet/health/{category}", viewer(s.fleetHealthList))
	mux.Handle("GET /fleet/readiness", viewer(s.readiness))
	mux.Handle("GET /fleet/readiness/macs", viewer(s.readinessMacs))
	admin := func(h http.HandlerFunc) http.Handler { return opts.Auth.RequireOr(auth.RoleAdmin, h, s.forbidden) }
	mux.Handle("GET /admin", admin(s.admin))
	// The audit trail is read-only and also lists the CLI's changes, so admins
	// see who changed what even when the web view cannot edit (owner request).
	mux.Handle("GET /admin/audit", admin(s.audit))
	// Reading the settings needs no writes, so admins see them with editing
	// off too, like the audit trail.
	mux.Handle("GET /admin/config", admin(s.globalConfig))
	// The CLI reference is for what the web view cannot do with editing on either (a rule from a file on the admin's
	// own Mac, bulk rules, retiring a Mac, maintenance), so unlike the pages' own commands it does not go away then.
	mux.Handle("GET /admin/cli", admin(s.cliPage))
	// A download of every global rule is a read like the rule list, but of all of it at once and in a form made to
	// be carried off, so it is the admins' alone. It is a GET of data, not a page: the session cookie is SameSite=Lax
	// and the response carries no CORS headers, so another site can at most send an admin's browser here to save the
	// file to that admin's own disk, never read it.
	mux.Handle("GET /admin/rules/export.csv", admin(s.exportRulesCSV))
	mux.Handle("GET /admin/rules/export.json", admin(s.exportRulesJSON))
	if s.writer != nil {
		// Every POST passes the cross-origin protection below before it gets
		// here, and only an admin's reaches the handler.
		// Only a page of forms, but like the other editing routes it exists
		// only with editing on, as nothing could be saved from it otherwise.
		mux.Handle("GET /admin/rules/new", admin(s.newRule))
		mux.Handle("POST /admin/rules", admin(s.addRule))
		mux.Handle("POST /admin/rules/remove", admin(s.removeRule))
		mux.Handle("POST /admin/rules/edit", admin(s.editRule))
		mux.Handle("POST /admin/rules/collect", admin(s.setRuleCollection))
		mux.Handle("POST /admin/machines/{id}/temporary-mode", admin(s.setTemporaryMode))
		mux.Handle("POST /admin/machines/{id}/temporary-mode/end", admin(s.endTemporaryMode))
		mux.Handle("POST /admin/machines/{id}/rules/move", admin(s.moveMachineRules))
		mux.Handle("POST /admin/groups", admin(s.createGroup))
		mux.Handle("POST /admin/groups/update", admin(s.updateGroup))
		mux.Handle("POST /admin/groups/delete", admin(s.deleteGroup))
		mux.Handle("POST /admin/groups/config", admin(s.updateGroupConfig))
		mux.Handle("POST /admin/machines/{id}/groups", admin(s.assignGroup))
		mux.Handle("POST /admin/machines/{id}/groups/remove", admin(s.unassignGroup))
		mux.Handle("POST /admin/config", admin(s.updateGlobalConfig))
		mux.Handle("POST /admin/config/min-santa-version", admin(s.setMinSantaVersion))
		mux.Handle("POST /admin/config/min-santa-version/default", admin(s.clearMinSantaVersion))
		mux.Handle("POST /admin/machines/{id}/config", admin(s.updateMachineConfig))
		mux.Handle("POST /admin/machines/{id}/clean-sync", admin(s.cleanSync))
		mux.Handle("POST /admin/fleet/holiday", admin(s.setFleetHoliday))
		mux.Handle("POST /admin/fleet/holiday/end", admin(s.endFleetHoliday))
		mux.Handle("POST /admin/fleet/cohort", admin(s.assignCohort))
		if s.fleetRunner != nil {
			mux.Handle("POST /admin/fleet/run", admin(s.runFleetJob))
		}
		if s.rankerRunner != nil {
			mux.Handle("POST /admin/ranker/run", admin(s.runRanker))
		}
	}

	csp := strings.Join([]string{
		"default-src 'none'",
		"script-src " + localTimeScriptHash,
		"style-src 'self'",
		"img-src 'self'",
		// Logout POSTs to self and is then redirected to Entra's end-session endpoint.
		"form-action 'self' " + opts.Auth.IssuerOrigin(),
		"frame-ancestors 'none'",
		"base-uri 'none'",
	}, "; ")
	// Unsafe methods must come from this site. Behind CloudFront or a custom
	// domain the Lambda sees its own host, so the browser-visible origin (the
	// redirect URL's) is trusted as well; every other cross-origin request is
	// rejected. The header middleware wraps the protection, so rejections
	// carry the same headers as any other response.
	protection := http.NewCrossOriginProtection()
	if o := opts.Auth.RedirectOrigin(); o != "" {
		if err := protection.AddTrustedOrigin(o); err != nil {
			return nil, fmt.Errorf("web: trusted origin: %w", err)
		}
	}
	protection.SetDenyHandler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Only the deny handler is replaced, so ask the protection again for its reason to keep the signed-out 403
		// exactly as before: plain, and the same for every path.
		reason := "Forbidden."
		if err := protection.Check(r); err != nil {
			reason = err.Error()
		}
		sr, ok := s.auth.WithSession(r)
		if !ok {
			http.Error(w, reason, http.StatusForbidden)
			return
		}
		s.renderError(w, sr, http.StatusForbidden, "This request came from another site, so it was refused. Go back to the page and try again from there.")
	}))
	return securityHeaders(csp, protection.Handler(s.notFound(mux))), nil
}

// notFound keeps the site's structure from anyone without a session (owner: "I don't want randoms to be able to see
// our site structure"). Signed out, every path outside /auth/, /static/ and /favicon.ico gets auth's unauthenticated response, the
// same one Require gives a real page, whether or not the path exists, exists only with editing on, or is used with a
// method it does not take. Signed in without Rudolph.Viewer, or as a viewer anywhere under /admin, it answers the
// same 403 for every path before the mux is consulted (requiredRole). Otherwise the mux's own 404 for an unmatched
// path (including the write routes when editing is off) and its 405 for a known path with the wrong
// method become the site's error page, like the 403; the 405 keeps its Allow header. A matched route's own 404s (an unknown static file, a missing machine)
// are its business and pass through.
func (s *server) notFound(mux *http.ServeMux) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Sign-in itself and the static files must work without a session; they reveal nothing about the pages.
		// /favicon.ico is exempt by its exact path only, because browsers request it on their own, even on the
		// sign-in page, and a redirect there would send a signed-out visitor's icon request to Microsoft.
		if strings.HasPrefix(r.URL.Path, "/auth/") || strings.HasPrefix(r.URL.Path, "/static/") ||
			(r.URL.Path == "/favicon.ico" && (r.Method == http.MethodGet || r.Method == http.MethodHead)) {
			mux.ServeHTTP(w, r)
			return
		}
		sr, ok := s.auth.WithSession(r)
		if !ok {
			s.auth.Unauthenticated(w, r)
			return
		}
		// Anyone in the tenant can sign in, so the role checks come before the mux: otherwise a 404 or 405 beside a
		// route's 403 would tell a user without the role which paths exist and whether editing is on.
		if role := requiredRole(sr); role != "" {
			w.Header().Set("Cache-Control", "no-store")
			s.forbidden(w, sr, role)
			return
		}
		if _, pattern := mux.Handler(r); pattern != "" {
			mux.ServeHTTP(w, r)
			return
		}
		// The mux does not say whether an unmatched request is a 404 or a 405, only by the status it writes.
		mux.ServeHTTP(&muxErrorWriter{ResponseWriter: w, render: func(w http.ResponseWriter, code int) {
			msg := "There is no page at this address."
			if code == http.StatusMethodNotAllowed {
				msg = "This address does not accept that kind of request."
			}
			s.renderError(w, sr, code, msg)
		}}, r)
	})
}

// requiredRole returns the role the signed-in request lacks for its path, or "" when the mux should answer. Without
// Rudolph.Viewer nothing on the site is theirs, so every path needs it; a viewer may see every page outside /admin
// anyway, so only /admin and below need Rudolph.Admin. An admin sees the real routes, including editing-off 404s.
func requiredRole(r *http.Request) string {
	sess, _ := auth.SessionFromContext(r.Context())
	switch {
	case !sess.HasRole(auth.RoleViewer):
		return auth.RoleViewer
	case sess.HasRole(auth.RoleAdmin):
		return ""
	case r.URL.Path == "/admin" || strings.HasPrefix(r.URL.Path, "/admin/"):
		return auth.RoleAdmin
	}
	return ""
}

// muxErrorWriter replaces a 404 or 405 written through it with render's response and discards the mux's own plain
// body. Headers the mux set first, such as a 405's Allow, stay. Any other status passes through unchanged.
type muxErrorWriter struct {
	http.ResponseWriter
	render   func(w http.ResponseWriter, code int)
	replaced bool
}

func (w *muxErrorWriter) WriteHeader(code int) {
	if w.replaced {
		return
	}
	if code == http.StatusNotFound || code == http.StatusMethodNotAllowed {
		w.replaced = true
		w.render(w.ResponseWriter, code)
		return
	}
	w.ResponseWriter.WriteHeader(code)
}

// Unwrap lets http.ResponseController reach the underlying writer.
func (w *muxErrorWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (w *muxErrorWriter) Write(b []byte) (int, error) {
	if w.replaced {
		return len(b), nil
	}
	return w.ResponseWriter.Write(b)
}

func securityHeaders(csp string, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Content-Security-Policy", csp)
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("X-Frame-Options", "DENY")
		h.Set("Referrer-Policy", "same-origin")
		h.Set("Strict-Transport-Security", "max-age=31536000")
		h.Set("Cache-Control", "no-store")
		next.ServeHTTP(w, r)
	})
}

// ---------------------------------------------------------------------------
// Rendering

type layoutData struct {
	Title   string
	Nav     string
	User    auth.Session
	IsAdmin bool
	Page    any
}

var funcs = template.FuncMap{
	// The machine list's last seen is a UTC date (Rudolph's LastSeenDay), not
	// a time, so showing midnight would be misleading.
	"day": func(t time.Time) string {
		if t.IsZero() {
			return "—"
		}
		return t.UTC().Format(time.DateOnly)
	},
	// The layout's one script, written unchanged (see localTimeScriptHash).
	"localTimeScript": func() template.JS { return template.JS(localTimeScript) },
	// The content-hashed URL of an embedded static file (see staticFiles). An unknown name fails the render rather
	// than linking a 404.
	"static": func(name string) (string, error) {
		u, ok := staticURLs[name]
		if !ok {
			return "", fmt.Errorf("web: no static file %q", name)
		}
		return u, nil
	},
	"machineURL": func(id string) string { return "/machines/" + url.PathEscape(id) },
	// The retire section of /admin/cli with its commands filled in for this Mac.
	"retireURL": func(id string) string { return "/admin/cli?" + url.Values{"machine": {id}}.Encode() + "#retire" },
	"eventsForMachineURL": func(id string) string {
		return "/events?" + url.Values{"machine": {id}}.Encode()
	},
	"fileAccessEventsForMachineURL": func(id string) string {
		return "/events/file-access?" + url.Values{"machine": {id}}.Encode()
	},
	// What to tell an admin about a stored CEL expression that Santa compiles (env_values on older Macs).
	"celWarnings":     santacel.Warnings,
	"legacySanta":     store.LegacySantaVersion,
	"modelName":       macmodels.Name,
	"groupURL":        groupURL,
	"groupMembersURL": groupMembersURL,
	"groupLabel":      groupLabel,
	"ungrouped":       func() string { return store.UngroupedGroup },
	"addRuleForm":     editFuncs["addRuleForm"],
	"removeRuleForm":  editFuncs["removeRuleForm"],
	"editRuleForm":    editFuncs["editRuleForm"],
	"canEditRule":     editFuncs["canEditRule"],
	"canCollect":      editFuncs["canCollect"],
	"orDash": func(s string) string {
		if s == "" {
			return "—"
		}
		return s
	},
}

// cliCommand is one labelled command in a "Commands" disclosure.
type cliCommand struct {
	Label   string
	Command string
}

// cliCommandGroup is the commands for one rule type a table row can be
// matched by, shown as its own disclosure inside "Commands".
type cliCommandGroup struct {
	Label      string
	Identifier string
	Commands   []cliCommand
}

// ruleTypeChoice is a rule type a row offers and the row's identifier for it.
type ruleTypeChoice struct {
	label string
	t     store.RuleType
	id    string
}

// cliFuncs gives the templates the copy-and-paste CLI commands. Each returns
// "" when no command can be built (an identifier of the wrong shape), and the
// templates then show nothing.
func cliFuncs(b clicmd.Builder) template.FuncMap {
	str := func(cmd string, ok bool) string {
		if !ok {
			return ""
		}
		return cmd
	}
	// Machine rules made from the web view are for a quick unblock, so they
	// expire after a day.
	const machineRuleExpiry = "24h"
	// groups builds one group per rule type, in the order given, leaving out
	// a type whose identifier the CLI would refuse (the builder checks each
	// type's shape) so the page never shows a command that fails.
	groups := func(choices []ruleTypeChoice, build func(t store.RuleType, id string) []cliCommand) []cliCommandGroup {
		var out []cliCommandGroup
		for _, c := range choices {
			var cmds []cliCommand
			for _, cc := range build(c.t, c.id) {
				if cc.Command != "" {
					cmds = append(cmds, cc)
				}
			}
			if len(cmds) > 0 {
				out = append(out, cliCommandGroup{Label: c.label, Identifier: c.id, Commands: cmds})
			}
		}
		return out
	}
	global := func(verb string, t store.RuleType, id string) string {
		return str(b.Rule(verb, t, id, clicmd.Global()))
	}
	return template.FuncMap{
		// Whether the pages show the commands at all; New replaces it when editing is on.
		"showCLI": func() bool { return true },
		// Most useful first: a signing ID rule survives updates and is
		// narrower than a team ID; a CDHash or binary rule breaks on the next
		// update, so it is the last resort.
		"eventCmdGroups": func(signingID, teamID, cdhash, sha256, machine string) []cliCommandGroup {
			return groups([]ruleTypeChoice{
				{"Signing ID", store.RuleTypeSigningID, signingID},
				{"Team ID", store.RuleTypeTeamID, teamID},
				{"CDHash", store.RuleTypeCDHash, cdhash},
				{"Binary", store.RuleTypeBinary, sha256},
			}, func(t store.RuleType, id string) []cliCommand {
				return []cliCommand{
					{"Allow on this Mac for 24 hours", str(b.Rule("allow", t, id, clicmd.Machine(machine, machineRuleExpiry)))},
					{"Allow everywhere", global("allow", t, id)},
					{"Block everywhere", global("deny", t, id)},
				}
			})
		},
		// Top lists span machines, so they offer global rules only.
		"topCmdGroups": func(signingID, teamID, sha256 string) []cliCommandGroup {
			return groups([]ruleTypeChoice{
				{"Signing ID", store.RuleTypeSigningID, signingID},
				{"Team ID", store.RuleTypeTeamID, teamID},
				{"Binary", store.RuleTypeBinary, sha256},
			}, func(t store.RuleType, id string) []cliCommand {
				return []cliCommand{
					{"Block everywhere", global("deny", t, id)},
					{"Allow everywhere", global("allow", t, id)},
				}
			})
		},
		"cliRuleGroup": func(verb string, t store.RuleType, id, group string) string {
			return str(b.Rule(verb, t, id, clicmd.Group(group)))
		},
		"cliRemoveGlobal": func(t store.RuleType, id string) string {
			return str(b.Remove(t, id, clicmd.Global()))
		},
		"cliRemoveMachine": func(t store.RuleType, id, machine string) string {
			return str(b.Remove(t, id, clicmd.Machine(machine, "")))
		},
		"cliCollectGlobal": func(t store.RuleType, id string, on bool) string {
			return str(b.CollectAllowedEvents(t, id, clicmd.Global(), on))
		},
		"cliCollectMachine": func(t store.RuleType, id, machine string, on bool) string {
			return str(b.CollectAllowedEvents(t, id, clicmd.Machine(machine, ""), on))
		},
		"cliCollectGroup": func(t store.RuleType, id, group string, on bool) string {
			return str(b.CollectAllowedEvents(t, id, clicmd.Group(group), on))
		},
		"cliGroupFileAccess": func(group, action string) string { return str(b.GroupFileAccessOverride(group, action)) },
		"cmd":                func(label, command string) cliCommand { return cliCommand{label, command} },
		"cliFleetMinVersion": func(version string) string { return str(b.FleetMinSantaVersion(version)) },
		"cliMachineRules":    func(machine string) string { return str(b.MachineRules(machine)) },
		"cliConfigGet":       func(machine string) string { return str(b.ConfigGet(machine)) },
		"cliEndTemporary":    func(machine string) string { return str(b.EndTemporaryMode(machine)) },
		"cliMonitorFor2h":    func(machine string) string { return str(b.TemporaryMode(machine, store.ClientModeMonitor, "2h")) },
	}
}

func parseTemplates(extra ...template.FuncMap) (map[string]*template.Template, error) {
	base := template.New("layout.html").Funcs(funcs).Funcs(displayFuncs)
	for _, fm := range extra {
		base = base.Funcs(fm)
	}
	base, err := base.ParseFS(templateFS, "templates/layout.html")
	if err != nil {
		return nil, err
	}
	names, err := fs.Glob(templateFS, "templates/*.html")
	if err != nil {
		return nil, err
	}
	pages := map[string]*template.Template{}
	for _, name := range names {
		short := strings.TrimSuffix(strings.TrimPrefix(name, "templates/"), ".html")
		if short == "layout" {
			continue
		}
		t, err := template.Must(base.Clone()).ParseFS(templateFS, name)
		if err != nil {
			return nil, err
		}
		if err := escapeOutput(t); err != nil {
			return nil, fmt.Errorf("%s: %w", name, err)
		}
		pages[short] = t
	}
	return pages, nil
}

func (s *server) render(w http.ResponseWriter, r *http.Request, status int, page, title, nav string, data any) {
	sess, _ := auth.SessionFromContext(r.Context())
	var buf bytes.Buffer
	err := s.pages[page].ExecuteTemplate(&buf, "layout.html", layoutData{
		Title: title, Nav: nav, User: sess, IsAdmin: sess.HasRole(auth.RoleAdmin), Page: data,
	})
	if err != nil {
		s.log.Error("render failed", "page", page, "err", err)
		http.Error(w, "Internal error.", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	_, _ = w.Write(invisibleAsCharRefs(buf.Bytes()))
}

func (s *server) renderError(w http.ResponseWriter, r *http.Request, status int, msg string) {
	title := fmt.Sprintf("%d %s", status, http.StatusText(status))
	s.render(w, r, status, "error", title, "", struct {
		Status  int
		Message string
	}{status, msg})
}

// forbidden renders the 403 for a signed-in user without the route's role in
// the site's layout, so they still see who they are signed in as and can sign
// out and try another account.
func (s *server) forbidden(w http.ResponseWriter, r *http.Request, role string) {
	s.renderError(w, r, http.StatusForbidden, auth.ForbiddenMessage(role))
}

// storeError maps data-layer errors to responses without leaking details.
func (s *server) storeError(w http.ResponseWriter, r *http.Request, err error) {
	switch {
	case errors.Is(err, store.ErrInvalidCursor):
		s.renderError(w, r, http.StatusBadRequest, "This page link is invalid or has expired. Start again from the first page.")
	case errors.Is(err, store.ErrInvalidArgument):
		s.renderError(w, r, http.StatusBadRequest, "Invalid filter.")
	case errors.Is(err, store.ErrNotFound):
		s.renderError(w, r, http.StatusNotFound, "Not found.")
	case errors.Is(err, store.ErrUnavailable):
		s.renderError(w, r, http.StatusServiceUnavailable, "The data store is not available.")
	default:
		s.log.Error("store error", "path", r.URL.Path, "err", err)
		s.renderError(w, r, http.StatusInternalServerError, "Something went wrong while reading data.")
	}
}
