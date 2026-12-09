package broadcast

import (
	"cmp"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/base64"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"hash"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"golang.org/x/net/publicsuffix"
)

// Mercure publishes broadcasts to a [Mercure] hub, and authorizes
// subscriptions with a cookie that carries the hub's access token, as
// Laravel Echo's mercure connector expects.
//
// [Mercure]: https://mercure.rocks
type Mercure struct {
	// URL is the hub URL the application publishes to, such as
	// "http://localhost:3000/.well-known/mercure".
	URL string
	// PublicURL is the hub URL browsers subscribe to. Empty uses URL.
	PublicURL string
	// Secret signs publish tokens and subscriber cookies, unless
	// PublishSecret or SubscribeSecret replaces it. Keep it on the server.
	Secret string
	// PublishSecret signs publish tokens instead of Secret.
	PublishSecret string
	// SubscribeSecret signs subscriber cookies instead of Secret.
	SubscribeSecret string
	// Algorithm signs the tokens: HS256, HS384, or HS512. Empty uses HS256.
	Algorithm string
	// Issuer is the tokens' iss claim, which the hub must trust. Empty uses
	// URL.
	Issuer string
	// Audience is the tokens' aud claim, for a hub that pins its
	// resource_identifier. Empty uses the origin each token is sent to,
	// followed by /.well-known/mercure, as the hub expects.
	Audience string
	// SubscribeExpiration is how long a subscriber cookie lasts. Zero uses
	// five minutes.
	SubscribeExpiration time.Duration
	// TopicPrefix starts every topic. Empty uses "https://laravel.alt/echo/".
	TopicPrefix string
	// DisableClientEvents stops subscribers from publishing client events.
	DisableClientEvents bool
	// CookieName names the subscriber cookie. Empty uses
	// "__Secure-mercure_access_token" for an HTTPS public URL, and
	// "mercure_access_token" otherwise.
	CookieName string
	// Timeout caps how long each publish request may take. Zero defaults to
	// 10 seconds.
	Timeout time.Duration
	// Client sends the HTTP requests. Nil uses [http.DefaultClient].
	Client *http.Client
	// Hub receives the updates in place of HTTP requests to URL, such as a hub
	// the application serves itself.
	Hub MercureHub
}

// MercureHub receives the updates of a [Mercure] connection without HTTP.
type MercureHub interface {
	PublishUpdate(ctx context.Context, topics []string, data string, private bool) error
}

const (
	mercureAuthorizationDetail = "https://mercure.rocks/authorization-detail"
	mercureWellKnown           = "/.well-known/mercure"
	// mercurePublishLifetime only has to outlive the request, since each
	// publish signs its own token.
	mercurePublishLifetime = 5 * time.Minute
	// mercureCookieLimit is the most bytes browsers keep for a cookie's
	// name and value.
	mercureCookieLimit = 4096
)

// Validate checks that the connection's URLs, secrets, cookie name, and
// lifetime are well-formed, returning an error for the first invalid one.
func (m *Mercure) Validate() error {
	if _, err := mercureURL(m.URL); err != nil {
		return fmt.Errorf("broadcast: Mercure's URL %w: check MERCURE_URL", err)
	}
	public, err := mercureURL(m.publicURL())
	if err != nil {
		return fmt.Errorf("broadcast: Mercure's public URL %w: check MERCURE_PUBLIC_URL", err)
	}
	_, minimum, ok := m.algorithm()
	if !ok {
		return fmt.Errorf("broadcast: Mercure's algorithm %q isn't HS256, HS384, or HS512", m.Algorithm)
	}
	for _, side := range []struct{ name, secret string }{{"publish", m.publishSecret()}, {"subscribe", m.subscribeSecret()}} {
		if len(side.secret) < minimum {
			return fmt.Errorf("broadcast: Mercure needs a %s secret of at least %d bytes to sign %s tokens: set MERCURE_JWT_SECRET", side.name, minimum, cmp.Or(m.Algorithm, "HS256"))
		}
	}
	// The hub wouldn't find a cookie whose name a browser or proxy encodes.
	name := m.cookieName()
	if name == "" || strings.ContainsFunc(name, func(r rune) bool { return !isAlphanumeric(r) && !strings.ContainsRune("-_.", r) }) {
		return fmt.Errorf("broadcast: Mercure's cookie name %q must contain only ASCII letters, digits, hyphens, underscores, or dots", name)
	}
	if strings.HasPrefix(name, "__Host-") {
		return fmt.Errorf("broadcast: Mercure's cookie %s can't use the __Host- prefix, since it's scoped to the hub's path", name)
	}
	if strings.HasPrefix(name, "__Secure-") && public.Scheme != "https" {
		return fmt.Errorf("broadcast: Mercure's cookie %s needs an HTTPS public URL: use HTTPS, or a cookie name without the __Secure- prefix", name)
	}
	// Tokens count whole seconds, so a shorter lifetime expires when issued.
	if m.SubscribeExpiration < 0 || (m.SubscribeExpiration > 0 && m.SubscribeExpiration < time.Second) {
		return errors.New("broadcast: Mercure's subscribe expiration must be at least one second")
	}

	return nil
}

