package controller

import (
	"crypto/subtle"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Purestreams/xmesh/internal/audit"
	"github.com/Purestreams/xmesh/internal/auth"
	"github.com/Purestreams/xmesh/internal/identity"
	"github.com/Purestreams/xmesh/internal/model"
	"github.com/Purestreams/xmesh/internal/store"
)

const sessionCookie = "xmesh_admin"

const (
	maxLoginBody        = 8 << 10
	maxLoginAttempts    = 5
	loginFailureWindow  = 15 * time.Minute
	maxLoginSources     = 1024
	maxConcurrentLogins = 4
	loginBurst          = 20
)

//go:embed panel.js
var panelJS string

type Server struct {
	windows           windowsCache
	auditMu           sync.Mutex
	audits            *audit.Store
	cfg               Config
	store             *store.Store
	logger            *slog.Logger
	templates         *template.Template
	now               func() time.Time
	releaseMu         *sync.Mutex
	releaseCache      *sync.Map
	releaseHTTPClient *http.Client
	loginMu           sync.Mutex
	loginFailures     map[string]loginFailure
	loginActive       int
	loginBudget       float64
	loginBudgetAt     time.Time
	monitor           monitorRuntime
	requestMu         sync.Mutex
	requestSources    map[string]requestBucket
	requestActive     int
	downloadActive    int
	requestSweepAt    time.Time
}

type loginFailure struct {
	count int
	until time.Time
}

func New(cfg Config, state *store.Store, logger *slog.Logger) (*Server, error) {
	for _, cidr := range cfg.TrustedProxyCIDRs {
		if _, err := netip.ParsePrefix(cidr); err != nil {
			return nil, fmt.Errorf("invalid trusted_proxy_cidrs entry %q: %w", cidr, err)
		}
	}
	if logger == nil {
		logger = slog.Default()
	}
	t, err := template.New("panel").Funcs(template.FuncMap{
		"short": func(value string) string {
			if len(value) <= 8 {
				return value
			}
			return value[:8]
		},
		"status": func(applied, desired uint64, applyErr string) string {
			if applyErr != "" {
				return "failed: " + applyErr
			}
			if applied < desired {
				return "pending: waiting for node to apply config"
			}
			return "applied"
		},
		"join":                   func(values []string) string { return strings.Join(values, ", ") },
		"routeName":              routeDisplayName,
		"routeLinks":             routeLinkNames,
		"grantHY2Available":      grantHY2Available,
		"grantAccess":            grantAccess,
		"canResumeUpgrade":       canResumeUpgrade,
		"upgradeNodeName":        upgradeNodeName,
		"gatewayAutoIPSupported": gatewayAutoIPSupported,
		"gatewayIPv6Supported":   gatewayIPv6Supported,
		"insecureWSS": func(link model.Link) bool {
			return strings.HasPrefix(strings.ToLower(link.URL), "wss://") && !link.TLSVerify
		},
	}).Parse(strings.Replace(panelTemplate, "</div></main>", upstreamPanelSection+monitorPanelSection+auditPanelSection+"</div></main>", 1) + grantTemplate + subscriptionLinksTemplate + directoryTemplate + userTableTemplate)
	if err != nil {
		return nil, fmt.Errorf("parse panel template: %w", err)
	}
	if err := state.ProtectSubscriptions(cfg.sessionKey()); err != nil {
		return nil, fmt.Errorf("protect subscription tokens: %w", err)
	}
	s := &Server{cfg: cfg, store: state, logger: logger, templates: t, now: time.Now, releaseMu: &sync.Mutex{}, releaseCache: &sync.Map{}}
	dir := cfg.AuditDir
	if dir == "" {
		dir = filepath.Join(filepath.Dir(state.Path()), "audit")
	}
	s.audits = audit.NewStore(dir)
	for id, batch := range state.Snapshot().UpgradeBatches {
		if batch.Stage == "preparing" {
			go s.prepareUpgradeBatch(id)
		}
	}
	return s, nil
}

