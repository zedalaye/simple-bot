package telegram

import (
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"
)

// hideToken retire le jeton d'une erreur avant qu'elle ne soit journalisée ou affichée.
// L'API Telegram le place dans l'URL, que net/http recopie dans ses erreurs.
func hideToken(err error, token string) error {
	if err == nil || token == "" {
		return err
	}
	var urlErr *url.Error
	if errors.As(err, &urlErr) {
		err = urlErr.Err // la cause, sans l'URL
	}
	msg := err.Error()
	for _, form := range []string{token, url.PathEscape(token), url.QueryEscape(token)} {
		msg = strings.ReplaceAll(msg, form, "***")
	}
	return errors.New(msg)
}

// Avec un délai maximal : la boucle de trading envoie ses notifications elle-même.
var httpPostForm = (&http.Client{Timeout: 15 * time.Second}).PostForm

func SendMessage(message string) error {
	if os.Getenv("TELEGRAM") != "1" {
		return nil
	}

	if os.Getenv("TELEGRAM_BOT_TOKEN") == "" {
		return fmt.Errorf("missing environment variable: TELEGRAM_BOT_TOKEN")
	}

	if os.Getenv("TELEGRAM_CHAT_ID") == "" {
		return fmt.Errorf("missing environment variable: TELEGRAM_CHAT_ID")
	}

	botToken := os.Getenv("TELEGRAM_BOT_TOKEN")
	chatId := os.Getenv("TELEGRAM_CHAT_ID")

	endpoint := "https://api.telegram.org/bot" + botToken + "/sendMessage"

	data := url.Values{}
	data.Set("chat_id", chatId)
	data.Set("text", message)

	response, err := httpPostForm(endpoint, data)
	if err != nil {
		return hideToken(err, botToken)
	}
	defer func() { _ = response.Body.Close() }()

	if response.StatusCode != 200 {
		return fmt.Errorf("failed to send Telegram message (Status=%v)", response.Status)
	}

	return nil
}
