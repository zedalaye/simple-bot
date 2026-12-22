package bot

import (
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"testing"
	"time"

	"bot/internal/algorithms"
	"bot/internal/core/config"
	"bot/internal/core/database"
	"bot/internal/logger"
	"bot/internal/notify"
	"bot/internal/scheduler"
)

func TestMain(m *testing.M) {
	if err := logger.InitLogger("fatal", ""); err != nil {
		panic(err)
	}
	os.Exit(m.Run())
}

const testPair = "BTC/USDC"

// fakeExchange tient un carnet en mémoire. Les tests règlent ses pannes.
type fakeExchange struct {
	mu     sync.Mutex
	price  float64
	orders []*fakeOrder

	loseReply  bool // l'ordre est pris mais la réponse se perd
	loseOrder  bool // la requête se perd : l'ordre n'est pas pris
	reject     bool // l'exchange refuse l'ordre
	unreadable bool // la relecture d'un ordre échoue (réseau)
	lateTrades int  // nombre de trades pas encore publiés
	hidden     bool // l'ordre n'est pas encore visible en lecture
	onPrice    func()
}

type fakeOrder struct {
	id, clientID  string
	side          database.OrderSide
	amount, price float64
	status        string
	trades        []Trade
}

var errNetwork = errors.New("connection reset by peer")

func (e *fakeExchange) place(side database.OrderSide, amount, price float64, clientID string) (Order, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.reject {
		return Order{}, fmt.Errorf("%w : solde insuffisant", ErrOrderRejected)
	}
	if e.loseOrder {
		return Order{}, errNetwork
	}
	o := &fakeOrder{id: fmt.Sprintf("ex-%d", len(e.orders)+1), clientID: clientID,
		side: side, amount: amount, price: price, status: "open"}
	e.orders = append(e.orders, o)
	if e.loseReply {
		return Order{}, errNetwork
	}
	return o.toOrder(), nil
}

func (o *fakeOrder) toOrder() Order {
	id, amount, price, status := o.id, o.amount, o.price, o.status
	return Order{Id: &id, Amount: &amount, Price: &price, Status: &status, Filled: o.filled()}
}

func (o *fakeOrder) filled() *float64 {
	total := 0.0
	for _, t := range o.trades {
		total += *t.Amount
	}
	return &total
}

// fill exécute une part d'un ordre au taux de frais d'OKX : en base pour un achat, en
// cotation pour une vente.
func (e *fakeExchange) fill(i int, amount float64, status string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	o := e.orders[i]
	fee, token := amount*0.001, "BTC"
	if o.side == database.Sell {
		fee, token = amount*o.price*0.001, "USDC"
	}
	price := o.price
	o.trades = append(o.trades, Trade{Amount: &amount, Price: &price, Fee: &fee, FeeToken: &token})
	o.status = status
}

func (e *fakeExchange) count(side database.OrderSide) int {
	e.mu.Lock()
	defer e.mu.Unlock()
	n := 0
	for _, o := range e.orders {
		if o.side == side {
			n++
		}
	}
	return n
}

func (e *fakeExchange) PlaceLimitBuyOrder(_ string, amount, price float64, clientID string) (Order, error) {
	return e.place(database.Buy, amount, price, clientID)
}

func (e *fakeExchange) PlaceLimitSellOrder(_ string, amount, price float64, clientID string) (Order, error) {
	return e.place(database.Sell, amount, price, clientID)
}

func (e *fakeExchange) find(match func(*fakeOrder) bool) (*fakeOrder, error) {
	if e.unreadable {
		return nil, errNetwork
	}
	for _, o := range e.orders {
		if !e.hidden && match(o) {
			return o, nil
		}
	}
	return nil, fmt.Errorf("%w : 51603", ErrOrderNotFound)
}

func (e *fakeExchange) FetchOrder(id string, _ string) (Order, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	o, err := e.find(func(o *fakeOrder) bool { return o.id == id })
	if err != nil {
		return Order{}, err
	}
	return o.toOrder(), nil
}

