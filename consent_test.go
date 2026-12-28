package klaviyo_test

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	laravel "go.laravel.com"
	"go.laravel.com/cache"
	"go.laravel.com/db"
	"go.laravel.com/db/sqlite"
	"go.laravel.com/httpclienttest"
	"go.laravel.com/laraveltest"
	"go.laravel.com/queue"

	klaviyo "github.com/f4llenz/laravel-klaviyo-go"
)

const (
	subscribeURL   = "a.klaviyo.com/api/profile-subscription-bulk-create-jobs"
	unsubscribeURL = "a.klaviyo.com/api/profile-subscription-bulk-delete-jobs"
)

var (
	yes      = klaviyo.Consent{Given: true}
	grant    = klaviyo.Subscription{Ref: "grant", Email: piiEmail, EmailMarketing: yes}
	withdraw = klaviyo.Unsubscription{Ref: "withdraw", Email: piiEmail, EmailMarketing: true}
)

// slowRetry retries a failed job after one minute, so a newer write can come first.
func slowRetry(cfg *klaviyo.Config) { cfg.Backoff = []time.Duration{time.Minute} }

// superseded returns the Superseded events d received.
func superseded(d *deliveries) []klaviyo.Superseded { return eventsOf[klaviyo.Superseded](d) }

// listenSuperseded records the Superseded events in d.
func listenSuperseded(d *deliveries) laraveltest.Option {
	return listen(laravel.Listen(func(_ context.Context, e klaviyo.Superseded) error { return d.add(e) }))
}

// consentApp is workerApp with a listener for Superseded too.
func consentApp(t *testing.T, configure func(*klaviyo.Config), with ...laraveltest.Option) (*laraveltest.Client, *httpclienttest.Fake, *deliveries) {
	t.Helper()
	d := &deliveries{}
	opts := append([]laraveltest.Option{d.option(), listenSuperseded(d)}, with...)
	pkg := worker()
	if configure != nil {
		pkg = worker(configure)
	}
	client, requests := workerApp(t, pkg, opts...)
	return client, requests, d
}

// sendItems sends items and fails the test on an error.
func sendItems(t *testing.T, client *laraveltest.Client, items ...klaviyo.Item) {
	t.Helper()
	if err := klaviyo.Send(client.Context(), items...); err != nil {
		t.Fatalf("Send: %v", err)
	}
}

func TestNewerUnsubscribeLeavesItsChannelOut(t *testing.T) {
	t.Parallel()
	client, requests, d := consentApp(t, slowRetry)
	requests.Respond(subscribeURL, httpclienttest.NewSequence(httpclienttest.Status(503), httpclienttest.Status(202)))
	requests.Respond(unsubscribeURL, httpclienttest.Status(202))
	queueItems(t, client, klaviyo.Subscription{Ref: "user-7", Email: piiEmail, Phone: piiPhone, EmailMarketing: yes, SMSMarketing: yes})
	work(t, client) // 503: Klaviyo's outcome is not known
	queueItems(t, client, klaviyo.Unsubscription{Ref: "user-7", Email: piiEmail, EmailMarketing: true})
	work(t, client)
	requests.AssertSentCount(2)
	client.Travel(61 * time.Second)
	work(t, client)
	requests.AssertSentCount(3)
	body := string(requests.Sent()[2].Body)
	if strings.Contains(body, `"email":{"marketing"`) || !strings.Contains(body, `"sms":{"marketing":{"consent":"SUBSCRIBED"}}`) {
		t.Errorf("the retry must subscribe SMS only: %s", body)
	}
	s := superseded(d)
	if len(s) != 1 || s[0].Kind != klaviyo.KindSubscribe || s[0].Ref != "user-7" || len(s[0].Channels) != 1 || s[0].Channels[0] != klaviyo.ChannelEmailMarketing {
		t.Errorf("Superseded %+v, want email.marketing of the subscribe", s)
	}
	if sent := eventsOf[klaviyo.Sent](d); len(sent) != 2 || sent[1].Kind != klaviyo.KindSubscribe {
		t.Errorf("Sent %+v, want the unsubscribe, then the subscribe", sent)
	}
	client.AssertDatabaseCount("jobs", 0).AssertDatabaseCount("failed_jobs", 0)
}

func TestNewerUnsubscribeEndsAnOlderSubscribe(t *testing.T) {
	t.Parallel()
	client, requests, d := consentApp(t, slowRetry)
	requests.Respond(subscribeURL, httpclienttest.Status(503))
	requests.Respond(unsubscribeURL, httpclienttest.Status(202))
	queueItems(t, client, klaviyo.Subscription{Ref: "user-7", Email: piiEmail, Phone: piiPhone, EmailMarketing: yes, SMSMarketing: yes})
	work(t, client)
	queueItems(t, client, klaviyo.Unsubscription{Email: "Zelda.Quux@Example.org", Phone: piiPhone, EmailMarketing: true, SMSMarketing: true})
	work(t, client)
	client.Travel(61 * time.Second)
	work(t, client)
	requests.AssertSentCount(2)
	client.AssertDatabaseCount("jobs", 0).AssertDatabaseCount("failed_jobs", 0)
	if s := superseded(d); len(s) != 1 || len(s[0].Channels) != 2 {
		t.Errorf("Superseded %+v, want one with two channels", s)
	}
	for _, e := range d.all() {
		if sent, ok := e.(klaviyo.Sent); ok && sent.Kind == klaviyo.KindSubscribe {
			t.Error("Sent for the left-out subscribe")
		}
		if _, ok := e.(klaviyo.Failed); ok {
			t.Error("Failed for the left-out subscribe")
		}
	}
}

