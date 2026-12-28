package klaviyo_test

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	laravel "go.laravel.com"
	"go.laravel.com/cache"
	"go.laravel.com/db"
	"go.laravel.com/db/sqlite"
	"go.laravel.com/httpclienttest"
	"go.laravel.com/laraveltest"

	klaviyo "github.com/f4llenz/laravel-klaviyo-go"
)

var errDropped = errors.New("the connection dropped")

// droppingDriver is the SQLite driver on a file, with a connection that can drop as one to a
// database server does: before the server runs a write, or after it and before the answer arrived.
type droppingDriver struct {
	db.Driver
	path string
	drop atomic.Pointer[drop]
}

// drop loses the connection of the next write to a cache key that holds key, and runs during before
// the framework sees the loss and repeats the write.
type drop struct {
	key    string
	made   bool // the write was made
	during func()
}

func (d *droppingDriver) Open(db.Config) (*sql.DB, db.Dialect, error) {
	return sql.OpenDB(droppingConnector{d}), db.SQLite, nil
}

func (d *droppingDriver) Failure(err error) db.Failure {
	if errors.Is(err, errDropped) {
		return db.LostConnection
	}
	return d.Driver.Failure(err)
}

// droppingConnector opens the connections of a droppingDriver.
type droppingConnector struct{ d *droppingDriver }

func (c droppingConnector) Connect(context.Context) (driver.Conn, error) {
	conn, err := c.Driver().Open(c.d.path + "?_pragma=busy_timeout(5000)&_pragma=journal_mode(wal)&_time_format=sqlite&_timezone=UTC&_txlock=immediate")
	if err != nil {
		return nil, err
	}
	return &droppingConn{conn.(sqliteConn), c.d}, nil
}

// Driver returns the database/sql driver under the framework's SQLite driver.
func (c droppingConnector) Driver() driver.Driver {
	pool, _, err := c.d.Driver.Open(db.Config{URL: "sqlite::memory:"})
	if err != nil {
		panic(err)
	}
	defer func() { _ = pool.Close() }()
	return pool.Driver()
}

type sqliteConn interface {
	driver.Conn
	driver.ConnBeginTx
	driver.ConnPrepareContext
	driver.ExecerContext
	driver.QueryerContext
}

type droppingConn struct {
	sqliteConn
	d *droppingDriver
}

func (c *droppingConn) ExecContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	next := c.d.drop.Load()
	if next == nil || !next.names(args) || !c.d.drop.CompareAndSwap(next, nil) {
		return c.sqliteConn.ExecContext(ctx, query, args)
	}
	if next.made {
		if _, err := c.sqliteConn.ExecContext(ctx, query, args); err != nil {
			return nil, err
		}
	}
	next.during()
	return nil, errDropped
}

func (p *drop) names(args []driver.NamedValue) bool {
	for _, a := range args {
		if s, ok := a.Value.(string); ok && strings.Contains(s, p.key) {
			return true
		}
	}
	return false
}

// droppingApp is consentApp on a file database whose driver is d, with CACHE_STORE=database. It
// does without laraveltest.RefreshDatabase, because the framework repeats no write inside the
// transaction that holds such a test.
func droppingApp(t *testing.T) (*laraveltest.Client, *httpclienttest.Fake, *deliveries, *droppingDriver) {
	t.Helper()
	d := &droppingDriver{Driver: sqlite.Driver, path: filepath.Join(t.TempDir(), "app.sqlite")}
	cfg := laraveltest.Config()
	cfg.Database.URL = "sqlite://" + d.path
	cfg.Cache.Store = "database"
	events := &deliveries{}
	client := laraveltest.New(t, laravel.Options{
		Config:     cfg,
		Drivers:    []db.Driver{d},
		Migrations: []db.Migration{queueTables, cacheTables},
		Packages:   []laravel.Package{worker()},
	}, listenSuperseded(events), laraveltest.Queue("database"), laraveltest.Env(credentials))
	client.Command("migrate --force").AssertSuccessful()
	if _, ok := cache.From(client.Context()).Store().(*cache.DatabaseStore); !ok {
		t.Fatalf("the cache store is %T, want the database store", cache.From(client.Context()).Store())
	}
	return client, httpclienttest.New(client).PreventStrayRequests().Respond(apiURL, accepted), events, d
}

// lostEitherWay runs test for a write that was made before its connection dropped, and for one that
// was not.
func lostEitherWay(t *testing.T, test func(t *testing.T, made bool)) {
	for name, made := range map[string]bool{"write made": true, "write not made": false} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			test(t, made)
		})
	}
}

