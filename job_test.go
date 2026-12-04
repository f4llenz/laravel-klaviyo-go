package klaviyo_test

import (
	"bytes"
	"encoding/json/v2"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"time"

	laravel "go.laravel.com"
	"go.laravel.com/crypt"
	"go.laravel.com/httpclienttest"
	"go.laravel.com/laraveltest"
	"go.laravel.com/queue"
	"go.laravel.com/queuetest"

	klaviyo "github.com/f4llenz/laravel-klaviyo-go"
)

// sealedJobs queues items through a queue fake on client and returns the jobs it recorded, with
// the fake.
func sealedJobs(t *testing.T, client *laraveltest.Client, items ...klaviyo.Item) ([]klaviyo.Sync, *queuetest.Fake) {
	t.Helper()
	fake := queuetest.New(client)
	if err := klaviyo.Queue(client.Context(), items...); err != nil {
		t.Fatalf("Queue: %v", err)
	}
	var jobs []klaviyo.Sync
	for _, j := range fake.Pushed[klaviyo.Sync]() {
		jobs = append(jobs, j.Job)
	}
	return jobs, fake
}

// waitApp returns an application on the database queue, the job of one event it queued, and the
// answer to the job's request. jitter is the random part of a wait.
func waitApp(t *testing.T, answer httpclienttest.Answer, jitter time.Duration) (*laraveltest.Client, klaviyo.Sync) {
	t.Helper()
	client, fake := workerApp(t, worker())
	fake.Respond(apiURL, answer)
	klaviyo.SetJitter(klaviyo.From(client.Context()), func() time.Duration { return jitter })
	jobs, _ := sealedJobs(t, client, validEvent())
	return client, jobs[0]
}

func TestAttemptOutcomes(t *testing.T) {
	t.Parallel()
	partial := httpclienttest.Status(202).WithHeader("X-Klaviyo-Partial-Failure", "phone_number")
	tests := []struct {
		name      string
		answer    httpclienttest.Answer
		outcome   queue.Outcome
		delay     time.Duration
		retryable bool
		status    int
	}{
		{"success", httpclienttest.Status(202), queue.Succeeded, 0, false, 0},
		{"429 with Retry-After", httpclienttest.Status(429).WithHeader("Retry-After", "20"), queue.Released, 20 * time.Second, false, 0},
		{"429 without Retry-After", httpclienttest.Status(429), queue.Released, 15 * time.Second, false, 0},
		{"503 with Retry-After", httpclienttest.Status(503).WithHeader("Retry-After", "120"), queue.Released, 120 * time.Second, false, 0},
		{"429 with a wait above 12h", httpclienttest.Status(429).WithHeader("Retry-After", "86400"), queue.Failed, 0, false, 429},
		{"503 without Retry-After", httpclienttest.Status(503), queue.Failed, 0, true, 503},
		{"500", httpclienttest.Status(500), queue.Failed, 0, true, 500},
		{"408", httpclienttest.Status(408), queue.Failed, 0, true, 408},
		{"connection failure", httpclienttest.FailedConnection(), queue.Failed, 0, true, 0},
		{"unexpected 2xx", httpclienttest.Text("<html>").WithStatus(200), queue.Failed, 0, true, 0},
		{"400", klaviyoError(400, "invalid", "bad"), queue.Failed, 0, false, 400},
		{"307", httpclienttest.Status(307), queue.Failed, 0, false, 307},
		{"partial failure", partial, queue.Failed, 0, false, 0},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			client, job := waitApp(t, tc.answer, 0)
			res := client.Attempt(job)
			if res.Outcome != tc.outcome || res.Delay != tc.delay {
				t.Fatalf("outcome %s after %s (%v), want %s after %s", res.Outcome, res.Delay, res.Err, tc.outcome, tc.delay)
			}
			if tc.outcome != queue.Failed {
				return
			}
			if res.Retryable != tc.retryable {
				t.Errorf("Retryable %v, want %v", res.Retryable, tc.retryable)
			}
			api, ok := errors.AsType[*klaviyo.APIError](res.Err)
			if tc.status != 0 && (!ok || api.Status != tc.status) {
				t.Errorf("error %v, want an *APIError with status %d", res.Err, tc.status)
			}
			if !noStatusCode(res.Err) {
				t.Errorf("error %v has a StatusCode method", res.Err)
			}
		})
	}
}

