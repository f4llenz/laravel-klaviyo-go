package klaviyotest_test

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	laravel "go.laravel.com"
	"go.laravel.com/cache"
	"go.laravel.com/httpclienttest"
	"go.laravel.com/laraveltest"
	"go.laravel.com/queuetest"

	klaviyo "github.com/f4llenz/laravel-klaviyo-go"
	"github.com/f4llenz/laravel-klaviyo-go/klaviyotest"
)

const (
	testKey  = "pk_SECRET-91zq~key"
	piiEmail = "zelda.quux@example.org"
	piiPhone = "+447700900123"
	piiFirst = "Zelda~Quux"
)

var (
	credentials = map[string]string{"KLAVIYO_PRIVATE_API_KEY": testKey}
	sentinels   = []string{testKey, "SECRET-91zq", piiEmail, "zelda", "7700900123", piiFirst}
	yes         = klaviyo.Consent{Given: true}
)

// writeStore is the memory store under another type; it records the keys written to it.
type writeStore struct {
	*cache.MemoryStore
	mu   sync.Mutex
	keys []string
}

func (s *writeStore) note(key string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.keys = append(s.keys, key)
}

func (s *writeStore) Put(ctx context.Context, key string, value []byte, ttl time.Duration) error {
	s.note(key)
	return s.MemoryStore.Put(ctx, key, value, ttl)
}

func (s *writeStore) CompareAndSwap(ctx context.Context, key string, old, value []byte, ttl time.Duration) (bool, error) {
	s.note(key)
	return s.MemoryStore.CompareAndSwap(ctx, key, old, value, ttl)
}

func (s *writeStore) written() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.keys)
}

// newApp boots an application with the package on the default sync queue, and fakes for HTTP
// requests and queued jobs.
func newApp(t *testing.T, env map[string]string) (*laraveltest.Client, *httpclienttest.Fake, *queuetest.Fake, *writeStore) {
	t.Helper()
	store := &writeStore{MemoryStore: cache.NewMemoryStore()}
	client := laraveltest.New(t, laravel.Options{Packages: []laravel.Package{klaviyo.New()}, Cache: store}, laraveltest.Env(env))
	return client, httpclienttest.New(client).PreventStrayRequests(), queuetest.New(client), store
}

func profile(ref string) klaviyo.Profile {
	return klaviyo.Profile{Ref: ref, Email: piiEmail, Phone: piiPhone, FirstName: piiFirst, Lists: []string{"LIST1"}}
}

func event(ref string) klaviyo.Event {
	return klaviyo.Event{Ref: ref, Metric: "Placed Order", Email: piiEmail, Properties: map[string]any{
		"items": []any{map[string]any{"sku": "A-1"}}, "shipping": map[string]any{"city": "Leeds"},
	}}
}

func subscription(ref string) klaviyo.Subscription {
	return klaviyo.Subscription{Ref: ref, Email: piiEmail, Phone: piiPhone, EmailMarketing: yes, SMSMarketing: yes}
}

func unsubscription(ref string) klaviyo.Unsubscription {
	return klaviyo.Unsubscription{Ref: ref, Email: piiEmail, EmailMarketing: true}
}

func TestRecordsSendAndQueue(t *testing.T) {
	t.Parallel()
	client, requests, jobs, store := newApp(t, credentials)
	fake := klaviyotest.New(t, client)
	ctx := client.Context()
	if err := klaviyo.Send(ctx, profile("p-1"), subscription("s-1")); err != nil {
		t.Fatal(err)
	}
	if err := klaviyo.Queue(ctx, event("e-1"), unsubscription("u-1")); err != nil {
		t.Fatal(err)
	}
	requests.AssertNothingSent()
	jobs.AssertNothingPushed()
	if keys := store.written(); len(keys) != 0 {
		t.Errorf("the fake wrote to the cache: %q", keys)
	}
	got := fake.Items()
	if len(got) != 4 || got[0].Queued || got[1].Queued || !got[2].Queued || !got[3].Queued {
		t.Fatalf("Items = %+v, want two sent, then two queued", got)
	}
	if p, ok := got[0].Item.(klaviyo.Profile); !ok || p.Ref != "p-1" || p.Email != piiEmail {
		t.Errorf("first record %+v, want the profile as given", got[0].Item)
	}
	if e, ok := got[2].Item.(klaviyo.Event); !ok || e.UniqueID == "" || e.Time.IsZero() {
		t.Errorf("event record %+v, want UniqueID and Time filled in", got[2].Item)
	}
	fake.AssertCount(4).
		AssertSent(func(p klaviyo.Profile) bool { return p.Ref == "p-1" }).
		AssertSent[klaviyo.Subscription]().
		AssertQueued(func(e klaviyo.Event) bool { return e.Ref == "e-1" }).
		AssertQueued(func(u klaviyo.Unsubscription) bool { return u.EmailMarketing }).
		AssertNotSent(func(p klaviyo.Profile) bool { return p.Ref == "other" })
}

