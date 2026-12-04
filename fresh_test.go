package klaviyo_test

import (
	"testing"
	"time"

	laravel "go.laravel.com"
	"go.laravel.com/db"
	"go.laravel.com/httpclienttest"
	"go.laravel.com/laraveltest"
	"go.laravel.com/queue"
)

// The job of the "Fresh data on each attempt" section in docs/operations.md, run on the database
// worker: it waits out a 429, and an invalid item or a partial answer fails it on its first attempt.
func TestFreshDataJob(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name   string
		email  string
		answer httpclienttest.Answer
		sent   int
		failed int
	}{
		{"a 429, then accepted", "zelda@example.org", httpclienttest.NewSequence(throttled("20"), imported(200)), 2, 0},
		{"an invalid item", "not an email", imported(200), 0, 1},
		{"a partial answer", "zelda@example.org", imported(200).WithHeader("X-Klaviyo-Partial-Failure", "phone_number"), 1, 1},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			jobs := laraveltest.OptionFunc(func(_ testing.TB, o *laravel.Options) { o.Jobs = append(o.Jobs, syncCustomer{}) })
			client, requests := workerApp(t, worker(), jobs)
			requests.Respond(apiURL, tc.answer)
			ctx := client.Context()
			if _, err := db.Exec(ctx, "create table customers (id integer primary key, email text not null, name text not null)"); err != nil {
				t.Fatal(err)
			}
			if _, err := db.Exec(ctx, "insert into customers (id, email, name) values (1, ?, 'Zelda')", tc.email); err != nil {
				t.Fatal(err)
			}
			if _, err := queue.Dispatch(ctx, syncCustomer{Customer: customer{ID: 1, Email: tc.email, Name: "Zelda"}}); err != nil {
				t.Fatal(err)
			}
			work(t, client)
			client.Travel(21 * time.Second)
			work(t, client)
			requests.AssertSentCount(tc.sent)
			client.AssertDatabaseCount("failed_jobs", tc.failed).AssertDatabaseCount("jobs", 0)
		})
	}
}