func TestAttemptOnTheSyncConnection(t *testing.T) {
	t.Parallel()
	client, fake := sendApp(t, httpclienttest.Status(429).WithHeader("Retry-After", "20"))
	jobs, _ := sealedJobs(t, client, validEvent())
	res := client.Attempt(jobs[0]).AssertFailed()
	api, ok := errors.AsType[*klaviyo.APIError](res.Err)
	if !ok || !api.Throttled() || api.RetryAfter != 20*time.Second || !res.Retryable || !noStatusCode(res.Err) {
		t.Errorf("error %v, want the plain *APIError of the 429, retryable", res.Err)
	}
	fake.AssertSentCount(1)
}

func TestWaitSeconds(t *testing.T) {
	t.Parallel()
	const fail = -1
	tests := []struct {
		status int
		header string
		want   [3]int64 // seconds for a jitter of 0, 500ms and 3s; fail when the job fails
	}{
		{429, "", [3]int64{15, 16, 18}},
		{429, "0", [3]int64{1, 1, 3}},
		{429, "1", [3]int64{1, 2, 4}},
		{429, "20", [3]int64{20, 21, 23}},
		{429, "7200", [3]int64{7200, 7201, 7203}},
		{429, "43140", [3]int64{43140, fail, fail}},
		{503, "0", [3]int64{60, 61, 63}},
		{503, "1", [3]int64{60, 61, 63}},
		{503, "30", [3]int64{60, 61, 63}},
		{503, "90", [3]int64{90, 91, 93}},
	}
	for _, tc := range tests {
		for i, jitter := range []time.Duration{0, 500 * time.Millisecond, 3 * time.Second} {
			t.Run(fmt.Sprintf("%d %q jitter %s", tc.status, tc.header, jitter), func(t *testing.T) {
				t.Parallel()
				answer := httpclienttest.Status(tc.status)
				if tc.header != "" {
					answer = answer.WithHeader("Retry-After", tc.header)
				}
				client, job := waitApp(t, answer, jitter)
				res := client.Attempt(job)
				if tc.want[i] == fail {
					res.AssertFailed()
					if api, ok := errors.AsType[*klaviyo.APIError](res.Err); !ok || api.Status != tc.status || res.Retryable {
						t.Errorf("error %v, retryable %v; want the %d, failed for good", res.Err, res.Retryable, tc.status)
					}
					return
				}
				res.AssertReleasedAfter(time.Duration(tc.want[i]) * time.Second)
			})
		}
	}
}

func TestWaitAboveTheLimit(t *testing.T) {
	t.Parallel()
	tests := []struct {
		header string
		jitter time.Duration
	}{
		{"43141", 0},
		{"43139", 2 * time.Second},
		{"43200", 0},
		{"86400", 4 * time.Second},
		{"18446744073709551615", 0},
		{"9223372036854775808", 4 * time.Second},
	}
	for _, tc := range tests {
		t.Run(tc.header, func(t *testing.T) {
			t.Parallel()
			client, job := waitApp(t, httpclienttest.Status(429).WithHeader("Retry-After", tc.header), tc.jitter)
			res := client.Attempt(job).AssertFailed()
			api, ok := errors.AsType[*klaviyo.APIError](res.Err)
			if !ok || api.Status != 429 || res.Retryable || res.Err.Error() != "klaviyo: Klaviyo answered 429" {
				t.Errorf("error %v, retryable %v; want the 429, failed for good", res.Err, res.Retryable)
			}
		})
	}
	t.Run("43138 with 2s of jitter", func(t *testing.T) {
		t.Parallel()
		client, job := waitApp(t, httpclienttest.Status(429).WithHeader("Retry-After", "43138"), 2*time.Second)
		client.Attempt(job).AssertReleasedAfter(43140 * time.Second)
	})
}

func TestWaitIgnoresTheCurrentRetryFor(t *testing.T) {
	t.Parallel()
	client, job := waitApp(t, httpclienttest.Status(429).WithHeader("Retry-After", "1200"), 0)
	klaviyo.SetConfig(klaviyo.From(client.Context()), func(cfg *klaviyo.Config) { cfg.RetryFor = time.Minute })
	client.Attempt(job).AssertReleasedAfter(1200 * time.Second)
}