// mercureClient doesn't follow redirects, which would turn a publish into a
// GET that succeeds without publishing.
var mercureClient = &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}

// mercureURL parses a hub URL, which must be an HTTP or HTTPS URL without
// credentials, a query, or a fragment.
func mercureURL(raw string) (*url.URL, error) {
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
		if err == nil {
			raw = u.Redacted()
		}
		return nil, fmt.Errorf("%q must be an HTTP or HTTPS URL without credentials, a query, or a fragment", raw)
	}

	return u, nil
}

func (m *Mercure) publicURL() string       { return cmp.Or(m.PublicURL, m.URL) }
func (m *Mercure) publishSecret() string   { return cmp.Or(m.PublishSecret, m.Secret) }
func (m *Mercure) subscribeSecret() string { return cmp.Or(m.SubscribeSecret, m.Secret) }
func (m *Mercure) topicPrefix() string     { return cmp.Or(m.TopicPrefix, "https://laravel.alt/echo/") }
func (m *Mercure) expiration() time.Duration {
	return cmp.Or(m.SubscribeExpiration, 5*time.Minute)
}

func (m *Mercure) cookieName() string {
	if m.CookieName != "" {
		return m.CookieName
	}
	if u, err := url.Parse(m.publicURL()); err == nil && u.Scheme == "https" {
		return "__Secure-mercure_access_token"
	}

	return "mercure_access_token"
}

// algorithm returns the hash, and the shortest secret, of the connection's
// signing algorithm.
func (m *Mercure) algorithm() (func() hash.Hash, int, bool) {
	switch cmp.Or(m.Algorithm, "HS256") {
	case "HS256":
		return sha256.New, 32, true
	case "HS384":
		return sha512.New384, 48, true
	case "HS512":
		return sha512.New, 64, true
	}

	return nil, 0, false
}

// mercure returns the connection, so a connection that embeds a [Mercure]
// authorizes subscriptions as one.
func (m *Mercure) mercure() *Mercure { return m }

// Publish sends message to the hub: one update for the public channels, and
// one private update per private or presence channel, since the hub hands a
// private update to anyone allowed one of its topics, which would tell each
// subscriber the other channels' names. If a later update fails, earlier
// ones have already been published.
func (m *Mercure) Publish(ctx context.Context, message Message) error {
	if err := m.Validate(); err != nil {
		return err
	}
	var public, guarded []Channel
	for _, channel := range message.Channels {
		switch {
		case channel.kind == PrivateChannel && strings.HasPrefix(channel.name, "encrypted-"):
			// Echo expects end-to-end encrypted data there, which this connection doesn't produce.
			return fmt.Errorf("broadcast: the Mercure connection can't broadcast to the encrypted channel %s", channel)
		case channel.kind == PublicChannel:
			public = append(public, channel)
		default:
			guarded = append(guarded, channel)
		}
	}
	var token string
	if m.Hub == nil {
		var err error
		if token, err = m.token(m.publishSecret(), m.URL, false, "", mercurePublishLifetime, []mercureGrant{{
			Type: mercureAuthorizationDetail, Actions: []string{"publish"}, Topics: []mercureTopic{{Match: "*"}},
		}}); err != nil {
			return err
		}
	}

	for chunk := range slices.Chunk(public, 100) {
		if err := m.send(ctx, token, chunk, message, false); err != nil {
			return err
		}
	}
	for _, channel := range guarded {
		if err := m.send(ctx, token, []Channel{channel}, message, true); err != nil {
			return err
		}
	}

	return nil
}

