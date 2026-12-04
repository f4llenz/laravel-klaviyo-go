package klaviyo_test

import (
	"context"
	"errors"
	"fmt"
	"log"
	"log/slog"
	"time"

	laravel "go.laravel.com"
	"go.laravel.com/config"
	"go.laravel.com/queue"

	klaviyo "github.com/f4llenz/laravel-klaviyo-go"
	"github.com/f4llenz/laravel-klaviyo-go/klaviyotest"
)

// exampleApp starts an application with the package and records what Send and Queue are given. An
// example has no *testing.T, so it installs a klaviyotest.Fake through the Recorder hook; a test
// calls klaviyotest.New instead.
func exampleApp() (context.Context, *klaviyotest.Fake, func()) {
	app, err := laravel.New(laravel.Options{
		Env:      config.NewEnv(nil),
		Packages: []laravel.Package{klaviyo.New()},
	})
	if err != nil {
		log.Fatal(err)
	}
	ctx := app.Context(context.Background())
	fake := new(klaviyotest.Fake)
	klaviyo.From(ctx).Fake(fake)
	return ctx, fake, func() { _ = app.Close() }
}

// A profile upsert from a handler, which also adds the profile to a list.
func ExampleQueue() {
	ctx, fake, done := exampleApp()
	defer done()

	err := klaviyo.Queue(ctx, klaviyo.Profile{
		Ref:        "user-42", // the app's own key, in Sent and Failed; no personal data
		Email:      "zelda@example.org",
		ExternalID: "42",
		FirstName:  "Zelda",
		Properties: map[string]any{"plan": "pro", "seats": 3},
		Lists:      []string{"Y6nRLr"},
	})
	fmt.Println(err)

	for _, r := range fake.Items() {
		p := r.Item.(klaviyo.Profile)
		fmt.Println(p.Ref, p.Email, p.Lists, r.Queued)
	}
	// Output:
	// <nil>
	// user-42 zelda@example.org [Y6nRLr] true
}

// An event sent now, with the app's own unique ID: a repeated call is dropped by Klaviyo.
func ExampleSend() {
	ctx, fake, done := exampleApp()
	defer done()

	err := klaviyo.Send(ctx, klaviyo.Event{
		Ref:        "order-1001",
		Metric:     "Placed Order",
		Email:      "zelda@example.org",
		Time:       time.Date(2026, time.December, 1, 9, 30, 0, 0, time.UTC),
		Value:      49.95,
		Currency:   "EUR",
		UniqueID:   "order-1001",
		Properties: map[string]any{"items": []any{map[string]any{"sku": "SKU-1", "quantity": 2}}},
	})
	fmt.Println(err)

	e := fake.Sent[klaviyo.Event]()[0]
	fmt.Println(e.Metric, e.UniqueID, e.Value, e.Currency, e.Time.Format(time.RFC3339))
	// Output:
	// <nil>
	// Placed Order order-1001 49.95 EUR 2026-12-01T09:30:00Z
}

// A sign-up form where the person ticked two boxes: email news and SMS offers. Each channel gets
// its own consent, and a channel without one is left alone.
func Example_subscribe() {
	ctx, fake, done := exampleApp()
	defer done()

	err := klaviyo.Queue(ctx, klaviyo.Subscription{
		Ref:            "signup-77",
		Email:          "zelda@example.org",
		Phone:          "+447700900123",
		EmailMarketing: klaviyo.Consent{Given: true},
		SMSMarketing:   klaviyo.Consent{Given: true},
		ListID:         "Y6nRLr", // optional: the list's opt-in setting applies
		Source:         "signup form",
	})
	fmt.Println(err)

	s := fake.Sent[klaviyo.Subscription]()[0]
	fmt.Println(s.EmailMarketing.Given, s.SMSMarketing.Given, s.SMSTransactional.Given)
	// Output:
	// <nil>
	// true true false
}

