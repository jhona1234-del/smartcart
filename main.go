package main

import (
	"context"
	"database/sql"
	"embed"
	"encoding/json"
	"io/fs"
	"log"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"sync"
	"syscall"
	"time"
)

//go:embed web/*
var embeddedWebFS embed.FS

type AddonOptions struct {
	GeminiAPIKey    string `json:"gemini_api_key"`
	NotifyHerbieURL *bool  `json:"notify_herbie_url"`
	HerbieTarget    string `json:"herbie_target"`
	HerbieAPIURL    string `json:"herbie_api_url"`
	PublicURL       string `json:"public_url"`
}

type App struct {
	db                 *sql.DB
	internalKey        string
	authLimiter        *rateLimiter
	feedbackLimiter    *rateLimiter
	devIngress         bool
	geminiAPIKey       string
	geminiBaseURL      string
	notifyHerbieURL    bool
	herbieTarget       string
	herbieAPIURL       string
	fixedPublicURL     string
	publicURLFilePath  string
	supervisorBaseURL  string
	httpClient         *http.Client
	allowTestNFCeHosts bool
	iabotMu            sync.Mutex
	iabotCachedAt      time.Time
	iabotAvailable     bool
	iabotName          string
	tunnelMu           sync.RWMutex
	publicURL          string
	lastNotifiedURL    string
}

func loadAddonOptions() (geminiKey string, notifyHerbie bool, herbieTarget, herbieAPIURL, fixedPublicURL string) {
	notifyHerbie = true
	herbieTarget = "todos"

	if raw, err := os.ReadFile("/data/options.json"); err == nil {
		var opts AddonOptions
		if err := json.Unmarshal(raw, &opts); err == nil {
			geminiKey = strings.TrimSpace(opts.GeminiAPIKey)
			if opts.NotifyHerbieURL != nil {
				notifyHerbie = *opts.NotifyHerbieURL
			}
			if t := strings.TrimSpace(opts.HerbieTarget); t != "" {
				herbieTarget = t
			}
			herbieAPIURL = strings.TrimSpace(opts.HerbieAPIURL)
			fixedPublicURL = strings.TrimRight(strings.TrimSpace(opts.PublicURL), "/")
		}
	}

	if k := strings.TrimSpace(os.Getenv("SMARTCART_GEMINI_API_KEY")); k != "" {
		geminiKey = k
	}
	if v := strings.TrimSpace(strings.ToLower(os.Getenv("SMARTCART_NOTIFY_HERBIE_URL"))); v != "" {
		notifyHerbie = v == "1" || v == "true" || v == "yes" || v == "on"
	}
	if t := strings.TrimSpace(os.Getenv("SMARTCART_HERBIE_TARGET")); t != "" {
		herbieTarget = t
	}
	if u := strings.TrimSpace(os.Getenv("SMARTCART_HERBIE_API_URL")); u != "" {
		herbieAPIURL = u
	}
	if u := strings.TrimRight(strings.TrimSpace(os.Getenv("SMARTCART_PUBLIC_URL")), "/"); u != "" {
		fixedPublicURL = u
	}
	return geminiKey, notifyHerbie, herbieTarget, herbieAPIURL, fixedPublicURL
}

func newApp(db *sql.DB, internalKey string, devIngress bool) *App {
	gKey, notifyHerbie, hTarget, hAPIURL, fixedURL := loadAddonOptions()
	app := &App{
		db:                db,
		internalKey:       internalKey,
		authLimiter:       newRateLimiter(12),
		feedbackLimiter:   newRateLimiter(6),
		devIngress:        devIngress,
		geminiAPIKey:      gKey,
		geminiBaseURL:     "https://generativelanguage.googleapis.com",
		notifyHerbieURL:   notifyHerbie,
		herbieTarget:      hTarget,
		herbieAPIURL:      hAPIURL,
		fixedPublicURL:    fixedURL,
		publicURLFilePath: smartCartPublicURLPath,
		supervisorBaseURL: "http://supervisor",
		httpClient:        &http.Client{Timeout: 20 * time.Second},
	}
	app.preloadLastNotifiedURL()
	return app
}

