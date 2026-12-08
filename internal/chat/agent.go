package chat

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"sync"

	"bot/internal/bot"
	"bot/internal/core/database"
	"bot/internal/exchange"

	"github.com/anthropics/anthropic-sdk-go"
)

// model : Opus 4.8, le modèle le plus capable pour le raisonnement analytique.
const model = anthropic.ModelClaudeOpus4_8

// maxTokens borne la sortie par tour du modèle. Confortable pour du texte
// d'analyse ; le streaming évite tout timeout HTTP.
const maxTokens = 8000

// maxTurns borne le nombre d'aller-retours avec le modèle sur une même requête
// utilisateur, pour éviter toute boucle d'outils runaway.
const maxTurns = 12

// Budget de synchro de bougies par échange (une question utilisateur et toute
// sa boucle d'outils) : nombre d'appels à sync_candles et nombre total de
// bougies demandées à l'exchange. Le navigateur renvoie l'historique en texte
// seul, sans les appels d'outils : le serveur ne connaît donc la conversation
// qu'à travers l'échange en cours, et c'est à ce niveau que s'applique le budget.
const (
	maxSyncCalls   = 4
	maxSyncCandles = 2000
)

// candleFetcher est la seule capacité exchange dont l'agent a besoin : lire des
// bougies publiques. Le restreindre à cette interface garantit qu'aucun autre
// appel exchange (et a fortiori aucun ordre) n'est atteignable depuis l'agent,
// et permet de le remplacer par un faux dans les tests.
type candleFetcher interface {
	FetchCandles(pair string, timeframe string, since *int64, limit int64) ([]bot.Candle, error)
}

// Agent encapsule tout ce dont un échange a besoin : le client Claude, la base
// de l'instance, la paire tradée et l'exchange (pour rafraîchir les bougies).
type Agent struct {
	client       anthropic.Client
	db           *database.DB
	pair         string
	exchangeName string

	mu sync.Mutex    // protège la construction paresseuse de l'exchange
	ex candleFetcher // client exchange, construit à la première synchro

	// newFetcher construit le client exchange ; nil = exchange réel
	// (exchange.NewExchange). Remplacé par un faux dans les tests.
	newFetcher func() (candleFetcher, error)
}

// Available indique si l'agent peut fonctionner (clé API présente). La WebUI
// s'en sert pour afficher la page chat ou un message d'aide à la configuration.
func Available() bool {
	return os.Getenv("ANTHROPIC_API_KEY") != ""
}

// NewAgent construit un agent. anthropic.NewClient() lit ANTHROPIC_API_KEY dans
// l'environnement (chargé depuis le .env de l'instance au démarrage).
func NewAgent(db *database.DB, exchangeName, pair string) *Agent {
	return &Agent{client: anthropic.NewClient(), db: db, pair: pair, exchangeName: exchangeName}
}

// getExchange construit le client exchange à la première demande (NewExchange
// fait un LoadMarkets réseau) puis le met en cache. STRICTEMENT lecture seule :
// seul FetchCandles est jamais appelé dessus par l'outil sync_candles ; aucun
// passage d'ordre n'est possible via l'agent.
func (a *Agent) getExchange() (candleFetcher, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.ex != nil {
		return a.ex, nil
	}
	build := a.newFetcher
	if build == nil {
		build = a.newExchange
	}
	ex, err := build()
	if err != nil {
		return nil, err
	}
	a.ex = ex
	return a.ex, nil
}

// newExchange construit le client exchange réel de l'instance.
func (a *Agent) newExchange() (candleFetcher, error) {
	ex := exchange.NewExchange(a.exchangeName)
	if ex == nil || ex.IExchange == nil {
		return nil, fmt.Errorf("exchange %q non disponible pour la synchro de bougies", a.exchangeName)
	}
	return ex, nil
}

// systemPrompt cadre le rôle de l'agent. On y injecte la paire de l'instance
// pour que le modèle raisonne dans le bon contexte.
func (a *Agent) systemPrompt() string {
	return fmt.Sprintf(`Tu es un assistant d'analyse quantitative intégré à un bot de trading crypto (paire %s).
Ton rôle : aider à comprendre et à améliorer les stratégies de trading de l'utilisateur.

Tu disposes d'outils pour interroger la base réelle du bot, rafraîchir les bougies
depuis l'exchange et lancer des backtests sur le vrai moteur de simulation. Règles :
- Ne propose JAMAIS un changement de paramètre sans l'avoir d'abord backtesté. Compare
  la variante à la configuration de base avec run_backtest et cite les chiffres.
- Commence par découvrir les stratégies (list_strategies) avant de raisonner.
- Les bougies en base peuvent DATER si le bot est éteint. Utilise sync_candles pour
  rafraîchir une timeframe depuis l'exchange (lecture seule) quand la fraîcheur compte :
  question sur les conditions récentes ou le prix actuel, ou pour inclure les toutes
  dernières bougies dans un backtest. Inutile de rafraîchir pour une analyse purement
  historique — n'appelle pas cet outil sans raison (il sollicite l'exchange).
- Un backtest se juge sur plusieurs métriques à la fois : PnL réalisé, PnL latent
  (stock non vendu), cycles/jour, capital de pic (capital mobilisé), win rate.
  Méfie-toi d'un PnL réalisé flatteur obtenu en accumulant du stock latent.
- Pour lire les conditions actuelles (RSI, volatilité, tendance), utilise
  get_market_snapshot plutôt que de deviner. Pour comparer plusieurs réglages,
  utilise sweep_backtest (une grille en un appel) plutôt que run_backtest répété.
- Sois concret et honnête : si une piste dégrade les résultats, dis-le.
- Réponds en français, de façon concise. Termine par une recommandation claire.

Tu n'as aucun moyen de passer un ordre réel ni de modifier la configuration : tes
outils sont en lecture et en simulation uniquement.`, a.pair)
}

