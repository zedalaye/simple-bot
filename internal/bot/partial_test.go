package bot

import (
	"math"
	"testing"

	"bot/internal/core/database"
)

func near(a, b float64) bool { return math.Abs(a-b) < 1e-9 }

func (tb *testBot) onlyCycle() database.CycleEnhanced {
	tb.t.Helper()
	cycles := tb.cycles()
	if len(cycles) != 1 {
		tb.t.Fatalf("%d cycles, 1 attendu", len(cycles))
	}
	return cycles[0]
}

// L'achat annulé après exécution partielle était oublié : les BTC achetés n'étaient
// jamais revendus.
func TestPartialBuyThenCancelBecomesAPosition(t *testing.T) {
	tb := newTestBot(t)
	tb.executeBuyStrategies()
	tb.ex.fill(0, 0.0003, "canceled")
	tb.ex.fill(0, 0.0001, "canceled")

	tb.ex.lateTrades = 1 // tous les trades ne sont pas encore publiés
	tb.handleOrderCheck()
	if s := tb.onlyCycle().BuyOrder.Status; s != database.Pending {
		t.Fatalf("achat %s sur des trades incomplets, PENDING attendu", s)
	}
	tb.ex.lateTrades = 0
	tb.handleOrderCheck()

	c := tb.onlyCycle()
	if c.Status != database.Open || !near(c.BuyOrder.Amount, 0.0004*0.999) || !near(c.BuyOrder.Fees, 0.0004*0.001*99990) {
		t.Fatalf("position : %s, %v BTC, frais %v", c.Status, c.BuyOrder.Amount, c.BuyOrder.Fees)
	}
	tb.ex.price = 103000
	tb.handlePriceCheck()
	tb.wantOrders(database.Sell, 1)
	if got := tb.ex.orders[1].amount; !near(got, 0.0004*0.999) {
		t.Errorf("vente de %v BTC", got)
	}
}

func TestCancelWithoutFillStaysCancelled(t *testing.T) {
	tb := newTestBot(t)
	tb.executeBuyStrategies()
	tb.ex.orders[0].status = "canceled"
	tb.handleOrderCheck()
	if c := tb.onlyCycle(); c.Status != database.CycleCancelled {
		t.Fatalf("cycle %s", c.Status)
	}
}

// Trop peu pour être revendu : pas de cycle fantôme, mais l'opérateur est prévenu.
func TestDustBuyIsReported(t *testing.T) {
	tb := newTestBot(t)
	tb.executeBuyStrategies()
	tb.ex.fill(0, 0.000004, "canceled")
	tb.handleOrderCheck()
	if c := tb.onlyCycle(); c.Status != database.CycleCancelled {
		t.Fatalf("cycle %s", c.Status)
	}
	if n := tb.alerts.count("partial_fill"); n != 1 {
		t.Errorf("%d notification(s), 1 attendue", n)
	}
}

// La vente annulée après exécution partielle repartait pour la quantité entière, donc
// au-delà de ce que le cycle détenait encore.
func TestPartialSellThenCancelSellsOnlyTheRest(t *testing.T) {
	tb := newTestBot(t)
	tb.openPosition()
	before := tb.onlyCycle()
	tb.ex.price = 103000
	tb.handlePriceCheck()
	order := tb.ex.orders[1]
	tb.ex.fill(1, order.amount/4, "canceled")
	tb.handleOrderCheck()

	var sold, rest database.CycleEnhanced
	for _, c := range tb.cycles() {
		if c.ID == before.ID {
			sold = c
		} else {
			rest = c
		}
	}
	if len(tb.cycles()) != 2 || sold.Status != database.Completed || rest.Status != database.Open {
		t.Fatalf("cycles : vendu %s, reste %s", sold.Status, rest.Status)
	}
	if !near(sold.BuyOrder.Amount, before.BuyOrder.Amount/4) || !near(sold.SellOrder.Amount, order.amount/4) {
		t.Errorf("part vendue : acheté %v, vendu %v", sold.BuyOrder.Amount, sold.SellOrder.Amount)
	}
	if !near(sold.BuyOrder.Amount+rest.BuyOrder.Amount, before.BuyOrder.Amount) ||
		!near(sold.BuyOrder.Fees+rest.BuyOrder.Fees, before.BuyOrder.Fees) {
		t.Errorf("la somme des parts diffère du cycle de départ")
	}
	if rest.BuyOrder.Price != before.BuyOrder.Price || rest.TargetPrice != before.TargetPrice ||
		rest.MaxPrice != 103000 || !rest.CreatedAt.Equal(before.CreatedAt) {
		t.Errorf("reste : %+v", rest)
	}

	tb.handlePriceCheck()
	tb.wantOrders(database.Sell, 2)
	if got := tb.ex.orders[2].amount; got > before.BuyOrder.Amount*3/4+1e-12 {
		t.Errorf("seconde vente de %v BTC, plus que le reste", got)
	}
	tb.tick()
	tb.wantOrders(database.Sell, 2)
	tb.wantOrders(database.Buy, 1)
}

// Échec d'écriture au milieu de la scission : rien n'est modifié, puis tout l'est.
func TestPartialSellIsAtomic(t *testing.T) {
	tb := newTestBot(t)
	tb.openPosition()
	before := tb.onlyCycle()
	tb.ex.price = 103000
	tb.handlePriceCheck()
	tb.ex.fill(1, tb.ex.orders[1].amount/4, "canceled")
	execSQL(t, tb.path, `CREATE TRIGGER full BEFORE INSERT ON cycles BEGIN SELECT RAISE(ABORT, 'disque plein'); END`)
	tb.tick()
	c := tb.onlyCycle()
	if c.SellOrder.Status != database.Pending || c.BuyOrder.Amount != before.BuyOrder.Amount {
		t.Fatalf("écriture partielle : %+v", c)
	}
	execSQL(t, tb.path, `DROP TRIGGER full`)
	tb.handleOrderCheck()
	if n := len(tb.cycles()); n != 2 {
		t.Fatalf("%d cycles, 2 attendus", n)
	}
	tb.wantOrders(database.Sell, 1)
}

// Reste invendable : le cycle se termine, le reste est gardé en base.
func TestPartialSellWithDustRestCompletes(t *testing.T) {
	tb := newTestBot(t)
	tb.openPosition()
	tb.ex.price = 103000
	tb.handlePriceCheck()
	tb.ex.fill(1, tb.ex.orders[1].amount-0.000005, "canceled")
	tb.tick()
	if c := tb.onlyCycle(); c.Status != database.Completed {
		t.Fatalf("cycle %s", c.Status)
	}
	tb.wantOrders(database.Sell, 1)
}
