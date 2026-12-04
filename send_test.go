package klaviyo_test

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"go.laravel.com/db"
	"go.laravel.com/httpclient"
	"go.laravel.com/httpclienttest"
	"go.laravel.com/laraveltest"

	klaviyo "github.com/f4llenz/laravel-klaviyo-go"
)

// accepted answers every request with its route's documented success.
var accepted = httpclienttest.AnswerFunc(func(req *httpclienttest.Request) httpclienttest.Answer {
	switch {
	case strings.HasSuffix(req.URL, "/api/profile-import"):
		return imported(http.StatusOK)
	case strings.Contains(req.URL, "/api/lists/"):
		return httpclienttest.Status(http.StatusNoContent)
	}
	return httpclienttest.Status(http.StatusAccepted)
})

// noStatusCode reports whether err lacks the StatusCode method a web handler would answer with.
func noStatusCode(err error) bool {
	_, ok := err.(interface{ StatusCode() int })
	return !ok
}

func TestRequests(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		item klaviyo.Item
		urls []string
	}{
		{"profile", validProfile(), []string{"https://a.klaviyo.com/api/profile-import"}},
		{"profile with a list", profileWith(func(p *klaviyo.Profile) { p.Lists = []string{"Y6nRLr"} }),
			[]string{"https://a.klaviyo.com/api/profile-import", "https://a.klaviyo.com/api/lists/Y6nRLr/relationships/profiles"}},
		{"event", validEvent(), []string{"https://a.klaviyo.com/api/events"}},
		{"subscription", validSubscription(), []string{"https://a.klaviyo.com/api/profile-subscription-bulk-create-jobs"}},
		{"unsubscription", validUnsubscription(), []string{"https://a.klaviyo.com/api/profile-subscription-bulk-delete-jobs"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			client, fake := sendApp(t, accepted)
			if err := klaviyo.Send(client.Context(), tc.item); err != nil {
				t.Fatalf("Send: %v", err)
			}
			sent := fake.Sent()
			if len(sent) != len(tc.urls) {
				t.Fatalf("%d requests, want %d", len(sent), len(tc.urls))
			}
			for i, req := range sent {
				if req.Method != http.MethodPost || req.URL != tc.urls[i] {
					t.Errorf("request %d: %s %s, want POST %s", i, req.Method, req.URL, tc.urls[i])
				}
				if !req.HasHeader("Authorization", "Klaviyo-API-Key "+testKey) || !req.HasHeader("revision", "2026-10-15") ||
					!req.HasHeader("Content-Type", "application/vnd.api+json") || !req.HasHeader("Accept", "application/vnd.api+json") {
					t.Errorf("request %d headers %v", i, req.Header)
				}
			}
		})
	}
}

func TestSettingsReachTheRequest(t *testing.T) {
	t.Parallel()
	client, fake := sendApp(t, accepted, laraveltest.Env(map[string]string{
		"KLAVIYO_PRIVATE_API_KEY": testKey, "KLAVIYO_API_REVISION": "2027-01-15", "KLAVIYO_BASE_URL": "https://klaviyo.example.test/",
	}))
	fake.Respond("klaviyo.example.test/*", httpclienttest.Status(http.StatusAccepted))
	if err := klaviyo.Send(client.Context(), validEvent()); err != nil {
		t.Fatalf("Send: %v", err)
	}
	req := fake.Sent()[0]
	if req.URL != "https://klaviyo.example.test/api/events" || !req.HasHeader("revision", "2027-01-15") {
		t.Errorf("request %s with revision %q", req.URL, req.Header.Get("revision"))
	}
}

func TestSendBody(t *testing.T) {
	t.Parallel()
	client, fake := sendApp(t, accepted)
	client.TravelTo(testNow)
	err := klaviyo.Send(client.Context(), klaviyo.Event{Metric: "Placed Order", Email: piiEmail, UniqueID: "order-1", Properties: map[string]any{"b": 2, "a": "x"}})
	if err != nil {
		t.Fatalf("Send: %v", err)
	}
	want := `{"data":{"attributes":{"metric":{"data":{"attributes":{"name":"Placed Order"},"type":"metric"}},` +
		`"profile":{"data":{"attributes":{"email":"zelda.quux@example.org"},"type":"profile"}},"properties":{"a":"x","b":2},` +
		`"time":"2026-12-03T12:00:00Z","unique_id":"order-1"},"type":"event"}}`
	if got := string(fake.Sent()[0].Body); got != want {
		t.Errorf("body\n got %s\nwant %s", got, want)
	}
}

