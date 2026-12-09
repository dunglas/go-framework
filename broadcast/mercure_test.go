package broadcast

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json/v2"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

const mercureSecret = "a-mercure-secret-of-at-least-32-bytes"

// mercureToken checks token's signature with mercureSecret and returns its
// claims.
func mercureToken(t *testing.T, token string) map[string]any {
	t.Helper()
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		t.Fatalf("%q isn't a JWT", token)
	}
	mac := hmac.New(sha256.New, []byte(mercureSecret))
	mac.Write([]byte(parts[0] + "." + parts[1]))
	if base64.RawURLEncoding.EncodeToString(mac.Sum(nil)) != parts[2] {
		t.Fatalf("the token %q isn't signed with the secret", token)
	}
	header, _ := base64.RawURLEncoding.DecodeString(parts[0])
	if want := `{"alg":"HS256","typ":"at+jwt"}`; string(header) != want {
		t.Errorf("the token's header is %s, want %s", header, want)
	}
	payload, _ := base64.RawURLEncoding.DecodeString(parts[1])
	var claims map[string]any
	if err := json.Unmarshal(payload, &claims); err != nil {
		t.Fatal(err)
	}

	return claims
}

func TestMercureTopicsEncodeChannelNamesIntoASinglePathSegment(t *testing.T) {
	m := &Mercure{URL: "https://example.com/hub/"}
	for got, want := range map[string]string{
		m.channelTopic("private-orders.1=a@b,c;d/e"): "https://laravel.alt/echo/channel/private-orders.1%3Da%40b%2Cc%3Bd%2Fe",
		m.whisperTopic("presence-room.7"):            "https://laravel.alt/echo/whisper/presence-room.7",
		m.subscriptionPattern("presence-room.7"):     "/hub/subscriptions/:match_type/https%3A%2F%2Flaravel.alt%2Fecho%2Fchannel%2Fpresence-room.7{/:subscriber}?",
	} {
		if got != want {
			t.Errorf("got %s, want %s", got, want)
		}
	}
}

func TestTheMercureAudienceIsTheOriginARequestReachesTheHubOn(t *testing.T) {
	for _, test := range []struct {
		hub              string
		browser          bool
		resourceIdentity string
	}{
		{"http://localhost:3000/.well-known/mercure", false, "http://localhost:3000/.well-known/mercure"},
		{"https://Example.com:443/hub/", false, "https://Example.com:443/.well-known/mercure"},
		{"https://Example.com:443/hub/", true, "https://example.com/.well-known/mercure"},
		{"http://mercure:80/.well-known/mercure", true, "http://mercure/.well-known/mercure"},
		{"http://mercure:8080/.well-known/mercure", true, "http://mercure:8080/.well-known/mercure"},
	} {
		if got := resourceIdentifier(test.hub, test.browser); got != test.resourceIdentity {
			t.Errorf("the audience of %s (browser: %t) is %s, want %s", test.hub, test.browser, got, test.resourceIdentity)
		}
	}
}

func TestMercureValidatesItsSettings(t *testing.T) {
	valid := Mercure{URL: "http://localhost:3000/.well-known/mercure", Secret: mercureSecret}
	if err := valid.Validate(); err != nil {
		t.Fatal(err)
	}
	if got := valid.cookieName(); got != "mercure_access_token" {
		t.Errorf("the cookie name over HTTP is %s", got)
	}
	secure := valid
	secure.PublicURL = "https://example.com/.well-known/mercure"
	if got := secure.cookieName(); got != "__Secure-mercure_access_token" {
		t.Errorf("the cookie name over HTTPS is %s", got)
	}
	if err := secure.Validate(); err != nil {
		t.Errorf("an HTTPS public URL with a __Secure- cookie is invalid: %v", err)
	}

	for name, change := range map[string]func(m *Mercure){
		"a short secret":             func(m *Mercure) { m.Secret = "short" },
		"a short HS512 secret":       func(m *Mercure) { m.Algorithm = "HS512" },
		"a short subscribe secret":   func(m *Mercure) { m.SubscribeSecret = "short" },
		"an unknown algorithm":       func(m *Mercure) { m.Algorithm = "RS256" },
		"an FTP URL":                 func(m *Mercure) { m.URL = "ftp://localhost/.well-known/mercure" },
		"a URL with credentials":     func(m *Mercure) { m.URL = "https://user:pass@localhost/.well-known/mercure" },
		"a public URL with a query":  func(m *Mercure) { m.PublicURL = "https://localhost/.well-known/mercure?jwt=secret" },
		"a cookie name to encode":    func(m *Mercure) { m.CookieName = "mercure%token" },
		"a __Host- cookie":           func(m *Mercure) { m.CookieName = "__Host-mercure" },
		"a __Secure- cookie on HTTP": func(m *Mercure) { m.CookieName = "__Secure-mercure" },
		"a sub-second expiration":    func(m *Mercure) { m.SubscribeExpiration = 500 * time.Millisecond },
	} {
		m := valid
		change(&m)
		if m.Validate() == nil {
			t.Errorf("a connection with %s is valid", name)
		}
	}
}