// The framework repeats a write once when its connection drops, and the repeated compare-and-swap
// finds the mark changed, by the call's own first run or by a later call. Whatever ran meanwhile,
// the withdrawal is the one request that is made.
func TestLostConnectionDoesNotUndoAWithdrawal(t *testing.T) {
	t.Parallel()
	for name, tt := range map[string]struct {
		before, during []klaviyo.Item
		dropped        klaviyo.Item
		superseded     int
	}{
		"a first mark":                    {dropped: grant, during: []klaviyo.Item{withdraw}, superseded: 1},
		"a later mark":                    {before: []klaviyo.Item{grant}, dropped: grant, during: []klaviyo.Item{withdraw}, superseded: 2},
		"another subscribe in between":    {dropped: grant, during: []klaviyo.Item{withdraw, grant, withdraw}, superseded: 3},
		"a channel not yet marked":        {dropped: validSubscription(), during: []klaviyo.Item{validUnsubscription()}, superseded: 1},
		"the withdrawal's own connection": {dropped: withdraw, during: []klaviyo.Item{grant}, superseded: 1},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			lostEitherWay(t, func(t *testing.T, made bool) {
				client, requests, events, d := droppingApp(t)
				queueEach(t, client, tt.before)
				d.drop.Store(&drop{key: "klaviyo:consent:", made: made, during: func() { queueEach(t, client, tt.during) }})
				queueItems(t, client, tt.dropped)
				if d.drop.Load() != nil {
					t.Fatal("no connection dropped")
				}
				work(t, client)
				requests.AssertSentCount(1)
				for _, r := range requests.Sent() {
					if !strings.HasSuffix(r.URL, "bulk-delete-jobs") {
						t.Errorf("a request to %s, want the unsubscribe only", r.URL)
					}
				}
				if s := superseded(events); len(s) != tt.superseded {
					t.Errorf("Superseded %+v, want %d", s, tt.superseded)
				}
				client.AssertDatabaseCount("jobs", 0).AssertDatabaseCount("failed_jobs", 0)
			})
		})
	}
}

// queueEach queues each item in a call of its own.
func queueEach(t *testing.T, client *laraveltest.Client, items []klaviyo.Item) {
	t.Helper()
	for _, item := range items {
		queueItems(t, client, item)
	}
}

// A subscribe that lost its connection stays below an unsubscribe that a third call has already
// answered with a subscribe: only the third call's request is made.
func TestLostConnectionBelowASupersededWithdrawal(t *testing.T) {
	t.Parallel()
	lostEitherWay(t, func(t *testing.T, made bool) {
		client, requests, events, d := droppingApp(t)
		client.TravelTo(testNow)
		newest := grant
		newest.Ref, newest.ListID = "newest", "LISTB"
		d.drop.Store(&drop{key: "klaviyo:consent:", made: made, during: func() { queueEach(t, client, []klaviyo.Item{withdraw, newest}) }})
		queueItems(t, client, grant)
		work(t, client)
		requests.AssertSentCount(1)
		if body := string(requests.Sent()[0].Body); !strings.Contains(body, "LISTB") {
			t.Errorf("the request is not the newest subscribe: %s", body)
		}
		if s := superseded(events); len(s) != 2 {
			t.Errorf("Superseded %+v, want the first subscribe and the unsubscribe", s)
		}
	})
}

// Send makes its request without a look at the mark, so it leaves out what was withdrawn while its
// connection was lost.
func TestLostConnectionInSend(t *testing.T) {
	t.Parallel()
	for name, tt := range map[string]struct {
		item     klaviyo.Subscription
		requests int
	}{
		"no channel left":  {item: grant, requests: 1},
		"one channel left": {item: validSubscription(), requests: 2},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			lostEitherWay(t, func(t *testing.T, made bool) {
				client, requests, events, d := droppingApp(t)
				d.drop.Store(&drop{key: "klaviyo:consent:", made: made, during: func() { sendItems(t, client, withdraw) }})
				sendItems(t, client, tt.item)
				requests.AssertSentCount(tt.requests)
				if url := requests.Sent()[0].URL; !strings.HasSuffix(url, "bulk-delete-jobs") {
					t.Errorf("the first request is to %s, want the unsubscribe", url)
				}
				for _, r := range requests.Sent()[1:] {
					if body := string(r.Body); strings.Contains(body, `"email":{`) || !strings.Contains(body, `"sms":{`) {
						t.Errorf("the subscribe is not for SMS only: %s", body)
					}
				}
				s := superseded(events)
				if len(s) != 1 || s[0].Ref != tt.item.Ref || len(s[0].Channels) != 1 || s[0].Channels[0] != klaviyo.ChannelEmailMarketing {
					t.Errorf("Superseded %+v, want the subscribe's email channel", s)
				}
			})
		})
	}
}

// A Superseded listener's error does not stop Send, which returns it as a *DispatchError.
func TestSendReturnsASupersededListenersError(t *testing.T) {
	t.Parallel()
	client, requests, events, d := droppingApp(t)
	events.err = errors.New("listener failed")
	d.drop.Store(&drop{key: "klaviyo:consent:", made: true, during: func() { sendItems(t, client, withdraw) }})
	err := klaviyo.Send(client.Context(), validSubscription())
	if _, ok := errors.AsType[*klaviyo.DispatchError](err); !ok || !errors.Is(err, events.err) {
		t.Errorf("Send: %v, want a *DispatchError with the listener's error", err)
	}
	requests.AssertSentCount(2)
}
