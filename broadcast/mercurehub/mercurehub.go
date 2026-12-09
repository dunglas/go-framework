// Package mercurehub serves a [Mercure] hub from the application itself, so
// that a mercure broadcast connection needs no separate hub. Install it in
// the application's options:
//
//	Packages: []laravel.Package{mercurehub.Package{}},
//
// The hub answers at /.well-known/mercure under APP_URL, and signs and
// verifies its tokens with the connection's secrets. It runs in the HTTP
// server's process: queue workers and commands publish to it over HTTP.
//
// The hub embeds the github.com/dunglas/mercure module, licensed under the
// AGPL with the Mercure Library Exception. A binary that includes it must be
// accompanied by a notice that names the module, its exact version, and a
// link to its source.
//
// [Mercure]: https://mercure.rocks
package mercurehub

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/dunglas/mercure"
	"github.com/golang-jwt/jwt/v5"

	laravel "go.laravel.com"
	"go.laravel.com/broadcast"
	"go.laravel.com/config"
	"go.laravel.com/internal/scope"
	"go.laravel.com/routing"
)

const hubPath = "/.well-known/mercure"

// Package serves the hub of a mercure broadcast connection.
type Package struct {
	// Connection names the mercure broadcast connection whose hub the
	// application serves. Empty uses "mercure".
	Connection string
	// History is how many of the latest updates the hub keeps in the storage
	// directory, so that a reconnecting browser receives those it missed.
	// Zero keeps 10,000, which subscription events count toward. A negative
	// value keeps none and writes nothing to disk. Only one process at a
	// time can serve a hub that keeps history.
	History int
}

// defaultHistory bounds the storage that history takes by default.
const defaultHistory = 10_000

var errClosed = errors.New("mercurehub: the hub is closed")

// retryDelay spaces out attempts to start a hub that failed, such as one
// whose storage another process still holds.
const retryDelay = 5 * time.Second

// Register replaces the connection with one served by the application, and
// routes the hub's requests to it.
func (p Package) Register(app *laravel.Registrar) error {
	cfg := app.Config()
	name := cmp.Or(p.Connection, "mercure")
	settings, ok := cfg.Broadcasting.Connections[name]
	if !ok || settings.Driver != "mercure" {
		return fmt.Errorf("mercurehub: the broadcast connection %s must exist and have the mercure driver", name)
	}
	appURL, err := url.Parse(cfg.App.URL)
	if err != nil || appURL.Host == "" {
		return fmt.Errorf("mercurehub: the hub is served under APP_URL, which must be an absolute URL, not %q", cfg.App.URL)
	}
	hubURL := appURL.Scheme + "://" + appURL.Host + hubPath

	options := settings.Mercure
	// Browsers leave a default port out of Origin.
	origin := appURL.Scheme + "://" + appURL.Host
	if port := appURL.Port(); (appURL.Scheme == "http" && port == "80") || (appURL.Scheme == "https" && port == "443") {
		origin = strings.TrimSuffix(origin, ":"+port)
	}
	conn := &connection{
		Mercure: &broadcast.Mercure{
			URL:                 hubURL,
			Secret:              settings.Secret,
			PublishSecret:       options.PublishSecret,
			SubscribeSecret:     options.SubscribeSecret,
			Algorithm:           options.Algorithm,
			Issuer:              cmp.Or(options.Issuer, cfg.App.URL),
			Audience:            hubURL,
			SubscribeExpiration: options.SubscribeExpiration,
			TopicPrefix:         options.TopicPrefix,
			DisableClientEvents: options.DisableClientEvents,
			CookieName:          options.CookieName,
			Timeout:             settings.Timeout,
		},
		origin:  origin,
		history: p.History,
		storage: cfg.App.StoragePath("framework", "mercure.db"),
	}
	if conn.CookieName == "" {
		conn.CookieName = "mercure_access_token"
		if appURL.Scheme == "https" {
			conn.CookieName = "__Secure-mercure_access_token"
		}
	}

	app.BroadcastConnection(name, conn)
	app.Bare(func(route *routing.Router, _ *config.Config) {
		route.HandleStream(hubPath, conn)
		route.HandleStream(hubPath+"/{path...}", conn)
		route.Handle("GET /.well-known/oauth-protected-resource"+hubPath, conn)
	})

	return nil
}

// connection is a mercure broadcast connection whose hub the application
// serves.
type connection struct {
	*broadcast.Mercure

	origin  string
	history int
	storage string

	mu       sync.Mutex
	hub      *mercure.Hub
	hubErr   error
	failedAt time.Time
	closed   bool
	// served records that the hub answered a request in this process, which
	// is then the one browsers subscribe to.
	served atomic.Bool
}

