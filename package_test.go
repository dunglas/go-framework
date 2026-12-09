package laravel_test

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"html/template"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/fstest"
	"time"

	laravel "go.laravel.com"
	"go.laravel.com/auth/social"
	"go.laravel.com/broadcast"
	"go.laravel.com/cache"
	"go.laravel.com/config"
	"go.laravel.com/console"
	"go.laravel.com/db"
	"go.laravel.com/feature"
	"go.laravel.com/laraveltest"
	"go.laravel.com/mail"
	"go.laravel.com/queue"
	"go.laravel.com/routing"
	"go.laravel.com/search"
	"go.laravel.com/session"
	"go.laravel.com/view"
	"go.laravel.com/web"
	"go.laravel.com/workflow"
)

// quotes is a package as an author would write one: it reads its settings
// from the environment, lets the application change them, and adds routes,
// middleware, a view, and an asset.
type quotes struct {
	configure func(header *bool)
	quote     string
}

// quoteViews are the package's views, as it would embed them.
var quoteViews = fstest.MapFS{
	"quote.html": {Data: []byte(`<link href="{{vendorAsset "inspire" "inspire.css"}}"><q>{{.}}</q> <a href="{{route "inspire.page"}}">again</a>`)},
}

func (q *quotes) Register(app *laravel.Registrar) error {
	header := app.Env().Bool("INSPIRE_HEADER", true)
	if q.configure != nil {
		q.configure(&header)
	}
	q.quote = app.Env().String("INSPIRE_QUOTE", "Ship it.")
	if strings.ContainsRune(q.quote, '\n') {
		return errors.New("a quote can't be sent in a header")
	}

	app.Views("inspire", quoteViews)
	app.Assets("inspire", fstest.MapFS{
		"inspire.css": {Data: []byte("q { color: red }")},
	})
	app.Web(func(route *routing.Router, _ *config.Config) {
		route.Get("/inspire", func(*web.Request) *web.Response { return web.Text(q.quote) }).Name("inspire")
		route.Get("/inspire/page", func(*web.Request) *web.Response {
			return web.View("inspire::quote", q.quote)
		}).Name("inspire.page")
	})
	app.API(func(route *routing.Router, _ *config.Config) {
		route.Get("/inspire", func(*web.Request) *web.Response { return web.JSON(map[string]string{"quote": q.quote}) })
	})
	if header {
		app.Middleware(func(m *laravel.Middleware) {
			m.Web.Append(addInspiration{quote: q.quote})
		})
	}

	return nil
}

type addInspiration struct{ quote string }

func (m addInspiration) Handle(r *web.Request, next web.Next) *web.Response {
	res := next(r)
	res.Header.Set("X-Inspiration", m.quote)

	return res
}

func TestAPackageAddsItsRoutesAndMiddleware(t *testing.T) {
	client := laraveltest.New(t, laravel.Options{Packages: []laravel.Package{&quotes{}}})

	client.Get("/inspire").AssertOK().AssertSee("Ship it.").AssertHeader("X-Inspiration", "Ship it.")
	client.Get("/api/inspire").AssertOK().AssertJSON(map[string]string{"quote": "Ship it."}).AssertHeaderMissing("X-Inspiration")
}

func TestAPackageReadsItsSettingsFromTheEnvironment(t *testing.T) {
	client := laraveltest.New(t, laravel.Options{Packages: []laravel.Package{&quotes{}}},
		laraveltest.Env(map[string]string{"INSPIRE_HEADER": "off", "INSPIRE_QUOTE": "Well begun is half done."}))

	client.Get("/inspire").AssertSee("Well begun is half done.").AssertHeaderMissing("X-Inspiration")
}

func TestAnInvalidPackageSettingStopsTheApplication(t *testing.T) {
	_, err := laravel.New(laravel.Options{
		Config:   laraveltest.Config(),
		Env:      config.NewEnv(map[string]string{"INSPIRE_HEADER": "maybe"}),
		Packages: []laravel.Package{&quotes{}},
	})
	if err == nil || !strings.Contains(err.Error(), "INSPIRE_HEADER") {
		t.Errorf("New returned %v, want an error about INSPIRE_HEADER", err)
	}
}

func TestTheApplicationHasTheLastWord(t *testing.T) {
	q := &quotes{configure: func(header *bool) { *header = true }}
	client := laraveltest.New(t, laravel.Options{
		Packages: []laravel.Package{q},
		Middleware: func(m *laravel.Middleware, cfg *config.Config) {
			m.Remove(addInspiration{})
		},
		Routes: laravel.Routes{Web: func(route *routing.Router, _ *config.Config) {
			route.Get("/quote", func(*web.Request) *web.Response { return web.Text("The app says: " + q.quote) })
		}},
	}, laraveltest.Env(map[string]string{"INSPIRE_HEADER": "off"}))

	client.Get("/quote").AssertOK().AssertSee("The app says: Ship it.").AssertHeaderMissing("X-Inspiration")
}

func TestAPackageThatFailsToRegisterStopsTheApplication(t *testing.T) {
	_, err := laravel.New(laravel.Options{
		Config:   laraveltest.Config(),
		Env:      config.NewEnv(map[string]string{"INSPIRE_QUOTE": "two\nlines"}),
		Packages: []laravel.Package{&quotes{}},
	})
	if err == nil || !strings.Contains(err.Error(), "the package *laravel_test.quotes: a quote can't be sent in a header") {
		t.Errorf("New returned %v, want the package's error, naming the package", err)
	}
}

