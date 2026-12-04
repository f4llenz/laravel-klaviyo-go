package klaviyo_test

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"log/slog"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	laravel "go.laravel.com"
	"go.laravel.com/cache"
	"go.laravel.com/crypt"
	"go.laravel.com/db"
	"go.laravel.com/db/sqlite"
	"go.laravel.com/httpclient"
	"go.laravel.com/httpclienttest"
	"go.laravel.com/laraveltest"
	"go.laravel.com/queue"

	klaviyo "github.com/f4llenz/laravel-klaviyo-go"
)

// Sentinels: none can occur in base64, in hex or in an English error message. Searches for the
// phone use its digits, and searches for the email also use "zelda".
const (
	testKey     = "pk_SECRET-91zq~key"
	piiEmail    = "zelda.quux@example.org"
	piiPhone    = "+447700900123"
	piiDigits   = "7700900123"
	piiFirst    = "Zelda~Quux"
	testProfile = "01HZX0PROFILE0000000000000"
)

// sentinels are the strings no error text may hold.
var sentinels = []string{testKey, "SECRET-91zq", piiEmail, "zelda", piiDigits, piiFirst}

// credentials is the environment of an application that sends.
var credentials = map[string]string{"KLAVIYO_PRIVATE_API_KEY": testKey}

// newApp boots an application with pkg installed and an HTTP fake that fails every request no
// test answers.
func newApp(t testing.TB, pkg *klaviyo.Package, with ...laraveltest.Option) (*laraveltest.Client, *httpclienttest.Fake) {
	t.Helper()

	client := laraveltest.New(t, laravel.Options{Packages: []laravel.Package{pkg}}, with...)
	return client, httpclienttest.New(client).PreventStrayRequests()
}

// apiURL matches every request to Klaviyo's API.
const apiURL = "a.klaviyo.com/*"

// sendApp boots an application with the key whose requests to Klaviyo get answer.
func sendApp(t testing.TB, answer httpclienttest.Answer, with ...laraveltest.Option) (*laraveltest.Client, *httpclienttest.Fake) {
	t.Helper()
	client, fake := newApp(t, klaviyo.New(), append([]laraveltest.Option{laraveltest.Env(credentials)}, with...)...)
	return client, fake.Respond(apiURL, answer)
}

// loopbackApp boots an application with the key whose base URL is a loopback server, without the
// HTTP fake.
func loopbackApp(t testing.TB, baseURL string, with ...laraveltest.Option) *laraveltest.Client {
	t.Helper()
	env := map[string]string{"KLAVIYO_PRIVATE_API_KEY": testKey, "KLAVIYO_BASE_URL": baseURL}
	return laraveltest.New(t, laravel.Options{Packages: []laravel.Package{klaviyo.New()}},
		append([]laraveltest.Option{laraveltest.Env(env)}, with...)...)
}

// databaseApp boots an application with the key on a fresh SQLite database, with the HTTP fake.
func databaseApp(t testing.TB, pkg *klaviyo.Package, with ...laraveltest.Option) (*laraveltest.Client, *httpclienttest.Fake) {
	t.Helper()
	cfg := laraveltest.Config()
	cfg.Database.URL = "sqlite::memory:"
	client := laraveltest.New(t, laravel.Options{
		Config:   cfg,
		Drivers:  []db.Driver{sqlite.Driver},
		Packages: []laravel.Package{pkg},
	}, append([]laraveltest.Option{laraveltest.RefreshDatabase, laraveltest.Env(credentials)}, with...)...)
	return client, httpclienttest.New(client).PreventStrayRequests()
}

// queueTables creates the database queue's tables.
var queueTables = db.Migration{Name: "2026_12_03_000000_create_queue_tables", Run: func(ctx context.Context) error { return queue.CreateTables(ctx) }}

// worker returns the package with the settings of a worker test: no back-off, so one worker run
// makes every attempt of a failing job, then configure.
func worker(configure ...func(cfg *klaviyo.Config)) *klaviyo.Package {
	return klaviyo.New(append([]func(*klaviyo.Config){func(cfg *klaviyo.Config) { cfg.Backoff = nil }}, configure...)...)
}

// workerApp boots an application with the key on a fresh SQLite database whose default queue
// connection is the database, one that delays jobs, with the HTTP fake. The random part of a
// wait is zero.
func workerApp(t testing.TB, pkg *klaviyo.Package, with ...laraveltest.Option) (*laraveltest.Client, *httpclienttest.Fake) {
	t.Helper()
	cfg := laraveltest.Config()
	cfg.Database.URL = "sqlite::memory:"
	client := laraveltest.New(t, laravel.Options{
		Config:     cfg,
		Drivers:    []db.Driver{sqlite.Driver},
		Migrations: []db.Migration{queueTables},
		Packages:   []laravel.Package{pkg},
	}, append([]laraveltest.Option{laraveltest.RefreshDatabase, laraveltest.Queue("database"), laraveltest.Env(credentials)}, with...)...)
	klaviyo.SetJitter(klaviyo.From(client.Context()), func() time.Duration { return 0 })
	return client, httpclienttest.New(client).PreventStrayRequests()
}

