package scheduler

import (
	"bot/internal/algorithms"

	"bot/internal/core/database"
	"bot/internal/logger"
	"bot/internal/market"
	"errors"
	"fmt"
	"strings"
	"time"
)

// StrategyExchange defines the interface needed for strategy execution
type StrategyExchange interface {
	FetchBalance() (map[string]ExchangeBalance, error)
	GetPrice(pair string) (float64, error)
	// clientOrderID est choisi avant l'envoi. Une erreur ErrOrderRejected établit que
	// l'ordre n'existe pas ; toute autre erreur laisse son sort inconnu.
	PlaceLimitBuyOrder(pair string, amount float64, price float64, clientOrderID string) (ExchangeOrder, error)
	PlaceLimitSellOrder(pair string, amount float64, price float64, clientOrderID string) (ExchangeOrder, error)
	// FetchOrderByClientID renvoie ErrOrderNotFound si l'exchange ne connaît pas l'ordre.
	FetchOrderByClientID(clientOrderID string, pair string) (ExchangeOrder, error)
}

// ExchangeBalance represents balance from exchange
type ExchangeBalance struct {
	Free float64
}

// ExchangeOrder represents an order from exchange
type ExchangeOrder struct {
	Id     *string
	Price  *float64
	Amount *float64
	Status *string
}

type StrategyMarket interface {
	FormatAmount(amount float64) string
	FormatPrice(price float64) string
	GetBaseAsset() string
	GetQuoteAsset() string
	GetPrecision() algorithms.MarketPrecision
	GetMakerFee() float64
	// GetMinAmount : plus petite quantité de base acceptée par ordre (0 = inconnue).
	GetMinAmount() float64
}

// StrategyManager orchestrates the execution of trading strategies
type StrategyManager struct {
	exchangeName      string
	pair              string
	db                *database.DB
	market            StrategyMarket
	marketCollector   *market.MarketDataCollector
	calculator        *market.Calculator
	algorithmRegistry *algorithms.AlgorithmRegistry
	exchange          StrategyExchange
	gate              *TradeGate
}

// NewStrategyManager creates a new strategy manager
func NewStrategyManager(exchangeName, pair string, db *database.DB, market StrategyMarket, marketCollector *market.MarketDataCollector, calculator *market.Calculator, algorithmRegistry *algorithms.AlgorithmRegistry, exchange StrategyExchange, gate *TradeGate) *StrategyManager {
	return &StrategyManager{
		exchangeName:      exchangeName,
		pair:              pair,
		db:                db,
		market:            market,
		marketCollector:   marketCollector,
		calculator:        calculator,
		algorithmRegistry: algorithmRegistry,
		exchange:          exchange,
		gate:              gate,
	}
}

// validateAndPrepareStrategy performs common validation and setup for strategy execution
func (sm *StrategyManager) validateAndPrepareStrategy(strategy database.Strategy) (algorithms.Algorithm,
	algorithms.TradingContext, error) {
	// Get the algorithm for this strategy
	algorithm, exists := sm.algorithmRegistry.Get(strategy.AlgorithmName)
	if !exists {
		return nil, algorithms.TradingContext{}, fmt.Errorf("algorithm %s not found for strategy %s", strategy.
			AlgorithmName, strategy.Name)
	}

	// Validate strategy configuration
	if err := algorithm.ValidateConfig(strategy); err != nil {
		return nil, algorithms.TradingContext{}, fmt.Errorf("invalid strategy configuration: %w", err)
	}

	// Create trading context
	tradingContext := algorithms.TradingContext{
		ExchangeName: sm.exchangeName,
		Pair:         sm.pair,
		CurrentPrice: 0,
		Calculator:   sm.calculator,
		Precision:    sm.market.GetPrecision(),
		MakerFee:     sm.market.GetMakerFee(),
	}

	return algorithm, tradingContext, nil
}

