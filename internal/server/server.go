// Package server is the Local Model Works controller: the browser/CLI HTTP
// API, the agent mTLS listener, and the event stream.
package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/jj-link/local-model-works/internal/auth"
	"github.com/jj-link/local-model-works/internal/ca"
	"github.com/jj-link/local-model-works/internal/commands"
	"github.com/jj-link/local-model-works/internal/config"
	"github.com/jj-link/local-model-works/internal/db"
	"github.com/jj-link/local-model-works/internal/deploy"
	"github.com/jj-link/local-model-works/internal/deploygroup"
	"github.com/jj-link/local-model-works/internal/downloads"
	"github.com/jj-link/local-model-works/internal/events"
	"github.com/jj-link/local-model-works/internal/fabric"
	"github.com/jj-link/local-model-works/internal/jobs"
	"github.com/jj-link/local-model-works/internal/moduleapi"
	"github.com/jj-link/local-model-works/internal/modules"
	"github.com/jj-link/local-model-works/internal/nodes"
	"github.com/jj-link/local-model-works/internal/recipe"
	"github.com/jj-link/local-model-works/internal/recipe/repositorycompiler"
	"github.com/jj-link/local-model-works/internal/recipebuilder"
	recipeassistant "github.com/jj-link/local-model-works/internal/recipebuilder/assistant"
	"github.com/jj-link/local-model-works/internal/runs"
	"github.com/jj-link/local-model-works/internal/servingtelemetry"
	"github.com/jj-link/local-model-works/internal/settings"
	"github.com/jj-link/local-model-works/internal/telemetry"
	nodev1 "github.com/jj-link/local-model-works/proto/node/v1"
)

const sessionCookie = "lmw_session"

type userCtxKey struct{}

// Deps wires the server's dependencies.
type Deps struct {
	// Ctx is the process lifecycle context: jobs and schedules run against
	// it and stop when it is cancelled.
	Ctx              context.Context
	Cfg              config.Server
	DB               *sql.DB
	Q                *db.Queries
	CA               *ca.CA
	Sessions         *auth.Sessions
	HeartbeatTimeout time.Duration // default 30s
	Version          string
	Commit           string
}

// Server is the controller.
type Server struct {
	cfg              config.Server
	ctx              context.Context
	db               *sql.DB
	q                *db.Queries
	ca               *ca.CA
	sessions         *auth.Sessions
	bus              *events.EventBus
	nodes            *nodes.Registry
	commands         *commands.Broker
	fabrics          *fabric.Service
	jobs             *jobs.Registry
	settings         *settings.Registry
	telemetry        *telemetry.Service
	env              *moduleapi.Env
	modules          []moduleapi.Module
	heartbeatTimeout time.Duration
	version          string
	commit           string

	mu        sync.Mutex
	agentSrv  *http.Server
	agentAddr string

	logins loginLimiter

	runs    *runs.Service
	deploys *deploy.Service
	serving *servingtelemetry.Service
}