// cacheTables creates the database cache's tables.
var cacheTables = db.Migration{Name: "2026_12_03_000001_create_cache_tables", Run: cache.CreateTables}

// databaseCacheApp is workerApp on a file database with CACHE_STORE=database, so the web code and
// the worker share the cache in the database, as in production.
func databaseCacheApp(t testing.TB, pkg *klaviyo.Package, with ...laraveltest.Option) (*laraveltest.Client, *httpclienttest.Fake) {
	t.Helper()
	cfg := laraveltest.Config()
	cfg.Database.URL = "sqlite://" + filepath.Join(t.TempDir(), "app.sqlite")
	cfg.Cache.Store = "database"
	client := laraveltest.New(t, laravel.Options{
		Config:     cfg,
		Drivers:    []db.Driver{sqlite.Driver},
		Migrations: []db.Migration{queueTables, cacheTables},
		Packages:   []laravel.Package{pkg},
	}, append([]laraveltest.Option{laraveltest.RefreshDatabase, laraveltest.Queue("database"), laraveltest.Env(credentials)}, with...)...)
	if _, ok := cache.Memo(client.Context()).Store().(*cache.DatabaseStore); !ok {
		t.Fatalf("the cache store is %T, want the database store", cache.Memo(client.Context()).Store())
	}
	klaviyo.SetJitter(klaviyo.From(client.Context()), func() time.Duration { return 0 })
	return client, httpclienttest.New(client).PreventStrayRequests()
}

// work runs the worker until no job is ready.
func work(t testing.TB, client *laraveltest.Client) {
	t.Helper()
	client.Command("queue:work --stop-when-empty").AssertSuccessful()
}

// row is one row of the jobs or failed_jobs table, read as stored.
type row struct {
	Payload string `db:"payload"`
}

// payloads returns the raw payload column of table.
func payloads(t testing.TB, client *laraveltest.Client, table string) []string {
	t.Helper()
	rows, err := db.Table(table).Select("payload").Get[row](client.Context())
	if err != nil {
		t.Fatal(err)
	}
	out := make([]string, len(rows))
	for i, r := range rows {
		out[i] = r.Payload
	}
	return out
}

// failedErrors returns the error column of failed_jobs.
func failedErrors(t testing.TB, client *laraveltest.Client) []string {
	t.Helper()
	rows, err := db.Table("failed_jobs").Select("error").Get[struct {
		Error string `db:"error"`
	}](client.Context())
	if err != nil {
		t.Fatal(err)
	}
	out := make([]string, len(rows))
	for i, r := range rows {
		out[i] = r.Error
	}
	return out
}

// logTo sends the application's log, at debug level, to buf.
func logTo(buf *syncBuffer) laraveltest.Option {
	return laraveltest.OptionFunc(func(_ testing.TB, options *laravel.Options) {
		options.Logger = slog.New(slog.NewTextHandler(buf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	})
}

// syncBuffer is a bytes.Buffer that the application's goroutines may write together.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// imported answers an upsert as Klaviyo does: the profile with its ID.
func imported(status int) httpclienttest.Response {
	return httpclienttest.JSON(map[string]any{"data": map[string]any{"type": "profile", "id": testProfile}}).WithStatus(status)
}

// klaviyoError answers with Klaviyo's error document.
func klaviyoError(status int, code, detail string) httpclienttest.Response {
	return httpclienttest.JSON(map[string]any{"errors": []any{map[string]any{
		"id": "2c76424d", "status": status, "code": code, "title": "Invalid input.", "detail": detail,
		"source": map[string]any{"pointer": "/data/attributes/phone_number"},
	}}}).WithStatus(status)
}

// listen adds listeners to the application.
func listen(listeners ...laravel.Listener) laraveltest.Option {
	return laraveltest.OptionFunc(func(_ testing.TB, options *laravel.Options) {
		options.Listeners = append(options.Listeners, listeners...)
	})
}

// httpDefaults sets the application's own HTTP client options.
func httpDefaults(change func(c *httpclient.Client) *httpclient.Client) laraveltest.Option {
	return laraveltest.OptionFunc(func(_ testing.TB, options *laravel.Options) { options.HTTP = change })
}

// deliveries records the delivery events of one application, in order.
type deliveries struct {
	mu     sync.Mutex
	events []any
	err    error // what each listener returns
}

func (d *deliveries) add(e any) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.events = append(d.events, e)
	return d.err
}

// option installs the listeners.
func (d *deliveries) option() laraveltest.Option {
	return listen(
		laravel.Listen(func(_ context.Context, e klaviyo.Sent) error { return d.add(e) }),
		laravel.Listen(func(_ context.Context, e klaviyo.Failed) error { return d.add(e) }),
	)
}

// all returns the events received so far.
func (d *deliveries) all() []any {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]any(nil), d.events...)
}

// eventsOf returns the events of one type that d received.
func eventsOf[T any](d *deliveries) []T {
	var out []T
	for _, e := range d.all() {
		if e, ok := e.(T); ok {
			out = append(out, e)
		}
	}
	return out
}