func TestNewerSubscribeEndsAnOlderUnsubscribe(t *testing.T) {
	t.Parallel()
	client, requests, d := consentApp(t, slowRetry)
	requests.Respond(unsubscribeURL, httpclienttest.Status(503))
	requests.Respond(subscribeURL, httpclienttest.Status(202))
	queueItems(t, client, klaviyo.Unsubscription{Ref: "user-7", Email: piiEmail, EmailMarketing: true})
	work(t, client)
	queueItems(t, client, grant)
	work(t, client)
	client.Travel(61 * time.Second)
	work(t, client)
	requests.AssertSentCount(2)
	client.AssertDatabaseCount("jobs", 0).AssertDatabaseCount("failed_jobs", 0)
	if s := superseded(d); len(s) != 1 || s[0].Kind != klaviyo.KindUnsubscribe || s[0].Ref != "user-7" {
		t.Errorf("Superseded %+v, want the unsubscribe", s)
	}
}

func TestMarksArePerChannelAddressAndKind(t *testing.T) {
	t.Parallel()
	client, requests, d := consentApp(t, slowRetry)
	requests.Respond(subscribeURL, httpclienttest.NewSequence(httpclienttest.Status(503), httpclienttest.Status(202)))
	requests.Respond(unsubscribeURL, httpclienttest.Status(202))
	queueItems(t, client, klaviyo.Subscription{Email: piiEmail, EmailMarketing: yes, ListID: "LISTA"})
	work(t, client) // 503
	// An SMS unsubscribe for the same person, an email unsubscribe for another person, and a
	// second email subscribe to another list.
	queueItems(t, client,
		klaviyo.Unsubscription{Phone: piiPhone, SMSMarketing: true},
		klaviyo.Unsubscription{Email: "other@example.org", EmailMarketing: true},
		klaviyo.Subscription{Email: piiEmail, EmailMarketing: yes, ListID: "LISTB"},
	)
	work(t, client)
	requests.AssertSentCount(4)
	client.Travel(61 * time.Second)
	work(t, client)
	requests.AssertSentCount(5)
	if last := string(requests.Sent()[4].Body); !strings.Contains(last, `"email":{"marketing":{"consent":"SUBSCRIBED"}}`) || !strings.Contains(last, "LISTA") {
		t.Errorf("the older subscribe was changed: %s", last)
	}
	if s := superseded(d); len(s) != 0 {
		t.Errorf("Superseded %+v, want none", s)
	}
}

func TestTwoSubscriptionsInOneCallBothRun(t *testing.T) {
	t.Parallel()
	client, requests, d := consentApp(t, nil)
	requests.Respond(apiURL, accepted)
	queueItems(t, client,
		klaviyo.Subscription{Email: piiEmail, EmailMarketing: yes, ListID: "LISTA"},
		klaviyo.Subscription{Email: piiEmail, EmailMarketing: yes, ListID: "LISTB"})
	work(t, client)
	requests.AssertSentCount(2)
	if s := superseded(d); len(s) != 0 {
		t.Errorf("Superseded %+v, want none", s)
	}
}

func TestTheTwoSMSChannelsHaveTheirOwnMarks(t *testing.T) {
	t.Parallel()
	client, requests, d := consentApp(t, slowRetry)
	requests.Respond(subscribeURL, httpclienttest.NewSequence(httpclienttest.Status(503), httpclienttest.Status(202)))
	requests.Respond(unsubscribeURL, httpclienttest.Status(202))
	queueItems(t, client, klaviyo.Subscription{Phone: piiPhone, SMSTransactional: yes})
	work(t, client)
	queueItems(t, client, klaviyo.Unsubscription{Phone: piiPhone, SMSMarketing: true})
	work(t, client)
	client.Travel(61 * time.Second)
	work(t, client)
	requests.AssertSentCount(3)
	if s := superseded(d); len(s) != 0 {
		t.Errorf("Superseded %+v, want none", s)
	}
}

func TestSentUnsubscribeStopsAQueuedSubscribe(t *testing.T) {
	t.Parallel()
	for name, answer := range map[string]httpclienttest.Response{"accepted": httpclienttest.Status(202), "failed": httpclienttest.Status(500)} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			client, requests, _ := consentApp(t, slowRetry)
			requests.Respond(subscribeURL, httpclienttest.Status(503))
			requests.Respond(unsubscribeURL, answer)
			queueItems(t, client, grant)
			work(t, client)
			err := klaviyo.Send(client.Context(), withdraw)
			if (err != nil) != (name == "failed") {
				t.Fatalf("Send: %v", err)
			}
			client.Travel(61 * time.Second)
			work(t, client)
			requests.AssertSentCount(2)
			client.AssertDatabaseCount("jobs", 0).AssertDatabaseCount("failed_jobs", 0)
		})
	}
}

func TestFailedSubscribeKeepsItsMark(t *testing.T) {
	t.Parallel()
	client, requests, _ := consentApp(t, slowRetry)
	requests.Respond(unsubscribeURL, httpclienttest.NewSequence(httpclienttest.Status(503), httpclienttest.Status(202)))
	requests.Respond(subscribeURL, klaviyoError(400, "invalid", "bad"))
	queueItems(t, client, withdraw)
	work(t, client)
	if err := klaviyo.Send(client.Context(), grant); err == nil {
		t.Fatal("Send of the subscribe: nil, want the 400")
	}
	client.Travel(61 * time.Second)
	work(t, client)
	requests.AssertSentCount(2)
	client.AssertDatabaseCount("jobs", 0).AssertDatabaseCount("failed_jobs", 0)
}