func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", s.health)
	mux.HandleFunc("GET /monitor", s.monitorPage)
	mux.HandleFunc("GET /api/public/monitor", s.monitorData)
	mux.HandleFunc("GET /assets/i18n.js", languageScript)
	mux.HandleFunc("GET /assets/i18n.css", languageStyles)
	mux.HandleFunc("GET /assets/monitor.js", monitorScript)
	mux.HandleFunc("GET /assets/monitor.css", monitorStyles)
	mux.HandleFunc("GET /admin/monitor", s.requireAdmin(s.monitorSettingsPage))
	mux.HandleFunc("POST /admin/monitor", s.requireAdmin(s.monitorForm(s.csrf(s.saveMonitorSettings))))
	mux.HandleFunc("GET /assets/panel.js", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/javascript; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		_, _ = w.Write([]byte(panelJS))
	})
	mux.HandleFunc("GET /login", s.loginPage)
	mux.HandleFunc("POST /login", s.login)
	mux.HandleFunc("POST /logout", s.requireAdmin(s.csrf(s.logout)))
	mux.HandleFunc("GET /", s.requireAdmin(s.panel))
	mux.HandleFunc("GET /admin/dashboard", s.requireAdmin(s.dashboard))
	mux.HandleFunc("POST /admin/users", s.requireAdmin(s.csrf(s.createUser)))
	mux.HandleFunc("GET /admin/users/{id}/audit", s.requireAdmin(s.userAuditPage))
	mux.HandleFunc("GET /admin/users/{id}/audit/data", s.requireAdmin(s.userAuditData))
	mux.HandleFunc("GET /admin/users/{id}/audit/download", s.requireAdmin(s.downloadUserAudit))
	mux.HandleFunc("POST /admin/users/{id}/audit", s.requireAdmin(s.csrf(s.saveUserAudit)))
	mux.HandleFunc("POST /admin/users/{id}/audit/clear", s.requireAdmin(s.csrf(s.clearUserAudit)))
	mux.HandleFunc("POST /admin/users/{id}/toggle", s.requireAdmin(s.csrf(s.toggleUser)))
	mux.HandleFunc("POST /admin/users/{id}/state", s.requireAdmin(s.csrf(s.setUserState)))
	mux.HandleFunc("POST /admin/users/{id}/edit", s.requireAdmin(s.csrf(s.editUser)))
	mux.HandleFunc("POST /admin/users/{id}/archive", s.requireAdmin(s.csrf(s.archiveUser)))
	mux.HandleFunc("POST /admin/users/{id}/reset-subscription", s.requireAdmin(s.csrf(s.resetSubscription)))
	mux.HandleFunc("POST /admin/gateways", s.requireAdmin(s.csrf(s.createGateway)))
	mux.HandleFunc("POST /admin/quick-setup", s.requireAdmin(s.csrf(s.quickSetup)))
	mux.HandleFunc("POST /admin/gateways/{id}/toggle", s.requireAdmin(s.csrf(s.toggleGateway)))
	mux.HandleFunc("POST /admin/gateways/{id}/agent", s.requireAdmin(s.csrf(s.toggleEmbeddedAgent)))
	mux.HandleFunc("POST /admin/gateways/{id}/edit", s.requireAdmin(s.csrf(s.editGateway)))
	mux.HandleFunc("POST /admin/gateways/{id}/ingress", s.requireAdmin(s.csrf(s.saveGatewayIngress)))
	mux.HandleFunc("POST /admin/gateways/{id}/delete", s.requireAdmin(s.csrf(s.deleteGateway)))
	mux.HandleFunc("POST /admin/agents", s.requireAdmin(s.csrf(s.createAgent)))
	mux.HandleFunc("POST /admin/agents/{id}/toggle", s.requireAdmin(s.csrf(s.toggleAgent)))
	mux.HandleFunc("POST /admin/agents/{id}/edit", s.requireAdmin(s.csrf(s.editAgent)))
	mux.HandleFunc("POST /admin/agents/{id}/delete", s.requireAdmin(s.csrf(s.deleteAgent)))
	mux.HandleFunc("POST /admin/upstreams", s.requireAdmin(s.csrf(s.createUpstream)))
	mux.HandleFunc("POST /admin/upstreams/{id}/select", s.requireAdmin(s.csrf(s.selectUpstream)))
	mux.HandleFunc("POST /admin/upstreams/{id}/edit", s.requireAdmin(s.csrf(s.editUpstream)))
	mux.HandleFunc("POST /admin/upstreams/{id}/refresh", s.requireAdmin(s.csrf(s.refreshUpstreamHTTP)))
	mux.HandleFunc("POST /admin/upstreams/{id}/toggle", s.requireAdmin(s.csrf(s.toggleUpstream)))
	mux.HandleFunc("POST /admin/upstreams/{id}/delete", s.requireAdmin(s.csrf(s.deleteUpstream)))
	mux.HandleFunc("POST /admin/upstream-attachments", s.requireAdmin(s.csrf(s.attachUpstream)))
	mux.HandleFunc("POST /admin/attachments/{id}/probe", s.requireAdmin(s.csrf(s.requestUpstreamProbe)))
	mux.HandleFunc("POST /admin/agents/{id}/assign-gateways", s.requireAdmin(s.csrf(s.assignGateways)))
	mux.HandleFunc("POST /admin/assign-gateways", s.requireAdmin(s.csrf(s.assignGateways)))
	mux.HandleFunc("POST /admin/assign-connections", s.requireAdmin(s.csrf(s.assignConnections)))
	mux.HandleFunc("POST /admin/attachments", s.requireAdmin(s.csrf(s.createAttachment)))
	mux.HandleFunc("POST /admin/attachments/{id}/toggle", s.requireAdmin(s.csrf(s.toggleAttachment)))
	mux.HandleFunc("POST /admin/attachments/{id}/delete", s.requireAdmin(s.csrf(s.deleteAttachment)))
	mux.HandleFunc("POST /admin/attachments/{id}/edit", s.requireAdmin(s.csrf(s.editRouteName)))
	mux.HandleFunc("POST /admin/links", s.requireAdmin(s.csrf(s.createLink)))
	mux.HandleFunc("POST /admin/links/{id}/toggle", s.requireAdmin(s.csrf(s.toggleLink)))
	mux.HandleFunc("POST /admin/links/{id}/edit", s.requireAdmin(s.csrf(s.editLink)))
	mux.HandleFunc("POST /admin/links/{id}/delete", s.requireAdmin(s.csrf(s.deleteLink)))
	mux.HandleFunc("POST /admin/links/{id}/policy", s.requireAdmin(s.csrf(s.updateLinkPolicy)))
	mux.HandleFunc("POST /admin/grants", s.requireAdmin(s.csrf(s.createGrant)))
	mux.HandleFunc("GET /admin/grants", s.requireAdmin(s.grantFragment))
	mux.HandleFunc("POST /admin/grants/state", s.requireAdmin(s.csrf(s.setGrantState)))
	mux.HandleFunc("POST /admin/grants/{id}/state", s.requireAdmin(s.csrf(s.setGrantState)))
	mux.HandleFunc("POST /admin/grants/{id}/toggle", s.requireAdmin(s.csrf(s.toggleGrant)))
	mux.HandleFunc("POST /admin/grants/{id}/delete", s.requireAdmin(s.csrf(s.deleteGrant)))
	mux.HandleFunc("POST /admin/users/{id}/subscribe", s.requireAdmin(s.csrf(s.openSubscription)))
	mux.HandleFunc("POST /admin/subscribe", s.requireAdmin(s.csrf(s.openSubscription)))
	mux.HandleFunc("POST /admin/enrollments", s.requireAdmin(s.csrf(s.createEnrollment)))
	mux.HandleFunc("POST /admin/enrollments/{id}/revoke", s.requireAdmin(s.csrf(s.revokeEnrollment)))
	mux.HandleFunc("GET /admin/upgrade/{role}/{id}", s.requireAdmin(s.upgradeOptions))
	mux.HandleFunc("POST /admin/updaters/{role}/{id}/pair", s.requireAdmin(s.csrf(s.pairUpdater)))
	mux.HandleFunc("POST /admin/upgrades", s.requireAdmin(s.csrf(s.createUpgrade)))
	mux.HandleFunc("POST /admin/upgrades/{id}/cancel", s.requireAdmin(s.csrf(s.cancelUpgrade)))
	mux.HandleFunc("POST /admin/upgrades/{id}/resume", s.requireAdmin(s.csrf(s.resumeUpgrade)))
	mux.HandleFunc("GET /admin/upgrades", s.requireAdmin(s.listUpgrades))
	mux.HandleFunc("POST /api/v1/updater/pair", s.updaterPair)
	mux.HandleFunc("POST /api/v1/gateway/address", s.gatewayAddress)
	mux.HandleFunc("POST /api/v1/updater/heartbeat", s.updaterHeartbeat)
	mux.HandleFunc("GET /api/v1/updater/task", s.updaterTask)
	mux.HandleFunc("POST /api/v1/updater/manual", s.startManualUpgrade)
	mux.HandleFunc("POST /api/v1/updater/task/{id}/report", s.updaterReport)
	mux.HandleFunc("POST /admin/controller/upgrade-latest", s.requireAdmin(s.csrf(s.requestControllerUpgrade)))
	mux.HandleFunc("GET /releases/{version}/{asset}", s.releaseAsset)
	mux.HandleFunc("HEAD /releases/{version}/{asset}", s.releaseAsset)
	mux.HandleFunc("GET /downloads/{name}", s.downloadWindows)
	mux.HandleFunc("GET /subscription/{token}", s.subscription)
	mux.HandleFunc("POST /api/v1/enroll", s.enroll)
	mux.HandleFunc("GET /api/v1/config", s.nodeConfig)
	mux.HandleFunc("POST /api/v1/status", s.nodeStatus)
	mux.HandleFunc("POST /api/v1/audit", s.receiveAudit)
	mux.HandleFunc("GET /api/v1/self/status", s.selfStatus)
	return s.securityHeaders(s.accessLog(s.limitPublicRequests(http.NewCrossOriginProtection().Handler(mux))))
}

