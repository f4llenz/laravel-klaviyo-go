package klaviyo_test

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	laravel "go.laravel.com"
	"go.laravel.com/config"
	"go.laravel.com/db"
	"go.laravel.com/db/sqlite"
	"go.laravel.com/httpclient"
	"go.laravel.com/httpclienttest"
	"go.laravel.com/laraveltest"
	"go.laravel.com/log"
	"go.laravel.com/queue"

	klaviyo "github.com/f4llenz/laravel-klaviyo-go"
)

// queueItems queues items and fails the test on an error.
func queueItems(t *testing.T, client *laraveltest.Client, items ...klaviyo.Item) {
	t.Helper()
	if err := klaviyo.Queue(client.Context(), items...); err != nil {
		t.Fatalf("Queue: %v", err)
	}
}

// throttled answers 429 with a Retry-After of value.
func throttled(value string) httpclienttest.Response {
	return httpclienttest.Status(http.StatusTooManyRequests).WithHeader("Retry-After", value)
}

// times returns answer n times.
func times(n int, answer httpclienttest.Answer) []httpclienttest.Answer {
	out := make([]httpclienttest.Answer, n)
	for i := range out {
		out[i] = answer
	}
	return out
}

func TestQueuedPayloadIsSealed(t *testing.T) {
	t.Parallel()
	client, requests := workerApp(t, worker())
	queueItems(t, client,
		profileWith(func(p *klaviyo.Profile) { p.Lists = []string{"Y6nRLr"} }), validEvent(), validSubscription(), validUnsubscription())
	requests.AssertNothingSent()
	rows := payloads(t, client, "jobs")
	if len(rows) != 4 {
		t.Fatalf("%d jobs, want 4", len(rows))
	}
	for i, p := range rows {
		for _, s := range append(sentinels, "pk_") {
			if strings.Contains(p, s) {
				t.Errorf("payload %d holds %q", i, s)
			}
		}
		for _, part := range []string{`"job":"klaviyo.sync"`, `"retry_for":"24h0m0s"`, `"max_errors":5`} {
			if !strings.Contains(p, part) {
				t.Errorf("payload %d has no %s: %s", i, part, p)
			}
		}
	}
	t.Logf("a sealed profile job is %d bytes", len(rows[0]))
}

func TestLargestPayload(t *testing.T) {
	t.Parallel()
	client, _ := workerApp(t, worker())
	event := func(last int) klaviyo.Event {
		return eventWith(func(e *klaviyo.Event) {
			e.UniqueID, e.Time = "evt-size", eventTime
			e.Properties = map[string]any{"a": strings.Repeat("s", 98_000), "b": strings.Repeat("s", 98_000), "c": strings.Repeat("s", 98_000), "d": strings.Repeat("s", last)}
		})
	}
	ps, err := klaviyo.Prepare(client.Context(), event(0))
	if err != nil {
		t.Fatal(err)
	}
	queueItems(t, client, event(393_216-400-len(ps[0].Stored)))
	rows := payloads(t, client, "jobs")
	if len(rows) != 1 || len(rows[0]) > 720_000 {
		t.Fatalf("a payload of %d bytes, want one under 720,000 bytes", len(rows[0]))
	}
	t.Logf("a stored form 400 bytes under the limit makes a payload of %d bytes", len(rows[0]))
	if _, ok := errors.AsType[*klaviyo.ItemError](klaviyo.Queue(client.Context(), event(393_217-len(ps[0].Stored)))); !ok {
		t.Error("Queue of a stored form over the limit: want an *ItemError")
	}
}

func TestHiddenLogContextIsInThePayload(t *testing.T) {
	t.Parallel()
	client, _ := workerApp(t, worker())
	ctx := log.WithHidden(client.Context(), "contact", piiEmail)
	if err := klaviyo.Queue(ctx, profileWith(func(p *klaviyo.Profile) { p.Ref = "ref-0xq" })); err != nil {
		t.Fatal(err)
	}
	p := payloads(t, client, "jobs")[0]
	if strings.Count(p, piiEmail) != 1 || !strings.Contains(p, "ref-0xq") || strings.Contains(p, piiDigits) {
		t.Errorf("payload %s: want the hidden email once, the Ref, and not the item's phone", p)
	}
}

func TestWorkerSuccess(t *testing.T) {
	t.Parallel()
	items := []klaviyo.Item{
		profileWith(func(p *klaviyo.Profile) { p.Lists = []string{"LIST1"} }),
		eventWith(func(e *klaviyo.Event) { e.UniqueID = "evt-1" }),
		validSubscription(),
		validUnsubscription(),
	}
	for _, item := range items {
		t.Run(fmt.Sprintf("%T", item), func(t *testing.T) {
			t.Parallel()
			d := &deliveries{}
			client, requests := workerApp(t, worker(), d.option())
			requests.Respond("a.klaviyo.com/api/profile-import", imported(201))
			requests.Respond(apiURL, accepted)
			ps, err := klaviyo.Prepare(client.Context(), item)
			if err != nil {
				t.Fatal(err)
			}
			queueItems(t, client, item)
			work(t, client)
			client.AssertDatabaseCount("jobs", 0).AssertDatabaseCount("failed_jobs", 0)
			sent := requests.Sent()
			if _, isEvent := item.(klaviyo.Event); !isEvent && string(sent[0].Body) != ps[0].Body {
				t.Errorf("body\n got %s\nwant %s", sent[0].Body, ps[0].Body)
			}
			got := eventsOf[klaviyo.Sent](d)
			if len(got) == 0 || !got[0].Queued || got[0].Ref == "" {
				t.Fatalf("Sent %+v, want a queued one with the Ref", got)
			}
			if p, ok := item.(klaviyo.Profile); ok {
				want := []klaviyo.Sent{
					{Kind: klaviyo.KindProfile, Ref: p.Ref, ProfileID: testProfile, Created: true, Queued: true},
					{Kind: klaviyo.KindList, Ref: p.Ref, ProfileID: testProfile, ListID: "LIST1", Queued: true},
				}
				if len(got) != 2 || got[0] != want[0] || got[1] != want[1] || len(sent) != 2 {
					t.Errorf("Sent %+v, want %+v, and two requests", got, want)
				}
			}
			if e, ok := item.(klaviyo.Event); ok && got[0].UniqueID != e.UniqueID {
				t.Errorf("Sent %+v, want the unique ID", got[0])
			}
		})
	}
}