// Consent collected in the past and stored by the app: each given channel has its own time. This
// is a historical import, which skips the double opt-in message.
func Example_historicalConsent() {
	ctx, fake, done := exampleApp()
	defer done()

	err := klaviyo.Queue(ctx, klaviyo.Subscription{
		Ref:            "import-9",
		Email:          "zelda@example.org",
		Phone:          "+447700900123",
		EmailMarketing: klaviyo.Consent{Given: true, At: time.Date(2025, time.May, 1, 8, 0, 0, 0, time.UTC)},
		SMSMarketing:   klaviyo.Consent{Given: true, At: time.Date(2025, time.June, 3, 17, 30, 0, 0, time.UTC)},
	})
	fmt.Println(err)

	// The same import with a time on one channel only is refused.
	err = klaviyo.Queue(ctx, klaviyo.Subscription{
		Email:          "zelda@example.org",
		Phone:          "+447700900123",
		EmailMarketing: klaviyo.Consent{Given: true, At: time.Date(2025, time.May, 1, 8, 0, 0, 0, time.UTC)},
		SMSMarketing:   klaviyo.Consent{Given: true},
	})
	var refused *klaviyo.ItemError
	fmt.Println(errors.As(err, &refused), len(fake.Items()))
	// Output:
	// <nil>
	// true 1
}

// The settings in code. Each function runs after the environment is read.
func ExampleNew() {
	_ = laravel.Options{
		Packages: []laravel.Package{klaviyo.New(func(cfg *klaviyo.Config) {
			cfg.Queue = "klaviyo"
			cfg.MaxErrors = 3
			cfg.Debounce = 10 * time.Second
		})},
	}
}

// Listeners for the delivery events. Each may run more than once for the same item, so each must
// be idempotent.
func Example_listeners() {
	_ = []laravel.Listener{
		laravel.Listen(func(ctx context.Context, e klaviyo.Sent) error {
			slog.InfoContext(ctx, "Klaviyo accepted", "kind", e.Kind, "ref", e.Ref, "profile", e.ProfileID,
				"created", e.Created, "list", e.ListID, "unique_id", e.UniqueID, "queued", e.Queued)
			return nil
		}),
		laravel.Listen(func(ctx context.Context, e klaviyo.Failed) error {
			slog.WarnContext(ctx, "not delivered", "kind", e.Kind, "ref", e.Ref, "status", e.Status,
				"retryable", e.Retryable, "err", e.Error)
			if lists, ok := errors.AsType[*klaviyo.ListPushError](e.Err); ok {
				// The profile is stored; add it to the lists that have no job.
				return klaviyo.Queue(ctx, klaviyo.Profile{Ref: e.Ref, ID: lists.ProfileID, Lists: lists.ListIDs})
			}
			if api, ok := errors.AsType[*klaviyo.APIError](e.Err); ok && api.Status == 409 {
				// Klaviyo's fields are its own text and can hold personal data: do not log them.
				for _, d := range api.Errors {
					_ = d.DuplicateProfileID
				}
			}
			return nil
		}),
		laravel.Listen(func(ctx context.Context, e klaviyo.Superseded) error {
			slog.InfoContext(ctx, "consent write left out", "kind", e.Kind, "ref", e.Ref, "channels", e.Channels)
			return nil
		}),
	}
}

// What an error of Send says.
func Example_errors() {
	_ = func(ctx context.Context, item klaviyo.Item) error {
		err := klaviyo.Send(ctx, item)
		listener, sent := err.(*klaviyo.DispatchError)
		var refused *klaviyo.ItemError
		var api *klaviyo.APIError
		var partial *klaviyo.PartialError
		switch {
		case err == nil:
		case sent:
			slog.WarnContext(ctx, "sent, but a listener failed", "err", listener)
		case errors.As(err, &refused):
			return fmt.Errorf("item %d is invalid: %s", refused.Index, refused.Reason)
		case errors.As(err, &partial):
			return fmt.Errorf("profile %s was stored without some fields: %w", partial.ProfileID, err)
		case errors.As(err, &api) && api.Throttled():
			return fmt.Errorf("rate limited, try again after %s: %w", api.RetryAfter, err)
		case errors.As(err, &api) && api.Retryable(), errors.Is(err, klaviyo.ErrUnexpectedAnswer):
			return fmt.Errorf("try again later: %w", err)
		case errors.Is(err, klaviyo.ErrDisabled):
			return fmt.Errorf("the kill switch is on; queue the consent write instead: %w", err)
		default:
			return err
		}
		return nil
	}
}