// New assembles a Server: the core domain services, the first-party module
// backends (compiled in via internal/modules.Constructors), and the module
// job/settings registries.
func New(d Deps) *Server {
	hbt := d.HeartbeatTimeout
	if hbt <= 0 {
		hbt = 30 * time.Second
	}
	bus := events.NewEventBus(d.Q)
	nodes := nodes.NewRegistry()
	broker := commands.New()
	runRoot := d.Cfg.RunRoot()
	runsSvc := runs.New(d.DB, d.Q, bus, runRoot)
	deploys := deploy.New(d.DB, d.Q, bus, runsSvc, nodes)
	deploys.SetCommands(broker)
	go deploys.RunRepositoryUpdateCoordinator(d.Ctx)
	groups := deploygroup.New(d.DB, d.Q, bus, runsSvc, deploys, deploygroup.WorkloadContainers{Nodes: nodes, Commands: broker})
	go groups.Run(d.Ctx)
	fabrics := fabric.New(d.Q, bus)
	jobsReg := jobs.New(runsSvc, runRoot, d.Ctx, d.DB, d.Q)
	settingsReg := settings.New(d.Q)
	telemetrySvc := telemetry.New(d.DB, d.Q)
	go telemetrySvc.RunRetention(d.Ctx)
	servingPoll := servingtelemetry.New(deploys, telemetrySvc)
	go servingPoll.Run(d.Ctx)

	v, err := recipe.NewValidator()
	if err != nil {
		panic(fmt.Sprintf("recipe validator: %v", err))
	}
	recipes, err := recipe.New(d.DB, d.Q, bus, v, d.Cfg.CatalogRoot(), d.Cfg.RecipeRoot())
	if err != nil {
		panic(fmt.Sprintf("recipe store: %v", err))
	}
	compilerRegistry := repositorycompiler.NewRegistry(v)
	recipes.SetRepositoryCompilerRegistry(compilerRegistry)
	recipes.SetInstallHook(func() {
		nodes.Broadcast(&nodev1.ServerMessage{Body: &nodev1.ServerMessage_ReconcileRequest{
			ReconcileRequest: &nodev1.ReconcileRequest{Reason: "artifact.rescan"},
		}})
	})
	go recipes.RunUpdateChecker(d.Ctx, recipe.DefaultUpdateCheckInterval)
	builder := recipebuilder.New(d.Q, d.Cfg.StateRoot, v, recipes)
	builder.SetDB(d.DB)
	builder.SetRepositoryCompilerRegistry(compilerRegistry)
	if _, err := builder.ReconcileOperations(d.Ctx); err != nil {
		panic(fmt.Sprintf("reconcile recipe draft operations: %v", err))
	}
	assistantManager := recipeassistant.NewCodex(d.Ctx, d.Cfg.CodexBinary, d.Cfg.StateRoot)
	box, err := auth.NewSecretBox(d.Cfg.SecretKeyPath())
	if err != nil {
		panic(fmt.Sprintf("secret box: %v", err))
	}
	downloadsSvc := downloads.New(d.DB, d.Q, runsSvc, nodes, box, d.CA, recipes, jobsReg)
	deploys.SetDownloads(downloadsSvc)
	if err := downloadsSvc.Reconcile(d.Ctx); err != nil {
		panic(fmt.Sprintf("reconcile recipe downloads: %v", err))
	}
	env := &moduleapi.Env{
		Ctx: d.Ctx, Q: d.Q, DB: d.DB, Bus: bus, CA: d.CA,
		Deploy: deploys, Groups: groups, Fabrics: fabrics, Recipes: recipes, RecipeBuilder: builder,
		Downloads:       downloadsSvc,
		RecipeAssistant: assistantManager, Runs: runsSvc,
		Jobs: jobsReg, Settings: settingsReg, Secrets: box, Telemetry: telemetrySvc,
		Nodes: nodes, Commands: broker, RunRoot: runRoot,
	}
	s := &Server{
		cfg:              d.Cfg,
		ctx:              d.Ctx,
		db:               d.DB,
		q:                d.Q,
		ca:               d.CA,
		sessions:         d.Sessions,
		bus:              bus,
		nodes:            nodes,
		commands:         broker,
		fabrics:          fabrics,
		jobs:             jobsReg,
		settings:         settingsReg,
		telemetry:        telemetrySvc,
		env:              env,
		heartbeatTimeout: hbt,
		version:          d.Version,
		commit:           d.Commit,
		runs:             runsSvc,
		deploys:          deploys,
		serving:          servingPoll,
	}
	for _, ctor := range modules.Constructors {
		m := ctor(env)
		s.modules = append(s.modules, m)
		m.RegisterJobs(jobsReg)
		m.RegisterSettings(settingsReg)
	}
	jobsReg.StartSchedules()
	return s
}

// Bus is the event stream.
func (s *Server) Bus() *events.EventBus { return s.bus }

// Nodes is the live agent session registry.
func (s *Server) Nodes() *nodes.Registry { return s.nodes }

// Commands is the agent command-result broker.
func (s *Server) Commands() *commands.Broker { return s.commands }