func TestProfileThenLists(t *testing.T) {
	t.Parallel()
	d := &deliveries{}
	client, fake := sendApp(t, accepted, d.option())
	p := profileWith(func(p *klaviyo.Profile) { p.Lists = []string{"LIST1", "LIST2"} })
	if err := klaviyo.Send(client.Context(), p); err != nil {
		t.Fatalf("Send: %v", err)
	}
	sent := fake.Sent()
	if len(sent) != 3 {
		t.Fatalf("%d requests, want 3", len(sent))
	}
	for i, list := range []string{"LIST1", "LIST2"} {
		req := sent[i+1]
		want := `{"data":[{"id":"` + testProfile + `","type":"profile"}]}`
		if req.URL != "https://a.klaviyo.com/api/lists/"+list+"/relationships/profiles" || string(req.Body) != want {
			t.Errorf("list request %d: %s %s", i, req.URL, req.Body)
		}
		for _, s := range sentinels {
			if strings.Contains(string(req.Body), s) {
				t.Errorf("list request %d holds %q", i, s)
			}
		}
	}
	want := []any{
		klaviyo.Sent{Kind: klaviyo.KindProfile, Ref: "user-7", ProfileID: testProfile},
		klaviyo.Sent{Kind: klaviyo.KindList, Ref: "user-7", ProfileID: testProfile, ListID: "LIST1"},
		klaviyo.Sent{Kind: klaviyo.KindList, Ref: "user-7", ProfileID: testProfile, ListID: "LIST2"},
	}
	if got := d.all(); !slices.Equal(got, want) {
		t.Errorf("events %+v\nwant   %+v", got, want)
	}
}

func TestListAddFails(t *testing.T) {
	t.Parallel()
	d := &deliveries{}
	client, fake := sendApp(t, httpclienttest.NewSequence(imported(http.StatusOK), httpclienttest.Status(http.StatusNoContent),
		klaviyoError(http.StatusNotFound, "not_found", "no list"), httpclienttest.Status(http.StatusNoContent)), d.option())
	err := klaviyo.Send(client.Context(), profileWith(func(p *klaviyo.Profile) { p.Lists = []string{"A", "GONE", "C"} }))
	if api, ok := errors.AsType[*klaviyo.APIError](err); !ok || api.Status != http.StatusNotFound {
		t.Fatalf("Send: %v, want the 404", err)
	}
	fake.AssertSentCount(3)
	sent := eventsOf[klaviyo.Sent](d)
	if len(sent) != 2 || sent[0].Kind != klaviyo.KindProfile || sent[1].ListID != "A" {
		t.Errorf("Sent %+v, want the profile, then list A", sent)
	}
}

func TestCreated(t *testing.T) {
	t.Parallel()
	for status, created := range map[int]bool{http.StatusOK: false, http.StatusCreated: true} {
		d := &deliveries{}
		client, _ := sendApp(t, imported(status), d.option())
		if err := klaviyo.Send(client.Context(), validProfile()); err != nil {
			t.Fatalf("%d: Send: %v", status, err)
		}
		if got := eventsOf[klaviyo.Sent](d); len(got) != 1 || got[0].Created != created || got[0].ProfileID != testProfile {
			t.Errorf("%d: Sent %+v, want Created %v", status, got, created)
		}
	}
}

