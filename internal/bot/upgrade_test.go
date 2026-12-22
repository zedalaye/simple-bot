package bot

import (
	"testing"

	"bot/internal/core/database"
)

// Premier démarrage après la mise à jour, sur une base de la version précédente avec un
// achat en attente, une position ouverte et une vente en cours : aucun ordre ne part, et
// tous restent suivis.
func TestFirstStartAfterUpgradePlacesNoOrder(t *testing.T) {
	tb := newTestBot(t)
	st := tb.strategy().ID
	cycle := func(ext string, filled bool) int {
		t.Helper()
		i := len(tb.ex.orders)
		if _, err := tb.ex.place(database.Buy, 0.001, 99000, ""); err != nil {
			t.Fatal(err)
		}
		tb.ex.orders[i].id = ext
		o, err := tb.db.CreateOrder(ext, database.Buy, 0.001, 99000, 0, st)
		if err != nil {
			t.Fatal(err)
		}
		c, err := tb.db.CreateCycle(o.ID, 105000)
		if err != nil {
			t.Fatal(err)
		}
		if filled {
			tb.ex.fill(i, 0.001, "closed")
			_ = tb.db.MarkOrderFilled(ext, 0.000999, 0.099)
		}
		return c.ID
	}
	cycle("en-attente", false)
	cycle("position", true)
	selling := cycle("en-vente", true)
	if _, err := tb.ex.place(database.Sell, 0.000999, 105000, ""); err != nil {
		t.Fatal(err)
	}
	tb.ex.orders[3].id = "vente"
	sell, err := tb.db.CreateOrder("vente", database.Sell, 0.000999, 105000, 0, st)
	if err != nil {
		t.Fatal(err)
	}
	_ = tb.db.UpdateCycleSellOrder(selling, sell.ID)

	// Retour au schéma 20, celui de la version précédente.
	execSQL(t, tb.path, `DROP TABLE order_intents; DROP TABLE bot_state; DELETE FROM migrations WHERE id > 20`)

	tb = tb.restart()
	if err := tb.Start(false); err != nil {
		t.Fatal(err)
	}
	defer tb.Stop()
	if tb.IsPaused() {
		t.Error("bot en pause après la mise à jour")
	}
	tb.wantOrders(database.Buy, 3)
	tb.wantOrders(database.Sell, 1)

	tb.ex.fill(0, 0.001, "closed")
	tb.ex.fill(3, 0.000999, "closed")
	tb.handleOrderCheck()
	got := map[string]database.CycleStatus{}
	for _, c := range tb.cycles() {
		got[c.BuyOrder.ExternalID] = c.Status
	}
	if got["en-attente"] != database.Open || got["position"] != database.Open || got["en-vente"] != database.Completed {
		t.Errorf("cycles après mise à jour : %v", got)
	}
}
