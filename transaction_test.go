package klaviyo_test

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	laravel "go.laravel.com"
	"go.laravel.com/db"
	"go.laravel.com/db/sqlite"
	"go.laravel.com/httpclienttest"
	"go.laravel.com/laraveltest"
	"go.laravel.com/queue"

	klaviyo "github.com/f4llenz/laravel-klaviyo-go"
	"github.com/f4llenz/laravel-klaviyo-go/klaviyotest"
)

// plainApp is an application on a file database and the database queue without RefreshDatabase,
// so a transaction and its after-commit steps run as in production.
func plainApp(t *testing.T, env map[string]string, with ...laraveltest.Option) (*laraveltest.Client, *httpclienttest.Fake) {
	t.Helper()
	cfg := laraveltest.Config()
	cfg.Database.URL = "sqlite://" + filepath.Join(t.TempDir(), "app.sqlite")
	client := laraveltest.New(t, laravel.Options{Config: cfg, Drivers: []db.Driver{sqlite.Driver}, Packages: []laravel.Package{worker()}},
		append([]laraveltest.Option{laraveltest.Queue("database"), laraveltest.Env(env)}, with...)...)
	if err := queue.CreateTables(client.Context()); err != nil {
		t.Fatal(err)
	}
	return client, httpclienttest.New(client).PreventStrayRequests()
}

// jobCount returns the number of rows in the jobs table.
func jobCount(t *testing.T, client *laraveltest.Client) int {
	t.Helper()
	n, err := db.SelectOne[int](client.Context(), "select count(*) from jobs")
	if err != nil {
		t.Fatal(err)
	}
	return n
}

// In a real transaction, without the test harness's transaction around it: Send of a consent
// write is refused, and a failed Queue step is reported so that a later one still runs.
func TestRealTransactionWithoutRefreshDatabase(t *testing.T) {
	t.Parallel()
	store := newSharedStore()
	var log syncBuffer
	client, requests := plainApp(t, credentials, withCache(store), logTo(&log))
	requests.Respond(apiURL, accepted)
	store.fail.Store(true)
	var sendErr error
	err := db.Transaction(client.Context(), func(ctx context.Context) error {
		sendErr = klaviyo.Send(ctx, withdraw)
		return errors.Join(klaviyo.Queue(ctx, grant), klaviyo.Queue(ctx, withdraw))
	})
	if err != nil {
		t.Fatalf("Transaction: %v, want nil", err)
	}
	if sendErr == nil || !strings.Contains(sendErr.Error(), "use Queue") {
		t.Errorf("Send: %v, want the error that names Queue", sendErr)
	}
	if n := jobCount(t, client); n != 1 {
		t.Errorf("%d jobs, want 1: the withdrawal after the refused subscription", n)
	}
	if out := log.String(); !strings.Contains(out, "klaviyo: the consent mark could not be written to the cache") {
		t.Errorf("the subscription's error was not reported:\n%s", out)
	}
	requests.AssertNothingSent()
}

// RefreshDatabase runs the application on a transaction that is treated as committed: an
// after-commit step runs at once, inside it. There Send of a consent write is allowed, as after a
// real commit, and Queue returns the error of a job that runs inline.
func TestAfterCommitStepUnderRefreshDatabase(t *testing.T) {
	t.Parallel()
	client, requests := databaseApp(t, klaviyo.New())
	requests.Respond(unsubscribeURL, httpclienttest.Status(202))
	requests.Respond("a.klaviyo.com/api/events", klaviyoError(400, "invalid", "bad"))
	var sendErr, queueErr error
	err := db.Transaction(client.Context(), func(ctx context.Context) error {
		return db.AfterCommit(ctx, func(ctx context.Context) error {
			sendErr = klaviyo.Send(ctx, withdraw)
			queueErr = klaviyo.Queue(ctx, validEvent())
			return nil
		})
	})
	if err != nil {
		t.Fatal(err)
	}
	if sendErr != nil {
		t.Errorf("Send after the commit: %v, want nil", sendErr)
	}
	if api, ok := errors.AsType[*klaviyo.APIError](queueErr); !ok || api.Status != 400 {
		t.Errorf("Queue on the sync connection after the commit: %v, want the 400", queueErr)
	}
	requests.AssertSentCount(2)
}

// The refusal comes before the fake and before the no-key return: a test with the fake, and a run
// with no key, fail as production does.
func TestConsentSendInATransactionUnderTheFakeAndWithoutKey(t *testing.T) {
	t.Parallel()
	for name, env := range map[string]map[string]string{"fake": credentials, "no key": {"KLAVIYO_PRIVATE_API_KEY": ""}} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			client, requests := databaseApp(t, klaviyo.New(), laraveltest.Env(env))
			var fake *klaviyotest.Fake
			if name == "fake" {
				fake = klaviyotest.New(t, client)
			}
			var sendErr error
			if err := db.Transaction(client.Context(), func(ctx context.Context) error {
				sendErr = klaviyo.Send(ctx, withdraw)
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			if sendErr == nil || !strings.Contains(sendErr.Error(), "use Queue") {
				t.Errorf("Send: %v, want the error that names Queue", sendErr)
			}
			if fake != nil {
				fake.AssertNothingSent()
			}
			requests.AssertNothingSent()
		})
	}
}