// ExecuteBuyStrategy évalue une stratégie et pose un achat si elle le demande.
func (sm *StrategyManager) ExecuteBuyStrategy(strategy database.Strategy) error {
	sm.gate.mu.Lock()
	defer sm.gate.mu.Unlock()
	if sm.gate.paused() {
		return ErrPaused
	}

	// En mode périodique, le délai entre achats se vérifie verrou tenu : un achat
	// manuel a pu passer juste avant.
	if err := sm.reconcile(); err != nil {
		return err
	}
	if wait, err := sm.cooldownLeft(strategy); err != nil {
		return err
	} else if wait > 0 {
		logger.Debugf("[%s] Strategy %s: cooldown actif, %s restant", sm.exchangeName, strategy.Name, wait.Round(time.Second))
		return nil
	}

	logger.Infof("[%s] Executing BUY strategy '%s' (%s)", sm.exchangeName, strategy.Name, strategy.AlgorithmName)

	// Common validation and setup
	algorithm, tradingContext, err := sm.validateAndPrepareStrategy(strategy)
	if err != nil {
		return err
	}

	// Check if strategy has reached max concurrent cycles (0 = illimité : pas de plafond)
	if strategy.MaxConcurrentCycles > 0 {
		activeCycles, err := sm.countActiveCyclesForStrategy(strategy.ID)
		if err != nil {
			return fmt.Errorf("failed to count active orders: %w", err)
		}

		if activeCycles >= strategy.MaxConcurrentCycles {
			logger.Infof("[%s] Strategy %s has reached max concurrent cycles (%d/%d), skipping buy execution",
				sm.exchangeName, strategy.Name, activeCycles, strategy.MaxConcurrentCycles)
			return nil
		}
	}

	// Get current market data
	currentPrice, err := sm.exchange.GetPrice(sm.pair)
	if err != nil {
		return fmt.Errorf("failed to get current price: %w", err)
	}
	tradingContext.CurrentPrice = currentPrice

	// Get balance
	balance, err := sm.exchange.FetchBalance()
	if err != nil {
		return fmt.Errorf("failed to fetch balance: %w", err)
	}

	// Check if algorithm wants to buy
	buySignal, err := algorithm.ShouldBuy(tradingContext, strategy)
	if err != nil {
		return fmt.Errorf("algorithm ShouldBuy failed: %w", err)
	}

	if buySignal.ShouldBuy {
		freeQuoteBalance := 0.0
		if quoteBalance, exists := balance[sm.market.GetQuoteAsset()]; exists {
			freeQuoteBalance = quoteBalance.Free
		}
		if freeQuoteBalance < strategy.QuoteAmount {
			logger.Warnf("[%s] Strategy %s: insufficient balance (%.2f < %.2f). Let exchange handle it",
				sm.exchangeName, strategy.Name, freeQuoteBalance, strategy.QuoteAmount)
		}

		// Execute buy order
		err = sm.executeBuyOrder(buySignal, strategy, "")
		if err != nil {
			return fmt.Errorf("failed to execute buy order: %w", err)
		}

		logger.Infof("[%s] Strategy %s: buy order executed successfully", sm.exchangeName, strategy.Name)
	} else {
		logger.Debugf("[%s] Strategy %s: no buy signal - %s", sm.exchangeName, strategy.Name, buySignal.Reason)
	}

	return nil
}

// ForcedBuyResult décrit l'ordre d'achat manuel posé, pour le retour à l'appelant
// (ex. message de confirmation Telegram).
type ForcedBuyResult struct {
	Amount      float64
	LimitPrice  float64
	TargetPrice float64
	Reason      string
	// AlreadyDone : cette demande avait déjà abouti, aucun nouvel ordre n'a été posé.
	AlreadyDone bool
}

// ExecuteForcedBuyStrategy pose un achat MANUEL : il réutilise la tarification de
// l'algorithme (prix limite maker, taille dynamique, cible dynamique) mais court-circuite
// la condition d'entrée (RSI, filtre de tendance) ET le cooldown périodique — ce dernier
// est géré côté bot et n'est donc jamais consulté ici. Le plafond de cycles concurrents
// n'est volontairement PAS appliqué : un achat manuel est un ordre explicite de l'opérateur.
// L'algorithme doit implémenter algorithms.ForceBuyer, sinon l'achat manuel est refusé.
//
// requestID identifie la demande : répétée (double clic, réponse perdue, redémarrage),
// elle ne donne lieu qu'à un seul achat.
func (sm *StrategyManager) ExecuteForcedBuyStrategy(strategy database.Strategy, requestID string) (ForcedBuyResult, error) {
	sm.gate.mu.Lock()
	defer sm.gate.mu.Unlock()
	if !ValidRequestID(requestID) {
		return ForcedBuyResult{}, errors.New("identifiant de demande d'achat absent ou invalide")
	}

	// La réconciliation d'abord : elle peut établir que cette demande a abouti.
	doubt := sm.reconcile()
	done, err := sm.db.GetPlacedRequest(requestID)
	switch {
	case err != nil:
		return ForcedBuyResult{}, err
	case done != nil:
		return ForcedBuyResult{Amount: done.Amount, LimitPrice: done.Price, TargetPrice: done.TargetPrice, AlreadyDone: true}, nil
	case doubt != nil:
		return ForcedBuyResult{}, doubt
	case sm.gate.paused():
		return ForcedBuyResult{}, ErrPaused
	}

	logger.Infof("[%s] Executing FORCED BUY strategy '%s' (%s)", sm.exchangeName, strategy.Name, strategy.AlgorithmName)

	algorithm, tradingContext, err := sm.validateAndPrepareStrategy(strategy)
	if err != nil {
		return ForcedBuyResult{}, err
	}

	forcer, ok := algorithm.(algorithms.ForceBuyer)
	if !ok {
		return ForcedBuyResult{}, fmt.Errorf("l'algorithme %s ne supporte pas l'achat manuel", strategy.AlgorithmName)
	}

	currentPrice, err := sm.exchange.GetPrice(sm.pair)
	if err != nil {
		return ForcedBuyResult{}, fmt.Errorf("failed to get current price: %w", err)
	}
	tradingContext.CurrentPrice = currentPrice

	buySignal, err := forcer.ForceBuySignal(tradingContext, strategy)
	if err != nil {
		return ForcedBuyResult{}, fmt.Errorf("force buy signal failed: %w", err)
	}
	if !buySignal.ShouldBuy {
		return ForcedBuyResult{}, fmt.Errorf("achat manuel impossible : %s", buySignal.Reason)
	}

	if err := sm.executeBuyOrder(buySignal, strategy, requestID); err != nil {
		return ForcedBuyResult{}, fmt.Errorf("failed to execute forced buy order: %w", err)
	}

	logger.Infof("[%s] Strategy %s: forced buy order executed successfully", sm.exchangeName, strategy.Name)
	return ForcedBuyResult{
		Amount:      buySignal.Amount,
		LimitPrice:  buySignal.LimitPrice,
		TargetPrice: buySignal.TargetPrice,
		Reason:      buySignal.Reason,
	}, nil
}