func (s *Server) health(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write([]byte(`{"status":"ok"}`))
}

func (s *Server) loginPage(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if s.isAdmin(r) {
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return
	}
	s.renderLogin(w, "")
}

func (s *Server) login(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	r.Body = http.MaxBytesReader(w, r.Body, maxLoginBody)
	if err := r.ParseForm(); err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			http.Error(w, "login form too large", http.StatusRequestEntityTooLarge)
		} else {
			http.Error(w, "invalid form", http.StatusBadRequest)
		}
		return
	}
	// Credentials belong in the request body, never in logged/cacheable URLs.
	username, password := r.PostForm.Get("username"), r.PostForm.Get("password")
	if len(r.PostForm["username"]) != 1 || len(r.PostForm["password"]) != 1 || len(username) == 0 || len(username) > 256 || len(password) == 0 || len(password) > 72 {
		http.Error(w, "invalid login credentials", http.StatusBadRequest)
		return
	}
	clientIP, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		clientIP = r.RemoteAddr
	}
	if !s.beginLoginAttempt(clientIP) {
		w.Header().Set("Retry-After", "60")
		http.Error(w, "too many login attempts; try again later", http.StatusTooManyRequests)
		return
	}
	success := false
	defer func() { s.finishLoginAttempt(clientIP, success) }()
	usernameOK := subtle.ConstantTimeCompare([]byte(username), []byte(s.cfg.AdminUsername)) == 1
	// Always do the same password work; a wrong username must not take a fast path.
	passwordOK := auth.CheckPassword(s.cfg.AdminPasswordHash, password)
	if !usernameOK || !passwordOK {
		s.renderLogin(w, "Invalid credentials")
		return
	}
	expires := s.now().Add(12 * time.Hour)
	session := auth.SignSession(s.cfg.adminSessionKey(), username, expires)
	if session == "" {
		http.Error(w, "session generation failed", http.StatusInternalServerError)
		return
	}
	success = true
	http.SetCookie(w, &http.Cookie{
		Name: sessionCookie, Value: session,
		Path: "/", HttpOnly: true, SameSite: http.SameSiteStrictMode,
		Secure: strings.HasPrefix(s.cfg.PublicURL, "https://"), Expires: expires,
	})
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