// Trace 1: a subscribe waits (503); an unsubscribe is queued and sent; a direct subscribe fails
// with a 400; the old subscribe is retried. It is below the unsubscribe: no request.
func TestTraceFailedDirectSubscribe(t *testing.T) {
	t.Parallel()
	client, requests, d := consentApp(t, slowRetry)
	requests.Respond(subscribeURL, httpclienttest.NewSequence(httpclienttest.Status(503), klaviyoError(400, "invalid", "bad"), httpclienttest.Status(202)))
	requests.Respond(unsubscribeURL, httpclienttest.Status(202))
	queueItems(t, client, grant)
	work(t, client)
	queueItems(t, client, withdraw)
	work(t, client)
	if err := klaviyo.Send(client.Context(), grant); err == nil {
		t.Fatal("Send of the direct subscribe: nil, want the 400")
	}
	client.Travel(61 * time.Second)
	work(t, client)
	requests.AssertSentCount(3)
	if last := requests.Sent()[2].URL; !strings.HasSuffix(last, "bulk-create-jobs") {
		t.Errorf("the last request is %s, want the failed direct subscribe", last)
	}
	client.AssertDatabaseCount("jobs", 0).AssertDatabaseCount("failed_jobs", 0)
	if s := superseded(d); len(s) != 1 || s[0].Kind != klaviyo.KindSubscribe || s[0].Ref != "grant" {
		t.Errorf("Superseded %+v", s)
	}
}

// Trace 2: an unsubscribe waits (503); a queued subscribe fails with a 400; the unsubscribe is
// retried. It is below the newer subscribe: no request. The failed subscribe is in failed_jobs.
func TestTraceFailedQueuedSubscribe(t *testing.T) {
	t.Parallel()
	client, requests, d := consentApp(t, slowRetry)
	requests.Respond(unsubscribeURL, httpclienttest.Status(503))
	requests.Respond(subscribeURL, klaviyoError(400, "invalid", "bad"))
	queueItems(t, client, withdraw)
	work(t, client)
	queueItems(t, client, grant)
	work(t, client)
	client.Travel(61 * time.Second)
	work(t, client)
	requests.AssertSentCount(2)
	if last := requests.Sent()[1].URL; !strings.HasSuffix(last, "bulk-create-jobs") {
		t.Errorf("the last request is %s, want the subscribe", last)
	}
	client.AssertDatabaseCount("jobs", 0).AssertDatabaseCount("failed_jobs", 1)
	if s := superseded(d); len(s) != 1 || s[0].Kind != klaviyo.KindUnsubscribe {
		t.Errorf("Superseded %+v, want the unsubscribe", s)
	}
}

// Trace 4: an unsubscribe waits (429); a subscribe is queued and accepted; a second, direct
// subscribe fails; the unsubscribe is retried: no request.
func TestTraceUnsubscribeBehindADeliveredSubscribe(t *testing.T) {
	t.Parallel()
	client, requests, _ := consentApp(t, nil)
	requests.Respond(unsubscribeURL, throttled("600"))
	requests.Respond(subscribeURL, httpclienttest.NewSequence(httpclienttest.Status(202), klaviyoError(400, "invalid", "bad")))
	queueItems(t, client, withdraw)
	work(t, client)
	queueItems(t, client, grant)
	work(t, client)
	if err := klaviyo.Send(client.Context(), grant); err == nil {
		t.Fatal("the second subscribe: nil, want the 400")
	}
	client.Travel(601 * time.Second)
	work(t, client)
	requests.AssertSentCount(3)
	if last := requests.Sent()[2].URL; !strings.HasSuffix(last, "bulk-create-jobs") {
		t.Errorf("the last request is %s, want the second subscribe", last)
	}
	client.AssertDatabaseCount("jobs", 0).AssertDatabaseCount("failed_jobs", 0)
}

// Trace 5: a subscribe is queued; the kill switch goes on; the job fails; an unsubscribe is queued
// and fails; the switch goes off; queue:retry all. One request, the unsubscribe; the subscribe is
// left out with Superseded.
func TestTraceKillSwitchAndQueueRetry(t *testing.T) {
	t.Parallel()
	client, requests, d := consentApp(t, nil)
	requests.Respond(apiURL, accepted)
	c := klaviyo.From(client.Context())
	queueItems(t, client, grant)
	klaviyo.SetConfig(c, func(cfg *klaviyo.Config) { cfg.Enabled = false })
	work(t, client)
	client.AssertDatabaseCount("failed_jobs", 1)
	// Under the switch: the unsubscribe is queued, the profile and the event are dropped.
	queueItems(t, client, withdraw, validProfile(), validEvent())
	client.AssertDatabaseCount("jobs", 1)
	work(t, client)
	client.AssertDatabaseCount("jobs", 0).AssertDatabaseCount("failed_jobs", 2)
	if errs := failedErrors(t, client); errs[0] != klaviyo.ErrDisabled.Error() || errs[1] != klaviyo.ErrDisabled.Error() {
		t.Errorf("failed_jobs errors %q, want ErrDisabled twice", errs)
	}
	if err := klaviyo.Send(client.Context(), validProfile(), withdraw); !errors.Is(err, klaviyo.ErrDisabled) {
		t.Errorf("Send of a profile and an unsubscribe: %v, want ErrDisabled", err)
	}
	if err := klaviyo.Send(client.Context(), validProfile()); err != nil {
		t.Errorf("Send of a profile: %v, want nil", err)
	}
	requests.AssertNothingSent()
	klaviyo.SetConfig(c, func(cfg *klaviyo.Config) { cfg.Enabled = true })
	client.Command("queue:retry all").AssertSuccessful()
	work(t, client)
	requests.AssertSentCount(1)
	if url := requests.Sent()[0].URL; !strings.HasSuffix(url, "bulk-delete-jobs") {
		t.Errorf("the one request is %s, want the unsubscribe", url)
	}
	client.AssertDatabaseCount("jobs", 0).AssertDatabaseCount("failed_jobs", 0)
	if s := superseded(d); len(s) != 1 || s[0].Kind != klaviyo.KindSubscribe || s[0].Ref != "grant" {
		t.Errorf("Superseded %+v, want the subscribe", s)
	}
}

