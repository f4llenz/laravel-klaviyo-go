package klaviyo_test

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"math"
	"strings"
	"testing"
	"time"

	klaviyo "github.com/f4llenz/laravel-klaviyo-go"
)

// prepCtx returns the context of an application whose clock is frozen at testNow.
func prepCtx(t *testing.T) context.Context {
	t.Helper()
	client, _ := newApp(t, klaviyo.New())
	client.TravelTo(testNow)
	return client.Context()
}

// prepareOne prepares one item and returns it.
func prepareOne(t *testing.T, ctx context.Context, item klaviyo.Item) klaviyo.Prepared {
	t.Helper()
	ps, err := klaviyo.Prepare(ctx, item)
	if err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	return ps[0]
}

var eventTime = time.Date(2026, time.December, 3, 10, 0, 0, 0, time.UTC)

func TestGoldenBodies(t *testing.T) {
	t.Parallel()
	consentAt := time.Date(2025, time.May, 1, 8, 0, 0, 0, time.UTC)
	tests := []struct {
		name string
		item klaviyo.Item
		want string
	}{
		{
			name: "full profile",
			item: klaviyo.Profile{
				Ref: "user-7", ID: testProfile, Email: piiEmail, Phone: piiPhone, ExternalID: "ext-7",
				FirstName: piiFirst, LastName: "Fitzgerald", Organization: "Acme", Title: "Buyer",
				Image: "https://img.example/a.png", Locale: "en-GB",
				Location: klaviyo.Location{
					Address1: "1 Main St", Address2: "Flat 2", City: "London", Region: "England", Country: "GB",
					Zip: "N1 1AA", Timezone: "Europe/London", IP: "203.0.113.7",
				},
				Properties: map[string]any{"plan": "pro", "seats": 3},
				Lists:      []string{"Y6nRLr"},
			},
			want: `{"data":{"attributes":{"email":"zelda.quux@example.org","external_id":"ext-7","first_name":"Zelda~Quux",` +
				`"image":"https://img.example/a.png","last_name":"Fitzgerald","locale":"en-GB",` +
				`"location":{"address1":"1 Main St","address2":"Flat 2","city":"London","country":"GB","ip":"203.0.113.7",` +
				`"region":"England","timezone":"Europe/London","zip":"N1 1AA"},"organization":"Acme",` +
				`"phone_number":"+447700900123","properties":{"plan":"pro","seats":3},"title":"Buyer"},` +
				`"id":"01HZX0PROFILE0000000000000","type":"profile"}}`,
		},
		{
			name: "minimal profile",
			item: klaviyo.Profile{Email: piiEmail},
			want: `{"data":{"attributes":{"email":"zelda.quux@example.org"},"type":"profile"}}`,
		},
		{
			name: "profile with an ID alone and a list",
			item: klaviyo.Profile{ID: testProfile, Lists: []string{"Y6nRLr"}},
			want: `{"data":{"attributes":{},"id":"01HZX0PROFILE0000000000000","type":"profile"}}`,
		},
		{
			name: "profile that clears a property",
			item: klaviyo.Profile{ExternalID: "ext-7", Properties: map[string]any{"plan": nil, "seats": 0}},
			want: `{"data":{"attributes":{"external_id":"ext-7","properties":{"plan":null,"seats":0}},"type":"profile"}}`,
		},
		{
			name: "profile with empty properties and a location field",
			item: klaviyo.Profile{Email: piiEmail, Properties: map[string]any{}, Location: klaviyo.Location{City: "Leeds"}},
			want: `{"data":{"attributes":{"email":"zelda.quux@example.org","location":{"city":"Leeds"}},"type":"profile"}}`,
		},
		{
			name: "full event",
			item: klaviyo.Event{
				Ref: "order-9", Metric: "Placed Order", ProfileID: testProfile, Email: piiEmail, Phone: piiPhone, ExternalID: "ext-7",
				Properties: map[string]any{"order_id": "A-1", "items": []any{"tea", 2}}, Time: eventTime,
				Value: 12.5, Currency: "USD", UniqueID: "evt-1", Backfill: true,
			},
			want: `{"data":{"attributes":{"backfill":true,"metric":{"data":{"attributes":{"name":"Placed Order"},"type":"metric"}},` +
				`"profile":{"data":{"attributes":{"email":"zelda.quux@example.org","external_id":"ext-7","phone_number":"+447700900123"},` +
				`"id":"01HZX0PROFILE0000000000000","type":"profile"}},"properties":{"items":["tea",2],"order_id":"A-1"},` +
				`"time":"2026-12-03T10:00:00Z","unique_id":"evt-1","value":12.5,"value_currency":"USD"},"type":"event"}}`,
		},
		{
			name: "event with no properties",
			item: klaviyo.Event{Metric: "Viewed", Email: piiEmail, Time: eventTime, UniqueID: "evt-2"},
			want: `{"data":{"attributes":{"metric":{"data":{"attributes":{"name":"Viewed"},"type":"metric"}},` +
				`"profile":{"data":{"attributes":{"email":"zelda.quux@example.org"},"type":"profile"}},"properties":{},` +
				`"time":"2026-12-03T10:00:00Z","unique_id":"evt-2"},"type":"event"}}`,
		},
		{
			name: "event for a profile ID alone",
			item: klaviyo.Event{Metric: "Viewed", ProfileID: testProfile, Time: eventTime, UniqueID: "evt-3"},
			want: `{"data":{"attributes":{"metric":{"data":{"attributes":{"name":"Viewed"},"type":"metric"}},` +
				`"profile":{"data":{"attributes":{},"id":"01HZX0PROFILE0000000000000","type":"profile"}},"properties":{},` +
				`"time":"2026-12-03T10:00:00Z","unique_id":"evt-3"},"type":"event"}}`,
		},
		{
			name: "event with a zero value and a currency",
			item: klaviyo.Event{Metric: "Refund", ExternalID: "ext-7", Time: eventTime, UniqueID: "evt-4", Currency: "EUR"},
			want: `{"data":{"attributes":{"metric":{"data":{"attributes":{"name":"Refund"},"type":"metric"}},` +
				`"profile":{"data":{"attributes":{"external_id":"ext-7"},"type":"profile"}},"properties":{},` +
				`"time":"2026-12-03T10:00:00Z","unique_id":"evt-4","value":0,"value_currency":"EUR"},"type":"event"}}`,
		},
		{
			name: "event with a value and no currency, time in another zone",
			item: klaviyo.Event{Metric: "Tip", ExternalID: "ext-7", Time: eventTime.In(time.FixedZone("X", 3600)), UniqueID: "evt-5", Value: 3},
			want: `{"data":{"attributes":{"metric":{"data":{"attributes":{"name":"Tip"},"type":"metric"}},` +
				`"profile":{"data":{"attributes":{"external_id":"ext-7"},"type":"profile"}},"properties":{},` +
				`"time":"2026-12-03T10:00:00Z","unique_id":"evt-5","value":3},"type":"event"}}`,
		},
		{
			name: "subscription to email marketing",
			item: klaviyo.Subscription{Email: piiEmail, EmailMarketing: klaviyo.Consent{Given: true}},
			want: `{"data":{"attributes":{"profiles":{"data":[{"attributes":{"email":"zelda.quux@example.org",` +
				`"subscriptions":{"email":{"marketing":{"consent":"SUBSCRIBED"}}}},"type":"profile"}]}},` +
				`"type":"profile-subscription-bulk-create-job"}}`,
		},
		{
			name: "subscription to SMS marketing",
			item: klaviyo.Subscription{Phone: piiPhone, SMSMarketing: klaviyo.Consent{Given: true}},
			want: `{"data":{"attributes":{"profiles":{"data":[{"attributes":{"phone_number":"+447700900123",` +
				`"subscriptions":{"sms":{"marketing":{"consent":"SUBSCRIBED"}}}},"type":"profile"}]}},` +
				`"type":"profile-subscription-bulk-create-job"}}`,
		},
		{
			name: "subscription to SMS transactional",
			item: klaviyo.Subscription{Phone: piiPhone, SMSTransactional: klaviyo.Consent{Given: true}},
			want: `{"data":{"attributes":{"profiles":{"data":[{"attributes":{"phone_number":"+447700900123",` +
				`"subscriptions":{"sms":{"transactional":{"consent":"SUBSCRIBED"}}}},"type":"profile"}]}},` +
				`"type":"profile-subscription-bulk-create-job"}}`,
		},
		{
			name: "subscription to three channels with a list and a source",
			item: klaviyo.Subscription{
				ProfileID: testProfile, Email: piiEmail, Phone: piiPhone, ListID: "Y6nRLr", Source: "checkout",
				EmailMarketing: klaviyo.Consent{Given: true}, SMSMarketing: klaviyo.Consent{Given: true}, SMSTransactional: klaviyo.Consent{Given: true},
			},
			want: `{"data":{"attributes":{"custom_source":"checkout","profiles":{"data":[{"attributes":{"email":"zelda.quux@example.org",` +
				`"phone_number":"+447700900123","subscriptions":{"email":{"marketing":{"consent":"SUBSCRIBED"}},` +
				`"sms":{"marketing":{"consent":"SUBSCRIBED"},"transactional":{"consent":"SUBSCRIBED"}}}},` +
				`"id":"01HZX0PROFILE0000000000000","type":"profile"}]}},` +
				`"relationships":{"list":{"data":{"id":"Y6nRLr","type":"list"}}},"type":"profile-subscription-bulk-create-job"}}`,
		},
		{
			name: "historical subscription to two channels",
			item: klaviyo.Subscription{
				Email: piiEmail, Phone: piiPhone,
				EmailMarketing: klaviyo.Consent{Given: true, At: consentAt}, SMSMarketing: klaviyo.Consent{Given: true, At: consentAt.Add(time.Hour)},
			},
			want: `{"data":{"attributes":{"historical_import":true,"profiles":{"data":[{"attributes":{"email":"zelda.quux@example.org",` +
				`"phone_number":"+447700900123","subscriptions":{"email":{"marketing":{"consent":"SUBSCRIBED","consented_at":"2025-05-01T08:00:00Z"}},` +
				`"sms":{"marketing":{"consent":"SUBSCRIBED","consented_at":"2025-05-01T09:00:00Z"}}}},"type":"profile"}]}},` +
				`"type":"profile-subscription-bulk-create-job"}}`,
		},
		{
			name: "historical SMS transactional subscription",
			item: klaviyo.Subscription{Phone: piiPhone, SMSTransactional: klaviyo.Consent{Given: true, At: consentAt}},
			want: `{"data":{"attributes":{"historical_import":true,"profiles":{"data":[{"attributes":{"phone_number":"+447700900123",` +
				`"subscriptions":{"sms":{"transactional":{"consent":"SUBSCRIBED","consented_at":"2025-05-01T08:00:00Z"}}}},"type":"profile"}]}},` +
				`"type":"profile-subscription-bulk-create-job"}}`,
		},
		{
			name: "subscription with a date of birth and a source",
			item: klaviyo.Subscription{Phone: piiPhone, SMSMarketing: klaviyo.Consent{Given: true}, DateOfBirth: "1990-01-31", Source: "kiosk"},
			want: `{"data":{"attributes":{"custom_source":"kiosk","profiles":{"data":[{"attributes":{"age_gated_date_of_birth":"1990-01-31",` +
				`"phone_number":"+447700900123","subscriptions":{"sms":{"marketing":{"consent":"SUBSCRIBED"}}}},"type":"profile"}]}},` +
				`"type":"profile-subscription-bulk-create-job"}}`,
		},
		{
			name: "email subscription that carries a phone",
			item: klaviyo.Subscription{Email: piiEmail, Phone: piiPhone, EmailMarketing: klaviyo.Consent{Given: true}},
			want: `{"data":{"attributes":{"profiles":{"data":[{"attributes":{"email":"zelda.quux@example.org","phone_number":"+447700900123",` +
				`"subscriptions":{"email":{"marketing":{"consent":"SUBSCRIBED"}}}},"type":"profile"}]}},` +
				`"type":"profile-subscription-bulk-create-job"}}`,
		},
		{
			name: "unsubscription from email marketing",
			item: klaviyo.Unsubscription{Email: piiEmail, EmailMarketing: true},
			want: `{"data":{"attributes":{"profiles":{"data":[{"attributes":{"email":"zelda.quux@example.org",` +
				`"subscriptions":{"email":{"marketing":{"consent":"UNSUBSCRIBED"}}}},"type":"profile"}]}},` +
				`"type":"profile-subscription-bulk-delete-job"}}`,
		},
		{
			name: "unsubscription from SMS marketing",
			item: klaviyo.Unsubscription{Phone: piiPhone, SMSMarketing: true},
			want: `{"data":{"attributes":{"profiles":{"data":[{"attributes":{"phone_number":"+447700900123",` +
				`"subscriptions":{"sms":{"marketing":{"consent":"UNSUBSCRIBED"}}}},"type":"profile"}]}},` +
				`"type":"profile-subscription-bulk-delete-job"}}`,
		},
		{
			name: "unsubscription from SMS transactional",
			item: klaviyo.Unsubscription{Phone: piiPhone, SMSTransactional: true},
			want: `{"data":{"attributes":{"profiles":{"data":[{"attributes":{"phone_number":"+447700900123",` +
				`"subscriptions":{"sms":{"transactional":{"consent":"UNSUBSCRIBED"}}}},"type":"profile"}]}},` +
				`"type":"profile-subscription-bulk-delete-job"}}`,
		},
		{
			name: "unsubscription from three channels",
			item: klaviyo.Unsubscription{Email: piiEmail, Phone: piiPhone, EmailMarketing: true, SMSMarketing: true, SMSTransactional: true},
			want: `{"data":{"attributes":{"profiles":{"data":[{"attributes":{"email":"zelda.quux@example.org","phone_number":"+447700900123",` +
				`"subscriptions":{"email":{"marketing":{"consent":"UNSUBSCRIBED"}},"sms":{"marketing":{"consent":"UNSUBSCRIBED"},` +
				`"transactional":{"consent":"UNSUBSCRIBED"}}}},"type":"profile"}]}},"type":"profile-subscription-bulk-delete-job"}}`,
		},
		{
			name: "unsubscription with a profile ID and a phone",
			item: klaviyo.Unsubscription{ProfileID: testProfile, Phone: piiPhone, SMSMarketing: true},
			want: `{"data":{"attributes":{"profiles":{"data":[{"attributes":{"phone_number":"+447700900123",` +
				`"subscriptions":{"sms":{"marketing":{"consent":"UNSUBSCRIBED"}}}},"id":"01HZX0PROFILE0000000000000","type":"profile"}]}},` +
				`"type":"profile-subscription-bulk-delete-job"}}`,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := prepCtx(t)
			for range 50 {
				if got := prepareOne(t, ctx, tc.item).Body; got != tc.want {
					t.Fatalf("body\n got %s\nwant %s", got, tc.want)
				}
			}
			if _, ok := tc.item.(klaviyo.Unsubscription); ok && strings.Contains(tc.want, "relationships") {
				t.Error("an unsubscription body has relationships")
			}
		})
	}
}

