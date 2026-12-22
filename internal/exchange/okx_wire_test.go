package exchange

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"

	"bot/internal/bot"
	"bot/internal/logger"

	ccxt "github.com/ccxt/ccxt/go/v4"
)

func TestMain(m *testing.M) {
	if err := logger.InitLogger("fatal", ""); err != nil {
		panic(err)
	}
	os.Exit(m.Run())
}

// okxServer imite les quelques routes d'OKX utilisées pour poser et relire un ordre :
// ces tests vérifient ce que ccxt envoie réellement.
type okxServer struct {
	mu      sync.Mutex
	placed  []map[string]any // corps reçus par batch-orders
	fetched []string         // requêtes reçues par trade/order

	placeReply string // réponse à la pose ; "cut" coupe la connexion
	orderReply string // réponse à la relecture
}

const okxInstruments = `{"code":"0","msg":"","data":[{"instType":"SPOT","instId":"BTC-USDC",
	"baseCcy":"BTC","quoteCcy":"USDC","tickSz":"0.1","lotSz":"0.00000001","minSz":"0.00001",
	"state":"live","ctVal":"","lever":"","maxLmtSz":"9999","listTime":"1"}]}`

func (s *okxServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	reply := `{"code":"0","msg":"","data":[]}`
	switch {
	case strings.HasSuffix(r.URL.Path, "/public/instruments"):
		reply = okxInstruments
	case strings.HasSuffix(r.URL.Path, "/trade/batch-orders"):
		var orders []map[string]any
		body, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(body, &orders)
		s.placed = append(s.placed, orders...)
		if reply = s.placeReply; reply == "cut" {
			panic(http.ErrAbortHandler)
		}
	case strings.HasSuffix(r.URL.Path, "/trade/order"):
		s.fetched = append(s.fetched, r.URL.RawQuery)
		reply = s.orderReply
	}
	_, _ = io.WriteString(w, reply)
}

// received rend une copie des ordres et requêtes reçus : le serveur peut encore être en
// train de clore la dernière connexion.
func (s *okxServer) received() (placed []map[string]any, fetched []string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.placed), slices.Clone(s.fetched)
}

func TestMinimumAmountIsRead(t *testing.T) {
	if m := newOKXTestExchange(t, &okxServer{}).GetMarket("BTC/USDC"); m.MinAmount != 0.00001 {
		t.Errorf("quantité minimale %v, 0.00001 attendue", m.MinAmount)
	}
}

func newOKXTestExchange(t *testing.T, s *okxServer) *Exchange {
	t.Helper()
	withFastRetries(t)
	delays := placedOrderFetchDelays
	placedOrderFetchDelays = delays[:0]
	t.Cleanup(func() { placedOrderFetchDelays = delays })
	srv := httptest.NewServer(s)
	t.Cleanup(srv.Close)
	ex := ccxt.NewMyokx(map[string]any{
		"apiKey": "k", "secret": "s", "password": "p",
		"urls": map[string]any{"api": map[string]any{"rest": srv.URL}},
		"options": map[string]any{
			"defaultType":  "spot",
			"fetchMarkets": map[string]any{"types": []any{"spot"}},
		},
	})
	ex.LoadMarkets()
	return &Exchange{IExchange: ex, name: "okx"}
}

const clientID = "sb0123456789abcdef0123456789abcd"

// L'identifiant choisi avant l'envoi part bien vers OKX, à l'achat comme à la vente.
func TestClientOrderIDIsSentToOKX(t *testing.T) {
	s := &okxServer{placeReply: `{"code":"0","msg":"","data":[{"ordId":"42","clOrdId":"` + clientID + `","sCode":"0","sMsg":""}]}`}
	e := newOKXTestExchange(t, s)
	for _, place := range []func(string, float64, float64, string) (bot.Order, error){e.PlaceLimitBuyOrder, e.PlaceLimitSellOrder} {
		o, err := place("BTC/USDC", 0.001, 90000, clientID)
		if err != nil || *o.Id != "42" {
			t.Fatalf("pose : %+v, %v", o, err)
		}
	}
	placed, _ := s.received()
	if len(placed) != 2 {
		t.Fatalf("%d ordres reçus, 2 attendus", len(placed))
	}
	for _, o := range placed {
		if o["clOrdId"] != clientID || o["ordType"] != "post_only" {
			t.Errorf("ordre reçu par OKX : %v", o)
		}
	}
}