func TestWaitError(t *testing.T) {
	t.Parallel()
	cause := &klaviyo.APIError{Status: 429}
	err := klaviyo.WaitError(21, klaviyo.SyncError("", "", cause))
	coded, ok := err.(interface {
		StatusCode() int
		Header() http.Header
	})
	if !ok || coded.StatusCode() != 429 || coded.Header().Get("Retry-After") != "21" {
		t.Fatalf("wait error %v: want StatusCode 429 and Retry-After 21", err)
	}
	if api, ok := errors.AsType[*klaviyo.APIError](err); !ok || api != cause || err.Error() != cause.Error() {
		t.Errorf("wait error %q, want the cause's text and the cause", err)
	}
}

func TestQueuePushes(t *testing.T) {
	t.Parallel()
	client, requests := workerApp(t, klaviyo.New(func(cfg *klaviyo.Config) {
		cfg.Connection, cfg.Queue = "database", "klaviyo"
		cfg.RetryFor, cfg.MaxErrors, cfg.Backoff = time.Hour, 3, []time.Duration{time.Minute, 2 * time.Minute}
	}))
	items := []klaviyo.Item{validProfile(), validEvent(), validSubscription(), validUnsubscription()}
	kinds := []klaviyo.Kind{klaviyo.KindProfile, klaviyo.KindEvent, klaviyo.KindSubscribe, klaviyo.KindUnsubscribe}
	refs := []string{"user-7", "order-9", "consent-1", "consent-2"}
	_, fake := sealedJobs(t, client, items...)
	pushed := fake.Pushed[klaviyo.Sync]()
	if len(pushed) != len(items) {
		t.Fatalf("%d jobs, want %d", len(pushed), len(items))
	}
	want := queue.Options{RetryFor: time.Hour, MaxErrors: 3, Backoff: []time.Duration{time.Minute, 2 * time.Minute}}
	for i, p := range pushed {
		j := p.Job
		if p.Connection != "database" || p.Queue != "klaviyo" || p.Delay != 0 {
			t.Errorf("job %d on %s/%s after %s, want database/klaviyo at once", i, p.Connection, p.Queue, p.Delay)
		}
		if j.Kind != kinds[i] || j.Ref != refs[i] || j.Sealed == "" || j.ProfileID != "" || j.ListID != "" {
			t.Errorf("job %d %+v, want kind %s, Ref %s, sealed data and no list fields", i, j, kinds[i], refs[i])
		}
		if !reflect.DeepEqual(j.Options, want) {
			t.Errorf("job %d options %+v, want %+v", i, j.Options, want)
		}
	}
	requests.AssertNothingSent()
}

func TestQueuePushesWithDebounce(t *testing.T) {
	t.Parallel()
	client, _ := workerApp(t, worker(func(cfg *klaviyo.Config) { cfg.Debounce = 10 * time.Second }))
	_, fake := sealedJobs(t, client, validProfile(), validEvent(), validSubscription(), validUnsubscription())
	pushed := fake.Pushed[klaviyo.Sync]()
	if len(pushed) != 4 {
		t.Fatalf("%d jobs, want 4", len(pushed))
	}
	for i, p := range pushed {
		j := p.Job
		debounced := j.Options.DebounceFor != 0 || j.Options.MaxWait != 0 || j.Key != "" || j.DebounceID() != ""
		if i > 0 && debounced {
			t.Errorf("job %d (%s) is debounced: %+v", i, j.Kind, j)
		}
	}
	j := pushed[0].Job
	if j.Options.DebounceFor != 10*time.Second || j.Options.MaxWait != 100*time.Second || len(j.Key) != 32 || j.DebounceID() != j.Key {
		t.Errorf("profile job %+v, want DebounceFor 10s, MaxWait 100s and a debounce ID", j)
	}
	raw, err := json.Marshal(j)
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range sentinels {
		if strings.Contains(strings.ToLower(string(raw)), strings.ToLower(s)) {
			t.Errorf("the debounced job's JSON holds %q", s)
		}
	}
}

