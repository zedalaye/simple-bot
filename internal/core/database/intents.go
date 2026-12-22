package database

import (
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// IntentStatus suit une intention d'ordre.
type IntentStatus string

const (
	// IntentOpen : l'ordre va être envoyé, ou l'a été sans que son sort soit connu.
	// Tant qu'une intention est ouverte, aucun autre ordre ne doit partir.
	IntentOpen IntentStatus = "OPEN"
	// IntentPlaced : l'exchange a accepté l'ordre et il figure dans orders.
	IntentPlaced IntentStatus = "PLACED"
	// IntentAbandoned : il est établi que l'exchange n'a pas cet ordre.
	IntentAbandoned IntentStatus = "ABANDONED"
)

// OrderIntent est un ordre décidé, enregistré AVANT son envoi à l'exchange sous un
// identifiant que nous choisissons (ClientOrderID, le clOrdId d'OKX). Si la réponse
// se perd ou si le bot s'arrête, cet identifiant permet de retrouver l'ordre.
type OrderIntent struct {
	ID            int
	ClientOrderID string
	Pair          string
	Side          OrderSide
	StrategyID    int
	CycleID       int // cycle à revendre (vente uniquement)
	Amount        float64
	Price         float64
	TargetPrice   float64 // cible du cycle à créer (achat uniquement)
	Status        IntentStatus
	OrderID       int    // orders.id une fois l'ordre enregistré
	RequestID     string // demande d'achat manuel, vide sinon
	CreatedAt     time.Time
}

const intentColumns = `id, client_order_id, pair, side, strategy_id, cycle_id, amount, price,
	target_price, status, order_id, request_id, created_at`

func scanIntent(row rowScanner) (OrderIntent, error) {
	var in OrderIntent
	var cycleID, orderID sql.NullInt64
	var requestID sql.NullString
	err := row.Scan(&in.ID, &in.ClientOrderID, &in.Pair, &in.Side, &in.StrategyID, &cycleID,
		&in.Amount, &in.Price, &in.TargetPrice, &in.Status, &orderID, &requestID, &in.CreatedAt)
	in.CycleID, in.OrderID = int(cycleID.Int64), int(orderID.Int64)
	in.RequestID = requestID.String
	return in, err
}

// nullable range la valeur zéro sous forme de NULL.
func nullable[T comparable](v T) any {
	var zero T
	if v == zero {
		return nil
	}
	return v
}

// CreateOrderIntent enregistre une intention. Si cet appel échoue, l'ordre ne doit
// pas être envoyé.
func (db *DB) CreateOrderIntent(in OrderIntent) (*OrderIntent, error) {
	result, err := db.conn.Exec(`
		INSERT INTO order_intents (client_order_id, pair, side, strategy_id, cycle_id, amount, price, target_price, request_id)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		in.ClientOrderID, in.Pair, in.Side, in.StrategyID, nullable(in.CycleID), in.Amount, in.Price, in.TargetPrice, nullable(in.RequestID))
	if err != nil {
		return nil, fmt.Errorf("failed to create order intent: %w", err)
	}
	id, err := result.LastInsertId()
	if err != nil {
		return nil, fmt.Errorf("failed to get last insert id: %w", err)
	}
	return db.GetOrderIntent(int(id))
}

// GetOrderIntent relit une intention.
func (db *DB) GetOrderIntent(id int) (*OrderIntent, error) {
	in, err := scanIntent(db.conn.QueryRow(`SELECT `+intentColumns+` FROM order_intents WHERE id = ?`, id))
	if err != nil {
		return nil, fmt.Errorf("failed to get order intent %d: %w", id, err)
	}
	return &in, nil
}

// GetPlacedRequest retrouve l'ordre déjà posé pour une demande d'achat manuel ; nil si
// cette demande n'a pas abouti.
func (db *DB) GetPlacedRequest(requestID string) (*OrderIntent, error) {
	in, err := scanIntent(db.conn.QueryRow(`SELECT `+intentColumns+` FROM order_intents
		WHERE request_id = ? AND status = ?`, requestID, IntentPlaced))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("failed to look up buy request: %w", err)
	}
	return &in, nil
}

// GetOpenIntents retourne les intentions dont le sort n'est pas établi.
func (db *DB) GetOpenIntents() ([]OrderIntent, error) {
	rows, err := db.conn.Query(`SELECT `+intentColumns+` FROM order_intents WHERE status = ? ORDER BY id`, IntentOpen)
	if err != nil {
		return nil, fmt.Errorf("failed to get open intents: %w", err)
	}
	defer rows.Close()

	var intents []OrderIntent
	for rows.Next() {
		in, err := scanIntent(rows)
		if err != nil {
			return nil, fmt.Errorf("failed to scan order intent: %w", err)
		}
		intents = append(intents, in)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("failed to read open intents: %w", err)
	}
	return intents, nil
}

// AbandonIntent clôt une intention dont l'ordre n'existe pas sur l'exchange.
func (db *DB) AbandonIntent(id int, reason string) error {
	_, err := db.conn.Exec(`
		UPDATE order_intents SET status = ?, reason = ?, updated_at = CURRENT_TIMESTAMP
		WHERE id = ? AND status = ?`, IntentAbandoned, reason, id, IntentOpen)
	if err != nil {
		return fmt.Errorf("failed to abandon order intent %d: %w", id, err)
	}
	return nil
}

// RecordPlacedOrder inscrit en une seule transaction un ordre accepté par l'exchange :
// l'ordre, son cycle (créé pour un achat, rattaché pour une vente) et la clôture de
// l'intention. Soit tout est écrit, soit l'intention reste ouverte et sera réconciliée.
//
// Les dates reprennent celle de l'intention : un ordre retrouvé après coup compte pour
// le délai entre achats à partir de son envoi réel.
func (db *DB) RecordPlacedOrder(intentID int, externalID string, amount, price float64) (orderID, cycleID int, err error) {
	tx, err := db.conn.Begin()
	if err != nil {
		return 0, 0, fmt.Errorf("failed to begin transaction: %w", err)
	}
	defer func() { _ = tx.Rollback() }() // sans effet après Commit

	// L'écriture d'abord : elle prend le verrou SQLite avant toute lecture.
	res, err := tx.Exec(`
		UPDATE order_intents SET status = ?, updated_at = CURRENT_TIMESTAMP
		WHERE id = ? AND status = ?`, IntentPlaced, intentID, IntentOpen)
	if err != nil {
		return 0, 0, fmt.Errorf("failed to close order intent: %w", err)
	}
	if n, err := res.RowsAffected(); err != nil || n != 1 {
		return 0, 0, fmt.Errorf("order intent %d is not open (err=%v)", intentID, err)
	}
	in, err := scanIntent(tx.QueryRow(`SELECT `+intentColumns+` FROM order_intents WHERE id = ?`, intentID))
	if err != nil {
		return 0, 0, fmt.Errorf("failed to read order intent: %w", err)
	}

	res, err = tx.Exec(`
		INSERT INTO orders (external_id, side, amount, price, fees, status, strategy_id, created_at)
		SELECT ?, side, ?, ?, 0.0, ?, strategy_id, created_at FROM order_intents WHERE id = ?`,
		externalID, amount, price, Pending, intentID)
	if err != nil {
		return 0, 0, fmt.Errorf("failed to create order: %w", err)
	}
	id, err := res.LastInsertId()
	if err != nil {
		return 0, 0, fmt.Errorf("failed to get last insert id: %w", err)
	}
	orderID = int(id)

	if in.Side == Buy {
		res, err = tx.Exec(`
			INSERT INTO cycles (buy_order_id, target_price, created_at)
			SELECT ?, target_price, created_at FROM order_intents WHERE id = ?`, orderID, intentID)
		if err != nil {
			return 0, 0, fmt.Errorf("failed to create cycle: %w", err)
		}
		if id, err = res.LastInsertId(); err != nil {
			return 0, 0, fmt.Errorf("failed to get last insert id: %w", err)
		}
		cycleID = int(id)
	} else {
		cycleID = in.CycleID
		// Jamais par-dessus une vente en cours ou exécutée.
		res, err = tx.Exec(`
			UPDATE cycles SET sell_order_id = ?, updated_at = CURRENT_TIMESTAMP
			WHERE id = ? AND (sell_order_id IS NULL
				OR sell_order_id IN (SELECT id FROM orders WHERE status = ?))`, orderID, cycleID, Cancelled)
		if err != nil {
			return 0, 0, fmt.Errorf("failed to associate sell order with cycle: %w", err)
		}
		if n, err := res.RowsAffected(); err != nil || n != 1 {
			return 0, 0, errors.Join(fmt.Errorf("le cycle %d a déjà une autre vente", cycleID), err)
		}
	}

	if _, err := tx.Exec(`UPDATE order_intents SET order_id = ? WHERE id = ?`, orderID, intentID); err != nil {
		return 0, 0, fmt.Errorf("failed to link order intent: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return 0, 0, fmt.Errorf("failed to commit placed order: %w", err)
	}
	return orderID, cycleID, nil
}