func (app *App) routes() http.Handler {
	mux := http.NewServeMux()

	mux.HandleFunc("/api/v1/health", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]interface{}{
			"status":         "ok",
			"version":        AppVersion,
			"tunnel_active":  app.getPublicURL() != "",
			"gemini_enabled": app.geminiAPIKey != "",
		})
	})

	// Auth & LGPD
	mux.HandleFunc("/api/v1/auth/register", app.handleRegister)
	mux.HandleFunc("/api/v1/auth/login", app.handleLogin)
	mux.HandleFunc("/api/v1/auth/logout", app.handleLogout)
	mux.HandleFunc("/api/v1/me", app.handleMe)
	mux.HandleFunc("/api/v1/households/join", app.handleJoinHousehold)
	mux.HandleFunc("/api/v1/households/switch", app.handleSwitchHousehold)
	mux.HandleFunc("/api/v1/households/members/decide", app.handleDecideMember)
	mux.HandleFunc("/api/v1/households/invite/rotate", app.handleRotateInvite)
	mux.HandleFunc("/api/v1/households/gemini-key", app.handleHouseholdGeminiKey)
	mux.HandleFunc("/api/v1/feedback", app.handleFeedback)
	mux.HandleFunc("/api/v1/admin/metrics", app.handleAdminMetrics)
	mux.HandleFunc("/api/v1/admin/feedback/", app.handleAdminFeedbackByID)
	mux.HandleFunc("/api/v1/lgpd/export", app.handleLGPDExport)
	mux.HandleFunc("/api/v1/lgpd/account", app.handleLGPDDeleteAccount)
	mux.HandleFunc("/api/v1/audit", app.handleAuditLogs)

	// Shopping & Analytics
	mux.HandleFunc("/api/v1/dashboard", app.handleDashboard)
	mux.HandleFunc("/api/v1/stores", app.handleStores)
	mux.HandleFunc("/api/v1/stores/", app.handleStoreByID)
	mux.HandleFunc("/api/v1/catalog", app.handleCatalog)
	mux.HandleFunc("/api/v1/catalog/", app.handleCatalogByID)
	mux.HandleFunc("/api/v1/aliases/", app.handleAliasByID)
	mux.HandleFunc("/api/v1/list/items", app.handleListItems)
	mux.HandleFunc("/api/v1/list/items/", app.handleListItemByID)
	mux.HandleFunc("/api/v1/trips/finish", app.handleFinishTrip)
	mux.HandleFunc("/api/v1/trips/", app.handleTripByID)
	mux.HandleFunc("/api/v1/tunnel/notify-herbie", app.handleNotifyHerbieTunnel)
	mux.HandleFunc("/api/v1/analytics", app.handleAnalytics)
	mux.HandleFunc("/api/v1/items/", app.handleItemHistory)
	mux.HandleFunc("/api/v1/nfce/parse", app.handleNFCeParse)
	mux.HandleFunc("/api/v1/nfce/apply", app.handleNFCeApply)

	// Embedded PWA static assets (relative-path compatible for HA Ingress & standalone)
	subWeb, err := fs.Sub(embeddedWebFS, "web")
	if err != nil {
		log.Fatalf("embed web fs: %v", err)
	}
	fileServer := http.FileServer(http.FS(subWeb))
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		p := strings.TrimPrefix(r.URL.Path, "/")
		if p == "" {
			p = "index.html"
		}
		if strings.HasSuffix(p, "manifest.webmanifest") {
			w.Header().Set("Content-Type", "application/manifest+json; charset=utf-8")
		} else if strings.HasSuffix(p, "sw.js") {
			w.Header().Set("Content-Type", "application/javascript; charset=utf-8")
			w.Header().Set("Cache-Control", "no-cache")
		} else if p == "index.html" {
			w.Header().Set("Cache-Control", "no-cache")
		}
		fileServer.ServeHTTP(w, r)
	})

	return withSecurityHeaders(mux)
}

func main() {
	dbPath := strings.TrimSpace(os.Getenv("SMARTCART_DB_PATH"))
	if dbPath == "" {
		dbPath = "/data/smartcart.db"
	}
	db, err := openDB(dbPath)
	if err != nil {
		log.Fatalf("Erro ao abrir banco SQLite: %v", err)
	}
	defer db.Close()

	key := loadOrCreateInternalKey("/share/smartcart_internal.key", "/data/smartcart_internal.key")
	app := newApp(db, key, os.Getenv("SMARTCART_DEV_INGRESS") == "1")
	app.initPublicURL()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	go func() {
		app.pushHASensor()
		ticker := time.NewTicker(30 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				app.pushHASensor()
			}
		}
	}()

	port := strings.TrimSpace(os.Getenv("PORT"))
	if port == "" {
		port = "8096"
	}

	go app.startCloudflareTunnel(ctx, port)

	srv := &http.Server{
		Addr:              ":" + port,
		Handler:           app.routes(),
		ReadHeaderTimeout: 10 * time.Second,
	}

	go func() {
		log.Printf("SmartCart v%s ouvindo na porta %s (Gemini IA: %v | Alerta Herbie URL: %v)", AppVersion, port, app.geminiAPIKey != "", app.notifyHerbieURL)
		if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.Fatalf("Erro servidor HTTP: %v", err)
		}
	}()

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, os.Interrupt, syscall.SIGTERM)
	<-sigCh

	cancel()
	shCtx, shCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer shCancel()
	_ = srv.Shutdown(shCtx)
}