func TestPackagesCantShareANamespace(t *testing.T) {
	_, err := laravel.New(laravel.Options{
		Config:   laraveltest.Config(),
		Env:      config.NewEnv(nil),
		Packages: []laravel.Package{&quotes{}, &quotes{}},
	})
	if err == nil || !strings.Contains(err.Error(), "the assets namespace inspire is already taken") {
		t.Errorf("New returned %v, want an error about the inspire namespace", err)
	}
}

func TestAPackagesViewRendersWithTheApplicationsHelpers(t *testing.T) {
	client := laraveltest.New(t, laravel.Options{Packages: []laravel.Package{&quotes{}}})

	client.Get("/inspire/page").AssertOK().
		AssertSee(`<link href="http://example.com/vendor/inspire/inspire.css?id=`).
		AssertSee("<q>Ship it.</q>").
		AssertSee(`<a href="http://example.com/inspire/page">again</a>`)
}

func TestTheApplicationOverridesAPackagesView(t *testing.T) {
	client := laraveltest.New(t, laravel.Options{
		Packages: []laravel.Package{&quotes{}},
		Views:    fstest.MapFS{"vendor/inspire/quote.html": {Data: []byte(`<blockquote>{{.}}</blockquote>`)}},
	})

	client.Get("/inspire/page").AssertOK().AssertSee("<blockquote>Ship it.</blockquote>").AssertDontSee("<q>")
}

func TestAPackagesAssetsAreServedWithAHash(t *testing.T) {
	client := laraveltest.New(t, laravel.Options{Packages: []laravel.Package{&quotes{}}})

	page := client.Get("/inspire/page").AssertOK()
	_, rest, _ := strings.Cut(page.Body, `/vendor/inspire/inspire.css?id=`)
	hash, _, _ := strings.Cut(rest, `"`)
	if len(hash) != 16 {
		t.Fatalf("the page links to the stylesheet with id %q, want a 16-character hash", hash)
	}

	client.Get("/vendor/inspire/inspire.css?id="+hash).AssertOK().
		AssertSee("q { color: red }").
		AssertHeader("Cache-Control", "public, max-age=31536000, immutable").
		AssertHeader("ETag", `"`+hash+`"`)
	client.Get("/vendor/inspire/inspire.css").AssertOK().AssertHeader("Cache-Control", "no-cache")
	client.Get("/vendor/inspire/missing.css").AssertNotFound()
	client.Get("/vendor/inspire/../inspire/inspire.css").AssertNotFound()
	client.Get("/vendor/other/inspire.css").AssertNotFound()
}

func TestTheApplicationOverridesAPackagesAsset(t *testing.T) {
	cfg := laraveltest.Config()
	cfg.App.BasePath = t.TempDir()
	own := filepath.Join(cfg.App.BasePath, "public", "vendor", "inspire")
	if err := os.MkdirAll(own, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(own, "inspire.css"), []byte("q { color: blue }"), 0o644); err != nil {
		t.Fatal(err)
	}

	client := laraveltest.New(t, laravel.Options{Config: cfg, Packages: []laravel.Package{&quotes{}}})

	client.Get("/vendor/inspire/inspire.css").AssertOK().AssertSee("q { color: blue }")
	page := client.Get("/inspire/page").AssertOK()
	packaged := laraveltest.New(t, laravel.Options{Packages: []laravel.Package{&quotes{}}}).Get("/inspire/page")
	if link := stylesheet(page.Body); link == stylesheet(packaged.Body) {
		t.Errorf("the overridden stylesheet's URL is %s, the same as the package's", link)
	}
}

func stylesheet(page string) string {
	_, rest, _ := strings.Cut(page, `<link href="`)
	link, _, _ := strings.Cut(rest, `"`)

	return link
}

// ledger is a package whose job, and the application's handlers, reach the
// value it registers as its services.
type ledger struct {
	mu      sync.Mutex
	entries []string
}

func (l *ledger) Register(app *laravel.Registrar) error {
	app.Services(l)
	app.Jobs(ledgerJob{})

	return nil
}

func (l *ledger) add(entry string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.entries = append(l.entries, entry)
}

func (l *ledger) all() []string {
	l.mu.Lock()
	defer l.mu.Unlock()

	return slices.Clone(l.entries)
}

// ledgerOf is the package's From.
func ledgerOf(ctx context.Context) *ledger {
	return laravel.ServicesOf[*ledger](ctx)
}

// ledgerJob is the package's own job.
type ledgerJob struct{ Entry string }

func (j ledgerJob) Handle(ctx context.Context) error {
	ledgerOf(ctx).add(j.Entry)
	return nil
}

func TestAPackagesJobsAndTheApplicationsHandlersReachItsServices(t *testing.T) {
	eachDatabase(t, func(t *testing.T, cfg *config.Config, conn *db.DB) {
		useQueueTables(t, cfg, conn)
		l := &ledger{}
		client := laraveltest.New(t, laravel.Options{
			Config:   cfg,
			Drivers:  databaseDrivers,
			Packages: []laravel.Package{&quotes{}, l},
			Routes: laravel.Routes{API: func(route *routing.Router, _ *config.Config) {
				route.Post("/entries", func(r *web.Request) *web.Response {
					ledgerOf(r).add("request")
					if _, err := queue.Dispatch(r, ledgerJob{Entry: "job"}); err != nil {
						return web.Fail(err)
					}

					return web.NoContent()
				})
			}},
		})

		client.PostJSON("/api/entries", nil).AssertNoContent()
		client.Command("queue:work --stop-when-empty").AssertSuccessful()

		if got, want := l.all(), []string{"request", "job"}; !slices.Equal(got, want) {
			t.Errorf("the ledger has %q, want %q", got, want)
		}
	})
}

