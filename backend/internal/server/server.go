package server

import (
	"context"
	"fmt"
	"log"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/hyperbolic2346/gatehouse/internal/api"
	"github.com/hyperbolic2346/gatehouse/internal/db"
	"github.com/hyperbolic2346/gatehouse/internal/frigate"
	"github.com/hyperbolic2346/gatehouse/internal/gate"
	"github.com/hyperbolic2346/gatehouse/internal/ws"
)

// Config holds the configuration for the HTTP server.
type Config struct {
	Port         int
	FrontendDir  string
	JWTSecret    string
	FrigateURL   string
	Go2rtcURL    string
	MQTTBroker   string
	MQTTUsername string
	MQTTPassword string
	DBPath       string
	GateCameras  []string
}

// Server is the main HTTP server for the gatehouse application.
type Server struct {
	cfg      Config
	db       *db.DB
	hub      *ws.Hub
	frigate  *frigate.Client
	gateCtrl *gate.Controller
	httpSrv  *http.Server
}

// New creates a new Server. The caller must supply an already-opened DB,
// a running WebSocket hub, a Frigate client, and a gate controller.
func New(cfg Config, database *db.DB, hub *ws.Hub, frigateClient *frigate.Client, gateCtrl *gate.Controller) *Server {
	return &Server{
		cfg:      cfg,
		db:       database,
		hub:      hub,
		frigate:  frigateClient,
		gateCtrl: gateCtrl,
	}
}

// Start builds the route tree and starts listening. It blocks until the
// server is shut down.
func (s *Server) Start() error {
	mux := http.NewServeMux()

	authMW := api.AuthMiddleware(s.cfg.JWTSecret, s.db)

	authHandler := &api.AuthHandler{DB: s.db, JWTSecret: s.cfg.JWTSecret}
	eventsHandler := &api.EventsHandler{Frigate: s.frigate}
	gatesHandler := &api.GatesHandler{Controller: s.gateCtrl, DB: s.db}
	usersHandler := &api.UsersHandler{DB: s.db, Frigate: s.frigate}

	// --- Public routes ---
	mux.HandleFunc("POST /api/login", authHandler.Login)

	// --- Authenticated routes ---
	mux.Handle("POST /api/logout", authMW(http.HandlerFunc(authHandler.Logout)))
	mux.Handle("GET /api/me", authMW(http.HandlerFunc(authHandler.Me)))
	// Self-service: hide/show cameras within the user's permitted set.
	mux.Handle("PUT /api/me/cameras", authMW(http.HandlerFunc(authHandler.UpdateCameraVisibility)))

	// Events
	mux.Handle("GET /api/events", authMW(http.HandlerFunc(eventsHandler.List)))
	mux.Handle("DELETE /api/events/{id}", authMW(api.AdminOnly(http.HandlerFunc(eventsHandler.Delete))))
	mux.Handle("GET /api/events/{id}/thumbnail.jpg", authMW(http.HandlerFunc(eventsHandler.Thumbnail)))
	mux.Handle("GET /api/events/{id}/clip.mp4", authMW(http.HandlerFunc(eventsHandler.Clip)))

	// Live streams (MSE over WebSocket, proxied to go2rtc)
	streamHandler := &api.StreamHandler{Go2rtcURL: s.cfg.Go2rtcURL}
	mux.Handle("GET /api/stream/mse", authMW(http.HandlerFunc(streamHandler.ProxyMSE)))
	// HLS fallback for browsers without MediaSource (older iPhones/iPads)
	mux.Handle("GET /api/stream/hls/{path...}", authMW(http.HandlerFunc(streamHandler.ProxyHLS)))

	// WebRTC (kept as fallback)
	mux.Handle("POST /api/webrtc/offer", authMW(http.HandlerFunc(eventsHandler.WebRTCOffer)))

	// Gates
	mux.Handle("GET /api/gates", authMW(http.HandlerFunc(gatesHandler.Status)))
	mux.Handle("POST /api/gates/{id}/open", authMW(http.HandlerFunc(gatesHandler.Open)))
	mux.Handle("POST /api/gates/{id}/hold", authMW(http.HandlerFunc(gatesHandler.Hold)))
	mux.Handle("POST /api/gates/{id}/release", authMW(http.HandlerFunc(gatesHandler.Release)))

	// Scheduled holds
	schedulesHandler := &api.SchedulesHandler{DB: s.db, Controller: s.gateCtrl, Changed: s.SchedulesChanged}
	mux.Handle("GET /api/schedules", authMW(http.HandlerFunc(schedulesHandler.List)))
	mux.Handle("POST /api/schedules", authMW(http.HandlerFunc(schedulesHandler.Create)))
	mux.Handle("DELETE /api/schedules/{id}", authMW(http.HandlerFunc(schedulesHandler.Cancel)))

	// Audit log (admin only)
	activityHandler := &api.ActivityHandler{DB: s.db}
	mux.Handle("GET /api/activity", authMW(api.AdminOnly(http.HandlerFunc(activityHandler.List))))

	// Users (admin only)
	mux.Handle("GET /api/users", authMW(api.AdminOnly(http.HandlerFunc(usersHandler.List))))
	mux.Handle("POST /api/users", authMW(api.AdminOnly(http.HandlerFunc(usersHandler.Create))))
	mux.Handle("POST /api/users/import", authMW(api.AdminOnly(http.HandlerFunc(usersHandler.Import))))
	mux.Handle("PUT /api/users/{id}", authMW(api.AdminOnly(http.HandlerFunc(usersHandler.Update))))
	mux.Handle("DELETE /api/users/{id}", authMW(api.AdminOnly(http.HandlerFunc(usersHandler.Delete))))

	// Camera catalog for assigning permissions (admin only)
	mux.Handle("GET /api/cameras", authMW(api.AdminOnly(http.HandlerFunc(usersHandler.ListCameras))))

	// WebSocket — pass the user's permitted cameras so the hub only delivers
	// events for cameras this client may view.
	mux.Handle("GET /api/ws", authMW(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var cameras []string
		var gates []int
		if user := api.UserFromContext(r.Context()); user != nil {
			cameras = user.Cameras
			gates = api.PermittedGates(user)
		}
		s.hub.HandleWebSocket(w, r, cameras, gates)
	})))

	// Static file serving with SPA fallback
	mux.Handle("/", spaHandler(s.cfg.FrontendDir))

	handler := corsMiddleware(mux)

	addr := fmt.Sprintf(":%d", s.cfg.Port)
	s.httpSrv = &http.Server{
		Addr:    addr,
		Handler: handler,
		// Drop clients that connect and never finish sending their headers.
		ReadHeaderTimeout: 10 * time.Second,
	}

	log.Printf("HTTP server listening on %s", addr)
	return s.httpSrv.ListenAndServe()
}

