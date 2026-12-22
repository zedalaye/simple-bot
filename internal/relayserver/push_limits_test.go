package relayserver

import (
	"context"
	"crypto/ecdh"
	"crypto/rand"
	"crypto/tls"
	"encoding/base64"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"bot/internal/relay/contract"
)

// Le relay ne doit émettre de requête que vers un service de push connu.
func TestPushSubscribeOnlyAcceptsKnownServices(t *testing.T) {
	store, ts := newPushServer(t)
	subscribe := func(endpoint string) int {
		resp, _ := do(t, ts, "POST", "/api/push/subscribe", apiToken, testSubscription(endpoint))
		return resp.StatusCode
	}

	for _, endpoint := range []string{
		"http://fcm.googleapis.com/fcm/send/a",
		"https://169.254.169.254/latest/meta-data",
		"https://localhost/x",
		"https://127.0.0.1:9000/ingest/event",
		"https://attaquant.example/x",
		"https://fcm.googleapis.com.attaquant.example/x",
		"https://xpush.apple.com/x",
		"https://fcm.googleapis.com@attaquant.example/x",
		"https://u:p@fcm.googleapis.com/x",
		"https://fcm.googleapis.com:8443/x",
		"//fcm.googleapis.com/x",
		"https://fcm.googleapis.com/" + strings.Repeat("a", maxEndpointLen),
	} {
		if code := subscribe(endpoint); code != http.StatusBadRequest {
			t.Errorf("%.60s : statut %d, want 400", endpoint, code)
		}
	}
	if n := len(store.Subscriptions()); n != 0 {
		t.Fatalf("%d abonnement(s) enregistré(s) malgré le refus", n)
	}

	for _, endpoint := range []string{
		"https://fcm.googleapis.com/fcm/send/a",
		"https://updates.push.services.mozilla.com/wpush/v2/a",
		"https://web.push.apple.com/a",
		"https://wns2-par02p.notify.windows.com/w/?token=a",
	} {
		if code := subscribe(endpoint); code != http.StatusCreated {
			t.Errorf("%s : statut %d, want 201", endpoint, code)
		}
	}
}

// Un abonnement douteux déjà sur disque n'est pas rechargé.
func TestStoredSubscriptionsAreFiltered(t *testing.T) {
	path := filepath.Join(t.TempDir(), SubscriptionsFileName)
	data := fmt.Sprintf(`{"vapid_public_key":%q,"subscriptions":[
		{"endpoint":"https://attaquant.example/x","keys":{"auth":"a","p256dh":"b"}},
		{"endpoint":"https://fcm.googleapis.com/fcm/send/a","keys":{"auth":"a","p256dh":"b"}}]}`, testVAPIDPublic)
	if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
	got := persistentStore(t, path, testVAPIDPublic).Subscriptions()
	if len(got) != 1 || !strings.Contains(got[0].Endpoint, "fcm.googleapis.com") {
		t.Errorf("abonnements rechargés : %+v", got)
	}
}

func TestStoreIsBounded(t *testing.T) {
	store, ts := newPushServer(t)
	for i := range maxSubscriptions + 1 {
		resp, _ := do(t, ts, "POST", "/api/push/subscribe", apiToken,
			testSubscription(fmt.Sprintf("https://fcm.googleapis.com/fcm/send/%d", i)))
		want := http.StatusCreated
		if i == maxSubscriptions {
			want = http.StatusConflict
		}
		if resp.StatusCode != want {
			t.Fatalf("abonnement %d : statut %d, want %d", i, resp.StatusCode, want)
		}
	}
	if n := len(store.Subscriptions()); n != maxSubscriptions {
		t.Errorf("%d abonnements", n)
	}

	for range 3 * maxCommands {
		do(t, ts, "POST", "/api/commands", apiToken, map[string]string{"instance": "okx", "action": "pause"})
	}
	if n := len(store.Commands("okx")); n != maxCommands {
		t.Errorf("%d commandes conservées, want %d", n, maxCommands)
	}

	for i := range 3 * maxInstances {
		do(t, ts, "POST", "/api/commands", apiToken, map[string]string{"instance": fmt.Sprint("x", i), "action": "pause"})
	}
	if n := len(store.Instances()); n != maxInstances {
		t.Errorf("%d instances, want %d", n, maxInstances)
	}
	// Le bot déjà connu n'en souffre pas.
	resp, _ := do(t, ts, "POST", "/ingest/snapshot", ingestToken, map[string]string{"instance": "okx"})
	if resp.StatusCode != http.StatusOK {
		t.Errorf("snapshot du bot connu : statut %d", resp.StatusCode)
	}
}

// pushService dirige tous les envois du relay vers un faux service de push.
func pushService(t *testing.T, p *Pusher, h http.HandlerFunc) {
	t.Helper()
	srv := httptest.NewTLSServer(h)
	t.Cleanup(srv.Close)
	p.client.Transport = &http.Transport{
		DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, network, srv.Listener.Addr().String())
		},
		TLSClientConfig: &tls.Config{InsecureSkipVerify: true}, // faux service local
	}
}

func realSubscription(t *testing.T, endpoint string) Subscription {
	t.Helper()
	key, err := ecdh.P256().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return Subscription{Endpoint: endpoint, Keys: PushKeys{
		Auth:   base64.RawURLEncoding.EncodeToString(make([]byte, 16)),
		P256dh: base64.RawURLEncoding.EncodeToString(key.PublicKey().Bytes()),
	}}
}

func newTestPusher() (*Pusher, *Store) {
	store := NewStore()
	return NewPusher(PushConfig{PublicKey: testVAPIDPublic, PrivateKey: testVAPIDPrivate, Subscriber: "mailto:t@example.com"}, store), store
}

// Un service muet n'empêche ni ne retarde les autres, et finit par être lâché.
func TestSlowPushServiceDoesNotBlockOthers(t *testing.T) {
	p, store := newTestPusher()
	if p.client.Timeout <= 0 || p.client.Timeout > 30*time.Second {
		t.Fatalf("délai maximal des envois : %v", p.client.Timeout)
	}
	p.client.Timeout = 500 * time.Millisecond

	delivered := make(chan struct{}, 10)
	release := make(chan struct{})
	pushService(t, p, func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "muet") {
			<-release
			return
		}
		delivered <- struct{}{}
		w.WriteHeader(http.StatusCreated)
	})
	t.Cleanup(func() { close(release) }) // avant la fermeture du serveur
	for _, name := range []string{"muet-1", "muet-2", "muet-3", "ok"} {
		_ = store.AddSubscription(realSubscription(t, "https://fcm.googleapis.com/fcm/send/"+name))
	}

	start := time.Now()
	p.Broadcast(contract.Event{Instance: "okx", Title: "x"})
	if d := time.Since(start); d > 1200*time.Millisecond {
		t.Errorf("diffusion en %v : les envois muets s'additionnent", d)
	}
	if len(delivered) != 1 {
		t.Errorf("%d notification(s) remise(s), want 1", len(delivered))
	}
}

func TestPushRedirectIsNotFollowed(t *testing.T) {
	p, store := newTestPusher()
	var hits atomic.Int32
	pushService(t, p, func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		http.Redirect(w, r, "https://interne.example/admin", http.StatusTemporaryRedirect)
	})
	_ = store.AddSubscription(realSubscription(t, "https://fcm.googleapis.com/fcm/send/a"))
	p.Broadcast(contract.Event{Instance: "okx", Title: "x"})
	if n := hits.Load(); n != 1 {
		t.Errorf("%d requêtes, want 1 (redirection suivie)", n)
	}
}