func TestPackageMistakesStopTheApplication(t *testing.T) {
	for _, test := range []struct {
		name     string
		packages []laravel.Package
		want     string
	}{
		{"nil", []laravel.Package{&quotes{}, nil}, "laravel: Options.Packages[1] is nil: list the value that the package's constructor returns"},
		{"nil pointer", []laravel.Package{(*ledger)(nil)}, "laravel: Options.Packages[0] is nil"},
		{"shared services type", []laravel.Package{&ledger{}, &ledger{}}, "laravel: the package *laravel_test.ledger: its services are a *laravel_test.ledger, as another package's are"},
		{"same package duplicate services", []laravel.Package{registerFunc(func(app *laravel.Registrar) {
			app.Services(&ledger{})
			app.Services(&ledger{})
		})}, "registers *laravel_test.ledger in Services more than once"},
		{"nil views fs", []laravel.Package{registerFunc(func(app *laravel.Registrar) { app.Views("inspire", nil) })}, "the views namespace inspire has no files"},
		{"nil assets fs", []laravel.Package{registerFunc(func(app *laravel.Registrar) { app.Assets("inspire", nil) })}, "the assets namespace inspire has no files"},
		{"empty mailer name", []laravel.Package{registerFunc(func(app *laravel.Registrar) { app.Mailer("", mail.LogTransport{}) })}, "the mailer has no name"},
		{"nil mailer transport", []laravel.Package{registerFunc(func(app *laravel.Registrar) { app.Mailer("postmark", nil) })}, "the mailer postmark has no transport"},
		{"shared mailer name", []laravel.Package{
			registerFunc(func(app *laravel.Registrar) { app.Mailer("postmark", mail.LogTransport{}) }),
			registerFunc(func(app *laravel.Registrar) { app.Mailer("postmark", mail.LogTransport{}) }),
		}, "the mailer postmark is already taken by another package"},
		{"empty queue connection name", []laravel.Package{registerFunc(func(app *laravel.Registrar) { app.QueueConnection("", queue.Connection{Driver: queue.SyncDriver}) })}, "the queue connection has no name"},
		{"nil queue connection driver", []laravel.Package{registerFunc(func(app *laravel.Registrar) { app.QueueConnection("cloudflare", queue.Connection{}) })}, "the queue connection cloudflare has no driver"},
		{"shared queue connection name", []laravel.Package{
			registerFunc(func(app *laravel.Registrar) {
				app.QueueConnection("cloudflare", queue.Connection{Driver: queue.SyncDriver})
			}),
			registerFunc(func(app *laravel.Registrar) {
				app.QueueConnection("cloudflare", queue.Connection{Driver: queue.SyncDriver})
			}),
		}, "the queue connection cloudflare is already taken by another package"},
		{"empty broadcast connection name", []laravel.Package{registerFunc(func(app *laravel.Registrar) { app.BroadcastConnection("", broadcast.Discard{}) })}, "the broadcast connection has no name"},
		{"nil broadcast connection", []laravel.Package{registerFunc(func(app *laravel.Registrar) { app.BroadcastConnection("ably", nil) })}, "the broadcast connection ably is nil"},
		{"shared broadcast connection name", []laravel.Package{
			registerFunc(func(app *laravel.Registrar) { app.BroadcastConnection("ably", broadcast.Discard{}) }),
			registerFunc(func(app *laravel.Registrar) { app.BroadcastConnection("ably", broadcast.Discard{}) }),
		}, "the broadcast connection ably is already taken by another package"},
		{"Laravel's store name", []laravel.Package{registerFunc(func(app *laravel.Registrar) { app.CacheStore("redis", cache.NewMemoryStore()) })}, `the cache store name "redis" is Laravel's`},
		{"shared store name", []laravel.Package{
			registerFunc(func(app *laravel.Registrar) { app.SessionStore("vault", session.NewMemoryStore(time.Hour)) }),
			registerFunc(func(app *laravel.Registrar) { app.SessionStore("vault", session.NewMemoryStore(time.Hour)) }),
		}, "the session store vault is already taken by another package"},
	} {
		t.Run(test.name, func(t *testing.T) {
			_, err := laravel.New(laravel.Options{Config: laraveltest.Config(), Packages: test.packages})
			if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Errorf("New returned %v, want an error containing %q", err, test.want)
			}
		})
	}
}

func TestOptionsRegisterReplacesAPackagesSearchEngine(t *testing.T) {
	_, err := laravel.New(laravel.Options{
		Config: laraveltest.Config(),
		Packages: []laravel.Package{registerFunc(func(app *laravel.Registrar) {
			app.SearchEngine("algolia", search.Discard{})
		})},
		Register: func(app *laravel.Registrar) error {
			app.SearchEngine("algolia", search.Discard{})

			return nil
		},
	})
	if err != nil {
		t.Errorf("New returned %v, want the application's engine in place of the package's", err)
	}
}

