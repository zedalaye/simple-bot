package bot

import (
	"strings"
	"sync"
	"testing"
	"time"

	"bot/internal/core/database"
)

const (
	requestA = "web-0123456789abcdef"
	requestB = "web-fedcba9876543210"
)

// Double clic, réponse perdue, redémarrage : une demande ne donne qu'un achat.
func TestManualBuyRequestRunsOnce(t *testing.T) {
	tb := newTestBot(t)
	for range 3 {
		if _, err := tb.ForceBuy(requestA); err != nil {
			t.Fatal(err)
		}
	}
	tb = tb.restart()
	_ = tb.Pause() // la réponse reste exacte même en pause
	msg, err := tb.ForceBuy(requestA)
	if err != nil || !strings.Contains(msg, "déjà exécutée") {
		t.Errorf("rejeu : %q, %v", msg, err)
	}
	tb.wantOrders(database.Buy, 1)

	_ = tb.Resume()
	if _, err := tb.ForceBuy(requestB); err != nil {
		t.Fatal(err)
	}
	tb.wantOrders(database.Buy, 2) // un autre achat voulu passe
}

func TestManualBuyInDoubtIsNotReplayed(t *testing.T) {
	tb := newTestBot(t)
	tb.ex.loseReply, tb.ex.unreadable = true, true
	for range 3 {
		if _, err := tb.ForceBuy(requestA); err == nil {
			t.Fatal("succès annoncé pour un ordre au sort inconnu")
		}
	}
	tb.ex.loseReply, tb.ex.unreadable = false, false
	if msg, err := tb.ForceBuy(requestA); err != nil || !strings.Contains(msg, "déjà exécutée") {
		t.Errorf("après vérification : %q, %v", msg, err)
	}
	tb.wantOrders(database.Buy, 1)
}

func TestRejectedManualBuyCanBeRetried(t *testing.T) {
	tb := newTestBot(t)
	tb.ex.reject = true
	if _, err := tb.ForceBuy(requestA); err == nil {
		t.Fatal("refus attendu")
	}
	tb.ex.reject = false
	if _, err := tb.ForceBuy(requestA); err != nil {
		t.Fatal(err)
	}
	tb.wantOrders(database.Buy, 1)
}

func TestManualBuyNeedsRequestID(t *testing.T) {
	tb := newTestBot(t)
	for _, id := range []string{"", "court", strings.Repeat("a", 65), "web 0123456789"} {
		if _, err := tb.ForceBuy(id); err == nil {
			t.Errorf("identifiant %q accepté", id)
		}
	}
	tb.wantOrders(database.Buy, 0)
}

// Contrôle périodique pendant qu'un achat manuel est en cours : il doit attendre, puis
// voir cet achat et respecter le délai entre achats.
func TestManualAndAutomaticBuysAreSerialized(t *testing.T) {
	tb := newTestBot(t)
	auto := make(chan struct{})
	var once sync.Once
	tb.ex.onPrice = func() {
		once.Do(func() {
			go func() { defer close(auto); tb.executeBuyStrategies() }()
			time.Sleep(50 * time.Millisecond)
		})
	}
	if _, err := tb.ForceBuy(requestA); err != nil {
		t.Fatal(err)
	}
	<-auto
	tb.wantOrders(database.Buy, 1)
}

// Un ordre rempli sans cycle (base d'une ancienne version) ne fait plus tomber le bot.
func TestFilledOrderWithoutCycleDoesNotCrash(t *testing.T) {
	for _, side := range []database.OrderSide{database.Buy, database.Sell} {
		tb := newTestBot(t)
		if _, err := tb.ex.place(side, 0.001, 100000, ""); err != nil {
			t.Fatal(err)
		}
		if _, err := tb.db.CreateOrder("ex-1", side, 0.001, 100000, 0, tb.strategy().ID); err != nil {
			t.Fatal(err)
		}
		tb.ex.fill(0, 0.001, "closed")
		tb.handleOrderCheck()
	}
}