// Publish hands message to the hub when this process serves it, and sends it
// over HTTP otherwise, such as from a queue worker.
func (c *connection) Publish(ctx context.Context, message broadcast.Message) error {
	if host, ok := laravel.CurrentHost(ctx); !c.served.Load() && (!ok || !host.IsServer()) {
		return c.Mercure.Publish(ctx, message)
	}
	inProcess := *c.Mercure
	inProcess.Hub = publisher{c}

	return inProcess.Publish(ctx, message)
}

func (c *connection) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	c.served.Store(true)
	hub, err := c.start(r.Context())
	if err != nil {
		scope.Logger(r.Context()).ErrorContext(r.Context(), "the Mercure hub can't start", "error", err)
		http.Error(w, http.StatusText(http.StatusServiceUnavailable), http.StatusServiceUnavailable)

		return
	}
	hub.ServeHTTP(w, r)
}

// start returns the hub, built on first use so that only the process
// serving it opens its storage.
func (c *connection) start(ctx context.Context) (*mercure.Hub, error) {
	c.mu.Lock()
	defer c.mu.Unlock()

	if c.closed {
		return nil, errClosed
	}
	if c.hub == nil && (c.hubErr == nil || time.Since(c.failedAt) >= retryDelay) {
		if c.hub, c.hubErr = c.newHub(scope.Logger(ctx)); c.hubErr != nil {
			c.failedAt = time.Now()
		}
	}

	return c.hub, c.hubErr
}

// Close stops the hub, releasing its history for another application.
func (c *connection) Close() error {
	c.mu.Lock()
	defer c.mu.Unlock()

	c.closed = true
	if c.hub == nil {
		return nil
	}

	return c.hub.Stop(context.Background())
}

func (c *connection) newHub(logger *slog.Logger) (*mercure.Hub, error) {
	if err := c.Validate(); err != nil {
		return nil, err
	}
	algorithm := cmp.Or(c.Algorithm, "HS256")
	publishSecret := cmp.Or(c.PublishSecret, c.Secret)
	subscribeSecret := cmp.Or(c.SubscribeSecret, c.Secret)
	// Browsers publish client events with their subscriber cookie.
	var publisher mercure.Verifier = mercure.Static{Key: []byte(publishSecret), Algorithm: algorithm}
	if subscribeSecret != publishSecret && !c.DisableClientEvents {
		publisher = mercure.KeyFunc{
			Keyfunc: func(*jwt.Token) (any, error) {
				return jwt.VerificationKeySet{Keys: []jwt.VerificationKey{[]byte(publishSecret), []byte(subscribeSecret)}}, nil
			},
			Algorithms: []string{algorithm},
		}
	}

	transport, err := c.transport(logger)
	if err != nil {
		return nil, err
	}

	hub, err := mercure.NewHub(context.Background(),
		mercure.WithIssuers([]mercure.Issuer{{
			Identifier: c.Issuer,
			Publisher:  publisher,
			Subscriber: mercure.Static{Key: []byte(subscribeSecret), Algorithm: algorithm},
		}}),
		mercure.WithResourceIdentifier(c.Audience),
		mercure.WithCookieName(c.CookieName),
		mercure.WithPublishOrigins([]string{c.origin}),
		mercure.WithLogger(logger),
		mercure.WithAnonymous(),
		mercure.WithSubscriptions(),
		mercure.WithTransport(transport),
	)
	if err != nil {
		// The transport may hold the history's lock.
		return nil, errors.Join(err, transport.Close(context.Background()))
	}

	return hub, nil
}

func (c *connection) transport(logger *slog.Logger) (mercure.Transport, error) {
	subscribers := mercure.NewSubscriberList(mercure.DefaultSubscriberListCacheSize)
	if c.history < 0 {
		return mercure.NewLocalTransport(subscribers), nil
	}
	if err := os.MkdirAll(filepath.Dir(c.storage), 0o750); err != nil {
		return nil, err
	}

	return mercure.NewBoltTransport(subscribers, logger, c.storage, "", uint64(cmp.Or(c.history, defaultHistory)), 0.3)
}

// publisher hands updates to the hub without HTTP.
type publisher struct{ c *connection }

func (p publisher) PublishUpdate(ctx context.Context, topics []string, data string, private bool) error {
	hub, err := p.c.start(ctx)
	if err != nil {
		return err
	}

	return hub.Publish(ctx, &mercure.Update{Topics: topics, Private: private, Event: mercure.Event{Data: data}})
}