func TestListBody(t *testing.T) {
	t.Parallel()
	want := `{"data":[{"id":"01HZX0PROFILE0000000000000","type":"profile"}]}`
	if got := klaviyo.ListBody(testProfile); got != want {
		t.Errorf("list body = %s, want %s", got, want)
	}
}

func TestEventGetsUniqueIDAndTime(t *testing.T) {
	t.Parallel()
	ctx := prepCtx(t)
	e := validEvent()
	first := prepareOne(t, ctx, e).Item.(klaviyo.Event)
	second := prepareOne(t, ctx, e).Item.(klaviyo.Event)
	if len(first.UniqueID) != 26 || first.UniqueID == second.UniqueID {
		t.Errorf("unique IDs %q and %q, want two of 26 characters", first.UniqueID, second.UniqueID)
	}
	if !first.Time.Equal(testNow) {
		t.Errorf("Time = %v, want the call's time %v", first.Time, testNow)
	}
	e.UniqueID, e.Time = "mine", eventTime
	got := prepareOne(t, ctx, e).Item.(klaviyo.Event)
	if got.UniqueID != "mine" || !got.Time.Equal(eventTime) {
		t.Errorf("UniqueID %q, Time %v, want the caller's", got.UniqueID, got.Time)
	}
}

// refused is the rule an *ItemError names; "" when the item passes.
func refused(t *testing.T, ctx context.Context, items ...klaviyo.Item) (string, *klaviyo.ItemError) {
	t.Helper()
	_, err := klaviyo.Prepare(ctx, items...)
	if err == nil {
		return "", nil
	}
	var itemErr *klaviyo.ItemError
	if !errors.As(err, &itemErr) {
		t.Fatalf("Prepare: %v, want an *ItemError", err)
	}
	for _, s := range sentinels {
		if strings.Contains(err.Error(), s) {
			t.Errorf("error %q holds %q", err, s)
		}
	}
	return itemErr.Reason, itemErr
}