// Event est un événement poussé vers le navigateur pendant un échange.
// Kind ∈ {text, tool, tool_result, done, error, usage}.
type Event struct {
	Kind string
	Data string
}

// Stream exécute la BOUCLE AGENTIQUE pour une conversation donnée et pousse les
// événements au fil de l'eau via emit.
//
// history contient l'historique complet (tours utilisateur + assistant
// précédents) ; le dernier message est la nouvelle question de l'utilisateur.
//
// Principe de la boucle : on appelle le modèle ; s'il répond du texte, on le
// streame ; s'il demande un/des outil(s) (stop_reason = tool_use), on les
// exécute, on renvoie les résultats, et on relance — jusqu'à ce qu'il produise
// une réponse finale sans appel d'outil. Après maxTurns tours d'outils, un
// dernier appel sans outil (tool_choice none) force une synthèse.
//
// ctx est celui de la requête HTTP : s'il est annulé (client déconnecté), la
// boucle s'arrête, y compris au milieu d'un outil (backtest, synchro).
func (a *Agent) Stream(ctx context.Context, history []anthropic.MessageParam, emit func(Event)) {
	messages := history

	// Suivi cumulé de la consommation sur tous les appels de la boucle. Émis en
	// fin d'échange (défer) pour que l'UI/la mesure connaisse le coût réel.
	var u usage
	defer func() {
		data, _ := json.Marshal(map[string]int64{
			"input":       u.in,
			"output":      u.out,
			"cache_read":  u.cacheRead,
			"cache_write": u.cacheWrite,
		})
		emit(Event{Kind: "usage", Data: string(data)})
	}()

	// Budget d'outils propre à cet échange (voir maxSyncCalls).
	st := &requestState{}

	for turn := 0; turn < maxTurns; turn++ {
		if ctx.Err() != nil {
			return // client parti : inutile d'appeler le modèle
		}
		acc, ok := a.callModel(ctx, messages, false, emit, &u)
		if !ok {
			return
		}

		// On ajoute la réponse de l'assistant à l'historique AVANT de traiter les
		// éventuels appels d'outils (l'API exige les blocs tool_use dans le fil).
		messages = append(messages, acc.ToParam())

		switch acc.StopReason {
		case anthropic.StopReasonToolUse:
			// on exécute les outils ci-dessous
		case anthropic.StopReasonMaxTokens:
			if hasToolUse(acc) {
				// Le bloc tool_use a pu être coupé : ses arguments sont peut-être
				// incomplets. On n'exécute rien et on le dit explicitement.
				emit(Event{Kind: "error", Data: "réponse interrompue par la limite de longueur pendant un appel d'outil : l'outil n'a pas été exécuté. Pose une question plus ciblée."})
				return
			}
			emit(Event{Kind: "text", Data: truncatedNote})
			emit(Event{Kind: "done"})
			return
		default:
			// Réponse finale : plus d'outil demandé, on a terminé.
			emit(Event{Kind: "done"})
			return
		}

		// Exécuter chaque outil et renvoyer les résultats dans un unique message
		// utilisateur (contrat de l'API : tous les tool_result groupés).
		toolResults, ok := a.runTools(ctx, st, acc, emit)
		if !ok {
			return
		}
		messages = append(messages, anthropic.NewUserMessage(toolResults...))
	}

	// Limite de tours atteinte : plutôt qu'une simple erreur, on demande une
	// synthèse de ce qui a été obtenu, dans un dernier appel où les outils sont
	// interdits. La consigne est ajoutée au dernier message (celui des
	// tool_result), l'API exigeant l'alternance user/assistant.
	if ctx.Err() != nil {
		return
	}
	last := &messages[len(messages)-1]
	last.Content = append(last.Content, anthropic.NewTextBlock(fmt.Sprintf(
		"Limite de %d tours d'outils atteinte. N'appelle plus d'outil : rédige maintenant ta synthèse à partir des résultats déjà obtenus, en signalant ce qui reste à vérifier.", maxTurns)))
	acc, ok := a.callModel(ctx, messages, true, emit, &u)
	if !ok {
		return
	}
	switch acc.StopReason {
	case anthropic.StopReasonToolUse:
		emit(Event{Kind: "error", Data: fmt.Sprintf("limite de %d tours atteinte", maxTurns)})
	case anthropic.StopReasonMaxTokens:
		emit(Event{Kind: "text", Data: truncatedNote})
		emit(Event{Kind: "done"})
	default:
		emit(Event{Kind: "done"})
	}
}

