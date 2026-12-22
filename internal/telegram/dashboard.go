package telegram

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"sync/atomic"
	"time"

	"bot/internal/dashboard"
	"bot/internal/logger"
)

// ===============================
// DASHBOARD INTERACTIF TELEGRAM
// ===============================
//
// Au lieu de subir des notifications push, l'utilisateur interroge le bot à la
// demande. On utilise le « long-polling » (getUpdates) : c'est le bot qui appelle
// api.telegram.org en sortant, aucune connexion entrante n'est requise — idéal
// pour un serveur local non exposé sur internet.
//
// Un unique message éditable fait office de mini-dashboard : les boutons inline
// déclenchent un editMessageText qui réécrit le message sur place (status →
// cycles → pnl), sans spammer la conversation.

// Dashboard est la source de données et de contrôle du dashboard Telegram.
//
// Elle étend dashboard.Source (lecture + pause/reprise, partagée avec les autres
// consommateurs) de l'achat manuel, qui reste volontairement propre à Telegram :
// le canal est local et confirmé à deux temps, contrairement au relay distant.
type Dashboard interface {
	dashboard.Source
	// BuyNow déclenche un achat manuel immédiat et retourne un résumé de l'ordre posé.
	// La même requestID ne donne lieu qu'à un seul achat.
	BuyNow(requestID string) (string, error)
}

// Handle permet de piloter le dashboard depuis l'extérieur après son démarrage
// (ex. notifier un arrêt propre). Toutes ses méthodes sont nil-safe.
type Handle struct {
	b *dashboardBot
}

// StartPolling démarre la boucle interactive en tâche de fond. Elle s'arrête
// quand ctx est annulé. Renvoie un Handle (nil-safe) pour notifier l'arrêt.
// No-op si TELEGRAM != "1" ou si le token manque.
func StartPolling(ctx context.Context, dash Dashboard) *Handle {
	if os.Getenv("TELEGRAM") != "1" {
		return nil
	}

	token := os.Getenv("TELEGRAM_BOT_TOKEN")
	if token == "" {
		logger.Warnf("Dashboard Telegram désactivé : TELEGRAM_BOT_TOKEN manquant")
		return nil
	}

	chatID := os.Getenv("TELEGRAM_CHAT_ID")
	if chatID == "" {
		// Mode découverte : on ne pilote rien, on logge juste le chat_id des messages
		// reçus pour que l'utilisateur puisse renseigner TELEGRAM_CHAT_ID.
		logger.Warnf("TELEGRAM_CHAT_ID non défini : mode découverte actif — envoyez un message au bot pour récupérer votre chat_id (affiché dans les logs et renvoyé sur Telegram)")
	}

	b := &dashboardBot{
		token:  token,
		chatID: chatID,
		dash:   dash,
		client: &http.Client{Timeout: 60 * time.Second},
	}
	go b.loop(ctx)
	return &Handle{b: b}
}

// NotifyStopped transforme le dernier message-dashboard en bannière « arrêté »
// (édition sur place), ou envoie un nouveau message si aucun dashboard n'a été
// ouvert pendant la session. À appeler lors d'un arrêt propre du bot.
func (h *Handle) NotifyStopped() {
	if h == nil || h.b == nil || h.b.chatID == "" {
		return
	}

	text := "🛑 simple-bot — Bot arrêté proprement\n⏱ " + time.Now().Format("2006-01-02 15:04:05")
	// On ne garde qu'un bouton « Rafraîchir » : inerte tant que le bot est down,
	// il permet de ré-afficher l'état dès qu'il est relancé (sans retaper /status).
	kb := refreshKeyboard()
	if id := h.b.lastMessageID.Load(); id > 0 {
		h.b.edit(int(id), text, &kb)
	} else {
		h.b.send(text, &kb)
	}
}

type dashboardBot struct {
	token  string
	chatID string // seul ce chat est autorisé à piloter le bot
	dash   Dashboard
	client *http.Client
	offset int
	// lastMessageID : id du dernier message-dashboard envoyé/édité, pour pouvoir
	// le transformer en bannière « arrêté » au shutdown.
	lastMessageID atomic.Int64

	// pendingBuy : confirmation d'achat en attente. Accédé par la seule boucle de polling.
	pendingBuy buyConfirmation
}

