package api

import (
	"encoding/json"
	"net/http"
	"time"

	"github.com/gorilla/websocket"
	"github.com/leonp92/golem/internal/models"
	"github.com/leonp92/golem/internal/orchestrator/auth"
	"github.com/leonp92/golem/internal/orchestrator/db"
	"github.com/leonp92/golem/internal/orchestrator/rbac"
	"github.com/leonp92/golem/internal/orchestrator/sse"
	"github.com/leonp92/golem/internal/orchestrator/urlnorm"
	ws "github.com/leonp92/golem/internal/orchestrator/ws"
	"gorm.io/gorm"
)

type Handlers struct {
	DB           *gorm.DB
	Hub          *ws.Hub
	Broker       *sse.Broker
	LogEntryHTML func(sse.LogEntryEvent) string
	BaseURL      string
	// Decision: nil whenever GitHub sync is not running (no repos enabled or
	// no token); handlers must check for nil and respond 503 rather than
	// panic.
	Sync               SyncTrigger
	ManualSyncCooldown time.Duration
	// Decision: the NAME of the env var holding the GitHub token
	// (github.token_env, renamable); used only to tell an operator which
	// variable to set; empty falls back to the documented default.
	GitHubTokenEnv string
	Wait           WaitPolicy
}

func NewHandlers(gdb *gorm.DB, hub *ws.Hub, broker *sse.Broker) *Handlers {
	return &Handlers{DB: gdb, Hub: hub, Broker: broker}
}

var upgrader = websocket.Upgrader{
	CheckOrigin: func(r *http.Request) bool { return true },
}

func (h *Handlers) RegisterShemRoutes(mux *http.ServeMux) {
	mux.Handle("GET /api/shems/me", auth.RequireAPIKey(h.DB)(http.HandlerFunc(h.getShem)))
	mux.Handle("PUT /api/shems/me", auth.RequireAPIKey(h.DB)(http.HandlerFunc(h.register)))
	mux.Handle("DELETE /api/shems/me", auth.RequireAPIKey(h.DB)(http.HandlerFunc(h.deregister)))
	mux.Handle("GET /api/shems",
		auth.RequireSession(h.DB)(rbac.Require(rbac.PermShemView)(http.HandlerFunc(h.listShems))))
	mux.Handle("GET /api/ws", auth.RequireAPIKey(h.DB)(http.HandlerFunc(h.wsUpgrade)))
}

func (h *Handlers) register(w http.ResponseWriter, r *http.Request) {
	shem := auth.ShemFromRequest(r)
	var body struct {
		SupportsEpics bool     `json:"supports_epics"`
		Name          string   `json:"name"`
		Repos         []string `json:"repos"`
		Backend       *struct {
			Name    string         `json:"name"`
			Catalog models.Catalog `json:"catalog"`
		} `json:"backend"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	normalized := make([]string, len(body.Repos))
	for i, repo := range body.Repos {
		normalized[i] = urlnorm.Normalize(repo)
	}
	reposJSON, _ := json.Marshal(normalized)
	now := time.Now()
	updates := map[string]any{"supports_epics": body.SupportsEpics, "repos": string(reposJSON), "status": "online", "last_heartbeat": now}
	// Decision: A nil Backend leaves both columns alone: an older shem must not blank them.
	if body.Backend != nil {
		if err := body.Backend.Catalog.Validate(); err != nil {
			http.Error(w, "backend catalog: "+err.Error(), http.StatusBadRequest)
			return
		}
		catalogJSON, _ := json.Marshal(body.Backend.Catalog)
		updates["backend"], updates["catalog"] = body.Backend.Name, string(catalogJSON)
	}
	h.DB.Model(shem).Updates(updates)
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]any{"shem_id": shem.ID}) //nolint:errcheck
}

func (h *Handlers) deregister(w http.ResponseWriter, r *http.Request) {
	shem := auth.ShemFromRequest(r)
	h.DB.Model(shem).Updates(map[string]any{"status": "offline", "current_ticket": nil})
	h.Hub.Unregister(shem.ID)
	w.WriteHeader(http.StatusNoContent)
}

func withLimit(s db.Shem) db.Shem {
	if until := s.UsageLimit(); until != nil {
		s.Limit = &db.ShemLimit{Kind: "usage_limit", Backend: s.Backend, Until: *until}
	}
	return s
}

func (h *Handlers) getShem(w http.ResponseWriter, r *http.Request) {
	shem, err := h.shemRow(auth.ShemFromRequest(r).ID)
	if err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(withLimit(shem)) //nolint:errcheck
}

func (h *Handlers) listShems(w http.ResponseWriter, r *http.Request) {
	var shems []db.Shem
	h.DB.Find(&shems)
	for i, s := range shems {
		shems[i] = withLimit(s)
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(shems) //nolint:errcheck
}

func (h *Handlers) wsUpgrade(w http.ResponseWriter, r *http.Request) {
	shem := auth.ShemFromRequest(r)
	conn, err := upgrader.Upgrade(w, r, nil)
	if err != nil {
		http.Error(w, "upgrade failed", http.StatusBadRequest)
		return
	}
	var repos []string
	json.Unmarshal([]byte(shem.Repos), &repos) //nolint:errcheck
	h.Hub.Register(shem.ID, conn, repos...)

	shemID := shem.ID
	go func() {
		defer h.Hub.UnregisterConn(shemID, conn)
		for {
			_, _, err := conn.ReadMessage()
			if err != nil {
				return
			}
			// Decision: status too, not only the time: the reaper marks a shem
			// offline on a stale heartbeat, and a shem that was only slow
			// (never re-registering) otherwise showed offline for good.
			h.DB.Model(&db.Shem{}).Where("id = ?", shemID).Updates(map[string]any{
				"last_heartbeat": time.Now(), "status": "online",
			})
		}
	}()
}