func (e *fakeExchange) FetchOrderByClientID(clientID string, _ string) (Order, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	o, err := e.find(func(o *fakeOrder) bool { return o.clientID == clientID })
	if err != nil {
		return Order{}, err
	}
	return o.toOrder(), nil
}

func (e *fakeExchange) CancelOrder(id string, pair string) (Order, error) {
	e.mu.Lock()
	for _, o := range e.orders {
		if o.id == id {
			o.status = "canceled"
		}
	}
	e.mu.Unlock()
	return e.FetchOrder(id, pair)
}

func (e *fakeExchange) FetchTradesForOrder(id string, _ string) ([]Trade, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	o, err := e.find(func(o *fakeOrder) bool { return o.id == id })
	if err != nil {
		return nil, err
	}
	return o.trades[:max(0, len(o.trades)-e.lateTrades)], nil
}

func (e *fakeExchange) GetMarket(string) Market {
	m := Market{Symbol: testPair, BaseAsset: "BTC", QuoteAsset: "USDC"}
	m.Precision.Price, m.Precision.PriceDecimals = 0.1, 1
	m.Precision.Amount, m.Precision.AmountDecimals = 0.00000001, 8
	m.MinAmount = 0.00001
	return m
}

func (e *fakeExchange) GetMarketsList() []Market { return nil }
func (e *fakeExchange) FetchBalance() (map[string]Balance, error) {
	return map[string]Balance{"USDC": {Free: 10000}, "BTC": {Free: 1}}, nil
}
func (e *fakeExchange) GetPrice(string) (float64, error) {
	if e.onPrice != nil {
		e.onPrice()
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.price, nil
}
func (e *fakeExchange) FetchCandles(string, string, *int64, int64) ([]Candle, error) {
	return nil, nil
}
func (e *fakeExchange) FetchMyTrades(string, *int64, *int64, int64) ([]Trade, error) {
	return nil, nil
}
func (e *fakeExchange) FetchMakerFee(string) (float64, error) { return 0.001, nil }

// testAlgo achète toujours, et vend dès que la cible est atteinte.
type testAlgo struct{}

func (testAlgo) Name() string                           { return "test_algo" }
func (testAlgo) Description() string                    { return "" }
func (testAlgo) ValidateConfig(database.Strategy) error { return nil }
func (testAlgo) RequiredIndicators() []string           { return nil }
func (testAlgo) ShouldBuy(ctx algorithms.TradingContext, _ database.Strategy) (algorithms.BuySignal, error) {
	return algorithms.BuySignal{ShouldBuy: true, Amount: 0.001,
		LimitPrice: ctx.CurrentPrice - 10, TargetPrice: ctx.CurrentPrice * 1.02}, nil
}
func (a testAlgo) ForceBuySignal(ctx algorithms.TradingContext, st database.Strategy) (algorithms.BuySignal, error) {
	return a.ShouldBuy(ctx, st)
}
func (testAlgo) ShouldSell(ctx algorithms.TradingContext, c database.Cycle, _ database.Strategy) (algorithms.SellSignal, error) {
	return algorithms.SellSignal{ShouldSell: ctx.CurrentPrice >= c.TargetPrice, LimitPrice: ctx.CurrentPrice + 10}, nil
}

// alertLog retient les notifications émises.
type alertLog struct {
	mu     sync.Mutex
	events []notify.Event
}

func (a *alertLog) Notify(e notify.Event) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.events = append(a.events, e)
	return nil
}

func (a *alertLog) count(kind notify.Kind) int {
	a.mu.Lock()
	defer a.mu.Unlock()
	n := 0
	for _, e := range a.events {
		if e.Kind == kind {
			n++
		}
	}
	return n
}

type testBot struct {
	*Bot
	t      *testing.T
	ex     *fakeExchange
	path   string
	alerts *alertLog
}

