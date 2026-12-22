package bot

import (
	"bot/internal/algorithms"
	"bot/internal/api"
	"bot/internal/core/config"
	"bot/internal/core/database"
	"bot/internal/logger"
	"bot/internal/market"
	"bot/internal/notify"
	"bot/internal/scheduler"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// healthClient sert les pings « dead-man's switch » (timeout court, non bloquant).
var healthClient = &http.Client{Timeout: 10 * time.Second}

// errorAlertCooldown : délai minimum entre deux notifications d'erreur, pour
// éviter le spam quand une même erreur se répète à chaque tick.
const errorAlertCooldown = 30 * time.Minute

// Erreurs que doit renvoyer une implémentation d'Exchange (cf. scheduler.placeOrder).
var (
	ErrOrderRejected = scheduler.ErrOrderRejected
	ErrOrderNotFound = scheduler.ErrOrderNotFound
)

type Exchange interface {
	GetMarket(pair string) Market
	GetMarketsList() []Market
	FetchBalance() (map[string]Balance, error)
	// clientOrderID identifie l'ordre avant même que l'exchange lui donne un id. Une
	// erreur ErrOrderRejected établit que l'ordre n'existe pas ; avec toute autre erreur,
	// son sort est inconnu et se vérifie par FetchOrderByClientID.
	PlaceLimitBuyOrder(pair string, amount float64, price float64, clientOrderID string) (Order, error)
	PlaceLimitSellOrder(pair string, amount float64, price float64, clientOrderID string) (Order, error)
	FetchOrder(id string, symbol string) (Order, error)
	// FetchOrderByClientID renvoie ErrOrderNotFound si l'exchange ne connaît pas l'ordre.
	FetchOrderByClientID(clientOrderID string, symbol string) (Order, error)
	CancelOrder(id string, symbol string) (Order, error)
	GetPrice(pair string) (float64, error)
	FetchCandles(pair string, timeframe string, since *int64, limit int64) ([]Candle, error)
	FetchMyTrades(pair string, since *int64, until *int64, limit int64) ([]Trade, error)
	FetchTradesForOrder(id string, pair string) ([]Trade, error)
	FetchMakerFee(pair string) (float64, error)
}

type Market struct {
	Symbol     string
	BaseAsset  string
	BaseId     string
	QuoteAsset string
	QuoteId    string
	Precision  struct {
		Price          float64
		PriceDecimals  int
		Amount         float64
		AmountDecimals int
	}
	// MakerFee : taux de frais maker du compte (fraction : 0.0008 = 0,08 %).
	// Renseigné au démarrage du bot (cf. resolveMakerFee), nul ailleurs.
	MakerFee float64
	// MinAmount : plus petite quantité de base acceptée par ordre (0 = inconnue).
	MinAmount float64
}

type Balance struct {
	Free  float64
	Used  float64 // bloqué dans des ordres ouverts
	Total float64 // Free + Used
}

type Order struct {
	Id        *string
	Price     *float64
	Amount    *float64
	Filled    *float64 // quantité exécutée, brute de frais ; nil si inconnue
	Status    *string
	Timestamp *int64
}

type Trade struct {
	Id           *string
	Timestamp    *int64
	Symbol       *string
	OrderId      *string
	Type         *string
	Side         *string
	TakerOrMaker *string
	Price        *float64
	Amount       *float64
	Cost         *float64
	Fee          *float64
	FeeToken     *string
}

type Candle struct {
	Timestamp int64
	Open      float64
	High      float64
	Low       float64
	Close     float64
	Volume    float64
}

type Bot struct {
	Config            config.BotConfig
	db                *database.DB
	exchange          Exchange
	market            Market
	marketCollector   *market.MarketDataCollector
	Calculator        *market.Calculator
	algorithmRegistry *algorithms.AlgorithmRegistry
	// strategyScheduler est remplacé à chaque rechargement ; lifecycle sérialise ces
	// changements (démarrage, pause, reprise, rechargement).
	strategyScheduler atomic.Pointer[scheduler.StrategyScheduler]
	lifecycle         sync.Mutex
	// tradeGate sérialise les ordres ; partagé par les planificateurs successifs.
	tradeGate *scheduler.TradeGate
	done      chan bool
	// paused suspend tout nouvel ordre : achats (périodiques, cron, manuels) et ventes.
	// Les ordres déjà posés restent sur l'exchange ; leur surveillance et le suivi du
	// prix max continuent. Enregistré en base : la pause survit à un redémarrage.
	paused atomic.Bool
	// startedAt : heure de démarrage du bot ; lastCheck : horodatage (unix nanos)
	// du dernier price-check réussi. Servent au heartbeat affiché dans /status.
	startedAt time.Time
	lastCheck atomic.Int64
	// lastPatternCandleTs : timestamp (ms) de la dernière bougie 1h déjà évaluée par le
	// moniteur de retournement, pour ne notifier qu'une fois par bougie.
	lastPatternCandleTs atomic.Int64
	// État du throttling des alertes d'erreur (accédé uniquement depuis run()).
	lastAlertCount int64
	lastAlertAt    time.Time
	// notifier diffuse les événements (achat/vente rempli, pattern, erreurs) vers
	// les canaux configurés. Jamais nil : Nop par défaut, injecté par SetNotifier.
	notifier notify.Notifier
}

// SetNotifier branche le ou les canaux de notification. Appelé au démarrage du
// daemon ; sans appel, le bot ne notifie rien (utile pour les outils offline).
func (b *Bot) SetNotifier(n notify.Notifier) {
	if n != nil {
		b.notifier = n
	}
}

// emit diffuse un événement sans jamais interrompre le trading : un canal en
// échec est logué, rien de plus.
func (b *Bot) emit(e notify.Event) {
	e.At = time.Now()
	if err := b.notifier.Notify(e); err != nil {
		logger.Errorf("[%s] Échec de diffusion de la notification (%s) : %v",
			b.Config.ExchangeName, e.Kind, err)
	}
}

// alertOrder prévient qu'un ordre est au sort inconnu, puis de son issue. En tâche de
// fond : l'appelant tient le verrou des ordres, un canal lent ne doit pas le retenir.
func (b *Bot) alertOrder(title, text string) {
	go b.emit(notify.Event{
		Kind:  notify.KindOrderDoubt,
		Level: notify.LevelError,
		Title: title,
		Text:  text,
	})
}

func NewBot(config config.BotConfig, db *database.DB, exchange Exchange) (*Bot, error) {
	bot := &Bot{
		Config:   config,
		db:       db,
		exchange: exchange,
		done:     make(chan bool),
		notifier: notify.Nop(),
	}
	bot.tradeGate = scheduler.NewTradeGate(bot.paused.Load, bot.alertOrder)

	paused, err := db.IsPaused()
	if err != nil {
		// Démarrer sans savoir si une pause est en vigueur risquerait un achat.
		return nil, err
	}
	bot.paused.Store(paused)

	if err := bot.initializeMarketPrecision(); err != nil {
		return nil, err
	}

	// Initialize market data services with adapter
	exchangeAdapter := newBotExchangeAdapter(exchange)
	bot.marketCollector = market.NewMarketDataCollector(config.ExchangeName, config.Pair, db, exchangeAdapter)
	bot.Calculator = market.NewCalculator(db, bot.marketCollector)

	// Initialize algorithm registry
	bot.algorithmRegistry = algorithms.NewAlgorithmRegistry()
	logger.Infof("[%s] Algorithm registry initialized with %d algorithms", config.ExchangeName, len(bot.algorithmRegistry.List()))

	strategyScheduler, err := scheduler.NewStrategyScheduler(config.ExchangeName, config.Pair, db, &bot.market, bot.marketCollector, bot.Calculator, bot.algorithmRegistry, bot, bot.tradeGate)
	if err != nil {
		return nil, fmt.Errorf("failed to create strategy scheduler: %w", err)
	}
	bot.strategyScheduler.Store(strategyScheduler)
	logger.Infof("[%s] ✓ Initialized Strategy Scheduler with %d strategies", config.ExchangeName, len(strategyScheduler.List()))

	// Initial market data collection
	logger.Infof("[%s] Initializing market data collection...", config.ExchangeName)
	err = bot.marketCollector.CollectCandles(config.Pair, "4h", 200) // Collect initial historical data
	if err != nil {
		logger.Warnf("[%s] Failed to collect initial market data: %v", config.ExchangeName, err)
	} else {
		logger.Infof("[%s] Market data collection initialized successfully", config.ExchangeName)
	}

	return bot, nil
}

func (b *Bot) Cleanup() {
	if b.db != nil {
		logger.Infof("[%s] Close database connection...", b.Config.ExchangeName)
		_ = b.db.Close()
		b.db = nil
	}
}

func (b *Bot) ExchangeName() string {
	return b.Config.ExchangeName
}

func (b *Bot) initializeMarketPrecision() error {
	logger.Infof("[%s] Fetching market data...", b.Config.ExchangeName)
	b.market = b.exchange.GetMarket(b.Config.Pair)
	logger.Infof("[%s] Base Asset: %s, Quote Asset: %s", b.Config.ExchangeName, b.market.BaseAsset, b.market.QuoteAsset)
	logger.Infof("[%s] Market precision: price=%g, amount=%g", b.Config.ExchangeName, b.market.Precision.Price, b.market.Precision.Amount)
	b.market.MakerFee = b.resolveMakerFee()
	return nil
}

// defaultMakerFee : repli quand le tarif du compte est illisible. C'est le tarif
// OKX de base selon ccxt (0,10 %), volontairement pessimiste : mieux vaut une cible
// un peu trop haute que des cycles bouclés sous le coût des frais.
const defaultMakerFee = 0.001

// resolveMakerFee détermine le taux maker utilisé pour relever les cibles de vente :
// MAKER_FEE_PCT s'il est défini, sinon le tarif réel du compte lu sur l'exchange.
func (b *Bot) resolveMakerFee() float64 {
	if b.Config.MakerFee != nil {
		logger.Infof("[%s] Frais maker : %.3f%% (imposés par MAKER_FEE_PCT)", b.Config.ExchangeName, *b.Config.MakerFee*100)
		return *b.Config.MakerFee
	}
	fee, err := b.exchange.FetchMakerFee(b.Config.Pair)
	if err != nil {
		logger.Warnf("[%s] Lecture des frais maker du compte impossible (%v), repli sur %.3f%%",
			b.Config.ExchangeName, err, defaultMakerFee*100)
		return defaultMakerFee
	}
	if fee < 0 {
		fee = 0 // rebate maker (gros paliers VIP) : aucun surcoût à couvrir
	}
	logger.Infof("[%s] Frais maker du compte : %.3f%%", b.Config.ExchangeName, fee*100)
	return fee
}

func (b *Bot) Start(buyAtLaunch bool) error {
	logger.Infof("[%s] Starting bot...", b.Config.ExchangeName)

	b.startedAt = time.Now()
	if b.IsPaused() {
		logger.Warnf("[%s] ⏸ Démarrage en pause (décidée avant l'arrêt) : aucun achat ni vente avant la reprise", b.Config.ExchangeName)
	}
	b.handleOrderCheck()
	b.handlePriceCheck()
	b.executeBuyStrategies()
	b.ShowStatistics()

	// buyAtLaunch is now handled by the strategy scheduler
	logger.Debug("Starting cron-based strategy scheduler...")
	go b.run()
	return nil
}

func (b *Bot) Stop() {
	logger.Infof("[%s] Stopping bot...", b.Config.ExchangeName)
	close(b.done)
}

// Pause suspend tout nouvel ordre, achat comme vente, y compris après un redémarrage.
// Les ordres déjà posés restent sur l'exchange et continuent d'être suivis, comme le
// prix max des cycles.
//
// La pause prend effet même si elle ne peut pas être enregistrée ; l'erreur signale
// alors qu'elle ne survivrait pas à un redémarrage.
func (b *Bot) Pause() error {
	wasPaused := b.paused.Swap(true) // avant le verrou : effet immédiat

	b.lifecycle.Lock()
	defer b.lifecycle.Unlock()
	if err := b.db.SetPaused(true); err != nil {
		logger.Errorf("[%s] Pause active mais non enregistrée : %v", b.Config.ExchangeName, err)
		return fmt.Errorf("pause active, mais elle sera perdue au redémarrage : %w", err)
	}
	if wasPaused {
		return nil
	}

	logger.Infof("[%s] ⏸ Bot mis en pause (achats/ventes suspendus)", b.Config.ExchangeName)
	if err := b.strategyScheduler.Load().Stop(); err != nil {
		logger.Warnf("[%s] Échec de l'arrêt du scheduler lors de la pause : %v", b.Config.ExchangeName, err)
	}
	return nil
}

// Resume relance le bot après une pause : recharge et redémarre le scheduler cron
// (équivalent à un reload des stratégies) et réactive achats/ventes périodiques. Si la
// levée de la pause ne peut pas être enregistrée, le bot reste en pause.
func (b *Bot) Resume() error {
	b.lifecycle.Lock()
	defer b.lifecycle.Unlock()
	if !b.paused.Load() {
		return nil // n'était pas en pause
	}
	if err := b.db.SetPaused(false); err != nil {
		logger.Errorf("[%s] Reprise refusée : %v", b.Config.ExchangeName, err)
		return fmt.Errorf("le bot reste en pause : %w", err)
	}
	b.paused.Store(false)

	logger.Infof("[%s] ▶️ Reprise du bot", b.Config.ExchangeName)
	return b.reloadStrategies()
}

// IsPaused indique si le bot est actuellement en pause.
func (b *Bot) IsPaused() bool {
	return b.paused.Load()
}

// ForceBuy déclenche un achat MANUEL immédiat sur la première stratégie activée
// supportant l'achat forcé (cf. algorithms.ForceBuyer). Il court-circuite la condition
// d'entrée (RSI) et le cooldown périodique : c'est l'override opérateur du bouton
// Telegram « Acheter ». L'ordre reste un limite maker sous le marché (mêmes prix/taille
// que l'achat automatique) ; il peut donc rester en attente jusqu'à ce que le prix le
// touche. Comme l'ancre du cooldown est le dernier cycle, cet achat repousse aussi le
// prochain achat automatique. Retourne un résumé lisible pour Telegram.
//
// requestID identifie la demande de l'opérateur : la répéter ne rachète pas.
func (b *Bot) ForceBuy(requestID string) (string, error) {
	strategies, err := b.db.GetAllStrategies()
	if err != nil {
		return "", fmt.Errorf("lecture des stratégies : %w", err)
	}

	var target *database.Strategy
	for i := range strategies {
		if strategies[i].Enabled {
			target = &strategies[i]
			break
		}
	}
	if target == nil {
		return "", fmt.Errorf("aucune stratégie activée")
	}

	res, err := b.strategyScheduler.Load().GetStrategyManager().ExecuteForcedBuyStrategy(*target, requestID)
	if err != nil {
		return "", err
	}

	quote := b.market.QuoteAsset
	cost := res.Amount * res.LimitPrice
	title := "🛒 Achat manuel posé"
	if res.AlreadyDone {
		title = "ℹ️ Demande déjà exécutée, aucun nouvel achat. Rappel de l'ordre"
	}
	msg := fmt.Sprintf(
		"%s (%s)\nMontant : %s %s @ %s %s (≈ %.2f %s)\nCible de vente : %s %s",
		title, target.Name,
		b.market.FormatAmount(res.Amount), b.market.GetBaseAsset(),
		b.market.FormatPrice(res.LimitPrice), quote,
		cost, quote,
		b.market.FormatPrice(res.TargetPrice), quote,
	)
	logger.Infof("[%s] %s", b.Config.ExchangeName, msg)
	return msg, nil
}

// checkErrorAlerts envoie une notification Telegram quand de nouvelles erreurs
// sont apparues depuis la dernière alerte, au plus une fois par errorAlertCooldown.
// Capture toute la catégorie « process vivant mais dysfonctionnel » (ordre refusé,
// clé API invalide…) que le heartbeat/dead-man's switch ne détecte pas.
func (b *Bot) checkErrorAlerts() {
	msg, _, count := logger.LastError()
	if count == 0 || count == b.lastAlertCount {
		return // aucune erreur, ou aucune nouvelle depuis la dernière alerte
	}
	if !b.lastAlertAt.IsZero() && time.Since(b.lastAlertAt) < errorAlertCooldown {
		return // throttle : on réessaiera après le cooldown (lastAlertCount inchangé)
	}

	b.lastAlertCount = count
	b.lastAlertAt = time.Now()

	// Alerte courte : un résumé d'une ligne, le détail complet restant consultable
	// dans la vue status (inutile de le dupliquer).
	b.emit(notify.Event{
		Kind:  notify.KindError,
		Level: notify.LevelError,
		Title: fmt.Sprintf("Le bot rencontre des erreurs (%d)", count),
		Text:  firstLine(msg, 120),
		Fields: map[string]string{
			"count": strconv.FormatInt(count, 10),
		},
	})
}

// firstLine retourne la première ligne de s, tronquée à max runes (avec « … »).
func firstLine(s string, max int) string {
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		s = s[:i]
	}
	s = strings.TrimSpace(s)
	if r := []rune(s); len(r) > max {
		return string(r[:max]) + "…"
	}
	return s
}