func TestRecordsWithoutKeyAndUnderTheKillSwitch(t *testing.T) {
	t.Parallel()
	for name, env := range map[string]map[string]string{
		"no key":          nil,
		"KLAVIYO_ENABLED": {"KLAVIYO_PRIVATE_API_KEY": testKey, "KLAVIYO_ENABLED": "false"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			client, requests, jobs, store := newApp(t, env)
			fake := klaviyotest.New(t, client)
			for _, call := range []func(context.Context, ...klaviyo.Item) error{klaviyo.Send, klaviyo.Queue} {
				if err := call(client.Context(), profile("p"), subscription("s"), unsubscription("u")); err != nil {
					t.Fatalf("%v, want nil", err)
				}
			}
			fake.AssertCount(6).AssertQueued[klaviyo.Subscription]().AssertQueued[klaviyo.Profile]()
			requests.AssertNothingSent()
			jobs.AssertNothingPushed()
			if keys := store.written(); len(keys) != 0 {
				t.Errorf("the fake wrote to the cache: %q", keys)
			}
		})
	}
}

func TestInvalidItemsAreNotRecorded(t *testing.T) {
	t.Parallel()
	client, _, _, _ := newApp(t, credentials)
	fake := klaviyotest.New(t, client)
	ctx := client.Context()
	bad := profile("bad")
	bad.Email = "not an email"
	p := profile("pointer")
	for name, items := range map[string][]klaviyo.Item{
		"invalid": {profile("ok"), bad},
		"nil":     {profile("ok"), nil},
		"pointer": {profile("ok"), &p},
	} {
		for _, call := range []func(context.Context, ...klaviyo.Item) error{klaviyo.Send, klaviyo.Queue} {
			var itemErr *klaviyo.ItemError
			if err := call(ctx, items...); !errors.As(err, &itemErr) || itemErr.Index != 1 {
				t.Errorf("%s: %v, want an *ItemError for item 1", name, err)
			}
		}
	}
	fake.AssertNothingSent()
}

func TestRecordsAreCopies(t *testing.T) {
	t.Parallel()
	client, _, _, _ := newApp(t, credentials)
	fake := klaviyotest.New(t, client)
	p := profile("p")
	p.Properties = map[string]any{"plan": "pro"}
	e := event("e")
	if err := klaviyo.Queue(client.Context(), p, e); err != nil {
		t.Fatal(err)
	}

	// The caller changes its items after the call.
	p.Properties["plan"] = "changed"
	p.Lists[0] = "changed"
	e.Properties["shipping"].(map[string]any)["city"] = "changed"
	e.Properties["items"].([]any)[0] = "changed"

	// The test changes what it read.
	read := fake.Items()
	rp, re := read[0].Item.(klaviyo.Profile), read[1].Item.(klaviyo.Event)
	rp.Properties["plan"] = "changed"
	rp.Lists[0] = "changed"
	re.Properties["shipping"].(map[string]any)["city"] = "changed"
	re.Properties["items"].([]any)[0] = "changed"
	sent := fake.Sent[klaviyo.Profile]()
	sent[0].Lists[0] = "changed"

	gp, ge := fake.Sent[klaviyo.Profile]()[0], fake.Sent[klaviyo.Event]()[0]
	if gp.Properties["plan"] != "pro" || gp.Lists[0] != "LIST1" {
		t.Errorf("the profile record changed: %+v", gp)
	}
	if ge.Properties["shipping"].(map[string]any)["city"] != "Leeds" || ge.Properties["items"].([]any)[0].(map[string]any)["sku"] != "A-1" {
		t.Errorf("the event record changed: %+v", ge.Properties)
	}
}

func TestRecordCopiesWhatItIsGiven(t *testing.T) {
	t.Parallel()
	client, _, _, _ := newApp(t, credentials)
	fake := klaviyotest.New(t, client)
	p := profile("p")
	fake.Record(p, false)
	p.Lists[0] = "changed"
	if got := fake.Sent[klaviyo.Profile]()[0].Lists[0]; got != "LIST1" {
		t.Errorf("the record holds %q after the caller's change", got)
	}
}

func TestSentReturnsOneType(t *testing.T) {
	t.Parallel()
	client, _, _, _ := newApp(t, credentials)
	fake := klaviyotest.New(t, client)
	if err := klaviyo.Send(client.Context(), profile("p-1"), event("e-1"), profile("p-2"), subscription("s-1")); err != nil {
		t.Fatal(err)
	}
	profiles := fake.Sent[klaviyo.Profile]()
	if len(profiles) != 2 || profiles[0].Ref != "p-1" || profiles[1].Ref != "p-2" {
		t.Errorf("Sent[Profile] = %+v, want p-1 and p-2", profiles)
	}
	if n := len(fake.Sent[klaviyo.Unsubscription]()); n != 0 {
		t.Errorf("Sent[Unsubscription] has %d items, want none", n)
	}
}

// stubTB records failures instead of failing the test.
type stubTB struct {
	testing.TB
	mu     sync.Mutex
	failed []string
}

func (s *stubTB) Helper() {}

func (s *stubTB) Errorf(format string, args ...any) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.failed = append(s.failed, fmt.Sprintf(format, args...))
}

func (s *stubTB) Fatalf(format string, args ...any) { s.Errorf(format, args...) }