// Reserve the attempt before bcrypt, atomically with the limits. In-flight
// attempts count as failures until successful, so parallel guesses cannot race
// a check made before earlier guesses finish. Bound work across source IPs too.
func (s *Server) beginLoginAttempt(clientIP string) bool {
	s.loginMu.Lock()
	defer s.loginMu.Unlock()
	if s.loginFailures == nil {
		s.loginFailures = map[string]loginFailure{}
	}
	now := s.now()
	if len(s.loginFailures) >= maxLoginSources {
		for ip, failure := range s.loginFailures {
			if !now.Before(failure.until) {
				delete(s.loginFailures, ip)
			}
		}
	}
	failure, exists := s.loginFailures[clientIP]
	if !exists && len(s.loginFailures) >= maxLoginSources {
		return false
	}
	if !now.Before(failure.until) {
		failure = loginFailure{until: now.Add(loginFailureWindow)}
	}
	if failure.count >= maxLoginAttempts || s.loginActive >= maxConcurrentLogins {
		return false
	}
	if s.loginBudgetAt.IsZero() {
		s.loginBudget = loginBurst
	} else if now.After(s.loginBudgetAt) {
		s.loginBudget = min(float64(loginBurst), s.loginBudget+now.Sub(s.loginBudgetAt).Seconds()*loginBurst/60)
	}
	s.loginBudgetAt = now
	if s.loginBudget < 1 {
		return false
	}
	s.loginBudget--
	s.loginActive++
	failure.count++
	s.loginFailures[clientIP] = failure
	return true
}

func (s *Server) finishLoginAttempt(clientIP string, success bool) {
	s.loginMu.Lock()
	defer s.loginMu.Unlock()
	s.loginActive--
	if success {
		delete(s.loginFailures, clientIP)
	}
}