// Trace 6: with the discard store no mark is kept, so there is no protection: the old subscribe is
// sent after the unsubscribe. This is the named limit.
func TestTraceDiscardStore(t *testing.T) {
	t.Parallel()
	client, requests, _ := consentApp(t, slowRetry, withCache(cache.DiscardStore{}))
	requests.Respond(subscribeURL, httpclienttest.NewSequence(httpclienttest.Status(503), httpclienttest.Status(202)))
	requests.Respond(unsubscribeURL, httpclienttest.Status(202))
	queueItems(t, client, grant)
	work(t, client)
	queueItems(t, client, withdraw)
	work(t, client)
	client.Travel(61 * time.Second)
	work(t, client)
	requests.AssertSentCount(3)
	if last := requests.Sent()[2].URL; !strings.HasSuffix(last, "bulk-create-jobs") {
		t.Errorf("the last request is %s, want the old subscribe", last)
	}
}

// Trace 7: a subscribe to list A waits; an unsubscribe is sent; a subscribe to list B is sent;
// the first is retried and stays out: the unsubscribe between the two is above it.
func TestTraceSubscribeUnsubscribeSubscribe(t *testing.T) {
	t.Parallel()
	client, requests, _ := consentApp(t, slowRetry)
	requests.Respond(subscribeURL, httpclienttest.NewSequence(httpclienttest.Status(503), httpclienttest.Status(202), httpclienttest.Status(202)))
	requests.Respond(unsubscribeURL, httpclienttest.Status(202))
	queueItems(t, client, klaviyo.Subscription{Ref: "a", Email: piiEmail, EmailMarketing: yes, ListID: "LISTA"})
	work(t, client)
	queueItems(t, client, withdraw)
	work(t, client)
	queueItems(t, client, klaviyo.Subscription{Ref: "b", Email: piiEmail, EmailMarketing: yes, ListID: "LISTB"})
	work(t, client)
	client.Travel(61 * time.Second)
	work(t, client)
	requests.AssertSentCount(3)
	if last := string(requests.Sent()[2].Body); !strings.Contains(last, "LISTB") {
		t.Errorf("the last request is not the list-B subscribe: %s", last)
	}
	client.AssertDatabaseCount("jobs", 0).AssertDatabaseCount("failed_jobs", 0)
}