// pingHealthcheck notifie le service « dead-man's switch » que le bot est vivant.
// No-op si HEALTHCHECK_URL n'est pas configurée. Non bloquant, erreurs ignorées
// (l'absence de ping est justement le signal d'alerte côté service distant).
func (b *Bot) pingHealthcheck() {
	url := b.Config.HealthcheckURL
	if url == "" {
		return
	}
	go func() {
		resp, err := healthClient.Get(url)
		if err != nil {
			logger.Debugf("[%s] Ping healthcheck échoué : %v", b.Config.ExchangeName, err)
			return
		}
		_ = resp.Body.Close()
	}()
}

func (b *Bot) run() {
	logger.Infof("[%s] Starting cron-based strategy scheduler...", b.Config.ExchangeName)

	// Start the strategy scheduler with real cron
	b.lifecycle.Lock()
	err := b.startScheduler()
	b.lifecycle.Unlock()
	if err != nil {
		logger.Fatalf("Failed to start strategy scheduler: %v", err)
		return
	}

	// Strategy scheduler manages buy signals, we handle ongoing position/order management
	checkTicker := time.NewTicker(b.Config.CheckInterval)
	defer checkTicker.Stop()

	logger.Infof("[%s] Cron scheduler active, strategies will execute according to their cron expressions", b.Config.ExchangeName)

	for {
		select {
		case <-b.done:
			logger.Infof("[%s] Bot stopping gracefully", b.Config.ExchangeName)
			// Stop the strategy scheduler
			b.lifecycle.Lock()
			defer b.lifecycle.Unlock()
			if err := b.strategyScheduler.Load().Stop(); err != nil {
				logger.Errorf("Failed to stop strategy scheduler: %v", err)
			}
			return
		case <-checkTicker.C:
			b.handlePriceCheck()     // Update position max prices + trailing stop
			b.executeBuyStrategies() // Achats périodiques (stratégies sans cron)
			b.handleOrderCheck()     // Check pending orders status
			b.handleStaleBuyOrders() // Annule les ordres d'achat en attente trop vieux
			b.checkReversalSignal()  // Notif Telegram si un creux (marteau/étoile 1h) se forme
			b.ShowStatistics()
			b.checkErrorAlerts() // Alerte Telegram throttlée si nouvelles erreurs
		}
	}
}