// L'ordre se relit par ce même identifiant, sans ordId.
func TestFetchOrderByClientIDOnTheWire(t *testing.T) {
	s := &okxServer{orderReply: `{"code":"0","msg":"","data":[{"instId":"BTC-USDC","instType":"SPOT","ordId":"42",
		"clOrdId":"` + clientID + `","px":"90000","sz":"0.001","accFillSz":"0.0004","state":"canceled","side":"buy",
		"ordType":"post_only","cTime":"1700000000000","uTime":"1700000000000"}]}`}
	e := newOKXTestExchange(t, s)
	o, err := e.FetchOrderByClientID(clientID, "BTC/USDC")
	if err != nil {
		t.Fatal(err)
	}
	if *o.Id != "42" || *o.Status != "canceled" || *o.Amount != 0.001 || *o.Filled != 0.0004 || *o.Price != 90000 {
		t.Errorf("ordre relu : %+v", o)
	}
	_, fetched := s.received()
	if q := fetched[0]; !strings.Contains(q, "clOrdId="+clientID) || strings.Contains(q, "ordId=&") || strings.Contains(q, "&ordId=") {
		t.Errorf("requête %q", q)
	}
}

// Seule une réponse « inconnu » d'OKX vaut absence ; seul un refus vaut non-pose.
func TestOrderErrorsAreClassified(t *testing.T) {
	refusal := func(code string) string {
		return `{"code":"1","msg":"All operations failed","data":[{"ordId":"","clOrdId":"` + clientID + `","sCode":"` + code + `","sMsg":"x"}]}`
	}
	for _, tc := range []struct {
		name, reply string
		rejected    bool
	}{
		{"solde insuffisant", refusal("51008"), true},
		{"montant trop petit", refusal("51020"), true},
		{"identifiant déjà utilisé", refusal("51016"), false},
		{"service indisponible", `{"code":"50001","msg":"Service temporarily unavailable","data":[]}`, false},
		{"délai dépassé", `{"code":"50004","msg":"Endpoint request timeout","data":[]}`, false},
		{"connexion coupée", "cut", false},
		{"réponse illisible", `<html>502</html>`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := &okxServer{placeReply: tc.reply}
			_, err := newOKXTestExchange(t, s).PlaceLimitBuyOrder("BTC/USDC", 0.001, 90000, clientID)
			if err == nil {
				t.Fatal("erreur attendue")
			}
			if got := errors.Is(err, bot.ErrOrderRejected); got != tc.rejected {
				t.Errorf("refus établi = %v, attendu %v (%v)", got, tc.rejected, err)
			}
			if placed, _ := s.received(); len(placed) != 1 {
				t.Errorf("%d envois, 1 attendu", len(placed))
			}
		})
	}

	s := &okxServer{orderReply: `{"code":"51603","msg":"Order does not exist","data":[]}`}
	e := newOKXTestExchange(t, s)
	if _, err := e.FetchOrderByClientID(clientID, "BTC/USDC"); !errors.Is(err, bot.ErrOrderNotFound) {
		t.Errorf("51603 : %v", err)
	}
	s = &okxServer{orderReply: `{"code":"50001","msg":"Service temporarily unavailable","data":[]}`}
	e = newOKXTestExchange(t, s)
	if _, err := e.FetchOrderByClientID(clientID, "BTC/USDC"); err == nil || errors.Is(err, bot.ErrOrderNotFound) {
		t.Errorf("panne prise pour une absence : %v", err)
	}
}