type validationRow struct {
	name string
	item klaviyo.Item
	want string // a part of the reason; "" when the item passes
}

func runValidation(t *testing.T, rows []validationRow) {
	t.Helper()
	for _, tc := range rows {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, _ := refused(t, prepCtx(t), tc.item)
			switch {
			case tc.want == "" && got != "":
				t.Fatalf("refused: %s, want it to pass", got)
			case tc.want != "" && !strings.Contains(got, tc.want):
				t.Fatalf("reason %q, want one containing %q", got, tc.want)
			}
		})
	}
}

func profileWith(change func(p *klaviyo.Profile)) klaviyo.Profile {
	p := validProfile()
	change(&p)
	return p
}

func eventWith(change func(e *klaviyo.Event)) klaviyo.Event {
	e := validEvent()
	change(&e)
	return e
}

func subscriptionWith(change func(s *klaviyo.Subscription)) klaviyo.Subscription {
	s := validSubscription()
	change(&s)
	return s
}

func unsubscriptionWith(change func(u *klaviyo.Unsubscription)) klaviyo.Unsubscription {
	u := validUnsubscription()
	change(&u)
	return u
}

// emailOf returns an address of n characters.
func emailOf(n int) string {
	const domain = "@example.org"
	return strings.Repeat("z", n-len(domain)) + domain
}