// All buy logic is now handled by the strategy scheduler
// No more demo methods or legacy buy signal handling needed

func (b *Bot) handlePriceCheck() {
	logger.Debug("Checking prices and positions...")

	currentPrice, err := b.exchange.GetPrice(b.Config.Pair)
	if err != nil {
		logger.Errorf("Failed to get current price: %v", err)
		return
	}

	currentPrice = b.roundToPrecision(currentPrice, b.market.Precision.Price)
	logger.Infof("[%s] Current price: %s", b.Config.ExchangeName, b.market.FormatPrice(currentPrice))

	// Price-check réussi (boucle vivante + exchange joignable) : on enregistre le
	// heartbeat et on ping le dead-man's switch. Un échec plus haut saute ces deux
	// étapes — c'est précisément ce qui déclenche l'alerte distante.
	b.lastCheck.Store(time.Now().UnixNano())
	b.pingHealthcheck()

	// Get all open positions (from all strategies)
	cycles, err := b.db.GetOpenCycles()
	if err != nil {
		logger.Errorf("Failed to get open cycles: %v", err)
		return
	}

	logger.Debugf("Updating max price for %d open cycles", len(cycles))
	for _, cycle := range cycles {
		// Update max price if current price is higher
		if currentPrice > cycle.MaxPrice {
			err := b.db.UpdateCycleMaxPrice(cycle.ID, currentPrice)
			if err != nil {
				logger.Errorf("Failed to update max price for cycle %d: %v", cycle.ID, err)
				continue
			}
			cycle.MaxPrice = currentPrice
			logger.Infof("[%s] Cycle %d updated MaxPrice → %s",
				b.Config.ExchangeName, cycle.ID, b.market.FormatPrice(cycle.MaxPrice))
		}
	}

	logger.Debug("Check for sell signals")
	b.executeSellStrategies(currentPrice)
}