func TestStatusPerRoute(t *testing.T) {
	t.Parallel()
	const marker = "MARKER-7qv"
	html := func(status int) httpclienttest.Response {
		return httpclienttest.Text("<html>sign in " + marker + "</html>").WithStatus(status)
	}
	listItem := klaviyo.Profile{ID: testProfile, Lists: []string{"Y6nRLr"}}
	tests := []struct {
		name   string
		item   klaviyo.Item
		answer httpclienttest.Answer // for the request under test
		ok     bool
	}{
		{"profile 200", validProfile(), imported(200), true},
		{"profile 201", validProfile(), imported(201), true},
		{"profile 200 HTML", validProfile(), html(200), false},
		{"profile 202", validProfile(), imported(202), false},
		{"profile 204", validProfile(), httpclienttest.Status(204), false},
		{"list 204", listItem, httpclienttest.Status(204), true},
		{"list 200", listItem, html(200), false},
		{"list 201", listItem, httpclienttest.Status(201), false},
		{"list 202", listItem, httpclienttest.Status(202), false},
		{"event 202", validEvent(), httpclienttest.Status(202), true},
		{"event 200 HTML", validEvent(), html(200), false},
		{"event 201", validEvent(), httpclienttest.Status(201), false},
		{"event 204", validEvent(), httpclienttest.Status(204), false},
		{"subscription 202", validSubscription(), httpclienttest.Status(202), true},
		{"subscription 200 HTML", validSubscription(), html(200), false},
		{"subscription 201", validSubscription(), httpclienttest.Status(201), false},
		{"subscription 204", validSubscription(), httpclienttest.Status(204), false},
		{"unsubscription 202", validUnsubscription(), httpclienttest.Status(202), true},
		{"unsubscription 200 HTML", validUnsubscription(), html(200), false},
		{"unsubscription 201", validUnsubscription(), httpclienttest.Status(201), false},
		{"unsubscription 204", validUnsubscription(), httpclienttest.Status(204), false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			d := &deliveries{}
			client, fake := newApp(t, klaviyo.New(), laraveltest.Env(credentials), d.option())
			fake.Respond("a.klaviyo.com/api/lists/*", tc.answer)
			if strings.HasPrefix(tc.name, "list") {
				fake.Respond(apiURL, imported(200))
			} else {
				fake.Respond(apiURL, tc.answer)
			}
			err := klaviyo.Send(client.Context(), tc.item)
			if tc.ok {
				if err != nil {
					t.Fatalf("Send: %v", err)
				}
				return
			}
			if !errors.Is(err, klaviyo.ErrUnexpectedAnswer) || klaviyo.Class(err) != "retry" {
				t.Fatalf("Send: %v (class %s), want ErrUnexpectedAnswer, retry", err, klaviyo.Class(err))
			}
			if !strings.Contains(err.Error(), "(status ") || strings.Contains(err.Error(), marker) || strings.Contains(err.Error(), "html") {
				t.Errorf("error %q, want the status and no text of the body", err)
			}
			wantSent := 0
			if strings.HasPrefix(tc.name, "list") {
				wantSent = 1 // the profile was stored
			}
			if got := eventsOf[klaviyo.Sent](d); len(got) != wantSent {
				t.Errorf("Sent %+v, want %d", got, wantSent)
			}
		})
	}
}

func TestProfileAnswerWithoutID(t *testing.T) {
	t.Parallel()
	for name, answer := range map[string]httpclienttest.Response{
		"no data.id":   httpclienttest.JSON(map[string]any{"data": map[string]any{"type": "profile"}}),
		"empty id":     httpclienttest.JSON(map[string]any{"data": map[string]any{"type": "profile", "id": ""}}),
		"numeric id":   httpclienttest.JSON(map[string]any{"data": map[string]any{"type": "profile", "id": 7}}),
		"empty body":   httpclienttest.Status(http.StatusCreated),
		"invalid JSON": httpclienttest.Text(`{"data":`),
	} {
		client, fake := sendApp(t, answer)
		err := klaviyo.Send(client.Context(), profileWith(func(p *klaviyo.Profile) { p.Lists = []string{"A"} }))
		if !errors.Is(err, klaviyo.ErrUnexpectedAnswer) || !strings.Contains(err.Error(), "(status 20") {
			t.Errorf("%s: Send: %v, want ErrUnexpectedAnswer with the status", name, err)
		}
		fake.AssertSentCount(1)
	}
}

func TestClassification(t *testing.T) {
	t.Parallel()
	tests := []struct {
		status               int
		header               string
		class                string
		throttled, retryable bool
	}{
		{429, "", "throttle", true, true},
		{429, "7", "throttle", true, true},
		{500, "", "retry", false, true},
		{502, "", "retry", false, true},
		{503, "", "retry", false, true},
		{503, "120", "wait", false, true},
		{503, "soon", "retry", false, true},
		{504, "", "retry", false, true},
		{524, "", "retry", false, true},
		{408, "", "retry", false, true},
		{400, "", "permanent", false, false},
		{401, "", "permanent", false, false},
		{403, "", "permanent", false, false},
		{404, "", "permanent", false, false},
		{405, "", "permanent", false, false},
		{409, "", "permanent", false, false},
		{410, "", "permanent", false, false},
		{415, "", "permanent", false, false},
		{307, "", "permanent", false, false},
		{301, "", "permanent", false, false},
	}
	for _, tc := range tests {
		t.Run(fmt.Sprintf("%d %s", tc.status, tc.header), func(t *testing.T) {
			t.Parallel()
			answer := httpclienttest.Status(tc.status)
			if tc.header != "" {
				answer = answer.WithHeader("Retry-After", tc.header)
			}
			client, _ := sendApp(t, answer)
			err := klaviyo.Send(client.Context(), validEvent())
			api, ok := errors.AsType[*klaviyo.APIError](err)
			if !ok || api.Status != tc.status {
				t.Fatalf("Send: %v, want an *APIError with status %d", err, tc.status)
			}
			if api.Throttled() != tc.throttled || api.Retryable() != tc.retryable || klaviyo.Class(err) != tc.class {
				t.Errorf("Throttled %v, Retryable %v, class %s; want %v, %v, %s", api.Throttled(), api.Retryable(), klaviyo.Class(err), tc.throttled, tc.retryable, tc.class)
			}
			if want := fmt.Sprintf("klaviyo: Klaviyo answered %d", tc.status); err.Error() != want {
				t.Errorf("Error() = %q, want %q", err, want)
			}
			if !noStatusCode(err) {
				t.Error("Send's error has a StatusCode method")
			}
		})
	}
}

