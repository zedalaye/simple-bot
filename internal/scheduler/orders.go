package scheduler

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"sync"
	"time"

	"bot/internal/core/database"
	"bot/internal/logger"
)

// Pose des ordres : un ordre accepté par l'exchange ne doit jamais être perdu, ni
// reposé parce qu'on ignore ce qu'il est devenu.
//
//  1. L'intention est écrite en base avec un identifiant choisi par nous. Sans cette
//     écriture, rien n'est envoyé.
//  2. L'ordre part avec cet identifiant.
//  3. Accepté : ordre, cycle et intention sont enregistrés en une transaction.
//     Refusé par l'exchange : l'intention est abandonnée.
//     Sort inconnu (réseau, arrêt, écriture en échec) : l'intention reste ouverte.
//  4. Tant qu'une intention est ouverte, aucun autre ordre ne part. Elle est relue par
//     son identifiant à chaque contrôle, jusqu'à ce que son sort soit établi.

var (
	// ErrPaused : le bot est en pause, aucun achat ne part.
	ErrPaused = errors.New("bot en pause, aucun achat possible")
	// ErrOrderRejected : l'exchange a refusé l'ordre, il n'existe pas.
	ErrOrderRejected = errors.New("ordre refusé par l'exchange")
	// ErrOrderNotFound : l'exchange ne connaît pas l'ordre demandé.
	ErrOrderNotFound = errors.New("ordre inconnu de l'exchange")
	// ErrOrderInDoubt : le sort d'un ordre envoyé n'est pas établi, les suivants attendent.
	ErrOrderInDoubt = errors.New("ordre au sort inconnu, aucun nouvel ordre d'ici sa vérification")
)

// notFoundGrace : âge à partir duquel « ordre inconnu » prouve que l'ordre n'a pas été
// pris. Plus tôt, il peut être en route ou pas encore visible en lecture. La marge
// couvre les nouveaux essais de pose et les 30 s au-delà desquelles OKX refuse une
// requête signée.
const notFoundGrace = 3 * time.Minute

// TradeGate sérialise toutes les décisions d'ordre d'un bot, qu'elles viennent du
// contrôle périodique, du cron ou d'un achat manuel. Il appartient au bot et survit au
// remplacement du planificateur lors d'un rechargement des stratégies.
type TradeGate struct {
	mu sync.Mutex
	// paused indique si l'opérateur a mis le bot en pause.
	paused func() bool
	// alert prévient l'opérateur. Appelé verrou tenu : ne doit pas bloquer.
	alert func(title, text string)
	// doubted : intentions déjà signalées, pour n'alerter qu'une fois par ordre.
	doubted map[int]bool
}

// NewTradeGate construit le verrou.
func NewTradeGate(paused func() bool, alert func(title, text string)) *TradeGate {
	return &TradeGate{paused: paused, alert: alert, doubted: make(map[int]bool)}
}

// NewClientOrderID génère un identifiant client accepté par OKX (32 caractères
// alphanumériques au plus), imprévisible et donc unique.
func NewClientOrderID() string {
	var b [14]byte
	_, _ = rand.Read(b[:]) // ne renvoie jamais d'erreur
	return "sb" + hex.EncodeToString(b[:])
}

var requestIDFormat = regexp.MustCompile(`^[A-Za-z0-9_-]{8,64}$`)

// ValidRequestID vérifie l'identifiant d'une demande d'achat manuel. L'appelant en
// choisit un par achat voulu et le répète tel quel s'il doit renvoyer sa demande.
func ValidRequestID(id string) bool { return requestIDFormat.MatchString(id) }

// ReconcileOrders établit le sort des ordres restés en doute. Ne pose aucun ordre.
func (sm *StrategyManager) ReconcileOrders() error {
	sm.gate.mu.Lock()
	defer sm.gate.mu.Unlock()
	return sm.reconcile()
}

// reconcile relit chaque intention ouverte par son identifiant client. Retourne
// ErrOrderInDoubt s'il en reste : l'appelant ne doit alors poser aucun ordre.
// Verrou tenu par l'appelant.
func (sm *StrategyManager) reconcile() error {
	intents, err := sm.db.GetOpenIntents()
	if err != nil {
		return fmt.Errorf("intentions d'ordre illisibles, aucun ordre posé : %w", err)
	}

	var pending []string
	for _, in := range intents {
		if err := sm.reconcileIntent(in); err != nil {
			sm.reportDoubt(in, err)
			pending = append(pending, in.ClientOrderID)
		}
	}
	if len(pending) > 0 {
		return fmt.Errorf("%w (%s)", ErrOrderInDoubt, strings.Join(pending, ", "))
	}
	return nil
}