func (s *Server) logout(w http.ResponseWriter, r *http.Request) {
	cookie, err := r.Cookie(sessionCookie)
	if err != nil {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	err = s.store.Update(func(state *model.State) error {
		if state.RevokedAdminSessions == nil {
			state.RevokedAdminSessions = map[string]time.Time{}
		}
		for hash, expires := range state.RevokedAdminSessions {
			if !s.now().Before(expires) {
				delete(state.RevokedAdminSessions, hash)
			}
		}
		state.RevokedAdminSessions[auth.SecretHash(cookie.Value)] = s.now().Add(12 * time.Hour)
		return nil
	})
	if err != nil {
		http.Error(w, "failed to revoke session; retry logout", http.StatusInternalServerError)
		return
	}
	http.SetCookie(w, &http.Cookie{Name: sessionCookie, Path: "/", MaxAge: -1, HttpOnly: true, SameSite: http.SameSiteStrictMode})
	http.Redirect(w, r, "/login", http.StatusSeeOther)
}

func (s *Server) requireAdmin(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		if !s.isAdmin(r) {
			http.Redirect(w, r, "/login", http.StatusSeeOther)
			return
		}
		cookie, _ := r.Cookie(sessionCookie)
		w.Header().Set("X-XMesh-CSRF-Token", auth.Derive(s.cfg.sessionKey(), "csrf", cookie.Value))
		next(w, r)
	}
}

func (s *Server) isAdmin(r *http.Request) bool {
	cookie, err := r.Cookie(sessionCookie)
	if err != nil {
		return false
	}
	user, ok := auth.VerifySession(s.cfg.adminSessionKey(), cookie.Value, s.now())
	if !ok || user != s.cfg.AdminUsername {
		return false
	}
	revoked := false
	s.store.View(func(state *model.State) {
		revoked = s.now().Before(state.RevokedAdminSessions[auth.SecretHash(cookie.Value)])
	})
	return !revoked
}

func (s *Server) csrf(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
		if err := r.ParseForm(); err != nil {
			http.Error(w, "invalid form", http.StatusBadRequest)
			return
		}
		cookie, err := r.Cookie(sessionCookie)
		if err != nil || len(r.PostForm["csrf"]) != 1 || subtle.ConstantTimeCompare([]byte(r.PostForm.Get("csrf")), []byte(auth.Derive(s.cfg.sessionKey(), "csrf", cookie.Value))) != 1 {
			http.Error(w, "invalid CSRF token", http.StatusForbidden)
			return
		}
		s.recordOperation(w, r, next)
	}
}

func (s *Server) panel(w http.ResponseWriter, r *http.Request) {
	state := s.panelState()
	agentAttachments, externalAttachments := splitPanelAttachments(state)
	cookie, _ := r.Cookie(sessionCookie)
	data := panelData{
		State: state, Now: s.now(), CSRF: auth.Derive(s.cfg.sessionKey(), "csrf", cookie.Value), Notice: r.URL.Query().Get("notice"), InsecurePublicURL: strings.HasPrefix(strings.ToLower(s.cfg.PublicURL), "http://"),
		PublicURL: strings.TrimSuffix(s.cfg.PublicURL, "/"),
		UserList:  sortedUsers(state), GatewayList: sortedGateways(state), AgentList: sortedAgents(state),
		StandaloneAgentList: standaloneAgents(state),
		UpstreamList:        sortedUpstreams(state),
		AttachmentList:      agentAttachments, ExternalAttachmentList: externalAttachments, LinkList: sortedLinks(state), GrantList: sortedGrants(state),
		LinkSummary: summarizeLinks(state), LinkReports: sortedLinkReports(state), GrantSummary: summarizeGrants(state),
		WindowsURL:         s.windowsURL(),
		Release:            s.releaseStatus(),
		Deployments:        deploymentStatuses(state),
		Enrollments:        enrollmentStatuses(state, s.now()),
		SubscriptionCounts: subscriptionCounts(state, s.now()),
		NodeImpacts:        nodeImpacts(state),
		RouteImpacts:       routeImpacts(state),
		ControllerUpgrade:  s.controllerUpgradeStatus(),
		UpgraderViews:      updaterViews(state, s.now()),
		UpgradeTaskList:    sortedUpgradeTasks(state),
		PendingConnections: pendingConnections(state),
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if err := s.templates.ExecuteTemplate(w, "panel", data); err != nil {
		s.logger.Error("render panel", "error", err)
	}
}

func (s *Server) subscription(w http.ResponseWriter, r *http.Request) {
	token := r.PathValue("token")
	if token == "" || len(token) > 256 {
		http.NotFound(w, r)
		return
	}
	userID := ""
	candidateHash := auth.SecretHash(token)
	s.store.View(func(state *model.State) {
		for _, user := range state.Users {
			if user.SubscriptionTokenHash != "" && subtle.ConstantTimeCompare([]byte(user.SubscriptionTokenHash), []byte(candidateHash)) == 1 {
				userID = user.ID
				return
			}
		}
	})
	if userID == "" {
		http.NotFound(w, r)
		return
	}
	state := s.store.Snapshot()
	if !auth.EqualSecretHash(state.Users[userID].SubscriptionTokenHash, token) {
		http.NotFound(w, r)
		return
	}
	if r.URL.Query().Get("format") == "hysteria2" {
		s.hy2ClientBundle(w, r, state, userID)
		return
	}
	payload, err := buildSubscriptionAt(state, userID, s.now())
	if err != nil {
		http.Error(w, "subscription unavailable", http.StatusForbidden)
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write([]byte(payload))
}

func (s *Server) renderLogin(w http.ResponseWriter, message string) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	warning := ""
	if strings.HasPrefix(strings.ToLower(s.cfg.PublicURL), "http://") {
		warning = `<p class="warning" role="alert" data-i18n>警告：Controller 的 public_url 使用 HTTP，登录信息在公网传输时可能泄露。请启用 HTTPS。</p>`
	}
	_, _ = fmt.Fprintf(w, `<!doctype html><html lang="zh-CN"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width, initial-scale=1"><title data-i18n>xmesh login</title><style>%s</style><link rel="stylesheet" href="/assets/i18n.css"><script src="/assets/i18n.js"></script></head><body><main class="login"><div class="login-heading"><h1>XMesh</h1>%s</div>%s<p class="error" data-i18n>%s</p><form method="post" action="/login"><label><span data-i18n>Username</span><input name="username" autocomplete="username" required></label><label><span data-i18n>Password</span><input type="password" name="password" autocomplete="current-password" required></label><button data-i18n>Sign in</button></form></main></body></html>`, panelCSS, languageSelect, warning, template.HTMLEscapeString(message))
}

func (s *Server) securityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("X-Frame-Options", "DENY")
		w.Header().Set("Referrer-Policy", "no-referrer")
		w.Header().Set("Content-Security-Policy", "default-src 'self'; style-src 'self' 'unsafe-inline'; script-src 'self'; frame-ancestors 'none'; base-uri 'none'; form-action 'self'")
		next.ServeHTTP(w, r)
	})
}

