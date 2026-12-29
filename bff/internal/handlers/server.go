package handlers

import (
	"context"
	"encoding/json"
	"log"
	"net/http"
	"sync"
	"time"

	"salt-bff/internal/ami"
	"salt-bff/internal/auth"
	"salt-bff/internal/cache"
	"salt-bff/internal/config"
	"salt-bff/internal/sessions"
)

const (
	catalogTTL      = 30 * time.Second
	epgTTL          = 5 * time.Minute
	activeEventsTTL = 30 * time.Second
	newsTTL         = 5 * time.Minute
	bibleTTL        = 12 * time.Hour

	defaultAnonKey = "eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9.eyJyb2xlIjoiYW5vbiIsImlzcyI6InN1cGFiYXNlIiwiaWF0IjoxNzg3MzM2Mjk0LCJleHAiOjE5NDUwMTYyOTR9.9YCCl_oRCYHQIR3eAhUeLF-SiBqGIxaT9WqCS-YFtNw"
	edgeGoAPIBase  = "https://edge.solofx.net/api/v1"
)

// Server holds shared BFF dependencies and Wave 1 caches.
type Server struct {
	cfg      config.Config
	http     *http.Client
	purger   *cache.Purger
	firebase *auth.FirebaseVerifier

	tvAuth      *sessions.TVAuth
	emailOTP    *sessions.EmailOTP
	tvLoginHTML string
	amiClient   *ami.Client

	radioSyncMu        sync.Mutex
	lastRadioStateJSON string

	catalogCache      *cache.SingleSlot
	epgTodayCache     *cache.SingleSlot
	epgFullCache      *cache.SingleSlot
	epgWindowCache    *cache.BoundedCache
	activeEventsCache *cache.SingleSlot
	newsCache         *cache.BoundedCache
	bibleCache        *cache.BoundedCache

	epgMu               sync.Mutex
	epgFullLastFailedAt time.Time
	epgLastForcedAt     time.Time
}

// NewServer constructs a configured BFF HTTP server with Wave 1 handlers.
func NewServer(cfg config.Config, client *http.Client) *Server {
	sa, err := auth.ParseServiceAccount(
		cfg.FirebaseProjectID,
		cfg.FirebaseServiceAccountJSON,
		cfg.FirebaseServiceAccountEmail,
		cfg.FirebaseServiceAccountKey,
	)
	if err != nil {
		log.Printf("[BFF Auth] service account parse warning: %v", err)
	}

	sessionStore := sessions.NewStore(client, cfg.UpstashRedisURL, cfg.UpstashRedisToken)
	relayKey := cfg.EmailRelayKey
	if relayKey == "" {
		relayKey = cfg.MeshServiceKey
	}

	return &Server{
		cfg:         cfg,
		http:        client,
		purger:      cache.NewPurger(client, cfg.CloudflareAPIToken, cfg.CloudflareZoneID, cfg.PublicBFFURL),
		firebase:    auth.NewFirebaseVerifier(cfg.FirebaseProjectID, cfg.FirebaseWebAPIKey, client),
		tvAuth:      sessions.NewTVAuth(sessionStore, sa, cfg.PublicBFFURL),
		emailOTP:    sessions.NewEmailOTP(sessionStore, sa, client, cfg.GoAPIURL, relayKey),
		tvLoginHTML: sessions.BuildTVLoginHTML(cfg.FirebaseWebAPIKey, cfg.FirebaseProjectID, cfg.FirebaseAuthDomain, cfg.FirebaseWebAppID),
		amiClient: ami.NewClient(ami.Config{
			Host:     cfg.AsteriskAMIHost,
			Port:     cfg.AsteriskAMIPort,
			Username: cfg.AsteriskAMIUser,
			Secret:   cfg.AsteriskAMISecret,
		}),
		catalogCache:      cache.NewSingleSlot(catalogTTL),
		epgTodayCache:     cache.NewSingleSlot(epgTTL),
		epgFullCache:      cache.NewSingleSlot(epgTTL),
		epgWindowCache:    cache.NewBoundedCache(64, 0),
		activeEventsCache: cache.NewSingleSlot(activeEventsTTL),
		newsCache:         cache.NewBoundedCache(200, newsTTL),
		bibleCache:        cache.NewBoundedCache(500, bibleTTL),
	}
}