func TestValidation(t *testing.T) {
	t.Parallel()
	runValidation(t, []validationRow{
		{"profile", validProfile(), ""},
		{"ref of 255 bytes", profileWith(func(p *klaviyo.Profile) { p.Ref = strings.Repeat("r", 255) }), ""},
		{"ref of 256 bytes", profileWith(func(p *klaviyo.Profile) { p.Ref = strings.Repeat("r", 256) }), "the Ref is longer than 255 bytes"},
		{"ref of 128 two-byte characters", profileWith(func(p *klaviyo.Profile) { p.Ref = strings.Repeat("é", 128) }), "Ref"},
		{"event ref of 256 bytes", eventWith(func(e *klaviyo.Event) { e.Ref = strings.Repeat("r", 256) }), "Ref"},
		{"subscription ref of 256 bytes", subscriptionWith(func(s *klaviyo.Subscription) { s.Ref = strings.Repeat("r", 256) }), "Ref"},
		{"unsubscription ref of 256 bytes", unsubscriptionWith(func(u *klaviyo.Unsubscription) { u.Ref = strings.Repeat("r", 256) }), "Ref"},

		{"profile without identifier", klaviyo.Profile{FirstName: piiFirst}, "it has no profile identifier"},
		{"profile with an ID alone", klaviyo.Profile{ID: testProfile}, ""},
		{"profile with an external ID alone", klaviyo.Profile{ExternalID: "ext-7"}, ""},
		{"profile with a phone alone", klaviyo.Profile{Phone: piiPhone}, ""},
		{"event without identifier", eventWith(func(e *klaviyo.Event) { e.Email = "" }), "it has no profile identifier"},
		{"event with an external ID alone", eventWith(func(e *klaviyo.Event) { e.Email, e.ExternalID = "", "ext-7" }), ""},
		{"event with a profile ID alone", eventWith(func(e *klaviyo.Event) { e.Email, e.ProfileID = "", testProfile }), ""},
		{"subscription with an external ID alone", klaviyo.Subscription{SMSMarketing: klaviyo.Consent{Given: true}}, "it has no profile identifier"},

		{"email of 99 characters", profileWith(func(p *klaviyo.Profile) { p.Email = emailOf(99) }), ""},
		{"email of 100 characters", profileWith(func(p *klaviyo.Profile) { p.Email = emailOf(100) }), "the email isn't an address shorter than 100 characters"},
		{"email with a trailing space", profileWith(func(p *klaviyo.Profile) { p.Email = "Zelda@Example.org " }), "email"},
		{"email with a line end", profileWith(func(p *klaviyo.Profile) { p.Email = "zelda@example.org\n" }), "email"},
		{"email without @", profileWith(func(p *klaviyo.Profile) { p.Email = "zelda.example.org" }), "email"},
		{"email with two @", profileWith(func(p *klaviyo.Profile) { p.Email = "zelda@quux@example.org" }), "email"},
		{"email in capitals", profileWith(func(p *klaviyo.Profile) { p.Email = "Zelda@Example.org" }), ""},

		{"phone with spaces", profileWith(func(p *klaviyo.Profile) { p.Phone = "+44 7700 900123" }), "the phone number isn't in E.164 form"},
		{"phone national", profileWith(func(p *klaviyo.Profile) { p.Phone = "07700 900123" }), "E.164"},
		{"phone with a leading zero", profileWith(func(p *klaviyo.Profile) { p.Phone = "+0123456789" }), "E.164"},
		{"phone too short", profileWith(func(p *klaviyo.Profile) { p.Phone = "+123456" }), "E.164"},
		{"phone of 7 digits", profileWith(func(p *klaviyo.Profile) { p.Phone = "+1234567" }), ""},
		{"phone of 15 digits", profileWith(func(p *klaviyo.Profile) { p.Phone = "+123456789012345" }), ""},
		{"phone of 16 digits", profileWith(func(p *klaviyo.Profile) { p.Phone = "+1234567890123456" }), "E.164"},
		{"phone with a trailing space", eventWith(func(e *klaviyo.Event) { e.Phone = piiPhone + " " }), "E.164"},

		{"list ID", profileWith(func(p *klaviyo.Profile) { p.Lists = []string{"Y6nRLr", "Xk2"} }), ""},
		{"list ID empty", profileWith(func(p *klaviyo.Profile) { p.Lists = []string{"Y6nRLr", ""} }), "a list ID is empty"},
		{"list ID with a slash", profileWith(func(p *klaviyo.Profile) { p.Lists = []string{"a/b"} }), "list ID"},
		{"list ID with a question mark", profileWith(func(p *klaviyo.Profile) { p.Lists = []string{"a?b"} }), "list ID"},
		{"list ID with a hash", profileWith(func(p *klaviyo.Profile) { p.Lists = []string{"a#b"} }), "list ID"},
		{"list ID with a space", profileWith(func(p *klaviyo.Profile) { p.Lists = []string{"a b"} }), "list ID"},
		{"list ID .", profileWith(func(p *klaviyo.Profile) { p.Lists = []string{"."} }), "list ID"},
		{"list ID ..", profileWith(func(p *klaviyo.Profile) { p.Lists = []string{".."} }), "list ID"},
		{"list ID with dots", profileWith(func(p *klaviyo.Profile) { p.Lists = []string{"...", ".a"} }), ""},
		{"subscription list ID ..", subscriptionWith(func(s *klaviyo.Subscription) { s.ListID = ".." }), "list ID"},
		{"subscription list ID", subscriptionWith(func(s *klaviyo.Subscription) { s.ListID = "Y6nRLr" }), ""},
		{"subscription list ID with a slash", subscriptionWith(func(s *klaviyo.Subscription) { s.ListID = "../x" }), "list ID"},

		{"metric empty", eventWith(func(e *klaviyo.Event) { e.Metric = "" }), "the metric name is empty"},
		{"metric of 127 characters", eventWith(func(e *klaviyo.Event) { e.Metric = strings.Repeat("é", 127) }), ""},
		{"metric of 128 characters", eventWith(func(e *klaviyo.Event) { e.Metric = strings.Repeat("m", 128) }), "metric"},

		{"time 1990-01-01", eventWith(func(e *klaviyo.Event) { e.Time = time.Date(1990, 1, 1, 0, 0, 0, 0, time.UTC) }), ""},
		{"time the day before 1990", eventWith(func(e *klaviyo.Event) { e.Time = time.Date(1989, 12, 31, 0, 0, 0, 0, time.UTC) }), "the time is before 1990 or more than a year ahead"},
		{"time 1985", eventWith(func(e *klaviyo.Event) { e.Time = time.Date(1985, 6, 1, 0, 0, 0, 0, time.UTC) }), "1990"},
		{"time a year ahead", eventWith(func(e *klaviyo.Event) { e.Time = testNow.AddDate(1, 0, 0) }), ""},
		{"time a year and a day ahead", eventWith(func(e *klaviyo.Event) { e.Time = testNow.AddDate(1, 0, 1) }), "a year ahead"},

		{"unique ID of 255 characters", eventWith(func(e *klaviyo.Event) { e.UniqueID = strings.Repeat("é", 255) }), ""},
		{"unique ID of 256 characters", eventWith(func(e *klaviyo.Event) { e.UniqueID = strings.Repeat("u", 256) }), "the unique ID isn't 1 to 255 characters"},

		{"currency", eventWith(func(e *klaviyo.Event) { e.Currency = "USD" }), ""},
		{"currency in lower case", eventWith(func(e *klaviyo.Event) { e.Currency = "gbp" }), ""},
		{"currency of two letters", eventWith(func(e *klaviyo.Event) { e.Currency = "US" }), "the currency isn't three letters"},
		{"currency with a sign", eventWith(func(e *klaviyo.Event) { e.Currency = "U$D" }), "currency"},
		{"currency of four letters", eventWith(func(e *klaviyo.Event) { e.Currency = "USDT" }), "currency"},

		{"value not finite", eventWith(func(e *klaviyo.Event) { e.Value = math.Inf(1) }), "it doesn't encode as JSON"},
		{"property not finite", eventWith(func(e *klaviyo.Event) { e.Properties = map[string]any{"x": math.NaN()} }), "JSON"},
		{"name not UTF-8", profileWith(func(p *klaviyo.Profile) { p.FirstName = "Zel\xffda" }), "JSON"},
		{"unsubscription", validUnsubscription(), ""},
		{"date of birth", subscriptionWith(func(s *klaviyo.Subscription) { s.DateOfBirth = "1990-01-31" }), ""},
		{"date of birth not a day", subscriptionWith(func(s *klaviyo.Subscription) { s.DateOfBirth = "1990-02-30" }), "the date of birth isn't a date"},
		{"date of birth without zeros", subscriptionWith(func(s *klaviyo.Subscription) { s.DateOfBirth = "1990-1-31" }), "date of birth"},
		{"date of birth with a time", subscriptionWith(func(s *klaviyo.Subscription) { s.DateOfBirth = "1990-01-31T00:00:00Z" }), "date of birth"},
	})
}

