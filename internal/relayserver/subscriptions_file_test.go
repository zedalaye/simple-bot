package relayserver

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func testSubscription(endpoint string) Subscription {
	return Subscription{
		Endpoint: endpoint,
		Keys:     PushKeys{Auth: "YXV0aA", P256dh: "cDI1NmRo"},
	}
}

// persistentStore simule un démarrage du relay sur un dossier de données.
func persistentStore(t *testing.T, path, vapidKey string) *Store {
	t.Helper()
	store := NewStore()
	if err := store.PersistSubscriptions(path, vapidKey, apiToken); err != nil {
		t.Fatalf("PersistSubscriptions : %v", err)
	}
	return store
}

// Le cœur du correctif : un redéploiement (nouveau store sur le même fichier)
// retrouve les abonnements, désinscriptions comprises.
func TestSubscriptionsSurviveRestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), SubscriptionsFileName)

	first := persistentStore(t, path, testVAPIDPublic)
	first.AddSubscription(testSubscription("https://fcm.googleapis.com/fcm/send/a"))
	first.AddSubscription(testSubscription("https://fcm.googleapis.com/fcm/send/b"))
	first.RemoveSubscription("https://fcm.googleapis.com/fcm/send/b")

	second := persistentStore(t, path, testVAPIDPublic)
	got := second.Subscriptions()
	if len(got) != 1 || got[0].Endpoint != "https://fcm.googleapis.com/fcm/send/a" {
		t.Fatalf("abonnements après redémarrage = %+v, want seulement …/a", got)
	}
	if got[0].Keys.Auth != "YXV0aA" || got[0].Keys.P256dh != "cDI1NmRo" {
		t.Errorf("clés perdues au rechargement : %+v", got[0].Keys)
	}
	if got[0].CreatedAt.IsZero() {
		t.Error("date d'abonnement perdue au rechargement")
	}
}

// Avec une autre paire VAPID, les abonnements enregistrés sont inutilisables :
// on les écarte plutôt que d'échouer sur chaque envoi.
func TestSubscriptionsDroppedWhenVAPIDKeyChanges(t *testing.T) {
	path := filepath.Join(t.TempDir(), SubscriptionsFileName)

	first := persistentStore(t, path, testVAPIDPublic)
	first.AddSubscription(testSubscription("https://fcm.googleapis.com/fcm/send/a"))

	second := persistentStore(t, path, "une-autre-cle")
	if got := second.Subscriptions(); len(got) != 0 {
		t.Fatalf("%d abonnement(s) conservé(s) malgré le changement de clé, want 0", len(got))
	}

	// Le fichier est réécrit sous la nouvelle clé : un réabonnement survit au
	// redémarrage suivant.
	second.AddSubscription(testSubscription("https://fcm.googleapis.com/fcm/send/c"))
	third := persistentStore(t, path, "une-autre-cle")
	if got := third.Subscriptions(); len(got) != 1 {
		t.Fatalf("%d abonnement(s) après réabonnement, want 1", len(got))
	}
}

// Changer le jeton d'API écarte les abonnements pris avec l'ancien ; un fichier d'une
// version antérieure, qui ne dit pas quel jeton a servi, est conservé une fois.
func TestSubscriptionsDroppedWhenAPITokenChanges(t *testing.T) {
	path := filepath.Join(t.TempDir(), SubscriptionsFileName)
	open := func(token string) int {
		store := NewStore()
		if err := store.PersistSubscriptions(path, testVAPIDPublic, token); err != nil {
			t.Fatal(err)
		}
		return len(store.Subscriptions())
	}
	legacy := `{"vapid_public_key":"` + testVAPIDPublic + `","subscriptions":[
		{"endpoint":"https://fcm.googleapis.com/fcm/send/a","keys":{"auth":"a","p256dh":"b"}}]}`
	if err := os.WriteFile(path, []byte(legacy), 0o600); err != nil {
		t.Fatal(err)
	}

	if n := open("premier"); n != 1 {
		t.Errorf("fichier antérieur : %d abonnement(s), want 1", n)
	}
	if n := open("premier"); n != 1 {
		t.Errorf("même jeton : %d abonnement(s), want 1", n)
	}
	if data, _ := os.ReadFile(path); strings.Contains(string(data), "premier") {
		t.Error("jeton écrit en clair")
	}
	if n := open("second"); n != 0 {
		t.Errorf("jeton changé : %d abonnement(s), want 0", n)
	}
	if n := open("premier"); n != 0 {
		t.Errorf("retour à l'ancien jeton : %d abonnement(s), want 0", n)
	}
}