func TestMercurePublishesOnePrivateUpdatePerGuardedChannel(t *testing.T) {
	var mu sync.Mutex
	var updates []url.Values
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		token, _ := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		claims := mercureToken(t, token)
		if want := "http://" + r.Host + "/.well-known/mercure"; claims["aud"] != want {
			t.Errorf("the publish token's audience is %v, want %s", claims["aud"], want)
		}
		if err := r.ParseForm(); err != nil {
			t.Error(err)
		}
		mu.Lock()
		updates = append(updates, r.PostForm)
		mu.Unlock()
	}))
	t.Cleanup(hub.Close)

	m := &Mercure{URL: hub.URL + "/hub", Secret: mercureSecret, Issuer: "https://example.com"}
	err := m.Publish(t.Context(), Message{
		Name:     "OrderShipped",
		Channels: []Channel{Public("news"), Private("orders.42"), Public("feed"), Presence("teams.7")},
		Data:     []byte(`{"id":42}`),
		Socket:   "0b6f0f6e-1b6e-4c40-9a1d-6a3c0f6f6f6f",
	})
	if err != nil {
		t.Fatal(err)
	}

	type update struct{ topics, data, private string }
	var got []update
	for _, form := range updates {
		got = append(got, update{strings.Join(form["topic"], " "), form.Get("data"), form.Get("private")})
	}
	want := []update{
		{"https://laravel.alt/echo/channel/news https://laravel.alt/echo/channel/feed", `{"channels":["news","feed"],"event":"OrderShipped","payload":{"id":42},"socket":"0b6f0f6e-1b6e-4c40-9a1d-6a3c0f6f6f6f"}`, ""},
		{"https://laravel.alt/echo/channel/private-orders.42", `{"channels":["private-orders.42"],"event":"OrderShipped","payload":{"id":42},"socket":"0b6f0f6e-1b6e-4c40-9a1d-6a3c0f6f6f6f"}`, "on"},
		{"https://laravel.alt/echo/channel/presence-teams.7", `{"channels":["presence-teams.7"],"event":"OrderShipped","payload":{"id":42},"socket":"0b6f0f6e-1b6e-4c40-9a1d-6a3c0f6f6f6f"}`, "on"},
	}
	if !slices.Equal(got, want) {
		t.Errorf("the hub received\n%v\nwant\n%v", got, want)
	}
}

func TestMercureHandsUpdatesToItsHubInsteadOfSendingThem(t *testing.T) {
	hub := &recordingHub{}
	m := &Mercure{URL: "http://127.0.0.1:1/.well-known/mercure", Secret: mercureSecret, Hub: hub}
	err := m.Publish(t.Context(), Message{
		Name:     "OrderShipped",
		Channels: []Channel{Public("news"), Private("orders.42")},
		Data:     []byte(`{"id":42}`),
	})
	if err != nil {
		t.Fatal(err)
	}

	want := []recordedUpdate{
		{"https://laravel.alt/echo/channel/news", `{"channels":["news"],"event":"OrderShipped","payload":{"id":42}}`, false},
		{"https://laravel.alt/echo/channel/private-orders.42", `{"channels":["private-orders.42"],"event":"OrderShipped","payload":{"id":42}}`, true},
	}
	if !slices.Equal(hub.updates, want) {
		t.Errorf("the hub received\n%v\nwant\n%v", hub.updates, want)
	}
}

type recordedUpdate struct {
	topics, data string
	private      bool
}

// recordingHub records the updates a connection hands it.
type recordingHub struct{ updates []recordedUpdate }

func (h *recordingHub) PublishUpdate(_ context.Context, topics []string, data string, private bool) error {
	h.updates = append(h.updates, recordedUpdate{strings.Join(topics, " "), data, private})

	return nil
}

func TestMercureDoesntFollowARedirectThatWouldDropThePublish(t *testing.T) {
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/moved" {
			return
		}
		http.Redirect(w, r, "/moved", http.StatusMovedPermanently)
	}))
	t.Cleanup(hub.Close)

	m := &Mercure{URL: hub.URL + "/.well-known/mercure", Secret: mercureSecret}
	err := m.Publish(t.Context(), Message{Name: "OrderShipped", Channels: []Channel{Public("news")}, Data: []byte(`{}`)})
	if rejected, ok := errors.AsType[*RejectedError](err); !ok || rejected.Status != http.StatusMovedPermanently {
		t.Errorf("Publish returned %v, want the redirect refused", err)
	}
}

func TestMercureKeepsCredentialsOutOfItsErrors(t *testing.T) {
	m := &Mercure{URL: "https://user:example-password@hub.example.com/.well-known/mercure", Secret: mercureSecret}
	if err := m.Validate(); err == nil || strings.Contains(err.Error(), "example-password") {
		t.Errorf("Validate returned %v", err)
	}
}

