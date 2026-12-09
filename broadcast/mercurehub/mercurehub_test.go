package mercurehub_test

import (
	"bufio"
	"context"
	"encoding/json/v2"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	bolt "go.etcd.io/bbolt"

	laravel "go.laravel.com"
	"go.laravel.com/broadcast"
	"go.laravel.com/broadcast/mercurehub"
	"go.laravel.com/config"
	"go.laravel.com/laraveltest"
)

const secret = "a-secret-long-enough-to-sign-hs256-tokens"

func hubConfig(t *testing.T, appURL string) *config.Config {
	t.Helper()

	cfg := laraveltest.Config()
	cfg.App.URL = appURL
	cfg.App.BasePath = t.TempDir()
	cfg.Broadcasting.Connection = "mercure"
	connection := cfg.Broadcasting.Connections["mercure"]
	connection.Secret = secret
	cfg.Broadcasting.Connections["mercure"] = connection

	return cfg
}

func newApp(t *testing.T, cfg *config.Config, hub mercurehub.Package) *laravel.App {
	t.Helper()

	app, err := laravel.New(laravel.Options{Config: cfg, Packages: []laravel.Package{hub}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { app.Close() })

	return app
}

// serve starts an application serving its hub, and returns it with its URL.
func serve(t *testing.T, hub mercurehub.Package, change ...func(cfg *config.Config)) (*laravel.App, string) {
	t.Helper()

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	base := "http://" + listener.Addr().String()
	cfg := hubConfig(t, base)
	for _, change := range change {
		change(cfg)
	}
	app := newApp(t, cfg, hub)
	server := httptest.NewUnstartedServer(app)
	server.Listener = listener
	server.Start()
	t.Cleanup(server.Close)

	return app, base
}

func topic(channel string) string {
	return "https://laravel.alt/echo/channel/" + url.QueryEscape(channel)
}

// subscribe opens the hub's event stream for the topics, and returns a
// function reading the data of its next event.
func subscribe(t *testing.T, base string, cookie *http.Cookie, header http.Header, topics ...string) func() string {
	t.Helper()

	query := url.Values{"match": topics}
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, base+"/.well-known/mercure?"+query.Encode(), nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header = header.Clone()
	if req.Header == nil {
		req.Header = http.Header{}
	}
	if cookie != nil {
		req.AddCookie(cookie)
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { res.Body.Close() })
	if res.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(res.Body)
		t.Fatalf("subscribing answered %d: %s", res.StatusCode, body)
	}
	lines := bufio.NewReader(res.Body)

	return func() string {
		t.Helper()

		events := make(chan string, 1)
		go func() {
			var data []string
			for {
				line, err := lines.ReadString('\n')
				if err != nil {
					events <- "error: " + err.Error()

					return
				}
				line = strings.TrimSuffix(line, "\n")
				switch {
				case line == "" && len(data) > 0:
					events <- strings.Join(data, "\n")

					return
				case strings.HasPrefix(line, "data: "):
					data = append(data, strings.TrimPrefix(line, "data: "))
				}
			}
		}()
		select {
		case event := <-events:
			return event
		case <-time.After(5 * time.Second):
			t.Fatal("no event arrived")

			return ""
		}
	}
}

// grant returns the subscriber cookie the application grants for the
// subscriptions.
func grant(t *testing.T, app *laravel.App, subscriptions ...broadcast.Subscription) *http.Cookie {
	t.Helper()

	granted, err := broadcast.From(app.Context(t.Context())).AuthorizeMercure("127.0.0.1", "1", subscriptions)
	if err != nil {
		t.Fatal(err)
	}

	return granted.Cookie
}

func send(t *testing.T, app *laravel.App, channel broadcast.Channel) {
	t.Helper()

	ctx := app.Context(t.Context())
	if err := broadcast.From(ctx).SendNow(ctx, channel, "OrderShipped", map[string]int{"id": 42}); err != nil {
		t.Fatal(err)
	}
}

func TestTheApplicationsHubDeliversItsBroadcasts(t *testing.T) {
	app, base := serve(t, mercurehub.Package{})
	next := subscribe(t, base, nil, nil, topic("news"))

	send(t, app, broadcast.Public("news"))

	if event := next(); event != `{"channels":["news"],"event":"OrderShipped","payload":{"id":42}}` {
		t.Errorf("the subscriber received %s", event)
	}
}

