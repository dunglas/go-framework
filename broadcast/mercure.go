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
}

const (
	mercureAuthorizationDetail = "https://mercure.rocks/authorization-detail"
	mercureWellKnown           = "/.well-known/mercure"
	// mercurePublishLifetime only has to outlive the request, since each
	// publish signs its own token.
	mercurePublishLifetime = 5 * time.Minute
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

// mercureURL parses a hub URL, which must be an HTTP or HTTPS URL without
// credentials, a query, or a fragment.
func mercureURL(raw string) (*url.URL, error) {
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
		return nil, fmt.Errorf("%q must be an HTTP or HTTPS URL without credentials, a query, or a fragment", raw)
	}

	return u, nil
}

func (m *Mercure) publicURL() string       { return cmp.Or(m.PublicURL, m.URL) }
func (m *Mercure) publishSecret() string   { return cmp.Or(m.PublishSecret, m.Secret) }
func (m *Mercure) subscribeSecret() string { return cmp.Or(m.SubscribeSecret, m.Secret) }
func (m *Mercure) topicPrefix() string     { return cmp.Or(m.TopicPrefix, "https://laravel.alt/echo/") }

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
	token, err := m.token(m.publishSecret(), m.URL, "", mercurePublishLifetime, []mercureGrant{{
		Type: mercureAuthorizationDetail, Actions: []string{"publish"}, Topics: []mercureTopic{{Match: "*"}},
	}})
	if err != nil {
		return err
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
	form := url.Values{"data": {string(data)}}
	for _, channel := range channels {
		form.Add("topic", m.channelTopic(channel.String()))
	}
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

	res, err := cmp.Or(m.Client, http.DefaultClient).Do(req)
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

// token signs an RFC 9068 access token for the hub URL it's sent to. An
// empty subject uses the issuer, the application itself.
func (m *Mercure) token(secret, hub, subject string, lifetime time.Duration, grants []mercureGrant) (string, error) {
	newHash, _, ok := m.algorithm()
	if !ok {
		return "", fmt.Errorf("broadcast: Mercure's algorithm %q isn't HS256, HS384, or HS512", m.Algorithm)
	}
	audience := m.Audience
	if audience == "" {
		audience = resourceIdentifier(hub, false)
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