// Handler returns the complete HTTP handler chain with Cache-Control and
// structured access logging middleware.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()

	// Health
	mux.HandleFunc("GET /healthz", s.handleHealthz)

	// Wave 1: Catalog & Share
	mux.HandleFunc("GET /api/v1/bff/ondemand/catalog", s.handleCatalog)
	mux.HandleFunc("POST /api/v1/bff/ondemand/purge-cache", s.handleCatalogPurgeLegacy)
	mux.HandleFunc("POST /api/v1/bff/ondemand/purge-cache-admin", s.handleCatalogPurgeAdmin)
	mux.HandleFunc("GET /api/v1/bff/share/show/{showId}", s.handleShareShow)

	// Wave 1: EPG
	mux.HandleFunc("GET /api/v1/bff/epg", s.handleEPG)
	mux.HandleFunc("POST /api/v1/bff/epg/purge-cache", s.handleEPGPurge)

	// Wave 1: Ads & Active Events
	mux.HandleFunc("GET /api/v1/bff/ads", s.handleAds)
	mux.HandleFunc("GET /api/v1/bff/redis/get/events:active", s.handleActiveEvents)

	// Wave 1: News
	mux.HandleFunc("GET /api/v1/bff/news/articles", s.handleNewsArticles)
	mux.HandleFunc("GET /api/v1/bff/news/article", s.handleNewsArticle)
	mux.HandleFunc("GET /api/v1/bff/news/menu", s.handleNewsMenu)
	mux.HandleFunc("POST /api/v1/bff/news/purge-cache", s.handleNewsPurge)

	// Wave 1: Bible
	mux.HandleFunc("GET /api/v1/bff/bible/chapter", s.handleBibleChapter)
	mux.HandleFunc("GET /api/v1/bff/bible/compare", s.handleBibleCompare)

	// Wave 2: Chat (strictly uncached) & generic Redis proxy
	mux.HandleFunc("GET /api/v1/bff/chat", s.handleChat)
	mux.HandleFunc("GET /api/v1/bff/redis/{command}/{key}", s.handleRedisProxy)
	mux.HandleFunc("POST /api/v1/bff/redis/set/{key}", s.handleRedisSet)

	// Wave 2: Keyless payment bridge -> Go mesh (salt-gofn)
	mux.HandleFunc("POST /api/v1/bff/payments/yo/initiate", s.proxyPayment("initiateYoDeposit"))
	mux.HandleFunc("POST /api/v1/bff/payments/yo/status", s.proxyPayment("checkYoTransactionStatus"))
	mux.HandleFunc("POST /api/v1/bff/payments/yo/kyc", s.proxyPayment("getMsisdnKycInfo"))
	mux.HandleFunc("POST /api/v1/bff/payments/momo/initiate", s.proxyPayment("initiateMomoPayment"))
	mux.HandleFunc("POST /api/v1/bff/payments/momo/status", s.proxyPayment("checkMomoPaymentStatus"))

	// Wave 2: Media, WHEP streaming proxy, return-feed status, SFX signing, Bunny
	mux.HandleFunc("POST /api/v1/bff/sfx/sign", s.handleSFXSign)
	mux.HandleFunc("GET /api/v1/bff/streams/{streamId}", s.handleStreams)
	mux.HandleFunc("GET /api/v1/bff/bunny/collections", s.handleBunnyCollections)
	mux.HandleFunc("GET /api/v1/bff/return-feed/status", s.handleReturnFeedStatus)
	for _, method := range []string{"OPTIONS", "GET", "POST", "PATCH", "DELETE"} {
		mux.HandleFunc(method+" /api/v1/bff/whep/{path...}", s.handleWhep)
	}

	// Wave 3: TV Device Login, Email OTP, and TV login page
	mux.HandleFunc("POST /api/v1/bff/auth/device/start", s.handleDeviceStart)
	mux.HandleFunc("POST /api/v1/bff/auth/device/poll", s.handleDevicePoll)
	mux.HandleFunc("POST /api/v1/bff/auth/device/approve", s.handleDeviceApprove)
	mux.HandleFunc("POST /api/v1/bff/auth/otp/request", s.handleOTPRequest)
	mux.HandleFunc("POST /api/v1/bff/auth/otp/verify", s.handleOTPVerify)
	mux.HandleFunc("GET /tv-login", s.handleTVLoginPage)
	mux.HandleFunc("GET /tv", s.handleTVRedirect)

	// Wave 3: Broadcast config (with admin lock enforcement) & status
	mux.HandleFunc("GET /api/v1/bff/broadcast/config", s.handleBroadcastConfigGet)
	mux.HandleFunc("POST /api/v1/bff/broadcast/config", s.handleBroadcastConfigPost)
	mux.HandleFunc("POST /api/v1/bff/broadcast/status", s.handleBroadcastStatusPost)

	// Wave 3: Radio presenter conference (Asterisk AMI + replicated state)
	mux.HandleFunc("GET /api/v1/bff/radio/participants", s.handleRadioParticipants)
	mux.HandleFunc("GET /api/v1/bff/radio/presenters", s.handleRadioPresenters)
	mux.HandleFunc("POST /api/v1/bff/radio/mute", s.handleRadioMute)
	mux.HandleFunc("POST /api/v1/bff/radio/comrex", s.handleRadioComrex)

	hmacMW := auth.InternalHandshakeMiddleware(s.cfg.InternalHMACSecret)
	return s.withLogging(hmacMW(s.withCacheControl(mux)))
}