func (b *Bot) executeSellStrategies(currentPrice float64) {
	if b.paused.Load() {
		logger.Debugf("[%s] En pause : ventes suspendues", b.Config.ExchangeName)
		return
	}

	logger.Debugf("[%s] Executing sell strategies for all strategies", b.Config.ExchangeName)

	strategies, err := b.db.GetAllStrategies()
	if err != nil {
		logger.Errorf("[%s] Failed to get enabled strategies for sell execution: %v", b.Config.ExchangeName, err)
		return
	}

	strategyManager := b.strategyScheduler.Load().GetStrategyManager()

	for _, strategy := range strategies {
		logger.Debugf("[%s] Checking sell signals for strategy: %s", b.Config.ExchangeName, strategy.Name)

		// Execute sell logic only
		err = strategyManager.ExecuteSellStrategy(strategy, currentPrice)
		if err != nil {
			logger.Errorf("[%s] Failed to execute sell strategy %s: %v", b.Config.ExchangeName, strategy.Name, err)
			continue
		}
	}
}

// executeBuyStrategies évalue les achats des stratégies en mode périodique
// (intervalle, sans cron) à chaque tick, en respectant un cooldown minimum entre
// deux achats. Tant que ShouldBuy est faux, on ré-évalue au tick suivant ; une
// fois un achat posé (cycle créé), on attend l'intervalle avant le prochain.
// Le mode cron reste piloté par le scheduler.
func (b *Bot) executeBuyStrategies() {
	if b.paused.Load() {
		logger.Debugf("[%s] En pause : achats périodiques suspendus", b.Config.ExchangeName)
		return
	}

	strategies, err := b.db.GetAllStrategies()
	if err != nil {
		logger.Errorf("[%s] Failed to get strategies for periodic buy: %v", b.Config.ExchangeName, err)
		return
	}

	strategyManager := b.strategyScheduler.Load().GetStrategyManager()

	for _, strategy := range strategies {
		// On ne gère ici que les stratégies périodiques activées.
		if !strategy.Enabled || strategy.BuyIntervalSeconds <= 0 || strings.TrimSpace(strategy.CronExpression) != "" {
			continue
		}

		// Le délai minimum entre deux achats est vérifié par ExecuteBuyStrategy.
		err := strategyManager.ExecuteBuyStrategy(strategy)
		if errors.Is(err, scheduler.ErrPaused) {
			return // pause décidée pendant ce tour
		}
		if err != nil {
			logger.Errorf("[%s] Failed to execute periodic buy strategy %s: %v", b.Config.ExchangeName, strategy.Name, err)
		}
	}
}

func (b *Bot) handleOrderCheck() {
	logger.Debug("Checking orders...")

	// Même en pause : on ne fait que relire les ordres dont le sort est inconnu.
	if err := b.strategyScheduler.Load().GetStrategyManager().ReconcileOrders(); err != nil {
		logger.Errorf("[%s] %v", b.Config.ExchangeName, err)
	}

	pendingOrders, err := b.db.GetPendingOrders()
	if err != nil {
		logger.Errorf("Failed to get pending orders: %v", err)
		return
	}

	for _, dbOrder := range pendingOrders {
		b.processOrder(dbOrder)
	}
}

