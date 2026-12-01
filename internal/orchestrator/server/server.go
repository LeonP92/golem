package server

import (
	"log"
	"net/http"
	"time"

	"github.com/leonp92/golem/internal/orchestrator/api"
	"github.com/leonp92/golem/internal/orchestrator/sse"
	"github.com/leonp92/golem/internal/orchestrator/ui"
	ws "github.com/leonp92/golem/internal/orchestrator/ws"
	"gorm.io/gorm"
)

type Server struct {
	DB           *gorm.DB
	Hub          *ws.Hub
	Broker       *sse.Broker
	SecureCookie bool
	BaseURL      string
	// Decision: nil when GitHub sync is not running; set from main.go only
	// when the worker actually started, so a nil *ghsync.Worker is never
	// boxed into this interface; api.Handlers responds 503 then rather than
	// panicking.
	Sync               api.SyncTrigger
	ManualSyncCooldown time.Duration
	// Decision: CSPMode controls the Content-Security-Policy header: "enforce"
	// (default), "report-only", or "off". Set from config.CSPConfig.Mode in
	// cmd/orchestrator/main.go, which validates it; an unset or otherwise
	// unrecognized value is treated as "enforce" by CSPMiddleware.
	CSPMode string
	// Decision: GitHubTokenEnv is the name of the environment variable the GitHub token
	// is read from, passed through to the handlers so a refusal can name the
	// variable this deployment actually uses.
	GitHubTokenEnv string

	Wait api.WaitPolicy

	GitHubDefaultLabel string
}

func New(gdb *gorm.DB, hub *ws.Hub, broker *sse.Broker, secureCookie bool, baseURL string) *Server {
	return &Server{DB: gdb, Hub: hub, Broker: broker, SecureCookie: secureCookie, BaseURL: baseURL}
}

func (s *Server) Routes() http.Handler {
	mux := http.NewServeMux()

	tmpls, err := ui.LoadTemplates()
	if err != nil {
		log.Printf("warn: ui templates failed to load: %v — UI will return 500 on render", err)
	}

	h := api.NewHandlers(s.DB, s.Hub, s.Broker)
	h.BaseURL = s.BaseURL
	h.Sync = s.Sync
	h.ManualSyncCooldown = s.ManualSyncCooldown
	h.GitHubTokenEnv = s.GitHubTokenEnv
	h.Wait = s.Wait
	h.LogEntryHTML = ui.MakeLogEntryRenderer(tmpls)
	h.RegisterShemRoutes(mux)
	h.RegisterTicketRoutes(mux)
	h.RegisterLogRoutes(mux)
	h.RegisterHumanRoutes(mux)
	h.RegisterGitHubRoutes(mux)
	h.RegisterModelRoutes(mux)
	h.RegisterEpicRoutes(mux)
	h.RegisterEpicPlanJobRoutes(mux)

	uiHandlers := ui.NewHandlersWithMap(s.DB, tmpls, s.SecureCookie)
	uiHandlers.GitHubDefaultLabel = s.GitHubDefaultLabel
	uiHandlers.Hub = s.Hub
	uiHandlers.RegisterRoutes(mux)

	mux.HandleFunc("GET /health", func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte("ok")) //nolint:errcheck
	})

	// Decision: inline scripts are allowed by hash, computed from
	// ui.TemplateFS(), the same embedded bytes the renderer parses, so the
	// policy stays in sync as templates change and matches what is served (a
	// disk path would be wrong, and is absent from a binary-only image). If
	// the hashes cannot be computed, do not ship a policy that silently
	// blocks every inline script: log loudly and disable the header
	// regardless of the configured mode.
	mode := s.CSPMode
	var policy string
	hashes, err := InlineScriptHashes(ui.TemplateFS())
	if err != nil {
		log.Printf("ERROR csp: InlineScriptHashes: %v — disabling Content-Security-Policy (mode=off) rather than shipping a stale or empty policy", err)
		mode = cspModeOff
	} else {
		policy = BuildPolicy(hashes)
	}
	return CSPMiddleware(policy, mode)(mux)
}