// customer is an application model.
type customer struct {
	ID    int64  `json:"id"`
	Email string `json:"email"`
	Name  string `json:"name"`
}

func (customer) TableName() string { return "customers" }

// syncCustomer is an application job that reads the customer on each attempt, so a retry sends the
// current row.
type syncCustomer struct {
	Customer customer `queue:"model"`
}

func (syncCustomer) JobOptions() queue.Options {
	return queue.Options{RetryFor: 24 * time.Hour, MaxErrors: 5, Backoff: []time.Duration{5 * time.Minute}}
}

func (j syncCustomer) Handle(ctx context.Context) error {
	err := klaviyo.Send(ctx, klaviyo.Profile{Ref: fmt.Sprint(j.Customer.ID), Email: j.Customer.Email, FirstName: j.Customer.Name})
	api, isAPI := errors.AsType[*klaviyo.APIError](err)
	switch {
	case isAPI && api.RetryAfter > 0:
		return queue.Release(api.RetryAfter)
	case isAPI && api.Throttled():
		return queue.Release(15 * time.Second)
	case isAPI && !api.Retryable(), errors.As(err, new(*klaviyo.ItemError)), errors.As(err, new(*klaviyo.PartialError)):
		return queue.Fail(err)
	}
	return err
}

// A job of the application's own that reads the model on each attempt. It does not order writes.
func Example_freshData() {
	_ = func(ctx context.Context, c customer) error {
		_, err := queue.Dispatch(ctx, syncCustomer{Customer: c})
		return err
	}
}

// A backfill of past orders: no flow starts, and a run that is repeated sends nothing twice.
func Example_backfill() {
	type order struct {
		ID     int64
		Email  string
		Total  float64
		Placed time.Time
	}
	_ = func(ctx context.Context, orders []order) error {
		for _, o := range orders {
			err := klaviyo.Queue(ctx, klaviyo.Event{
				Ref:      fmt.Sprint(o.ID),
				Metric:   "Placed Order",
				Email:    o.Email,
				Time:     o.Placed,
				Value:    o.Total,
				Currency: "EUR",
				UniqueID: fmt.Sprintf("order-%d", o.ID),
				Backfill: true,
			})
			if err != nil {
				return err
			}
		}
		return nil
	}
}

// Names a reader of the README meets, kept compiling here.
func Example_names() {
	_ = []klaviyo.Kind{klaviyo.KindProfile, klaviyo.KindEvent, klaviyo.KindSubscribe, klaviyo.KindUnsubscribe, klaviyo.KindList}
	_ = []klaviyo.Channel{klaviyo.ChannelEmailMarketing, klaviyo.ChannelSMSMarketing, klaviyo.ChannelSMSTransactional}
	_ = klaviyo.Unsubscription{Email: "zelda@example.org", EmailMarketing: true}
	_ = klaviyo.Location{City: "Leeds", Country: "GB"}
	_ = klaviyo.NewUniqueID()
	_ = klaviyo.ErrUnreadable
	_ = klaviyo.Sync{}.JobName()
	_ = klaviyo.Config{}.Timeout
	_ = klaviyo.Recorder(nil)
	_ = (*klaviyo.Client).Config
	_ = klaviyo.ErrorDetail{ID: "", Code: "", Title: "", Detail: "", Pointer: "", Parameter: "", DuplicateProfileID: ""}
	_ = klaviyo.APIError{Status: 409, Errors: nil, RetryAfter: 0}
	_ = klaviyo.PartialError{Fields: nil, ProfileID: ""}
	_ = klaviyo.ItemError{Index: 0, Kind: klaviyo.KindEvent, Ref: "", Reason: ""}
	_ = klaviyo.Subscription{DateOfBirth: "1990-01-31", ListID: "Y6nRLr", ProfileID: ""}
}