func (s *stubTB) failures() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.failed)
}

func TestAssertions(t *testing.T) {
	t.Parallel()
	isA := func(p klaviyo.Profile) bool { return p.Ref == "a" }
	isZ := func(p klaviyo.Profile) bool { return p.Ref == "z" }
	isB := func(s klaviyo.Subscription) bool { return s.Ref == "b" }
	tests := []struct {
		name   string
		assert func(f *klaviyotest.Fake)
		fails  bool
	}{
		{"AssertSent passes", func(f *klaviyotest.Fake) { f.AssertSent(isA) }, false},
		{"AssertSent with no match function passes", func(f *klaviyotest.Fake) { f.AssertSent[klaviyo.Profile]() }, false},
		{"AssertSent fails", func(f *klaviyotest.Fake) { f.AssertSent(isZ) }, true},
		{"AssertSent fails for another type", func(f *klaviyotest.Fake) { f.AssertSent[klaviyo.Event]() }, true},
		{"AssertSent needs every match function", func(f *klaviyotest.Fake) { f.AssertSent(isA, isZ) }, true},
		{"AssertSent counts queued items", func(f *klaviyotest.Fake) { f.AssertSent(isB) }, false},
		{"AssertQueued passes", func(f *klaviyotest.Fake) { f.AssertQueued(isB) }, false},
		{"AssertQueued fails for a sent item", func(f *klaviyotest.Fake) { f.AssertQueued(isA) }, true},
		{"AssertNotSent passes", func(f *klaviyotest.Fake) { f.AssertNotSent(isZ) }, false},
		{"AssertNotSent passes for another type", func(f *klaviyotest.Fake) { f.AssertNotSent[klaviyo.Unsubscription]() }, false},
		{"AssertNotSent fails", func(f *klaviyotest.Fake) { f.AssertNotSent(isA) }, true},
		{"AssertCount passes", func(f *klaviyotest.Fake) { f.AssertCount(2) }, false},
		{"AssertCount fails", func(f *klaviyotest.Fake) { f.AssertCount(3) }, true},
		{"AssertNothingSent fails", func(f *klaviyotest.Fake) { f.AssertNothingSent() }, true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			client, _, _, _ := newApp(t, credentials)
			stub := &stubTB{TB: t}
			fake := klaviyotest.New(stub, client)
			if err := klaviyo.Send(client.Context(), profile("a")); err != nil {
				t.Fatal(err)
			}
			if err := klaviyo.Queue(client.Context(), subscription("b")); err != nil {
				t.Fatal(err)
			}
			tc.assert(fake)
			failures := stub.failures()
			if tc.fails != (len(failures) > 0) {
				t.Fatalf("failures %q, want a failure: %v", failures, tc.fails)
			}
			if !tc.fails {
				return
			}
			if !strings.Contains(failures[0], "profile a (sent), subscribe b (queued)") {
				t.Errorf("failure %q, want the recorded kinds and Refs", failures[0])
			}
			for _, s := range sentinels {
				if strings.Contains(strings.ToLower(failures[0]), strings.ToLower(s)) {
					t.Errorf("failure %q holds %q", failures[0], s)
				}
			}
		})
	}

	t.Run("AssertNothingSent passes", func(t *testing.T) {
		t.Parallel()
		client, _, _, _ := newApp(t, credentials)
		stub := &stubTB{TB: t}
		klaviyotest.New(stub, client).AssertNothingSent().AssertCount(0)
		if f := stub.failures(); len(f) != 0 {
			t.Errorf("failures %q", f)
		}
	})

	t.Run("an item without a Ref", func(t *testing.T) {
		t.Parallel()
		client, _, _, _ := newApp(t, credentials)
		stub := &stubTB{TB: t}
		fake := klaviyotest.New(stub, client)
		if err := klaviyo.Queue(client.Context(), unsubscription("")); err != nil {
			t.Fatal(err)
		}
		fake.AssertNothingSent()
		if f := stub.failures(); len(f) != 1 || !strings.Contains(f[0], "unsubscribe without a Ref (queued)") {
			t.Errorf("failures %q", f)
		}
	})
}

func TestSecondNewFails(t *testing.T) {
	t.Parallel()
	client, _, _, _ := newApp(t, credentials)
	klaviyotest.New(t, client)
	stub := &stubTB{TB: t}
	klaviyotest.New(stub, client)
	if f := stub.failures(); len(f) != 1 || !strings.Contains(f[0], "already has a fake") {
		t.Errorf("failures %q, want one about the existing fake", f)
	}
}

func TestApplicationsStaySeparate(t *testing.T) {
	t.Parallel()
	for _, ref := range []string{"first", "second"} {
		t.Run(ref, func(t *testing.T) {
			t.Parallel()
			client, _, _, _ := newApp(t, credentials)
			fake := klaviyotest.New(t, client)
			for range 20 {
				if err := klaviyo.Queue(client.Context(), profile(ref)); err != nil {
					t.Fatal(err)
				}
			}
			fake.AssertCount(20).AssertNotSent(func(p klaviyo.Profile) bool { return p.Ref != ref })
		})
	}
}
