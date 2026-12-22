package web

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"bot/internal/core/database"
	"bot/internal/logger"

	"github.com/gin-gonic/gin"
)

const testPassword = "mot-de-passe-de-test"

func TestMain(m *testing.M) {
	_ = logger.InitLogger("error", "")
	gin.SetMode(gin.TestMode)
	gin.DefaultWriter = nopWriter{}
	os.Exit(m.Run())
}

type nopWriter struct{}

func (nopWriter) Write(p []byte) (int, error) { return len(p), nil }

// webUI monte la vraie WebUI devant un faux bot, qui compte les achats demandés.
type webUI struct {
	handler http.Handler
	db      *database.DB
	dbPath  string
	buys    atomic.Int32
	// lastRequestID : identifiant de la dernière demande d'achat reçue par le bot.
	lastRequestID atomic.Value
	// buyRefusal : message par lequel le bot refuse les achats ("" = il accepte).
	buyRefusal string
}

func newWebUI(t *testing.T, password string) *webUI {
	t.Helper()
	ui := &webUI{dbPath: filepath.Join(t.TempDir(), "bot.db")}
	fakeBot := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/buy" {
			ui.buys.Add(1)
			ui.lastRequestID.Store(r.Header.Get("Idempotency-Key"))
			if ui.buyRefusal != "" {
				w.WriteHeader(http.StatusInternalServerError)
				_ = json.NewEncoder(w).Encode(map[string]string{"error": "buy failed", "message": ui.buyRefusal})
				return
			}
		}
		_, _ = w.Write([]byte(`{"status":"success","message":"posé"}`))
	}))
	t.Cleanup(fakeBot.Close)

	t.Setenv("BOT_API_URL", fakeBot.URL)
	t.Setenv("BOT_RELOAD_TOKEN", "jeton-interne")
	t.Setenv("WEBUI_PASSWORD", password)
	t.Setenv("ANTHROPIC_API_KEY", "")

	db, err := database.NewDB(ui.dbPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	ui.db = db
	ui.handler = SetupServer("okx", "BTC/USDC", db, "../..", "")
	return ui
}

// request simule une requête du réseau local (http://192.168.1.20:8080).
func (ui *webUI) request(method, path, body string, mutate ...func(*http.Request)) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	r.Host = "192.168.1.20:8080"
	if body != "" {
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	for _, m := range mutate {
		m(r)
	}
	w := httptest.NewRecorder()
	ui.handler.ServeHTTP(w, r)
	return w
}

func withHeader(k, v string) func(*http.Request) {
	return func(r *http.Request) { r.Header.Set(k, v) }
}

func withHost(h string) func(*http.Request) { return func(r *http.Request) { r.Host = h } }

func (ui *webUI) login(t *testing.T) func(*http.Request) {
	t.Helper()
	w := ui.request("POST", "/login", url.Values{"password": {testPassword}}.Encode(),
		withHeader("Origin", "http://192.168.1.20:8080"))
	if w.Code != http.StatusSeeOther || len(w.Result().Cookies()) != 1 {
		t.Fatalf("connexion : statut %d, cookies %v", w.Code, w.Result().Cookies())
	}
	cookie := w.Result().Cookies()[0]
	if !cookie.HttpOnly || cookie.SameSite != http.SameSiteStrictMode || cookie.Secure {
		t.Errorf("cookie = %+v, want HttpOnly, SameSite=Strict, utilisable en HTTP", cookie)
	}
	return func(r *http.Request) { r.AddCookie(cookie) }
}

// Toutes les routes déclarées, sans exception, refusent un anonyme.
func TestEveryRouteRequiresAuthentication(t *testing.T) {
	ui := newWebUI(t, testPassword)
	routes := ui.handler.(*gin.Engine).Routes()
	if len(routes) < 30 {
		t.Fatalf("seulement %d routes, le test ne couvre pas la WebUI", len(routes))
	}
	for _, route := range routes {
		if route.Path == "/login" {
			continue
		}
		path := strings.NewReplacer(":id", "1", "*filepath", "x.js").Replace(route.Path)
		w := ui.request(route.Method, path, "")
		redirected := w.Code == http.StatusSeeOther && w.Header().Get("Location") == "/login"
		if w.Code != http.StatusUnauthorized && !redirected {
			t.Errorf("%s %s : statut %d sans authentification", route.Method, path, w.Code)
		}
	}
	if n := ui.buys.Load(); n != 0 {
		t.Fatalf("%d achat(s) transmis au bot sans authentification", n)
	}
}

// Sans mot de passe configuré, la WebUI est fermée et dit pourquoi.
func TestMissingPasswordClosesWebUI(t *testing.T) {
	for _, password := range []string{"", "court"} {
		ui := newWebUI(t, password)
		page := ui.request("GET", "/", "")
		if page.Code != http.StatusServiceUnavailable || !strings.Contains(page.Body.String(), "WEBUI_PASSWORD") {
			t.Errorf("page : statut %d, message absent", page.Code)
		}
		for _, w := range []*httptest.ResponseRecorder{
			ui.request("GET", "/api/stats", ""),
			ui.request("POST", "/api/buy", "", withHeader("Authorization", "Bearer "+password)),
			ui.request("POST", "/login", "password="+password),
		} {
			if w.Code != http.StatusServiceUnavailable || !strings.Contains(w.Body.String(), "WEBUI_PASSWORD") {
				t.Errorf("statut %d, corps %q, want 503 explicite", w.Code, w.Body)
			}
		}
		if n := ui.buys.Load(); n != 0 {
			t.Errorf("%d achat(s) transmis alors que la WebUI est fermée", n)
		}
	}
}

