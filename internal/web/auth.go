package web

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"html/template"
	"net"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"bot/internal/logger"

	"github.com/gin-gonic/gin"
)

// Accès à la WebUI : un seul utilisateur, un seul mot de passe (WEBUI_PASSWORD).
//
//   - le navigateur ouvre une session par le formulaire /login ; elle tient dans un
//     cookie HttpOnly et vit en mémoire (un redémarrage de la WebUI déconnecte) ;
//   - un script présente le même mot de passe en « Authorization: Bearer … » ;
//   - sans WEBUI_PASSWORD, tout est refusé. Le bot, lui, ne lit pas cette variable :
//     il continue à trader normalement.
//
// S'y ajoute, sur les écritures, un contrôle d'origine (CSRF) et d'hôte (DNS
// rebinding) : voir guardWrites.

const (
	// minPasswordLen écarte les mots de passe trop courts pour résister à des essais
	// automatiques depuis le réseau local.
	minPasswordLen  = 12
	sessionDuration = 30 * 24 * time.Hour

	// Au-delà de maxLoginFailures échecs sur loginWindow, les tentatives sont refusées
	// jusqu'à la fin de la fenêtre. Les sessions déjà ouvertes ne sont pas affectées.
	maxLoginFailures = 10
	loginWindow      = time.Minute
)

type authenticator struct {
	passwordHash [sha256.Size]byte
	// refusal : raison pour laquelle la WebUI est fermée ("" = configurée).
	refusal      string
	cookieName   string
	allowedHosts map[string]bool
	csrf         *http.CrossOriginProtection
	now          func() time.Time

	mu          sync.Mutex
	sessions    map[[sha256.Size]byte]time.Time // empreinte du jeton → expiration
	failures    int
	windowStart time.Time
}

// newAuthenticator lit WEBUI_PASSWORD et WEBUI_ALLOWED_HOSTS.
func newAuthenticator(exchangeName string) *authenticator {
	a := &authenticator{
		// Les cookies ne sont pas cloisonnés par port : un nom par instance évite que
		// deux WebUI du même hôte se déconnectent mutuellement.
		cookieName:   "simplebot_session_" + cookieSafe(exchangeName),
		allowedHosts: map[string]bool{},
		csrf:         http.NewCrossOriginProtection(),
		now:          time.Now,
		sessions:     map[[sha256.Size]byte]time.Time{},
	}
	for _, h := range strings.Split(os.Getenv("WEBUI_ALLOWED_HOSTS"), ",") {
		if h = strings.ToLower(strings.TrimSpace(h)); h != "" {
			a.allowedHosts[h] = true
		}
	}

	password := os.Getenv("WEBUI_PASSWORD")
	switch {
	case password == "":
		a.refusal = "WEBUI_PASSWORD n'est pas défini : ajoutez-le au .env de l'instance puis relancez. " +
			"Le bot, lui, continue à fonctionner normalement."
	case len(password) < minPasswordLen:
		a.refusal = "WEBUI_PASSWORD est trop court (12 caractères au minimum) : corrigez le .env de " +
			"l'instance puis relancez. Le bot, lui, continue à fonctionner normalement."
	}
	if a.refusal != "" {
		logger.Errorf("WebUI fermée : %s", a.refusal)
	}
	a.passwordHash = sha256.Sum256([]byte(password))
	return a
}

func cookieSafe(s string) string {
	return strings.Map(func(r rune) rune {
		if r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' {
			return r
		}
		return '_'
	}, s)
}

// register installe les contrôles puis les routes /login et /logout. À appeler avant
// d'enregistrer les autres routes : gin n'applique un middleware qu'aux suivantes.
func (a *authenticator) register(router *gin.Engine) {
	router.Use(a.guardWrites, a.requireAuth)
	router.GET("/login", func(c *gin.Context) {
		if a.hasSession(c.Request) {
			c.Redirect(http.StatusSeeOther, "/")
			return
		}
		a.renderLogin(c, http.StatusOK, "")
	})
	router.POST("/login", a.handleLogin)
	router.POST("/logout", a.handleLogout)
}