// Env is the module service surface.
func (s *Server) Env() *moduleapi.Env { return s.env }

// Deployments is the serving deployment service.
func (s *Server) Deployments() *deploy.Service { return s.deploys }

// Runs is the run/state-machine service.
func (s *Server) Runs() *runs.Service { return s.runs }

// Recover marks one-shot runs interrupted by a previous crash and returns
// the count. A fresh controller has no agent sessions, so every node the
// previous process left online goes offline until its agent reconnects.
// Deployment dispatch resumes when agents reconnect (Converge).
func (s *Server) Recover(ctx context.Context) (int, error) {
	interrupted, err := s.runs.MarkInterrupted(ctx)
	if err != nil {
		return 0, err
	}
	nodes, err := s.q.ListNodes(ctx)
	if err != nil {
		return 0, err
	}
	for _, node := range nodes {
		if node.Status == "online" && !s.nodes.Online(node.ID) {
			s.markOffline(ctx, node.ID)
		}
	}
	return interrupted, nil
}

// Routes builds the browser/CLI HTTP API.
func (s *Server) Routes() http.Handler {
	r := chi.NewRouter()
	r.Use(s.securityHeaders)
	r.Route("/api/v1", func(v chi.Router) {
		v.Get("/healthz", s.handleHealth)
		v.Post("/login", s.handleLogin)
		v.Post("/browser-login", s.handleBrowserLogin)
		v.With(s.requireAuth).Group(func(a chi.Router) {
			a.Post("/logout", s.handleLogout)
			a.Get("/session", s.handleSession)
			a.Get("/system/info", s.handleSystemInfo)
			a.Get("/modules", s.handleModules)
			a.Get("/events", s.handleEvents)
			a.Get("/metrics", s.handleMetrics)
			a.Post("/migration/scan", s.handleMigrationScan)
			a.Post("/migration/import", s.handleMigrationImport)
			a.Post("/enrollment-tokens", s.handleCreateEnrollmentToken)
			a.Get("/enrollment-tokens", s.handleListEnrollmentTokens)
			a.Delete("/enrollment-tokens/{id}", s.handleDeleteEnrollmentToken)
			// First-party module routes (compiled list; the core keeps no
			// feature handlers).
			for _, m := range s.modules {
				m.RegisterHTTP(a)
			}
		})
	})
	r.NotFound(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/api/") {
			writeErr(w, http.StatusNotFound, "resource.not_found", "no such endpoint")
			return
		}
		webServe(w, r)
	})
	return r
}

func (s *Server) handleMetrics(w http.ResponseWriter, r *http.Request) {
	body, err := s.telemetry.Prometheus(r.Context())
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "telemetry.metrics", err.Error())
		return
	}
	w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(body))
}

// securityHeaders applies the baseline hardening response headers.
func (s *Server) securityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		nonce, err := newCSPNonce()
		if err != nil {
			http.Error(w, "secure random unavailable", http.StatusInternalServerError)
			return
		}
		h := w.Header()
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Referrer-Policy", "no-referrer")
		h.Set("Content-Security-Policy", cspPolicy(nonce))
		next.ServeHTTP(w, r.WithContext(contextWithCSPNonce(r.Context(), nonce)))
	})
}