func TestWorkerPermanentFailure(t *testing.T) {
	t.Parallel()
	d := &deliveries{}
	client, requests := workerApp(t, worker(), d.option())
	requests.Respond(apiURL, klaviyoError(400, "invalid", "Invalid phone number "+piiPhone+" for "+piiEmail+" with "+testKey))
	queueItems(t, client, validProfile())
	work(t, client)
	requests.AssertSentCount(1)
	client.AssertDatabaseCount("jobs", 0).AssertDatabaseCount("failed_jobs", 1)
	if errs := failedErrors(t, client); errs[0] != "klaviyo: Klaviyo answered 400" {
		t.Errorf("failed_jobs error %q", errs[0])
	}
	failed := eventsOf[klaviyo.Failed](d)
	if len(failed) != 1 {
		t.Fatalf("%d Failed events, want 1", len(failed))
	}
	f := failed[0]
	if f.Kind != klaviyo.KindProfile || f.Ref != "user-7" || f.Status != 400 || f.Retryable || f.Error != "klaviyo: Klaviyo answered 400" {
		t.Errorf("Failed %+v", f)
	}
	api, ok := errors.AsType[*klaviyo.APIError](f.Err)
	if !ok || api.Errors[0].Code != "invalid" || api.Errors[0].Pointer != "/data/attributes/phone_number" || !strings.Contains(api.Errors[0].Detail, piiPhone) {
		t.Errorf("Failed.Err %+v, want the answer's fields", f.Err)
	}
	stored := strings.Join(append(payloads(t, client, "failed_jobs"), failedErrors(t, client)...), "\n")
	for _, s := range sentinels {
		if strings.Contains(stored, s) || strings.Contains(fmt.Sprintf("%+v", f), s) {
			t.Errorf("failed_jobs or the Failed event holds %q", s)
		}
	}
}

func TestWorkerBoundaryLeaksNothing(t *testing.T) {
	t.Parallel()
	const marker = "MARKER-w0rk"
	document := httpclienttest.JSON(map[string]any{"errors": []any{map[string]any{
		"id": marker, "code": marker, "title": marker, "detail": marker,
		"source": map[string]any{"pointer": marker, "parameter": marker}, "meta": map[string]any{"duplicate_profile_id": marker},
	}}}).WithStatus(409).WithHeader("X-Klaviyo-Partial-Failure", marker)
	partial := httpclienttest.Status(202).WithHeader("X-Klaviyo-Partial-Failure", marker)
	for name, answer := range map[string]httpclienttest.Response{"error document": document, "partial failure": partial} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			d := &deliveries{}
			client, requests := workerApp(t, worker(), d.option())
			requests.Respond(apiURL, answer)
			queueItems(t, client, validEvent())
			work(t, client)
			failed := eventsOf[klaviyo.Failed](d)
			if len(failed) != 1 {
				t.Fatalf("%d Failed events, want 1", len(failed))
			}
			stored := strings.Join(append(payloads(t, client, "failed_jobs"), failedErrors(t, client)...), "\n")
			if strings.Contains(stored, marker) || strings.Contains(fmt.Sprintf("%+v", failed[0]), marker) || strings.Contains(failed[0].Error, marker) {
				t.Error("the marker reached failed_jobs or the Failed event")
			}
			if !strings.Contains(fmt.Sprintf("%#v", failed[0].Err), marker) {
				t.Error("Failed.Err does not hold the answer's fields")
			}
		})
	}
}

func TestWorkerLogLeaksNothing(t *testing.T) {
	t.Parallel()
	const marker = "MARKER-l0g"
	var buf syncBuffer
	client, requests := workerApp(t, worker(func(cfg *klaviyo.Config) { cfg.MaxErrors = 2 }), logTo(&buf))
	document := httpclienttest.JSON(map[string]any{"errors": []any{map[string]any{
		"id": marker, "code": marker, "title": marker, "detail": marker + " " + piiEmail + " " + testKey,
		"source": map[string]any{"pointer": marker, "parameter": marker}, "meta": map[string]any{"duplicate_profile_id": marker},
	}}}).WithStatus(500)
	requests.Respond("a.klaviyo.com/api/events", document)
	requests.Respond(apiURL, httpclienttest.FailedConnection())
	queueItems(t, client, validEvent(), validProfile())
	work(t, client)
	requests.AssertSentCount(4)
	out := buf.String()
	for _, s := range append(sentinels, marker) {
		if strings.Contains(out, s) {
			t.Errorf("the log holds %q", s)
		}
	}
	for _, line := range []string{"klaviyo: Klaviyo answered 500", "klaviyo: the request to Klaviyo failed", "POST https://a.klaviyo.com/api/events 500"} {
		if !strings.Contains(out, line) {
			t.Errorf("the log has no line with %q:\n%s", line, out)
		}
	}
}

func TestWorkerConnectionFailure(t *testing.T) {
	t.Parallel()
	d := &deliveries{}
	client, requests := workerApp(t, worker(func(cfg *klaviyo.Config) { cfg.MaxErrors = 2 }), d.option())
	requests.Respond(apiURL, httpclienttest.FailedConnection())
	queueItems(t, client, validEvent())
	work(t, client)
	requests.AssertSentCount(2)
	if errs := failedErrors(t, client); len(errs) != 1 || errs[0] != "klaviyo: the request to Klaviyo failed" {
		t.Errorf("failed_jobs errors %q", errs)
	}
	failed := eventsOf[klaviyo.Failed](d)
	if len(failed) != 1 || failed[0].Error != "klaviyo: the request to Klaviyo failed" || !failed[0].Retryable {
		t.Fatalf("Failed %+v", failed)
	}
	if _, ok := errors.AsType[*httpclient.ConnectionError](failed[0].Err); !ok {
		t.Errorf("Failed.Err %v, want a *httpclient.ConnectionError inside", failed[0].Err)
	}
}