func TestAPackagesBroadcastConnectionReplacesTheConfiguredOne(t *testing.T) {
	cfg := laraveltest.Config()
	cfg.Broadcasting.Connection = "log"
	var published []broadcast.Message
	client := laraveltest.New(t, laravel.Options{
		Config: cfg,
		Packages: []laravel.Package{registerFunc(func(app *laravel.Registrar) {
			app.BroadcastConnection("log", recordingConnection{&published})
		})},
	})

	if err := broadcast.From(client.Context()).SendNow(client.Context(), broadcast.Public("orders"), "OrderShipped", map[string]int{"id": 42}); err != nil {
		t.Fatal(err)
	}
	if len(published) != 1 || published[0].Name != "OrderShipped" {
		t.Errorf("the package's connection published %+v, want the OrderShipped broadcast", published)
	}
}

// recordingConnection records the messages it publishes.
type recordingConnection struct{ messages *[]broadcast.Message }

func (c recordingConnection) Publish(_ context.Context, message broadcast.Message) error {
	*c.messages = append(*c.messages, message)

	return nil
}

// registerFunc is a package whose Register calls the function.
type registerFunc func(app *laravel.Registrar)

func (f registerFunc) Register(app *laravel.Registrar) error {
	f(app)

	return nil
}

func TestServicesOfAPackageThatIsntInstalledPanics(t *testing.T) {
	client := laraveltest.New(t, laravel.Options{Config: laraveltest.Config()})
	defer func() {
		want := "laravel: the application has no services of type *laravel_test.ledger: build them in laravel.Options.Services, or install the package that registers them in laravel.Options.Packages"
		if got := recover(); got != want {
			t.Errorf("ServicesOf panicked with %v, want %q", got, want)
		}
	}()
	ledgerOf(client.Context())
}

func TestAPackagesViewLinksItsAssetOutsideARequest(t *testing.T) {
	cfg := laraveltest.Config()
	cfg.App.URL = "https://quotes.example.com"
	client := laraveltest.New(t, laravel.Options{Config: cfg, Packages: []laravel.Package{&quotes{}}})

	html, err := view.Render(client.Context(), "inspire::quote", "Ship it.")
	if err != nil {
		t.Fatal(err)
	}

	want := `<link href="https://quotes.example.com/vendor/inspire/inspire.css?id=`
	if !strings.Contains(string(html), want) {
		t.Errorf("the view rendered %s, want a link that starts %s", html, want)
	}
}

// storeKeeper is a package that adds stores, a log handler, and view
// functions, as one for another service would.
type storeKeeper struct {
	cache    *cache.MemoryStore
	sessions *writtenSessions
	features *feature.MemoryStore

	mu     sync.Mutex
	logged []string
}

// writtenSessions is a session store that counts its writes.
type writtenSessions struct {
	*session.MemoryStore
	writes atomic.Int32
}

func (s *writtenSessions) Write(ctx context.Context, id string, payload []byte, write session.Write) error {
	s.writes.Add(1)

	return s.MemoryStore.Write(ctx, id, payload, write)
}

func (k *storeKeeper) Register(app *laravel.Registrar) error {
	app.CacheStore("vault", k.cache)
	app.SessionStore("vault", k.sessions)
	app.FeatureStore("vault", k.features)
	app.LogHandler(func(next slog.Handler) slog.Handler {
		return slog.NewMultiHandler(next, recordHandler{k})
	})
	app.ViewFuncs(func(ctx context.Context) template.FuncMap {
		return template.FuncMap{"shout": strings.ToUpper, "signature": func() string { return "the package's" }}
	})

	return nil
}

// recordHandler records each message, with the request's ID it was
// logged with.
type recordHandler struct{ keeper *storeKeeper }

func (recordHandler) Enabled(context.Context, slog.Level) bool { return true }

func (h recordHandler) Handle(ctx context.Context, record slog.Record) error {
	h.keeper.mu.Lock()
	defer h.keeper.mu.Unlock()
	h.keeper.logged = append(h.keeper.logged, record.Message+" "+strconv.FormatBool(web.RequestID(ctx) != ""))

	return nil
}

func (h recordHandler) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h recordHandler) WithGroup(string) slog.Handler      { return h }

var vaultFlag = feature.Define("vault-beta", func(context.Context, feature.Global) (bool, error) { return true, nil })