// handleStaleBuyOrders annule automatiquement les ordres d'achat en attente plus
// vieux que le seuil défini par leur stratégie (max_buy_order_age_hours). 0 = désactivé.
func (b *Bot) handleStaleBuyOrders() {
	pendingOrders, err := b.db.GetPendingOrders()
	if err != nil {
		logger.Errorf("Failed to get pending orders for stale buy sweep: %v", err)
		return
	}

	for _, dbOrder := range pendingOrders {
		if dbOrder.Side != database.Buy || dbOrder.StrategyID == nil {
			continue
		}

		strategy, err := b.db.GetStrategy(*dbOrder.StrategyID)
		if err != nil {
			logger.Errorf("[%s] Balayage achats périmés : stratégie %d introuvable : %v", b.Config.ExchangeName, *dbOrder.StrategyID, err)
			continue
		}
		if strategy.MaxBuyOrderAgeHours <= 0 {
			continue
		}

		maxAge := time.Duration(strategy.MaxBuyOrderAgeHours) * time.Hour
		age := time.Since(dbOrder.CreatedAt)
		if age < maxAge {
			continue
		}

		logger.Infof("[%s] Ordre d'achat %s (stratégie %s) en attente depuis %s (> %s) : annulation automatique",
			b.Config.ExchangeName, dbOrder.ExternalID, strategy.Name, age.Round(time.Minute), maxAge)

		if _, err := b.exchange.CancelOrder(dbOrder.ExternalID, b.Config.Pair); err != nil {
			// L'ordre a pu se remplir entre-temps : le cancel échoue, handleOrderCheck
			// (tick courant ou suivant) traitera le remplissage. On ne force rien ici.
			logger.Errorf("[%s] Échec annulation ordre d'achat périmé %s : %v", b.Config.ExchangeName, dbOrder.ExternalID, err)
			continue
		}

		// Resynchronise depuis la vérité exchange : route vers handleCanceledOrder
		// (statut CANCELLED + notif Telegram) ou handleClosedOrder en cas de course
		// fill/cancel (l'ordre s'est rempli juste avant l'annulation).
		b.processOrder(dbOrder)
	}
}

func (b *Bot) processOrder(dbOrder database.Order) {
	order, err := b.exchange.FetchOrder(dbOrder.ExternalID, b.Config.Pair)
	if err != nil {
		logger.Errorf("Failed to fetch Order (ID=%v): %v", dbOrder.ExternalID, err)
		return
	}

	if order.Status != nil {
		switch *order.Status {
		case "closed":
			b.handleClosedOrder(dbOrder, order)
		case "canceled":
			b.handleCanceledOrder(dbOrder, order)
		case "open":
			// Removed automatic cancel logic - orders will remain active until filled or manually cancelled
			logger.Debugf("Order %v still open", dbOrder.ExternalID)
		default:
			logger.Warnf("Unsupported Order Status: %v", *order.Status)
		}
	} else {
		logger.Errorf("Order Status is not known")
	}
}

// orderFill : exécution réelle d'un ordre, reconstituée à partir de ses trades.
type orderFill struct {
	Gross  float64 // quantité exécutée, brute de frais
	Amount float64 // quantité de base détenue après l'ordre (nette des frais prélevés en base)
	Fees   float64 // frais totaux, convertis en devise de cotation
}

// computeFill agrège les trades d'un ordre. Les frais d'un achat OKX sont prélevés
// sur l'actif reçu (la base) : on retranche ces frais de la quantité achetée, sans
// quoi la vente porterait sur plus de BTC que le cycle n'en détient. Les frais sont
// aussi convertis en cotation (au prix du trade) pour le calcul du profit. Un frais
// dans une autre devise est ignoré et signalé dans unknown.
func computeFill(trades []Trade, side database.OrderSide, base, quote string) (fill orderFill, unknown []string) {
	var gross, baseFees float64
	for _, t := range trades {
		if t.Amount == nil || t.Price == nil {
			continue
		}
		gross += *t.Amount
		if t.Fee == nil || *t.Fee == 0 {
			continue
		}
		currency := ""
		if t.FeeToken != nil {
			currency = *t.FeeToken
		}
		switch currency {
		case base:
			baseFees += *t.Fee
			fill.Fees += *t.Fee * *t.Price
		case quote:
			fill.Fees += *t.Fee
		default:
			unknown = append(unknown, fmt.Sprintf("%g %s", *t.Fee, currency))
		}
	}
	fill.Gross, fill.Amount = gross, gross
	if side == database.Buy {
		fill.Amount = gross - baseFees
	}
	return fill, unknown
}

// readFill lit l'exécution réelle d'un ordre dans ses trades, seule source des frais.
// ok est faux tant qu'ils sont illisibles ou incomplets : l'ordre reste alors PENDING en
// base et sera retraité au prochain contrôle.
func (b *Bot) readFill(dbOrder database.Order, order Order) (fill orderFill, ok bool) {
	trades, err := b.exchange.FetchTradesForOrder(dbOrder.ExternalID, b.Config.Pair)
	if err != nil {
		logger.Errorf("[%s] Ordre %s exécuté mais trades illisibles (nouvel essai au prochain check) : %v",
			b.Config.ExchangeName, dbOrder.ExternalID, err)
		return fill, false
	}

	fill, unknown := computeFill(trades, dbOrder.Side, b.market.BaseAsset, b.market.QuoteAsset)
	missing := order.Filled != nil && fill.Gross < *order.Filled-b.market.Precision.Amount/2
	if len(trades) == 0 || missing {
		logger.Warnf("[%s] Ordre %s exécuté mais trades pas encore tous disponibles (nouvel essai au prochain check)",
			b.Config.ExchangeName, dbOrder.ExternalID)
		return fill, false
	}
	if len(unknown) > 0 {
		logger.Warnf("[%s] Ordre %s : frais dans une devise inattendue, non comptabilisés : %s",
			b.Config.ExchangeName, dbOrder.ExternalID, strings.Join(unknown, ", "))
	}
	return fill, true
}