func TestWorkerRetryThenSuccess(t *testing.T) {
	t.Parallel()
	client, requests := workerApp(t, worker())
	requests.Respond(apiURL, httpclienttest.NewSequence(httpclienttest.Status(503), httpclienttest.FailedConnection(), imported(200)))
	queueItems(t, client, validProfile())
	work(t, client)
	requests.AssertSentCount(3)
	client.AssertDatabaseCount("jobs", 0).AssertDatabaseCount("failed_jobs", 0)
}

func TestWorkerErrorsStopAtMaxErrors(t *testing.T) {
	t.Parallel()
	d := &deliveries{}
	client, requests := workerApp(t, worker(func(cfg *klaviyo.Config) { cfg.MaxErrors = 3 }), d.option())
	requests.Respond(apiURL, httpclienttest.Status(503))
	queueItems(t, client, validEvent())
	work(t, client)
	requests.AssertSentCount(3)
	if errs := failedErrors(t, client); len(errs) != 1 || errs[0] != "klaviyo: Klaviyo answered 503" {
		t.Errorf("failed_jobs errors %q", errs)
	}
	if f := eventsOf[klaviyo.Failed](d); len(f) != 1 || f[0].Status != 503 || !f[0].Retryable {
		t.Errorf("Failed %+v, want status 503, retryable", f)
	}
}

func TestWorkerUnexpectedAnswer(t *testing.T) {
	t.Parallel()
	d := &deliveries{}
	client, requests := workerApp(t, worker(func(cfg *klaviyo.Config) { cfg.MaxErrors = 2 }), d.option())
	requests.Respond(apiURL, httpclienttest.Text("<html>sign in</html>").WithStatus(200))
	queueItems(t, client, validEvent())
	work(t, client)
	requests.AssertSentCount(2)
	if f := eventsOf[klaviyo.Failed](d); len(f) != 1 || f[0].Status != 0 || !f[0].Retryable || !errors.Is(f[0].Err, klaviyo.ErrUnexpectedAnswer) {
		t.Errorf("Failed %+v, want ErrUnexpectedAnswer, retryable, status 0", f)
	}
	if n := len(eventsOf[klaviyo.Sent](d)); n != 0 {
		t.Errorf("%d Sent events, want none", n)
	}
}

func TestWorkerThrottlesDoNotCountAsErrors(t *testing.T) {
	t.Parallel()
	d := &deliveries{}
	client, requests := workerApp(t, worker(func(cfg *klaviyo.Config) { cfg.MaxErrors = 2 }), d.option())
	requests.Respond(apiURL, httpclienttest.NewSequence(append(times(8, throttled("20")), httpclienttest.Status(202))...))
	queueItems(t, client, eventWith(func(e *klaviyo.Event) { e.UniqueID = "order-1" }))
	for i := range 9 {
		work(t, client)
		requests.AssertSentCount(i + 1)
		work(t, client) // the job waits: a second worker run finds nothing until the clock moves
		requests.AssertSentCount(i + 1)
		client.Travel(20 * time.Second)
	}
	client.AssertDatabaseCount("jobs", 0).AssertDatabaseCount("failed_jobs", 0)
	if n := len(eventsOf[klaviyo.Sent](d)); n != 1 {
		t.Errorf("%d Sent events, want 1", n)
	}
	for _, req := range requests.Sent() {
		if !strings.Contains(string(req.Body), `"unique_id":"order-1"`) {
			t.Errorf("a request without the unique ID: %s", req.Body)
		}
	}
}

func TestWorkerWindow(t *testing.T) {
	t.Parallel()
	d := &deliveries{}
	client, requests := workerApp(t, worker(func(cfg *klaviyo.Config) { cfg.RetryFor = 2 * time.Minute }), d.option())
	requests.Respond(apiURL, throttled("50"))
	client.FreezeSecond()
	queueItems(t, client, validEvent())
	const sentence = "queue: klaviyo.sync has run out of its RetryFor, so it won't be retried: klaviyo: Klaviyo answered 429"
	for round := range 2 {
		work(t, client) // 0s: released for 50s
		client.Travel(51 * time.Second)
		work(t, client)                              // 51s: released again
		client.AssertDatabaseCount("failed_jobs", 0) // queue:retry took the row of round 0
		client.Travel(51 * time.Second)
		work(t, client) // 102s: the next wait ends after the window
		requests.AssertSentCount(3 * (round + 1))
		client.AssertDatabaseCount("jobs", 0).AssertDatabaseCount("failed_jobs", 1)
		if errs := failedErrors(t, client); errs[0] != sentence {
			t.Errorf("round %d: failed_jobs error %q, want %q", round, errs[0], sentence)
		}
		failed := eventsOf[klaviyo.Failed](d)
		if len(failed) != round+1 {
			t.Fatalf("round %d: %d Failed events", round, len(failed))
		}
		f := failed[round]
		api, ok := errors.AsType[*klaviyo.APIError](f.Err)
		if f.Status != 429 || !f.Retryable || f.Error != sentence || !ok || api.RetryAfter != 50*time.Second {
			t.Errorf("round %d: Failed %+v", round, f)
		}
		client.Travel(time.Hour)
		client.Command("queue:retry all").AssertSuccessful()
	}
}