func TestEmbeddedProfileLimit(t *testing.T) {
	t.Parallel()
	// The profile inside an event, as JSON, around an external ID of n bytes.
	overhead := len(`{"attributes":{"external_id":""},"type":"profile"}`)
	event := func(size int) klaviyo.Event {
		return klaviyo.Event{Metric: "Viewed", ExternalID: strings.Repeat("x", size-overhead)}
	}
	runValidation(t, []validationRow{
		{"94,000 bytes", event(94_000), ""},
		{"95,000 bytes", event(95_000), ""},
		{"95,001 bytes", event(95_001), "the profile identifiers are larger than 95,000 bytes"},
	})
}

func TestConsentValues(t *testing.T) {
	t.Parallel()
	past := testNow.Add(-24 * time.Hour)
	runValidation(t, []validationRow{
		{"no consent", klaviyo.Subscription{Phone: piiPhone}, "no channel has a consent"},
		{"no consent, twin", klaviyo.Subscription{Phone: piiPhone, SMSMarketing: klaviyo.Consent{Given: true}}, ""},
		{"SMS consent without a phone", klaviyo.Subscription{Email: piiEmail, SMSMarketing: klaviyo.Consent{Given: true}}, "the SMS consent has no phone number"},
		{"SMS transactional consent without a phone", klaviyo.Subscription{Email: piiEmail, SMSTransactional: klaviyo.Consent{Given: true}}, "the SMS consent has no phone number"},
		{"SMS consent without a phone, twin", klaviyo.Subscription{Email: piiEmail, Phone: piiPhone, SMSMarketing: klaviyo.Consent{Given: true}}, ""},
		{"email consent without an email", klaviyo.Subscription{Phone: piiPhone, EmailMarketing: klaviyo.Consent{Given: true}}, "the email consent has no email address"},
		{"email consent with a profile ID alone", klaviyo.Subscription{ProfileID: testProfile, EmailMarketing: klaviyo.Consent{Given: true}}, "the email consent has no email address"},
		{"email consent without an email, twin", klaviyo.Subscription{Phone: piiPhone, Email: piiEmail, EmailMarketing: klaviyo.Consent{Given: true}}, ""},
		{"a time without Given", subscriptionWith(func(s *klaviyo.Subscription) { s.SMSTransactional = klaviyo.Consent{At: past} }), "a consent has a time but Given is false"},
		{"a time without Given, twin", subscriptionWith(func(s *klaviyo.Subscription) {
			s.EmailMarketing, s.SMSMarketing, s.SMSTransactional = klaviyo.Consent{Given: true, At: past}, klaviyo.Consent{Given: true, At: past}, klaviyo.Consent{Given: true, At: past}
		}), ""},
		{"historical and current mixed", subscriptionWith(func(s *klaviyo.Subscription) { s.EmailMarketing.At = past }), "a historical import needs a time on each"},
		{"historical and current mixed, twin", subscriptionWith(func(s *klaviyo.Subscription) { s.EmailMarketing.At, s.SMSMarketing.At = past, past }), ""},
		{"consent time in the future", subscriptionWith(func(s *klaviyo.Subscription) { s.EmailMarketing.At, s.SMSMarketing.At = past, testNow.Add(time.Minute) }), "a consent time isn't in the past"},
		{"consent time now", subscriptionWith(func(s *klaviyo.Subscription) { s.EmailMarketing.At, s.SMSMarketing.At = testNow, testNow }), "past"},
		{"consent time in the future, twin", subscriptionWith(func(s *klaviyo.Subscription) {
			s.EmailMarketing.At, s.SMSMarketing.At = past, testNow.Add(-time.Second)
		}), ""},
		{"phone not in E.164", subscriptionWith(func(s *klaviyo.Subscription) { s.Phone = "07700 900123" }), "E.164"},
		{"phone not in E.164, twin", subscriptionWith(func(s *klaviyo.Subscription) { s.Phone = "+447700900124" }), ""},
		{"phone with a trailing space", subscriptionWith(func(s *klaviyo.Subscription) { s.Phone = piiPhone + " " }), "E.164"},
		{"email subscription that carries a phone", klaviyo.Subscription{Email: piiEmail, Phone: piiPhone, EmailMarketing: klaviyo.Consent{Given: true}}, ""},

		{"unsubscription without a channel", klaviyo.Unsubscription{Email: piiEmail}, "no channel is named"},
		{"unsubscription without a channel, twin", klaviyo.Unsubscription{Email: piiEmail, EmailMarketing: true}, ""},
		{"email channel with a profile ID alone", klaviyo.Unsubscription{ProfileID: testProfile, EmailMarketing: true}, "the email channel has no email address"},
		{"email channel with a profile ID and an email", klaviyo.Unsubscription{ProfileID: testProfile, Email: piiEmail, EmailMarketing: true}, ""},
		{"SMS channel with an email alone", klaviyo.Unsubscription{Email: piiEmail, SMSMarketing: true}, "the SMS channel has no phone number"},
		{"SMS transactional channel with an email alone", klaviyo.Unsubscription{Email: piiEmail, SMSTransactional: true}, "the SMS channel has no phone number"},
		{"SMS channel with a phone", klaviyo.Unsubscription{Phone: piiPhone, SMSTransactional: true}, ""},
		{"both channels with a phone alone", klaviyo.Unsubscription{Phone: piiPhone, EmailMarketing: true, SMSMarketing: true}, "the email channel has no email address"},
		{"unsubscription phone not in E.164", klaviyo.Unsubscription{Phone: "+44 7700 900123", SMSMarketing: true}, "E.164"},
	})
}