func TestAPackagesStoresLogHandlerAndViewFunctions(t *testing.T) {
	keeper := &storeKeeper{cache: cache.NewMemoryStore(), sessions: &writtenSessions{MemoryStore: session.NewMemoryStore(time.Hour)}, features: feature.NewMemoryStore()}
	cfg := laraveltest.Config()
	cfg.Cache.Store, cfg.Session.Driver, cfg.Features.Store = "vault", "vault", "vault"
	client := laraveltest.New(t, laravel.Options{
		Config:   cfg,
		Packages: []laravel.Package{keeper},
		Features: []feature.Definition{vaultFlag},
		Views:    fstest.MapFS{"signed.html": {Data: []byte(`{{shout "hi"}} from {{signature}}`)}},
		ViewFuncs: func(context.Context) template.FuncMap {
			return template.FuncMap{"signature": func() string { return "the application's" }}
		},
		Routes: laravel.Routes{Web: func(route *routing.Router, _ *config.Config) {
			route.Get("/visit", func(r *web.Request) *web.Response {
				r.Session().Put("visited", true)
				return web.View("signed", nil)
			})
		}},
	})
	ctx := client.Context()

	client.Get("/visit").AssertOK().AssertSee("HI from the application's")
	if keeper.sessions.writes.Load() == 0 {
		t.Error("SESSION_DRIVER=vault didn't write the session to the package's store")
	}
	if err := cache.Put(ctx, "plan", "pro", time.Minute); err != nil {
		t.Fatal(err)
	}
	if value, _ := keeper.cache.Get(ctx, cfg.Cache.Prefix+"plan"); value == nil {
		t.Error("CACHE_STORE=vault didn't keep the value in the package's store")
	}
	if active, err := feature.Active(ctx, vaultFlag); !active || err != nil {
		t.Fatalf("the flag is %v (%v), want active", active, err)
	}
	if values, _ := keeper.features.Get(ctx, []string{"vault-beta"}, []string{feature.Global{}.FeatureScope()}); len(values) != 1 {
		t.Error("FEATURE_STORE=vault didn't keep the flag's value in the package's store")
	}

	keeper.mu.Lock()
	defer keeper.mu.Unlock()
	if !slices.Contains(keeper.logged, "GET /visit 200 true") {
		t.Errorf("the package's log handler received %q, want the request's line with its ID", keeper.logged)
	}
}

func TestAMisspelledPackageStoreNamesThePackagesStores(t *testing.T) {
	keeper := &storeKeeper{cache: cache.NewMemoryStore(), sessions: &writtenSessions{MemoryStore: session.NewMemoryStore(time.Hour)}, features: feature.NewMemoryStore()}
	for setting, misspell := range map[string]func(cfg *config.Config){
		"CACHE_STORE":    func(cfg *config.Config) { cfg.Cache.Store = "vaults" },
		"SESSION_DRIVER": func(cfg *config.Config) { cfg.Session.Driver = "vaults" },
		"FEATURE_STORE":  func(cfg *config.Config) { cfg.Features.Store = "vaults" },
	} {
		cfg := laraveltest.Config()
		misspell(cfg)

		_, err := laravel.New(laravel.Options{Config: cfg, Packages: []laravel.Package{keeper}})

		if err == nil || !strings.Contains(err.Error(), setting+` is set to "vaults"`) || !strings.Contains(err.Error(), ", or vault, ") {
			t.Errorf("%s: err = %v, want it to name the package's store vault", setting, err)
		}
	}
}

// orderedHandler records each message under its name, then passes the
// record on.
type orderedHandler struct {
	name string
	seen *[]string
	mu   *sync.Mutex
	next slog.Handler
}

func (h orderedHandler) Enabled(context.Context, slog.Level) bool { return true }

func (h orderedHandler) Handle(ctx context.Context, record slog.Record) error {
	h.mu.Lock()
	*h.seen = append(*h.seen, h.name+": "+record.Message)
	h.mu.Unlock()

	return h.next.Handle(ctx, record)
}

func (h orderedHandler) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h orderedHandler) WithGroup(string) slog.Handler      { return h }

type orderedPackage struct {
	seen *[]string
	mu   *sync.Mutex
}

func (p orderedPackage) Register(app *laravel.Registrar) error {
	app.LogHandler(func(next slog.Handler) slog.Handler {
		return orderedHandler{"package", p.seen, p.mu, next}
	})

	return nil
}

func TestTheApplicationsLogHandlerReceivesRecordsBeforeThePackages(t *testing.T) {
	var seen []string
	var mu sync.Mutex
	client := laraveltest.New(t, laravel.Options{
		Config:   laraveltest.Config(),
		Env:      config.NewEnv(map[string]string{"TRACKER_NAME": "tracker"}),
		Packages: []laravel.Package{orderedPackage{&seen, &mu}},
		LogHandler: func(next slog.Handler, env *config.Env) (slog.Handler, error) {
			return orderedHandler{env.String("TRACKER_NAME", ""), &seen, &mu, next}, nil
		},
		Routes: laravel.Routes{Web: func(route *routing.Router, _ *config.Config) {
			route.Get("/ping", func(*web.Request) *web.Response { return web.Text("pong") })
		}},
	})

	client.Get("/ping").AssertOK()

	mu.Lock()
	defer mu.Unlock()
	if want := []string{"tracker: GET /ping 200", "package: GET /ping 200"}; !slices.Equal(seen, want) {
		t.Errorf("the handlers received %q, want %q", seen, want)
	}
}