// waitRow checks that a job answered with answer waits exactly wait: no request one second
// before, one at the time.
func waitRow(t *testing.T, answer httpclienttest.Response, jitter, wait time.Duration) {
	t.Helper()
	client, requests := workerApp(t, worker())
	requests.Respond(apiURL, httpclienttest.NewSequence(answer, httpclienttest.Status(202)))
	klaviyo.SetJitter(klaviyo.From(client.Context()), func() time.Duration { return jitter })
	client.TravelTo(testNow)
	queueItems(t, client, validEvent())
	work(t, client)
	requests.AssertSentCount(1)
	client.Travel(wait - time.Second)
	work(t, client)
	requests.AssertSentCount(1)
	client.Travel(time.Second)
	work(t, client)
	requests.AssertSentCount(2)
	client.AssertDatabaseCount("jobs", 0).AssertDatabaseCount("failed_jobs", 0)
}

func TestWorkerRetryAfter(t *testing.T) {
	t.Parallel()
	date := func(d time.Duration) string { return testNow.Add(d).UTC().Format(http.TimeFormat) }
	tests := []struct {
		name   string
		answer httpclienttest.Response
		jitter time.Duration
		wait   time.Duration
	}{
		{"7200", throttled("7200"), 0, 2 * time.Hour},
		{"10 with 3s of jitter", throttled("10"), 3 * time.Second, 13 * time.Second},
		{"10 with half a second of jitter", throttled("10"), 500 * time.Millisecond, 11 * time.Second},
		{"0", throttled("0"), 0, time.Second},
		{"0 with 3s of jitter", throttled("0"), 3 * time.Second, 3 * time.Second},
		{"absent", httpclienttest.Status(429), 0, 15 * time.Second},
		{"absent with 2s of jitter", httpclienttest.Status(429), 2 * time.Second, 17 * time.Second},
		{"text", throttled("soon"), 0, 15 * time.Second},
		{"negative", throttled("-4"), 0, 15 * time.Second},
		{"above 2^64", throttled("99999999999999999999999"), 0, 15 * time.Second},
		{"an HTTP date ahead", throttled(date(90 * time.Minute)), 0, 90 * time.Minute},
		{"an HTTP date in the past", throttled(date(-time.Hour)), 0, time.Second},
		{"503 with 90", httpclienttest.Status(503).WithHeader("Retry-After", "90"), 0, 90 * time.Second},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			waitRow(t, tc.answer, tc.jitter, tc.wait)
		})
	}
}

func TestWorkerWaitTooLong(t *testing.T) {
	t.Parallel()
	for _, value := range []string{"86400", "18446744073709551615", "9223372036854775808", "Fri, 01 Jan 2100 00:00:00 GMT", "43141", "43200"} {
		t.Run(value, func(t *testing.T) {
			t.Parallel()
			d := &deliveries{}
			client, requests := workerApp(t, worker(), d.option())
			requests.Respond(apiURL, throttled(value))
			klaviyo.SetJitter(klaviyo.From(client.Context()), func() time.Duration { return 4 * time.Second })
			if value == "43141" || value == "43200" {
				klaviyo.SetJitter(klaviyo.From(client.Context()), func() time.Duration { return 0 })
			}
			client.TravelTo(testNow)
			queueItems(t, client, validEvent())
			work(t, client)
			requests.AssertSentCount(1)
			if errs := failedErrors(t, client); len(errs) != 1 || errs[0] != "klaviyo: Klaviyo answered 429" {
				t.Errorf("failed_jobs errors %q", errs)
			}
			if f := eventsOf[klaviyo.Failed](d); len(f) != 1 || f[0].Status != 429 || !f[0].Retryable {
				t.Errorf("Failed %+v, want status 429, retryable", f)
			}
		})
	}
}

func TestWorkerTwelveHours(t *testing.T) {
	t.Parallel()
	t.Run("43140 runs again at 43140s", func(t *testing.T) {
		t.Parallel()
		waitRow(t, throttled("43140"), 0, 43140*time.Second)
	})
	t.Run("43138 with 2s of jitter runs again at 43140s", func(t *testing.T) {
		t.Parallel()
		waitRow(t, throttled("43138"), 2*time.Second, 43140*time.Second)
	})
	t.Run("43139 with 2s of jitter fails", func(t *testing.T) {
		t.Parallel()
		client, requests := workerApp(t, worker())
		requests.Respond(apiURL, throttled("43139"))
		klaviyo.SetJitter(klaviyo.From(client.Context()), func() time.Duration { return 2 * time.Second })
		queueItems(t, client, validEvent())
		work(t, client)
		requests.AssertSentCount(1)
		if errs := failedErrors(t, client); len(errs) != 1 || errs[0] != "klaviyo: Klaviyo answered 429" {
			t.Errorf("failed_jobs errors %q", errs)
		}
	})
}

func TestWorkerStoredWindow(t *testing.T) {
	t.Parallel()

	t.Run("queued with 24h, run with 1m", func(t *testing.T) {
		t.Parallel()
		client, requests := workerApp(t, worker())
		requests.Respond(apiURL, httpclienttest.NewSequence(throttled("1200"), httpclienttest.Status(202)))
		client.FreezeSecond()
		queueItems(t, client, validEvent())
		klaviyo.SetConfig(klaviyo.From(client.Context()), func(cfg *klaviyo.Config) { cfg.RetryFor = time.Minute })
		work(t, client)
		for _, at := range []time.Duration{61 * time.Second, 1138 * time.Second} { // 61s, then 1199s
			client.Travel(at)
			work(t, client)
			requests.AssertSentCount(1)
		}
		client.Travel(2 * time.Second) // 1201s
		work(t, client)
		requests.AssertSentCount(2)
		client.AssertDatabaseCount("jobs", 0).AssertDatabaseCount("failed_jobs", 0)
	})

	t.Run("queued with 1m, run with 24h", func(t *testing.T) {
		t.Parallel()
		client, requests := workerApp(t, worker(func(cfg *klaviyo.Config) { cfg.RetryFor = time.Minute }))
		requests.Respond(apiURL, throttled("1200"))
		queueItems(t, client, validEvent())
		klaviyo.SetConfig(klaviyo.From(client.Context()), func(cfg *klaviyo.Config) { cfg.RetryFor = 24 * time.Hour })
		work(t, client)
		requests.AssertSentCount(1)
		want := "queue: klaviyo.sync has run out of its RetryFor, so it won't be retried: klaviyo: Klaviyo answered 429"
		if errs := failedErrors(t, client); len(errs) != 1 || errs[0] != want {
			t.Errorf("failed_jobs errors %q, want %q", errs, want)
		}
	})
}