// buyConfirmTTL : au-delà, une confirmation d'achat est périmée. Le prix a bougé, et un
// clic resté en file pendant une coupure ne doit pas acheter à la reprise.
const buyConfirmTTL = 2 * time.Minute

// buyConfirmation lie le bouton « Confirmer l'achat » à la question qui l'a fait
// apparaître : un seul clic, sur ce message, dans le délai. Gardée en mémoire, elle ne
// survit pas à un redémarrage.
type buyConfirmation struct {
	nonce     string
	messageID int
	expires   time.Time
}

const buyConfirmPrefix = "buy_confirm:"

// askBuy prépare une confirmation, qui remplace la précédente.
func (b *dashboardBot) askBuy(messageID int) (callbackData string) {
	var raw [16]byte
	_, _ = rand.Read(raw[:]) // ne renvoie jamais d'erreur
	b.pendingBuy = buyConfirmation{
		nonce:     hex.EncodeToString(raw[:]),
		messageID: messageID,
		expires:   time.Now().Add(buyConfirmTTL),
	}
	return buyConfirmPrefix + b.pendingBuy.nonce
}

// takeBuy consomme la confirmation en attente et dit si le clic y correspond.
func (b *dashboardBot) takeBuy(nonce string, messageID int) bool {
	p := b.pendingBuy
	if p.nonce == "" || nonce != p.nonce || messageID != p.messageID {
		return false
	}
	b.pendingBuy = buyConfirmation{}
	return time.Now().Before(p.expires)
}

// ===============================
// BOUCLE DE POLLING
// ===============================

func (b *dashboardBot) loop(ctx context.Context) {
	logger.Infof("Dashboard Telegram actif (long-polling)")
	// Déclare les commandes → active le bouton « Menu » de la barre de saisie.
	b.setMyCommands()
	for {
		if ctx.Err() != nil {
			logger.Infof("Dashboard Telegram arrêté")
			return
		}

		updates, err := b.getUpdates(ctx)
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			logger.Warnf("Telegram getUpdates : %v", err)
			time.Sleep(10 * time.Second)
			continue
		}

		for _, u := range updates {
			b.offset = u.UpdateID + 1
			b.handleUpdate(u)
		}
	}
}