// concurrentWriters runs 64 Sends for one address at one frozen instant, half subscribes and half
// unsubscribes. Each unsubscribe takes its own generation and is sent. Each subscribe is sent, or
// left out with Superseded because an unsubscribe came while it wrote its mark.
func concurrentWriters(t *testing.T, client *laraveltest.Client, requests *httpclienttest.Fake, d *deliveries) {
	t.Helper()
	start := time.Date(2026, time.December, 3, 10, 0, 0, 0, time.UTC)
	client.TravelTo(start)
	ctx := client.Context()
	const writers = 64
	var wg sync.WaitGroup
	errs := make(chan error, writers)
	for i := range writers {
		wg.Go(func() {
			if i%2 == 0 {
				errs <- klaviyo.Send(ctx, grant)
			} else {
				errs <- klaviyo.Send(ctx, withdraw)
			}
		})
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	sub, unsub, found := markOf(t, ctx, klaviyo.ChannelEmailMarketing, piiEmail)
	first := start.UnixMilli()
	withdrawn, left := 0, len(superseded(d))
	if newest := first + int64(writers-left) - 1; !found || max(sub, unsub) != newest || sub == unsub {
		t.Errorf("mark %d:%d with %d subscribes left out, want the newest generation %d", sub, unsub, left, newest)
	}
	for _, r := range requests.Sent() {
		if strings.HasSuffix(r.URL, "bulk-delete-jobs") {
			withdrawn++
		}
	}
	if withdrawn != writers/2 || len(requests.Sent())+left != writers {
		t.Errorf("%d requests, %d of them unsubscribes, and %d subscribes left out, want %d unsubscribes and %d in all", len(requests.Sent()), withdrawn, left, writers/2, writers)
	}
}

func TestConcurrentWritersTakeDistinctGenerations(t *testing.T) {
	t.Parallel()

	t.Run("memory store", func(t *testing.T) {
		t.Parallel()
		d := &deliveries{}
		client, requests := sendApp(t, accepted, listenSuperseded(d))
		concurrentWriters(t, client, requests, d)
	})

	t.Run("database store", func(t *testing.T) {
		t.Parallel()
		cfg := laraveltest.Config()
		cfg.Database.URL = "sqlite://" + filepath.Join(t.TempDir(), "cache.sqlite")
		cfg.Cache.Store = "database"
		d := &deliveries{}
		client := laraveltest.New(t, laravel.Options{
			Config: cfg, Drivers: []db.Driver{sqlite.Driver}, Packages: []laravel.Package{klaviyo.New()},
			Migrations: []db.Migration{{Name: "2026_12_03_000001_create_cache_tables", Run: cache.CreateTables}},
		}, listenSuperseded(d), laraveltest.RefreshDatabase, laraveltest.Env(map[string]string{"KLAVIYO_PRIVATE_API_KEY": testKey}))
		requests := httpclienttest.New(client).PreventStrayRequests().Respond(apiURL, accepted)
		if _, ok := cache.From(client.Context()).Store().(*cache.DatabaseStore); !ok {
			t.Fatalf("the cache store is %T, want the database store", cache.From(client.Context()).Store())
		}
		concurrentWriters(t, client, requests, d)
	})
}

func TestGenerationsStayOrderedAfterAMarkExpires(t *testing.T) {
	t.Parallel()
	client, requests, _ := consentApp(t, nil)
	requests.Respond(subscribeURL, klaviyoError(400, "invalid", "bad"))
	requests.Respond(unsubscribeURL, httpclienttest.Status(202))
	queueItems(t, client, grant)
	work(t, client)
	client.AssertDatabaseCount("failed_jobs", 1)
	client.Travel(49 * time.Hour) // the mark is gone
	if _, _, found := markOf(t, client.Context(), klaviyo.ChannelEmailMarketing, piiEmail); found {
		t.Fatal("the mark lives after 49 hours")
	}
	queueItems(t, client, withdraw)
	work(t, client)
	client.Command("queue:retry all").AssertSuccessful()
	work(t, client)
	requests.AssertSentCount(2) // the old subscribe was left out
	client.AssertDatabaseCount("jobs", 0).AssertDatabaseCount("failed_jobs", 0)
}

func TestQueueRetryOfAnOldSubscribe(t *testing.T) {
	t.Parallel()
	for name, age := range map[string]time.Duration{"within the mark's life": 47 * time.Hour, "after the mark expired": 49 * time.Hour} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			client, requests, _ := consentApp(t, nil)
			requests.Respond(subscribeURL, httpclienttest.NewSequence(klaviyoError(400, "invalid", "bad"), httpclienttest.Status(202)))
			requests.Respond(unsubscribeURL, httpclienttest.Status(202))
			queueItems(t, client, grant)
			work(t, client)
			queueItems(t, client, withdraw)
			work(t, client)
			client.Travel(age)
			client.Command("queue:retry all").AssertSuccessful()
			work(t, client)
			client.AssertDatabaseCount("jobs", 0).AssertDatabaseCount("failed_jobs", 0)
			want := 2
			if age > 48*time.Hour {
				want = 3 // the named limit: the old subscribe is sent as it was queued
			}
			requests.AssertSentCount(want)
		})
	}
}

// The reason a generation is not a cache counter: an incremented key keeps the lifetime of its
// first write, so it can start again at 1 under a value written later.
func TestFrameworkIncrementKeepsTheFirstExpiry(t *testing.T) {
	t.Parallel()
	client, _ := newApp(t, klaviyo.New())
	ctx := client.Context()
	if n, err := cache.IncrementOrAdd(ctx, "probe:counter", 1, time.Hour); err != nil || n != 1 {
		t.Fatal(n, err)
	}
	client.Travel(50 * time.Minute)
	if n, err := cache.IncrementOrAdd(ctx, "probe:counter", 1, time.Hour); err != nil || n != 2 {
		t.Fatal(n, err)
	}
	if err := cache.Put(ctx, "probe:last", 2, time.Hour); err != nil {
		t.Fatal(err)
	}
	client.Travel(20 * time.Minute)
	n, err := cache.IncrementOrAdd(ctx, "probe:counter", 1, time.Hour)
	last, found, _ := cache.Get[int](ctx, "probe:last")
	if err != nil || n != 1 || !found || last != 2 {
		t.Errorf("counter %d, last %d (found %v), %v: want the counter back at 1 under a live 2", n, last, found, err)
	}
}

func TestMarkValue(t *testing.T) {
	t.Parallel()
	client, requests := sendApp(t, httpclienttest.NewSequence(httpclienttest.Status(202), httpclienttest.Status(500), httpclienttest.Status(202)))
	client.TravelTo(testNow)
	ctx := client.Context()
	now := testNow.UnixMilli()
	sendItems(t, client, grant)
	if sub, unsub, found := markOf(t, ctx, klaviyo.ChannelEmailMarketing, piiEmail); !found || sub != now || unsub != 0 {
		t.Fatalf("mark %d:%d, want %d:0", sub, unsub, now)
	}
	// A failed Send keeps its mark.
	if err := klaviyo.Send(ctx, withdraw); err == nil {
		t.Fatal("Send: nil, want the 500")
	}
	if sub, unsub, _ := markOf(t, ctx, klaviyo.ChannelEmailMarketing, piiEmail); sub != now || unsub != now+1 {
		t.Fatalf("mark %d:%d, want %d:%d", sub, unsub, now, now+1)
	}
	// A clock that goes back does not lower a generation.
	client.TravelTo(testNow.Add(-time.Hour))
	sendItems(t, client, grant)
	if sub, unsub, _ := markOf(t, ctx, klaviyo.ChannelEmailMarketing, piiEmail); sub != now+2 || unsub != now+1 {
		t.Errorf("mark %d:%d, want %d:%d", sub, unsub, now+2, now+1)
	}
	requests.AssertSentCount(3)
	// Profiles and events write no mark.
	if _, _, found := markOf(t, ctx, klaviyo.ChannelSMSMarketing, piiPhone); found {
		t.Error("a mark for a channel that was not written")
	}
}