func TestOtherErrorClasses(t *testing.T) {
	t.Parallel()
	if got := klaviyo.Class(&klaviyo.PartialError{}); got != "permanent" {
		t.Errorf("a partial failure: class %s, want permanent", got)
	}
	if got := klaviyo.Class(errors.New("some other failure")); got != "permanent" {
		t.Errorf("another error: class %s, want permanent", got)
	}
	if got := klaviyo.Class(fmt.Errorf("%w (status 200)", klaviyo.ErrUnexpectedAnswer)); got != "retry" {
		t.Errorf("an unexpected answer: class %s, want retry", got)
	}
}

func TestAPIErrorDecoding(t *testing.T) {
	t.Parallel()
	full := httpclienttest.JSON(map[string]any{"errors": []any{
		map[string]any{
			"id": "e1", "status": 409, "code": "duplicate_profile", "title": "Conflict.", "detail": "A profile already exists.",
			"source": map[string]any{"pointer": "/data/attributes/phone_number"}, "meta": map[string]any{"duplicate_profile_id": "01HDUP"},
		},
		map[string]any{"id": "e2", "code": "invalid", "title": 7, "detail": "Bad page.", "source": map[string]any{"parameter": "page[cursor]"}},
	}}).WithStatus(http.StatusConflict)
	tests := []struct {
		name   string
		answer httpclienttest.Response
		want   []klaviyo.ErrorDetail
	}{
		{"two errors", full, []klaviyo.ErrorDetail{
			{ID: "e1", Code: "duplicate_profile", Title: "Conflict.", Detail: "A profile already exists.", Pointer: "/data/attributes/phone_number", DuplicateProfileID: "01HDUP"},
			{ID: "e2", Code: "invalid", Detail: "Bad page.", Parameter: "page[cursor]"},
		}},
		{"HTML body", httpclienttest.Text("<html>bad gateway</html>").WithStatus(http.StatusBadGateway), nil},
		{"empty body", httpclienttest.Status(http.StatusBadRequest), nil},
		{"errors not a list", httpclienttest.JSON(map[string]any{"errors": "no"}).WithStatus(http.StatusBadRequest), nil},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			client, _ := sendApp(t, tc.answer)
			api, ok := errors.AsType[*klaviyo.APIError](klaviyo.Send(client.Context(), validProfile()))
			if !ok {
				t.Fatal("Send: want an *APIError")
			}
			if !slices.Equal(api.Errors, tc.want) {
				t.Errorf("Errors %+v\nwant   %+v", api.Errors, tc.want)
			}
		})
	}
}

func TestRetryAfter(t *testing.T) {
	t.Parallel()
	date := func(d time.Duration) string { return testNow.Add(d).UTC().Format(http.TimeFormat) }
	tests := []struct {
		name   string
		status int
		header string
		want   time.Duration
	}{
		{"seconds", 429, "7", 7 * time.Second},
		{"HTTP date", 429, date(30 * time.Second), 30 * time.Second},
		{"zero", 429, "0", 0},
		{"negative", 429, "-4", 0},
		{"text", 429, "soon", 0},
		{"above 2^64", 429, "99999999999999999999999", 0},
		{"date in the past", 429, date(-time.Hour), 0},
		{"absent", 429, "", 0},
		{"on 503", 503, "120", 120 * time.Second},
		{"not read on 500", 500, "120", 0},
		{"not read on 400", 400, "120", 0},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			answer := httpclienttest.Status(tc.status)
			if tc.header != "" {
				answer = answer.WithHeader("Retry-After", tc.header)
			}
			client, _ := sendApp(t, answer)
			client.TravelTo(testNow)
			api, ok := errors.AsType[*klaviyo.APIError](klaviyo.Send(client.Context(), validEvent()))
			if !ok || api.RetryAfter != tc.want {
				t.Fatalf("APIError %+v, want RetryAfter %s", api, tc.want)
			}
		})
	}
}

func TestConnectionFailure(t *testing.T) {
	t.Parallel()
	client, _ := sendApp(t, httpclienttest.FailedConnection())
	err := klaviyo.Send(client.Context(), validEvent())
	conn, ok := errors.AsType[*httpclient.ConnectionError](err)
	if !ok || err.Error() != "klaviyo: the request to Klaviyo failed" || klaviyo.Class(err) != "retry" {
		t.Fatalf("Send: %v (class %s), want the package's text, retry, with a *httpclient.ConnectionError", err, klaviyo.Class(err))
	}
	if !strings.Contains(conn.Error(), "a.klaviyo.com/api/events") {
		t.Errorf("the cause %q, want the framework's error with the URL", conn)
	}
	if !noStatusCode(err) {
		t.Error("the error has a StatusCode method")
	}
}

