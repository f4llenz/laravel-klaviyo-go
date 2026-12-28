# Operations

Details for the people who run an application with
[laravel-klaviyo-go](https://github.com/f4llenz/laravel-klaviyo-go). The [README](../README.md)
covers everyday use.

[The order of consent writes](#the-order-of-consent-writes) ·
[What a queued job stores](#what-a-queued-job-stores) · [The sync connection](#the-sync-connection) ·
[The kill switch](#the-kill-switch) · [Fresh data on each attempt](#fresh-data-on-each-attempt) ·
[HTTP client settings](#http-client-settings) · [Upgrading the API revision](#upgrading-the-api-revision)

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
- **Overlapping calls.** When a subscribe and an unsubscribe of one address run at the same time, the
  one that writes its mark last is the newer write. A subscribe does not write its mark over that of
  an unsubscribe that came while it was writing its marks: the unsubscribe is then the newer write,
  also when the subscribe waited for a lost connection to a `database` or `redis` store. The queued
  subscribe leaves the channel out when it runs, and `Send` leaves it out at once; both dispatch
  `Superseded`. A `Send` with no channel left makes no request and is not an error, also under the
  kill switch. An unsubscribe that loses its connection can write its mark again, above a subscribe
  that started later: when the order is not known, the withdrawal wins.
- **One request wide.** Between a job's check, or the mark of a `Send`, and Klaviyo's handling of the
  request, a newer write can still arrive. Klaviyo also processes both writes later, in its own order.
- **The application key.** A mark's cache key is a keyed hash of the address, so no address is in
  the cache in clear text. After `APP_KEY` changes, writes before and after the change are not
  linked.
- **Transactions.** `Queue` inside `db.Transaction` writes the marks and pushes the jobs after the
  commit; a rollback does neither. `Send` of a `Subscription` or an `Unsubscription` inside a
  transaction returns an error that names `Queue`, and sends nothing: on the `database` cache store
  its mark would join the transaction, and a rollback would erase a withdrawal that Klaviyo already
  has. Use `Queue` there, or `Send` after the commit.

## What a queued job stores

A job holds its item sealed with the application key (`crypt.EncryptString`), as the framework's
own mail and notification jobs do. In clear text it holds only the kind, your `Ref`, the job
options, the keyed debounce ID of a debounced profile, and the profile ID and list ID of a list job.
The private key is never in a job; it is read from the settings when the job runs.

- **Log context.** What your application put in the log context (`log.With`, `log.WithHidden`)
  travels in every job payload in clear text, as it does for every job. So does the language set with
  `lang.WithLocale`. A job payload is at most about 700 KB, which leaves about 349 KB of SQS's 1 MiB
  for that context.
- **`APP_KEY` rotation.** List the old key in `APP_PREVIOUS_KEYS` and queued jobs still open. If the
  key is replaced with no previous key, queued jobs fail with `ErrUnreadable`; their `Failed` event
  still has the kind and the `Ref`.
- **Failed jobs.** `failed_jobs` keeps the sealed item until you delete it, for example with
  `queue:flush --hours 168`.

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

## HTTP client settings

Requests go through the framework's HTTP client, so your application's client defaults, such as
hooks and extra headers, reach them. The package sets three things on each request: the
`Content-Type` is `application/vnd.api+json`, a request is sent once (no client retries, the job
decides), and redirects are not followed, so the key never goes to another origin. Your hooks run
after the package's settings, so a hook that changes `Content-Type` wins; do not change it for
Klaviyo requests. A default attachment makes every write fail, because the framework refuses a
request that has both a body and attachments: put attachments on the requests that upload files.
`klaviyo:check` sends a `GET` with no body.

## Upgrading the API revision

The package is written for revision `2026-10-15` and sends it with every request. Klaviyo retires a
revision two years after its release. To move to a newer revision before a package release, set
`KLAVIYO_API_REVISION` to it. A revision earlier than `2026-10-15` stops the application at
startup: the request shapes, the event limits and `backfill` are those of the pinned revision.