func TestWorker503WithRetryAfter(t *testing.T) {
	t.Parallel()
	client, requests := workerApp(t, worker(func(cfg *klaviyo.Config) { cfg.MaxErrors = 1 }))
	wait := httpclienttest.Status(503).WithHeader("Retry-After", "90")
	requests.Respond(apiURL, httpclienttest.NewSequence(wait, wait, httpclienttest.Status(202)))
	queueItems(t, client, validEvent())
	for range 3 {
		work(t, client)
		client.Travel(90 * time.Second)
	}
	requests.AssertSentCount(3)
	client.AssertDatabaseCount("jobs", 0).AssertDatabaseCount("failed_jobs", 0)
}

func TestWorker503Floor(t *testing.T) {
	t.Parallel()
	past := testNow.Add(-time.Hour).UTC().Format(http.TimeFormat)
	for _, value := range []string{"0", "1", "30", past} {
		t.Run(value, func(t *testing.T) {
			t.Parallel()
			client, requests := workerApp(t, worker())
			requests.Respond(apiURL, httpclienttest.NewSequence(httpclienttest.Status(503).WithHeader("Retry-After", value), httpclienttest.Status(202)))
			client.TravelTo(testNow)
			queueItems(t, client, validEvent())
			work(t, client)
			for range 59 {
				client.Travel(time.Second)
				work(t, client)
			}
			requests.AssertSentCount(1)
			client.Travel(time.Second) // 60s
			work(t, client)
			requests.AssertSentCount(2)
		})
	}
}

func TestWorkerBackoffAfterThrottles(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		backoff []time.Duration
		wait    time.Duration
	}{
		{"one step", []time.Duration{5 * time.Minute}, 5 * time.Minute},
		{"four steps", []time.Duration{10 * time.Second, time.Minute, 5 * time.Minute, 30 * time.Minute}, 30 * time.Minute},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			client, requests := workerApp(t, worker(func(cfg *klaviyo.Config) { cfg.Backoff = tc.backoff }))
			requests.Respond(apiURL, httpclienttest.NewSequence(append(times(3, throttled("1")), httpclienttest.Status(503), httpclienttest.Status(202))...))
			client.TravelTo(testNow)
			queueItems(t, client, validEvent())
			for range 3 {
				work(t, client)
				client.Travel(time.Second)
			}
			work(t, client) // the 503, the job's fourth attempt
			requests.AssertSentCount(4)
			client.Travel(tc.wait - time.Second)
			work(t, client)
			requests.AssertSentCount(4)
			client.Travel(time.Second)
			work(t, client)
			requests.AssertSentCount(5)
		})
	}
}

func TestWorkerBackoffPastTheWindow(t *testing.T) {
	t.Parallel()
	d := &deliveries{}
	client, requests := workerApp(t, worker(func(cfg *klaviyo.Config) {
		cfg.RetryFor, cfg.Backoff = 2*time.Minute, []time.Duration{5 * time.Minute}
	}), d.option())
	requests.Respond(apiURL, httpclienttest.Status(503))
	queueItems(t, client, validEvent())
	work(t, client)
	requests.AssertSentCount(1)
	if errs := failedErrors(t, client); len(errs) != 1 || !strings.HasSuffix(errs[0], "klaviyo: Klaviyo answered 503") {
		t.Errorf("failed_jobs errors %q", errs)
	}
	if f := eventsOf[klaviyo.Failed](d); len(f) != 1 || f[0].Status != 503 || !f[0].Retryable {
		t.Errorf("Failed %+v, want status 503, retryable", f)
	}
}

func TestWorkerExactNumbers(t *testing.T) {
	t.Parallel()
	props := map[string]any{
		"big": int64(1<<53 + 1), "max": int64(1<<63 - 1), "neg": int64(-(1<<53 + 1)), "small": 7, "half": 12.5,
		"nested": map[string]any{"list": []any{int64(1<<53 + 1), map[string]any{"n": int64(1<<63 - 1)}}},
	}
	items := []klaviyo.Item{
		klaviyo.Event{Metric: "Placed Order", Email: piiEmail, Properties: props, UniqueID: "evt-1", Time: eventTime},
		klaviyo.Profile{Email: piiEmail, Properties: props},
	}
	client, requests := workerApp(t, worker())
	requests.Respond(apiURL, accepted)
	for _, item := range items {
		if err := klaviyo.Send(client.Context(), item); err != nil {
			t.Fatal(err)
		}
	}
	queueItems(t, client, items...)
	work(t, client)
	sent := requests.Sent()
	if len(sent) != 4 {
		t.Fatalf("%d requests, want 4", len(sent))
	}
	for i := range items {
		direct, queued := string(sent[i].Body), string(sent[i+2].Body)
		if direct != queued || !strings.Contains(queued, "9007199254740993") || !strings.Contains(queued, "9223372036854775807") {
			t.Errorf("item %d:\n Send %s\nqueue %s", i, direct, queued)
		}
	}
}