func TestNilAndPointerItems(t *testing.T) {
	t.Parallel()
	p, e, s, u := validProfile(), validEvent(), validSubscription(), validUnsubscription()
	tests := []struct {
		name string
		item klaviyo.Item
	}{
		{"nil", nil},
		{"pointer to a profile", &p},
		{"pointer to an event", &e},
		{"pointer to a subscription", &s},
		{"pointer to an unsubscription", &u},
		{"typed nil profile", (*klaviyo.Profile)(nil)},
		{"typed nil event", (*klaviyo.Event)(nil)},
		{"typed nil subscription", (*klaviyo.Subscription)(nil)},
		{"typed nil unsubscription", (*klaviyo.Unsubscription)(nil)},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := prepCtx(t)
			for index, items := range [][]klaviyo.Item{{tc.item}, {validProfile(), tc.item}} {
				reason, itemErr := refused(t, ctx, items...)
				if itemErr == nil || itemErr.Index != index || itemErr.Kind != "" || !strings.Contains(reason, "pass the item as a value") {
					t.Fatalf("error %+v, want an *ItemError at index %d with no kind", itemErr, index)
				}
			}
		})
	}
}

func TestItemErrorFields(t *testing.T) {
	t.Parallel()
	ctx := prepCtx(t)
	bad := eventWith(func(e *klaviyo.Event) { e.Ref, e.Metric = "order-9", "" })
	_, itemErr := refused(t, ctx, validProfile(), validProfile(), bad)
	if itemErr == nil || itemErr.Index != 2 || itemErr.Kind != klaviyo.KindEvent || itemErr.Ref != "order-9" {
		t.Fatalf("error %+v, want index 2, kind event, Ref order-9", itemErr)
	}
	if want := "klaviyo: item 2 (event) is invalid: the metric name is empty or 128 characters or longer"; itemErr.Error() != want {
		t.Errorf("Error() = %q, want %q", itemErr.Error(), want)
	}
	_, itemErr = refused(t, ctx, nil)
	if want := "klaviyo: item 0 is invalid: it is nil or a pointer: pass the item as a value"; itemErr.Error() != want {
		t.Errorf("Error() = %q, want %q", itemErr.Error(), want)
	}
	// The first bad item is reported.
	_, itemErr = refused(t, ctx, validProfile(), klaviyo.Profile{}, bad)
	if itemErr.Index != 1 {
		t.Errorf("Index = %d, want the first bad item, 1", itemErr.Index)
	}
}

// nest returns a value with n maps, one inside the other.
func nest(n int) any {
	if n == 0 {
		return "leaf"
	}
	return map[string]any{"k": nest(n - 1)}
}

