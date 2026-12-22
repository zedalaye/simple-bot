package bot

import (
	"testing"

	"bot/internal/core/database"
	"bot/internal/notify"
)

// Réponse perdue après acceptation : sans identifiant choisi à l'avance, le bot
// rachetait à chaque contrôle.
func TestLostBuyReplyIsNeverReplayed(t *testing.T) {
	tb := newTestBot(t)
	tb.ex.loseReply = true
	tb.ex.unreadable = true
	for range 8 {
		tb.tick()
	}
	tb.wantOrders(database.Buy, 1)
	eventually(t, "une alerte", func() bool { return tb.alerts.count(notify.KindOrderDoubt) == 1 })

	tb.ex.loseReply, tb.ex.unreadable = false, false
	tb.handleOrderCheck()
	cycles := tb.cycles()
	if len(cycles) != 1 || cycles[0].BuyOrder.ExternalID != "ex-1" || cycles[0].TargetPrice != 102000 {
		t.Fatalf("ordre retrouvé mal enregistré : %+v", cycles)
	}
	tb.tick() // l'achat retrouvé compte pour le délai entre achats
	tb.wantOrders(database.Buy, 1)
	eventually(t, "l'annonce de l'issue", func() bool { return tb.alerts.count(notify.KindOrderDoubt) == 2 })
}

func TestLostSellReplyIsNeverReplayed(t *testing.T) {
	tb := newTestBot(t)
	tb.openPosition()
	tb.ex.price = 103000
	tb.ex.loseReply = true
	tb.ex.unreadable = true
	for range 8 {
		tb.tick()
	}
	tb.wantOrders(database.Sell, 1)

	tb.ex.loseReply, tb.ex.unreadable = false, false
	tb.tick()
	tb.wantOrders(database.Sell, 1)
	if c := tb.cycles()[0]; c.SellOrder == nil || c.SellOrder.ExternalID != "ex-2" {
		t.Fatalf("vente non rattachée à son cycle : %+v", c)
	}
}

// Base en lecture seule (disque plein…) : rien ne doit partir.
func TestUnwritableDatabaseSendsNothing(t *testing.T) {
	for _, table := range []string{"order_intents", "orders"} {
		t.Run(table, func(t *testing.T) {
			tb := newTestBot(t)
			execSQL(t, tb.path, `CREATE TRIGGER full BEFORE INSERT ON `+table+`
				BEGIN SELECT RAISE(ABORT, 'disque plein'); END`)
			for range 8 {
				tb.tick()
			}
			// Intention non écrite : aucun ordre. Ordre accepté mais non enregistré : un
			// seul, retrouvé dès que la base se rouvre.
			want := 0
			if table == "orders" {
				want = 1
			}
			tb.wantOrders(database.Buy, want)

			execSQL(t, tb.path, `DROP TRIGGER full`)
			tb.handleOrderCheck()
			if got := len(tb.cycles()); got != want {
				t.Fatalf("%d cycle(s), %d attendu(s)", got, want)
			}
		})
	}
}

// Ordre et cycle s'écrivent ensemble : pas d'ordre sans cycle.
func TestCycleFailureLeavesNoOrphanOrder(t *testing.T) {
	tb := newTestBot(t)
	execSQL(t, tb.path, `CREATE TRIGGER full BEFORE INSERT ON cycles
		BEGIN SELECT RAISE(ABORT, 'disque plein'); END`)
	for range 8 {
		tb.tick()
	}
	tb.wantOrders(database.Buy, 1)
	tb.ex.fill(0, 0.001, "closed")
	tb.tick() // un ordre rempli sans cycle faisait tomber le bot
	if orders, _ := tb.db.GetAllOrders(); len(orders) != 0 {
		t.Fatalf("ordre enregistré sans cycle : %+v", orders)
	}
	execSQL(t, tb.path, `DROP TRIGGER full`)
	tb.tick()
	if c := tb.cycles(); len(c) != 1 || c[0].Status != database.Open {
		t.Fatalf("achat rempli non repris : %+v", c)
	}
	tb.wantOrders(database.Buy, 1)
}

// Arrêt du bot entre l'envoi et l'enregistrement.
func TestCrashAfterSendIsReconciledAtRestart(t *testing.T) {
	tb := newTestBot(t)
	tb.ex.loseReply, tb.ex.unreadable = true, true
	tb.executeBuyStrategies()
	tb.ex.loseReply, tb.ex.unreadable = false, false

	tb = tb.restart()
	tb.handleOrderCheck() // premier contrôle de Start
	tb.executeBuyStrategies()
	tb.wantOrders(database.Buy, 1)
	if n := len(tb.cycles()); n != 1 {
		t.Fatalf("%d cycle(s), 1 attendu", n)
	}
}

func TestOrderNeverTakenIsAbandonedAfterGrace(t *testing.T) {
	tb := newTestBot(t)
	tb.ex.loseOrder = true
	tb.executeBuyStrategies()
	tb.ex.loseOrder = false

	tb.tick() // « inconnu » trop tôt ne prouve rien
	tb.wantOrders(database.Buy, 0)
	tb.agePastGrace()
	tb.tick()
	tb.wantOrders(database.Buy, 1)
	if n := len(tb.cycles()); n != 1 {
		t.Fatalf("%d cycle(s), 1 attendu", n)
	}
}

func TestRejectedOrderDoesNotBlock(t *testing.T) {
	tb := newTestBot(t)
	tb.ex.reject = true
	tb.executeBuyStrategies()
	tb.ex.reject = false
	tb.executeBuyStrategies()
	tb.wantOrders(database.Buy, 1)
	if n := tb.alerts.count(notify.KindOrderDoubt); n != 0 {
		t.Fatalf("%d alerte(s) pour un simple refus", n)
	}
}

// Un ordre en doute suspend TOUS les ordres, achats et ventes.
func TestDoubtBlocksEveryOrder(t *testing.T) {
	tb := newTestBot(t)
	tb.openPosition()
	tb.noCooldown()
	tb.ex.loseOrder, tb.ex.unreadable = true, true
	tb.executeBuyStrategies()
	tb.ex.loseOrder = false
	tb.ex.price = 103000
	tb.tick()
	tb.wantOrders(database.Buy, 1)
	tb.wantOrders(database.Sell, 0)
	if _, err := tb.ForceBuy(requestA); err == nil {
		t.Fatal("achat manuel accepté malgré un ordre en doute")
	}
}

func TestNormalCycleStillCompletes(t *testing.T) {
	tb := newTestBot(t)
	tb.openPosition()
	tb.ex.price = 103000
	tb.tick()
	tb.wantOrders(database.Sell, 1)
	tb.ex.fill(1, tb.ex.orders[1].amount, "closed")
	tb.tick()
	if c := tb.cycles()[0]; c.Status != database.Completed || *c.Profit <= 0 {
		t.Fatalf("cycle non terminé : %+v", c)
	}
	tb.wantOrders(database.Sell, 1)
}
