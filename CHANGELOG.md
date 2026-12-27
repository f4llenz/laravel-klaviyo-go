# Changelog

All notable changes will be documented here.

## v0.3.0 - 2026-12-27

- Requires Laravel Go `go.laravel.com v0.7.0` (was `v0.4.0`). No API change in this package, and it
  reads the jobs that v0.2.0 queued. The README says to use v0.2.0 on Laravel Go `v0.4.0`. Before you
  deploy, read the framework's upgrade guide: with SQS, a set `SQS_REGION` now chooses the region.
- Documents framework changes that reach queued items: a job payload also holds the language set with
  `lang.WithLocale`, in clear text; and when a database connection drops, the framework repeats the
  write, so a `database` queue can hold a job twice and a consent mark can be written again.

## v0.2.0 - 2026-12-18

- Requires Laravel Go `go.laravel.com v0.4.0` (was `v0.2.0`). No API change in this package. The
  README says to use v0.1.1 on Laravel Go `v0.2.0`.
- Requires `golang.org/x/net v0.64.0`, which fixes GO-2026-7051 (excessive CPU in IDNA processing,
  reached through the HTTP client).

## v0.1.1 - 2026-12-04

- Documentation only. The README links the Rust package and is shorter: the order of consent
  writes, what a queued job stores, the sync connection, the kill switch, fresh data on each
  attempt, HTTP client settings and the API revision move to `docs/operations.md`, with a summary
  left in the README.

## v0.1.0 - 2026-12-03

- First release, for Laravel Go `v0.2.0` and Klaviyo API revision `2026-10-15`. `Send` writes
  profiles, events, subscriptions and unsubscriptions to Klaviyo now, and `Queue` sends them from
  the `klaviyo.sync` job, with a retry window, waits for Klaviyo's `Retry-After`, one job per list
  add, and items sealed with the application key. Consent marks in the cache stop a late consent
  job after a newer opposite write. Adds per-profile debounce, the `Sent`, `Failed` and
  `Superseded` events, the `klaviyotest` fake and the `klaviyo:check` command.
