package database

import (
	"path/filepath"
	"testing"
	"time"
)

// openAtMigration ouvre une base en n'appliquant que les migrations jusqu'à last : le
// schéma d'une version antérieure du bot.
func openAtMigration(t *testing.T, path string, last int) *DB {
	t.Helper()
	all := migrations
	defer func() { migrations = all }()
	for i, m := range all {
		if m.ID > last {
			migrations = all[:i]
			break
		}
	}
	db, err := NewDB(path)
	if err != nil {
		t.Fatal(err)
	}
	return db
}

// Mise à jour d'une base en service (schéma 20) : rien n'est perdu ni modifié.
func TestUpgradeFromPreviousSchemaKeepsData(t *testing.T) {
	path := filepath.Join(t.TempDir(), "bot.db")
	old := openAtMigration(t, path, 20)
	strategies, err := old.GetAllStrategies()
	if err != nil || len(strategies) == 0 {
		t.Fatalf("stratégies : %v, %v", strategies, err)
	}
	strategy := strategies[0].ID
	pending, err := old.CreateOrder("achat-en-attente", Buy, 0.001, 90000, 0, strategy)
	if err != nil {
		t.Fatal(err)
	}
	filled, _ := old.CreateOrder("achat-rempli", Buy, 0.002, 91000, 0, strategy)
	for _, id := range []int{pending.ID, filled.ID} {
		if _, err := old.CreateCycle(id, 95000); err != nil {
			t.Fatal(err)
		}
	}
	if err := old.MarkOrderFilled("achat-rempli", 0.0019, 0.18); err != nil {
		t.Fatal(err)
	}
	before, err := old.GetAllCycles()
	if err != nil {
		t.Fatal(err)
	}
	_ = old.Close()

	for range 2 { // la seconde ouverture ne doit rien réappliquer
		db, err := NewDB(path)
		if err != nil {
			t.Fatalf("mise à jour : %v", err)
		}
		after, err := db.GetAllCycles()
		if err != nil || len(after) != len(before) {
			t.Fatalf("%d cycles après mise à jour, %d attendus (%v)", len(after), len(before), err)
		}
		for i := range after {
			a, b := after[i], before[i]
			if a.ID != b.ID || a.Status != b.Status || a.TargetPrice != b.TargetPrice ||
				a.BuyOrder.ExternalID != b.BuyOrder.ExternalID || a.BuyOrder.Amount != b.BuyOrder.Amount ||
				a.BuyOrder.Status != b.BuyOrder.Status || !a.CreatedAt.Equal(b.CreatedAt) {
				t.Errorf("cycle modifié :\navant %+v\naprès %+v", b, a)
			}
		}
		if paused, err := db.IsPaused(); err != nil || paused {
			t.Errorf("pause = %v, %v ; faux attendu", paused, err)
		}
		if open, err := db.GetOpenIntents(); err != nil || len(open) != 0 {
			t.Errorf("intentions ouvertes : %v, %v", open, err)
		}
		_ = db.Close()
	}
}

// Le bot et la WebUI démarrent ensemble et migrent la même base.
func TestConcurrentUpgrade(t *testing.T) {
	path := filepath.Join(t.TempDir(), "bot.db")
	_ = openAtMigration(t, path, 20).Close()
	errs := make(chan error, 2)
	for range 2 {
		go func() {
			db, err := NewDB(path)
			if err == nil {
				_, err = db.GetOpenIntents()
				_ = db.Close()
			}
			errs <- err
		}()
	}
	for range 2 {
		select {
		case err := <-errs:
			if err != nil {
				t.Errorf("migration simultanée : %v", err)
			}
		case <-time.After(20 * time.Second):
			t.Fatal("migration bloquée")
		}
	}
}