func TestPropertiesShape(t *testing.T) {
	t.Parallel()
	text := "x"
	self := map[string]any{}
	self["self"] = self
	selfSlice := []any{nil}
	selfSlice[0] = selfSlice
	with := func(v any) klaviyo.Profile {
		return profileWith(func(p *klaviyo.Profile) { p.Properties = map[string]any{"v": v} })
	}
	const shapeReason = "a property value isn't nil, a bool, a string, a number, []any or map[string]any"
	rows := []validationRow{
		{"nil", with(nil), ""},
		{"bool", with(true), ""},
		{"string", with("s"), ""},
		{"int", with(int(-1)), ""},
		{"int8", with(int8(-1)), ""},
		{"int16", with(int16(-1)), ""},
		{"int32", with(int32(-1)), ""},
		{"int64", with(int64(math.MinInt64)), ""},
		{"uint", with(uint(1)), ""},
		{"uint8", with(uint8(1)), ""},
		{"uint16", with(uint16(1)), ""},
		{"uint32", with(uint32(1)), ""},
		{"uint64", with(uint64(1)), ""},
		{"float32", with(float32(1.5)), ""},
		{"float64", with(1.5), ""},
		{"slice", with([]any{1, "a", nil}), ""},
		{"map", with(map[string]any{"a": []any{map[string]any{"b": 1}}}), ""},

		{"map[string]string", with(map[string]string{"a": "b"}), shapeReason},
		{"pointer", with(&text), shapeReason},
		{"struct", with(struct{ A int }{1}), shapeReason},
		{"time", with(testNow), shapeReason},
		{"jsontext.Value", with(jsontext.Value(`{"a":1}`)), shapeReason},
		{"[]string", with([]string{"a"}), shapeReason},
		{"[]byte", with([]byte("a")), shapeReason},
		{"nested refused type", with([]any{map[string]any{"a": &text}}), shapeReason},

		{"uint64 2^63-1", with(uint64(math.MaxInt64)), ""},
		{"uint64 2^63", with(uint64(1 << 63)), "a property number is above the signed 64-bit range"},
		{"uint 2^63-1", with(uint(math.MaxInt64)), ""},
		{"uint 2^63", with(uint(1 << 63)), "64-bit"},
		{"uint64 2^63 in a slice", with([]any{1, uint64(1 << 63)}), "64-bit"},
		{"uint64 2^63-1 in a slice", with([]any{1, uint64(math.MaxInt64)}), ""},
		{"event uint64 2^63", eventWith(func(e *klaviyo.Event) { e.Properties = map[string]any{"v": map[string]any{"n": uint64(1 << 63)}} }), "64-bit"},

		{"nesting of 10", with(nest(10)), ""},
		{"nesting of 11", with(nest(11)), "the properties are nested more than 10 levels deep"},
		{"event nesting of 11", eventWith(func(e *klaviyo.Event) { e.Properties = map[string]any{"v": nest(11)} }), "nested"},
		{"a map that contains itself", with(self), "nested"},
		{"a slice that contains itself", with(selfSlice), "nested"},
	}
	runValidation(t, rows)
}

func TestEventLimits(t *testing.T) {
	t.Parallel()
	props := func(n int) map[string]any {
		m := make(map[string]any, n)
		for i := range n {
			m[strings.Repeat("k", 1+i/26)+string(rune('a'+i%26))] = i
		}
		return m
	}
	items := func(n int) []any { return make([]any, n) }
	with := func(m map[string]any) klaviyo.Event {
		return eventWith(func(e *klaviyo.Event) { e.Properties = m })
	}
	runValidation(t, []validationRow{
		{"400 properties", with(props(400)), ""},
		{"401 properties", with(props(401)), "it has more than 400 properties"},
		{"string of 100,000 bytes", with(map[string]any{"s": strings.Repeat("s", 100_000)}), ""},
		{"string of 100,001 bytes", with(map[string]any{"s": strings.Repeat("s", 100_001)}), "a property string is longer than 100,000 bytes"},
		{"nested string of 100,001 bytes", with(map[string]any{"m": map[string]any{"a": []any{strings.Repeat("s", 100_001)}}}), "100,000 bytes"},
		{"string of 150 KB", with(map[string]any{"s": strings.Repeat("s", 150_000)}), "100,000 bytes"},
		{"array of 4,000 items", with(map[string]any{"a": items(4_000)}), ""},
		{"array of 4,001 items", with(map[string]any{"a": items(4_001)}), "a property array has more than 4,000 items"},
		{"nested array of 4,001 items", with(map[string]any{"m": map[string]any{"a": items(4_001)}}), "4,000 items"},
		// A profile has no limit of its own on strings: its body limit applies.
		{"profile string of 99,000 bytes", profileWith(func(p *klaviyo.Profile) { p.Properties = map[string]any{"s": strings.Repeat("s", 99_000)} }), ""},
	})
}

func TestSizeLimits(t *testing.T) {
	t.Parallel()
	ctx := prepCtx(t)

	t.Run("profile body", func(t *testing.T) {
		t.Parallel()
		pad := func(n int) klaviyo.Profile {
			return profileWith(func(p *klaviyo.Profile) { p.Properties = map[string]any{"pad": strings.Repeat("p", n)} })
		}
		base := len(prepareOne(t, ctx, pad(0)).Body)
		at := pad(100_000 - base)
		if got := len(prepareOne(t, ctx, at).Body); got != 100_000 {
			t.Fatalf("body of %d bytes, want 100,000", got)
		}
		got, _ := refused(t, ctx, pad(100_001-base))
		if !strings.Contains(got, "its request body is larger than 100,000 bytes") {
			t.Errorf("a body of 100,001 bytes: reason %q", got)
		}
		quotes := profileWith(func(p *klaviyo.Profile) { p.Properties = map[string]any{"pad": strings.Repeat(`"`, 60_000)} })
		if got, _ := refused(t, ctx, quotes); !strings.Contains(got, "100,000 bytes") {
			t.Errorf("60,000 quotes, 120,000 bytes as JSON: reason %q, want the body limit", got)
		}
	})

	t.Run("stored form", func(t *testing.T) {
		t.Parallel()
		// Four strings, each under the event limit, together near the stored form's.
		event := func(last int, char string) klaviyo.Event {
			return eventWith(func(e *klaviyo.Event) {
				e.UniqueID, e.Time = "evt-size", eventTime
				e.Properties = map[string]any{"a": strings.Repeat(char, 98_000), "b": strings.Repeat(char, 98_000), "c": strings.Repeat(char, 98_000), "d": strings.Repeat(char, last)}
			})
		}
		base := len(prepareOne(t, ctx, event(0, "s")).Stored)
		at := event(393_216-base, "s")
		if got := len(prepareOne(t, ctx, at).Stored); got != 393_216 {
			t.Fatalf("stored form of %d bytes, want 393,216", got)
		}
		got, _ := refused(t, ctx, event(393_217-base, "s"))
		if !strings.Contains(got, "it is larger than 393,216 bytes as JSON") {
			t.Errorf("a stored form of 393,217 bytes: reason %q", got)
		}
		// 260,000 bytes as strings; each quote is two bytes as JSON.
		if got, _ := refused(t, ctx, event(60_000, `"`)); !strings.Contains(got, "393,216 bytes") {
			t.Errorf("quote-heavy strings: reason %q, want the stored-form limit", got)
		}
		if got, _ := refused(t, ctx, event(60_000, "q")); got != "" {
			t.Errorf("the same strings without quotes: refused: %s", got)
		}
	})
}

