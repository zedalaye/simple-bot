package database

import "fmt"

// RecordPartialSell inscrit une vente annulée après exécution partielle, en scindant
// son cycle :
//   - le cycle d'origine se termine avec la part vendue (share, entre 0 et 1) de son
//     achat et des frais d'achat ;
//   - un nouveau cycle reprend le reste, au même prix d'achat, avec la même cible, le
//     même prix max et la même date. Il redevient vendable au contrôle suivant.
//
// La somme des deux est exactement le cycle de départ. Retourne l'id du nouveau cycle.
func (db *DB) RecordPartialSell(sell Order, sold, fees, share float64) (int, error) {
	if share <= 0 || share >= 1 {
		return 0, fmt.Errorf("part vendue invalide : %v", share)
	}
	tx, err := db.conn.Begin()
	if err != nil {
		return 0, fmt.Errorf("failed to begin transaction: %w", err)
	}
	defer func() { _ = tx.Rollback() }() // sans effet après Commit

	res, err := tx.Exec(`
		UPDATE orders SET status = ?, amount = ?, fees = ?, updated_at = CURRENT_TIMESTAMP
		WHERE id = ? AND status = ?`, Filled, sold, fees, sell.ID, Pending)
	if err != nil {
		return 0, fmt.Errorf("failed to record partial sell: %w", err)
	}
	if n, err := res.RowsAffected(); err != nil || n != 1 {
		return 0, fmt.Errorf("sell order %d is not pending (err=%v)", sell.ID, err)
	}

	var cycleID, buyID int
	if err := tx.QueryRow(`SELECT id, buy_order_id FROM cycles WHERE sell_order_id = ?`, sell.ID).
		Scan(&cycleID, &buyID); err != nil {
		return 0, fmt.Errorf("failed to find cycle of sell order %d: %w", sell.ID, err)
	}

	// Un cycle référence son propre ordre d'achat : le reste reçoit une ligne d'achat,
	// dont l'identifiant dérivé rappelle l'ordre réel de l'exchange.
	res, err = tx.Exec(`
		INSERT INTO orders (external_id, side, amount, price, fees, status, strategy_id, created_at, updated_at)
		SELECT external_id || '-R' || ?, side, amount * (1 - ?), price, fees * (1 - ?), status, strategy_id, created_at, updated_at
		FROM orders WHERE id = ?`, sell.ID, share, share, buyID)
	if err != nil {
		return 0, fmt.Errorf("failed to create remainder order: %w", err)
	}
	restBuyID, err := res.LastInsertId()
	if err != nil {
		return 0, fmt.Errorf("failed to get last insert id: %w", err)
	}
	if _, err := tx.Exec(`UPDATE orders SET amount = amount * ?, fees = fees * ? WHERE id = ?`, share, share, buyID); err != nil {
		return 0, fmt.Errorf("failed to reduce buy order: %w", err)
	}
	res, err = tx.Exec(`
		INSERT INTO cycles (buy_order_id, target_price, max_price, created_at, updated_at)
		SELECT ?, target_price, max_price, created_at, updated_at FROM cycles WHERE id = ?`, restBuyID, cycleID)
	if err != nil {
		return 0, fmt.Errorf("failed to create remainder cycle: %w", err)
	}
	restCycleID, err := res.LastInsertId()
	if err != nil {
		return 0, fmt.Errorf("failed to get last insert id: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("failed to commit partial sell: %w", err)
	}
	return int(restCycleID), nil
}
