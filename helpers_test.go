package klaviyo_test

import (
	"context"
	"sync"
	"testing"
	"time"

	laravel "go.laravel.com"
	"go.laravel.com/db"
	"go.laravel.com/db/sqlite"
	"go.laravel.com/httpclient"
	"go.laravel.com/httpclienttest"
	"go.laravel.com/laraveltest"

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