// debounceIDs returns a function that queues one item on client and returns the debounce ID of
// its job.
func debounceIDs(t *testing.T, client *laraveltest.Client) func(klaviyo.Item) string {
	fake := queuetest.New(client)
	return func(item klaviyo.Item) string {
		t.Helper()
		if err := klaviyo.Queue(client.Context(), item); err != nil {
			t.Fatalf("Queue: %v", err)
		}
		pushed := fake.Pushed[klaviyo.Sync]()
		return pushed[len(pushed)-1].Job.DebounceID()
	}
}

func TestDebounceID(t *testing.T) {
	t.Parallel()
	debounce := func(cfg *klaviyo.Config) { cfg.Debounce = time.Second }
	client, _ := workerApp(t, worker(debounce))
	const text = "x@example.org"
	id := debounceIDs(t, client)
	email := id(klaviyo.Profile{Email: piiEmail})
	if len(email) != 32 || strings.Trim(email, "0123456789abcdef") != "" {
		t.Errorf("debounce ID %q is not 32 hex characters", email)
	}
	if got := id(klaviyo.Profile{Email: "Zelda.QUUX@Example.org", FirstName: "Z"}); got != email {
		t.Error("two spellings of one email's case give two IDs")
	}
	if got := id(klaviyo.Profile{Email: piiEmail, Phone: piiPhone, ExternalID: "ext-7"}); got != email {
		t.Error("the email is not the identifier that counts after the ID")
	}
	if got := id(klaviyo.Profile{ID: testProfile, Email: piiEmail}); got == email {
		t.Error("the profile ID does not come first")
	}
	if id(klaviyo.Profile{Email: "other@example.org"}) == email {
		t.Error("two people share an ID")
	}
	seen := map[string]bool{}
	for _, p := range []klaviyo.Profile{{ID: text}, {Email: text}, {Phone: "+15005550006"}, {ExternalID: "+15005550006"}, {ExternalID: text}} {
		seen[id(p)] = true
	}
	if len(seen) != 5 {
		t.Errorf("%d IDs for one text under different types, want 5", len(seen))
	}
	other, _ := workerApp(t, worker(debounce))
	if debounceIDs(t, other)(klaviyo.Profile{Email: piiEmail}) == email {
		t.Error("two application keys give one ID")
	}
	if id(validEvent()) != "" {
		t.Error("an event has a debounce ID")
	}
}

func TestQueueUnderTheKillSwitch(t *testing.T) {
	t.Parallel()
	client, requests := workerApp(t, worker(), laraveltest.Env(map[string]string{"KLAVIYO_PRIVATE_API_KEY": testKey, "KLAVIYO_ENABLED": "false"}))
	jobs, fake := sealedJobs(t, client, validProfile(), validUnsubscription(), validEvent(), validSubscription())
	if len(jobs) != 2 || jobs[0].Kind != klaviyo.KindUnsubscribe || jobs[1].Kind != klaviyo.KindSubscribe {
		t.Fatalf("jobs %+v, want the unsubscription and the subscription", jobs)
	}
	if err := klaviyo.Queue(client.Context(), validProfile(), validEvent()); err != nil {
		t.Fatalf("Queue of a profile and an event: %v", err)
	}
	fake.AssertPushedTimes[klaviyo.Sync](2)
	requests.AssertNothingSent()
}

func TestQueueWithoutKey(t *testing.T) {
	t.Parallel()
	client, requests := newApp(t, klaviyo.New())
	fake := queuetest.New(client)
	if err := klaviyo.Queue(client.Context(), validProfile(), validEvent(), validSubscription(), validUnsubscription()); err != nil {
		t.Fatalf("Queue: %v", err)
	}
	if err := klaviyo.Queue(client.Context(), klaviyo.Profile{}); err == nil {
		t.Error("Queue of an invalid item without a key: nil, want the *ItemError")
	}
	fake.AssertNothingPushed()
	requests.AssertNothingSent()
}

func TestQueueInvalidItemPushesNothing(t *testing.T) {
	t.Parallel()
	client, _ := workerApp(t, worker())
	fake := queuetest.New(client)
	err := klaviyo.Queue(client.Context(), validProfile(), &klaviyo.Event{})
	if itemErr, ok := errors.AsType[*klaviyo.ItemError](err); !ok || itemErr.Index != 1 {
		t.Fatalf("Queue: %v, want an *ItemError for item 1", err)
	}
	fake.AssertNothingPushed()
}