func (b *Bot) handleClosedOrder(dbOrder database.Order, order Order) {
	if fill, ok := b.readFill(dbOrder, order); ok {
		b.recordFill(dbOrder, order, fill)
	}
}

// recordFill inscrit un ordre exécuté et le notifie.
func (b *Bot) recordFill(dbOrder database.Order, order Order, fill orderFill) {
	err := b.db.MarkOrderFilled(dbOrder.ExternalID, fill.Amount, fill.Fees)
	if err != nil {
		logger.Errorf("Failed to update order status in database: %v", err)
		return
	}
	logger.Infof("[%s] Ordre %s exécuté : quantité %s %s, frais %.4f %s",
		b.Config.ExchangeName, dbOrder.ExternalID,
		b.market.FormatAmount(fill.Amount), b.market.BaseAsset, fill.Fees, b.market.QuoteAsset)
	b.notifyFill(dbOrder, order, fill)
}

func (b *Bot) notifyFill(dbOrder database.Order, order Order, fill orderFill) {
	// Les notifications affichent la quantité réellement détenue
	order.Amount = &fill.Amount

	switch dbOrder.Side {
	case database.Buy:
		b.handleFilledBuyOrder(dbOrder, order)
	case database.Sell:
		b.handleFilledSellOrder(dbOrder, order)
	}
}

// handleCanceledOrder traite un ordre annulé, dont une part a pu s'exécuter avant.
func (b *Bot) handleCanceledOrder(dbOrder database.Order, order Order) {
	if order.Filled != nil && *order.Filled == 0 {
		b.markCanceled(dbOrder)
		return
	}
	fill, ok := b.readFill(dbOrder, order)
	if !ok {
		return
	}
	if dbOrder.Side == database.Buy {
		b.recordPartialBuy(dbOrder, order, fill)
	} else {
		b.recordPartialSell(dbOrder, order, fill)
	}
}

func (b *Bot) markCanceled(dbOrder database.Order) bool {
	if err := b.db.UpdateOrderStatus(dbOrder.ExternalID, database.Cancelled); err != nil {
		logger.Errorf("Failed to update order status in database: %v", err)
		return false
	}
	logger.Infof("[%s] Order %s Cancelled (cancelled manually on exchange)", b.Config.ExchangeName, dbOrder.ExternalID)
	return true
}

// recordPartialBuy : la part achetée devient une position normale, que le cycle
// revendra. Trop petite pour être revendue, elle reste sur le compte, hors cycle.
func (b *Bot) recordPartialBuy(dbOrder database.Order, order Order, fill orderFill) {
	if fill.Amount < b.market.MinAmount {
		if b.markCanceled(dbOrder) {
			b.emit(notify.Event{
				Kind:  notify.KindPartialFill,
				Level: notify.LevelInfo,
				Title: "Achat annulé, reliquat sur le compte",
				Text: fmt.Sprintf("%s %s achetés avant l'annulation, trop peu pour être revendus par le bot.",
					b.market.FormatAmount(fill.Amount), b.market.BaseAsset),
			})
		}
		return
	}
	logger.Infof("[%s] Achat %s annulé après exécution partielle : %s sur %s",
		b.Config.ExchangeName, dbOrder.ExternalID, b.market.FormatAmount(fill.Gross), b.market.FormatAmount(dbOrder.Amount))
	b.recordFill(dbOrder, order, fill)
}

// recordPartialSell : la part vendue termine le cycle, le reste repart dans un nouveau
// cycle identique. Un reste invendable est gardé, comme un profit conservé en base.
func (b *Bot) recordPartialSell(dbOrder database.Order, order Order, fill orderFill) {
	rest := dbOrder.Amount - fill.Gross
	if rest < max(b.market.MinAmount, b.market.Precision.Amount/2) {
		b.recordFill(dbOrder, order, fill)
		return
	}
	restCycleID, err := b.db.RecordPartialSell(dbOrder, fill.Amount, fill.Fees, fill.Gross/dbOrder.Amount)
	if err != nil {
		logger.Errorf("[%s] Vente partielle %s non enregistrée (nouvel essai au prochain check) : %v",
			b.Config.ExchangeName, dbOrder.ExternalID, err)
		return
	}
	logger.Infof("[%s] Vente %s annulée après exécution partielle : %s sur %s, le reste continue dans le cycle %d",
		b.Config.ExchangeName, dbOrder.ExternalID, b.market.FormatAmount(fill.Gross), b.market.FormatAmount(dbOrder.Amount), restCycleID)
	b.notifyFill(dbOrder, order, fill)
	b.emit(notify.Event{
		Kind:  notify.KindPartialFill,
		Level: notify.LevelInfo,
		Title: "Vente annulée en cours d'exécution",
		Text: fmt.Sprintf("%s %s restent à vendre, repris dans le cycle #%d.",
			b.market.FormatAmount(rest), b.market.BaseAsset, restCycleID),
	})
}

func (b *Bot) handleFilledBuyOrder(dbOrder database.Order, order Order) {
	dbCycle, err := b.db.GetCycleForBuyOrder(dbOrder.ID)
	if err != nil {
		logger.Errorf("Failed to get cycle from buy order %v: %v", dbOrder.ID, err)
		return
	}

	quantity := b.market.FormatAmount(*order.Amount)
	price := b.market.FormatPrice(*order.Price)
	value := fmt.Sprintf("%.2f", *order.Amount**order.Price)

	b.emit(notify.Event{
		Kind:  notify.KindBuyFilled,
		Level: notify.LevelInfo,
		Title: fmt.Sprintf("Achat rempli — cycle #%d", dbCycle.ID),
		Text: fmt.Sprintf("%s %s @ %s %s (≈ %s %s)",
			quantity, b.market.BaseAsset, price, b.market.QuoteAsset, value, b.market.QuoteAsset),
		Fields: map[string]string{
			"cycle_id": strconv.Itoa(dbCycle.ID),
			"order_id": *order.Id,
			"quantity": quantity,
			"base":     b.market.BaseAsset,
			"price":    price,
			"quote":    b.market.QuoteAsset,
			"value":    value,
		},
	})

	logger.Infof("[%s] Buy Order Filled: %s %s at %s %s (ID=%s)",
		b.Config.ExchangeName,
		b.market.FormatAmount(*order.Amount), b.market.BaseAsset, b.market.FormatPrice(*order.Price), b.market.QuoteAsset,
		*order.Id)

	// La cible du cycle n'est PAS recalculée ici : elle a été fixée par l'algorithme à
	// la pose de l'ordre (BuySignal.TargetPrice : ajustement de volatilité + frais),
	// exactement comme dans le backtest. Un ordre post-only s'exécute à son prix
	// limite, donc cette cible repose déjà sur le prix d'achat réel.
}