func TestTimeout(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-time.After(5 * time.Second):
		}
		w.WriteHeader(http.StatusAccepted)
	}))
	t.Cleanup(server.Close)
	client := loopbackApp(t, server.URL)
	klaviyo.SetConfig(klaviyo.From(client.Context()), func(cfg *klaviyo.Config) { cfg.Timeout = time.Second })
	err := klaviyo.Send(client.Context(), validEvent())
	conn, ok := errors.AsType[*httpclient.ConnectionError](err)
	if !ok || !conn.Timeout() || err.Error() != "klaviyo: the request to Klaviyo timed out" || klaviyo.Class(err) != "retry" {
		t.Fatalf("Send: %v (class %s), want the timeout text, retry, with a *httpclient.ConnectionError", err, klaviyo.Class(err))
	}
}

func TestRequestThatCannotBeMade(t *testing.T) {
	t.Parallel()
	hook := errors.New("the hook refused " + testKey)
	client := loopbackApp(t, "http://127.0.0.1:1", httpDefaults(func(c *httpclient.Client) *httpclient.Client {
		return c.BeforeSending(func(*http.Request) error { return hook })
	}))
	err := klaviyo.Send(client.Context(), validEvent())
	if !errors.Is(err, hook) || err.Error() != "klaviyo: the request could not be made" || klaviyo.Class(err) != "permanent" {
		t.Fatalf("Send: %v (class %s), want the package's text, permanent, with the hook's error", err, klaviyo.Class(err))
	}
}

func TestPartialFailure(t *testing.T) {
	t.Parallel()
	partial := func(status int, answer httpclienttest.Response) httpclienttest.Response {
		return answer.WithStatus(status).WithHeader("X-Klaviyo-Partial-Failure", "phone_number")
	}
	tests := []struct {
		name      string
		item      klaviyo.Item
		answer    httpclienttest.Response
		profileID string
	}{
		{"profile 200", profileWith(func(p *klaviyo.Profile) { p.Lists = []string{"A"} }), partial(200, imported(200)), testProfile},
		{"profile 201", profileWith(func(p *klaviyo.Profile) { p.Lists = []string{"A"} }), partial(201, imported(201)), testProfile},
		{"event", validEvent(), partial(202, httpclienttest.Status(202)), ""},
		{"subscription", validSubscription(), partial(202, httpclienttest.Status(202)), ""},
		{"unsubscription", validUnsubscription(), partial(202, httpclienttest.Status(202)), ""},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			d := &deliveries{}
			client, fake := sendApp(t, tc.answer, d.option())
			err := klaviyo.Send(client.Context(), tc.item)
			p, ok := errors.AsType[*klaviyo.PartialError](err)
			if !ok || !slices.Equal(p.Fields, []string{"phone_number"}) || p.ProfileID != tc.profileID || klaviyo.Class(err) != "permanent" {
				t.Fatalf("Send: %#v, want a permanent *PartialError with phone_number and profile ID %q", err, tc.profileID)
			}
			if err.Error() != "klaviyo: Klaviyo accepted only part of the request" {
				t.Errorf("Error() = %q", err)
			}
			fake.AssertSentCount(1) // no list add
			if got := d.all(); len(got) != 0 {
				t.Errorf("events %+v, want none", got)
			}
		})
	}
}

func TestErrorTextLeaksNothing(t *testing.T) {
	t.Parallel()
	fields := []string{"detail", "title", "code", "id", "source.pointer", "source.parameter", "meta.duplicate_profile_id", "header"}
	for _, secret := range []string{testKey, piiEmail, piiPhone} {
		for _, field := range fields {
			t.Run(field+" "+secret[:4], func(t *testing.T) {
				t.Parallel()
				e := map[string]any{"status": 400}
				answer := httpclienttest.Status(400)
				switch field {
				case "source.pointer":
					e["source"] = map[string]any{"pointer": secret}
				case "source.parameter":
					e["source"] = map[string]any{"parameter": secret}
				case "meta.duplicate_profile_id":
					e["meta"] = map[string]any{"duplicate_profile_id": secret}
				case "header":
					answer = httpclienttest.Status(202).WithHeader("X-Klaviyo-Partial-Failure", secret)
				default:
					e[field] = secret
				}
				if field != "header" {
					answer = httpclienttest.JSON(map[string]any{"errors": []any{e}}).WithStatus(400)
				}
				client, _ := sendApp(t, answer)
				err := klaviyo.Send(client.Context(), validSubscription())
				if err == nil {
					t.Fatal("Send: nil, want an error")
				}
				for _, s := range sentinels {
					if strings.Contains(err.Error(), s) {
						t.Errorf("Error() = %q holds %q", err, s)
					}
				}
				if field == "meta.duplicate_profile_id" {
					if api, _ := errors.AsType[*klaviyo.APIError](err); api.Errors[0].DuplicateProfileID != secret {
						t.Errorf("DuplicateProfileID %q, want the answer's", api.Errors[0].DuplicateProfileID)
					}
				}
			})
		}
	}
}