// requireAuth ferme toutes les routes, sauf /login, à qui n'est pas authentifié.
func (a *authenticator) requireAuth(c *gin.Context) {
	if a.refusal != "" {
		if wantsHTML(c) {
			a.renderLogin(c, http.StatusServiceUnavailable, a.refusal)
		} else {
			c.JSON(http.StatusServiceUnavailable, gin.H{"error": a.refusal})
		}
		c.Abort()
		return
	}
	if c.Request.URL.Path == "/login" || a.hasSession(c.Request) || a.hasBearer(c.Request) {
		c.Next()
		return
	}
	if wantsHTML(c) {
		c.Redirect(http.StatusSeeOther, "/login")
	} else {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "authentification requise : ouvrez /login"})
	}
	c.Abort()
}

// wantsHTML : une page se redirige vers le formulaire, une API répond en JSON.
func wantsHTML(c *gin.Context) bool {
	return c.Request.Method == http.MethodGet && !strings.HasPrefix(c.Request.URL.Path, "/api/")
}

// guardWrites refuse les écritures déclenchées par un autre site.
//
// En HTTP simple, les navigateurs n'envoient pas Sec-Fetch-Site : c'est la
// comparaison entre Origin et Host qui protège. Elle ne suffit pas contre le DNS
// rebinding, où les deux portent le nom de l'attaquant, d'où le contrôle de Host.
func (a *authenticator) guardWrites(c *gin.Context) {
	switch c.Request.Method {
	case http.MethodGet, http.MethodHead, http.MethodOptions:
		c.Next()
		return
	}
	if err := a.csrf.Check(c.Request); err != nil {
		logger.Warnf("WebUI : %s %s refusé, origine étrangère", c.Request.Method, c.Request.URL.Path)
		c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"error": "requête refusée : elle vient d'un autre site"})
		return
	}
	if !a.hostAllowed(c.Request.Host) {
		logger.Warnf("WebUI : %s %s refusé, hôte inconnu %q", c.Request.Method, c.Request.URL.Path, c.Request.Host)
		c.AbortWithStatusJSON(http.StatusForbidden, gin.H{
			"error": "nom d'hôte non reconnu : ouvrez la WebUI par son adresse IP, ou ajoutez ce nom à WEBUI_ALLOWED_HOSTS",
		})
		return
	}
	c.Next()
}

// localSuffixes : domaines réservés aux réseaux privés, qu'un attaquant ne peut pas
// enregistrer dans le DNS public.
var localSuffixes = []string{".local", ".lan", ".home", ".internal", ".localdomain", ".home.arpa"}

// hostAllowed accepte les adresses IP, les noms sans domaine (localhost, nom de la
// machine), les domaines locaux et ceux de WEBUI_ALLOWED_HOSTS.
func (a *authenticator) hostAllowed(hostport string) bool {
	host := hostport
	if h, _, err := net.SplitHostPort(hostport); err == nil {
		host = h
	}
	host = strings.ToLower(strings.TrimSuffix(strings.Trim(host, "[]"), "."))
	if host == "" {
		return false
	}
	if net.ParseIP(host) != nil || !strings.Contains(host, ".") || a.allowedHosts[host] {
		return true
	}
	for _, suffix := range localSuffixes {
		if strings.HasSuffix(host, suffix) {
			return true
		}
	}
	return false
}

// checkPassword compare en temps constant et compte les échecs. throttled indique
// que trop d'échecs récents ferment temporairement les essais.
func (a *authenticator) checkPassword(candidate string) (ok, throttled bool) {
	a.mu.Lock()
	defer a.mu.Unlock()

	now := a.now()
	if now.Sub(a.windowStart) >= loginWindow {
		a.windowStart, a.failures = now, 0
	}
	if a.failures >= maxLoginFailures {
		return false, true
	}
	sum := sha256.Sum256([]byte(candidate))
	if subtle.ConstantTimeCompare(sum[:], a.passwordHash[:]) == 1 {
		return true, false
	}
	a.failures++
	return false, false
}

func (a *authenticator) hasBearer(r *http.Request) bool {
	token, found := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !found {
		return false
	}
	ok, _ := a.checkPassword(token)
	return ok
}