func TestSessionOpensPagesOverPlainHTTP(t *testing.T) {
	ui := newWebUI(t, testPassword)
	session := ui.login(t)

	for _, path := range []string{"/", "/orders", "/cycles", "/strategies", "/strategies/new", "/logs", "/chat", "/api/stats"} {
		if w := ui.request("GET", path, "", session); w.Code != http.StatusOK {
			t.Errorf("GET %s : statut %d, want 200", path, w.Code)
		}
	}

	if w := ui.request("POST", "/logout", "", session); w.Code != http.StatusSeeOther {
		t.Fatalf("déconnexion : statut %d", w.Code)
	}
	if w := ui.request("GET", "/api/stats", "", session); w.Code != http.StatusUnauthorized {
		t.Errorf("session encore valable après déconnexion : statut %d", w.Code)
	}
}

func TestSessionExpires(t *testing.T) {
	a := newTestAuth(t)
	now := time.Now()
	a.now = func() time.Time { return now }
	router := gin.New()
	a.register(router)
	router.GET("/api/x", func(c *gin.Context) { c.Status(http.StatusOK) })
	ui := &webUI{handler: router}
	session := ui.login(t)

	if w := ui.request("GET", "/api/x", "", session); w.Code != http.StatusOK {
		t.Fatalf("statut %d, want 200", w.Code)
	}
	now = now.Add(sessionDuration + time.Second)
	if w := ui.request("GET", "/api/x", "", session); w.Code != http.StatusUnauthorized {
		t.Errorf("session périmée acceptée : statut %d", w.Code)
	}
}

// Une page d'un autre site ne doit rien déclencher, même avec la session de Pierre.
func TestCrossSiteWritesAreRefused(t *testing.T) {
	ui := newWebUI(t, testPassword)
	session := ui.login(t)

	cases := map[string][]func(*http.Request){
		"origine étrangère":  {withHeader("Origin", "http://evil.example")},
		"autre port":         {withHeader("Origin", "http://192.168.1.20:3000")},
		"origine nulle":      {withHeader("Origin", "null")},
		"fetch cross-site":   {withHeader("Sec-Fetch-Site", "cross-site")},
		"DNS rebinding":      {withHeader("Origin", "http://evil.example:8080"), withHost("evil.example:8080")},
		"hôte étranger seul": {withHost("evil.example:8080")},
	}
	for name, mutate := range cases {
		for _, path := range []string{"/api/buy", "/api/chat", "/strategies", "/strategies/1/toggle", "/login"} {
			w := ui.request("POST", path, "x=1", append(mutate, session)...)
			if w.Code != http.StatusForbidden {
				t.Errorf("%s, POST %s : statut %d, want 403", name, path, w.Code)
			}
		}
	}
	if n := ui.buys.Load(); n != 0 {
		t.Fatalf("%d achat(s) déclenché(s) par un autre site", n)
	}
}

func TestBearerPasswordForScripts(t *testing.T) {
	ui := newWebUI(t, testPassword)
	if w := ui.request("GET", "/api/stats", "", withHeader("Authorization", "Bearer "+testPassword)); w.Code != http.StatusOK {
		t.Errorf("bon mot de passe : statut %d, want 200", w.Code)
	}
	if w := ui.request("GET", "/api/stats", "", withHeader("Authorization", "Bearer jeton-interne")); w.Code != http.StatusUnauthorized {
		t.Errorf("jeton interne du bot : statut %d, want 401", w.Code)
	}
}

func TestLoginIsThrottled(t *testing.T) {
	ui := newWebUI(t, testPassword)
	session := ui.login(t)
	for range maxLoginFailures {
		if w := ui.request("POST", "/login", "password=faux"); w.Code != http.StatusUnauthorized {
			t.Fatalf("statut %d, want 401", w.Code)
		}
	}
	if w := ui.request("POST", "/login", "password="+testPassword); w.Code != http.StatusTooManyRequests {
		t.Errorf("statut %d, want 429", w.Code)
	}
	if w := ui.request("GET", "/api/stats", "", session); w.Code != http.StatusOK {
		t.Errorf("session existante coupée par les échecs d'un autre : statut %d", w.Code)
	}
}

func newTestAuth(t *testing.T) *authenticator {
	t.Setenv("WEBUI_PASSWORD", testPassword)
	t.Setenv("WEBUI_ALLOWED_HOSTS", "bot.maison.example, Autre.example")
	return newAuthenticator("okx")
}

func TestHostAllowed(t *testing.T) {
	a := newTestAuth(t)
	cases := map[string]bool{
		"192.168.1.20:8080": true, "192.168.1.20": true, "[fd00::1]:8080": true, "[::1]": true,
		"localhost:8080": true, "simple-bot:8080": true, "simple-bot.local:8080": true,
		"vm.home.arpa": true, "bot.maison.example:8080": true, "autre.example": true,
		"evil.example": false, "evil.example:8080": false, "local.evil.example": false,
		"192.168.1.20.evil.example": false, "": false,
	}
	for host, want := range cases {
		if got := a.hostAllowed(host); got != want {
			t.Errorf("hostAllowed(%q) = %v, want %v", host, got, want)
		}
	}
}
