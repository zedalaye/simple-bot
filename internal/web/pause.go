package web

import (
	"bot/internal/core/database"
	"bot/internal/logger"
)

// Valeurs de l'état de pause, communes au layout et à /api/bot/status.
const (
	pauseOn      = "paused"
	pauseOff     = "running"
	pauseUnknown = "unknown"
)

// readPause lit la pause enregistrée par le bot. Un échec est journalisé et donne
// « unknown » : l'interface reste utilisable, sans laisser croire que le bot tourne.
func readPause(db *database.DB) string {
	paused, err := db.IsPaused()
	switch {
	case err != nil:
		logger.Errorf("WebUI : état de pause illisible : %v", err)
		return pauseUnknown
	case paused:
		return pauseOn
	}
	return pauseOff
}
