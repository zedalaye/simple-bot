package telegram

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strings"
	"testing"
	"time"

	"bot/internal/dashboard"
	"bot/internal/logger"
)

func TestMain(m *testing.M) {
	if err := logger.InitLogger("fatal", ""); err != nil {
		panic(err)
	}
	os.Exit(m.Run())
}

const fakeToken = "123456:AA-faux_jeton/de+test"

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func assertNoToken(t *testing.T, where string, err error) {
	t.Helper()
	if err == nil {
		t.Fatalf("%s : erreur attendue", where)
	}
	for _, s := range []string{fakeToken, url.PathEscape(fakeToken), "faux_jeton"} {
		if strings.Contains(err.Error(), s) {
			t.Errorf("%s : jeton présent dans l'erreur %q", where, err)
		}
	}
}

// net/http recopie l'URL, donc le jeton, dans ses erreurs.
func TestTokenNeverAppearsInErrors(t *testing.T) {
	b := &dashboardBot{token: fakeToken, chatID: "1", client: &http.Client{
		Transport: roundTrip(func(*http.Request) (*http.Response, error) {
			return nil, errors.New("connection reset by peer")
		})}}
	_, err := b.getUpdates(context.Background())
	assertNoToken(t, "getUpdates", err)
	_, err = b.apiCall("sendMessage", map[string]any{})
	assertNoToken(t, "apiCall", err)
	if !strings.Contains(err.Error(), "connection reset by peer") {
		t.Errorf("cause perdue : %v", err)
	}

	b.token = fakeToken + "\x7f" // jeton mal copié : l'URL elle-même est refusée
	_, err = b.getUpdates(context.Background())
	assertNoToken(t, "getUpdates, URL invalide", err)

	t.Setenv("TELEGRAM", "1")
	t.Setenv("TELEGRAM_BOT_TOKEN", fakeToken)
	t.Setenv("TELEGRAM_CHAT_ID", "1")
	orig := httpPostForm
	t.Cleanup(func() { httpPostForm = orig })
	httpPostForm = b.client.PostForm
	assertNoToken(t, "SendMessage", SendMessage("x"))
}

// ===============================
// ACHAT MANUEL
// ===============================

type fakeDash struct {
	Dashboard
	buys []string
}

func (d *fakeDash) BuyNow(id string) (string, error) {
	d.buys = append(d.buys, id)
	return "posé", nil
}
func (d *fakeDash) Status() (dashboard.StatusSnapshot, error) {
	return dashboard.StatusSnapshot{}, nil
}

var confirmData = regexp.MustCompile(`buy_confirm[^"]*`)

// newChat : un dashboard relié à un faux Telegram, qui retient le dernier message.
func newChat(t *testing.T) (*dashboardBot, *fakeDash, *string) {
	t.Helper()
	last := ""
	dash := &fakeDash{}
	b := &dashboardBot{token: fakeToken, chatID: "1", dash: dash, client: &http.Client{
		Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
			if strings.HasSuffix(r.URL.Path, "/editMessageText") {
				body, _ := io.ReadAll(r.Body)
				last = string(body)
			}
			return &http.Response{StatusCode: 200, Header: http.Header{},
				Body: io.NopCloser(strings.NewReader(`{"ok":true,"result":{"message_id":7}}`))}, nil
		})}}
	return b, dash, &last
}

func click(b *dashboardBot, data string, messageID int) {
	raw, _ := json.Marshal(map[string]any{"update_id": 1, "callback_query": map[string]any{
		"id": "cq", "data": data, "message": map[string]any{"message_id": messageID, "chat": map[string]any{"id": 1}}}})
	var u tgUpdate
	_ = json.Unmarshal(raw, &u)
	b.handleUpdate(u)
}

func TestBuyConfirmationIsSingleUse(t *testing.T) {
	b, dash, last := newChat(t)
	click(b, "buy", 7)
	confirm := confirmData.FindString(*last)
	if len(confirm) > 64 {
		t.Fatalf("callback_data de %d octets, 64 au plus", len(confirm))
	}
	for range 3 {
		click(b, confirm, 7)
	}
	if len(dash.buys) != 1 {
		t.Fatalf("%d achats pour une confirmation", len(dash.buys))
	}
	if !strings.Contains(*last, "aucun achat") {
		t.Errorf("rejeu non expliqué : %s", *last)
	}

	click(b, "buy", 7)
	click(b, confirmData.FindString(*last), 7)
	if len(dash.buys) != 2 || dash.buys[0] == dash.buys[1] {
		t.Errorf("second achat voulu : %v", dash.buys)
	}
}

func TestInvalidBuyConfirmationsBuyNothing(t *testing.T) {
	for name, attempt := range map[string]func(b *dashboardBot, confirm string){
		"bouton d'une ancienne version": func(b *dashboardBot, _ string) { click(b, "buy_confirm", 7) },
		"nonce vide":                    func(b *dashboardBot, _ string) { click(b, "buy_confirm:", 7) },
		"autre message":                 func(b *dashboardBot, c string) { click(b, c, 8) },
		"délai dépassé": func(b *dashboardBot, c string) {
			b.pendingBuy.expires = time.Now().Add(-time.Second)
			click(b, c, 7)
		},
		"annulé":      func(b *dashboardBot, c string) { click(b, "annuler", 7); click(b, c, 7) },
		"redémarrage": func(b *dashboardBot, c string) { b.pendingBuy = buyConfirmation{}; click(b, c, 7) },
	} {
		t.Run(name, func(t *testing.T) {
			b, dash, last := newChat(t)
			click(b, "buy", 7)
			attempt(b, confirmData.FindString(*last))
			if len(dash.buys) != 0 {
				t.Errorf("achat déclenché : %v", dash.buys)
			}
		})
	}
}