func TestALogHandlerReadsTheProcesssEnvironmentBesideAConfigOfItsOwn(t *testing.T) {
	t.Setenv("TRACKER_NAME", "tracker")
	var name string
	app, err := laravel.New(laravel.Options{
		Config: laraveltest.Config(),
		LogHandler: func(next slog.Handler, env *config.Env) (slog.Handler, error) {
			name = env.String("TRACKER_NAME", "")
			return next, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer app.Close()

	if name != "tracker" {
		t.Errorf("the log handler read TRACKER_NAME as %q, want the process's tracker", name)
	}
}

func TestALogHandlerThatFailsStopsTheApplication(t *testing.T) {
	_, err := laravel.New(laravel.Options{
		Config: laraveltest.Config(),
		Env:    config.NewEnv(nil),
		LogHandler: func(slog.Handler, *config.Env) (slog.Handler, error) {
			return nil, errors.New("the tracker's DSN isn't valid")
		},
	})
	if err == nil || !strings.Contains(err.Error(), "Options.LogHandler: the tracker's DSN isn't valid") {
		t.Errorf("New returned %v, want the log handler's error", err)
	}
}

func TestAnInvalidLogHandlerSettingStopsTheApplication(t *testing.T) {
	_, err := laravel.New(laravel.Options{
		Config: laraveltest.Config(),
		Env:    config.NewEnv(map[string]string{"TRACKER_ENABLED": "maybe"}),
		LogHandler: func(next slog.Handler, env *config.Env) (slog.Handler, error) {
			_ = env.Bool("TRACKER_ENABLED", true)

			return next, nil
		},
	})
	if err == nil || !strings.Contains(err.Error(), "TRACKER_ENABLED") {
		t.Errorf("New returned %v, want an error about TRACKER_ENABLED", err)
	}
}

var errCardDeclined = errors.New("the card was declined")

func TestAPackagesErrorsApplyBeforeTheApplications(t *testing.T) {
	var reports []string
	billing := registerFunc(func(app *laravel.Registrar) {
		app.Errors(web.Errors{
			Ignore: func(err error) bool { return errors.Is(err, errCardDeclined) },
			Report: func(ctx context.Context, err error) { reports = append(reports, "package") },
			Render: func(r *web.Request, err error) *web.Response {
				if errors.Is(err, errCardDeclined) {
					return web.Text("declined by the package").WithStatus(http.StatusPaymentRequired)
				}

				return nil
			},
			Respond: func(r *web.Request, res *web.Response, err error) *web.Response {
				return res.WithHeader("X-Handled-By", "package")
			},
		})
	})
	client := laraveltest.New(t, laravel.Options{
		Packages: []laravel.Package{billing},
		Routes: laravel.Routes{API: func(route *routing.Router, _ *config.Config) {
			route.Get("/checkout", func(r *web.Request) *web.Response { return web.Fail(errCardDeclined) })
			route.Get("/renew", func(r *web.Request) *web.Response { return web.Fail(fmt.Errorf("renewing: %w", errCardDeclined)) })
			route.Get("/broken", func(r *web.Request) *web.Response { return web.Fail(errors.New("broken")) })
		}},
		Errors: web.Errors{
			Report: func(ctx context.Context, err error) { reports = append(reports, "application") },
			Render: func(r *web.Request, err error) *web.Response {
				if r.URL.Path == "/api/renew" {
					return web.Text("declined by the application").WithStatus(http.StatusPaymentRequired)
				}

				return nil
			},
			Respond: func(r *web.Request, res *web.Response, err error) *web.Response {
				return res.WithHeader("X-Handled-By", res.Header.Get("X-Handled-By")+", application")
			},
		},
	})

	client.Get("/api/checkout").
		AssertStatus(http.StatusPaymentRequired).
		AssertSee("declined by the package").
		AssertHeader("X-Handled-By", "package, application").
		AssertNothingReported()
	client.Get("/api/renew").AssertSee("declined by the application")
	client.Get("/api/broken").AssertStatus(http.StatusInternalServerError)

	if want := []string{"package", "application"}; !slices.Equal(reports, want) {
		t.Errorf("the report hooks ran %v, want %v for the one error that isn't ignored", reports, want)
	}
}

func TestAPackageRespondReturningNilKeepsTheResponseForLaterHooks(t *testing.T) {
	first := registerFunc(func(app *laravel.Registrar) {
		app.Errors(web.Errors{
			Respond: func(r *web.Request, res *web.Response, err error) *web.Response {
				return res.WithHeader("X-First", "yes")
			},
		})
	})
	passthrough := registerFunc(func(app *laravel.Registrar) {
		app.Errors(web.Errors{
			Respond: func(r *web.Request, res *web.Response, err error) *web.Response {
				return nil
			},
		})
	})
	client := laraveltest.New(t, laravel.Options{
		Packages: []laravel.Package{first, passthrough},
		Routes: laravel.Routes{API: func(route *routing.Router, _ *config.Config) {
			route.Get("/boom", func(r *web.Request) *web.Response { return web.Abort(http.StatusNotFound) })
		}},
		Errors: web.Errors{
			Respond: func(r *web.Request, res *web.Response, err error) *web.Response {
				return res.WithHeader("X-App", "yes")
			},
		},
	})

	client.Get("/api/boom").
		AssertNotFound().
		AssertHeader("X-First", "yes").
		AssertHeader("X-App", "yes")
}

func TestConfigureRunsBeforePackageRegister(t *testing.T) {
	var seenName string
	_, err := laravel.New(laravel.Options{
		Config: config.Default(),
		Configure: func(cfg *config.Config, _ *config.Env) {
			cfg.App.Name = "ConfiguredApp"
		},
		Packages: []laravel.Package{
			registerFunc(func(app *laravel.Registrar) {
				seenName = app.Config().App.Name
			}),
		},
	})
	if err != nil {
		t.Fatalf("New returned %v", err)
	}
	if seenName != "ConfiguredApp" {
		t.Errorf("package Register saw App.Name = %q, want ConfiguredApp", seenName)
	}
}

func TestPackageRegisterSeesResolvedDefaultDatabaseConnection(t *testing.T) {
	var seenURL string
	cfg := laraveltest.Config()
	cfg.Database.Default = "reporting"
	app, err := laravel.New(laravel.Options{
		Config:  cfg,
		Drivers: databaseDrivers,
		Configure: func(cfg *config.Config, _ *config.Env) {
			cfg.Database.Connections = map[string]config.Connection{
				"reporting": {URL: "sqlite::memory:"},
			}
		},
		Packages: []laravel.Package{
			registerFunc(func(app *laravel.Registrar) {
				seenURL = app.Config().Database.URL
			}),
		},
	})
	if err != nil {
		t.Fatalf("New returned %v", err)
	}
	_ = app.Close()
	if seenURL != "sqlite::memory:" {
		t.Errorf("package Register saw Database.URL = %q, want sqlite::memory:", seenURL)
	}
}

func TestAPackageAddsBareRoutesWithoutGroupMiddleware(t *testing.T) {
	pkg := registerFunc(func(app *laravel.Registrar) {
		app.Bare(func(route *routing.Router, _ *config.Config) {
			route.Post("/webhooks/billing", func(r *web.Request) *web.Response {
				return web.Text(fmt.Sprintf("session=%t", r.HasSession()))
			}).Name("billing.webhook")
		})
	})

	client := laraveltest.New(t, laravel.Options{
		Packages: []laravel.Package{&quotes{}, pkg},
	})

	client.Post("/webhooks/billing", nil).AssertOK().
		AssertSee("session=false").
		AssertHeaderMissing("X-Inspiration")
}

func TestNilPackageCallbacksAreIgnored(t *testing.T) {
	app, err := laravel.New(laravel.Options{
		Config: laraveltest.Config(),
		Packages: []laravel.Package{registerFunc(func(app *laravel.Registrar) {
			app.Web(nil)
			app.API(nil)
			app.Bare(nil)
			app.Channels(nil)
			app.Middleware(nil)
			app.LogHandler(nil)
			app.ViewFuncs(nil)
			app.Schedule(nil)
		})},
	})
	if err != nil {
		t.Fatalf("New returned %v", err)
	}
	_ = app.Close()
}

func TestVendorPublishSkipsNonViewFiles(t *testing.T) {
	cfg := laraveltest.Config()
	cfg.App.BasePath = t.TempDir()
	pkg := registerFunc(func(app *laravel.Registrar) {
		app.Views("docs", fstest.MapFS{
			"page.html": {Data: []byte(`<p>{{.}}</p>`)},
			"note.txt":  {Data: []byte(`{{.}}`)},
			"README.md": {Data: []byte(`not a view`)},
		})
	})

	client := laraveltest.New(t, laravel.Options{Config: cfg, Packages: []laravel.Package{pkg}})
	client.Command("vendor:publish docs").AssertSuccessful().
		AssertErrorOutputContains("View copied to `resources/views/vendor/docs/page.html`.").
		AssertErrorOutputContains("View copied to `resources/views/vendor/docs/note.txt`.")

	if _, err := os.Stat(filepath.Join(cfg.App.BasePath, "resources", "views", "vendor", "docs", "README.md")); !os.IsNotExist(err) {
		t.Errorf("vendor:publish copied README.md (err=%v)", err)
	}
}

func TestMissingNamespacedViewErrorNamesTheNamespace(t *testing.T) {
	client := laraveltest.New(t, laravel.Options{Packages: []laravel.Package{&quotes{}}})

	_, err := view.Render(client.Context(), "inspire::missing", nil)
	if err == nil || !strings.Contains(err.Error(), "check the views registered for the inspire namespace") {
		t.Errorf("view.Render returned %v, want an error pointing to the inspire namespace", err)
	}
}

type packageTestCommand struct{}

func (*packageTestCommand) Name() string        { return "pkg:run" }
func (*packageTestCommand) Description() string { return "Package command" }
func (*packageTestCommand) Run(context.Context, *console.Console) error {
	return nil
}

type packageCommandWithAliases struct {
	*packageTestCommand
	aliases []string
	message string
}

func (c packageCommandWithAliases) Aliases() []string { return c.aliases }
func (c packageCommandWithAliases) Run(_ context.Context, out *console.Console) error {
	out.Line(c.message)
	return nil
}

func TestReplacingAPackageCommandCanKeepItsAlias(t *testing.T) {
	command := packageCommandWithAliases{&packageTestCommand{}, []string{"pkg"}, "package"}
	replacement := command
	replacement.message = "application"
	client := laraveltest.New(t, laravel.Options{
		Packages: []laravel.Package{registerFunc(func(app *laravel.Registrar) { app.Commands(command) })},
		Commands: []laravel.Command{replacement},
	})
	client.Command("pkg").AssertSuccessful().AssertOutputContains("application")
}

type badReplacementCommand struct{ packageTestCommand }

func (*badReplacementCommand) Flags(flags *flag.FlagSet) {
	flags.Bool("quiet", false, "conflicts with global --quiet")
}

func TestReplacingAPackageCommandStillChecksItsFlags(t *testing.T) {
	_, err := laravel.New(laravel.Options{
		Config:   laraveltest.Config(),
		Packages: []laravel.Package{registerFunc(func(app *laravel.Registrar) { app.Commands(&packageTestCommand{}) })},
		Commands: []laravel.Command{&badReplacementCommand{}},
	})
	if err == nil || !strings.Contains(err.Error(), "quiet") {
		t.Errorf("New returned %v, want a flag collision error for quiet", err)
	}
}

type recordingTransport struct {
	key  string
	sent *[]string
}

func (r recordingTransport) Send(_ context.Context, email *mail.Email) error {
	*r.sent = append(*r.sent, r.key+":"+email.Subject)
	return nil
}

type registerTestPackage struct {
	sent *[]string
}

func (p registerTestPackage) Register(app *laravel.Registrar) error {
	app.Mailer("marketing", recordingTransport{key: "pkg", sent: p.sent})
	return nil
}

type registerTestMail struct{}

func (registerTestMail) Build() mail.Message {
	return mail.Message{Subject: "Hello", Text: "World"}
}

func TestOptionsRegisterUsesTestEnv(t *testing.T) {
	var sent []string
	client := laraveltest.New(t, laravel.Options{
		Packages: []laravel.Package{registerTestPackage{sent: &sent}},
		Register: func(app *laravel.Registrar) error {
			env := app.Env()
			app.Mailer("marketing", recordingTransport{
				key:  env.String("MARKETING_KEY", ""),
				sent: &sent,
			})
			app.SocialProvider("gitlab", social.OAuth2{
				AuthorizeURL: "https://gitlab.example.com/oauth/authorize",
				TokenURL:     "https://gitlab.example.com/oauth/token",
				Scopes:       []string{"openid"},
				ClientID:     env.String("GITLAB_CLIENT_ID", ""),
				ClientSecret: env.String("GITLAB_CLIENT_SECRET", ""),
				User:         social.UserInfo("https://gitlab.example.com/oauth/userinfo"),
			})
			return nil
		},
		Routes: laravel.Routes{
			Web: func(route *routing.Router, _ *config.Config) {
				route.Get("/auth/gitlab", func(r *web.Request) *web.Response {
					return social.Redirect(r, "gitlab")
				})
			},
		},
	}, laraveltest.Env(map[string]string{
		"MARKETING_KEY":        "test-secret-key",
		"GITLAB_CLIENT_ID":     "gitlab-client-123",
		"GITLAB_CLIENT_SECRET": "gitlab-secret-456",
	}))

	if err := mail.Use("marketing").To(mail.Addr("taylor@laravel.com")).Send(client.Context(), registerTestMail{}); err != nil {
		t.Fatalf("mail.Use(marketing).Send: %v", err)
	}
	if !slices.Equal(sent, []string{"test-secret-key:Hello"}) {
		t.Fatalf("sent = %v, want [test-secret-key:Hello]", sent)
	}

	res := client.Get("/auth/gitlab").AssertStatus(302)
	loc := res.Header.Get("Location")
	if !strings.Contains(loc, "client_id=gitlab-client-123") {
		t.Fatalf("Location = %q, want client_id=gitlab-client-123", loc)
	}
}

func TestOptionsRegisterNamedStoresRespectEnvAndTestDefaults(t *testing.T) {
	customCache := cache.NewMemoryStore()
	customSession := session.NewMemoryStore(time.Hour)
	customFeature := feature.NewMemoryStore()
	customWorkflow := workflow.NewMemoryStore()
	flag := feature.Define("register_store_flag", func(context.Context, feature.Global) (bool, error) {
		return false, nil
	})

	opts := laravel.Options{
		Features: []feature.Definition{flag},
		Register: func(app *laravel.Registrar) error {
			app.CacheStore("custom-cache", customCache)
			app.SessionStore("custom-session", customSession)
			app.FeatureStore("custom-feature", customFeature)
			app.WorkflowStore("custom-workflow", customWorkflow)
			app.QueueConnection("custom-queue", queue.Connection{Driver: queue.SyncDriver, Queue: "default"})
			return nil
		},
	}

	// Selecting the custom stores via env routes writes into those stores.
	env := laraveltest.Env(map[string]string{
		"CACHE_STORE":      "custom-cache",
		"SESSION_DRIVER":   "custom-session",
		"FEATURE_STORE":    "custom-feature",
		"WORKFLOW_STORE":   "custom-workflow",
		"QUEUE_CONNECTION": "custom-queue",
	})
	selected := laraveltest.New(t, opts, env)
	if err := cache.Put(selected.Context(), "k", "v", time.Minute); err != nil {
		t.Fatalf("cache.Put: %v", err)
	}
	if err := feature.Activate(selected.Context(), flag); err != nil {
		t.Fatalf("feature.Activate: %v", err)
	}

	// A second app selecting the same custom stores sees those persisted values.
	selectedAgain := laraveltest.New(t, opts, env)
	if got, ok, err := cache.Get[string](selectedAgain.Context(), "k"); err != nil || !ok || got != "v" {
		t.Fatalf("selectedAgain cache.Get = (%q, %v, %v), want (\"v\", true, nil)", got, ok, err)
	}
	if active, err := feature.Active(selectedAgain.Context(), flag); err != nil || !active {
		t.Fatalf("selectedAgain feature.Active = (%v, %v), want (true, nil)", active, err)
	}

	// Default test env keeps FEATURE_STORE=memory and CACHE_STORE=memory, so
	// tests stay isolated from the custom stores registered by name.
	isolated := laraveltest.New(t, opts)
	if active, err := feature.Active(isolated.Context(), flag); err != nil || active {
		t.Fatalf("isolated feature.Active = (%v, %v), want (false, nil)", active, err)
	}
	if _, ok, err := cache.Get[string](isolated.Context(), "k"); err != nil || ok {
		t.Fatalf("isolated cache.Get = (%v, %v), want miss", ok, err)
	}
}
