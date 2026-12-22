package web

import (
	"crypto/rand"
	"embed"
	"encoding/base64"
	"io/fs"
	"net/http"
	"strings"

	"bot/internal/core/database"

	"github.com/gin-gonic/gin"
)

// Scripts tiers servis par la WebUI, embarqués dans le binaire : versions figées,
// copiées telles quelles depuis les paquets npm du même numéro (dossier dist/), avec
// leur licence. Un CDN pourrait en servir une version piégée, qui agirait dans la
// session ouverte. Pour une mise à jour : remplacer le fichier et son nom dans
// templates/_shared/layout.html.
//
//go:embed assets
var assetsFS embed.FS

func assets() http.FileSystem {
	sub, err := fs.Sub(assetsFS, "assets")
	if err != nil {
		panic(err) // impossible : le dossier est embarqué à la compilation
	}
	return http.FS(sub)
}

const nonceKey = "csp-nonce"

// contentSecurityPolicy n'autorise que les scripts servis par la WebUI, ceux des
// gabarits (porteurs du nonce de la réponse) et le fichier Bootstrap exact du CDN,
// lui-même vérifié par son attribut integrity. Les styles en ligne restent permis :
// les gabarits et le graphique en utilisent partout.
func contentSecurityPolicy(nonce string) string {
	return strings.Join([]string{
		"default-src 'none'",
		"script-src 'self' 'nonce-" + nonce + "' https://cdn.jsdelivr.net/npm/bootstrap@5.3.7/dist/js/bootstrap.bundle.min.js",
		"style-src 'self' 'unsafe-inline' https://cdn.jsdelivr.net/npm/",
		"font-src https://cdn.jsdelivr.net/npm/",
		"img-src 'self' data:",
		"connect-src 'self'",
		"form-action 'self'",
		"base-uri 'none'",
		"frame-ancestors 'none'",
	}, "; ")
}

func newNonce() string {
	var b [16]byte
	_, _ = rand.Read(b[:]) // ne renvoie jamais d'erreur
	return base64.StdEncoding.EncodeToString(b[:])
}

// renderPage rend un gabarit en lui fournissant ce dont le layout a besoin partout : le
// nonce de la CSP (cf. securityHeaders) et l'état de pause du bot.
func renderPage(c *gin.Context, db *database.DB, status int, name string, data gin.H) {
	data["nonce"] = c.GetString(nonceKey)
	data["pause"] = readPause(db)
	c.HTML(status, name, data)
}
