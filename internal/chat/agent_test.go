package chat

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"bot/internal/bot"
	"bot/internal/core/database"
	"bot/internal/logger"

	"github.com/anthropics/anthropic-sdk-go"
	"github.com/anthropics/anthropic-sdk-go/option"
)

// Ces tests n'appellent ni l'API Anthropic ni un exchange : le client Claude
// pointe sur un faux serveur SSE local (httptest) et l'exchange est un faux
// candleFetcher. Aucune clé n'est nécessaire.

// --- Faux serveur Anthropic -------------------------------------------------

// sseBlock décrit un bloc de contenu d'une réponse simulée.
type sseBlock struct {
	text     string // bloc texte
	toolName string // bloc tool_use si non vide
	toolJSON string // arguments (éventuellement tronqués)
}

// sseResponse rend une réponse Messages en flux SSE, au format de l'API.
func sseResponse(stopReason string, blocks ...sseBlock) string {
	var b strings.Builder
	ev := func(typ string, data any) {
		raw, _ := json.Marshal(data)
		fmt.Fprintf(&b, "event: %s\ndata: %s\n\n", typ, raw)
	}
	ev("message_start", map[string]any{"type": "message_start", "message": map[string]any{
		"id": "msg_test", "type": "message", "role": "assistant", "model": string(model),
		"content": []any{}, "stop_reason": nil, "stop_sequence": nil,
		"usage": map[string]any{"input_tokens": 10, "output_tokens": 1},
	}})
	for i, blk := range blocks {
		if blk.toolName != "" {
			ev("content_block_start", map[string]any{"type": "content_block_start", "index": i,
				"content_block": map[string]any{"type": "tool_use", "id": fmt.Sprintf("toolu_%d", i), "name": blk.toolName, "input": map[string]any{}}})
			ev("content_block_delta", map[string]any{"type": "content_block_delta", "index": i,
				"delta": map[string]any{"type": "input_json_delta", "partial_json": blk.toolJSON}})
		} else {
			ev("content_block_start", map[string]any{"type": "content_block_start", "index": i,
				"content_block": map[string]any{"type": "text", "text": ""}})
			ev("content_block_delta", map[string]any{"type": "content_block_delta", "index": i,
				"delta": map[string]any{"type": "text_delta", "text": blk.text}})
		}
		ev("content_block_stop", map[string]any{"type": "content_block_stop", "index": i})
	}
	ev("message_delta", map[string]any{"type": "message_delta",
		"delta": map[string]any{"stop_reason": stopReason, "stop_sequence": nil},
		"usage": map[string]any{"output_tokens": 5}})
	ev("message_stop", map[string]any{"type": "message_stop"})
	return b.String()
}

// fakeAnthropic est un faux endpoint /v1/messages : script décide de la réponse
// à partir du numéro d'appel et du corps de la requête, qui est conservé.
type fakeAnthropic struct {
	mu     sync.Mutex
	bodies []map[string]any
	script func(call int, body map[string]any) string
}

func (f *fakeAnthropic) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	raw, _ := io.ReadAll(r.Body)
	var body map[string]any
	_ = json.Unmarshal(raw, &body)
	f.mu.Lock()
	call := len(f.bodies)
	f.bodies = append(f.bodies, body)
	f.mu.Unlock()
	w.Header().Set("Content-Type", "text/event-stream")
	_, _ = io.WriteString(w, f.script(call, body))
}

func (f *fakeAnthropic) calls() []map[string]any {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]map[string]any(nil), f.bodies...)
}

// --- Faux exchange ----------------------------------------------------------

type fakeFetcher struct {
	mu     sync.Mutex
	limits []int64
	block  chan struct{} // si non nil, FetchCandles attend sa fermeture
}

func (f *fakeFetcher) FetchCandles(pair, timeframe string, since *int64, limit int64) ([]bot.Candle, error) {
	f.mu.Lock()
	f.limits = append(f.limits, limit)
	f.mu.Unlock()
	if f.block != nil {
		<-f.block
	}
	base := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC).UnixMilli()
	out := make([]bot.Candle, limit)
	for i := range out {
		out[i] = bot.Candle{Timestamp: base + int64(i)*3_600_000, Open: 100, High: 101, Low: 99, Close: 100, Volume: 1}
	}
	return out, nil
}