func TestMercureRefusesEncryptedChannelsBeforePublishingAnything(t *testing.T) {
	hub := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Error("the hub received an update")
	}))
	t.Cleanup(hub.Close)

	m := &Mercure{URL: hub.URL, Secret: mercureSecret}
	err := m.Publish(t.Context(), Message{Name: "OrderShipped", Channels: []Channel{Public("news"), Private("encrypted-orders.42")}, Data: []byte(`{}`)})
	if err == nil || !strings.Contains(err.Error(), "encrypted") {
		t.Errorf("publishing to an encrypted channel returns %v", err)
	}
}

func TestMercureSaysWhyItRefusedABroadcastAndWhetherARetryCanSucceed(t *testing.T) {
	for _, test := range []struct {
		status    int
		permanent bool
	}{
		{http.StatusUnauthorized, true},
		{http.StatusTooManyRequests, false},
		{http.StatusServiceUnavailable, false},
	} {
		hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			http.Error(w, "refused", test.status)
		}))
		m := &Mercure{URL: hub.URL, Secret: mercureSecret}
		err := m.Publish(t.Context(), Message{Name: "OrderShipped", Channels: []Channel{Public("news")}, Data: []byte(`{}`)})
		hub.Close()

		rejected, ok := errors.AsType[*RejectedError](err)
		if !ok || rejected.Status != test.status || rejected.Permanent() != test.permanent || !strings.Contains(err.Error(), "refused") {
			t.Errorf("a %d returns %v", test.status, err)
		}
	}
}

func TestMercureExcludesTheSocketsThatEchosConnectorGenerates(t *testing.T) {
	hub := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	t.Cleanup(hub.Close)
	b := New(Options{Default: "mercure", Connections: map[string]Connection{
		"mercure": &Mercure{URL: hub.URL, Secret: mercureSecret},
		"reverb":  &Reverb{AppID: "app", Key: "key", Secret: "secret", URL: hub.URL},
	}})

	socket := "0b6f0f6e-1b6e-4c40-9a1d-6a3c0f6f6f6f"
	ctx := ExceptSocket(context.Background(), socket)
	if err := b.SendNow(ctx, Public("news"), "OrderShipped", map[string]any{}); err != nil {
		t.Errorf("a Mercure connection refuses the socket %s: %v", socket, err)
	}
	if err := b.Via("reverb").SendNow(ctx, Public("news"), "OrderShipped", map[string]any{}); err == nil {
		t.Errorf("a Reverb connection accepts the socket %s", socket)
	}
	if err := b.SendNow(ExceptSocket(ctx, "a/b"), Public("news"), "OrderShipped", map[string]any{}); err == nil {
		t.Error("a Mercure connection accepts the socket a/b")
	}
}

func TestTheMercureCookieReachesHubsOnTheApplicationsRegistrableDomain(t *testing.T) {
	for _, test := range []struct{ host, hub, domain string }{
		{"example.com", "example.com", ""},
		{"example.com", "mercure.example.com", "example.com"},
		{"app.example.com", "mercure.example.com", "example.com"},
		{"app.example.co.uk", "hub.example.co.uk", "example.co.uk"},
		{"localhost", "localhost", ""},
	} {
		if domain, err := mercureCookieDomain(test.host, test.hub); err != nil || domain != test.domain {
			t.Errorf("the cookie of %s for a hub on %s has the domain %q (%v), want %q", test.host, test.hub, domain, err, test.domain)
		}
	}
	for _, test := range []struct{ host, hub string }{
		{"app.example.co.uk", "hub.other.co.uk"},
		{"example.com", "example.org"},
		{"localhost", "hub.localhost"},
		{"co.uk", "mercure.example.co.uk"},
	} {
		if domain, err := mercureCookieDomain(test.host, test.hub); err == nil {
			t.Errorf("the cookie of %s for a hub on %s has the domain %q", test.host, test.hub, domain)
		}
	}
}

func TestTheMercureCookieNameFollowsTheParsedScheme(t *testing.T) {
	m := &Mercure{URL: "HTTPS://example.com/.well-known/mercure"}
	if got := m.cookieName(); got != "__Secure-mercure_access_token" {
		t.Errorf("the cookie name is %s", got)
	}
}

func TestMercurePublishesPublicChannelsInBatchesOf100(t *testing.T) {
	var mu sync.Mutex
	var batches []int
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		mu.Lock()
		batches = append(batches, len(r.PostForm["topic"]))
		mu.Unlock()
	}))
	t.Cleanup(hub.Close)

	channels := make([]Channel, 150)
	for i := range channels {
		channels[i] = Public("news." + strconv.Itoa(i))
	}
	m := &Mercure{URL: hub.URL, Secret: mercureSecret}
	if err := m.Publish(t.Context(), Message{Name: "OrderShipped", Channels: channels, Data: []byte(`{}`)}); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(batches, []int{100, 50}) {
		t.Errorf("the hub received batches of %v topics", batches)
	}
}