func (b *Bot) handleFilledSellOrder(dbOrder database.Order, order Order) {
	dbCycle, err := b.db.GetCycleForSellOrder(dbOrder.ID)
	if err != nil {
		logger.Errorf("Failed to get cycle from sell order %v: %v", dbOrder.ID, err)
		return
	}

	buyValue := dbCycle.BuyOrder.Price * dbCycle.BuyOrder.Amount
	win := *dbCycle.Profit
	winPercent := (win / buyValue) * 100

	quantity := b.market.FormatAmount(*order.Amount)
	price := b.market.FormatPrice(*order.Price)
	value := fmt.Sprintf("%.2f", *order.Amount**order.Price)
	profit := fmt.Sprintf("%.2f", win)
	profitPct := fmt.Sprintf("%+.1f", winPercent)

	fields := map[string]string{
		"cycle_id":   strconv.Itoa(dbCycle.ID),
		"order_id":   *order.Id,
		"quantity":   quantity,
		"base":       b.market.BaseAsset,
		"price":      price,
		"quote":      b.market.QuoteAsset,
		"value":      value,
		"profit":     profit,
		"profit_pct": profitPct,
	}
	text := fmt.Sprintf("Profit : %s %s (%s%%)", profit, b.market.QuoteAsset, profitPct)

	// Profit gardé en base (KeepProfitInBase) : seule la mise a été revendue
	if kept := dbCycle.BuyOrder.Amount - *order.Amount; kept >= b.market.Precision.Amount {
		fields["kept"] = b.market.FormatAmount(kept)
		text += fmt.Sprintf(", dont %s %s gardés", fields["kept"], b.market.BaseAsset)
	}

	b.emit(notify.Event{
		Kind:   notify.KindSellFilled,
		Level:  notify.LevelInfo,
		Title:  fmt.Sprintf("Vente remplie — cycle #%d", dbCycle.ID),
		Text:   text,
		Fields: fields,
	})

	logger.Infof("[%s] Sell Order Filled: %s %s at %s %s (ID=%s)",
		b.Config.ExchangeName,
		b.market.FormatAmount(*order.Amount), b.market.BaseAsset, b.market.FormatPrice(*order.Price), b.market.QuoteAsset,
		*order.Id)
}

func (b *Bot) ShowStatistics() {
	if stats, err := b.db.GetStats(); err == nil {
		logger.Infof("[%s] Profit[Average=%.2f, Total=%.2f] Cycles[Active=%d, Completed=%d, Count=%d] Orders[Pending=%d, Filled=%d, Cancelled=%d]",
			b.Config.ExchangeName,

			stats["average_profit"],
			stats["total_profit"],

			stats["active_cycles_count"],
			stats["completed_cycles_count"],
			stats["cycles_count"],

			stats["pending_orders"],
			stats["filled_orders"],
			stats["cancelled_orders"],
		)
	}
}

// startScheduler lance le planificateur cron, sauf en pause. lifecycle tenu.
func (b *Bot) startScheduler() error {
	if b.paused.Load() {
		return nil
	}
	return b.strategyScheduler.Load().Start()
}

// ReloadStrategies reloads all strategies from database. En pause, les stratégies sont
// relues mais le cron ne repart qu'à la reprise.
func (b *Bot) ReloadStrategies() error {
	b.lifecycle.Lock()
	defer b.lifecycle.Unlock()
	return b.reloadStrategies()
}

func (b *Bot) reloadStrategies() error {
	logger.Infof("[%s] Reloading strategies...", b.Config.ExchangeName)

	// Stop the current scheduler with timeout handling
	stopErr := b.strategyScheduler.Load().Stop()
	if stopErr != nil {
		logger.Warnf("Warning: Failed to stop strategy scheduler gracefully: %v", stopErr)
		// Continue anyway - we'll try to restart
	}

	// Create a new strategy scheduler instead of restarting the old one
	strategyScheduler, err := scheduler.NewStrategyScheduler(
		b.Config.ExchangeName,
		b.Config.Pair,
		b.db,
		&b.market,
		b.marketCollector,
		b.Calculator,
		b.algorithmRegistry,
		b,
		b.tradeGate)
	if err != nil {
		logger.Errorf("Failed to create new strategy scheduler: %v", err)
		return err
	}

	// Replace the old scheduler with the new one
	b.strategyScheduler.Store(strategyScheduler)

	// Start the new scheduler with fresh strategies from database
	err = b.startScheduler()
	if err != nil {
		logger.Errorf("Failed to start new strategy scheduler: %v", err)
		return err
	}

	logger.Infof("[%s] Strategies reloaded successfully", b.Config.ExchangeName)
	return nil
}

// CollectCandles collects candles using the market collector and returns count statistics
func (b *Bot) CollectCandles(pair, timeframe string, limit int) (int, int, error) {
	logger.Infof("[%s] Collecting candles for %s %s (limit: %d)", b.Config.ExchangeName, pair, timeframe, limit)

	// Get candles count before collection
	beforeCandles, err := b.db.GetCandles(pair, timeframe, 10000) // Get a large number to count
	if err != nil {
		logger.Warnf("Failed to get candles count before collection: %v", err)
	}
	beforeCount := len(beforeCandles)

	// Use the existing market collector
	err = b.marketCollector.CollectCandles(pair, timeframe, limit)
	if err != nil {
		return 0, 0, fmt.Errorf("failed to collect candles: %w", err)
	}

	// Get candles count after collection
	afterCandles, err := b.db.GetCandles(pair, timeframe, 10000) // Get a large number to count
	if err != nil {
		logger.Warnf("Failed to get candles count after collection: %v", err)
		// Return success with unknown saved count
		return limit, 0, nil
	}
	afterCount := len(afterCandles)

	fetched := limit                  // We requested this many
	saved := afterCount - beforeCount // This many were actually saved (new ones)

	logger.Infof("[%s] Collection completed: fetched %d, saved %d new candles for %s %s",
		b.Config.ExchangeName, fetched, saved, pair, timeframe)

	return fetched, saved, nil
}

