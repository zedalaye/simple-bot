package web

import (
	"database/sql"
	"net/http"
	"regexp"
	"strings"
	"testing"

	"bot/internal/scheduler"
)

var (
	pauseBanner  = regexp.MustCompile(`<div id="pause-banner"[^>]*>`)
	pauseUnkn    = regexp.MustCompile(`<div id="pause-unknown"[^>]*>`)
	buyButtonTag = regexp.MustCompile(`<button id="manual-buy-btn"[^>]*>`)
)

func shown(t *testing.T, tag *regexp.Regexp, body string) bool {
	t.Helper()
	m := tag.FindString(body)
	if m == "" {
		t.Fatalf("élément %s absent du gabarit", tag)
	}
	return !strings.Contains(m, " hidden")
}

// Toutes les pages disent si le bot est en pause, et le statut relu périodiquement aussi.
func TestPauseBannerOnEveryPage(t *testing.T) {
	for _, tc := range []struct {
		name           string
		prepare        func(t *testing.T, ui *webUI)
		state          string
		paused, unsure bool
	}{
		{"pause jamais enregistrée", func(*testing.T, *webUI) {}, pauseOff, false, false},
		{"en pause", func(t *testing.T, ui *webUI) { setPaused(t, ui, true) }, pauseOn, true, false},
		{"reprise", func(t *testing.T, ui *webUI) { setPaused(t, ui, true); setPaused(t, ui, false) }, pauseOff, false, false},
		{"lecture impossible", dropPauseTable, pauseUnknown, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ui := newWebUI(t, testPassword)
			session := ui.login(t)
			tc.prepare(t, ui)

			for path, status := range map[string]int{
				"/": 200, "/orders": 200, "/orders/filled": 200, "/orders/cancelled": 200, "/orders/all": 200,
				"/cycles": 200, "/cycles/new": 200, "/cycles/open": 200, "/cycles/running": 200,
				"/cycles/completed": 200, "/cycles/cancelled": 200, "/cycles/all": 200,
				"/strategies": 200, "/strategies/new": 200, "/strategies/1/edit": 200, "/logs": 200, "/chat": 200,
			} {
				w := ui.request("GET", path, "", session)
				body := w.Body.String()
				if w.Code != status || !strings.Contains(body, "</html>") {
					t.Errorf("%s : statut %d, page incomplète", path, w.Code)
					continue
				}
				if got := shown(t, pauseBanner, body); got != tc.paused {
					t.Errorf("%s : bandeau affiché = %v, attendu %v", path, got, tc.paused)
				}
				if got := shown(t, pauseUnkn, body); got != tc.unsure {
					t.Errorf("%s : état inconnu affiché = %v, attendu %v", path, got, tc.unsure)
				}
				if path == "/" {
					if got := strings.Contains(buyButtonTag.FindString(body), " disabled>"); got != tc.paused {
						t.Errorf("bouton d'achat désactivé = %v, attendu %v", got, tc.paused)
					}
				}
			}
			if w := ui.request("GET", "/api/bot/status", "", session); !strings.Contains(w.Body.String(), `"pause":"`+tc.state+`"`) {
				t.Errorf("/api/bot/status : %s, pause %q attendue", w.Body, tc.state)
			}
		})
	}
}

func TestLoginPageHasNoPauseBanner(t *testing.T) {
	ui := newWebUI(t, testPassword)
	setPaused(t, ui, true)
	w := ui.request("GET", "/login", "")
	if w.Code != http.StatusOK || strings.Contains(w.Body.String(), "pause") {
		t.Errorf("statut %d, corps %s", w.Code, w.Body)
	}
}

// Le refus du bot arrive tel quel au navigateur, qui l'affiche.
func TestPausedBuyRefusalReachesTheUser(t *testing.T) {
	ui := newWebUI(t, testPassword)
	ui.buyRefusal = scheduler.ErrPaused.Error()
	w := ui.request("POST", "/api/buy", "", ui.login(t),
		withHeader("Origin", "http://192.168.1.20:8080"), withHeader("Idempotency-Key", "web-0123456789abcdef"))
	if w.Code == http.StatusOK || !strings.Contains(w.Body.String(), "bot en pause, aucun achat possible") {
		t.Errorf("statut %d, corps %s", w.Code, w.Body)
	}
}

func setPaused(t *testing.T, ui *webUI, paused bool) {
	t.Helper()
	if err := ui.db.SetPaused(paused); err != nil {
		t.Fatal(err)
	}
}

func dropPauseTable(t *testing.T, ui *webUI) {
	t.Helper()
	conn, err := sql.Open("sqlite3", ui.dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if _, err := conn.Exec(`DROP TABLE bot_state`); err != nil {
		t.Fatal(err)
	}
}