func TestApplicationClientDefaultsDoNotApply(t *testing.T) {
	t.Parallel()
	var requests atomic.Int32
	var contentType atomic.Value
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		contentType.Store(r.Header.Get("Content-Type"))
		w.WriteHeader(http.StatusBadRequest)
		w.Write([]byte(`{"errors":[{"code":"invalid","detail":"bad phone"}]}`))
	}))
	t.Cleanup(server.Close)
	client := loopbackApp(t, server.URL, httpDefaults(func(c *httpclient.Client) *httpclient.Client {
		return c.Header("Content-Type", "application/json").Retry(3, time.Millisecond)
	}))
	err := klaviyo.Send(client.Context(), validProfile())
	api, ok := errors.AsType[*klaviyo.APIError](err)
	if !ok || api.Status != http.StatusBadRequest || len(api.Errors) != 1 || api.Errors[0].Code != "invalid" {
		t.Fatalf("Send: %#v, want the 400 decoded from the status error", err)
	}
	if n := requests.Load(); n != 1 {
		t.Errorf("%d requests, want 1", n)
	}
	if got := contentType.Load(); got != "application/vnd.api+json" {
		t.Errorf("Content-Type %q, want application/vnd.api+json", got)
	}
}

func TestRedirectIsNotFollowed(t *testing.T) {
	t.Parallel()
	var second atomic.Int32
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		second.Add(1)
		w.WriteHeader(http.StatusAccepted)
	}))
	t.Cleanup(other.Close)
	first := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, other.URL+"/api/events", http.StatusTemporaryRedirect)
	}))
	t.Cleanup(first.Close)
	err := klaviyo.Send(loopbackApp(t, first.URL).Context(), validEvent())
	api, ok := errors.AsType[*klaviyo.APIError](err)
	if !ok || api.Status != http.StatusTemporaryRedirect || klaviyo.Class(err) != "permanent" {
		t.Fatalf("Send: %v, want a permanent *APIError with status 307", err)
	}
	if n := second.Load(); n != 0 {
		t.Errorf("the redirect target received %d requests, want 0", n)
	}
}

func TestUnreadableRedirect(t *testing.T) {
	t.Parallel()
	const marker = "MARKER-loc9"
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		w.Header().Set("Location", ":"+marker)
		w.WriteHeader(http.StatusTemporaryRedirect)
	}))
	t.Cleanup(server.Close)
	err := klaviyo.Send(loopbackApp(t, server.URL).Context(), validEvent())
	if err == nil || err.Error() != "klaviyo: Klaviyo answered with a redirect that cannot be read" || klaviyo.Class(err) != "permanent" {
		t.Fatalf("Send: %v (class %s), want the fixed text, permanent", err, klaviyo.Class(err))
	}
	if _, ok := errors.AsType[*httpclient.ConnectionError](err); ok || errors.Unwrap(err) != nil {
		t.Errorf("the error %v has a cause", err)
	}
	if strings.Contains(fmt.Sprintf("%+v %#v", err, err), marker) {
		t.Error("the error holds the Location")
	}
	if n := requests.Load(); n != 1 {
		t.Errorf("%d requests, want 1", n)
	}
}

func TestSentFields(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		item klaviyo.Item
		want klaviyo.Sent
	}{
		{"profile", validProfile(), klaviyo.Sent{Kind: klaviyo.KindProfile, Ref: "user-7", ProfileID: testProfile}},
		{"event", eventWith(func(e *klaviyo.Event) { e.UniqueID = "evt-1" }), klaviyo.Sent{Kind: klaviyo.KindEvent, Ref: "order-9", UniqueID: "evt-1"}},
		{"subscription", validSubscription(), klaviyo.Sent{Kind: klaviyo.KindSubscribe, Ref: "consent-1"}},
		{"unsubscription", validUnsubscription(), klaviyo.Sent{Kind: klaviyo.KindUnsubscribe, Ref: "consent-2"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			d := &deliveries{}
			client, _ := sendApp(t, accepted, d.option())
			if err := klaviyo.Send(client.Context(), tc.item); err != nil {
				t.Fatalf("Send: %v", err)
			}
			if got := d.all(); len(got) != 1 || got[0] != tc.want {
				t.Errorf("events %+v, want %+v", got, tc.want)
			}
		})
	}
}