func (f *fakeFetcher) calls() []int64 {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]int64(nil), f.limits...)
}

// --- Montage ----------------------------------------------------------------

func newTestDB(t *testing.T) *database.DB {
	t.Helper()
	if !logger.IsInitialized() { // la base journalise ses migrations
		_ = logger.InitLogger("error", "")
	}
	db, err := database.NewDB(filepath.Join(t.TempDir(), "chat.db"))
	if err != nil {
		t.Fatalf("NewDB : %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func newTestAgent(t *testing.T, srv *fakeAnthropic, ff *fakeFetcher) *Agent {
	t.Helper()
	a := &Agent{db: newTestDB(t), pair: "BTC/USDC", exchangeName: "fake",
		newFetcher: func() (candleFetcher, error) { return ff, nil }}
	if srv != nil {
		hs := httptest.NewServer(srv)
		t.Cleanup(hs.Close)
		a.client = anthropic.NewClient(
			option.WithBaseURL(hs.URL),
			option.WithAPIKey("test-sans-valeur"),
			option.WithMaxRetries(0),
		)
	}
	return a
}

// runStream lance Stream et collecte les événements émis.
func runStream(ctx context.Context, a *Agent) []Event {
	var evs []Event
	history := []anthropic.MessageParam{anthropic.NewUserMessage(anthropic.NewTextBlock("Analyse mes stratégies"))}
	a.Stream(ctx, history, func(e Event) { evs = append(evs, e) })
	return evs
}

func kinds(evs []Event) []string {
	var out []string
	for _, e := range evs {
		if e.Kind != "text" {
			out = append(out, e.Kind)
		}
	}
	return out
}

func lastKind(evs []Event, skipUsage bool) Event {
	for i := len(evs) - 1; i >= 0; i-- {
		if skipUsage && evs[i].Kind == "usage" {
			continue
		}
		return evs[i]
	}
	return Event{}
}

// --- Boucle -----------------------------------------------------------------

func TestStream_ToolThenAnswer(t *testing.T) {
	srv := &fakeAnthropic{script: func(call int, _ map[string]any) string {
		if call == 0 {
			return sseResponse("tool_use", sseBlock{toolName: "list_strategies", toolJSON: "{}"})
		}
		return sseResponse("end_turn", sseBlock{text: "Recommandation : ne rien changer."})
	}}
	a := newTestAgent(t, srv, &fakeFetcher{})
	evs := runStream(context.Background(), a)

	if got := strings.Join(kinds(evs), ","); got != "tool,tool_result,done,usage" {
		t.Fatalf("événements : %s", got)
	}
	calls := srv.calls()
	if len(calls) != 2 {
		t.Fatalf("attendu 2 appels au modèle, obtenu %d", len(calls))
	}
	// Le second appel doit porter le tool_result de list_strategies.
	msgs, _ := json.Marshal(calls[1]["messages"])
	if !strings.Contains(string(msgs), `"tool_result"`) || !strings.Contains(string(msgs), `toolu_0`) {
		t.Errorf("tool_result absent du second appel : %s", msgs)
	}
}

func TestStream_MaxTokensDuringToolUse(t *testing.T) {
	srv := &fakeAnthropic{script: func(int, map[string]any) string {
		// tool_use coupé par la limite de tokens : arguments incomplets.
		return sseResponse("max_tokens",
			sseBlock{text: "Je rafraîchis les bougies."},
			sseBlock{toolName: "sync_candles", toolJSON: `{"timeframe":"1`})
	}}
	ff := &fakeFetcher{}
	a := newTestAgent(t, srv, ff)
	evs := runStream(context.Background(), a)

	last := lastKind(evs, true)
	if last.Kind != "error" || !strings.Contains(last.Data, "pas été exécuté") {
		t.Fatalf("attendu une erreur explicite, obtenu %+v", last)
	}
	for _, e := range evs {
		if e.Kind == "tool" || e.Kind == "done" {
			t.Errorf("événement inattendu : %+v", e)
		}
	}
	if n := len(ff.calls()); n != 0 {
		t.Errorf("l'exchange ne doit pas être appelé, %d appel(s)", n)
	}
	if n := len(srv.calls()); n != 1 {
		t.Errorf("aucune relance attendue, %d appels au modèle", n)
	}
}

func TestStream_MaxTokensTextOnly(t *testing.T) {
	srv := &fakeAnthropic{script: func(int, map[string]any) string {
		return sseResponse("max_tokens", sseBlock{text: "Analyse longue…"})
	}}
	evs := runStream(context.Background(), newTestAgent(t, srv, &fakeFetcher{}))
	if got := lastKind(evs, true); got.Kind != "done" {
		t.Fatalf("attendu done, obtenu %+v", got)
	}
	var text strings.Builder
	for _, e := range evs {
		if e.Kind == "text" {
			text.WriteString(e.Data)
		}
	}
	if !strings.Contains(text.String(), "tronquée") {
		t.Errorf("mention de troncature absente : %q", text.String())
	}
}

func TestStream_MaxTurnsAsksForSynthesis(t *testing.T) {
	srv := &fakeAnthropic{script: func(_ int, body map[string]any) string {
		if tc, ok := body["tool_choice"].(map[string]any); ok && tc["type"] == "none" {
			return sseResponse("end_turn", sseBlock{text: "Synthèse : rien de concluant."})
		}
		return sseResponse("tool_use", sseBlock{toolName: "list_strategies", toolJSON: "{}"})
	}}
	evs := runStream(context.Background(), newTestAgent(t, srv, &fakeFetcher{}))

	calls := srv.calls()
	if len(calls) != maxTurns+1 {
		t.Fatalf("attendu %d appels (maxTurns + synthèse), obtenu %d", maxTurns+1, len(calls))
	}
	for i, c := range calls[:maxTurns] {
		if _, ok := c["tool_choice"]; ok {
			t.Errorf("appel %d : tool_choice inattendu", i)
		}
	}
	final := calls[maxTurns]
	if _, ok := final["tools"]; !ok {
		t.Error("l'appel de synthèse doit garder les définitions d'outils (historique avec tool_use)")
	}
	msgs, _ := json.Marshal(final["messages"])
	if !strings.Contains(string(msgs), "rédige maintenant ta synthèse") {
		t.Error("consigne de synthèse absente du dernier appel")
	}
	if got := lastKind(evs, true); got.Kind != "done" {
		t.Fatalf("attendu done après la synthèse, obtenu %+v", got)
	}
	for _, e := range evs {
		if e.Kind == "error" {
			t.Errorf("erreur inattendue : %+v", e)
		}
	}
}

func TestStream_CancelledBeforeStart(t *testing.T) {
	srv := &fakeAnthropic{script: func(int, map[string]any) string { return sseResponse("end_turn", sseBlock{text: "x"}) }}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	evs := runStream(ctx, newTestAgent(t, srv, &fakeFetcher{}))
	if n := len(srv.calls()); n != 0 {
		t.Errorf("aucun appel au modèle attendu, %d", n)
	}
	if got := strings.Join(kinds(evs), ","); got != "usage" {
		t.Errorf("événements : %s", got)
	}
}

// --- Outils -----------------------------------------------------------------

func TestSyncCandles_Budget(t *testing.T) {
	ff := &fakeFetcher{}
	a := newTestAgent(t, nil, ff)
	st := &requestState{}
	ctx := context.Background()

	// 1000 + 900 : sous le plafond de bougies.
	for _, lim := range []int{1000, 900} {
		if out, isErr := a.toolSyncCandles(ctx, st, fmt.Sprintf(`{"timeframe":"1h","limit":%d}`, lim)); isErr {
			t.Fatalf("sync %d : %s", lim, out)
		}
	}
	// 3e appel : ramené aux 100 bougies restantes.
	out, isErr := a.toolSyncCandles(ctx, st, `{"timeframe":"1h","limit":500}`)
	if isErr || !strings.Contains(out, "limit_reduced") {
		t.Fatalf("3e appel : attendu une demande réduite, obtenu %s", out)
	}
	// Plafond de bougies épuisé : refus sans appel réseau.
	out, isErr = a.toolSyncCandles(ctx, st, `{"timeframe":"15m"}`)
	if !isErr || !strings.Contains(out, "limite de synchro atteinte") {
		t.Fatalf("4e appel : attendu un refus, obtenu %s", out)
	}
	if got := ff.calls(); fmt.Sprint(got) != "[1000 900 100]" {
		t.Errorf("limites transmises à l'exchange : %v", got)
	}
}

func TestSyncCandles_CallLimit(t *testing.T) {
	ff := &fakeFetcher{}
	a := newTestAgent(t, nil, ff)
	st := &requestState{}
	for i := range maxSyncCalls {
		if out, isErr := a.toolSyncCandles(context.Background(), st, `{"timeframe":"1h","limit":10}`); isErr {
			t.Fatalf("appel %d : %s", i, out)
		}
	}
	out, isErr := a.toolSyncCandles(context.Background(), st, `{"timeframe":"1h","limit":10}`)
	if !isErr || !strings.Contains(out, "limite de synchro atteinte") {
		t.Fatalf("attendu un refus au-delà de %d appels, obtenu %s", maxSyncCalls, out)
	}
	if n := len(ff.calls()); n != maxSyncCalls {
		t.Errorf("attendu %d appels à l'exchange, obtenu %d", maxSyncCalls, n)
	}
}

func TestSyncCandles_StopsOnCancel(t *testing.T) {
	ff := &fakeFetcher{block: make(chan struct{})}
	defer close(ff.block)
	a := newTestAgent(t, nil, ff)
	ctx, cancel := context.WithCancel(context.Background())

	done := make(chan string, 1)
	go func() {
		out, _ := a.toolSyncCandles(ctx, &requestState{}, `{"timeframe":"1h","limit":50}`)
		done <- out
	}()
	// Attendre que le fetch soit en vol, puis simuler la déconnexion du client.
	for len(ff.calls()) == 0 {
		time.Sleep(time.Millisecond)
	}
	cancel()
	select {
	case out := <-done:
		if !strings.Contains(out, "annulée") {
			t.Errorf("attendu une annulation, obtenu %s", out)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("la synchro ne s'est pas interrompue à l'annulation")
	}
	if n, err := a.db.GetCandles("BTC/USDC", "1h", 10); err != nil || len(n) != 0 {
		t.Errorf("aucune bougie ne doit être écrite après annulation : %d (%v)", len(n), err)
	}
}

func TestDispatch_CancelledContext(t *testing.T) {
	ff := &fakeFetcher{}
	a := newTestAgent(t, nil, ff)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	for _, name := range []string{"sync_candles", "run_backtest", "sweep_backtest"} {
		out, isErr := a.dispatch(ctx, &requestState{}, name, `{"timeframe":"1h","strategy_id":1}`)
		if !isErr || !strings.Contains(out, "annulée") {
			t.Errorf("%s : attendu une annulation, obtenu %s", name, out)
		}
	}
	if n := len(ff.calls()); n != 0 {
		t.Errorf("l'exchange ne doit pas être appelé, %d appel(s)", n)
	}
}

func TestToolDefs_DispatchableAndClean(t *testing.T) {
	a := newTestAgent(t, nil, &fakeFetcher{})
	raw, _ := json.Marshal(toolDefs())
	if strings.Contains(string(raw), "%%") {
		t.Error("« %% » littéral dans une description d'outil (texte hors Sprintf)")
	}
	for _, td := range toolDefs() {
		name := td.OfTool.Name
		// Arguments invalides : chaque outil connu doit répondre autre chose
		// que « outil inconnu ».
		if out, _ := a.dispatch(context.Background(), &requestState{}, name, `invalide`); strings.Contains(out, "outil inconnu") {
			t.Errorf("outil déclaré mais non dispatché : %s", name)
		}
	}
}