func (s *Server) accessLog(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := s.now()
		next.ServeHTTP(w, r)
		path := r.URL.Path
		if strings.HasPrefix(path, "/subscription/") {
			path = "/subscription/[redacted]"
		} else if strings.HasPrefix(path, "/downloads/") {
			path = "/downloads/[redacted]"
		}
		s.logger.Info("http request", "method", r.Method, "path", path, "duration", s.now().Sub(start))
	})
}

func writeJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}

func decodeJSON(w http.ResponseWriter, r *http.Request, value any) bool {
	r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
	decoder := json.NewDecoder(r.Body)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(value); err != nil {
		http.Error(w, "invalid JSON: "+err.Error(), http.StatusBadRequest)
		return false
	}
	return true
}

func parsePositive(value string, fallback int) (int, error) {
	if value == "" {
		return fallback, nil
	}
	n, err := strconv.Atoi(value)
	if err != nil || n <= 0 {
		return 0, errors.New("must be a positive integer")
	}
	return n, nil
}

func validateURL(value string) error {
	u, err := url.Parse(value)
	if err != nil || (u.Scheme != "wss" && u.Scheme != "ws" && u.Scheme != "reality") || u.Host == "" {
		return errors.New("link URL must be an absolute ws://, wss://, or reality:// URL")
	}
	return nil
}

func newID(prefix string) (string, error) {
	id, err := identity.Token(9)
	if err != nil {
		return "", err
	}
	return prefix + "_" + id, nil
}

type panelData struct {
	model.State
	Now                    time.Time
	CSRF                   string
	Notice                 string
	InsecurePublicURL      bool
	PublicURL              string
	UserList               []model.User
	GatewayList            []model.Gateway
	AgentList              []model.Agent
	StandaloneAgentList    []model.Agent
	UpstreamList           []model.VMessUpstream
	AttachmentList         []model.Attachment
	ExternalAttachmentList []model.Attachment
	LinkList               []model.Link
	GrantList              []model.Grant
	LinkSummary            map[string]model.LinkStatus
	LinkReports            []model.LinkStatus
	GrantSummary           map[string]model.GrantStatus
	WindowsURL             string
	Release                releaseStatus
	Deployments            []deploymentStatus
	Enrollments            []enrollmentStatus
	SubscriptionCounts     map[string]string
	NodeImpacts            map[string]deletionImpact
	RouteImpacts           map[string]deletionImpact
	ControllerUpgrade      controllerUpgradeView
	UpgraderViews          map[string]updaterView
	UpgradeTaskList        []model.UpgradeTask
	PendingConnections     []pendingConnection
}

func subscriptionCounts(state model.State, now time.Time) map[string]string {
	result := make(map[string]string, len(state.Users))
	for _, user := range state.Users {
		available, total := 0, 0
		for _, grant := range state.Grants {
			if grant.UserID == user.ID && grant.Enabled {
				total++
				if grantImportable(state, grant, now) {
					available++
				}
			}
		}
		result[user.ID] = fmt.Sprintf("已发布 %d / 已授权 %d", available, total)
	}
	return result
}