// Send of a consent write inside a transaction is refused: on the database cache its mark would
// join the transaction, and a rollback would erase a withdrawal that Klaviyo already has. The test
// runs on CACHE_STORE=database and the database worker, where that happens.
func TestSendOfConsentInsideATransaction(t *testing.T) {
	t.Parallel()
	for _, rollBack := range []bool{true, false} {
		t.Run(fmt.Sprint("roll back ", rollBack), func(t *testing.T) {
			t.Parallel()
			client, requests := databaseCacheApp(t, worker(slowRetry))
			requests.Respond(subscribeURL, httpclienttest.NewSequence(httpclienttest.Status(503), httpclienttest.Status(202)))
			requests.Respond(unsubscribeURL, httpclienttest.Status(202))
			queueItems(t, client, grant)
			work(t, client) // 503: the subscribe waits
			rollback := errors.New("roll back")
			err := db.Transaction(client.Context(), func(ctx context.Context) error {
				for _, item := range []klaviyo.Item{withdraw, grant} {
					if err := klaviyo.Send(ctx, validEvent(), item); err == nil || !strings.Contains(err.Error(), "use Queue") {
						t.Errorf("Send of a %T: %v, want the error that names Queue", item, err)
					}
				}
				if rollBack {
					return rollback
				}
				return klaviyo.Queue(ctx, withdraw)
			})
			if rollBack != errors.Is(err, rollback) || !rollBack && err != nil {
				t.Fatal(err)
			}
			requests.AssertSentCount(1) // nothing was sent from inside the transaction
			client.Travel(61 * time.Second)
			work(t, client)
			client.AssertDatabaseCount("jobs", 0).AssertDatabaseCount("failed_jobs", 0)
			// Rolled back: no withdrawal was made, so the waiting subscribe is sent. Committed: the
			// queued withdrawal runs, and the older subscribe is left out.
			last := "bulk-create-jobs"
			if !rollBack {
				last = "bulk-delete-jobs"
			}
			requests.AssertSentCount(2)
			if url := requests.Sent()[1].URL; !strings.HasSuffix(url, last) {
				t.Errorf("the second request is %s, want %s", url, last)
			}
		})
	}
}