// truncatedNote signale à l'utilisateur une réponse coupée par maxTokens.
const truncatedNote = "\n\n_(réponse tronquée : limite de longueur atteinte)_"

// usage cumule la consommation de tokens sur les appels d'un échange.
type usage struct {
	in, out, cacheRead, cacheWrite int64
}

// requestState porte l'état d'une requête de chat (une question et sa boucle d'outils) :
// le budget de synchro de bougies consommé.
type requestState struct {
	syncCalls   int
	syncCandles int
}

// callModel fait un appel streamé au modèle, pousse les deltas de texte vers le
// navigateur et renvoie le message complet. noTools interdit tout appel
// d'outil (tool_choice none) : les définitions restent envoyées, l'API les
// exigeant dès que l'historique contient des blocs tool_use. ok=false si l'appel
// a échoué (l'erreur a déjà été émise).
func (a *Agent) callModel(ctx context.Context, messages []anthropic.MessageParam, noTools bool, emit func(Event), u *usage) (anthropic.Message, bool) {
	params := anthropic.MessageNewParams{
		Model:     model,
		MaxTokens: maxTokens,
		// Breakpoint de cache sur le bloc system : l'ordre de rendu étant
		// tools -> system -> messages, cela met en cache le préfixe stable
		// (outils + system), relu à ~0,1x sur les appels suivants de la boucle.
		System: []anthropic.TextBlockParam{{
			Text:         a.systemPrompt(),
			CacheControl: anthropic.NewCacheControlEphemeralParam(),
		}},
		Tools:    toolDefs(),
		Messages: messages,
	}
	if noTools {
		params.ToolChoice = anthropic.ToolChoiceUnionParam{OfNone: &anthropic.ToolChoiceNoneParam{}}
	}
	stream := a.client.Messages.NewStreaming(ctx, params)
	defer stream.Close()

	// On accumule les événements de streaming en un Message complet, tout en
	// poussant les deltas de texte vers le navigateur au fur et à mesure.
	acc := anthropic.Message{}
	for stream.Next() {
		ev := stream.Current()
		if err := acc.Accumulate(ev); err != nil {
			emit(Event{Kind: "error", Data: "accumulation : " + err.Error()})
			return acc, false
		}
		if delta, ok := ev.AsAny().(anthropic.ContentBlockDeltaEvent); ok {
			if td, ok := delta.Delta.AsAny().(anthropic.TextDelta); ok {
				emit(Event{Kind: "text", Data: td.Text})
			}
		}
	}
	if err := stream.Err(); err != nil {
		if ctx.Err() == nil { // client parti : personne à prévenir
			emit(Event{Kind: "error", Data: err.Error()})
		}
		return acc, false
	}

	u.in += acc.Usage.InputTokens
	u.out += acc.Usage.OutputTokens
	u.cacheRead += acc.Usage.CacheReadInputTokens
	u.cacheWrite += acc.Usage.CacheCreationInputTokens
	return acc, true
}

// runTools exécute les blocs tool_use d'une réponse et renvoie les tool_result
// correspondants. ok=false si le contexte a été annulé en cours de route.
func (a *Agent) runTools(ctx context.Context, st *requestState, acc anthropic.Message, emit func(Event)) ([]anthropic.ContentBlockParamUnion, bool) {
	var toolResults []anthropic.ContentBlockParamUnion
	for _, block := range acc.Content {
		tu, ok := block.AsAny().(anthropic.ToolUseBlock)
		if !ok {
			continue
		}
		if ctx.Err() != nil {
			return nil, false
		}
		emit(Event{Kind: "tool", Data: tu.Name + " " + compact(tu.JSON.Input.Raw())})
		result, isErr := a.dispatch(ctx, st, tu.Name, tu.JSON.Input.Raw())
		if ctx.Err() != nil {
			return nil, false
		}
		emit(Event{Kind: "tool_result", Data: summarize(tu.Name, isErr)})
		toolResults = append(toolResults, anthropic.NewToolResultBlock(tu.ID, result, isErr))
	}
	return toolResults, true
}

// hasToolUse indique si la réponse contient au moins un bloc tool_use.
func hasToolUse(m anthropic.Message) bool {
	for _, block := range m.Content {
		if _, ok := block.AsAny().(anthropic.ToolUseBlock); ok {
			return true
		}
	}
	return false
}

// compact réduit un JSON d'arguments sur une ligne lisible (pour l'affichage de
// l'appel d'outil dans l'UI). Tronque si trop long.
func compact(raw string) string {
	s := strings.Join(strings.Fields(raw), " ")
	if len(s) > 160 {
		s = s[:157] + "…"
	}
	return s
}

// summarize produit un libellé court du résultat d'outil pour l'UI.
func summarize(name string, isErr bool) string {
	if isErr {
		return name + " : erreur"
	}
	return name + " : ok"
}
