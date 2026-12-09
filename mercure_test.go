package laravel_test

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json/v2"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"

	laravel "go.laravel.com"
	"go.laravel.com/broadcast"
	"go.laravel.com/config"
	"go.laravel.com/laraveltest"
	"go.laravel.com/routing"
	"go.laravel.com/web"
	"go.laravel.com/webtest"
)

const mercureSecret = "a-mercure-secret-of-at-least-32-bytes"

// mercureConfig is a test configuration that broadcasts through a Mercure
// hub on the application's host.
func mercureConfig() *config.Config {
	cfg := laraveltest.Config()
	cfg.App.URL = "http://example.com"
	cfg.Broadcasting.Connection = "mercure"
	mercure := cfg.Broadcasting.Connections["mercure"]
	mercure.Secret = mercureSecret
	mercure.Mercure.PublicURL = "http://example.com/.well-known/mercure"
	cfg.Broadcasting.Connections["mercure"] = mercure

	return cfg
}

func joinMercure(client *webtest.Client, channels ...string) *webtest.Response {
	return client.PostJSON("/broadcasting/auth", map[string][]string{"channel_names": channels})
}

// assertDenied fails the test unless the response denies exactly the
// channels named, since AssertJSON ignores fields it isn't given.
func assertDenied(t *testing.T, res *webtest.Response, want ...string) {
	t.Helper()
	var denied []string
	for _, channel := range res.JSON[struct {
		Channels []struct {
			Name   string `json:"name"`
			Denied bool   `json:"denied"`
		} `json:"channel_names"`
	}]().Channels {
		if channel.Denied {
			denied = append(denied, channel.Name)
		}
	}
	if !slices.Equal(denied, want) {
		t.Errorf("the response denies %v, want %v", denied, want)
	}
}

// mercureClaims checks the signature of the subscriber cookie's token and
// returns its claims.
func mercureClaims(t *testing.T, cookie *http.Cookie) map[string]any {
	t.Helper()
	if cookie == nil {
		t.Fatal("no subscriber cookie was set")
	}
	parts := strings.Split(cookie.Value, ".")
	if len(parts) != 3 {
		t.Fatalf("the cookie %q doesn't hold a JWT", cookie.Value)
	}
	mac := hmac.New(sha256.New, []byte(mercureSecret))
	mac.Write([]byte(parts[0] + "." + parts[1]))
	if base64.RawURLEncoding.EncodeToString(mac.Sum(nil)) != parts[2] {
		t.Fatal("the cookie's token isn't signed with the secret")
	}
	payload, _ := base64.RawURLEncoding.DecodeString(parts[1])
	var claims map[string]any
	if err := json.Unmarshal(payload, &claims); err != nil {
		t.Fatal(err)
	}

	return claims
}

func TestMercureAuthorizesEveryChannelOfTheConnectorAtOnce(t *testing.T) {
	client := channelsApp(t, mercureConfig(), func(channel *routing.Channels) {
		channel.Private("orders.{order}", func(r *web.Request, _ *channelUser) (bool, error) {
			return r.PathValue("order") == "42", nil
		})
		channel.Presence("teams.{team}", func(r *web.Request, _ *channelUser) (*broadcast.Member, error) {
			return &broadcast.Member{ID: "1", Info: map[string]string{"name": "Taylor"}}, nil
		})
	})
	client = client.ActingAs(&channelUser{ID: 1, Name: "Taylor"})

	res := joinMercure(client.Client, "news", "private-orders.42", "private-orders.7", "presence-teams.7", "private-invoices.1", "private-encrypted-orders.42", "private-orders.42").
		AssertOK().
		AssertHeader("Cache-Control", "no-store, private").
		AssertJSON(map[string]any{
			"channel_names": []map[string]any{
				{"name": "news"},
				{"name": "private-orders.42"},
				{"name": "private-orders.7", "denied": true},
				{"name": "presence-teams.7"},
				{"name": "private-invoices.1", "denied": true},
				{"name": "private-encrypted-orders.42", "denied": true},
			},
			"expires_in":    300,
			"topic_prefix":  "https://laravel.alt/echo/",
			"client_events": true,
		})
	assertDenied(t, res, "private-orders.7", "private-invoices.1", "private-encrypted-orders.42")

	cookie := res.Cookie("mercure_access_token")
	claims := mercureClaims(t, cookie)
	if cookie.Path != "/.well-known/mercure" || cookie.Domain != "" || !cookie.HttpOnly || cookie.Secure || cookie.SameSite != http.SameSiteStrictMode || cookie.MaxAge != 300 {
		t.Errorf("the cookie is %+v", cookie)
	}
	for claim, want := range map[string]any{"iss": "http://example.com", "aud": "http://example.com/.well-known/mercure", "sub": "1", "client_id": "http://example.com"} {
		if claims[claim] != want {
			t.Errorf("the %s claim is %v, want %v", claim, claims[claim], want)
		}
	}
	grants, _ := json.Marshal(claims["authorization_details"], json.Deterministic(true))
	want := `[` +
		`{"actions":["subscribe"],"topics":[{"match":"https://laravel.alt/echo/channel/private-orders.42"}],"type":"https://mercure.rocks/authorization-detail"},` +
		`{"actions":["subscribe"],"payload":{"user_id":"1","user_info":{"name":"Taylor"}},"topics":[{"match":"https://laravel.alt/echo/channel/presence-teams.7"},{"match":"/.well-known/mercure/subscriptions/:match_type/https%3A%2F%2Flaravel.alt%2Fecho%2Fchannel%2Fpresence-teams.7{/:subscriber}?","match_type":"urlpattern"}],"type":"https://mercure.rocks/authorization-detail"},` +
		`{"actions":["subscribe","publish"],"topics":[{"match":"https://laravel.alt/echo/whisper/private-orders.42"},{"match":"https://laravel.alt/echo/whisper/presence-teams.7"}],"type":"https://mercure.rocks/authorization-detail"}` +
		`]`
	if string(grants) != want {
		t.Errorf("the token grants\n%s\nwant\n%s", grants, want)
	}
}

