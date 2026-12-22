package bot

import (
	"testing"

	"bot/internal/core/database"
)

func (tb *testBot) strategy() database.Strategy {
	tb.t.Helper()
	all, err := tb.db.GetEnabledStrategies()
	if err != nil || len(all) != 1 {
		tb.t.Fatalf("stratégies : %v, %v", all, err)
	}
	return all[0]
}

// tryEveryBuy emprunte chacun des chemins par lesquels un achat peut partir.
func (tb *testBot) tryEveryBuy() {
	tb.tick()
	_ = tb.manager().ExecuteBuyStrategy(tb.strategy()) // ce que lance le cron
	_, _ = tb.ForceBuy(requestA)
}

func TestPauseSurvivesRestart(t *testing.T) {
	tb := newTestBot(t)
	if err := tb.Pause(); err != nil {
		t.Fatal(err)
	}
	tb = tb.restart()
	if !tb.IsPaused() {
		t.Fatal("pause perdue au redémarrage")
	}
	if err := tb.Start(false); err != nil {
		t.Fatal(err)
	}
	defer tb.Stop()
	tb.tryEveryBuy()
	tb.wantOrders(database.Buy, 0)

	if err := tb.Resume(); err != nil {
		t.Fatal(err)
	}
	tb.executeBuyStrategies()
	tb.wantOrders(database.Buy, 1)
}

func TestResumeSurvivesRestart(t *testing.T) {
	tb := newTestBot(t)
	_ = tb.Pause()
	if err := tb.Resume(); err != nil {
		t.Fatal(err)
	}
	if tb.restart().IsPaused() {
		t.Fatal("pause revenue après une reprise")
	}
}

// Modifier une stratégie pendant la pause relançait le cron, donc les achats.
func TestReloadDuringPauseBuysNothing(t *testing.T) {
	tb := newTestBot(t)
	execSQL(t, tb.path, `UPDATE strategies SET cron_expression = '0 9 * * *', buy_interval_seconds = 0 WHERE name = 'Test'`)
	_ = tb.Pause()
	if err := tb.ReloadStrategies(); err != nil {
		t.Fatal(err)
	}
	if n := tb.scheduledJobs(); n != 0 {
		t.Errorf("%d tâche(s) cron active(s) en pause", n)
	}
	tb.tryEveryBuy()
	tb.wantOrders(database.Buy, 0)

	if err := tb.Resume(); err != nil {
		t.Fatal(err)
	}
	if n := tb.scheduledJobs(); n != 1 {
		t.Errorf("%d tâche(s) cron après la reprise, 1 attendue", n)
	}
}

// Pause décidée pendant l'évaluation d'un achat : l'ordre ne part pas.
func TestPauseDuringEvaluation(t *testing.T) {
	tb := newTestBot(t)
	tb.ex.onPrice = func() { tb.paused.Store(true) }
	_ = tb.manager().ExecuteBuyStrategy(tb.strategy())
	tb.wantOrders(database.Buy, 0)
}

// Ventes en pause : aucune nouvelle, mais celle déjà posée reste suivie.
func TestPauseSuspendsNewSellsAndKeepsTracking(t *testing.T) {
	tb := newTestBot(t)
	tb.openPosition()
	tb.noCooldown()
	tb.openPosition()
	first := tb.cycles()[1].ID
	execSQL(t, tb.path, `UPDATE cycles SET target_price = 200000 WHERE id <> `+itoa(first))
	tb.ex.price = 103000
	tb.handlePriceCheck()
	tb.wantOrders(database.Sell, 1)

	_ = tb.Pause()
	execSQL(t, tb.path, `UPDATE cycles SET target_price = 102000`)
	tb.ex.price = 104000
	tb.ex.fill(2, tb.ex.orders[2].amount, "closed")
	tb.tick()
	tb.wantOrders(database.Sell, 1)
	for _, c := range tb.cycles() {
		if c.ID == first && c.Status != database.Completed {
			t.Errorf("vente déjà posée non suivie pendant la pause : %s", c.Status)
		}
		if c.ID != first && c.MaxPrice != 104000 {
			t.Errorf("prix max non suivi pendant la pause : %v", c.MaxPrice)
		}
	}
}

// Base inscriptible ou non, la pause prend effet ; la reprise, elle, exige l'écriture.
func TestPauseWithUnwritableDatabase(t *testing.T) {
	tb := newTestBot(t)
	const block = `CREATE TRIGGER full BEFORE INSERT ON bot_state BEGIN SELECT RAISE(ABORT, 'disque plein'); END`
	execSQL(t, tb.path, block)
	if err := tb.Pause(); err == nil || !tb.IsPaused() {
		t.Errorf("err=%v, en pause=%v : pause active et erreur signalée attendues", err, tb.IsPaused())
	}
	if err := tb.Resume(); err == nil || !tb.IsPaused() {
		t.Errorf("err=%v, en pause=%v : reprise refusée attendue", err, tb.IsPaused())
	}
}