// mercureData is the data of an update, which Echo dispatches by channel
// and event, skipping the excluded socket's own events.
type mercureData struct {
	Channels []Channel      `json:"channels"`
	Event    string         `json:"event"`
	Payload  jsontext.Value `json:"payload"`
	Socket   string         `json:"socket,omitzero"`
}

func (m *Mercure) send(ctx context.Context, token string, channels []Channel, message Message, private bool) error {
	data, err := json.Marshal(mercureData{Channels: channels, Event: message.Name, Payload: message.Data, Socket: message.Socket})
	if err != nil {
		return err
	}
	topics := make([]string, len(channels))
	for i, channel := range channels {
		topics[i] = m.channelTopic(channel.String())
	}
	if m.Hub != nil {
		return m.Hub.PublishUpdate(ctx, topics, string(data), private)
	}
	form := url.Values{"data": {string(data)}, "topic": topics}
	if private {
		form.Set("private", "on")
	}

	ctx, cancel := context.WithTimeout(ctx, cmp.Or(m.Timeout, 10*time.Second))
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, m.URL, strings.NewReader(form.Encode()))
	if err != nil {
		return fmt.Errorf("broadcast: Mercure's URL is invalid: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

	res, err := cmp.Or(m.Client, mercureClient).Do(req)
	if err != nil {
		return fmt.Errorf("broadcast: publishing to the Mercure hub failed: %w", err)
	}
	defer res.Body.Close()
	// Read to the end, so the next update reuses the connection.
	defer io.Copy(io.Discard, io.LimitReader(res.Body, 4096))

	if res.StatusCode < 200 || res.StatusCode > 299 {
		reason := fmt.Sprintf("broadcast: the Mercure hub refused the broadcast with HTTP %d", res.StatusCode)
		body, _ := io.ReadAll(io.LimitReader(res.Body, 1024))
		if body := strings.TrimSpace(string(body)); body != "" {
			reason += ": " + body
		}
		return &RejectedError{Status: res.StatusCode, Err: errors.New(reason)}
	}

	return nil
}

// channelTopic is the topic of a channel's events.
func (m *Mercure) channelTopic(channel string) string {
	return m.topicPrefix() + "channel/" + rawURLEncode(channel)
}

// whisperTopic is the only topic a channel's subscribers may publish to, so
// they can't forge the server's events.
func (m *Mercure) whisperTopic(channel string) string {
	return m.topicPrefix() + "whisper/" + rawURLEncode(channel)
}

// subscriptionPattern is the URL Pattern that matches a presence channel's
// subscribers in the hub's subscriptions API, which Echo reads its members
// from.
func (m *Mercure) subscriptionPattern(channel string) string {
	path := mercureWellKnown
	if u, err := url.Parse(m.publicURL()); err == nil && strings.Trim(u.EscapedPath(), "/") != "" {
		path = strings.TrimRight(u.EscapedPath(), "/")
	}

	return path + "/subscriptions/:match_type/" + rawURLEncode(m.channelTopic(channel)) + "{/:subscriber}?"
}

// rawURLEncode escapes every byte but ASCII letters, digits, and - _ . ~,
// as PHP's rawurlencode does, so a name stays one path segment and matches
// Echo's topics.
func rawURLEncode(s string) string {
	return strings.ReplaceAll(url.QueryEscape(s), "+", "%20")
}

// mercureGrant is an authorization_details entry of a token.
type mercureGrant struct {
	Type    string         `json:"type"`
	Actions []string       `json:"actions"`
	Topics  []mercureTopic `json:"topics"`
	Payload any            `json:"payload,omitzero"`
}

type mercureTopic struct {
	Match     string `json:"match"`
	MatchType string `json:"match_type,omitzero"`
}

type mercureClaims struct {
	Issuer               string         `json:"iss"`
	Audience             string         `json:"aud"`
	Subject              string         `json:"sub"`
	ClientID             string         `json:"client_id"`
	IssuedAt             int64          `json:"iat"`
	Expires              int64          `json:"exp"`
	ID                   string         `json:"jti"`
	AuthorizationDetails []mercureGrant `json:"authorization_details,omitzero"`
}

// token signs an RFC 9068 access token for the hub URL it's sent to, by a
// browser or by Go's HTTP client. An empty subject uses the issuer, the
// application itself.
func (m *Mercure) token(secret, hub string, browser bool, subject string, lifetime time.Duration, grants []mercureGrant) (string, error) {
	newHash, _, ok := m.algorithm()
	if !ok {
		return "", fmt.Errorf("broadcast: Mercure's algorithm %q isn't HS256, HS384, or HS512", m.Algorithm)
	}
	audience := m.Audience
	if audience == "" {
		audience = resourceIdentifier(hub, browser)
	}
	issuer := cmp.Or(m.Issuer, m.URL)
	now := time.Now().Unix()

	header, err := json.Marshal(map[string]string{"alg": cmp.Or(m.Algorithm, "HS256"), "typ": "at+jwt"}, json.Deterministic(true))
	if err != nil {
		return "", err
	}
	claims, err := json.Marshal(mercureClaims{
		Issuer:               issuer,
		Audience:             audience,
		Subject:              cmp.Or(subject, issuer),
		ClientID:             issuer,
		IssuedAt:             now,
		Expires:              now + int64(lifetime/time.Second),
		ID:                   rand.Text(),
		AuthorizationDetails: grants,
	})
	if err != nil {
		return "", err
	}

	input := base64.RawURLEncoding.EncodeToString(header) + "." + base64.RawURLEncoding.EncodeToString(claims)
	mac := hmac.New(newHash, []byte(secret))
	mac.Write([]byte(input))

	return input + "." + base64.RawURLEncoding.EncodeToString(mac.Sum(nil)), nil
}

// resourceIdentifier is the audience the hub derives from a request to hub
// when no resource_identifier is pinned: the origin the request reaches it
// on, followed by /.well-known/mercure, whatever path it's served on. Go's
// HTTP client sends the URL's host as it's written, while browsers lower
// its case and drop a default port.
func resourceIdentifier(hub string, browser bool) string {
	u, err := url.Parse(hub)
	if err != nil {
		return hub
	}
	host := u.Host
	if browser {
		host = strings.ToLower(host)
		if port := u.Port(); (u.Scheme == "http" && port == "80") || (u.Scheme == "https" && port == "443") {
			host = strings.TrimSuffix(host, ":"+port)
		}
	}

	return u.Scheme + "://" + host + mercureWellKnown
}

// Subscription is a channel of a Mercure authorization request, with the
// application's answer.
type Subscription struct {
	// Name is the channel's full name as the browser sent it.
	Name string
	// Channel is the channel Name parses to. A public channel needs no grant.
	Channel Channel
	// Member joins a presence channel.
	Member *Member
	// Denied refuses the channel.
	Denied bool
}

// MercureGrant is the response to a Mercure authorization request, which
// Echo's mercure connector reads. Cookie carries the hub's access token.
type MercureGrant struct {
	Channels     []MercureChannel `json:"channel_names"`
	ExpiresIn    int64            `json:"expires_in"`
	TopicPrefix  string           `json:"topic_prefix"`
	ClientEvents bool             `json:"client_events"`
	Cookie       *http.Cookie     `json:"-"`
}

// MercureChannel reports whether a channel of a Mercure authorization
// request was denied.
type MercureChannel struct {
	Name   string `json:"name"`
	Denied bool   `json:"denied,omitzero"`
}

// IsMercure reports whether b authorizes subscriptions through a Mercure
// hub, which [Broadcaster.AuthorizeMercure] does.
func (b *Broadcaster) IsMercure() bool {
	conn, err := b.connection(b.connectionName())
	if err != nil {
		return false
	}
	_, ok := conn.(interface{ mercure() *Mercure })

	return ok
}

// AuthorizeMercure grants the subscriptions that weren't denied in one
// subscriber cookie for the hub that b's connection names. host is the
// application's host, which decides the cookie's domain, and subject
// identifies the user, or is empty for a guest. Each private or presence
// channel also gets a whisper topic its subscribers may publish to, unless
// client events are disabled.
//
// AuthorizeMercure returns an error if the connection isn't a [Mercure]
// connection (with HTTP status 403), the hub doesn't share a registrable
// domain with host, or the token outgrows a browser cookie.
func (b *Broadcaster) AuthorizeMercure(host, subject string, subscriptions []Subscription) (MercureGrant, error) {
	conn, err := b.connection(b.connectionName())
	if err != nil {
		return MercureGrant{}, err
	}
	connection, ok := conn.(interface{ mercure() *Mercure })
	if !ok {
		return MercureGrant{}, statusError{http.StatusForbidden, fmt.Sprintf("broadcast: the connection %q isn't a Mercure connection", b.connectionName())}
	}
	m := connection.mercure()
	if err := m.Validate(); err != nil {
		return MercureGrant{}, err
	}

	channels := make([]MercureChannel, 0, len(subscriptions))
	var private, whispers []mercureTopic
	var grants []mercureGrant
	for _, subscription := range subscriptions {
		channels = append(channels, MercureChannel{Name: subscription.Name, Denied: subscription.Denied})
		if subscription.Denied || subscription.Channel.kind == PublicChannel {
			continue
		}
		name := subscription.Channel.String()
		topic := mercureTopic{Match: m.channelTopic(name)}
		if subscription.Channel.kind == PresenceChannel {
			if subscription.Member == nil || subscription.Member.ID == "" {
				return MercureGrant{}, errors.New("broadcast: a presence channel's member needs an ID")
			}
			grants = append(grants, mercureGrant{
				Type:    mercureAuthorizationDetail,
				Actions: []string{"subscribe"},
				Topics:  []mercureTopic{topic, {Match: m.subscriptionPattern(name), MatchType: "urlpattern"}},
				Payload: map[string]any{"user_id": subscription.Member.ID, "user_info": subscription.Member.Info},
			})
		} else {
			private = append(private, topic)
		}
		whispers = append(whispers, mercureTopic{Match: m.whisperTopic(name)})
	}
	if len(private) > 0 {
		grants = append([]mercureGrant{{Type: mercureAuthorizationDetail, Actions: []string{"subscribe"}, Topics: private}}, grants...)
	}
	if !m.DisableClientEvents && len(whispers) > 0 {
		grants = append(grants, mercureGrant{Type: mercureAuthorizationDetail, Actions: []string{"subscribe", "publish"}, Topics: whispers})
	}

	public := m.publicURL()
	token, err := m.token(m.subscribeSecret(), public, true, cmp.Or(subject, "anonymous"), m.expiration(), grants)
	if err != nil {
		return MercureGrant{}, err
	}
	// Browsers drop a larger cookie silently, which would leave every grant unused.
	if len(m.cookieName())+len("=")+len(token) > mercureCookieLimit {
		return MercureGrant{}, fmt.Errorf("broadcast: the Mercure token for these %d channels exceeds the %d-byte limit of browser cookies", len(channels), mercureCookieLimit)
	}
	hub, err := url.Parse(public)
	if err != nil {
		return MercureGrant{}, err
	}
	domain, err := mercureCookieDomain(host, hub.Hostname())
	if err != nil {
		return MercureGrant{}, err
	}

	return MercureGrant{
		Channels:     channels,
		ExpiresIn:    int64(m.expiration() / time.Second),
		TopicPrefix:  m.topicPrefix(),
		ClientEvents: !m.DisableClientEvents,
		Cookie: &http.Cookie{
			Name:     m.cookieName(),
			Value:    token,
			Path:     cmp.Or(hub.EscapedPath(), "/"),
			Domain:   domain,
			MaxAge:   int(m.expiration() / time.Second),
			Secure:   hub.Scheme == "https",
			HttpOnly: true,
			SameSite: http.SameSiteStrictMode,
		},
	}, nil
}

// mercureCookieDomain returns the Domain of the subscriber cookie, so a hub
// on a sibling or child domain still receives it, or an empty string when
// the hub has the application's host.
func mercureCookieDomain(host, hub string) (string, error) {
	host, hub = strings.ToLower(host), strings.ToLower(hub)
	if hub == host {
		return "", nil
	}
	// Browsers refuse a cookie for a public suffix, such as co.uk.
	registrable, err := publicsuffix.EffectiveTLDPlusOne(host)
	if err != nil {
		return "", fmt.Errorf("broadcast: the application host %s has no registrable domain to share the subscriber cookie with the Mercure hub %s: serve the hub on the application's host", host, hub)
	}
	segments := strings.Split(host, ".")
	for start := range segments {
		domain := strings.Join(segments[start:], ".")
		if len(domain) < len(registrable) {
			break
		}
		if hub == domain || strings.HasSuffix(hub, "."+domain) {
			return domain, nil
		}
	}

	return "", fmt.Errorf("broadcast: the Mercure hub %s doesn't share a registrable domain with the application host %s, so it can't receive the subscriber cookie: change the connection's public URL", hub, host)
}