// StartBackgroundWorkers launches the persistent AMI ConfBridge watcher on the
// primary writer node (us1) until ctx is canceled.
func (s *Server) StartBackgroundWorkers(ctx context.Context) {
	if s.shouldRunRadioRealtimeSync() {
		watcher := ami.NewEventWatcher(s.amiClient.Config, s.cfg.AsteriskConference, s.syncRadioConferenceState)
		go watcher.Run(ctx)
		log.Printf("[Radio Realtime] AMI event watcher active for %q", s.cfg.AsteriskConference)
	}
}

// WarmCaches kicks off non-blocking startup revalidations for catalog and EPG.
func (s *Server) WarmCaches(ctx context.Context) {
	go func() {
		if _, err := s.revalidateCatalog(ctx); err != nil {
			log.Printf("[BFF Warm] catalog warmup failed: %v", err)
		}
	}()
	go func() {
		if _, err := s.revalidateEPGToday(ctx); err != nil {
			log.Printf("[BFF Warm] epg today warmup failed: %v", err)
		}
	}()
	go func() {
		if _, err := s.revalidateEPGFull(ctx, false); err != nil {
			log.Printf("[BFF Warm] epg full warmup failed: %v", err)
		}
	}()
}

func (s *Server) handleHealthz(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"status":    "ok",
		"service":   "saltmedia-bff",
		"runtime":   "go",
		"timestamp": time.Now().UTC().Format(time.RFC3339Nano),
	})
}

type statusRecorder struct {
	http.ResponseWriter
	status      int
	wroteHeader bool
	req         *http.Request
	purger      *cache.Purger
}

func (sr *statusRecorder) WriteHeader(code int) {
	if !sr.wroteHeader {
		sr.status = code
		sr.wroteHeader = true
		if code == http.StatusOK {
			if cc := cache.CacheControlFor(sr.req); cc != "" {
				sr.Header().Set("Cache-Control", cc)
				sr.purger.RememberRequest(sr.req)
			}
		}
	}
	sr.ResponseWriter.WriteHeader(code)
}

func (sr *statusRecorder) Write(b []byte) (int, error) {
	if !sr.wroteHeader {
		sr.WriteHeader(http.StatusOK)
	}
	return sr.ResponseWriter.Write(b)
}

func (s *Server) withCacheControl(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rec := &statusRecorder{
			ResponseWriter: w,
			status:         http.StatusOK,
			req:            r,
			purger:         s.purger,
		}
		next.ServeHTTP(rec, r)
	})
}

func (s *Server) withLogging(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		next.ServeHTTP(w, r)
		if r.URL.Path != "/healthz" {
			log.Printf("%s %s (%s)", r.Method, r.URL.RequestURI(), time.Since(start).Round(time.Millisecond))
		}
	})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	raw, err := json.Marshal(v)
	if err != nil {
		http.Error(w, `{"error":"marshal error"}`, http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(raw)
}