func TestWorkerListJobs(t *testing.T) {
	t.Parallel()
	d := &deliveries{}
	client, requests := workerApp(t, worker(), d.option())
	requests.Respond("a.klaviyo.com/api/profile-import", imported(200))
	requests.Respond("a.klaviyo.com/api/lists/LIST1/*", httpclienttest.NewSequence(throttled("20"), httpclienttest.Status(204)))
	requests.Respond("a.klaviyo.com/api/lists/LIST2/*", httpclienttest.Status(204))
	queueItems(t, client, profileWith(func(p *klaviyo.Profile) { p.Lists = []string{"LIST1", "LIST2"} }))
	work(t, client)
	requests.AssertSentCount(3)
	rows := payloads(t, client, "jobs")
	if len(rows) != 1 {
		t.Fatalf("%d jobs wait, want the list job", len(rows))
	}
	for _, part := range []string{testProfile, `"ListID":"LIST1"`, `"Ref":"user-7"`, `"Kind":"list"`} {
		if !strings.Contains(rows[0], part) {
			t.Errorf("the list job's payload has no %s: %s", part, rows[0])
		}
	}
	for _, s := range append(sentinels, "Sealed") {
		if strings.Contains(rows[0], s) {
			t.Errorf("the list job's payload holds %q", s)
		}
	}
	client.Travel(20 * time.Second)
	work(t, client)
	requests.AssertSentCount(4)
	upserts := 0
	for _, req := range requests.Sent() {
		if strings.HasSuffix(req.URL, "/api/profile-import") {
			upserts++
		}
	}
	sent := eventsOf[klaviyo.Sent](d)
	if upserts != 1 || len(sent) != 3 {
		t.Errorf("%d upserts and Sent %+v, want one upsert, and Sent for the profile and each list", upserts, sent)
	}
}

func TestWorkerListNotFound(t *testing.T) {
	t.Parallel()
	d := &deliveries{}
	client, requests := workerApp(t, worker(), d.option())
	requests.Respond("a.klaviyo.com/api/profile-import", imported(200))
	requests.Respond(apiURL, klaviyoError(404, "not_found", "no list"))
	queueItems(t, client, profileWith(func(p *klaviyo.Profile) { p.Lists = []string{"GONE"} }))
	work(t, client)
	want := []any{
		klaviyo.Sent{Kind: klaviyo.KindProfile, Ref: "user-7", ProfileID: testProfile, Queued: true},
	}
	got := d.all()
	if len(got) != 2 || got[0] != want[0] {
		t.Fatalf("events %+v, want Sent for the profile, then Failed", got)
	}
	f, ok := got[1].(klaviyo.Failed)
	if !ok || f.Kind != klaviyo.KindList || f.ListID != "GONE" || f.ProfileID != testProfile || f.Ref != "user-7" || f.Status != 404 || f.Retryable {
		t.Errorf("Failed %+v, want the list, the profile ID, the Ref and status 404", got[1])
	}
}

func TestWorkerListPushFails(t *testing.T) {
	t.Parallel()
	d := &deliveries{}
	client, requests := workerApp(t, worker(), d.option())
	requests.Respond("a.klaviyo.com/api/profile-import", imported(200))
	requests.Respond(apiURL, httpclienttest.Status(204))
	_, err := db.Exec(client.Context(), `CREATE TRIGGER refuse_list_b BEFORE INSERT ON jobs WHEN NEW.payload LIKE '%"ListID":"B"%' BEGIN SELECT RAISE(FAIL, 'refused'); END`)
	if err != nil {
		t.Fatal(err)
	}
	queueItems(t, client, profileWith(func(p *klaviyo.Profile) { p.Lists = []string{"A", "B", "C"} }))
	work(t, client)
	requests.AssertSentCount(2) // the upsert and list A
	client.AssertDatabaseCount("jobs", 0).AssertDatabaseCount("failed_jobs", 1)
	if errs := failedErrors(t, client); errs[0] != "klaviyo: the profile was stored, and the jobs for its lists could not be queued" {
		t.Errorf("failed_jobs error %q", errs[0])
	}
	failed := eventsOf[klaviyo.Failed](d)
	if len(failed) != 1 {
		t.Fatalf("Failed %+v, want one", failed)
	}
	f := failed[0]
	lp, ok := errors.AsType[*klaviyo.ListPushError](f.Err)
	if f.Kind != klaviyo.KindProfile || f.ProfileID != testProfile || f.Retryable || !ok || lp.ProfileID != testProfile ||
		strings.Join(lp.ListIDs, ",") != "B,C" || errors.Unwrap(lp) == nil {
		t.Errorf("Failed %+v (%+v), want the profile ID and lists B and C", f, f.Err)
	}
	if sent := eventsOf[klaviyo.Sent](d); len(sent) != 2 || sent[0].Kind != klaviyo.KindProfile || sent[1].ListID != "A" {
		t.Errorf("Sent %+v, want the profile and list A", sent)
	}
	// A newer write for the profile: the failed job never repeats the older upsert over it.
	if err := klaviyo.Send(client.Context(), profileWith(func(p *klaviyo.Profile) { p.FirstName = "Newer" })); err != nil {
		t.Fatal(err)
	}
	client.Travel(10 * time.Minute)
	work(t, client)
	sent := requests.Sent()
	if len(sent) != 3 || !strings.Contains(string(sent[2].Body), "Newer") {
		t.Errorf("%d requests, the last %s; want the newer write last", len(sent), sent[len(sent)-1].Body)
	}
}

func TestWorkerPartialUpsert(t *testing.T) {
	t.Parallel()
	d := &deliveries{}
	client, requests := workerApp(t, worker(), d.option())
	requests.Respond(apiURL, imported(200).WithHeader("X-Klaviyo-Partial-Failure", "phone_number"))
	queueItems(t, client, profileWith(func(p *klaviyo.Profile) { p.Lists = []string{"A"} }))
	work(t, client)
	requests.AssertSentCount(1)
	client.AssertDatabaseCount("jobs", 0).AssertDatabaseCount("failed_jobs", 1)
	got := d.all()
	if len(got) != 1 {
		t.Fatalf("events %+v, want one Failed", got)
	}
	f := got[0].(klaviyo.Failed)
	if p, ok := errors.AsType[*klaviyo.PartialError](f.Err); !ok || f.ProfileID != testProfile || p.ProfileID != testProfile || f.Retryable {
		t.Errorf("Failed %+v, want the profile ID and a *PartialError", f)
	}
}