func TestQueueMistypedConnection(t *testing.T) {
	t.Parallel()
	client, _ := newApp(t, klaviyo.New(func(cfg *klaviyo.Config) { cfg.Connection = "nope" }), laraveltest.Env(credentials))
	err := klaviyo.Queue(client.Context(), validProfile())
	if err == nil || !strings.Contains(err.Error(), "KLAVIYO_QUEUE_CONNECTION") || !strings.Contains(err.Error(), `"nope"`) {
		t.Fatalf("Queue: %v, want an error naming KLAVIYO_QUEUE_CONNECTION", err)
	}
}

func TestProfileJobPushesListJobs(t *testing.T) {
	t.Parallel()
	for name, debounce := range map[string]time.Duration{"debounce off": 0, "debounce on": 10 * time.Second} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			client, requests := workerApp(t, worker(debounced(debounce)))
			requests.Respond(apiURL, imported(201))
			jobs, fake := sealedJobs(t, client, profileWith(func(p *klaviyo.Profile) { p.Lists = []string{"LIST1", "LIST2"} }))
			client.Attempt(jobs[0]).AssertSucceeded()
			requests.AssertSentCount(1)
			pushed := fake.Pushed[klaviyo.Sync]()
			if len(pushed) != 3 {
				t.Fatalf("%d jobs, want the profile and two list jobs", len(pushed))
			}
			options := jobs[0].Options
			options.DebounceFor, options.MaxWait = 0, 0 // a list job is never debounced
			for i, p := range pushed[1:] {
				want := klaviyo.Sync{Kind: klaviyo.KindList, Ref: "user-7", ProfileID: testProfile, ListID: []string{"LIST1", "LIST2"}[i], Options: options}
				if !reflect.DeepEqual(p.Job, want) {
					t.Errorf("list job %d %+v\nwant       %+v", i, p.Job, want)
				}
				if p.Connection != "database" || p.Delay != 0 {
					t.Errorf("list job %d on %s after %s, want the attempt's connection at once", i, p.Connection, p.Delay)
				}
			}
		})
	}
}

func TestJobRoundTrip(t *testing.T) {
	t.Parallel()
	job := klaviyo.Sync{Kind: klaviyo.KindList, Ref: "user-7", ProfileID: testProfile, ListID: "Y6nRLr",
		Options: queue.Options{RetryFor: time.Hour, MaxErrors: 2, Backoff: []time.Duration{time.Minute}}}
	raw, err := json.Marshal(job)
	if err != nil {
		t.Fatal(err)
	}
	var back klaviyo.Sync
	if err := json.Unmarshal(raw, &back); err != nil || !reflect.DeepEqual(back, job) {
		t.Errorf("round trip %+v (%v), want %+v", back, err, job)
	}
	if strings.Contains(string(raw), "Sealed") {
		t.Errorf("a list job's JSON %s has a Sealed field", raw)
	}
	if got := (klaviyo.Sync{}).JobName(); got != "klaviyo.sync" {
		t.Errorf("JobName() = %q", got)
	}
	if !reflect.DeepEqual(job.JobOptions(), job.Options) {
		t.Error("JobOptions() is not the job's Options")
	}
	if job.DebounceID() != "" || strings.Contains(string(raw), "Key") {
		t.Errorf("a list job has a debounce ID: %s", raw)
	}
	profile := klaviyo.Sync{Kind: klaviyo.KindProfile, Ref: "user-7", Key: "0123456789abcdef0123456789abcdef", Sealed: "sealed",
		Options: queue.Options{DebounceFor: 10 * time.Second, MaxWait: 100 * time.Second}}
	if raw, err = json.Marshal(profile); err != nil {
		t.Fatal(err)
	}
	back = klaviyo.Sync{}
	if err := json.Unmarshal(raw, &back); err != nil || !reflect.DeepEqual(back, profile) || back.DebounceID() != profile.Key {
		t.Errorf("round trip %+v (%v), want %+v", back, err, profile)
	}
}