func TestFailingListener(t *testing.T) {
	t.Parallel()
	errListener := errors.New("listener failed")

	t.Run("every item is still sent", func(t *testing.T) {
		t.Parallel()
		d := &deliveries{err: errListener}
		client, fake := sendApp(t, accepted, d.option())
		err := klaviyo.Send(client.Context(), validEvent(), validProfile())
		fake.AssertSentCount(2)
		dispatch, ok := errors.AsType[*klaviyo.DispatchError](err)
		if !ok || !errors.Is(err, errListener) || dispatch.Err == nil || dispatch.Error() != "klaviyo: Klaviyo accepted the item, but a Sent listener failed" {
			t.Fatalf("Send: %v, want a *DispatchError with a fixed text that wraps the listener's error", err)
		}
		if n := len(d.all()); n != 2 {
			t.Errorf("the listener ran %d times, want 2", n)
		}
	})

	t.Run("then a request fails", func(t *testing.T) {
		t.Parallel()
		d := &deliveries{err: errListener}
		client, fake := sendApp(t, httpclienttest.NewSequence(httpclienttest.Status(202), httpclienttest.Status(500)), d.option())
		err := klaviyo.Send(client.Context(), validEvent(), validEvent(), validEvent())
		fake.AssertSentCount(2)
		_, isDispatch := errors.AsType[*klaviyo.DispatchError](err)
		api, isAPI := errors.AsType[*klaviyo.APIError](err)
		if !isDispatch || !isAPI || api.Status != 500 {
			t.Fatalf("Send: %v, want both the 500 and a *DispatchError", err)
		}
	})
}

func TestDispatchErrorPrintsNoListenerText(t *testing.T) {
	t.Parallel()
	d := &deliveries{err: fmt.Errorf("could not record %s", piiEmail)}
	client, _ := sendApp(t, accepted, d.option())
	err := klaviyo.Send(client.Context(), validEvent())
	if err == nil || strings.Contains(err.Error(), piiEmail) || !strings.Contains(fmt.Sprint(errors.Unwrap(err)), piiEmail) {
		t.Errorf("Send: %v, want the fixed text, with the listener's error inside", err)
	}
}

// A type of another package that embeds an item has its methods, but it is not an item.
func TestEmbeddingTypeIsRefused(t *testing.T) {
	t.Parallel()
	type profile struct{ klaviyo.Profile }
	type event struct{ klaviyo.Event }
	type subscription struct{ klaviyo.Subscription }
	type unsubscription struct{ klaviyo.Unsubscription }
	items := []klaviyo.Item{profile{validProfile()}, event{validEvent()}, subscription{validSubscription()}, unsubscription{validUnsubscription()}}
	client, requests := sendApp(t, accepted)
	for _, item := range items {
		for name, call := range map[string]func(context.Context, ...klaviyo.Item) error{"Send": klaviyo.Send, "Queue": klaviyo.Queue} {
			itemErr, ok := errors.AsType[*klaviyo.ItemError](call(client.Context(), validEvent(), item))
			if !ok || itemErr.Index != 1 || itemErr.Kind != "" || !strings.Contains(itemErr.Reason, "not a Profile, Event, Subscription or Unsubscription") {
				t.Errorf("%s of a %T: %v, want an *ItemError for item 1", name, item, itemErr)
			}
		}
	}
	requests.AssertNothingSent()
}

// TestSendInsideTransaction pins the documented limit: Sent listeners wait for the commit, so a
// listener's error cannot reach Send's caller.
func TestSendInsideTransaction(t *testing.T) {
	t.Parallel()
	d := &deliveries{err: errors.New("listener failed")}
	client, fake := databaseApp(t, klaviyo.New(), d.option())
	fake.Respond(apiURL, accepted)
	var inside error
	err := db.Transaction(client.Context(), func(ctx context.Context) error {
		inside = klaviyo.Send(ctx, validEvent())
		if n := len(d.all()); n != 0 {
			t.Errorf("the listener ran %d times before the commit", n)
		}
		return nil
	})
	if inside != nil || err != nil {
		t.Errorf("Send inside the transaction: %v, Transaction: %v, want nil and nil", inside, err)
	}
	if n := len(d.all()); n != 1 {
		t.Errorf("the listener ran %d times after the commit, want 1", n)
	}
}

