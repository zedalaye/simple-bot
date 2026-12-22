package relay

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// Un relay compromis ne doit pas pouvoir faire rejouer le POST du bot ailleurs,
// par exemple vers la WebUI sur le réseau Docker commun.
func TestRelayRedirectIsNotFollowed(t *testing.T) {
	var hits atomic.Int32
	internal := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
	}))
	defer internal.Close()

	for _, code := range []int{301, 302, 303, 307, 308} {
		relay := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, internal.URL+"/api/buy", code)
		}))
		c := New(Config{URL: relay.URL, Token: "t", Instance: "okx", Interval: time.Hour}, newFakeSource())
		if c.sendSnapshot(false) {
			t.Errorf("%d : snapshot considéré comme transmis malgré la redirection", code)
		}
		relay.Close()
	}
	if n := hits.Load(); n != 0 {
		t.Fatalf("%d requête(s) reçue(s) par le service interne, want 0", n)
	}
}

// Une réponse démesurée est refusée sans être lue en entier, et ses commandes ne
// sont pas exécutées.
func TestRelayOversizedReplyIsRejected(t *testing.T) {
	relay := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"commands":[{"id":"c1","action":"pause"}],"x":"` +
			strings.Repeat("a", 2*(64<<10)) + `"}`))
	}))
	defer relay.Close()

	src := newFakeSource()
	c := New(Config{URL: relay.URL, Instance: "okx", Interval: time.Hour}, src)
	if c.sendSnapshot(false) {
		t.Error("réponse démesurée acceptée")
	}
	if p, _ := src.counts(); p != 0 {
		t.Errorf("%d pause(s) exécutée(s), want 0", p)
	}
}