// L'application renvoie son abonnement à chaque ouverture : il ne doit ni se
// dupliquer ni perdre sa date d'origine.
func TestResubscribeKeepsCreationDate(t *testing.T) {
	path := filepath.Join(t.TempDir(), SubscriptionsFileName)
	store := persistentStore(t, path, testVAPIDPublic)

	sub := testSubscription("https://fcm.googleapis.com/fcm/send/a")
	sub.CreatedAt = time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	store.AddSubscription(sub)
	store.AddSubscription(testSubscription("https://fcm.googleapis.com/fcm/send/a"))

	reloaded := persistentStore(t, path, testVAPIDPublic).Subscriptions()
	if len(reloaded) != 1 || !reloaded[0].CreatedAt.Equal(sub.CreatedAt) {
		t.Fatalf("abonnements = %+v, want 1 daté du %v", reloaded, sub.CreatedAt)
	}

	// Des clés différentes pour le même endpoint, en revanche, remplacent.
	renewed := testSubscription("https://fcm.googleapis.com/fcm/send/a")
	renewed.Keys.Auth = "bm91dmVhdQ"
	store.AddSubscription(renewed)
	if got := persistentStore(t, path, testVAPIDPublic).Subscriptions(); got[0].Keys.Auth != "bm91dmVhdQ" {
		t.Errorf("clés après renouvellement = %+v, want les nouvelles", got[0].Keys)
	}
}

// Premier démarrage : pas de fichier, pas d'erreur, et le fichier est créé
// aussitôt — un volume mal monté doit se voir au démarrage.
func TestPersistSubscriptionsCreatesFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), SubscriptionsFileName)
	persistentStore(t, path, testVAPIDPublic)

	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("fichier non créé au démarrage : %v", err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Errorf("permissions = %o, want 600 (les endpoints valent jeton d'envoi)", perm)
	}
}

func TestPersistSubscriptionsReportsUnwritableDir(t *testing.T) {
	path := filepath.Join(t.TempDir(), "absent", SubscriptionsFileName)
	store := NewStore()
	if err := store.PersistSubscriptions(path, testVAPIDPublic, apiToken); err == nil {
		t.Fatal("aucune erreur pour un dossier inexistant")
	}
	// Le store reste utilisable, en mémoire.
	store.AddSubscription(testSubscription("https://fcm.googleapis.com/fcm/send/a"))
	if got := store.Subscriptions(); len(got) != 1 {
		t.Errorf("%d abonnement(s) en mémoire, want 1", len(got))
	}
}

// Un fichier illisible est mis de côté : la persistance repart à vide au lieu
// de rester désactivée à chaque redéploiement.
func TestPersistSubscriptionsSetsCorruptFileAside(t *testing.T) {
	path := filepath.Join(t.TempDir(), SubscriptionsFileName)
	if err := os.WriteFile(path, []byte("{pas du json"), 0o600); err != nil {
		t.Fatal(err)
	}

	store := persistentStore(t, path, testVAPIDPublic)
	if got := store.Subscriptions(); len(got) != 0 {
		t.Fatalf("%d abonnement(s) tiré(s) d'un fichier corrompu, want 0", len(got))
	}
	if _, err := os.Stat(path + ".corrupt"); err != nil {
		t.Errorf("fichier corrompu non conservé : %v", err)
	}

	store.AddSubscription(testSubscription("https://fcm.googleapis.com/fcm/send/a"))
	if got := persistentStore(t, path, testVAPIDPublic).Subscriptions(); len(got) != 1 {
		t.Errorf("%d abonnement(s) après redémarrage, want 1", len(got))
	}
}
