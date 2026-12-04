package klaviyotest_test

import (
	"net/url"
	"testing"

	"go.laravel.com/laraveltest"

	klaviyo "github.com/f4llenz/laravel-klaviyo-go"
	"github.com/f4llenz/laravel-klaviyo-go/klaviyotest"
)

// A test of a sign-up route that queues a subscription and a profile.
func ExampleNew() {
	_ = func(t *testing.T, client *laraveltest.Client) {
		fake := klaviyotest.New(t, client)

		form := url.Values{"email": {"zelda@example.org"}, "news": {"on"}}
		client.Post("/signup", form).AssertRedirect("/thanks")

		fake.AssertQueued(func(s klaviyo.Subscription) bool {
			return s.Email == "zelda@example.org" && s.EmailMarketing.Given && !s.SMSMarketing.Given
		}).AssertSent[klaviyo.Profile]().AssertCount(2)
		fake.AssertNotSent[klaviyo.Unsubscription]()
		for _, p := range fake.Sent[klaviyo.Profile]() {
			t.Log(p.Ref, p.Lists)
		}
	}
	_ = (*klaviyotest.Fake).Items
	_ = (*klaviyotest.Fake).AssertNothingSent
}