// newTestBot : un bot complet sur base temporaire, avec une stratégie périodique qui
// achète à chaque contrôle (intervalle d'une seconde, sans plafond de cycles).
func newTestBot(t *testing.T) *testBot {
	t.Helper()
	path := filepath.Join(t.TempDir(), "bot.db")
	db, err := database.NewDB(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.CreateStrategyFromWeb("Test", "", "test_algo", "", 3600, true,
		100, 2.0, 0.1, 0.1, nil, nil, "4h", 12, 26, 9, "4h", 20, 2.0, "1h",
		nil, nil, "4h", false, nil, nil, "1d", false, nil, nil, nil, nil, 0, 0, false); err != nil {
		t.Fatal(err)
	}
	execSQL(t, path, `UPDATE strategies SET enabled = 0 WHERE name <> 'Test'`)
	return openTestBot(t, path, db, &fakeExchange{price: 100000})
}

func openTestBot(t *testing.T, path string, db *database.DB, ex *fakeExchange) *testBot {
	t.Helper()
	b, err := NewBot(config.BotConfig{ExchangeName: "okx", Pair: testPair, CheckInterval: time.Hour}, db, ex)
	if err != nil {
		t.Fatal(err)
	}
	b.algorithmRegistry.Register(testAlgo{})
	alerts := &alertLog{}
	b.SetNotifier(alerts)
	t.Cleanup(b.Cleanup)
	return &testBot{Bot: b, t: t, ex: ex, path: path, alerts: alerts}
}

// restart simule un arrêt brutal puis un redémarrage sur la même base et le même exchange.
func (tb *testBot) restart() *testBot {
	tb.t.Helper()
	tb.Cleanup()
	db, err := database.NewDB(tb.path)
	if err != nil {
		tb.t.Fatal(err)
	}
	return openTestBot(tb.t, tb.path, db, tb.ex)
}

// tick reproduit un tour de la boucle run().
func (tb *testBot) tick() {
	tb.handlePriceCheck()
	tb.executeBuyStrategies()
	tb.handleOrderCheck()
	tb.handleStaleBuyOrders()
}

// noCooldown autorise un achat à chaque contrôle.
func (tb *testBot) noCooldown() {
	execSQL(tb.t, tb.path, `UPDATE cycles SET created_at = datetime('now', '-2 days')`)
}

// agePastGrace vieillit les intentions au-delà du délai de grâce.
func (tb *testBot) agePastGrace() {
	execSQL(tb.t, tb.path, `UPDATE order_intents SET created_at = datetime('now', '-10 minutes')`)
}

func (tb *testBot) cycles() []database.CycleEnhanced {
	tb.t.Helper()
	cycles, err := tb.db.GetAllCycles()
	if err != nil {
		tb.t.Fatal(err)
	}
	return cycles
}

func (tb *testBot) wantOrders(side database.OrderSide, want int) {
	tb.t.Helper()
	if got := tb.ex.count(side); got != want {
		tb.t.Fatalf("%d ordre(s) %s sur l'exchange, %d attendu(s)", got, side, want)
	}
}

// openPosition pose et remplit un achat : un cycle prêt à être vendu.
func (tb *testBot) openPosition() {
	tb.t.Helper()
	tb.executeBuyStrategies()
	i := len(tb.ex.orders) - 1
	tb.ex.fill(i, tb.ex.orders[i].amount, "closed")
	tb.handleOrderCheck()
	if c := tb.cycles()[0]; c.Status != database.Open {
		tb.t.Fatalf("cycle %s, Open attendu", c.Status)
	}
}

func execSQL(t *testing.T, path, query string) {
	t.Helper()
	conn, err := sql.Open("sqlite3", path)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if _, err := conn.Exec(query); err != nil {
		t.Fatalf("%s : %v", query, err)
	}
}

func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for range 200 {
		if ok() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("jamais observé : %s", what)
}

func (tb *testBot) manager() *scheduler.StrategyManager {
	return tb.strategyScheduler.Load().GetStrategyManager()
}

func (tb *testBot) scheduledJobs() int { return len(tb.strategyScheduler.Load().List()) }

func itoa(i int) string { return strconv.Itoa(i) }