func TestJobWhileDisabled(t *testing.T) {
	t.Parallel()
	for name, env := range map[string]map[string]string{
		"no key":      nil,
		"kill switch": {"KLAVIYO_PRIVATE_API_KEY": testKey, "KLAVIYO_ENABLED": "false"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			sender, _ := workerApp(t, worker())
			jobs, _ := sealedJobs(t, sender, validProfile(), validEvent(), validSubscription(), validUnsubscription())
			jobs = append(jobs, klaviyo.Sync{Kind: klaviyo.KindList, ProfileID: testProfile, ListID: "Y6nRLr"})
			client, requests := newApp(t, klaviyo.New(), laraveltest.Env(env))
			for _, job := range jobs {
				client.Attempt(job).AssertFailedWith(klaviyo.ErrDisabled)
			}
			requests.AssertNothingSent()
		})
	}
}

func TestJobWithUnreadableData(t *testing.T) {
	t.Parallel()
	other, _ := workerApp(t, worker())
	foreign, _ := sealedJobs(t, other, validProfile())
	client, requests := workerApp(t, worker())
	own, _ := sealedJobs(t, client, validUnsubscription())
	unsubscription := own[0]
	tests := map[string]klaviyo.Sync{
		"not a sealed value":                      {Kind: klaviyo.KindProfile, Ref: "user-7", Sealed: "not-a-sealed-value"},
		"no sealed value":                         {Kind: klaviyo.KindEvent},
		"sealed under another key":                foreign[0],
		"an unsubscription as a subscribe":        {Kind: klaviyo.KindSubscribe, Sealed: unsubscription.Sealed},
		"an unsubscription as a profile":          {Kind: klaviyo.KindProfile, Sealed: unsubscription.Sealed},
		"a sealed value that is not a stored one": {Kind: klaviyo.KindProfile, Sealed: mustSeal(t, client, `{"Kind":"profile"}`)},
	}
	for name, job := range tests {
		res := client.Attempt(job)
		if res.Outcome != queue.Failed || !errors.Is(res.Err, klaviyo.ErrUnreadable) || res.Retryable {
			t.Errorf("%s: outcome %s, %v, retryable %v; want ErrUnreadable, failed for good", name, res.Outcome, res.Err, res.Retryable)
		}
	}
	requests.AssertNothingSent()
}

// mustSeal encrypts value with client's application key.
func mustSeal(t *testing.T, client *laraveltest.Client, value string) string {
	t.Helper()
	sealed, err := crypt.EncryptString(client.Context(), value)
	if err != nil {
		t.Fatal(err)
	}
	return sealed
}

func TestJobWithoutApplicationKey(t *testing.T) {
	t.Parallel()
	sender, _ := workerApp(t, worker())
	jobs, _ := sealedJobs(t, sender, validProfile())
	cfg := laraveltest.Config()
	cfg.App.Key = ""
	client := laraveltest.New(t, laravel.Options{Config: cfg, Packages: []laravel.Package{klaviyo.New()}}, laraveltest.Env(credentials))
	requests := httpclienttest.New(client).PreventStrayRequests()
	res := client.Attempt(jobs[0]).AssertFailed()
	if res.Err.Error() != "klaviyo: the application key is not available" || !res.Retryable || !errors.Is(res.Err, crypt.ErrMissingKey) {
		t.Errorf("error %v, retryable %v; want the package's text, retryable, with the crypt error", res.Err, res.Retryable)
	}
	requests.AssertNothingSent()
	if err := klaviyo.Queue(client.Context(), validProfile()); !errors.Is(err, crypt.ErrMissingKey) {
		t.Errorf("Queue without an application key: %v, want the crypt error", err)
	}
}

