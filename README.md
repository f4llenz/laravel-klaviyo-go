# Klaviyo for Laravel Go

[![Latest version](https://img.shields.io/github/v/release/f4llenz/laravel-klaviyo-go?style=flat-square)](https://github.com/f4llenz/laravel-klaviyo-go/releases)
[![Tests](https://img.shields.io/github/actions/workflow/status/f4llenz/laravel-klaviyo-go/ci.yml?branch=main&label=tests&style=flat-square)](https://github.com/f4llenz/laravel-klaviyo-go/actions/workflows/ci.yml)
[![Go Reference](https://pkg.go.dev/badge/github.com/f4llenz/laravel-klaviyo-go.svg)](https://pkg.go.dev/github.com/f4llenz/laravel-klaviyo-go)

Sync profiles and events to [Klaviyo](https://www.klaviyo.com) from a [Laravel Go](https://laravel.com/go)
application, and subscribe or unsubscribe profiles for email and SMS with the consent your
application collected. Items go out now with `Send` or through the queue with `Queue`, with retries
that follow Klaviyo's rate limits, optional per-profile debounce, and a fake for your tests.

This is a v0 package, and so is Laravel Go: the API can change before v1.0. For Laravel Rust, see
[laravel-klaviyo-rust](https://github.com/f4llenz/laravel-klaviyo-rust). That package sends consent
changes only in the call, not through its queue, and has no debounce.

A profile, queued from a handler, and added to a list:

```go
err := klaviyo.Queue(r, klaviyo.Profile{
	Ref:        "user-42", // your own key, in the Sent and Failed events; no personal data
	Email:      "zelda@example.org",
	ExternalID: "42",
	FirstName:  "Zelda",
	Properties: map[string]any{"plan": "pro", "seats": 3},
	Lists:      []string{"Y6nRLr"},
})
```

A sign-up form where the person ticked two boxes:

```go
err := klaviyo.Queue(r, klaviyo.Subscription{
	Ref:            "signup-77",
	Email:          "zelda@example.org",
	Phone:          "+447700900123",
	EmailMarketing: klaviyo.Consent{Given: true},
	SMSMarketing:   klaviyo.Consent{Given: true},
	Source:         "signup form",
})
```

[Installation](#installation) · [Settings](#settings) · [Profiles](#profiles) · [Events](#events) ·
[Consent](#consent) · [Phone numbers](#phone-numbers) · [Queueing](#queueing) ·
[Debounce](#debounce) · [Delivery events](#delivery-events) · [Errors](#errors) ·
[Backfills](#backfills) · [Testing](#testing) · [`klaviyo:check`](#klaviyocheck) ·
[Not included](#not-included) · [Operations](docs/operations.md)

## Installation

Requires Go 1.27 or newer. Built and tested with Laravel Go `go.laravel.com v0.7.0` and Klaviyo API
revision `2026-10-15`.

On Laravel Go `v0.4.0`, use v0.2.0: `go get github.com/f4llenz/laravel-klaviyo-go@v0.2.0`. On
`v0.2.0`, use v0.1.1. Later versions require `go.laravel.com v0.7.0`.

```sh
go get github.com/f4llenz/laravel-klaviyo-go
```

The package name is `klaviyo`. Install it in `bootstrap/app.go`:

```go
import (
	klaviyo "github.com/f4llenz/laravel-klaviyo-go"
	laravel "go.laravel.com"
)

func Options() laravel.Options {
	return laravel.Options{
		Packages: []laravel.Package{klaviyo.New()},
	}
}
```

Then set a private API key:

```sh
KLAVIYO_PRIVATE_API_KEY=pk_...
```

Without a key the package is not configured: it checks every item and does nothing else. Local runs
and CI need no account. Check the key with [`klaviyo:check`](#klaviyocheck).

## Settings

| Environment | `Config` field | Default | |
| --- | --- | --- | --- |
| `KLAVIYO_PRIVATE_API_KEY` | `PrivateKey` | | The private API key. It starts with `pk_`; another value stops the application at startup. |
| `KLAVIYO_API_REVISION` | `Revision` | `2026-10-15` | The API revision. A date, not before the default. See [Upgrading](docs/operations.md#upgrading-the-api-revision). |
| `KLAVIYO_BASE_URL` | `BaseURL` | `https://a.klaviyo.com` | An origin with no path. `http` is allowed for a loopback host only, such as a local mock server. |
| `KLAVIYO_ENABLED` | `Enabled` | `true` | The [kill switch](docs/operations.md#the-kill-switch). `true` with no key stops the application at startup. |
| `KLAVIYO_QUEUE_CONNECTION` | `Connection` | the default connection | The queue connection of queued items. A name that does not exist is an error from `Queue` that names this setting. |
| `KLAVIYO_QUEUE` | `Queue` | the connection's queue | The queue of queued items. |
| `KLAVIYO_DEBOUNCE` | `Debounce` | `0` (off) | Per-profile [debounce](#debounce), such as `10s`. Whole seconds, up to `1h`, and shorter than `RetryFor`. |
| | `Timeout` | `10s` | The limit of one request to Klaviyo, `1s` to `30s`. |
| | `RetryFor` | `24h` | How long a queued job may be retried, `1m` to `24h`. |
| | `MaxErrors` | `5` | Failed attempts after which a queued job fails for good. A wait that Klaviyo asked for does not count. |
| | `Backoff` | `5m` | The wait after a failed attempt, by attempt number; the last entry repeats. |

To change them in code, pass a function to `New`. It runs after the environment is read:

```go
Packages: []laravel.Package{klaviyo.New(func(cfg *klaviyo.Config) {
	cfg.Queue = "klaviyo"
	cfg.MaxErrors = 3
	cfg.Debounce = 10 * time.Second
})},
```

Every setting but the queue connection is checked at startup, and an error names the setting.
`klaviyo.From(ctx).Config()` returns the settings of the running application.

The key needs these scopes: `profiles:write`, `events:write`, `lists:write` and
`subscriptions:write`. `klaviyo:check` also uses `accounts:read`; without it the check says so and
passes.

## Profiles

`Profile` is an upsert (`POST /api/profile-import`). It needs one identifier: `ID` (Klaviyo's
profile ID), `Email`, `Phone` or `ExternalID`. A field you leave empty is not sent, so Klaviyo keeps
its value. A custom property with the value `nil` is sent as `null`, which clears it in Klaviyo.
Built-in fields cannot be cleared.

`Lists` holds list IDs. After the upsert, the package adds the profile to each list in turn
(`POST /api/lists/{id}/relationships/profiles`), with the profile ID that the upsert returned. A
list add never changes consent: the profile keeps the status it has.

- With `Send`, each list add is one more request, and a `Sent` event of kind `list` follows each.
  An error stops the call: the later lists are not tried.
- With `Queue`, the profile job pushes one job per list once the upsert is accepted. Each list job
  has its own retries and its own `Sent` or `Failed` event of kind `list`, with the profile ID and
  the list ID. A throttled list add waits alone; the upsert is not sent again.
- If a list job cannot be pushed, the profile job fails for good, so that the stored upsert is never
  sent again over a newer one. Its `Failed` event has a `*ListPushError` in `Err`, with
  `ProfileID` and `ListIDs`, the lists with no job. Queue `Profile{ID: e.ProfileID, Lists:
  e.ListIDs}` to finish the work (see [Delivery events](#delivery-events)). Do not `queue:retry`
  that failed profile job, alone or with `queue:retry all`: the failed record holds the original
  upsert, which would be sent again over any newer data.

A profile request body is at most 100,000 bytes, Klaviyo's limit.

## Events

`Event` is one tracked event (`POST /api/events`). It needs a `Metric` and one identifier:
`ProfileID`, `Email`, `Phone` or `ExternalID`.

```go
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
```

- **Unique IDs.** Klaviyo drops a second event with the same profile, metric and `unique_id`. Every
  event has one: yours, or one the package makes for that call (`klaviyo.NewUniqueID()` makes one
  for you). The retries of a call reuse its ID. A caller that may repeat a call after an error sets
  `UniqueID` itself; with a generated ID, a repeated call records the event twice.
- **Time.** A zero `Time` is the time of the call, so an event that waits in the queue keeps it.
  It may not be before 1990 or more than a year ahead.
- **Value.** `Value` is sent when it is not zero or when `Currency` (three letters, ISO 4217) is set.
- **Backfill.** `Backfill: true` records the event without starting flows. See [Backfills](#backfills).
- **Limits.** The package checks Klaviyo's event limits before anything is sent: a metric name
  shorter than 128 characters, at most 400 top-level properties, strings of at most 100,000 bytes,
  arrays of at most 4,000 items, a `UniqueID` of 1 to 255 characters, and at most 95,000 bytes for
  the profile inside the event. Klaviyo answers an event with 202 and judges it later, so this check
  is the only feedback you get.
- **Exact integers.** `Properties` hold JSON values: `nil`, `bool`, `string`, Go integers and
  floats, `[]any` and `map[string]any`, nested up to 10 levels. They are encoded once, when you call
  `Send` or `Queue`, and a queued job carries the bytes, so `int64(9007199254740993)` arrives as
  written. An integer above 2⁶³−1 is refused.

Any item's data is at most 384 KiB as JSON.

## Consent

`Subscription` subscribes one profile to the channels that have a `Consent` (`POST
/api/profile-subscription-bulk-create-jobs`). `Unsubscription` withdraws consent for the channels
it names (`POST /api/profile-subscription-bulk-delete-jobs`). The email channel needs `Email` and an
SMS channel needs `Phone`.

| Topic | |
| --- | --- |
| Fresh consent only | Klaviyo's subscribe removes any `UNSUBSCRIBE`, `SPAM_REPORT` or `USER_SUPPRESSED` suppression. Send a `Subscription` only when the person has just agreed. Never sync a stored "subscribed" flag: it would resubscribe someone who unsubscribed in Klaviyo. |
| One consent per channel | `EmailMarketing`, `SMSMarketing` and `SMSTransactional` are separate. A channel is sent only when its `Given` is true; a phone number alone never subscribes SMS. SMS consent must be explicit. Marketing covers campaigns and flows; transactional covers messages such as order updates. |
| `ListID` | Optional. With a list the profile joins it and the list's opt-in setting applies; without one the account's default applies. |
| Double opt-in | The account default. The person gets a confirmation message and is subscribed only after confirming. `Sent` means that Klaviyo accepted the request, not that the status changed. A single opt-in list subscribes at once. The package cannot see which applies. |
| `Consent.At` | Only for consent collected in the past and stored by your application. It makes the request a historical import, which skips the double opt-in message and the "Added to list" flows. Every given channel then needs its own time in the past. |
| Unsubscribe | Sets each named channel to `UNSUBSCRIBED` for the whole account. No list is sent with it. |
| Suppression | Not included. Suppression is the sender's block on email, whatever the consent is; it has its own endpoint. |
| Age-gating | With SMS age-gating on, an SMS consent needs `DateOfBirth` (`YYYY-MM-DD`), or Klaviyo answers 400. |
| SMS setup | SMS must be set up in the account, and the number's country must be one your sending number serves. |

A subscription may carry a phone without an SMS consent: Klaviyo stores the number on the profile
and subscribes nothing on that channel.

Consent collected in the past, with a time on each channel:

```go
err := klaviyo.Queue(ctx, klaviyo.Subscription{
	Ref:            "import-9",
	Email:          "zelda@example.org",
	Phone:          "+447700900123",
	EmailMarketing: klaviyo.Consent{Given: true, At: time.Date(2025, time.May, 1, 8, 0, 0, 0, time.UTC)},
	SMSMarketing:   klaviyo.Consent{Given: true, At: time.Date(2025, time.June, 3, 17, 30, 0, 0, time.UTC)},
})
```

A queued subscribe can run late, after a 429 or a retry. If the person unsubscribed in the
meantime, it would undo that. The package keeps a consent mark per channel and address in your
application's cache. When a queued job runs, it leaves out each channel for which it finds a mark
of a newer opposite write. The marks need a cache store that the web and worker processes share,
and expire 48 hours after their last write. See [The order of consent writes](docs/operations.md#the-order-of-consent-writes).

## Phone numbers

Every phone is an E.164 string, such as `+447700900123`. Anything else is an `*ItemError`; the
package does not parse or rewrite numbers. For numbers typed by people, use
[laravel-phone-go](https://github.com/f4llenz/laravel-phone-go):

```go
n, err := phone.Parse(form.Phone, "GB")
if err != nil {
	return err
}
err = klaviyo.Queue(ctx, klaviyo.Profile{Ref: "user-42", Phone: n.E164()})
```

Klaviyo still decides whether a number is real and in a country your sending number serves.

## Queueing

`Queue` checks the items and pushes one `klaviyo.sync` job for each onto `Config.Connection` and
`Config.Queue`. A worker (`go run . queue:work`) makes the request.

- **Transactions.** Inside `db.Transaction` the jobs are pushed after the commit, and a rollback
  pushes nothing. An error at the commit (the push fails, or the cache refuses a subscription's mark)
  is not returned: `Queue` returned nil before the commit, and the package reports the error with
  `laravel.Report`. The data is committed and the job is not queued; the application's later
  after-commit steps, such as another `Queue` call, still run. Code that must know calls `Queue`
  after the transaction.
- **A push that fails partway** may have queued the first items of the call. `Queue` returns the
  error and cannot say which. Do not repeat the call as it was. Build profile and consent writes
  again from the current state: a repeated consent write counts as a new write, so an old
  subscription repeated after a newer withdrawal undoes the withdrawal. Events are safe to repeat
  with your own `UniqueID`.
- **A lost database connection.** On a `database` queue connection, the framework repeats an insert
  once when the connection drops, so a job can be queued twice. Both copies hold the same item:
  Klaviyo drops the second event by its unique ID, and a profile, list or consent write can be sent
  twice.
- **The retry window.** A job is retried for `RetryFor` (at most 24 hours) after it was queued.
  A job keeps the window it was queued with, whatever the worker's settings are later. `queue:retry`
  gives a job a new window.
- **The error limit.** After `MaxErrors` failed attempts a job fails for good. A wait that Klaviyo
  asked for is not a failed attempt. The count is kept in the queue's cache, so with the `memory`
  store each worker process counts for itself.
- **Back-off.** `Backoff` is indexed by attempt number, and a wait is an attempt. With several steps,
  a job that was throttled twice waits the third step after its first error. The default has one
  step, so every error waits 5 minutes. Keep each step under `RetryFor`.
- **429 and 503.** A 429, or a 503 with a `Retry-After`, releases the job for the full
  `Retry-After` plus 0 to 5 seconds, rounded up to whole seconds. A 429 with no valid value waits 15
  seconds; a 503 waits at least one minute. When the wait would end after the job's window, or is
  above 12 hours less a minute, the job fails for good with the 429 (or 503) as its cause.
- **Other errors.** Other 5xx answers, 408, timeouts and connection errors are retried by `Backoff`.
  Every other 4xx or 3xx answer fails the job at once.

Klaviyo's rate limits are per account and shared by every private-key integration of the account:

| Call | Burst | Steady |
| --- | --- | --- |
| `POST /api/profile-import` | 75/s | 750/min |
| `POST /api/events` | 350/s | 3500/min |
| `POST /api/lists/{id}/relationships/profiles` | 10/s | 150/min |
| `POST /api/profile-subscription-bulk-create-jobs` | 75/s | 750/min |
| `POST /api/profile-subscription-bulk-delete-jobs` | 75/s | 750/min |
| `GET /api/accounts` | 1/s | 15/min |

The package has no client-side rate limiter. Give it a queue of its own (`KLAVIYO_QUEUE`) and set
that queue's worker count: that is your throttle, and the wait rules handle what gets through.

## Debounce

With `KLAVIYO_DEBOUNCE=10s`, a queued `Profile` waits ten seconds, and a newer `Queue` call for the
same profile replaces it: one request goes out, with the newest data. Steady updates do not hold a
profile back for ever: once the oldest waiting update is ten debounce times old, the next one is
pushed with no delay. A profile is the same when its first identifier is: `ID`, then the lowercased
`Email`, then `Phone`, then `ExternalID`.

- It keeps the latest call only. Turn it on only when every `Queue` call sends the whole profile:
  the fields and `Lists` of a replaced call are lost.
- A replaced job emits nothing: no `Sent`, no `Failed`. Only the last call of a burst gets an
  outcome event.
- Events, subscriptions and unsubscriptions are never debounced.
- It needs a shared cache store. With the `memory` store and a worker in another process, every job
  runs after the delay: nothing is merged and nothing is lost.
- The sync connection runs each job at once: nothing is debounced.
- An SQS FIFO queue cannot delay a job, so `Queue` returns the driver's error for a debounced
  profile. Leave debounce off there.
- Two calls that name one person by different identifiers do not replace each other. The type of
  the identifier counts: an email and an external ID with the same text are two profiles.
- The debounce entry lives for ten debounce times, and at least five minutes. An older job that is
  retried later than that can land after a newer one.
- When two `Queue` calls for one profile overlap and the older one loses its connection to a
  `database` or `redis` cache store, the framework can write the older entry again over the newer
  one. The older data is then sent and the newer job is dropped. If that matters, send
  [fresh data on each attempt](docs/operations.md#fresh-data-on-each-attempt) instead.

## What a queued job stores

A job holds its item sealed with the application key. In clear text it holds only the kind, your
`Ref`, the job options, the keyed debounce ID of a debounced profile, and the profile and list IDs
of a list job. Your application's log context and the language set with `lang.WithLocale` also
travel in clear text. See [What a queued job stores](docs/operations.md#what-a-queued-job-stores)
for the log context, `APP_KEY` rotation and failed jobs. For the `sync` connection, the kill switch,
a job of your own that reads fresh data and the HTTP client, see [Operations](docs/operations.md).

## Delivery events

The package dispatches three framework events. `Ref` is copied into each, so a listener can record
the outcome against your own row. Keep personal data out of `Ref`: it is in clear text in the job.
A listener may run more than once for the same item, so make each one idempotent.

| Event | When | Fields |
| --- | --- | --- |
| `Sent` | after each accepted request, from `Send` and from the job | `Kind`, `Ref`, `ProfileID` and `Created` (profiles), `ListID` (lists), `UniqueID` (events), `Queued` |
| `Failed` | when a queued job fails for good | `Kind`, `Ref`, `ProfileID`, `ListID`, `UniqueID`, `Error`, `Status`, `Retryable`, `Err` |
| `Superseded` | when a queued consent job, or a `Send` that a newer unsubscribe overtook, leaves channels out | `Kind`, `Ref`, `Channels` |

`Sent` for a profile means stored, and for a list means added. For an event, a subscription and an
unsubscription it means accepted: Klaviyo processes it later and can still drop it.

```go
laravel.Listen(func(ctx context.Context, e klaviyo.Failed) error {
	slog.WarnContext(ctx, "not delivered", "kind", e.Kind, "ref", e.Ref, "status", e.Status,
		"retryable", e.Retryable, "err", e.Error)
	if lists, ok := errors.AsType[*klaviyo.ListPushError](e.Err); ok {
		// The profile is stored; add it to the lists that have no job.
		return klaviyo.Queue(ctx, klaviyo.Profile{Ref: e.Ref, ID: lists.ProfileID, Lists: lists.ListIDs})
	}
	return nil
}),
```

A listener's error never changes the outcome: the job reports it and succeeds, and `Send` finishes
its items and returns a `*DispatchError`. Its text is fixed; the listener's error is in `Err`, so
log the `*DispatchError`, not `Err`, when your listeners' errors can hold personal data.

## Errors

No error the package returns or stores holds text from Klaviyo's answer or a secret. Each prints
one of: an `*ItemError` rule, `klaviyo: Klaviyo answered <status>`, or a fixed sentence of the
package.

- **`*ItemError`**: an item was refused before anything was sent. `Index`, `Kind`, `Ref` and
  `Reason`, the rule that failed; never the value.
- **`*APIError`**: Klaviyo answered with an error. `Status`, `RetryAfter`, and `Errors`, Klaviyo's
  JSON:API errors (`ID`, `Code`, `Title`, `Detail`, `Pointer`, `Parameter`, and
  `DuplicateProfileID` on a 409). `Error()` prints the status only, because Klaviyo's fields can
  repeat the email, the phone or other data of the request. `Throttled()` is true for a 429;
  `Retryable()` for a 429, a 5xx and a 408.
- **`*PartialError`**: Klaviyo accepted the request with an `X-Klaviyo-Partial-Failure` header, for
  example a profile stored without its invalid phone number. `Fields` holds the header's values and
  `ProfileID` the stored profile. It is not retried, and for a profile the lists are not added.
- **`ErrUnexpectedAnswer`**: a 2xx answer that is not the route's documented success, or an upsert
  answer with no profile ID, such as a proxy's sign-in page. The write may or may not have happened;
  a job retries it.
- **Transport errors** print `klaviyo: the request to Klaviyo failed` or `… timed out`. The
  framework's error, with the URL and the cause, is reachable with `errors.As` only. A redirect is
  never followed; one whose `Location` cannot be read prints `klaviyo: Klaviyo answered with a
  redirect that cannot be read`.
- **`ErrDisabled`**, **`ErrUnreadable`** and **`*DispatchError`**: see [the kill
  switch](docs/operations.md#the-kill-switch), [What a queued job
  stores](docs/operations.md#what-a-queued-job-stores) and [Delivery events](#delivery-events).

`Failed.Err` is the cause of a failed job. It is left out of JSON (`json:"-"`), so a listener that
logs the whole event prints no text of Klaviyo's answer. A listener that wants Klaviyo's fields
takes them with `errors.As(e.Err, &apiErr)`; `Detail` and the other fields can hold personal data,
so do not log them.

The framework's HTTP client logs each request at debug level: the method, the redacted URL and the
transport error. For a redirect that cannot be read, that line quotes Klaviyo's `Location` value.
Keep the HTTP client's debug level out of production logs.

## Backfills

There is no backfill command. A loop over `Queue` works at any size, since a throttled job waits
and comes back. Each job must first run within `RetryFor` (24 hours by default) of its `Queue` call,
or it fails with no request: queue a large backfill in chunks that your workers can start within the
window.

```go
for _, o := range orders {
	err := klaviyo.Queue(ctx, klaviyo.Event{
		Ref:      fmt.Sprint(o.ID),
		Metric:   "Placed Order",
		Email:    o.Email,
		Time:     o.Placed,
		Value:    o.Total,
		Currency: "EUR",
		UniqueID: fmt.Sprintf("order-%d", o.ID), // a repeated run sends nothing twice
		Backfill: true,                          // no flow starts
	})
	if err != nil {
		return err
	}
}
```

Stored consent goes with `Consent.At` (see [Consent](#consent)).

## Testing

`klaviyotest.New` replaces sending with a recorder. Items are checked as the real path checks them,
so an invalid item is still an error and is not recorded. A faked application sends no request,
pushes no job and writes no mark, with or without a key.

```go
func TestSignup(t *testing.T) {
	client := laraveltest.New(t, bootstrap.Options())
	fake := klaviyotest.New(t, client)

	client.Post("/signup", url.Values{"email": {"zelda@example.org"}, "news": {"on"}}).AssertRedirect("/thanks")

	fake.AssertQueued(func(s klaviyo.Subscription) bool {
		return s.Email == "zelda@example.org" && s.EmailMarketing.Given && !s.SMSMarketing.Given
	}).AssertCount(1)
	fake.AssertNotSent[klaviyo.Unsubscription]()
}
```

`Items()` returns every record with `Queued`, and `Sent[T]()` the items of one type. The assertions
are `AssertSent[T]` (by `Send` or `Queue`), `AssertQueued[T]`, `AssertNotSent[T]`, `AssertCount`
and `AssertNothingSent`; each match function must hold. Records are copies, so a later change to
an item, or to what a test read, changes nothing. A failure message lists the kinds and `Ref`s
recorded, never an email or a phone.

## `klaviyo:check`

```sh
go run . klaviyo:check
```

It checks the cache store, then reads the account the key belongs to (`GET /api/accounts`), and
writes nothing to Klaviyo:

- the kill switch is on, or there is no key: `klaviyo: sending is disabled`, exit code 1;
- the cache store is `discard`: an error that names `CACHE_STORE`, exit code 1, no request;
- the cache store is `memory` or `failover`: a warning, then the check goes on;
- 200: the account ID and the API revision;
- 403: a warning that the key has no `accounts:read` scope; exit code 0;
- any other answer: the error, such as `klaviyo: Klaviyo answered 401`, exit code 1.

## Not included

- Reads of any kind: profiles, consent status, job status. In particular there is no consent read
  before a subscribe, which is the only guard against an unsubscribe the person made in Klaviyo
  itself; it is planned work.
- Removing a profile from one list, suppression and unsuppression, WhatsApp and push consent.
- Clearing a built-in profile field, `meta.patch_properties`, latitude and longitude, anonymous IDs.
- The bulk import and bulk event endpoints, campaigns, flows, templates, segments, reporting and
  catalogs.
- A notification channel. A queued notification runs in the framework's delivery job, whose retry
  rules do not fit Klaviyo's limits. Call `klaviyo.Queue(ctx, klaviyo.Event{…})` from the code that
  would have sent it.
- A newsletter driver.

## Contributing

See [CONTRIBUTING](CONTRIBUTING.md). To report a vulnerability, see [SECURITY](SECURITY.md).

## Changelog

See [CHANGELOG](CHANGELOG.md).

## License

MIT. See [License File](LICENSE.md).