func TestStoredForm(t *testing.T) {
	t.Parallel()
	ctx := prepCtx(t)
	props := map[string]any{
		"big":    int64(1<<53 + 1),
		"max":    int64(math.MaxInt64),
		"neg":    int64(-(1<<53 + 1)),
		"small":  7,
		"half":   12.5,
		"nested": map[string]any{"list": []any{int64(1<<53 + 1), uint64(math.MaxInt64)}},
	}
	for _, item := range []klaviyo.Item{
		klaviyo.Event{Metric: "Placed Order", Email: piiEmail, Properties: props},
		klaviyo.Profile{Email: piiEmail, Properties: props},
	} {
		p := prepareOne(t, ctx, item)
		want, err := json.Marshal(props, json.Deterministic(true))
		if err != nil {
			t.Fatal(err)
		}
		if p.Props != string(want) {
			t.Errorf("properties %s, want %s", p.Props, want)
		}
		for _, digits := range []string{"9007199254740993", "9223372036854775807", "-9007199254740993", ":7", "12.5"} {
			if !strings.Contains(p.Props, digits) || !strings.Contains(p.Body, digits) {
				t.Errorf("%T: properties or body without %s:\n%s", item, digits, p.Body)
			}
		}
	}
	for _, item := range []klaviyo.Item{validProfile(), validEvent(), validSubscription(), validUnsubscription()} {
		p := prepareOne(t, ctx, item)
		var st struct{ Kind string }
		if err := json.Unmarshal([]byte(p.Stored), &st); err != nil || st.Kind == "" {
			t.Errorf("stored form %s: kind %q, err %v", p.Stored, st.Kind, err)
		}
	}
}

func TestPrepareCopiesTheItem(t *testing.T) {
	t.Parallel()
	ctx := prepCtx(t)
	nested := map[string]any{"n": 1}
	list := []any{1, 2}
	p := profileWith(func(p *klaviyo.Profile) {
		p.Properties = map[string]any{"m": nested, "l": list}
		p.Lists = []string{"Y6nRLr"}
	})
	got := prepareOne(t, ctx, p)
	p.Properties["new"] = true
	nested["n"] = 2
	list[0] = 9
	p.Lists[0] = "other"
	kept := got.Item.(klaviyo.Profile)
	if _, ok := kept.Properties["new"]; ok || kept.Properties["m"].(map[string]any)["n"] != 1 ||
		kept.Properties["l"].([]any)[0] != 1 || kept.Lists[0] != "Y6nRLr" {
		t.Errorf("prepared item %+v changed with the caller's", kept)
	}
	if !strings.Contains(got.Body, `"l":[1,2]`) {
		t.Errorf("body %s changed with the caller's", got.Body)
	}
}

func TestClone(t *testing.T) {
	t.Parallel()
	props := func() map[string]any {
		return map[string]any{"n": 5, "m": map[string]any{"a": 1}, "l": []any{1, map[string]any{"b": 2}}}
	}
	// change writes to every map and slice of props.
	change := func(m map[string]any) {
		m["new"] = true
		m["m"].(map[string]any)["a"] = 9
		l := m["l"].([]any)
		l[0] = 9
		l[1].(map[string]any)["b"] = 9
	}
	same := func(m map[string]any) bool {
		_, added := m["new"]
		l := m["l"].([]any)
		n, isInt := m["n"].(int)
		return !added && isInt && n == 5 && m["m"].(map[string]any)["a"] == 1 && l[0] == 1 && l[1].(map[string]any)["b"] == 2
	}

	t.Run("profile", func(t *testing.T) {
		t.Parallel()
		orig := klaviyo.Profile{Email: piiEmail, Properties: props(), Lists: []string{"A", "B"}}
		clone := orig.Clone()
		change(orig.Properties)
		orig.Lists[0] = "Z"
		if !same(clone.Properties) || clone.Lists[0] != "A" || clone.Email != piiEmail {
			t.Errorf("clone %+v changed with its source", clone)
		}
		orig = klaviyo.Profile{Properties: props(), Lists: []string{"A"}}
		clone = orig.Clone()
		change(clone.Properties)
		clone.Lists[0] = "Z"
		if !same(orig.Properties) || orig.Lists[0] != "A" {
			t.Errorf("source %+v changed with its clone", orig)
		}
		if empty := (klaviyo.Profile{}).Clone(); empty.Properties != nil || empty.Lists != nil {
			t.Errorf("clone of an empty profile %+v, want nil map and slice", empty)
		}
	})

	t.Run("event", func(t *testing.T) {
		t.Parallel()
		orig := klaviyo.Event{Metric: "M", Properties: props()}
		clone := orig.Clone()
		change(orig.Properties)
		if !same(clone.Properties) || clone.Metric != "M" {
			t.Errorf("clone %+v changed with its source", clone)
		}
		orig = klaviyo.Event{Properties: props()}
		clone = orig.Clone()
		change(clone.Properties)
		if !same(orig.Properties) {
			t.Errorf("source %+v changed with its clone", orig)
		}
	})

	t.Run("consent items", func(t *testing.T) {
		t.Parallel()
		if s := validSubscription(); s.Clone() != s {
			t.Error("Subscription.Clone differs from its source")
		}
		if u := validUnsubscription(); u.Clone() != u {
			t.Error("Unsubscription.Clone differs from its source")
		}
	})
}

func TestNewUniqueID(t *testing.T) {
	t.Parallel()
	seen := make(map[string]bool, 10_000)
	for range 10_000 {
		id := klaviyo.NewUniqueID()
		if len(id) != 26 || seen[id] {
			t.Fatalf("NewUniqueID() = %q: want 26 characters, never repeated", id)
		}
		seen[id] = true
	}
}