func TestFailedMethod(t *testing.T) {
	t.Parallel()
	api400 := &klaviyo.APIError{Status: 400, Errors: []klaviyo.ErrorDetail{{Detail: "bad"}}}
	api503 := &klaviyo.APIError{Status: 503}
	api429 := &klaviyo.APIError{Status: 429, RetryAfter: 50 * time.Second}
	partial := &klaviyo.PartialError{Fields: []string{"phone_number"}, ProfileID: testProfile}
	unexpected := fmt.Errorf("%w (status 200)", klaviyo.ErrUnexpectedAnswer)
	transportClient, _ := sendApp(t, httpclienttest.FailedConnection())
	transport := klaviyo.Send(transportClient.Context(), validEvent())
	timeout := &queue.TimeoutError{Timeout: time.Minute}
	panicked := &queue.PanicError{Value: "boom"}
	listPush := &klaviyo.ListPushError{ProfileID: testProfile, ListIDs: []string{"B", "C"}}
	listPushTimeout := klaviyo.NewListPushError(testProfile, []string{"B"}, timeout)
	outlived := fmt.Errorf("queue: klaviyo.sync has run out of its RetryFor, so it won't be retried: %w", klaviyo.WaitError(50, klaviyo.SyncError("", "evt-1", api429)))

	profile := klaviyo.Sync{Kind: klaviyo.KindProfile, Ref: "user-7"}
	event := klaviyo.Sync{Kind: klaviyo.KindEvent, Ref: "order-9"}
	list := klaviyo.Sync{Kind: klaviyo.KindList, Ref: "user-7", ProfileID: testProfile, ListID: "Y6nRLr"}
	tests := []struct {
		name string
		job  klaviyo.Sync
		err  error
		want *klaviyo.Failed // nil: nothing is dispatched
	}{
		{"API error", event, klaviyo.SyncError("", "evt-1", api400),
			&klaviyo.Failed{Kind: klaviyo.KindEvent, Ref: "order-9", UniqueID: "evt-1", Error: "klaviyo: Klaviyo answered 400", Status: 400, Err: api400}},
		{"retryable API error", event, klaviyo.SyncError("", "evt-1", api503),
			&klaviyo.Failed{Kind: klaviyo.KindEvent, Ref: "order-9", UniqueID: "evt-1", Error: "klaviyo: Klaviyo answered 503", Status: 503, Retryable: true, Err: api503}},
		{"partial upsert", profile, klaviyo.SyncError(testProfile, "", partial),
			&klaviyo.Failed{Kind: klaviyo.KindProfile, Ref: "user-7", ProfileID: testProfile, Error: partial.Error(), Err: partial}},
		{"unexpected answer", event, klaviyo.SyncError("", "evt-1", unexpected),
			&klaviyo.Failed{Kind: klaviyo.KindEvent, Ref: "order-9", UniqueID: "evt-1", Error: unexpected.Error(), Retryable: true, Err: unexpected}},
		{"transport", event, klaviyo.SyncError("", "evt-1", transport),
			&klaviyo.Failed{Kind: klaviyo.KindEvent, Ref: "order-9", UniqueID: "evt-1", Error: "klaviyo: the request to Klaviyo failed", Retryable: true, Err: transport}},
		{"attempt timeout", event, timeout,
			&klaviyo.Failed{Kind: klaviyo.KindEvent, Ref: "order-9", Error: timeout.Error(), Retryable: true, Err: timeout}},
		{"attempt panicked", event, panicked,
			&klaviyo.Failed{Kind: klaviyo.KindEvent, Ref: "order-9", Error: panicked.Error(), Retryable: true, Err: panicked}},
		{"disabled", profile, klaviyo.ErrDisabled,
			&klaviyo.Failed{Kind: klaviyo.KindProfile, Ref: "user-7", Error: klaviyo.ErrDisabled.Error(), Err: klaviyo.ErrDisabled}},
		{"unreadable", profile, klaviyo.ErrUnreadable,
			&klaviyo.Failed{Kind: klaviyo.KindProfile, Ref: "user-7", Error: klaviyo.ErrUnreadable.Error(), Err: klaviyo.ErrUnreadable}},
		{"list job", list, klaviyo.SyncError(testProfile, "", &klaviyo.APIError{Status: 404}),
			&klaviyo.Failed{Kind: klaviyo.KindList, Ref: "user-7", ProfileID: testProfile, ListID: "Y6nRLr", Error: "klaviyo: Klaviyo answered 404", Status: 404, Err: &klaviyo.APIError{Status: 404}}},
		{"list push", profile, listPush,
			&klaviyo.Failed{Kind: klaviyo.KindProfile, Ref: "user-7", ProfileID: testProfile, Error: listPush.Error(), Err: listPush}},
		{"list push that timed out", profile, listPushTimeout,
			&klaviyo.Failed{Kind: klaviyo.KindProfile, Ref: "user-7", ProfileID: testProfile, Error: listPushTimeout.Error(), Err: listPushTimeout}},
		{"run out of the window", event, outlived,
			&klaviyo.Failed{Kind: klaviyo.KindEvent, Ref: "order-9", UniqueID: "evt-1", Error: outlived.Error(), Status: 429, Retryable: true, Err: api429}},
		{"a list job's error inside its profile job", profile, klaviyo.ChildError(klaviyo.SyncError(testProfile, "", &klaviyo.APIError{Status: 404})), nil},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			d := &deliveries{}
			client, _ := newApp(t, klaviyo.New(), laraveltest.Env(credentials), d.option())
			if err := tc.job.Failed(client.Context(), tc.err); err != nil {
				t.Fatalf("Failed: %v", err)
			}
			got := eventsOf[klaviyo.Failed](d)
			if tc.want == nil {
				if len(got) != 0 {
					t.Errorf("events %+v, want none", got)
				}
				return
			}
			if len(got) != 1 || !reflect.DeepEqual(got[0], *tc.want) {
				t.Errorf("Failed %+v\nwant   %+v", got, *tc.want)
			}
		})
	}
}

