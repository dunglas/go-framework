package config

import (
	"errors"
	"net"
	"strconv"
	"strings"
	"time"
)

// Broadcasting holds the settings for publishing events to browsers over
// WebSockets.
type Broadcasting struct {
	// Connection names the default broadcast connection in
	// [Broadcasting.Connections], read from BROADCAST_CONNECTION. Built-in
	// connections are reverb, mercure, log, and discard. When unset, Laravel
	// discards broadcasts.
	Connection string
	// Connections maps broadcast connection names to their settings. [FromEnv]
	// defines reverb (from REVERB_* variables), mercure (from MERCURE_*
	// variables), log, and discard. Add an entry
	// to publish through another server:
	//
	//	cfg.Broadcasting.Connections["pusher"] = config.BroadcastConnection{
	//		Driver: "reverb",
	//		AppID:  env.String("PUSHER_APP_ID", ""),
	//		Key:    env.String("PUSHER_APP_KEY", ""),
	//		Secret: env.String("PUSHER_APP_SECRET", ""),
	//		URL:    "https://api-mt1.pusher.com",
	//	}
	Connections map[string]BroadcastConnection
	// QueueConnection names the queue connection for queued broadcasts, read
	// from BROADCAST_QUEUE_CONNECTION. When empty, Laravel uses the default
	// queue connection.
	QueueConnection string
	// Queue names the queue for queued broadcasts, read from BROADCAST_QUEUE.
	// When empty, Laravel uses the queue connection's default queue.
	Queue string
}

// BroadcastConnection holds the settings for a single broadcast connection.
type BroadcastConnection struct {
	// Driver selects how the connection publishes events: reverb sends to a
	// server speaking the Pusher HTTP API, mercure sends to a Mercure hub, log
	// writes to the application log, and discard drops broadcasts.
	Driver string
	// AppID is the Reverb application ID, read from REVERB_APP_ID.
	AppID string
	// Key is the Reverb application key, read from REVERB_APP_KEY.
	Key string
	// Secret is the Reverb application secret, read from REVERB_APP_SECRET.
	// For a Mercure connection, it signs the hub's tokens, read from
	// MERCURE_JWT_SECRET. Keep this value on the server.
	Secret string
	// URL is the Reverb server URL, such as http://localhost:8080, built from
	// REVERB_SCHEME, REVERB_HOST, and REVERB_PORT. For a Mercure connection,
	// it's the hub URL the application publishes to, read from MERCURE_URL.
	URL string
	// Timeout limits how long each HTTP request to the broadcast server may
	// take. Zero defaults to ten seconds.
	Timeout time.Duration
	// Mercure holds the other settings of a connection whose driver is
	// mercure.
	Mercure Mercure
}

// Mercure holds the settings of a [Mercure] hub connection, besides the
// URL, Secret, and Timeout it shares with Reverb.
//
// [Mercure]: https://mercure.rocks
type Mercure struct {
	// PublicURL is the hub URL that browsers subscribe to, read from
	// MERCURE_PUBLIC_URL, when it differs from the URL the application
	// publishes to, such as a public domain in front of an internal one.
	PublicURL string
	// PublishSecret signs publish tokens instead of the connection's Secret.
	PublishSecret string
	// SubscribeSecret signs subscriber cookies instead of the connection's
	// Secret. Browsers publish client events with their cookie, so the hub's
	// publisher keys must accept this secret too.
	SubscribeSecret string
	// Algorithm signs the tokens: HS256, HS384, or HS512. Empty uses HS256.
	Algorithm string
	// Issuer is the tokens' iss claim, which the hub must trust. Empty uses
	// the application URL.
	Issuer string
	// Audience is the tokens' aud claim, for a hub that pins its
	// resource_identifier. Empty uses what the hub derives from each request:
	// the origin a token is sent to, followed by /.well-known/mercure.
	Audience string
	// SubscribeExpiration is how long a subscriber cookie lasts. Zero uses
	// five minutes, and Echo renews the cookie before it expires.
	SubscribeExpiration time.Duration
	// TopicPrefix starts every topic. Empty uses https://laravel.alt/echo/.
	// Change it when several applications share a hub and its secret.
	TopicPrefix string
	// DisableClientEvents stops subscribers from sending client events, which
	// Echo calls whispers, to each other through the hub.
	DisableClientEvents bool
	// CookieName names the subscriber cookie, which the hub must read. Empty
	// uses __Secure-mercure_access_token when browsers reach the hub over
	// HTTPS, and mercure_access_token otherwise.
	CookieName string
}

func broadcastingFromEnv(env *Env) Broadcasting {
	host := env.String("REVERB_HOST", "localhost")
	port := env.Value("REVERB_PORT", 8080, parsePort)
	scheme := env.Value("REVERB_SCHEME", "http", parseScheme)

	return Broadcasting{
		Connection: strings.ToLower(env.String("BROADCAST_CONNECTION", "discard")),
		Connections: map[string]BroadcastConnection{
			"reverb": {
				Driver: "reverb",
				AppID:  env.String("REVERB_APP_ID", ""),
				Key:    env.String("REVERB_APP_KEY", ""),
				Secret: env.String("REVERB_APP_SECRET", ""),
				URL:    scheme + "://" + net.JoinHostPort(strings.Trim(host, "[]"), strconv.Itoa(port)),
			},
			"mercure": {
				Driver:  "mercure",
				Secret:  env.String("MERCURE_JWT_SECRET", ""),
				URL:     env.String("MERCURE_URL", "http://localhost:3000/.well-known/mercure"),
				Mercure: Mercure{PublicURL: env.String("MERCURE_PUBLIC_URL", "")},
			},
			"log":     {Driver: "log"},
			"discard": {Driver: "discard"},
		},
		QueueConnection: env.String("BROADCAST_QUEUE_CONNECTION", ""),
		Queue:           env.String("BROADCAST_QUEUE", ""),
	}
}

func parseScheme(value string) (string, error) {
	switch scheme := strings.ToLower(value); scheme {
	case "http", "https":
		return scheme, nil
	}

	return "", errors.New("isn't http or https")
}