func (a *authenticator) hasSession(r *http.Request) bool {
	cookie, err := r.Cookie(a.cookieName)
	if err != nil {
		return false
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	expires, ok := a.sessions[sha256.Sum256([]byte(cookie.Value))]
	return ok && a.now().Before(expires)
}

func (a *authenticator) handleLogin(c *gin.Context) {
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, 4<<10)
	ok, throttled := a.checkPassword(c.PostForm("password"))
	if throttled {
		a.renderLogin(c, http.StatusTooManyRequests, "Trop d'essais : réessayez dans une minute.")
		return
	}
	if !ok {
		logger.Warnf("WebUI : mot de passe refusé (depuis %s)", c.Request.RemoteAddr)
		a.renderLogin(c, http.StatusUnauthorized, "Mot de passe incorrect.")
		return
	}

	var raw [32]byte
	_, _ = rand.Read(raw[:]) // ne renvoie jamais d'erreur
	token := hex.EncodeToString(raw[:])

	a.mu.Lock()
	now := a.now()
	for key, expires := range a.sessions {
		if !now.Before(expires) {
			delete(a.sessions, key)
		}
	}
	a.sessions[sha256.Sum256([]byte(token))] = now.Add(sessionDuration)
	a.mu.Unlock()

	a.setCookie(c, token, int(sessionDuration.Seconds()))
	c.Redirect(http.StatusSeeOther, "/")
}

func (a *authenticator) handleLogout(c *gin.Context) {
	if cookie, err := c.Request.Cookie(a.cookieName); err == nil {
		a.mu.Lock()
		delete(a.sessions, sha256.Sum256([]byte(cookie.Value)))
		a.mu.Unlock()
	}
	a.setCookie(c, "", -1)
	c.Redirect(http.StatusSeeOther, "/login")
}

func (a *authenticator) setCookie(c *gin.Context, value string, maxAge int) {
	http.SetCookie(c.Writer, &http.Cookie{
		Name:     a.cookieName,
		Value:    value,
		Path:     "/",
		MaxAge:   maxAge,
		HttpOnly: true,
		SameSite: http.SameSiteStrictMode,
		// La WebUI est servie en HTTP sur le réseau local : exiger Secure empêcherait
		// d'ouvrir une session.
		Secure: c.Request.TLS != nil,
	})
}

// loginPage est autonome : elle ne charge aucune ressource, puisque tout le reste
// est fermé tant qu'on n'est pas connecté.
var loginPage = template.Must(template.New("login").Parse(`<!DOCTYPE html>
<html lang="fr">
<head>
<meta charset="UTF-8">
<meta name="viewport" content="width=device-width, initial-scale=1.0">
<title>Connexion - Simple Bot</title>
<style>
body { font-family: system-ui, sans-serif; background: #f8f9fa; display: grid; place-items: center; min-height: 100vh; margin: 0; }
main { background: #fff; padding: 2rem; border-radius: .5rem; box-shadow: 0 2px 8px rgba(0,0,0,.15); width: min(22rem, 85vw); }
h1 { font-size: 1.25rem; margin-top: 0; }
input, button { box-sizing: border-box; width: 100%; padding: .6rem; font-size: 1rem; margin-top: .5rem; }
button { background: #0d6efd; color: #fff; border: 0; border-radius: .3rem; cursor: pointer; }
.error { color: #b02a37; }
</style>
</head>
<body>
<main>
<h1>Simple Bot</h1>
{{if .Message}}<p class="error" role="alert">{{.Message}}</p>{{end}}
{{if .Open}}<form method="POST" action="/login">
<label for="password">Mot de passe</label>
<input type="password" id="password" name="password" autocomplete="current-password" required autofocus>
<button type="submit">Se connecter</button>
</form>{{end}}
</main>
</body>
</html>`))

func (a *authenticator) renderLogin(c *gin.Context, status int, message string) {
	var buf bytes.Buffer
	if err := loginPage.Execute(&buf, map[string]any{"Message": message, "Open": a.refusal == ""}); err != nil {
		c.String(http.StatusInternalServerError, "page de connexion indisponible")
		return
	}
	c.Header("Cache-Control", "no-store")
	c.Data(status, "text/html; charset=utf-8", buf.Bytes())
}