func TestFailedEventLeavesTheCauseOut(t *testing.T) {
	t.Parallel()
	const marker = "MARKER-f41l"
	cause := &klaviyo.APIError{Status: 409, Errors: []klaviyo.ErrorDetail{{
		ID: marker, Code: marker, Title: marker, Detail: marker + " " + piiEmail, Pointer: marker, Parameter: marker, DuplicateProfileID: marker,
	}}}
	f := klaviyo.Failed{Kind: klaviyo.KindProfile, Ref: "user-7", Error: cause.Error(), Status: 409, Err: cause}
	raw, err := json.Marshal(f)
	if err != nil {
		t.Fatal(err)
	}
	var text, structured bytes.Buffer
	slog.New(slog.NewTextHandler(&text, nil)).Info("failed", "event", f)
	slog.New(slog.NewJSONHandler(&structured, nil)).Info("failed", "event", f)
	for name, out := range map[string]string{"json.Marshal": string(raw), "text handler": text.String(), "JSON handler": structured.String(), "%+v": fmt.Sprintf("%+v", f)} {
		if !strings.Contains(out, "user-7") {
			t.Errorf("%s: %s, want the Ref", name, out)
		}
		if strings.Contains(out, marker) || strings.Contains(out, "zelda") {
			t.Errorf("%s: %s holds the cause's fields", name, out)
		}
	}
	if api, ok := errors.AsType[*klaviyo.APIError](f.Err); !ok || api.Errors[0].Detail != marker+" "+piiEmail {
		t.Error("Err does not hold the cause")
	}
}

func TestJobListenerErrors(t *testing.T) {
	t.Parallel()

	t.Run("Sent", func(t *testing.T) {
		t.Parallel()
		d := &deliveries{err: errors.New("listener failed")}
		client, requests := workerApp(t, worker(), d.option())
		requests.Respond(apiURL, accepted)
		jobs, _ := sealedJobs(t, client, validEvent())
		client.Attempt(jobs[0]).AssertSucceeded()
		requests.AssertSentCount(1)
		if n := len(d.all()); n != 1 {
			t.Errorf("the listener ran %d times, want 1", n)
		}
	})

	t.Run("Failed", func(t *testing.T) {
		t.Parallel()
		var log syncBuffer
		d := &deliveries{err: errors.New("the Failed listener broke")}
		client, _ := newApp(t, klaviyo.New(), laraveltest.Env(credentials), d.option(), logTo(&log))
		if err := (klaviyo.Sync{Kind: klaviyo.KindEvent}).Failed(client.Context(), klaviyo.ErrDisabled); err != nil {
			t.Errorf("Failed: %v, want nil", err)
		}
		if n := len(d.all()); n != 1 || !strings.Contains(log.String(), "the Failed listener broke") {
			t.Errorf("the listener ran %d times; log %q; want once, and its error reported", n, log.String())
		}
	})
}