func (sm *StrategyManager) reconcileIntent(in database.OrderIntent) error {
	order, err := sm.exchange.FetchOrderByClientID(in.ClientOrderID, in.Pair)
	switch {
	case err == nil:
		orderID, cycleID, err := sm.record(in, order)
		if err != nil {
			return err
		}
		logger.Infof("[%s] Ordre %s retrouvé sur l'exchange et enregistré (ordre #%d, cycle #%d)",
			sm.exchangeName, in.ClientOrderID, orderID, cycleID)
		sm.closeDoubt(in, fmt.Sprintf("Il avait bien été posé : enregistré (cycle #%d).", cycleID))
		return nil

	case errors.Is(err, ErrOrderNotFound):
		if age := time.Since(in.CreatedAt); age < notFoundGrace {
			return fmt.Errorf("pas encore visible sur l'exchange (envoyé il y a %s)", age.Round(time.Second))
		}
		if err := sm.db.AbandonIntent(in.ID, "inconnu de l'exchange"); err != nil {
			return err
		}
		logger.Warnf("[%s] Ordre %s inconnu de l'exchange : il n'a pas été pris, intention abandonnée",
			sm.exchangeName, in.ClientOrderID)
		sm.closeDoubt(in, "L'exchange ne l'a jamais pris : les ordres reprennent.")
		return nil
	}
	return err
}

// record inscrit un ordre accepté. L'exchange peut omettre prix ou quantité : on
// retombe alors sur ce qui avait été demandé.
func (sm *StrategyManager) record(in database.OrderIntent, order ExchangeOrder) (orderID, cycleID int, err error) {
	if order.Id == nil || *order.Id == "" {
		return 0, 0, errors.New("ordre renvoyé sans identifiant par l'exchange")
	}
	amount, price := in.Amount, in.Price
	if order.Amount != nil {
		amount = *order.Amount
	}
	if order.Price != nil {
		price = *order.Price
	}
	return sm.db.RecordPlacedOrder(in.ID, *order.Id, amount, price)
}

// placeOrder est le SEUL chemin par lequel un ordre part vers l'exchange. Verrou tenu
// par l'appelant.
func (sm *StrategyManager) placeOrder(in database.OrderIntent) (orderID, cycleID int, err error) {
	// Une intention ouverte depuis le début de ce contrôle (ordre précédent) bloque
	// aussi : elle sera relue au prochain contrôle.
	open, err := sm.db.GetOpenIntents()
	if err != nil {
		return 0, 0, fmt.Errorf("intentions d'ordre illisibles, aucun ordre posé : %w", err)
	}
	if len(open) > 0 {
		return 0, 0, fmt.Errorf("%w (%s)", ErrOrderInDoubt, open[0].ClientOrderID)
	}

	// Dernière vérification avant l'envoi : l'évaluation a pu durer.
	if in.Side == database.Buy && sm.gate.paused() {
		return 0, 0, ErrPaused
	}

	in.ClientOrderID = NewClientOrderID()
	in.Pair = sm.pair
	intent, err := sm.db.CreateOrderIntent(in)
	if err != nil {
		return 0, 0, fmt.Errorf("base non inscriptible, ordre non envoyé : %w", err)
	}

	place := sm.exchange.PlaceLimitBuyOrder
	if intent.Side == database.Sell {
		place = sm.exchange.PlaceLimitSellOrder
	}
	order, err := place(intent.Pair, intent.Amount, intent.Price, intent.ClientOrderID)
	if errors.Is(err, ErrOrderRejected) {
		if dbErr := sm.db.AbandonIntent(intent.ID, err.Error()); dbErr != nil {
			// Sans gravité : l'intention sera abandonnée à la prochaine relecture.
			logger.Errorf("[%s] %v", sm.exchangeName, dbErr)
		}
		return 0, 0, err
	}
	if err != nil {
		sm.reportDoubt(*intent, err)
		return 0, 0, fmt.Errorf("%w (%s) : %w", ErrOrderInDoubt, intent.ClientOrderID, err)
	}

	orderID, cycleID, err = sm.record(*intent, order)
	if err != nil {
		sm.reportDoubt(*intent, err)
		return 0, 0, fmt.Errorf("%w (%s) : accepté mais non enregistré : %w", ErrOrderInDoubt, intent.ClientOrderID, err)
	}
	return orderID, cycleID, nil
}

func sideLabel(side database.OrderSide) string {
	if side == database.Sell {
		return "vente"
	}
	return "achat"
}

// reportDoubt alerte l'opérateur, une seule fois par ordre.
func (sm *StrategyManager) reportDoubt(in database.OrderIntent, cause error) {
	logger.Errorf("[%s] Ordre (%s) %s au sort inconnu, ordres suspendus : %v",
		sm.exchangeName, sideLabel(in.Side), in.ClientOrderID, cause)
	if sm.gate.doubted[in.ID] {
		return
	}
	sm.gate.doubted[in.ID] = true
	sm.gate.alert("Ordre au sort inconnu, ordres suspendus",
		fmt.Sprintf("%s de %g à %g sur %s, identifiant client %s. Le bot vérifie à chaque contrôle et ne pose rien d'ici là.",
			sideLabel(in.Side), in.Amount, in.Price, in.Pair, in.ClientOrderID))
}

// closeDoubt annonce l'issue d'un ordre dont le doute avait été signalé.
func (sm *StrategyManager) closeDoubt(in database.OrderIntent, outcome string) {
	if !sm.gate.doubted[in.ID] {
		return
	}
	delete(sm.gate.doubted, in.ID)
	sm.gate.alert("Ordre vérifié ("+sideLabel(in.Side)+")", outcome+" Identifiant client "+in.ClientOrderID+".")
}
