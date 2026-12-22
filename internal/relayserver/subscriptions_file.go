package relayserver

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"bot/internal/logger"
)

// SubscriptionsFileName : nom du fichier des abonnements dans le dossier de
// données du relay (RELAY_DATA_DIR).
const SubscriptionsFileName = "subscriptions.json"

// subscriptionsFile est le format sur disque.
//
// La clé publique VAPID est conservée à côté des abonnements parce que chacun
// d'eux y est lié : le navigateur l'a scellée au moment de s'abonner. Si le
// relay redémarre avec une autre paire, ces abonnements sont inutilisables (le
// service de push refuserait chaque envoi) et c'est à l'application de se
// réabonner — ce qu'elle fait d'elle-même à l'ouverture.
//
// L'empreinte du jeton d'API l'est aussi : changer ce jeton sert à écarter quelqu'un
// qui l'aurait eu, donc aussi les abonnements pris avec.
type subscriptionsFile struct {
	VAPIDPublicKey string         `json:"vapid_public_key"`
	APITokenHash   string         `json:"api_token_hash,omitempty"`
	Subscriptions  []Subscription `json:"subscriptions"`
}

// apiTokenHash : empreinte du jeton d'API, suffisante pour constater qu'il a changé.
func apiTokenHash(token string) string {
	sum := sha256.Sum256([]byte("relay-api-token:" + token))
	return hex.EncodeToString(sum[:])
}

// PersistSubscriptions adosse les abonnements push à un fichier : ceux qu'il
// contient sont rechargés, puis chaque abonnement ou désabonnement le réécrit.
//
// vapidPublicKey est la clé avec laquelle le relay signe ses envois. Les
// abonnements enregistrés sous une autre clé sont écartés au chargement, de même que
// ceux pris avec un autre jeton d'API. Un fichier d'une version antérieure, sans
// empreinte de jeton, est conservé et rattaché au jeton actuel.
//
// Le fichier est réécrit aussitôt : un dossier non inscriptible se révèle au
// démarrage, pas au premier abonnement. En cas d'erreur, le store reste
// utilisable — en mémoire seulement — et l'appelant décide quoi en dire.
func (s *Store) PersistSubscriptions(path, vapidPublicKey, apiToken string) error {
	loaded, err := readSubscriptionsFile(path)
	if err != nil {
		return err
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	s.subsFile = path
	s.vapidKey = vapidPublicKey
	s.tokenHash = apiTokenHash(apiToken)

	switch {
	case loaded == nil:
		// Premier démarrage : rien à recharger.
	case loaded.VAPIDPublicKey != vapidPublicKey:
		logger.Errorf("push: la clé VAPID a changé, %d abonnement(s) enregistré(s) "+
			"sous l'ancienne sont écartés ; l'application se réabonnera à sa prochaine ouverture",
			len(loaded.Subscriptions))
	case loaded.APITokenHash != "" && loaded.APITokenHash != s.tokenHash:
		logger.Warnf("push: le jeton d'API a changé, %d abonnement(s) pris avec l'ancien "+
			"sont écartés ; l'application se réabonnera après reconnexion", len(loaded.Subscriptions))
	default:
		for _, sub := range loaded.Subscriptions {
			if err := sub.validate(); err != nil || len(s.subscriptions) >= maxSubscriptions {
				logger.Errorf("push: abonnement enregistré écarté (%s) : %v", shortEndpoint(sub.Endpoint), err)
				continue
			}
			s.subscriptions[sub.Endpoint] = sub
		}
		logger.Infof("push: %d abonnement(s) rechargé(s) depuis %s", len(s.subscriptions), path)
	}

	return s.writeSubscriptionsLocked()
}

// readSubscriptionsFile retourne nil, sans erreur, si le fichier n'existe pas.
func readSubscriptionsFile(path string) (*subscriptionsFile, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("lecture des abonnements push : %w", err)
	}

	var f subscriptionsFile
	if err := json.Unmarshal(data, &f); err != nil {
		// Écartée plutôt que bloquante : rester en mémoire perdrait aussi les
		// abonnements à venir, à chaque redéploiement. Le fichier est gardé de
		// côté pour examen ; l'application se réabonnera à sa prochaine ouverture.
		aside := path + ".corrupt"
		if rerr := os.Rename(path, aside); rerr != nil {
			return nil, fmt.Errorf("abonnements push illisibles (%s) : %w", path, err)
		}
		logger.Errorf("push: abonnements illisibles, fichier mis de côté (%s) : %v", aside, err)
		return nil, nil
	}
	return &f, nil
}

// saveSubscriptionsLocked réécrit le fichier si la persistance est active.
// Une écriture ratée est journalisée sans faire échouer l'abonnement : il reste
// valable en mémoire jusqu'au prochain redémarrage.
func (s *Store) saveSubscriptionsLocked() {
	if s.subsFile == "" {
		return
	}
	if err := s.writeSubscriptionsLocked(); err != nil {
		logger.Errorf("push: %v", err)
	}
}

// writeSubscriptionsLocked écrit le fichier de façon atomique : un fichier
// temporaire renommé par-dessus l'ancien, pour qu'un arrêt brutal en pleine
// écriture ne laisse jamais un fichier tronqué.
func (s *Store) writeSubscriptionsLocked() error {
	f := subscriptionsFile{
		VAPIDPublicKey: s.vapidKey,
		APITokenHash:   s.tokenHash,
		Subscriptions:  make([]Subscription, 0, len(s.subscriptions)),
	}
	for _, sub := range s.subscriptions {
		f.Subscriptions = append(f.Subscriptions, sub)
	}
	// Ordre stable : deux écritures du même état donnent le même fichier.
	slices.SortFunc(f.Subscriptions, func(a, b Subscription) int {
		return strings.Compare(a.Endpoint, b.Endpoint)
	})

	data, err := json.MarshalIndent(f, "", "  ")
	if err != nil {
		return fmt.Errorf("sérialisation des abonnements push : %w", err)
	}

	tmp, err := os.CreateTemp(filepath.Dir(s.subsFile), ".subscriptions-*.json")
	if err != nil {
		return fmt.Errorf("écriture des abonnements push : %w", err)
	}
	defer os.Remove(tmp.Name()) // sans effet une fois renommé

	// L'endpoint vaut jeton d'envoi : le fichier n'est lisible que du relay
	// (CreateTemp le crée déjà en 0600).
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return fmt.Errorf("écriture des abonnements push : %w", err)
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return fmt.Errorf("écriture des abonnements push : %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("écriture des abonnements push : %w", err)
	}
	if err := os.Rename(tmp.Name(), s.subsFile); err != nil {
		return fmt.Errorf("écriture des abonnements push : %w", err)
	}
	return nil
}