func TestMercureLeavesOutWhispersWhenClientEventsAreDisabled(t *testing.T) {
	cfg := mercureConfig()
	mercure := cfg.Broadcasting.Connections["mercure"]
	mercure.Mercure.DisableClientEvents = true
	cfg.Broadcasting.Connections["mercure"] = mercure
	client := channelsApp(t, cfg, func(channel *routing.Channels) {
		channel.Private("orders.{order}", func(*web.Request, *channelUser) (bool, error) { return true, nil })
	})
	client = client.ActingAs(&channelUser{ID: 1, Name: "Taylor"})

	res := joinMercure(client.Client, "private-orders.42").AssertOK()
	if res.JSON[map[string]any]()["client_events"] != false {
		t.Errorf("the response enables client events: %s", res.Body)
	}
	grants, _ := json.Marshal(mercureClaims(t, res.Cookie("mercure_access_token"))["authorization_details"])
	if strings.Contains(string(grants), "whisper") {
		t.Errorf("the token grants whispers: %s", grants)
	}
}

func TestAHubOnTheApplicationsHostGetsAHostOnlyCookieDespiteTheSessionDomain(t *testing.T) {
	cfg := mercureConfig()
	cfg.Session.Domain = "example.com"
	client := channelsApp(t, cfg, func(*routing.Channels) {})

	if cookie := joinMercure(client.Client, "news").AssertOK().Cookie("mercure_access_token"); cookie == nil || cookie.Domain != "" {
		t.Errorf("the cookie is %+v", cookie)
	}
}

func TestAHubOnASiblingDomainGetsTheCookieOfTheirCommonDomain(t *testing.T) {
	cfg := mercureConfig()
	mercure := cfg.Broadcasting.Connections["mercure"]
	mercure.Mercure.PublicURL = "https://mercure.example.com/hub"
	cfg.Broadcasting.Connections["mercure"] = mercure
	client := channelsApp(t, cfg, func(*routing.Channels) {})

	cookie := joinMercure(client.Client, "news").AssertOK().Cookie("__Secure-mercure_access_token")
	if cookie == nil || cookie.Domain != "example.com" || cookie.Path != "/hub" || !cookie.Secure {
		t.Errorf("the cookie is %+v", cookie)
	}
	if aud := mercureClaims(t, cookie)["aud"]; aud != "https://mercure.example.com/.well-known/mercure" {
		t.Errorf("the audience is %v", aud)
	}

	mercure.Mercure.PublicURL = "https://mercure.example.org/.well-known/mercure"
	cfg.Broadcasting.Connections["mercure"] = mercure
	channelsApp(t, cfg, func(*routing.Channels) {}).PostJSON("/broadcasting/auth", map[string][]string{"channel_names": {"news"}}).AssertInternalServerError()
}

