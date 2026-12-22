package web

import (
	"net/http"
	"testing"
)

// L'identifiant choisi par le navigateur arrive intact au bot, seul juge des doublons.
func TestBuyForwardsRequestID(t *testing.T) {
	ui := newWebUI(t, testPassword)
	session := ui.login(t)
	origin := withHeader("Origin", "http://192.168.1.20:8080")

	if w := ui.request("POST", "/api/buy", "", session, origin); w.Code != http.StatusBadRequest {
		t.Errorf("achat sans identifiant : statut %d, 400 attendu", w.Code)
	}
	if n := ui.buys.Load(); n != 0 {
		t.Fatalf("%d achat(s) transmis sans identifiant", n)
	}
	const id = "web-0123456789abcdef"
	if w := ui.request("POST", "/api/buy", "", session, origin, withHeader("Idempotency-Key", id)); w.Code != http.StatusOK {
		t.Errorf("statut %d : %s", w.Code, w.Body)
	}
	if got := ui.lastRequestID.Load(); got != id {
		t.Errorf("identifiant reçu par le bot : %v", got)
	}
}