// requireAuth keeps browser session/Origin/CSRF authentication intact and
// admits service tokens only on their explicit read/write route allowlist.
func (s *Server) requireAuth(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if authorization := r.Header.Get("Authorization"); authorization != "" {
			if _, err := r.Cookie(sessionCookie); err == nil {
				writeErr(w, http.StatusUnauthorized, "auth.mixed_credentials", "session and bearer credentials cannot be combined")
				return
			}
			const prefix = "Bearer "
			if !strings.HasPrefix(authorization, prefix) || strings.ContainsAny(strings.TrimPrefix(authorization, prefix), " \t\r\n") {
				writeErr(w, http.StatusUnauthorized, "auth.unauthorized", "missing or invalid API token")
				return
			}
			token := strings.TrimPrefix(authorization, prefix)
			if !auth.ValidateAPIToken(token) {
				writeErr(w, http.StatusUnauthorized, "auth.unauthorized", "missing or invalid API token")
				return
			}
			row, err := s.q.GetAPITokenByHash(r.Context(), auth.APITokenHash(token))
			if err != nil {
				writeErr(w, http.StatusUnauthorized, "auth.unauthorized", "missing or invalid API token")
				return
			}
			var scopeList []string
			if json.Unmarshal([]byte(row.ScopesJson), &scopeList) != nil {
				writeErr(w, http.StatusUnauthorized, "auth.unauthorized", "missing or invalid API token")
				return
			}
			principal := &auth.APITokenPrincipal{ID: row.ID, Name: row.Name, Scopes: make(map[string]struct{}, len(scopeList))}
			for _, scope := range scopeList {
				principal.Scopes[scope] = struct{}{}
			}
			required := requiredAPITokenScope(r.Method, r.URL.Path)
			if required == "" || !principal.HasScope(required) {
				writeErr(w, http.StatusForbidden, "auth.scope", "API token does not permit this operation")
				return
			}
			next.ServeHTTP(w, r.WithContext(auth.ContextWithAPITokenPrincipal(r.Context(), principal)))
			return
		}

		token := ""
		if cookie, err := r.Cookie(sessionCookie); err == nil {
			token = cookie.Value
		}
		mutating := r.Method == http.MethodPost || r.Method == http.MethodPut || r.Method == http.MethodDelete || r.Method == http.MethodPatch
		if mutating {
			if _, err := s.sessions.Validate(token, "", false); err != nil {
				writeErr(w, http.StatusUnauthorized, "auth.unauthorized", "missing or invalid session")
				return
			}
			expectedOrigin, err := s.cfg.NormalizedPublicOrigin()
			if err != nil || r.Header.Get("Origin") != expectedOrigin {
				writeErr(w, http.StatusForbidden, "auth.origin", "missing or invalid Origin")
				return
			}
		}
		sess, err := s.sessions.Validate(token, r.Header.Get("X-CSRF-Token"), mutating)
		if err != nil {
			if mutating {
				writeErr(w, http.StatusForbidden, "auth.csrf", "missing or invalid X-CSRF-Token")
				return
			}
			writeErr(w, http.StatusUnauthorized, "auth.unauthorized", "missing or invalid session")
			return
		}
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), userCtxKey{}, sess.Username)))
	})
}

func requiredAPITokenScope(method, path string) string {
	relative := strings.TrimPrefix(path, "/api/v1")
	if method == http.MethodGet && (relative == "/deployments" || relative == "/deployment-groups" ||
		(strings.HasPrefix(relative, "/deployments/") && !strings.Contains(strings.TrimPrefix(relative, "/deployments/"), "/")) ||
		(strings.HasPrefix(relative, "/deployment-groups/") && !strings.Contains(strings.TrimPrefix(relative, "/deployment-groups/"), "/"))) {
		return auth.ScopeDeploymentsRead
	}
	if method == http.MethodPost && relative == "/benchmarks" ||
		method == http.MethodPost && strings.HasPrefix(relative, "/benchmarks/") && strings.HasSuffix(relative, "/cancel") {
		return auth.ScopeBenchmarksWrite
	}
	if method == http.MethodGet && (relative == "/benchmarks" || strings.HasPrefix(relative, "/benchmarks/")) {
		return auth.ScopeBenchmarksRead
	}
	return ""
}

// NodeAddr is the bound address of the mTLS listener (after
// StartAgentListener).
func (s *Server) NodeAddr() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.agentAddr
}

// dbTime renders timestamps in the schema's canonical format.
func dbTime(t time.Time) string { return t.UTC().Format("2006-01-02T15:04:05.000Z") }

// parseDBTime parses the schema's canonical timestamp.
func parseDBTime(v string) (time.Time, error) {
	if t, err := time.Parse("2006-01-02T15:04:05.000Z", v); err == nil {
		return t, nil
	}
	return time.Parse(time.RFC3339, v)
}