func TestAnotherProcessPublishesToTheHubOverHTTP(t *testing.T) {
	_, base := serve(t, mercurehub.Package{})
	next := subscribe(t, base, nil, nil, topic("news"))

	// A queue worker builds its own application, which doesn't serve the hub.
	worker := newApp(t, hubConfig(t, base), mercurehub.Package{})
	send(t, worker, broadcast.Public("news"))

	if event := next(); !strings.Contains(event, `"event":"OrderShipped"`) {
		t.Errorf("the subscriber received %s", event)
	}
}

func TestOnlyGrantedSubscribersReceivePrivateBroadcasts(t *testing.T) {
	app, base := serve(t, mercurehub.Package{})
	cookie := grant(t, app, broadcast.Subscription{Name: "private-orders.42", Channel: broadcast.Private("orders.42")})
	granted := subscribe(t, base, cookie, nil, topic("private-orders.42"), topic("news"))
	guest := subscribe(t, base, nil, nil, topic("private-orders.42"), topic("news"))

	send(t, app, broadcast.Private("orders.42"))
	send(t, app, broadcast.Public("news"))

	if event := granted(); !strings.Contains(event, `"channels":["private-orders.42"]`) {
		t.Errorf("the granted subscriber received %s first", event)
	}
	if event := guest(); !strings.Contains(event, `"channels":["news"]`) {
		t.Errorf("the guest received %s first, want only the public broadcast", event)
	}
}

func TestPresenceChannelsListTheirMembers(t *testing.T) {
	app, base := serve(t, mercurehub.Package{})
	cookie := grant(t, app, broadcast.Subscription{
		Name:    "presence-teams.7",
		Channel: broadcast.Presence("teams.7"),
		Member:  &broadcast.Member{ID: "1", Info: map[string]string{"name": "Taylor"}},
	})
	subscribe(t, base, cookie, nil, topic("presence-teams.7"))

	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, base+"/.well-known/mercure/subscriptions/exact/"+strings.ReplaceAll(url.QueryEscape(topic("presence-teams.7")), "+", "%20"), nil)
	if err != nil {
		t.Fatal(err)
	}
	req.AddCookie(cookie)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	var members struct {
		Subscriptions []struct {
			Payload map[string]any `json:"payload"`
		} `json:"subscriptions"`
	}
	if err := json.UnmarshalRead(res.Body, &members); err != nil || res.StatusCode != http.StatusOK {
		t.Fatalf("the subscriptions API answered %d: %v", res.StatusCode, err)
	}
	if len(members.Subscriptions) != 1 || members.Subscriptions[0].Payload["user_id"] != "1" {
		t.Errorf("the channel's members are %+v", members.Subscriptions)
	}
}

func TestSubscribersSendClientEventsWithTheirCookie(t *testing.T) {
	app, base := serve(t, mercurehub.Package{})
	cookie := grant(t, app, broadcast.Subscription{Name: "private-orders.42", Channel: broadcast.Private("orders.42")})
	whisper := "https://laravel.alt/echo/whisper/" + url.QueryEscape("private-orders.42")
	next := subscribe(t, base, cookie, nil, whisper)

	form := url.Values{"topic": {whisper}, "data": {`{"event":"typing"}`}, "private": {"on"}}
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, base+"/.well-known/mercure", strings.NewReader(form.Encode()))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Origin", base)
	req.AddCookie(cookie)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(res.Body)
	res.Body.Close()
	if res.StatusCode != http.StatusOK {
		t.Fatalf("the client event was refused with %d: %s", res.StatusCode, body)
	}

	if event := next(); event != `{"event":"typing"}` {
		t.Errorf("the subscriber received %s", event)
	}
}

func TestTheHubReplaysWhatAReconnectingBrowserMissed(t *testing.T) {
	app, base := serve(t, mercurehub.Package{})
	// The browser has reconnected once, so the hub runs in this process.
	subscribe(t, base, nil, nil, topic("news"))
	send(t, app, broadcast.Public("news"))

	next := subscribe(t, base, nil, http.Header{"Last-Event-ID": {"earliest"}}, topic("news"))

	if event := next(); !strings.Contains(event, `"event":"OrderShipped"`) {
		t.Errorf("the reconnecting subscriber received %s", event)
	}
}