// ExecuteSellStrategy pose les ventes que la stratégie demande pour ses cycles ouverts.
func (sm *StrategyManager) ExecuteSellStrategy(strategy database.Strategy, currentPrice float64) error {
	sm.gate.mu.Lock()
	defer sm.gate.mu.Unlock()

	// Avant de lire les cycles : une vente retrouvée ici rend le sien non vendable.
	if err := sm.reconcile(); err != nil {
		return err
	}

	// Common validation and setup
	algorithm, tradingContext, err := sm.validateAndPrepareStrategy(strategy)
	if err != nil {
		return err
	}
	tradingContext.CurrentPrice = currentPrice

	logger.Infof("[%s] Executing SELL strategy '%s' (%s)", sm.exchangeName, strategy.Name, strategy.
		AlgorithmName)

	// Check sell signals for open positions
	err = sm.checkSellSignals(algorithm, tradingContext, strategy)
	if err != nil {
		logger.Errorf("Failed to check sell signals for strategy %s: %v", strategy.Name, err)
	}

	return nil
}

// executeBuyOrder executes a buy order from algorithm signal
func (sm *StrategyManager) executeBuyOrder(buySignal algorithms.BuySignal, strategy database.Strategy, requestID string) error {
	logger.Infof("[%s] Executing buy order for strategy %s: amount=%.4f, price=%.4f",
		sm.exchangeName, strategy.Name, buySignal.Amount, buySignal.LimitPrice)

	orderID, cycleID, err := sm.placeOrder(database.OrderIntent{
		Side:        database.Buy,
		StrategyID:  strategy.ID,
		Amount:      buySignal.Amount,
		Price:       buySignal.LimitPrice,
		TargetPrice: buySignal.TargetPrice,
		RequestID:   requestID,
	})
	if err != nil {
		return fmt.Errorf("failed to place buy order: %w", err)
	}

	logger.Infof("[%s] Buy order created: Order ID=%d, Cycle ID=%d, Strategy=%s",
		sm.exchangeName, orderID, cycleID, strategy.Name)

	return nil
}