// SchedulesChanged tells connected clients to refresh their scheduled holds.
func (s *Server) SchedulesChanged() {
	s.hub.Broadcast([]byte(`{"type":"schedules_changed"}`))
}

// Shutdown gracefully shuts down the HTTP server, waiting for active
// connections to finish until the context is cancelled.
func (s *Server) Shutdown(ctx context.Context) error {
	return s.httpSrv.Shutdown(ctx)
}

// appRoutes are the pages the SvelteKit app renders; each is served
// index.html and routed client-side.
var appRoutes = map[string]bool{
	"/":       true,
	"/login":  true,
	"/admin":  true,
	"/admin/": true,
}

// spaHandler returns an http.Handler that serves static files from dir and
// index.html for the app's own pages. Any other path is logged and
// redirected to the home page, which sends logged-out visitors to /login:
// neighbours still have bookmarks into the old PHP site (/index.php,
// /ajax_list.php, /media/...) on this hostname. Missing build assets and
// unknown /api/ paths stay 404s.
func spaHandler(dir string) http.Handler {
	fileServer := http.FileServer(http.Dir(dir))
	indexFile := filepath.Join(dir, "index.html")

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Clean the path to prevent directory traversal.
		path := filepath.Clean("/" + r.URL.Path)

		// Serve real files (but not directory listings).
		if info, err := os.Stat(filepath.Join(dir, path)); err == nil && !info.IsDir() {
			fileServer.ServeHTTP(w, r)
			return
		}

		if appRoutes[path] || appRoutes[r.URL.Path] {
			if _, err := os.Stat(indexFile); err != nil {
				http.NotFound(w, r)
				return
			}
			http.ServeFile(w, r, indexFile)
			return
		}

		if strings.HasPrefix(path+"/", "/_app/") || strings.HasPrefix(path+"/", "/api/") {
			logUnknownPath(r, "not found")
			http.NotFound(w, r)
			return
		}

		logUnknownPath(r, "redirected to /")
		http.Redirect(w, r, "/", http.StatusFound)
	})
}

// logUnknownPath records a request for a path the app does not serve, so
// stale bookmarks and broken links show up in the pod log.
func logUnknownPath(r *http.Request, outcome string) {
	ip := r.Header.Get("CF-Connecting-IP")
	if ip == "" {
		ip = r.RemoteAddr
	}
	slog.Info("unknown path", "outcome", outcome, "method", r.Method, "uri", r.URL.RequestURI(),
		"host", r.Host, "ip", ip, "user_agent", r.UserAgent(), "referer", r.Referer())
}

// corsMiddleware adds CORS headers for development (localhost:5173).
func corsMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		origin := r.Header.Get("Origin")
		if origin == "http://localhost:5173" || origin == "http://127.0.0.1:5173" {
			w.Header().Set("Access-Control-Allow-Origin", origin)
			w.Header().Set("Access-Control-Allow-Methods", "GET, POST, PUT, DELETE, OPTIONS")
			w.Header().Set("Access-Control-Allow-Headers", "Content-Type, Authorization")
			w.Header().Set("Access-Control-Allow-Credentials", "true")
			w.Header().Set("Access-Control-Max-Age", "86400")
		}

		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}

		next.ServeHTTP(w, r)
	})
}