func TestWorkerUnreadableRedirect(t *testing.T) {
	t.Parallel()
	const marker = "MARKER-r3d1"
	var hits atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		w.Header().Set("Location", ":"+marker)
		w.WriteHeader(http.StatusTemporaryRedirect)
	}))
	t.Cleanup(server.Close)
	var buf syncBuffer
	d := &deliveries{}
	client, requests := workerApp(t, worker(), d.option(), logTo(&buf))
	requests.AllowStrayRequests(server.URL + "/*")
	klaviyo.SetConfig(klaviyo.From(client.Context()), func(cfg *klaviyo.Config) { cfg.BaseURL = server.URL })
	if err := klaviyo.Send(client.Context(), validEvent()); err == nil || strings.Contains(err.Error(), marker) {
		t.Fatalf("Send: %v, want the fixed text", err)
	}
	queueItems(t, client, validEvent())
	work(t, client)
	if n := hits.Load(); n != 2 {
		t.Errorf("%d requests, want one from Send and one from the job", n)
	}
	stored := strings.Join(append(payloads(t, client, "failed_jobs"), failedErrors(t, client)...), "\n")
	failed := eventsOf[klaviyo.Failed](d)
	if len(failed) != 1 || failed[0].Retryable || failed[0].Error != "klaviyo: Klaviyo answered with a redirect that cannot be read" {
		t.Fatalf("Failed %+v", failed)
	}
	if strings.Contains(stored, marker) || strings.Contains(fmt.Sprintf("%+v %#v", failed[0], failed[0].Err), marker) {
		t.Error("the marker reached failed_jobs or the Failed event")
	}
	debug, above := 0, 0
	for line := range strings.Lines(buf.String()) {
		if !strings.Contains(line, marker) {
			continue
		}
		if strings.Contains(line, "level=DEBUG") {
			debug++
		} else {
			above++
		}
	}
	if debug != 2 || above != 0 {
		t.Errorf("%d debug lines and %d other lines hold the marker, want 2 and 0:\n%s", debug, above, buf.String())
	}
}

func TestWorkerDisabledAfterQueueing(t *testing.T) {
	t.Parallel()
	url := "sqlite://" + filepath.Join(t.TempDir(), "queue.sqlite")
	app := func(env map[string]string) (*laraveltest.Client, *httpclienttest.Fake) {
		cfg := laraveltest.Config()
		cfg.Database.URL = url
		client := laraveltest.New(t, laravel.Options{Config: cfg, Drivers: []db.Driver{sqlite.Driver}, Packages: []laravel.Package{worker()}},
			laraveltest.Queue("database"), laraveltest.Env(env))
		return client, httpclienttest.New(client).PreventStrayRequests()
	}
	sender, _ := app(credentials)
	if err := queue.CreateTables(sender.Context()); err != nil {
		t.Fatal(err)
	}
	queueItems(t, sender, validEvent())
	// The disabled application has another APP_KEY: the switch fails the job before it opens.
	disabled, requests := app(map[string]string{"KLAVIYO_PRIVATE_API_KEY": testKey, "KLAVIYO_ENABLED": "false"})
	work(t, disabled)
	requests.AssertNothingSent()
	if errs := failedErrors(t, disabled); len(errs) != 1 || errs[0] != klaviyo.ErrDisabled.Error() {
		t.Errorf("failed_jobs errors %q, want ErrDisabled", errs)
	}
}

func TestWorkerSentListenerError(t *testing.T) {
	t.Parallel()
	d := &deliveries{err: errors.New("listener failed")}
	client, requests := workerApp(t, worker(), d.option())
	requests.Respond(apiURL, accepted)
	queueItems(t, client, validEvent())
	work(t, client)
	requests.AssertSentCount(1)
	client.AssertDatabaseCount("jobs", 0).AssertDatabaseCount("failed_jobs", 0)
	if n := len(d.all()); n != 1 {
		t.Errorf("the listener ran %d times, want 1", n)
	}
}

