package klaviyo_test

import (
	"fmt"
	"regexp"
	"strings"
	"testing"
	"time"

	"go.laravel.com/db"
	"go.laravel.com/httpclienttest"
	"go.laravel.com/laraveltest"

	klaviyo "github.com/f4llenz/laravel-klaviyo-go"
)

// debounced sets a debounce time.
func debounced(d time.Duration) func(*klaviyo.Config) {
	return func(cfg *klaviyo.Config) { cfg.Debounce = d }
}

// debounceApp is a database worker with debounce on, its HTTP fake answering every profile upsert,
// and the delivery events.
func debounceApp(t *testing.T, d time.Duration) (*laraveltest.Client, *httpclienttest.Fake, *deliveries) {
	t.Helper()
	events := &deliveries{}
	client, requests := workerApp(t, worker(debounced(d)), events.option())
	requests.Respond(apiURL, imported(200))
	return client, requests, events
}

// firstName returns the first_name of a request body.
func firstName(t *testing.T, body []byte) string {
	t.Helper()
	m := regexp.MustCompile(`"first_name":"([^"]*)"`).FindSubmatch(body)
	if m == nil {
		t.Fatalf("no first_name in %s", body)
	}
	return string(m[1])
}

func TestDebounceKeepsTheLastProfile(t *testing.T) {
	t.Parallel()
	client, requests, _ := debounceApp(t, 10*time.Second)
	for i := range 10 {
		email := piiEmail
		if i%2 == 1 {
			email = strings.ToUpper(piiEmail[:5]) + piiEmail[5:]
		}
		queueItems(t, client, klaviyo.Profile{Email: email, FirstName: fmt.Sprintf("v%d", i)})
	}
	queueItems(t, client, klaviyo.Profile{Email: "other@example.org", FirstName: "other"})
	client.AssertDatabaseCount("jobs", 11)
	for _, p := range payloads(t, client, "jobs") {
		if !regexp.MustCompile(`"debounce_id":"[0-9a-f]{32}"`).MatchString(p) {
			t.Errorf("no debounce ID in %s", p)
		}
		for _, s := range []string{"zelda", "ZELDA", "other@"} {
			if strings.Contains(p, s) {
				t.Errorf("a payload holds %q: %s", s, p)
			}
		}
	}
	work(t, client)
	requests.AssertNothingSent()
	client.Travel(9 * time.Second)
	work(t, client)
	requests.AssertNothingSent()
	client.Travel(2 * time.Second)
	work(t, client)
	requests.AssertSentCount(2)
	client.AssertDatabaseCount("jobs", 0).AssertDatabaseCount("failed_jobs", 0)
	got := map[string]bool{}
	for _, r := range requests.Sent() {
		got[firstName(t, r.Body)] = true
	}
	if !got["v9"] || !got["other"] {
		t.Errorf("requests for %v, want v9 and other", got)
	}
}

func TestDebounceIDNamesTheIdentifierType(t *testing.T) {
	t.Parallel()
	client, requests, _ := debounceApp(t, 10*time.Second)
	queueItems(t, client,
		klaviyo.Profile{Email: "same@example.org", FirstName: "by-email"},
		klaviyo.Profile{ExternalID: "same@example.org", FirstName: "by-external"},
		klaviyo.Profile{Phone: "+15005550006", FirstName: "by-phone"},
		klaviyo.Profile{ExternalID: "+15005550006", FirstName: "by-external-2"},
		klaviyo.Profile{ID: "+15005550006", FirstName: "by-id"},
	)
	ids := map[string]bool{}
	for _, p := range payloads(t, client, "jobs") {
		m := regexp.MustCompile(`"debounce_id":"([0-9a-f]{32})"`).FindStringSubmatch(p)
		if m == nil {
			t.Fatalf("the debounce ID is not 32 hex characters: %s", p)
		}
		ids[m[1]] = true
	}
	if len(ids) != 5 {
		t.Errorf("%d debounce IDs for five identifiers, want 5", len(ids))
	}
	client.Travel(11 * time.Second)
	work(t, client)
	requests.AssertSentCount(5)
}