func TestAReconnectingBrowserMissesBroadcastsUnlessTheHubKeepsHistory(t *testing.T) {
	for _, test := range []struct {
		history int
		replays bool
	}{{-1, false}, {0, true}} {
		t.Run(fmt.Sprintf("history %d", test.history), func(t *testing.T) {
			t.Parallel()

			// The hub ends a stream its dispatch timeout, five seconds, before the cookie expires.
			app, base := serve(t, mercurehub.Package{History: test.history}, func(cfg *config.Config) {
				connection := cfg.Broadcasting.Connections["mercure"]
				connection.Mercure.SubscribeExpiration = 7 * time.Second
				cfg.Broadcasting.Connections["mercure"] = connection
			})
			news := broadcast.Subscription{Name: "news", Channel: broadcast.Public("news")}
			events := open(t, base, grant(t, app, news), "")
			send(t, app, broadcast.Public("news"))
			id, _ := events(5 * time.Second)
			if id == "" {
				t.Fatal("the first broadcast didn't arrive")
			}
			if _, data := events(5 * time.Second); data != "" {
				t.Fatalf("the stream received %s instead of ending", data)
			}

			send(t, app, broadcast.Public("news"))
			_, data := open(t, base, grant(t, app, news), id)(time.Second)

			if replayed := data != ""; replayed != test.replays {
				t.Errorf("the reconnecting browser received %q", data)
			}
		})
	}
}

// open subscribes to the news channel with cookie, resuming after
// lastEventID, and returns a function reading the next event's ID and data,
// which are empty when the stream ends or nothing arrives in time.
func open(t *testing.T, base string, cookie *http.Cookie, lastEventID string) func(wait time.Duration) (string, string) {
	t.Helper()

	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, base+"/.well-known/mercure?"+url.Values{"match": {topic("news")}}.Encode(), nil)
	if err != nil {
		t.Fatal(err)
	}
	req.AddCookie(cookie)
	if lastEventID != "" {
		req.Header.Set("Last-Event-ID", lastEventID)
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { res.Body.Close() })
	lines := bufio.NewReader(res.Body)
	type event struct{ id, data string }
	events := make(chan event)
	go func() {
		defer close(events)
		var current event
		for {
			line, err := lines.ReadString('\n')
			if err != nil {
				return
			}
			switch line = strings.TrimSuffix(line, "\n"); {
			case line == "" && current.data != "":
				events <- current
				current = event{}
			case strings.HasPrefix(line, "id: "):
				current.id = strings.TrimPrefix(line, "id: ")
			case strings.HasPrefix(line, "data: "):
				current.data = strings.TrimPrefix(line, "data: ")
			}
		}
	}()

	return func(wait time.Duration) (string, string) {
		select {
		case e := <-events:
			return e.id, e.data
		case <-time.After(wait):
			return "", ""
		}
	}
}

func TestOnlyOneProcessServesAHubWithHistory(t *testing.T) {
	dir := t.TempDir()
	shared := func(cfg *config.Config) { cfg.App.BasePath = dir }
	_, first := serve(t, mercurehub.Package{}, shared)
	subscribe(t, first, nil, nil, topic("news"))

	// Another server of the same application, such as during a deploy.
	_, second := serve(t, mercurehub.Package{}, shared)
	res, err := http.Get(second + "/.well-known/mercure?" + url.Values{"match": {topic("news")}}.Encode())
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != http.StatusServiceUnavailable {
		t.Errorf("the second server answered %d while the first held the history", res.StatusCode)
	}
}

func TestClosingTheApplicationReleasesTheHistory(t *testing.T) {
	dir := t.TempDir()
	shared := func(cfg *config.Config) { cfg.App.BasePath = dir }
	app, first := serve(t, mercurehub.Package{}, shared)
	subscribe(t, first, nil, nil, topic("news"))
	if err := app.Close(); err != nil {
		t.Fatal(err)
	}

	_, second := serve(t, mercurehub.Package{}, shared)
	subscribe(t, second, nil, nil, topic("news"))
}