func TestEarlierItemsStaySent(t *testing.T) {
	t.Parallel()
	d := &deliveries{}
	client, fake := sendApp(t, httpclienttest.NewSequence(httpclienttest.Status(202), klaviyoError(400, "invalid", "bad")), d.option())
	err := klaviyo.Send(client.Context(), validEvent(), validSubscription(), validUnsubscription())
	if api, ok := errors.AsType[*klaviyo.APIError](err); !ok || api.Status != 400 {
		t.Fatalf("Send: %v, want the 400", err)
	}
	fake.AssertSentCount(2)
	if got := eventsOf[klaviyo.Sent](d); len(got) != 1 || got[0].Kind != klaviyo.KindEvent {
		t.Errorf("Sent %+v, want one, for the event", got)
	}
}

func TestNoKeySendsNothing(t *testing.T) {
	t.Parallel()
	client, fake := newApp(t, klaviyo.New())
	for _, item := range []klaviyo.Item{validProfile(), validEvent(), validSubscription(), validUnsubscription()} {
		if err := klaviyo.Send(client.Context(), item); err != nil {
			t.Errorf("Send(%T): %v, want nil", item, err)
		}
	}
	if _, err := klaviyo.Prepare(client.Context(), klaviyo.Profile{}); err == nil {
		t.Error("an invalid item passes")
	}
	if err := klaviyo.Send(client.Context(), klaviyo.Profile{}); err == nil {
		t.Error("Send of an invalid item without a key: nil, want the *ItemError")
	}
	fake.AssertNothingSent()
}

func TestKillSwitch(t *testing.T) {
	t.Parallel()
	apps := map[string]func(t *testing.T) (*laraveltest.Client, *httpclienttest.Fake){
		"KLAVIYO_ENABLED=false": func(t *testing.T) (*laraveltest.Client, *httpclienttest.Fake) {
			return newApp(t, klaviyo.New(), laraveltest.Env(map[string]string{"KLAVIYO_PRIVATE_API_KEY": testKey, "KLAVIYO_ENABLED": "false"}))
		},
		"switched on later": func(t *testing.T) (*laraveltest.Client, *httpclienttest.Fake) {
			client, fake := newApp(t, klaviyo.New(), laraveltest.Env(credentials))
			klaviyo.SetConfig(klaviyo.From(client.Context()), func(cfg *klaviyo.Config) { cfg.Enabled = false })
			return client, fake
		},
	}
	for name, app := range apps {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			client, fake := app(t)
			ctx := client.Context()
			if err := klaviyo.Send(ctx, validProfile(), validEvent()); err != nil {
				t.Errorf("Send of a profile and an event: %v, want nil", err)
			}
			if err := klaviyo.Send(ctx, validSubscription()); !errors.Is(err, klaviyo.ErrDisabled) {
				t.Errorf("Send of a subscription: %v, want ErrDisabled", err)
			}
			if err := klaviyo.Send(ctx, validUnsubscription()); !errors.Is(err, klaviyo.ErrDisabled) {
				t.Errorf("Send of an unsubscription: %v, want ErrDisabled", err)
			}
			if err := klaviyo.Send(ctx, validProfile(), validUnsubscription()); !errors.Is(err, klaviyo.ErrDisabled) {
				t.Errorf("Send of a profile and an unsubscription: %v, want ErrDisabled", err)
			}
			if err := klaviyo.Send(ctx, klaviyo.Event{}); err == nil {
				t.Error("Send of an invalid event: nil, want the *ItemError")
			}
			fake.AssertNothingSent()
		})
	}
}

func TestInvalidItemSendsNothing(t *testing.T) {
	t.Parallel()
	client, fake := sendApp(t, accepted)
	err := klaviyo.Send(client.Context(), validProfile(), klaviyo.Subscription{Email: piiEmail})
	if itemErr, ok := errors.AsType[*klaviyo.ItemError](err); !ok || itemErr.Index != 1 {
		t.Fatalf("Send: %v, want an *ItemError for item 1", err)
	}
	fake.AssertNothingSent()
}

func TestFirstRespondWins(t *testing.T) {
	t.Parallel()
	client, fake := sendApp(t, httpclienttest.Status(202))
	fake.Respond(apiURL, httpclienttest.Status(500))
	if err := klaviyo.Send(client.Context(), validEvent()); err != nil {
		t.Fatalf("Send: %v, want the first answer", err)
	}
}

func TestSendErrorsHaveNoStatusCode(t *testing.T) {
	t.Parallel()
	for _, answer := range []httpclienttest.Response{
		httpclienttest.Status(429).WithHeader("Retry-After", "20"),
		httpclienttest.Status(503).WithHeader("Retry-After", "120"),
	} {
		client, _ := sendApp(t, answer)
		if err := klaviyo.Send(client.Context(), validEvent()); err == nil || !noStatusCode(err) {
			t.Errorf("Send: %v, want an error without a StatusCode method", err)
		}
	}
}