// testNow is the frozen time of tests that check times.
var testNow = time.Date(2026, time.December, 3, 12, 0, 0, 0, time.UTC)

// validProfile is a profile that passes validation; tests change one field of it.
func validProfile() klaviyo.Profile {
	return klaviyo.Profile{Ref: "user-7", Email: piiEmail, Phone: piiPhone, FirstName: piiFirst}
}

// validEvent is an event that passes validation.
func validEvent() klaviyo.Event {
	return klaviyo.Event{Ref: "order-9", Metric: "Placed Order", Email: piiEmail, Properties: map[string]any{"order_id": "A-1"}}
}

// validSubscription is an email and SMS marketing subscription that passes validation.
func validSubscription() klaviyo.Subscription {
	return klaviyo.Subscription{
		Ref: "consent-1", Email: piiEmail, Phone: piiPhone,
		EmailMarketing: klaviyo.Consent{Given: true}, SMSMarketing: klaviyo.Consent{Given: true},
	}
}

// validUnsubscription withdraws email and SMS marketing.
func validUnsubscription() klaviyo.Unsubscription {
	return klaviyo.Unsubscription{Ref: "consent-2", Email: piiEmail, Phone: piiPhone, EmailMarketing: true, SMSMarketing: true}
}

// withCache makes store the application's cache store.
func withCache(store cache.Store) laraveltest.Option {
	return laraveltest.OptionFunc(func(_ testing.TB, options *laravel.Options) { options.Cache = store })
}

// errCacheDown is the error of a sharedStore that is down. Its text holds a marker that no report
// may print.
var errCacheDown = errors.New("cache down: MARKER-c4ch3")

// sharedStore is a store that is neither the memory store nor the discard store by type, as a
// database or redis store is not. It can fail for the consent marks only, and it records what is
// written to them.
type sharedStore struct {
	*cache.MemoryStore
	fail    atomic.Bool
	mu      sync.Mutex
	written []string // keys and values of the consent marks
	other   []string // the consent keys changed other than by a compare-and-swap
}

func newSharedStore() *sharedStore { return &sharedStore{MemoryStore: cache.NewMemoryStore()} }

func (s *sharedStore) consent(key string) bool { return strings.Contains(key, "klaviyo:consent:") }

func (s *sharedStore) Get(ctx context.Context, key string) ([]byte, error) {
	if s.fail.Load() && s.consent(key) {
		return nil, errCacheDown
	}
	return s.MemoryStore.Get(ctx, key)
}

func (s *sharedStore) CompareAndSwap(ctx context.Context, key string, old, value []byte, ttl time.Duration) (bool, error) {
	if s.consent(key) {
		if s.fail.Load() {
			return false, errCacheDown
		}
		s.mu.Lock()
		s.written = append(s.written, key, string(value))
		s.mu.Unlock()
	}
	return s.MemoryStore.CompareAndSwap(ctx, key, old, value, ttl)
}

func (s *sharedStore) note(key string) {
	if s.consent(key) {
		s.mu.Lock()
		s.other = append(s.other, key)
		s.mu.Unlock()
	}
}

func (s *sharedStore) Put(ctx context.Context, key string, value []byte, ttl time.Duration) error {
	s.note(key)
	return s.MemoryStore.Put(ctx, key, value, ttl)
}

func (s *sharedStore) Increment(ctx context.Context, key string, by int64) (int64, bool, error) {
	s.note(key)
	return s.MemoryStore.Increment(ctx, key, by)
}

func (s *sharedStore) Forget(ctx context.Context, key string) error {
	s.note(key)
	return s.MemoryStore.Forget(ctx, key)
}

// writes returns the keys and values written to the consent marks.
func (s *sharedStore) writes() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return strings.Join(s.written, "\n")
}

// markKey computes the cache key of a consent mark, by the documented rule.
func markKey(t testing.TB, ctx context.Context, channel klaviyo.Channel, address string) string {
	t.Helper()
	enc, err := crypt.From(ctx)
	if err != nil {
		t.Fatal(err)
	}
	mac := hmac.New(sha256.New, enc.Keys()[0])
	mac.Write([]byte("klaviyo.consent\x00" + string(channel) + "\x00" + address))
	return "klaviyo:consent:" + hex.EncodeToString(mac.Sum(nil)[:16])
}

// markOf returns the generations of a consent mark, and whether it exists.
func markOf(t testing.TB, ctx context.Context, channel klaviyo.Channel, address string) (sub, unsub int64, found bool) {
	t.Helper()
	raw, found, err := cache.Get[string](ctx, markKey(t, ctx, channel, address))
	if err != nil {
		t.Fatal(err)
	}
	if found {
		a, b, ok := strings.Cut(raw, ":")
		if !ok {
			t.Fatalf("mark %q is not two numbers", raw)
		}
		sub, unsub = mustInt(t, a), mustInt(t, b)
	}
	return sub, unsub, found
}

func mustInt(t testing.TB, s string) int64 {
	t.Helper()
	n, err := strconv.ParseInt(s, 10, 64)
	if err != nil {
		t.Fatalf("%q is not a number", s)
	}
	return n
}