func TestDebouncedJobsEmitNoEvent(t *testing.T) {
	t.Parallel()
	client, requests, events := debounceApp(t, 10*time.Second)
	for i := range 3 {
		queueItems(t, client, klaviyo.Profile{Ref: fmt.Sprintf("write-%d", i), Email: piiEmail})
	}
	client.Travel(11 * time.Second)
	work(t, client)
	requests.AssertSentCount(1)
	client.AssertDatabaseCount("jobs", 0).AssertDatabaseCount("failed_jobs", 0)
	all := events.all()
	if len(all) != 1 {
		t.Fatalf("events %+v, want one Sent", all)
	}
	if sent, ok := all[0].(klaviyo.Sent); !ok || sent.Ref != "write-2" {
		t.Errorf("event %+v, want Sent for write-2", all[0])
	}
}

func TestDebounceLeavesOtherKindsAlone(t *testing.T) {
	t.Parallel()
	client, requests := workerApp(t, worker(debounced(10*time.Second)))
	requests.Respond(apiURL, accepted)
	for range 5 {
		queueItems(t, client, klaviyo.Event{Metric: "Viewed", Email: piiEmail}, grant, klaviyo.Unsubscription{Phone: piiPhone, SMSMarketing: true})
	}
	work(t, client)
	requests.AssertSentCount(15)
	client.AssertDatabaseCount("jobs", 0)
}

func TestDebounceSteadyUpdates(t *testing.T) {
	t.Parallel()
	client, requests, _ := debounceApp(t, 10*time.Second)
	for i := range 30 {
		queueItems(t, client, klaviyo.Profile{Email: piiEmail, FirstName: fmt.Sprintf("v%d", i)})
		client.Travel(4 * time.Second)
		work(t, client)
	}
	if n := len(requests.Sent()); n < 1 || n > 3 {
		t.Errorf("%d requests in 120 s of updates every 4 s, want 1 to 3", n)
	}
}

func TestDebounceOff(t *testing.T) {
	t.Parallel()
	client, requests := workerApp(t, worker())
	requests.Respond(apiURL, imported(200))
	for i := range 10 {
		queueItems(t, client, klaviyo.Profile{Email: piiEmail, FirstName: fmt.Sprintf("v%d", i)})
	}
	work(t, client)
	requests.AssertSentCount(10)
}

func TestDebounceOnTheSyncConnection(t *testing.T) {
	t.Parallel()
	client, requests := newApp(t, klaviyo.New(debounced(10*time.Second)), laraveltest.Env(credentials))
	requests.Respond(apiURL, imported(200))
	for range 3 {
		if err := klaviyo.Queue(client.Context(), klaviyo.Profile{Email: piiEmail}); err != nil {
			t.Fatal(err)
		}
	}
	requests.AssertSentCount(3)
}

// The smallest debounce time, one second, still debounces, and the MaxWait threshold (ten times
// the debounce time, compared in whole seconds) is exact on both sides.
func TestDebounceOfOneSecondAndItsThreshold(t *testing.T) {
	t.Parallel()
	client, requests, _ := debounceApp(t, time.Second)
	client.TravelTo(time.Date(2026, time.December, 3, 21, 0, 0, 0, time.UTC)).Freeze()
	person := func(email, name string) klaviyo.Profile { return klaviyo.Profile{Email: email, FirstName: name} }

	queueItems(t, client, person(piiEmail, "one"))
	queueItems(t, client, person(piiEmail, "two"))
	work(t, client)
	requests.AssertNothingSent()
	client.Travel(time.Second)
	work(t, client)
	requests.AssertSentCount(1)
	if got := firstName(t, requests.Sent()[0].Body); got != "two" {
		t.Errorf("the request is %q, want the second dispatch", got)
	}

	const other = "threshold@example.org"
	queueItems(t, client, person(other, "first"))
	client.Travel(9 * time.Second)
	queueItems(t, client, person(other, "at nine"))
	work(t, client) // the first is dropped; the one from 9 s still waits
	requests.AssertSentCount(1)
	client.AssertDatabaseCount("jobs", 1)
	client.Travel(time.Second)
	queueItems(t, client, person(other, "at ten")) // the threshold: no delay
	client.AssertDatabaseCount("jobs", 2)
	work(t, client)
	requests.AssertSentCount(2)
	if got := firstName(t, requests.Sent()[1].Body); got != "at ten" {
		t.Errorf("the request at the threshold is %q, want its own data", got)
	}
	client.Travel(time.Minute)
	work(t, client)
	requests.AssertSentCount(2)
	client.AssertDatabaseCount("jobs", 0).AssertDatabaseCount("failed_jobs", 0)
}

