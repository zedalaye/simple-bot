package database

import (
	"database/sql"
	"errors"
	"fmt"
)

// statePaused : clé de bot_state qui retient la pause décidée par l'opérateur.
const statePaused = "paused"

// SetPaused enregistre la pause (ou sa levée) pour qu'elle survive à un redémarrage.
func (db *DB) SetPaused(paused bool) error {
	value := "0"
	if paused {
		value = "1"
	}
	_, err := db.conn.Exec(`
		INSERT INTO bot_state (key, value, updated_at) VALUES (?, ?, CURRENT_TIMESTAMP)
		ON CONFLICT(key) DO UPDATE SET value = excluded.value, updated_at = excluded.updated_at`,
		statePaused, value)
	if err != nil {
		return fmt.Errorf("failed to save pause state: %w", err)
	}
	return nil
}

// IsPaused relit la pause enregistrée ; faux si aucune ne l'a jamais été.
func (db *DB) IsPaused() (bool, error) {
	var value string
	err := db.conn.QueryRow(`SELECT value FROM bot_state WHERE key = ?`, statePaused).Scan(&value)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("failed to read pause state: %w", err)
	}
	return value != "0", nil
}