func (sm *StrategyManager) executeSellOrder(sellSignal algorithms.SellSignal, cycle database.CycleEnhanced, strategy database.Strategy) error {
	// On revend la quantité réellement détenue (nette des frais d'achat prélevés en
	// base), arrondie au pas inférieur pour ne jamais dépasser le solde du cycle.
	precision := sm.market.GetPrecision()
	held := algorithms.RoundAmountDown(cycle.BuyOrder.Amount, precision)
	amount := held
	if strategy.KeepProfitInBase {
		// Ne récupérer que la mise : coût d'achat réel (quantité nette × prix + frais
		// d'achat convertis en cotation), frais de vente compris. Le reste est gardé.
		cost := cycle.BuyOrder.Price*cycle.BuyOrder.Amount + cycle.BuyOrder.Fees
		amount = algorithms.RecoverCostAmount(cost, sellSignal.LimitPrice, sm.market.GetMakerFee(), held, precision)
		logger.Infof("[%s] Strategy %s: cycle %d, profit gardé en base : vente de %s sur %s (garde %s)",
			sm.exchangeName, strategy.Name, cycle.ID,
			sm.market.FormatAmount(amount), sm.market.FormatAmount(held), sm.market.FormatAmount(held-amount))
	}

	// Un cycle issu d'un achat partiel peut être tout petit : l'exchange refuserait
	// l'ordre à chaque contrôle.
	if minAmount := sm.market.GetMinAmount(); amount < minAmount {
		if held < minAmount {
			logger.Warnf("[%s] Cycle %d : %s détenus, sous le minimum de vente de l'exchange (%s), vente impossible",
				sm.exchangeName, cycle.ID, sm.market.FormatAmount(held), sm.market.FormatAmount(minAmount))
			return nil
		}
		amount = minAmount
	}

	logger.Infof("[%s] Executing sell order for strategy %s: Cycle=%d, Amount=%s, Price=%.4f",
		sm.exchangeName, strategy.Name, cycle.ID, sm.market.FormatAmount(amount), sellSignal.LimitPrice)

	orderID, _, err := sm.placeOrder(database.OrderIntent{
		Side:       database.Sell,
		StrategyID: strategy.ID,
		CycleID:    cycle.ID,
		Amount:     amount,
		Price:      sellSignal.LimitPrice,
	})
	if err != nil {
		return fmt.Errorf("failed to place sell order: %w", err)
	}

	// Profit en valeur : la base éventuellement gardée est valorisée au prix de vente
	// (même convention que les stats, qui raisonnent sur la quantité achetée).
	expectedSellFees := sellSignal.LimitPrice * amount * sm.market.GetMakerFee()
	expectedProfit := (sellSignal.LimitPrice-cycle.BuyOrder.Price)*cycle.BuyOrder.Amount - cycle.BuyOrder.Fees - expectedSellFees

	logger.Infof("[%s] Sell order created: Order ID=%d, Cycle ID=%d, Strategy=%s, Expected profit=%.2f",
		sm.exchangeName,
		orderID, cycle.ID, strategy.Name,
		expectedProfit)

	return nil
}

// checkSellSignals checks if any positions should be sold
func (sm *StrategyManager) checkSellSignals(algorithm algorithms.Algorithm, ctx algorithms.TradingContext, strategy database.Strategy) error {
	openCycles, err := sm.getOpenCyclesForStrategy(strategy.ID)
	if err != nil {
		return fmt.Errorf("failed to get open cycles for strategy %d: %w", strategy.ID, err)
	}

	for _, cycle := range openCycles {
		sellSignal, err := algorithm.ShouldSell(ctx, cycle.Cycle, strategy)
		if err != nil {
			logger.Errorf("Algorithm ShouldSell failed for cycle %d: %v", cycle.ID, err)
			continue
		}

		if sellSignal.ShouldSell {
			logger.Infof("[%s] Strategy %s: sell signal for cycle %d - %s", sm.exchangeName, strategy.Name, cycle.ID, sellSignal.Reason)

			err = sm.executeSellOrder(sellSignal, cycle, strategy)
			if err != nil {
				logger.Errorf("Failed to execute sell order for cycle %d: %v", cycle.ID, err)
				if errors.Is(err, ErrOrderInDoubt) {
					return nil // plus aucun ordre avant vérification (déjà signalé)
				}
				continue
			}

			logger.Infof("[%s] Strategy %s: sell order executed successfully for cycle %d", sm.exchangeName, strategy.Name, cycle.ID)
		}
	}

	return nil
}

// cooldownLeft : temps à attendre avant le prochain achat d'une stratégie périodique
// (BuyIntervalSeconds, sans cron). Nul pour une stratégie cron.
func (sm *StrategyManager) cooldownLeft(strategy database.Strategy) (time.Duration, error) {
	if strategy.BuyIntervalSeconds <= 0 || strings.TrimSpace(strategy.CronExpression) != "" {
		return 0, nil
	}
	lastBuy, err := sm.db.GetLastBuyTime(strategy.ID)
	if err != nil || lastBuy == nil {
		return 0, err
	}
	return time.Duration(strategy.BuyIntervalSeconds)*time.Second - time.Since(*lastBuy), nil
}

// Helper methods
func (sm *StrategyManager) countActiveCyclesForStrategy(strategyID int) (int, error) {
	return sm.db.CountActiveCyclesForStrategy(strategyID)
}

func (sm *StrategyManager) getOpenCyclesForStrategy(strategyID int) ([]database.CycleEnhanced, error) {
	return sm.db.GetOpenCyclesForStrategy(strategyID)
}