func (b *dashboardBot) getUpdates(ctx context.Context) ([]tgUpdate, error) {
	payload := map[string]any{
		"timeout":         50,
		"offset":          b.offset,
		"allowed_updates": []string{"message", "callback_query"},
	}
	body, _ := json.Marshal(payload)

	url := fmt.Sprintf("https://api.telegram.org/bot%s/getUpdates", b.token)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return nil, hideToken(err, b.token)
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := b.client.Do(req)
	if err != nil {
		return nil, hideToken(err, b.token)
	}
	defer resp.Body.Close()

	var result struct {
		OK          bool       `json:"ok"`
		ErrorCode   int        `json:"error_code"`
		Description string     `json:"description"`
		Result      []tgUpdate `json:"result"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return nil, hideToken(err, b.token)
	}
	if !result.OK {
		// Ex. 409 Conflict : un autre process interroge getUpdates avec le même
		// token (un seul consommateur autorisé par bot).
		return nil, fmt.Errorf("%d %s", result.ErrorCode, result.Description)
	}
	return result.Result, nil
}

// ===============================
// ROUTAGE DES MESSAGES & BOUTONS
// ===============================

func (b *dashboardBot) handleUpdate(u tgUpdate) {
	// Pas de chat_id configuré : on aide juste l'utilisateur à le découvrir.
	if b.chatID == "" {
		b.discover(u)
		return
	}

	switch {
	case u.Message != nil:
		if fmt.Sprint(u.Message.Chat.ID) != b.chatID {
			return // chat non autorisé : on ignore silencieusement
		}
		b.handleCommand(u.Message.Text)

	case u.CallbackQuery != nil && u.CallbackQuery.Message != nil:
		cq := u.CallbackQuery
		if fmt.Sprint(cq.Message.Chat.ID) != b.chatID {
			return
		}
		b.handleCallback(cq.Data, cq.Message.MessageID)
		b.answerCallback(cq.ID)
	}
}

// discover répond et logge le chat_id de l'expéditeur quand TELEGRAM_CHAT_ID
// n'est pas encore configuré, pour aider à le renseigner.
func (b *dashboardBot) discover(u tgUpdate) {
	var id int64
	switch {
	case u.Message != nil:
		id = u.Message.Chat.ID
	case u.CallbackQuery != nil && u.CallbackQuery.Message != nil:
		id = u.CallbackQuery.Message.Chat.ID
	default:
		return
	}

	chatID := fmt.Sprint(id)
	logger.Infof("Telegram : chat_id = %s — ajoutez TELEGRAM_CHAT_ID=%s au .env de l'instance puis redémarrez", chatID, chatID)
	b.sendTo(chatID, fmt.Sprintf("Ton chat_id est : %s\nAjoute TELEGRAM_CHAT_ID=%s au .env de l'instance puis redémarre le bot.", chatID, chatID))
}

func (b *dashboardBot) handleCommand(text string) {
	cmd := strings.TrimSpace(text)
	// Retire un éventuel argument ou suffixe @botname (ex. "/status@mybot").
	if i := strings.IndexAny(cmd, " @"); i >= 0 {
		cmd = cmd[:i]
	}

	switch cmd {
	case "/start", "/status", "/menu":
		b.sendView("status")
	case "/cycles":
		b.sendView("cycles")
	case "/pnl":
		b.sendView("pnl")
	case "/balance":
		b.sendView("balance")
	case "/pause":
		b.sendWarning(b.dash.Pause())
		b.sendView("status")
	case "/resume":
		b.sendWarning(b.dash.Resume())
		b.sendView("status")
	default:
		b.send("Commandes : /status · /cycles · /pnl · /pause · /resume", nil)
	}
}

func (b *dashboardBot) handleCallback(data string, messageID int) {
	// Le message édité devient le dashboard courant (pour la bannière d'arrêt).
	b.lastMessageID.Store(int64(messageID))

	switch data {
	case "pause":
		b.sendWarning(b.dash.Pause())
		data = "status"
	case "resume":
		b.sendWarning(b.dash.Resume())
		data = "status"

	case "buy":
		// Étape 1/2 : on demande confirmation (un achat manuel engage de l'argent réel).
		kb := confirmBuyKeyboard(b.askBuy(messageID))
		b.edit(messageID, "🛒 Confirmer un achat manuel ?\n\nUn ordre d'achat maker (taille dynamique) sera posé sous le prix courant, hors condition RSI et hors cooldown.\n⚠️ Argent réel. Confirmation valable 2 minutes.", &kb)
		return

	case "annuler":
		b.pendingBuy = buyConfirmation{}
	}

	if nonce, ok := strings.CutPrefix(data, buyConfirmPrefix); ok || data == "buy_confirm" {
		// Étape 2/2 : exécution effective. Un clic rejoué, tardif ou antérieur à cette
		// version (« buy_confirm » seul) n'achète rien.
		kb := backKeyboard()
		if !b.takeBuy(nonce, messageID) {
			b.edit(messageID, "⏱ Confirmation expirée ou déjà utilisée : aucun achat déclenché par ce clic.\nPour acheter, repasse par le bouton 🛒 Acheter.", &kb)
			return
		}
		msg, err := b.dash.BuyNow("tg-" + nonce)
		if err != nil {
			b.edit(messageID, "⚠️ Achat non confirmé : "+err.Error(), &kb)
			return
		}
		b.edit(messageID, msg, &kb)
		return
	}

	// "annuler" et tout le reste retombent sur le rendu de vue (status par défaut).
	text, kb := b.render(data)
	b.edit(messageID, text, kb)
}

// sendWarning signale une pause ou une reprise qui n'a pas (entièrement) abouti.
func (b *dashboardBot) sendWarning(err error) {
	if err != nil {
		b.send("⚠️ "+err.Error(), nil)
	}
}

// parseMessageID extrait result.message_id d'une réponse sendMessage.
func parseMessageID(data []byte) int {
	var r struct {
		Result struct {
			MessageID int `json:"message_id"`
		} `json:"result"`
	}
	_ = json.Unmarshal(data, &r)
	return r.Result.MessageID
}

func (b *dashboardBot) sendView(view string) {
	text, kb := b.render(view)
	b.postDashboard(text, kb)
}

// render assemble le texte et le clavier d'une vue donnée.
func (b *dashboardBot) render(view string) (string, *inlineKeyboard) {
	switch view {
	case "cycles":
		cs, err := b.dash.Cycles()
		if err != nil {
			kb := backKeyboard()
			return "⚠️ Erreur : " + err.Error(), &kb
		}
		kb := backKeyboard()
		return renderCycles(cs), &kb

	case "pnl":
		p, err := b.dash.PnL()
		if err != nil {
			kb := backKeyboard()
			return "⚠️ Erreur : " + err.Error(), &kb
		}
		kb := backKeyboard()
		return renderPnL(p), &kb

	case "balance":
		bal, err := b.dash.Balance()
		if err != nil {
			kb := backKeyboard()
			return "⚠️ Erreur : " + err.Error(), &kb
		}
		kb := backKeyboard()
		return renderBalance(bal), &kb

	default: // "status"
		s, err := b.dash.Status()
		if err != nil {
			return "⚠️ Erreur : " + err.Error(), nil
		}
		kb := mainKeyboard(s.Paused)
		return renderStatus(s), &kb
	}
}

// ===============================
// RENDU DES VUES
// ===============================

func renderStatus(s dashboard.StatusSnapshot) string {
	state := "🟢 Actif"
	switch {
	case s.Paused:
		state = "⏸ En pause"
	case s.ErrorMsg != "":
		state = "⚠️ Erreurs récentes"
	}

	var b strings.Builder
	fmt.Fprintf(&b, "📊 simple-bot %s — %s %s\n", s.Version, s.Exchange, s.Pair)
	fmt.Fprintf(&b, "%s\n", state)
	if s.ErrorMsg != "" {
		fmt.Fprintf(&b, "↳ il y a %s : %s\n", s.ErrorAgo, s.ErrorMsg)
	}
	b.WriteString("\n")
	fmt.Fprintf(&b, "Prix : %s %s\n", s.Price, s.Quote)
	if s.RSI != "n/a" {
		fmt.Fprintf(&b, "RSI(%s) : %s\n", s.RSITimeframe, s.RSI)
	}
	fmt.Fprintf(&b, "Cycles actifs : %d   (achat rempli : %d)\n", s.ActiveCycles, s.OpenCycles)
	fmt.Fprintf(&b, "PnL réalisé : %+.2f %s   (moy. %+.2f)\n", s.TotalProfit, s.Quote, s.AvgProfit)

	b.WriteString("\n")
	if s.LastCheckAgo > 0 {
		fmt.Fprintf(&b, "💓 Dernier check : il y a %s\n", s.LastCheckAgo)
	}
	if s.Uptime > 0 {
		fmt.Fprintf(&b, "⏳ Uptime : %s\n", s.Uptime)
	}
	fmt.Fprintf(&b, "⏱ %s", s.UpdatedAt.Format("15:04:05"))
	return b.String()
}

func renderCycles(cs []dashboard.CycleView) string {
	if len(cs) == 0 {
		return "📈 Cycles actifs\n\nAucun cycle actif."
	}

	var b strings.Builder
	b.WriteString("📈 Cycles actifs")
	for _, c := range cs {
		fmt.Fprintf(&b, "\n\n#%d · %s\n  %s @ %s → 🎯 %s  (%s)",
			c.ID, c.Status, c.Amount, c.BuyPrice, c.Target, c.Age)
	}
	return b.String()
}

func renderBalance(s dashboard.BalanceSnapshot) string {
	if len(s.Lines) == 0 {
		return "💼 Balance — " + s.Exchange + "\n\nAucun solde."
	}

	var b strings.Builder
	fmt.Fprintf(&b, "💼 Balance — %s\n", s.Exchange)
	for _, l := range s.Lines {
		fmt.Fprintf(&b, "\n%s : %s", l.Asset, l.Amount)
		if l.Locked != "" {
			fmt.Fprintf(&b, " (dont %s bloqué en ordres)", l.Locked)
		}
		if l.Value != "" {
			fmt.Fprintf(&b, "  (%s)", l.Value)
		}
	}
	if s.Total != "" {
		fmt.Fprintf(&b, "\n─────────────\nTotal ≈ %s %s", s.Total, s.Quote)
	}
	return b.String()
}

func renderPnL(p dashboard.PnLSnapshot) string {
	var b strings.Builder
	b.WriteString("💰 PnL réalisé\n\n")
	fmt.Fprintf(&b, "Cycles terminés : %d\n", p.Completed)
	fmt.Fprintf(&b, "Profit total : %+.2f %s\n", p.TotalProfit, p.Quote)
	fmt.Fprintf(&b, "Profit moyen : %+.2f %s", p.AvgProfit, p.Quote)
	return b.String()
}

// ===============================
// CLAVIERS INLINE
// ===============================

func mainKeyboard(paused bool) inlineKeyboard {
	pauseBtn := inlineButton{Text: "⏸ Pause", CallbackData: "pause"}
	if paused {
		pauseBtn = inlineButton{Text: "▶️ Reprendre", CallbackData: "resume"}
	}
	return inlineKeyboard{InlineKeyboard: [][]inlineButton{
		{{Text: "🔄 Rafraîchir", CallbackData: "status"}},
		{{Text: "📈 Cycles", CallbackData: "cycles"}, {Text: "💰 PnL", CallbackData: "pnl"}, {Text: "💼 Balance", CallbackData: "balance"}},
		{{Text: "🛒 Acheter", CallbackData: "buy"}, pauseBtn},
	}}
}

// confirmBuyKeyboard : confirmation à deux temps d'un achat manuel (argent réel).
func confirmBuyKeyboard(confirm string) inlineKeyboard {
	return inlineKeyboard{InlineKeyboard: [][]inlineButton{
		{{Text: "✅ Confirmer l'achat", CallbackData: confirm}, {Text: "❌ Annuler", CallbackData: "annuler"}},
	}}
}

func backKeyboard() inlineKeyboard {
	return inlineKeyboard{InlineKeyboard: [][]inlineButton{
		{{Text: "◀️ Retour", CallbackData: "status"}},
	}}
}

func refreshKeyboard() inlineKeyboard {
	return inlineKeyboard{InlineKeyboard: [][]inlineButton{
		{{Text: "🔄 Rafraîchir", CallbackData: "status"}},
	}}
}

// ===============================
// APPELS API BAS NIVEAU
// ===============================

// send poste un nouveau message et retourne son message_id (0 si échec). Le
// suivi du dashboard courant (lastMessageID) est laissé à l'appelant : seul
// postDashboard mémorise l'id, un simple message d'aide ne doit pas l'écraser.
func (b *dashboardBot) send(text string, kb *inlineKeyboard) int {
	payload := map[string]any{"chat_id": b.chatID, "text": text}
	if kb != nil {
		payload["reply_markup"] = kb
	}
	data, err := b.apiCall("sendMessage", payload)
	if err != nil {
		logger.Errorf("Telegram sendMessage : %v", err)
		return 0
	}
	return parseMessageID(data)
}

// postDashboard poste le dashboard tout en bas de la conversation puis supprime
// l'exemplaire précédent. Les notifications push (clôtures d'ordres, erreurs)
// s'insèrent en bas et font remonter le message-dashboard hors de vue ; le
// re-poster à chaque commande le ramène sous la main, et supprimer l'ancien
// évite d'empiler des dashboards périmés dans l'historique.
func (b *dashboardBot) postDashboard(text string, kb *inlineKeyboard) {
	old := b.lastMessageID.Load()
	id := b.send(text, kb)
	if id > 0 {
		b.lastMessageID.Store(int64(id))
	}
	// On supprime l'ancien seulement après avoir posté le nouveau (si l'envoi
	// échoue, on garde au moins le précédent).
	if old > 0 && int(old) != id {
		b.deleteMessage(int(old))
	}
}

// sendTo envoie un message à un chat arbitraire (utilisé en mode découverte,
// quand le chat autorisé n'est pas encore connu).
func (b *dashboardBot) sendTo(chatID, text string) {
	if _, err := b.apiCall("sendMessage", map[string]any{"chat_id": chatID, "text": text}); err != nil {
		logger.Errorf("Telegram sendMessage : %v", err)
	}
}

func (b *dashboardBot) edit(messageID int, text string, kb *inlineKeyboard) {
	payload := map[string]any{"chat_id": b.chatID, "message_id": messageID, "text": text}
	if kb != nil {
		payload["reply_markup"] = kb
	}
	if _, err := b.apiCall("editMessageText", payload); err != nil {
		// Rafraîchir une vue inchangée renvoie « message is not modified » : sans gravité.
		if !strings.Contains(err.Error(), "not modified") {
			logger.Errorf("Telegram editMessageText : %v", err)
		}
	}
}

func (b *dashboardBot) answerCallback(id string) {
	_, _ = b.apiCall("answerCallbackQuery", map[string]any{"callback_query_id": id})
}

// deleteMessage supprime un message de la conversation. Utilisé pour retirer
// l'ancien dashboard une fois qu'un nouveau a été posté plus bas.
func (b *dashboardBot) deleteMessage(messageID int) {
	if _, err := b.apiCall("deleteMessage", map[string]any{"chat_id": b.chatID, "message_id": messageID}); err != nil {
		// Message déjà supprimé ou trop ancien (>48 h) : sans gravité.
		logger.Debugf("Telegram deleteMessage : %v", err)
	}
}

// setMyCommands déclare la liste des commandes du bot. Effet visible : Telegram
// affiche un bouton « Menu » à gauche de la barre de saisie (toujours au bas de
// l'écran, jamais emporté par le défilement), qui déroule ces commandes et
// permet de ré-afficher le dashboard d'un tap.
func (b *dashboardBot) setMyCommands() {
	cmds := []map[string]string{
		{"command": "status", "description": "État du bot"},
		{"command": "cycles", "description": "Cycles actifs"},
		{"command": "pnl", "description": "PnL réalisé"},
		{"command": "balance", "description": "Soldes du compte"},
		{"command": "pause", "description": "Mettre le bot en pause"},
		{"command": "resume", "description": "Reprendre le bot"},
	}
	if _, err := b.apiCall("setMyCommands", map[string]any{"commands": cmds}); err != nil {
		logger.Warnf("Telegram setMyCommands : %v", err)
	}
}

func (b *dashboardBot) apiCall(method string, payload any) ([]byte, error) {
	body, err := json.Marshal(payload)
	if err != nil {
		return nil, hideToken(err, b.token)
	}

	url := fmt.Sprintf("https://api.telegram.org/bot%s/%s", b.token, method)
	req, err := http.NewRequest(http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return nil, hideToken(err, b.token)
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := b.client.Do(req)
	if err != nil {
		return nil, hideToken(err, b.token)
	}
	defer resp.Body.Close()

	data, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		// Le corps de réponse Telegram contient la description de l'erreur.
		return data, hideToken(fmt.Errorf("telegram %s : status %d (%s)", method, resp.StatusCode, strings.TrimSpace(string(data))), b.token)
	}
	return data, nil
}

// ===============================
// TYPES API TELEGRAM
// ===============================

type tgUpdate struct {
	UpdateID int `json:"update_id"`
	Message  *struct {
		MessageID int `json:"message_id"`
		Chat      struct {
			ID int64 `json:"id"`
		} `json:"chat"`
		Text string `json:"text"`
	} `json:"message"`
	CallbackQuery *struct {
		ID      string `json:"id"`
		Data    string `json:"data"`
		Message *struct {
			MessageID int `json:"message_id"`
			Chat      struct {
				ID int64 `json:"id"`
			} `json:"chat"`
		} `json:"message"`
	} `json:"callback_query"`
}

type inlineButton struct {
	Text         string `json:"text"`
	CallbackData string `json:"callback_data"`
}

type inlineKeyboard struct {
	InlineKeyboard [][]inlineButton `json:"inline_keyboard"`
}