func TestATokenTooLargeForACookieFailsInsteadOfBeingDropped(t *testing.T) {
	client := channelsApp(t, mercureConfig(), func(channel *routing.Channels) {
		channel.Presence("rooms.{room}", func(r *web.Request, _ *channelUser) (*broadcast.Member, error) {
			return &broadcast.Member{ID: "1"}, nil
		})
	})
	client = client.ActingAs(&channelUser{ID: 1, Name: "Taylor"})
	channels := make([]string, 100)
	for i := range channels {
		channels[i] = fmt.Sprintf("presence-rooms.%d", i)
	}

	joinMercure(client.Client, channels...).AssertInternalServerError()
}

func TestMalformedMercureAuthorizationRequestsAreBadRequests(t *testing.T) {
	client := channelsApp(t, mercureConfig(), func(*routing.Channels) {})

	client.PostJSON("/broadcasting/auth", map[string]string{"socket_id": "123.456", "channel_name": "private-orders.42"}).AssertBadRequest()
	client.PostJSON("/broadcasting/auth", map[string]any{"channel_names": "news"}).AssertBadRequest()
	joinMercure(client.Client).AssertBadRequest()
	joinMercure(client.Client, make([]string, 101)...).AssertBadRequest()
}

func TestTheDefaultMercureConnectionMustWork(t *testing.T) {
	cfg := mercureConfig()
	mercure := cfg.Broadcasting.Connections["mercure"]
	mercure.Secret = "short"
	cfg.Broadcasting.Connections["mercure"] = mercure

	if _, err := laravel.New(laravel.Options{Config: cfg}); err == nil || !strings.Contains(err.Error(), "MERCURE_JWT_SECRET") {
		t.Errorf("an application with a short Mercure secret starts, or fails with %v", err)
	}
}

func TestEachMercureChannelCallbackSeesOnlyItsOwnParameters(t *testing.T) {
	client := channelsApp(t, mercureConfig(), func(channel *routing.Channels) {
		channel.Private("orders.{order}", func(*web.Request, *channelUser) (bool, error) { return false, nil })
		channel.Private("teams.{team}", func(r *web.Request, _ *channelUser) (bool, error) {
			return r.PathValue("order") == "" && r.PathValue("team") == "7", nil
		})
	})
	client = client.ActingAs(&channelUser{ID: 1, Name: "Taylor"})

	assertDenied(t, joinMercure(client.Client, "private-orders.42", "private-teams.7").AssertOK(), "private-orders.42")
}

func TestTheCookiesAudienceIsTheOriginBrowsersSend(t *testing.T) {
	cfg := mercureConfig()
	mercure := cfg.Broadcasting.Connections["mercure"]
	mercure.Mercure.PublicURL = "https://Example.com:443/.well-known/mercure"
	cfg.Broadcasting.Connections["mercure"] = mercure
	client := channelsApp(t, cfg, func(*routing.Channels) {})

	cookie := joinMercure(client.Client, "news").AssertOK().Cookie("__Secure-mercure_access_token")
	if aud := mercureClaims(t, cookie)["aud"]; aud != "https://example.com/.well-known/mercure" {
		t.Errorf("the audience is %v", aud)
	}
}

func TestMercureRefusesPrivateChannelsToGuests(t *testing.T) {
	called := false
	client := channelsApp(t, mercureConfig(), func(channel *routing.Channels) {
		channel.Private("orders.{order}", func(*web.Request, *channelUser) (bool, error) {
			called = true

			return true, nil
		})
	})

	res := joinMercure(client.Client, "news", "private-orders.42").AssertOK()
	res.AssertJSON(map[string]any{"channel_names": []map[string]any{{"name": "news"}, {"name": "private-orders.42", "denied": true}}})
	if called {
		t.Error("the channel's callback ran for a guest")
	}
}

func TestMercureAuthorizesPublicChannelsWithoutChannelCallbacks(t *testing.T) {
	client := laraveltest.New(t, laravel.Options{Config: mercureConfig()})

	joinMercure(client.Client, "news").AssertOK().AssertJSON(map[string]any{"channel_names": []map[string]any{{"name": "news"}}})
}

func TestAPackagesMercureConnectionGetsTheAuthorizationRoute(t *testing.T) {
	cfg := mercureConfig()
	cfg.Broadcasting.Connection = "hub"
	client := laraveltest.New(t, laravel.Options{
		Config: cfg,
		Packages: []laravel.Package{registerFunc(func(app *laravel.Registrar) {
			app.BroadcastConnection("hub", &broadcast.Mercure{URL: "http://example.com/.well-known/mercure", Secret: mercureSecret})
		})},
	})

	joinMercure(client.Client, "news").AssertOK()
}
