package klaviyo_test

import (
	"testing"
	"time"

	laravel "go.laravel.com"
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