type enrollmentStatus struct {
	ID        string    `json:"id"`
	NodeID    string    `json:"node_id"`
	NodeName  string    `json:"node_name"`
	Role      string    `json:"role"`
	State     string    `json:"state"`
	ExpiresAt time.Time `json:"expires_at"`
}

func enrollmentStatuses(state model.State, now time.Time) []enrollmentStatus {
	result := make([]enrollmentStatus, 0, len(state.Enrollments))
	for _, enrollment := range state.Enrollments {
		status := "active"
		if !enrollment.UsedAt.IsZero() {
			status = "used"
		} else if !now.Before(enrollment.ExpiresAt) {
			status = "expired"
		}
		name := state.Gateways[enrollment.NodeID].Name
		if enrollment.Role == model.RoleAgent {
			name = state.Agents[enrollment.NodeID].Name
		}
		if name == "" {
			name = enrollment.NodeID
		}
		result = append(result, enrollmentStatus{ID: enrollment.ID, NodeID: enrollment.NodeID, NodeName: name, Role: string(enrollment.Role), State: status, ExpiresAt: enrollment.ExpiresAt})
	}
	sort.Slice(result, func(i, j int) bool { return result[i].ExpiresAt.After(result[j].ExpiresAt) })
	return result
}

type deploymentStatus struct {
	Name, Role, ID, Version, Identity, Online, Applied, Runtime, Next string
}

func deploymentStatuses(state model.State) []deploymentStatus {
	result := make([]deploymentStatus, 0, len(state.Gateways)+len(state.Agents))
	for _, gateway := range sortedGateways(state) {
		st := state.NodeStatus[gateway.ID]
		result = append(result, deploymentStatus{Name: gateway.Name, Role: "Gateway", ID: gateway.ID, Version: st.BinaryVersion,
			Identity: yesNo(gateway.CredentialHash != ""), Online: yesNo(st.Online),
			Applied: configStage(st.AppliedVersion, gateway.DesiredVersion, st.ApplyError), Runtime: yesNo(st.Ready && st.XrayReady), Next: nextDeploymentAction(state, gateway.ID, model.RoleGateway)})
	}
	for _, agent := range sortedAgents(state) {
		st := state.NodeStatus[agent.ID]
		if agent.GatewayID != "" {
			result = append(result, deploymentStatus{Name: agent.Name, Role: "Agent (Gateway)", ID: agent.ID, Version: st.BinaryVersion,
				Identity: yesNo(state.Gateways[agent.GatewayID].CredentialHash != ""), Online: yesNo(st.Online),
				Applied: configStage(st.AppliedVersion, agent.DesiredVersion, st.ApplyError), Runtime: yesNo(st.Ready), Next: "随 Gateway 运行和升级"})
			continue
		}
		result = append(result, deploymentStatus{Name: agent.Name, Role: "Agent", ID: agent.ID, Version: st.BinaryVersion,
			Identity: yesNo(agent.CredentialHash != ""), Online: yesNo(st.Online),
			Applied: configStage(st.AppliedVersion, agent.DesiredVersion, st.ApplyError), Runtime: yesNo(st.Ready), Next: nextDeploymentAction(state, agent.ID, model.RoleAgent)})
	}
	return result
}

func nextDeploymentAction(state model.State, id string, role model.Role) string {
	if role == model.RoleAgent && state.Agents[id].GatewayID != "" {
		return "随 Gateway 运行和升级"
	}
	status := state.NodeStatus[id]
	if role == model.RoleGateway && state.Gateways[id].CredentialHash == "" || role == model.RoleAgent && state.Agents[id].CredentialHash == "" {
		return "生成安装命令并在节点主机完成注册"
	}
	if role == model.RoleGateway && state.Gateways[id].AgentEnabled && !status.EmbeddedAgent {
		return "升级 Gateway 后才能启用内置 Agent"
	}
	if !status.Online {
		return "检查节点服务日志及 Controller HTTPS 连通性"
	}
	if role == model.RoleGateway && !status.ExternalUpstreams {
		for _, attachment := range state.Attachments {
			if attachment.GatewayID == id && attachment.UpstreamID != "" && attachment.Enabled {
				return "升级 Gateway 后才能使用外部出口线路"
			}
		}
	}
	if status.ApplyError != "" {
		return "修复配置错误：" + status.ApplyError
	}
	if role == model.RoleGateway && !status.XrayReady {
		return "检查 Xray 错误、监听端口及 REALITY target"
	}
	if role == model.RoleGateway && status.AppliedVersion < state.Gateways[id].DesiredVersion || role == model.RoleAgent && status.AppliedVersion < state.Agents[id].DesiredVersion {
		return "等待节点应用当前配置"
	}
	assigned := false
	ready := false
	externalConfigured := false
	for _, attachment := range state.Attachments {
		if !attachment.Enabled || role == model.RoleGateway && attachment.GatewayID != id || role == model.RoleAgent && attachment.AgentID != id {
			continue
		}
		assigned = true
		if attachment.UpstreamID != "" && upstreamAvailable(&state, attachment) {
			externalConfigured = true
			continue
		}
		for _, link := range state.Links {
			if link.AttachmentID == attachment.ID && link.Enabled {
				if status, ok := state.LinkStatus[id+"/"+link.ID]; ok && status.Ready && status.Online {
					ready = true
				}
			}
		}
	}
	if !assigned {
		return "节点已创建，尚无可用线路；连接 Gateway 与 Agent"
	}
	if !ready {
		if externalConfigured {
			return "Gateway 配置已应用；请用实际流量验证外部上游"
		}
		return "检查 Link URL、Gateway 的 REALITY 监听端口、target 和对端状态"
	}
	return "线路就绪；前往用户与订阅授权"
}