func (b *Bot) roundToPrecision(value, precision float64) float64 {
	factor := 1 / precision
	return float64(int64(value*factor)) / factor
}

func (m *Market) FormatAmount(amount float64) string {
	return strconv.FormatFloat(amount, 'f', m.Precision.AmountDecimals, 64)
}

func (m *Market) FormatPrice(price float64) string {
	return strconv.FormatFloat(price, 'f', m.Precision.PriceDecimals, 64)
}

func (m *Market) GetBaseAsset() string {
	return m.BaseAsset
}

func (m *Market) GetQuoteAsset() string {
	return m.QuoteAsset
}

func (m *Market) GetMakerFee() float64 {
	return m.MakerFee
}

func (m *Market) GetMinAmount() float64 {
	return m.MinAmount
}

func (m *Market) GetPrecision() algorithms.MarketPrecision {
	return algorithms.MarketPrecision{
		Price:          m.Precision.Price,
		PriceDecimals:  m.Precision.PriceDecimals,
		Amount:         m.Precision.Amount,
		AmountDecimals: m.Precision.AmountDecimals,
	}
}

// ===============================
// EXCHANGE ADAPTER FOR MARKET DATA
// ===============================

// botExchangeAdapter adapts the bot's Exchange interface to work with market.Exchange
type botExchangeAdapter struct {
	exchange Exchange
}

func newBotExchangeAdapter(exchange Exchange) market.Exchange {
	return &botExchangeAdapter{exchange: exchange}
}

func (bea *botExchangeAdapter) FetchCandles(pair string, timeframe string, since *int64, limit int64) ([]market.BotCandle, error) {
	// Call the bot's exchange FetchCandles method
	botCandles, err := bea.exchange.FetchCandles(pair, timeframe, since, limit)
	if err != nil {
		return nil, err
	}

	// Convert bot.Candle to market.BotCandle
	marketCandles := make([]market.BotCandle, len(botCandles))
	for i, candle := range botCandles {
		marketCandles[i] = market.BotCandle{
			Timestamp: candle.Timestamp,
			Open:      candle.Open,
			High:      candle.High,
			Low:       candle.Low,
			Close:     candle.Close,
			Volume:    candle.Volume,
		}
	}

	return marketCandles, nil
}

func (bea *botExchangeAdapter) GetPrice(pair string) (float64, error) {
	return bea.exchange.GetPrice(pair)
}

// ===============================
// STRATEGY EXCHANGE IMPLEMENTATION FOR BOT
// ===============================

// Implement scheduler.StrategyExchange interface directly in Bot
func (b *Bot) FetchBalance() (map[string]scheduler.ExchangeBalance, error) {
	botBalance, err := b.exchange.FetchBalance()
	if err != nil {
		return nil, err
	}

	balance := make(map[string]scheduler.ExchangeBalance)
	for asset, bal := range botBalance {
		balance[asset] = scheduler.ExchangeBalance{Free: bal.Free}
	}

	return balance, nil
}

func (b *Bot) GetPrice(pair string) (float64, error) {
	return b.exchange.GetPrice(pair)
}

// FetchBalances implémente api.BotInterface : retourne les soldes non nuls (free/used/total),
// la devise de base, la devise de cotation et le prix courant de la paire configurée.
func (b *Bot) FetchBalances() (map[string]api.BalanceAmounts, string, string, float64, error) {
	rawBalances, err := b.exchange.FetchBalance()
	if err != nil {
		return nil, "", "", 0, fmt.Errorf("fetch balance: %w", err)
	}

	balances := make(map[string]api.BalanceAmounts)
	for asset, bal := range rawBalances {
		if bal.Total > 0 {
			balances[asset] = api.BalanceAmounts{Free: bal.Free, Used: bal.Used, Total: bal.Total}
		}
	}

	currentPrice, err := b.exchange.GetPrice(b.market.Symbol)
	if err != nil {
		// Prix non disponible : on retourne quand même les soldes
		logger.Warnf("[%s] Could not fetch price for portfolio valuation: %v", b.ExchangeName(), err)
		currentPrice = 0
	}

	return balances, b.market.BaseAsset, b.market.QuoteAsset, currentPrice, nil
}

func (b *Bot) PlaceLimitBuyOrder(pair string, amount float64, price float64, clientOrderID string) (scheduler.ExchangeOrder, error) {
	// Round according to market precision
	amount = b.roundToPrecision(amount, b.market.Precision.Amount)
	price = b.roundToPrecision(price, b.market.Precision.Price)

	botOrder, err := b.exchange.PlaceLimitBuyOrder(pair, amount, price, clientOrderID)
	if err != nil {
		return scheduler.ExchangeOrder{}, err
	}

	return toSchedulerOrder(botOrder), nil
}

func (b *Bot) PlaceLimitSellOrder(pair string, amount float64, price float64, clientOrderID string) (scheduler.ExchangeOrder, error) {
	// Round according to market precision
	amount = b.roundToPrecision(amount, b.market.Precision.Amount)
	price = b.roundToPrecision(price, b.market.Precision.Price)

	botOrder, err := b.exchange.PlaceLimitSellOrder(pair, amount, price, clientOrderID)
	if err != nil {
		return scheduler.ExchangeOrder{}, err
	}

	return toSchedulerOrder(botOrder), nil
}

// FetchOrderByClientID implémente scheduler.StrategyExchange.
func (b *Bot) FetchOrderByClientID(clientOrderID string, pair string) (scheduler.ExchangeOrder, error) {
	botOrder, err := b.exchange.FetchOrderByClientID(clientOrderID, pair)
	if err != nil {
		return scheduler.ExchangeOrder{}, err
	}
	return toSchedulerOrder(botOrder), nil
}

func toSchedulerOrder(o Order) scheduler.ExchangeOrder {
	return scheduler.ExchangeOrder{Id: o.Id, Price: o.Price, Amount: o.Amount, Status: o.Status}
}
