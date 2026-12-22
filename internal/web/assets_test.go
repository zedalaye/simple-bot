package web

import (
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"regexp"
	"strings"
	"testing"
)

var (
	scriptTag     = regexp.MustCompile(`<script[^>]*>`)
	inlineHandler = regexp.MustCompile(`<[a-z][^>]*\son[a-z]+=`)
	nonceInCSP    = regexp.MustCompile(`'nonce-([^']+)'`)
)

// Chaque script d'une page est soit servi par la WebUI, soit figé par une empreinte,
// soit porteur du nonce. Un attribut onclick serait bloqué par la CSP.
func TestPagesOnlyRunTrustedScripts(t *testing.T) {
	ui := newWebUI(t, testPassword)
	session := ui.login(t)
	if err := ui.db.ToggleStrategyEnabled(1); err != nil { // la page liste au moins une stratégie
		t.Fatal(err)
	}

	seen := map[string]bool{}
	for _, path := range []string{"/", "/orders", "/cycles", "/strategies", "/strategies/new", "/strategies/1/edit", "/logs", "/chat"} {
		w := ui.request("GET", path, "", session)
		if w.Code != http.StatusOK {
			t.Fatalf("GET %s : statut %d", path, w.Code)
		}
		csp := w.Header().Get("Content-Security-Policy")
		m := nonceInCSP.FindStringSubmatch(csp)
		if m == nil {
			t.Errorf("%s : pas de nonce dans la CSP %q", path, csp)
			continue
		}
		scriptSrc := csp[strings.Index(csp, "script-src"):]
		scriptSrc = scriptSrc[:strings.Index(scriptSrc, ";")]
		if strings.Contains(scriptSrc, "unsafe") {
			t.Errorf("%s : script-src trop large : %s", path, scriptSrc)
		}
		if seen[m[1]] {
			t.Errorf("%s : nonce réutilisé", path)
		}
		seen[m[1]] = true

		body := strings.ReplaceAll(w.Body.String(), "&#43;", "+") // html/template échappe le +
		for _, tag := range scriptTag.FindAllString(body, -1) {
			local := strings.Contains(tag, `src="/assets/`)
			pinned := strings.Contains(tag, "integrity=")
			if !local && !pinned && !strings.Contains(tag, `nonce="`+m[1]+`"`) {
				t.Errorf("%s : script non maîtrisé : %s", path, tag)
			}
		}
		if h := inlineHandler.FindString(body); h != "" {
			t.Errorf("%s : gestionnaire en ligne : %s", path, h)
		}
	}
}

// Les fichiers embarqués sont ceux des paquets npm, sans modification.
func TestEmbeddedScriptsAreTheReleasedFiles(t *testing.T) {
	ui := newWebUI(t, testPassword)
	session := ui.login(t)
	for file, want := range map[string]string{
		"cronstrue-3.67.0.min.js":         "31064784871198d242fb1bef8b5a923bf7b29a8e43d6eefab37ced363c8b9a66",
		"lightweight-charts-5.3.0.min.js": "338a625ece52c5b85fb026e222dad5d0f365f745060afbfae96bda91636142e9",
	} {
		w := ui.request("GET", "/assets/"+file, "", session)
		sum := sha256.Sum256(w.Body.Bytes())
		if w.Code != http.StatusOK || hex.EncodeToString(sum[:]) != want {
			t.Errorf("%s : statut %d, empreinte %x", file, w.Code, sum)
		}
	}
	for _, file := range []string{"cronstrue.LICENSE.txt", "lightweight-charts.LICENSE.txt", "lightweight-charts.NOTICE.txt"} {
		if w := ui.request("GET", "/assets/"+file, "", session); w.Code != http.StatusOK {
			t.Errorf("%s : statut %d", file, w.Code)
		}
	}
}