// A throttled older upsert that is reserved again after a newer dispatch is dropped, not sent.
func TestDebounceDropsAReleasedOlderJob(t *testing.T) {
	t.Parallel()
	client, requests := workerApp(t, worker(debounced(10*time.Second)))
	requests.Respond(apiURL, httpclienttest.NewSequence(throttled("20"), imported(200)))
	queueItems(t, client, klaviyo.Profile{Email: piiEmail, FirstName: "old"})
	client.Travel(11 * time.Second)
	work(t, client) // 429: released for 20 s
	requests.AssertSentCount(1)
	queueItems(t, client, klaviyo.Profile{Email: piiEmail, FirstName: "new"})
	client.Travel(21 * time.Second)
	work(t, client)
	requests.AssertSentCount(2)
	client.AssertDatabaseCount("jobs", 0).AssertDatabaseCount("failed_jobs", 0)
	if got := firstName(t, requests.Sent()[1].Body); got != "new" {
		t.Errorf("the second request is %q, want the newer profile", got)
	}
}

// Trace 3: a subscribe waits (503); an unsubscribe is sent; a Queue of a subscribe and a debounced
// profile fails on its second push. The new subscribe's job, which the first push queued, runs
// (a 400, failed_jobs); the old subscribe stays out.
func TestTracePushThatFailsPartway(t *testing.T) {
	t.Parallel()
	client, requests, d := consentApp(t, func(cfg *klaviyo.Config) {
		slowRetry(cfg)
		cfg.Debounce = 10 * time.Second
	})
	requests.Respond(subscribeURL, httpclienttest.NewSequence(httpclienttest.Status(503), klaviyoError(400, "invalid", "bad"), httpclienttest.Status(202)))
	requests.Respond(unsubscribeURL, httpclienttest.Status(202))
	queueItems(t, client, grant)
	work(t, client) // 503
	ctx := client.Context()
	sendItems(t, client, withdraw)
	if _, err := db.Exec(ctx, `CREATE TRIGGER reject_profile_job BEFORE INSERT ON jobs WHEN new.payload LIKE '%"Kind":"profile"%' BEGIN SELECT RAISE(FAIL, 'profile push failed'); END`); err != nil {
		t.Fatal(err)
	}
	// The debounced profile is a push of its own: the consent job is pushed first, then the
	// profile's push fails.
	if err := klaviyo.Queue(ctx, grant, klaviyo.Profile{Email: piiEmail}); err == nil || !strings.Contains(err.Error(), "profile push failed") {
		t.Fatalf("Queue: %v, want the second push's error", err)
	}
	client.AssertDatabaseCount("jobs", 2)
	work(t, client) // the new subscribe: 400
	client.AssertDatabaseCount("failed_jobs", 1).AssertDatabaseCount("jobs", 1)
	client.Travel(61 * time.Second)
	work(t, client) // the old subscribe: left out
	requests.AssertSentCount(3)
	if last := requests.Sent()[2].URL; !strings.HasSuffix(last, "bulk-create-jobs") {
		t.Errorf("the last request is %s, want the new subscribe", last)
	}
	client.AssertDatabaseCount("jobs", 0)
	if s := superseded(d); len(s) != 1 || s[0].Kind != klaviyo.KindSubscribe {
		t.Errorf("Superseded %+v, want the old subscribe", s)
	}
}