func yesNo(ok bool) string {
	if ok {
		return "ready"
	}
	return "pending"
}

func configStage(applied, desired uint64, applyError string) string {
	if applyError != "" {
		return "failed: " + applyError
	}
	return yesNo(applied >= desired && desired > 0)
}

func sortedUsers(s model.State) []model.User {
	result := make([]model.User, 0, len(s.Users))
	for _, v := range s.Users {
		result = append(result, v)
	}
	sort.Slice(result, func(i, j int) bool { return result[i].ID < result[j].ID })
	return result
}
func sortedGateways(s model.State) []model.Gateway {
	result := make([]model.Gateway, 0, len(s.Gateways))
	for _, v := range s.Gateways {
		result = append(result, v)
	}
	sort.Slice(result, func(i, j int) bool { return result[i].ID < result[j].ID })
	return result
}
func sortedAgents(s model.State) []model.Agent {
	result := make([]model.Agent, 0, len(s.Agents))
	for _, v := range s.Agents {
		result = append(result, v)
	}
	sort.Slice(result, func(i, j int) bool { return result[i].ID < result[j].ID })
	return result
}
func sortedAttachments(s model.State) []model.Attachment {
	result := make([]model.Attachment, 0, len(s.Attachments))
	for _, v := range s.Attachments {
		result = append(result, v)
	}
	sort.Slice(result, func(i, j int) bool {
		return routeNameLess(routeDisplayName(s, result[i]), result[i].ID, routeDisplayName(s, result[j]), result[j].ID)
	})
	return result
}
func sortedLinks(s model.State) []model.Link {
	result := make([]model.Link, 0, len(s.Links))
	for _, v := range s.Links {
		result = append(result, v)
	}
	sort.Slice(result, func(i, j int) bool { return result[i].ID < result[j].ID })
	return result
}
func sortedGrants(s model.State) []model.Grant {
	result := make([]model.Grant, 0, len(s.Grants))
	for _, v := range s.Grants {
		result = append(result, v)
	}
	sort.Slice(result, func(i, j int) bool {
		left, right := result[i], result[j]
		if left.UserID != right.UserID {
			return routeNameLess(s.Users[left.UserID].Name, left.UserID, s.Users[right.UserID].Name, right.UserID)
		}
		return routeNameLess(routeDisplayName(s, s.Attachments[left.AttachmentID]), left.ID, routeDisplayName(s, s.Attachments[right.AttachmentID]), right.ID)
	})
	return result
}

func summarizeLinks(s model.State) map[string]model.LinkStatus {
	result := map[string]model.LinkStatus{}
	for _, status := range s.LinkStatus {
		current, exists := result[status.LinkID]
		_, reporterIsGateway := s.Gateways[status.ReporterNodeID]
		_, currentIsGateway := s.Gateways[current.ReporterNodeID]
		if !exists || reporterIsGateway || !currentIsGateway {
			result[status.LinkID] = status
		}
	}
	return result
}

func sortedLinkReports(s model.State) []model.LinkStatus {
	result := make([]model.LinkStatus, 0, len(s.LinkStatus))
	for _, value := range s.LinkStatus {
		result = append(result, value)
	}
	sort.Slice(result, func(i, j int) bool {
		if result[i].LinkID == result[j].LinkID {
			return result[i].ReporterNodeID < result[j].ReporterNodeID
		}
		return result[i].LinkID < result[j].LinkID
	})
	return result
}

func summarizeGrants(s model.State) map[string]model.GrantStatus {
	result := map[string]model.GrantStatus{}
	for _, status := range s.GrantStatus {
		result[status.GrantID] = status
	}
	return result
}
