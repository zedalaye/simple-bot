package api

import (
	"net/http"
	"net/http/httptest"
	"os"
	"testing"

	"bot/internal/logger"
)

func TestMain(m *testing.M) {
	if err := logger.InitLogger("fatal", ""); err != nil {
		panic(err)
	}
	os.Exit(m.Run())
}

type fakeBot struct {
	BotInterface
	requests []string
}

func (b *fakeBot) ExchangeName() string { return "okx" }
func (b *fakeBot) ForceBuy(id string) (string, error) {
	b.requests = append(b.requests, id)
	return "posé", nil
}

// Une demande d'achat sans identifiant ne peut pas être dédoublonnée : elle est refusée.
func TestBuyRequiresRequestID(t *testing.T) {
	t.Setenv("BOT_RELOAD_TOKEN", "jeton")
	bot := &fakeBot{}
	api := NewBotAPI(bot)
	for id, want := range map[string]int{"": 400, "a b": 400, "web-0123456789": 200} {
		r := httptest.NewRequest(http.MethodPost, "/buy", nil)
		r.Header.Set("Authorization", "Bearer jeton")
		if id != "" {
			r.Header.Set("Idempotency-Key", id)
		}
		w := httptest.NewRecorder()
		api.handleBuy(w, r)
		if w.Code != want {
			t.Errorf("id %q : statut %d, %d attendu", id, w.Code, want)
		}
	}
	if len(bot.requests) != 1 || bot.requests[0] != "web-0123456789" {
		t.Errorf("demandes transmises : %v", bot.requests)
	}
}