func TestQueueInATransaction(t *testing.T) {
	t.Parallel()

	t.Run("rolled back", func(t *testing.T) {
		t.Parallel()
		client, requests, _ := consentApp(t, slowRetry)
		requests.Respond(subscribeURL, httpclienttest.NewSequence(httpclienttest.Status(503), httpclienttest.Status(202)))
		queueItems(t, client, grant)
		work(t, client)
		rollback := errors.New("roll back")
		err := db.Transaction(client.Context(), func(ctx context.Context) error {
			if err := klaviyo.Queue(ctx, withdraw); err != nil {
				t.Error(err)
			}
			return rollback
		})
		if !errors.Is(err, rollback) {
			t.Fatal(err)
		}
		if _, unsub, _ := markOf(t, client.Context(), klaviyo.ChannelEmailMarketing, piiEmail); unsub != 0 {
			t.Error("the rolled-back Queue wrote a mark")
		}
		client.AssertDatabaseCount("jobs", 1)
		client.Travel(61 * time.Second)
		work(t, client)
		requests.AssertSentCount(2) // the subscribe ran again: nothing superseded it
	})

	t.Run("committed", func(t *testing.T) {
		t.Parallel()
		client, _, _ := consentApp(t, nil)
		err := db.Transaction(client.Context(), func(ctx context.Context) error {
			if err := klaviyo.Queue(ctx, withdraw); err != nil {
				t.Error(err)
			}
			if _, _, found := markOf(t, client.Context(), klaviyo.ChannelEmailMarketing, piiEmail); found {
				t.Error("the mark was written before the commit")
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, unsub, _ := markOf(t, client.Context(), klaviyo.ChannelEmailMarketing, piiEmail); unsub == 0 {
			t.Error("no mark after the commit")
		}
		client.AssertDatabaseCount("jobs", 1)
	})
}

func TestMarkKey(t *testing.T) {
	t.Parallel()
	store := newSharedStore()
	client, requests := newApp(t, klaviyo.New(), laraveltest.Env(credentials), withCache(store))
	requests.Respond(apiURL, accepted)
	ctx := client.Context()
	sendItems(t, client, klaviyo.Unsubscription{Email: "Zelda.Quux@Example.ORG", Phone: piiPhone, EmailMarketing: true, SMSMarketing: true, SMSTransactional: true})
	// The documented key: equal for two spellings of an email's case.
	if _, _, found := markOf(t, ctx, klaviyo.ChannelEmailMarketing, piiEmail); !found {
		t.Error("no mark under the lowercased email")
	}
	keys := map[string]bool{
		markKey(t, ctx, klaviyo.ChannelEmailMarketing, piiEmail):        true,
		markKey(t, ctx, klaviyo.ChannelSMSMarketing, piiPhone):          true,
		markKey(t, ctx, klaviyo.ChannelSMSTransactional, piiPhone):      true,
		markKey(t, ctx, klaviyo.ChannelEmailMarketing, "o@example.org"): true,
	}
	if len(keys) != 4 {
		t.Error("two channels or two addresses share a key")
	}
	other, _ := newApp(t, klaviyo.New())
	if markKey(t, other.Context(), klaviyo.ChannelEmailMarketing, piiEmail) == markKey(t, ctx, klaviyo.ChannelEmailMarketing, piiEmail) {
		t.Error("two application keys give one mark key")
	}
	written := store.writes()
	if written == "" {
		t.Fatal("no mark was written")
	}
	for _, s := range sentinels {
		if strings.Contains(strings.ToLower(written), strings.ToLower(s)) {
			t.Errorf("the cache holds %q in clear text", s)
		}
	}
}

func TestCacheDown(t *testing.T) {
	t.Parallel()
	const marker = "MARKER-c4ch3"

	t.Run("writes", func(t *testing.T) {
		t.Parallel()
		store := newSharedStore()
		var log syncBuffer
		client, requests, _ := consentApp(t, nil, withCache(store), logTo(&log))
		requests.Respond(apiURL, accepted)
		ctx := client.Context()
		store.fail.Store(true)
		for name, call := range map[string]func(context.Context, ...klaviyo.Item) error{"Send": klaviyo.Send, "Queue": klaviyo.Queue} {
			err := call(ctx, grant)
			if err == nil || err.Error() != "klaviyo: the consent mark could not be written to the cache" || !errors.Is(err, errCacheDown) {
				t.Errorf("%s of a subscription: %v, want the package's text with the store's error", name, err)
			}
		}
		requests.AssertNothingSent()
		client.AssertDatabaseCount("jobs", 0)
		sendItems(t, client, withdraw)
		queueItems(t, client, withdraw)
		work(t, client)
		requests.AssertSentCount(2)
		out := log.String()
		if !strings.Contains(out, "klaviyo: the consent mark could not be written to the cache") || strings.Contains(out, marker) {
			t.Errorf("the report must hold the package's text and not the store's:\n%s", out)
		}
	})

	t.Run("reads in the job", func(t *testing.T) {
		t.Parallel()
		store := newSharedStore()
		client, requests, _ := consentApp(t, func(cfg *klaviyo.Config) { cfg.MaxErrors = 2 }, withCache(store))
		requests.Respond(apiURL, accepted)
		queueItems(t, client, grant, withdraw)
		store.fail.Store(true)
		work(t, client)
		requests.AssertSentCount(1)
		if url := requests.Sent()[0].URL; !strings.HasSuffix(url, "bulk-delete-jobs") {
			t.Errorf("the request is %s, want the unsubscribe", url)
		}
		if errs := failedErrors(t, client); len(errs) != 1 || errs[0] != "klaviyo: the consent mark could not be read from the cache" {
			t.Errorf("failed_jobs errors %q", errs)
		}
	})

	t.Run("inside a transaction", func(t *testing.T) {
		t.Parallel()
		store := newSharedStore()
		var log syncBuffer
		client, requests, _ := consentApp(t, nil, withCache(store), logTo(&log))
		store.fail.Store(true)
		var queued error
		err := db.Transaction(client.Context(), func(ctx context.Context) error {
			queued = klaviyo.Queue(ctx, grant)
			return nil
		})
		if queued != nil || err != nil {
			t.Fatalf("Queue %v, Transaction %v: want nil from both", queued, err)
		}
		client.AssertDatabaseCount("jobs", 0)
		requests.AssertNothingSent()
		if out := log.String(); !strings.Contains(out, "klaviyo: the consent mark could not be written to the cache") || strings.Contains(out, marker) {
			t.Errorf("the report must hold the package's text and not the store's:\n%s", out)
		}
	})

	t.Run("a later call in the same transaction", func(t *testing.T) {
		t.Parallel()
		store := newSharedStore()
		var log syncBuffer
		client, requests, _ := consentApp(t, nil, withCache(store), logTo(&log))
		requests.Respond(apiURL, accepted)
		store.fail.Store(true)
		err := db.Transaction(client.Context(), func(ctx context.Context) error {
			return errors.Join(klaviyo.Queue(ctx, grant), klaviyo.Queue(ctx, withdraw))
		})
		if err != nil {
			t.Fatalf("Transaction: %v, want nil", err)
		}
		client.AssertDatabaseCount("jobs", 1) // the withdrawal, after the refused subscription
		work(t, client)
		requests.AssertSentCount(1)
		if url := requests.Sent()[0].URL; !strings.HasSuffix(url, "bulk-delete-jobs") {
			t.Errorf("the request is %s, want the unsubscribe", url)
		}
		if out := log.String(); !strings.Contains(out, "klaviyo: the consent mark could not be written to the cache") {
			t.Errorf("the subscription's error was not reported:\n%s", out)
		}
	})
}

func TestKillSwitchWritesMarks(t *testing.T) {
	t.Parallel()
	env := map[string]string{"KLAVIYO_PRIVATE_API_KEY": testKey, "KLAVIYO_ENABLED": "false"}

	t.Run("sync connection", func(t *testing.T) {
		t.Parallel()
		client, requests := newApp(t, klaviyo.New(), laraveltest.Env(env))
		ctx := client.Context()
		if err := klaviyo.Queue(ctx, withdraw); !errors.Is(err, klaviyo.ErrDisabled) {
			t.Errorf("Queue of an unsubscription: %v, want ErrDisabled", err)
		}
		if _, unsub, _ := markOf(t, ctx, klaviyo.ChannelEmailMarketing, piiEmail); unsub == 0 {
			t.Error("Queue under the kill switch wrote no mark")
		}
		if err := klaviyo.Queue(ctx, validProfile()); err != nil {
			t.Errorf("Queue of a profile: %v, want nil", err)
		}
		if err := klaviyo.Send(ctx, klaviyo.Subscription{Phone: piiPhone, SMSMarketing: yes}); !errors.Is(err, klaviyo.ErrDisabled) {
			t.Errorf("Send of a subscription: %v, want ErrDisabled", err)
		}
		if sub, _, _ := markOf(t, ctx, klaviyo.ChannelSMSMarketing, piiPhone); sub == 0 {
			t.Error("Send under the kill switch wrote no mark")
		}
		requests.AssertNothingSent()
	})

	t.Run("database queue", func(t *testing.T) {
		t.Parallel()
		client, requests, _ := consentApp(t, nil, laraveltest.Env(env))
		queueItems(t, client, validProfile(), withdraw, validEvent())
		client.AssertDatabaseCount("jobs", 1)
		if _, unsub, _ := markOf(t, client.Context(), klaviyo.ChannelEmailMarketing, piiEmail); unsub == 0 {
			t.Error("no mark")
		}
		requests.AssertNothingSent()
	})
}

func TestNoKeyWritesNoMark(t *testing.T) {
	t.Parallel()
	client, requests := workerApp(t, worker(), laraveltest.Env(map[string]string{"KLAVIYO_PRIVATE_API_KEY": ""}))
	for _, call := range []func(context.Context, ...klaviyo.Item) error{klaviyo.Send, klaviyo.Queue} {
		if err := call(client.Context(), withdraw, grant); err != nil {
			t.Errorf("%v, want nil", err)
		}
	}
	client.AssertDatabaseCount("jobs", 0)
	requests.AssertNothingSent()
	for _, ch := range []klaviyo.Channel{klaviyo.ChannelEmailMarketing} {
		if _, _, found := markOf(t, client.Context(), ch, piiEmail); found {
			t.Error("a mark was written with no key")
		}
	}
	if _, err := queue.From(client.Context()).Failed().All(client.Context()); err != nil {
		t.Fatal(err)
	}
}

func TestNoPathLowersOrRemovesAMark(t *testing.T) {
	t.Parallel()
	store := newSharedStore()
	client, requests, d := consentApp(t, slowRetry, withCache(store))
	requests.Respond(subscribeURL, httpclienttest.NewSequence(httpclienttest.Status(503), klaviyoError(400, "invalid", "bad"), httpclienttest.Status(202)))
	requests.Respond(unsubscribeURL, httpclienttest.NewSequence(httpclienttest.Status(500), httpclienttest.Status(202)))
	queueItems(t, client, klaviyo.Subscription{Email: piiEmail, Phone: piiPhone, EmailMarketing: yes, SMSMarketing: yes})
	work(t, client) // 503
	if err := klaviyo.Send(client.Context(), withdraw); err == nil {
		t.Fatal("Send: nil, want the 500")
	}
	if err := klaviyo.Send(client.Context(), grant); err == nil {
		t.Fatal("Send: nil, want the 400")
	}
	queueItems(t, client, klaviyo.Unsubscription{Phone: piiPhone, SMSMarketing: true})
	work(t, client)
	client.Travel(61 * time.Second)
	work(t, client)
	if s := superseded(d); len(s) != 1 {
		t.Fatalf("Superseded %+v, want one", s)
	}
	client.AssertDatabaseCount("jobs", 0)
	store.mu.Lock()
	other, written := store.other, store.written
	store.mu.Unlock()
	if len(other) != 0 {
		t.Errorf("a mark was put, incremented or forgotten: %q", other)
	}
	last := map[string][2]int64{}
	for i := 0; i < len(written); i += 2 {
		key, value := written[i], written[i+1]
		a, b, _ := strings.Cut(strings.Trim(value, `"`), ":")
		now := [2]int64{mustInt(t, a), mustInt(t, b)}
		if was := last[key]; now[0] < was[0] || now[1] < was[1] {
			t.Errorf("mark %s went from %d:%d to %s", key, was[0], was[1], value)
		}
		last[key] = now
	}
	if len(last) != 2 {
		t.Errorf("%d marks were written, want 2", len(last))
	}
}

func TestFailedPushKeepsItsMark(t *testing.T) {
	t.Parallel()
	client, requests, _ := consentApp(t, nil)
	ctx := client.Context()
	if _, err := db.Exec(ctx, `CREATE TRIGGER reject_jobs BEFORE INSERT ON jobs BEGIN SELECT RAISE(FAIL, 'push failed'); END`); err != nil {
		t.Fatal(err)
	}
	if err := klaviyo.Queue(ctx, withdraw); err == nil || !strings.Contains(err.Error(), "push failed") {
		t.Fatalf("Queue: %v, want the push error", err)
	}
	if _, unsub, found := markOf(t, ctx, klaviyo.ChannelEmailMarketing, piiEmail); !found || unsub == 0 {
		t.Error("the failed push removed its mark")
	}
	client.AssertDatabaseCount("jobs", 0)
	requests.AssertNothingSent()
}
