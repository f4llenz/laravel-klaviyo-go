# Klaviyo for Laravel Go

[![Latest version](https://img.shields.io/github/v/release/f4llenz/laravel-klaviyo-go?style=flat-square)](https://github.com/f4llenz/laravel-klaviyo-go/releases)
[![Tests](https://img.shields.io/github/actions/workflow/status/f4llenz/laravel-klaviyo-go/ci.yml?branch=main&label=tests&style=flat-square)](https://github.com/f4llenz/laravel-klaviyo-go/actions/workflows/ci.yml)
[![Go Reference](https://pkg.go.dev/badge/github.com/f4llenz/laravel-klaviyo-go.svg)](https://pkg.go.dev/github.com/f4llenz/laravel-klaviyo-go)

Sync profiles and events to [Klaviyo](https://www.klaviyo.com) from a [Laravel Go](https://laravel.com/go)
application, and subscribe or unsubscribe profiles for email and SMS with the consent your
application collected. Items go out now with `Send` or through the queue with `Queue`, with retries
that follow Klaviyo's rate limits, optional per-profile debounce, and a fake for your tests.

This is a v0 package, and so is Laravel Go: the API can change before v1.0.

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
[Consent](#consent) · [The order of consent writes](#the-order-of-consent-writes) ·
[Phone numbers](#phone-numbers) · [Queueing](#queueing) · [Debounce](#debounce) ·
[What a queued job stores](#what-a-queued-job-stores) · [Delivery events](#delivery-events) ·
[Errors](#errors) · [Fresh data on each attempt](#fresh-data-on-each-attempt) ·
[The sync connection](#the-sync-connection) · [The kill switch](#the-kill-switch) ·
[HTTP client settings](#http-client-settings) ·
[Backfills](#backfills) · [Testing](#testing) · [`klaviyo:check`](#klaviyocheck) ·
[Upgrading the API revision](#upgrading-the-api-revision) · [Not included](#not-included)

## Installation

Requires Go 1.27 or newer. Built and tested with Laravel Go `go.laravel.com v0.2.0` and Klaviyo API
revision `2026-10-15`.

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
| `KLAVIYO_API_REVISION` | `Revision` | `2026-10-15` | The API revision. A date, not before the default. See [Upgrading](#upgrading-the-api-revision). |
| `KLAVIYO_BASE_URL` | `BaseURL` | `https://a.klaviyo.com` | An origin with no path. `http` is allowed for a loopback host only, such as a local mock server. |
| `KLAVIYO_ENABLED` | `Enabled` | `true` | The [kill switch](#the-kill-switch). `true` with no key stops the application at startup. |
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

## The order of consent writes

A queued subscribe can run late: it waits after a 429, or it is retried after a 5xx whose outcome
is not known. If the person unsubscribed in the meantime, a late subscribe would undo that. The
package prevents this with a consent mark.

A mark is kept in your application's cache for each channel and address (the lowercased email, or
the phone). Each `Send` and `Queue` of a `Subscription` or an `Unsubscription` gives its write a
new number for each channel, which only goes up. A queued job carries its numbers. When it runs, it
leaves out each channel for which your application has since made a write of the other kind, and
dispatches `Superseded` with the channels it left out. With no channel left it makes no request and
ends with no `failed_jobs` row. A newer write of the same kind stops nothing: two subscriptions to
two lists both run.

What to know:

- **A shared cache store.** The marks must be in a store that the web and worker processes share,
  such as `database` or `redis`. With the `memory` store in two processes the worker finds no mark
  and sends every job: no protection. With the `discard` store nothing is kept at all. The
  `failover` store writes a mark to its next store during an outage, where a process that uses the
  first store again does not see it: use one store. `klaviyo:check` fails for `discard` and warns
  for `memory` and `failover`.
- **48 hours.** A mark lives 48 hours after its last write. A consent job put back with
  `queue:retry` after that is sent as it was queued. Do not `queue:retry` consent jobs older than a
  day; send the current consent again.
- **`cache:clear`.** Clearing the cache store erases the marks, so every consent job that waits then
  runs unchecked. Do not clear the store that holds them while consent jobs wait.
- **A write counts once it is made.** A subscribe that fails, or whose push fails, still stops an
  older unsubscribe that waits: the person's last word was "subscribe". The failed write is in
  `failed_jobs` or was returned to you, so your application knows that it did not arrive.
- **The cache is down.** A `Subscription` is refused: `Send` and `Queue` return the error (`klaviyo:
  the consent mark could not be written to the cache`, with the cache's error as cause), and a job
  that cannot read its mark is retried. An `Unsubscription` goes on: the error is reported and the
  request is made or the job pushed. A withdrawal is never held back by the cache.
- **Your writes only.** A mark knows the writes your application made. An unsubscribe the person
  made in Klaviyo, such as a link in an email, is not seen.
- **Per address.** A subscribe for one email and an unsubscribe for another email of the same person
  are not linked.
- **One request wide.** Between a job's check and Klaviyo's handling of its request, a newer write
  can still arrive. Klaviyo also processes both writes later, in its own order.
- **The application key.** A mark's cache key is a keyed hash of the address, so no address is in
  the cache in clear text. After `APP_KEY` changes, writes before and after the change are not
  linked.
- **Transactions.** `Queue` inside `db.Transaction` writes the marks and pushes the jobs after the
  commit; a rollback does neither. `Send` of a `Subscription` or an `Unsubscription` inside a
  transaction returns an error that names `Queue`, and sends nothing: on the `database` cache store
  its mark would join the transaction, and a rollback would erase a withdrawal that Klaviyo already
  has. Use `Queue` there, or `Send` after the commit.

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

## What a queued job stores

A job holds its item sealed with the application key (`crypt.EncryptString`), as the framework's
own mail and notification jobs do. In clear text it holds only the kind, your `Ref`, the job
options, the keyed debounce ID of a debounced profile, and the profile ID and list ID of a list job.
The private key is never in a job; it is read from the settings when the job runs.

- **Log context.** What your application put in the log context (`log.With`, `log.WithHidden`)
  travels in every job payload in clear text, as it does for every job. A job payload is at most
  about 700 KB, which leaves about 349 KB of SQS's 1 MiB for that context.
- **`APP_KEY` rotation.** List the old key in `APP_PREVIOUS_KEYS` and queued jobs still open. If the
  key is replaced with no previous key, queued jobs fail with `ErrUnreadable`; their `Failed` event
  still has the kind and the `Ref`.
- **Failed jobs.** `failed_jobs` keeps the sealed item until you delete it, for example with
  `queue:flush --hours 168`.

## Delivery events

The package dispatches three framework events. `Ref` is copied into each, so a listener can record
the outcome against your own row. Keep personal data out of `Ref`: it is in clear text in the job.
A listener may run more than once for the same item, so make each one idempotent.

| Event | When | Fields |
| --- | --- | --- |
| `Sent` | after each accepted request, from `Send` and from the job | `Kind`, `Ref`, `ProfileID` and `Created` (profiles), `ListID` (lists), `UniqueID` (events), `Queued` |
| `Failed` | when a queued job fails for good | `Kind`, `Ref`, `ProfileID`, `ListID`, `UniqueID`, `Error`, `Status`, `Retryable`, `Err` |
| `Superseded` | when a queued consent job leaves channels out | `Kind`, `Ref`, `Channels` |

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
  switch](#the-kill-switch), [What a queued job stores](#what-a-queued-job-stores) and [Delivery
  events](#delivery-events).

`Failed.Err` is the cause of a failed job. It is left out of JSON (`json:"-"`), so a listener that
logs the whole event prints no text of Klaviyo's answer. A listener that wants Klaviyo's fields
takes them with `errors.As(e.Err, &apiErr)`; `Detail` and the other fields can hold personal data,
so do not log them.

The framework's HTTP client logs each request at debug level: the method, the redacted URL and the
transport error. For a redirect that cannot be read, that line quotes Klaviyo's `Location` value.
Keep the HTTP client's debug level out of production logs.

## Fresh data on each attempt

A queued `Profile` carries the data of its `Queue` call. A job that fails with a 503 and waits can
run after a newer job for the same profile, and send older data over newer; debounce covers this
only while its entry lives. A job of your own can read the row on each attempt instead and call
`Send`, so every attempt sends the current data:

```go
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
```

A 429 or 503 that names a wait is released for that wait. A release does not check the retry
window: a job whose wait ends after `RetryFor` fails when the worker reserves it again, with no new
request. The package's own jobs fail such a job at once, with Klaviyo's answer as the cause.

This does not order writes: two such jobs for one profile on two workers can each read the row and
then deliver in either order. Strict order needs one job per profile at a time, for both the read
and the request, such as a queue with a single worker.

## The sync connection

On the `sync` connection `Queue` runs each job at once, and it differs from a queue in four ways:
every failure is a single attempt with no `failed_jobs` row (the job's `Failed` runs and `Queue`
returns the error); a 429 is returned, not waited out; inside `db.Transaction` the job runs at the
commit, so its error is reported and `Queue` returns nil; and nothing is debounced.
`Queue` stops at the first failure: the later items of the call are not run. A profile's list jobs
run inside the profile job, one after the other.

## The kill switch

`KLAVIYO_ENABLED=false` with a key stops sending while the key or the account is being fixed:

- Profiles and events are checked and dropped.
- Consent writes are kept. Their marks are written and `Queue` pushes their jobs. A worker under the
  switch fails every job with `ErrDisabled`, so the jobs wait in `failed_jobs`. Once the switch is
  off, `queue:retry` sends them, and the [marks](#the-order-of-consent-writes) leave out what a later
  opposite write superseded.
- `Send` of a consent write returns `ErrDisabled` after writing its mark: send it again later, or
  use `Queue`.
- On the sync connection a job runs at once, fails, and is kept nowhere.

No key is not the kill switch: the package is not configured, and nothing is marked, queued or
sent.

## HTTP client settings

Requests go through the framework's HTTP client, so your application's client defaults, such as
hooks and extra headers, reach them. The package sets three things on each request: the
`Content-Type` is `application/vnd.api+json`, a request is sent once (no client retries, the job
decides), and redirects are not followed, so the key never goes to another origin. Your hooks run
after the package's settings, so a hook that changes `Content-Type` wins; do not change it for
Klaviyo requests. A default attachment makes every write fail, because the framework refuses a
request that has both a body and attachments: put attachments on the requests that upload files.
`klaviyo:check` sends a `GET` with no body.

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

## Upgrading the API revision

The package is written for revision `2026-10-15` and sends it with every request. Klaviyo retires a
revision two years after its release. To move to a newer revision before a package release, set
`KLAVIYO_API_REVISION` to it. A revision earlier than `2026-10-15` stops the application at
startup: the request shapes, the event limits and `backfill` are those of the pinned revision.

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