func TestTheHubServesAnIPv6Address(t *testing.T) {
	listener, err := net.Listen("tcp", "[::1]:0")
	if err != nil {
		t.Skip("IPv6 isn't available:", err)
	}
	base := "http://" + listener.Addr().String()
	app := newApp(t, hubConfig(t, base), mercurehub.Package{})
	server := httptest.NewUnstartedServer(app)
	server.Listener = listener
	server.Start()
	t.Cleanup(server.Close)

	subscribe(t, base, nil, nil, topic("news"))
}

func TestTheSubscribeSecretCantPublishWithoutClientEvents(t *testing.T) {
	_, base := serve(t, mercurehub.Package{}, func(cfg *config.Config) {
		connection := cfg.Broadcasting.Connections["mercure"]
		connection.Mercure.SubscribeSecret = "another-secret-long-enough-for-hs256-tokens"
		connection.Mercure.DisableClientEvents = true
		cfg.Broadcasting.Connections["mercure"] = connection
	})

	token := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.MapClaims{
		"iss": base, "aud": base + "/.well-known/mercure", "exp": time.Now().Add(time.Minute).Unix(),
		"authorization_details": []any{map[string]any{
			"type": "https://mercure.rocks/authorization-detail", "actions": []string{"publish"}, "topics": []any{map[string]string{"match": "*"}},
		}},
	})
	token.Header["typ"] = "at+jwt"
	signed, err := token.SignedString([]byte("another-secret-long-enough-for-hs256-tokens"))
	if err != nil {
		t.Fatal(err)
	}
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, base+"/.well-known/mercure", strings.NewReader(url.Values{"topic": {topic("news")}, "data": {"forged"}}.Encode()))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Authorization", "Bearer "+signed)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != http.StatusUnauthorized {
		t.Errorf("a token signed with the subscribe secret published with %d", res.StatusCode)
	}
}

func TestAHubThatFailsToStartReleasesItsHistory(t *testing.T) {
	dir := t.TempDir()
	shared := func(cfg *config.Config) { cfg.App.BasePath = dir }
	// The hub refuses a PEM key for an HMAC algorithm after opening its history.
	app, first := serve(t, mercurehub.Package{}, shared, func(cfg *config.Config) {
		connection := cfg.Broadcasting.Connections["mercure"]
		connection.Secret = "-----BEGIN PUBLIC KEY----- not an HMAC secret"
		cfg.Broadcasting.Connections["mercure"] = connection
	})
	res, err := http.Get(first + "/.well-known/mercure?" + url.Values{"match": {topic("news")}}.Encode())
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("the hub with a PEM secret answered %d", res.StatusCode)
	}
	app.Close()
	if db, err := bolt.Open(filepath.Join(dir, "storage", "framework", "mercure.db"), 0o600, &bolt.Options{Timeout: 200 * time.Millisecond}); err != nil {
		t.Errorf("the history is still locked: %v", err)
	} else {
		db.Close()
	}

	_, second := serve(t, mercurehub.Package{}, shared)
	subscribe(t, second, nil, nil, topic("news"))
}

func TestShutdownClosesTheHubsStreams(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := listener.Addr().String()
	listener.Close()
	cfg := hubConfig(t, "http://"+addr)
	cfg.Server.ShutdownTimeout = time.Minute
	app := newApp(t, cfg, mercurehub.Package{})

	ctx, cancel := context.WithCancel(t.Context())
	served := make(chan error, 1)
	go func() { served <- app.Serve(ctx, addr) }()
	for range 50 {
		if conn, err := net.Dial("tcp", addr); err == nil {
			conn.Close()

			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	subscribe(t, "http://"+addr, nil, nil, topic("news"))

	cancel()
	select {
	case err := <-served:
		if err != nil {
			t.Errorf("Serve returned %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("an open stream held the shutdown up")
	}
}

func TestTheHubNeedsAMercureConnection(t *testing.T) {
	cfg := hubConfig(t, "http://127.0.0.1")
	cfg.Broadcasting.Connections["mercure"] = config.BroadcastConnection{Driver: "log"}
	_, err := laravel.New(laravel.Options{Config: cfg, Packages: []laravel.Package{mercurehub.Package{}}})
	if err == nil || !strings.Contains(err.Error(), "mercure driver") {
		t.Errorf("New returned %v, want the connection's problem", err)
	}
}