func TestSyncConnection(t *testing.T) {
	t.Parallel()

	t.Run("a throttle is returned", func(t *testing.T) {
		t.Parallel()
		client, requests := sendApp(t, throttled("5"))
		err := klaviyo.Queue(client.Context(), validEvent())
		api, ok := errors.AsType[*klaviyo.APIError](err)
		if !ok || !api.Throttled() || api.RetryAfter != 5*time.Second || !noStatusCode(err) {
			t.Fatalf("Queue: %v, want the *APIError of the 429, without a StatusCode method", err)
		}
		requests.AssertSentCount(1)
	})

	t.Run("a 503 that names a time is returned", func(t *testing.T) {
		t.Parallel()
		client, _ := sendApp(t, httpclienttest.Status(503).WithHeader("Retry-After", "120"))
		if err := klaviyo.Queue(client.Context(), validEvent()); err == nil || !noStatusCode(err) {
			t.Fatalf("Queue: %v, want an error without a StatusCode method", err)
		}
	})

	t.Run("a success dispatches Sent", func(t *testing.T) {
		t.Parallel()
		d := &deliveries{}
		client, _ := sendApp(t, accepted, d.option())
		queueItems(t, client, validEvent())
		if sent := eventsOf[klaviyo.Sent](d); len(sent) != 1 || !sent[0].Queued {
			t.Errorf("Sent %+v, want one, queued", sent)
		}
	})

	t.Run("the first failure stops the call", func(t *testing.T) {
		t.Parallel()
		client, requests := sendApp(t, httpclienttest.NewSequence(httpclienttest.Status(202), httpclienttest.Status(500), httpclienttest.Status(202)))
		err := klaviyo.Queue(client.Context(), validEvent(), validEvent(), validEvent())
		if api, ok := errors.AsType[*klaviyo.APIError](err); !ok || api.Status != 500 {
			t.Fatalf("Queue: %v, want the 500", err)
		}
		requests.AssertSentCount(2)
	})

	t.Run("a profile with a list", func(t *testing.T) {
		t.Parallel()
		client, requests := sendApp(t, accepted)
		queueItems(t, client, profileWith(func(p *klaviyo.Profile) { p.Lists = []string{"A"} }))
		requests.AssertSentCount(2)
	})

	t.Run("a list that fails", func(t *testing.T) {
		t.Parallel()
		d := &deliveries{}
		client, requests := newApp(t, klaviyo.New(), laraveltest.Env(credentials), d.option())
		requests.Respond("a.klaviyo.com/api/lists/GONE/*", klaviyoError(404, "not_found", "no list"))
		requests.Respond(apiURL, accepted)
		err := klaviyo.Queue(client.Context(), profileWith(func(p *klaviyo.Profile) { p.Lists = []string{"OK", "GONE", "LATER"} }))
		if api, ok := errors.AsType[*klaviyo.APIError](err); !ok || api.Status != 404 || err.Error() != "klaviyo: Klaviyo answered 404" {
			t.Fatalf("Queue: %v, want the 404", err)
		}
		requests.AssertSentCount(3)
		var got []string
		for _, e := range d.all() {
			switch e := e.(type) {
			case klaviyo.Sent:
				got = append(got, fmt.Sprintf("Sent %s %s", e.Kind, e.ListID))
			case klaviyo.Failed:
				got = append(got, fmt.Sprintf("Failed %s %s %d", e.Kind, e.ListID, e.Status))
			}
		}
		want := []string{"Sent profile ", "Sent list OK", "Failed list GONE 404"}
		if strings.Join(got, "|") != strings.Join(want, "|") {
			t.Errorf("events %q, want %q", got, want)
		}
	})
}

// TestNamedConnectionOutsideTestMode runs outside the framework's test mode, which sends every
// push and every Delays question to the default connection: here the default is sync, and the
// package's connection is the database.
func TestNamedConnectionOutsideTestMode(t *testing.T) {
	t.Parallel()
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if strings.Contains(r.URL.Path, "/lists/") {
			w.Header().Set("Retry-After", "30")
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		w.WriteHeader(http.StatusOK)
		w.Write([]byte(`{"data":{"type":"profile","id":"` + testProfile + `"}}`))
	}))
	t.Cleanup(server.Close)
	cfg := laraveltest.Config()
	cfg.App.Env = config.Local
	cfg.Database.URL = "sqlite::memory:"
	pkg := klaviyo.New(func(c *klaviyo.Config) {
		c.PrivateKey, c.BaseURL, c.Connection = testKey, server.URL, "database"
	})
	app, err := laravel.New(laravel.Options{Config: cfg, Env: config.NewEnv(nil), Drivers: []db.Driver{sqlite.Driver}, Packages: []laravel.Package{pkg}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { app.Close() })
	ctx := app.Context(context.Background())
	if err := queue.CreateTables(ctx); err != nil {
		t.Fatal(err)
	}
	if queue.From(ctx).Delays("") {
		t.Fatal("the default connection delays jobs; the case proves nothing")
	}
	if err := klaviyo.Queue(ctx, profileWith(func(p *klaviyo.Profile) { p.Lists = []string{"Y6nRLr"} })); err != nil {
		t.Fatal(err)
	}
	if n := requests.Load(); n != 0 {
		t.Fatalf("Queue made %d requests at once: the job ran on the default connection", n)
	}
	w, err := queue.From(ctx).Worker("database")
	if err != nil {
		t.Fatal(err)
	}
	for i, want := range []queue.Outcome{queue.Succeeded, queue.Released} {
		job, err := w.Reserve(ctx, []string{"default"})
		if err != nil || job == nil {
			t.Fatalf("job %d: none on the database connection: %v", i, err)
		}
		if res, err := w.Process(ctx, job); err != nil || res.Outcome != want {
			t.Fatalf("job %d: outcome %+v, %v; want %s", i, res, err, want)
		}
	}
	if n := requests.Load(); n != 2 {
		t.Errorf("%d requests, want the upsert and the list add", n)
	}
}

func TestSyncConnectionKillSwitch(t *testing.T) {
	t.Parallel()
	client, requests := newApp(t, klaviyo.New(), laraveltest.Env(map[string]string{"KLAVIYO_PRIVATE_API_KEY": testKey, "KLAVIYO_ENABLED": "false"}))
	if err := klaviyo.Queue(client.Context(), validUnsubscription()); !errors.Is(err, klaviyo.ErrDisabled) {
		t.Errorf("Queue of an unsubscription: %v, want ErrDisabled", err)
	}
	if err := klaviyo.Queue(client.Context(), validProfile()); err != nil {
		t.Errorf("Queue of a profile: %v, want nil", err)
	}
	if err := klaviyo.Send(client.Context(), validSubscription()); !errors.Is(err, klaviyo.ErrDisabled) {
		t.Errorf("Send of a subscription: %v, want ErrDisabled", err)
	}
	requests.AssertNothingSent()
}

func TestQueueInsideTransaction(t *testing.T) {
	t.Parallel()
	client, _ := workerApp(t, worker())
	rollback := errors.New("roll back")
	err := db.Transaction(client.Context(), func(ctx context.Context) error {
		if err := klaviyo.Queue(ctx, validProfile()); err != nil {
			t.Fatalf("Queue: %v", err)
		}
		return rollback
	})
	if !errors.Is(err, rollback) {
		t.Fatalf("Transaction: %v", err)
	}
	client.AssertDatabaseCount("jobs", 0)
	err = db.Transaction(client.Context(), func(ctx context.Context) error {
		return klaviyo.Queue(ctx, validProfile())
	})
	if err != nil {
		t.Fatalf("Transaction: %v", err)
	}
	client.AssertDatabaseCount("jobs", 1)
}
