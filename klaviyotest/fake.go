// Package klaviyotest replaces sending to Klaviyo with a recorder in application tests.
package klaviyotest

import (
	"fmt"
	"strings"
	"sync"
	"testing"

	"go.laravel.com/laraveltest"

	klaviyo "github.com/f4llenz/laravel-klaviyo-go"
)

// Fake records the items an application hands to klaviyo.Send and klaviyo.Queue. Items are checked
// as the real path checks them, so an invalid item is still an error and is not recorded. A faked
// application sends no request, pushes no job and writes no consent mark.
type Fake struct {
	t        testing.TB
	mu       sync.Mutex
	recorded []Recorded
}

// Recorded is one item a Fake received.
type Recorded struct {
	Item   klaviyo.Item // as given, with an event's UniqueID and Time filled in
	Queued bool         // by Queue, not Send
}

// New installs a fake on the client's application and returns it. A second New on the same
// application fails t.
func New(t testing.TB, client *laraveltest.Client) *Fake {
	t.Helper()
	f := &Fake{t: t}
	if !klaviyo.From(client.Context()).Fake(f) {
		t.Fatalf("klaviyotest: the application already has a fake: call New once per application")
	}
	return f
}

// Record implements klaviyo.Recorder. It keeps a copy, so the caller's later changes do not reach
// the record.
func (f *Fake) Record(item klaviyo.Item, queued bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.recorded = append(f.recorded, Recorded{Item: clone(item), Queued: queued})
}

// Items returns copies of the recorded items, in the order they arrived.
func (f *Fake) Items() []Recorded {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]Recorded, len(f.recorded))
	for i, r := range f.recorded {
		out[i] = Recorded{Item: clone(r.Item), Queued: r.Queued}
	}
	return out
}

// Sent returns copies of the recorded items of type T, given to Send or Queue, in order.
func (f *Fake) Sent[T klaviyo.Item]() []T {
	var out []T
	for _, r := range f.Items() {
		if item, ok := r.Item.(T); ok {
			out = append(out, item)
		}
	}
	return out
}

// AssertSent fails the test unless an item of type T given to Send or Queue matches every match
// function.
func (f *Fake) AssertSent[T klaviyo.Item](match ...func(T) bool) *Fake {
	f.t.Helper()
	if count(f, false, match) == 0 {
		f.t.Errorf("klaviyotest: no sent or queued %s item matches; recorded: %s", name[T](), f.list())
	}
	return f
}

// AssertQueued fails the test unless an item of type T given to Queue matches every match
// function.
func (f *Fake) AssertQueued[T klaviyo.Item](match ...func(T) bool) *Fake {
	f.t.Helper()
	if count(f, true, match) == 0 {
		f.t.Errorf("klaviyotest: no queued %s item matches; recorded: %s", name[T](), f.list())
	}
	return f
}

// AssertNotSent fails the test if an item of type T given to Send or Queue matches every match
// function.
func (f *Fake) AssertNotSent[T klaviyo.Item](match ...func(T) bool) *Fake {
	f.t.Helper()
	if n := count(f, false, match); n > 0 {
		f.t.Errorf("klaviyotest: %d sent or queued %s items match, want none; recorded: %s", n, name[T](), f.list())
	}
	return f
}

// AssertCount fails the test unless n items were given to Send and Queue.
func (f *Fake) AssertCount(n int) *Fake {
	f.t.Helper()
	if got := len(f.Items()); got != n {
		f.t.Errorf("klaviyotest: %d items recorded, want %d; recorded: %s", got, n, f.list())
	}
	return f
}

// AssertNothingSent fails the test if any item was given to Send or Queue.
func (f *Fake) AssertNothingSent() *Fake {
	f.t.Helper()
	if got := len(f.Items()); got != 0 {
		f.t.Errorf("klaviyotest: %d items recorded, want none: %s", got, f.list())
	}
	return f
}

// count returns how many recorded items of type T match every function, among the queued ones
// only when queued is set.
func count[T klaviyo.Item](f *Fake, queued bool, match []func(T) bool) int {
	n := 0
	for _, r := range f.Items() {
		item, ok := r.Item.(T)
		if !ok || queued && !r.Queued {
			continue
		}
		if all(item, match) {
			n++
		}
	}
	return n
}

func all[T any](item T, match []func(T) bool) bool {
	for _, m := range match {
		if !m(item) {
			return false
		}
	}
	return true
}

// list names the recorded items by kind and Ref, for a failure message. It holds no email, phone
// or other field of an item.
func (f *Fake) list() string {
	items := f.Items()
	if len(items) == 0 {
		return "none"
	}
	names := make([]string, len(items))
	for i, r := range items {
		how := "sent"
		if r.Queued {
			how = "queued"
		}
		kind, ref := describe(r.Item)
		if ref == "" {
			ref = "without a Ref"
		}
		names[i] = fmt.Sprintf("%s %s (%s)", kind, ref, how)
	}
	return strings.Join(names, ", ")
}

// name returns the kind of the item type T.
func name[T klaviyo.Item]() klaviyo.Kind {
	var zero T
	kind, _ := describe(zero)
	return kind
}

// describe returns the kind and the Ref of an item.
func describe(item klaviyo.Item) (klaviyo.Kind, string) {
	switch item := item.(type) {
	case klaviyo.Profile:
		return klaviyo.KindProfile, item.Ref
	case klaviyo.Event:
		return klaviyo.KindEvent, item.Ref
	case klaviyo.Subscription:
		return klaviyo.KindSubscribe, item.Ref
	case klaviyo.Unsubscription:
		return klaviyo.KindUnsubscribe, item.Ref
	}
	return "item", ""
}

// clone returns a copy of an item that shares no map or slice with it.
func clone(item klaviyo.Item) klaviyo.Item {
	switch item := item.(type) {
	case klaviyo.Profile:
		return item.Clone()
	case klaviyo.Event:
		return item.Clone()
	case klaviyo.Subscription:
		return item.Clone()
	case klaviyo.Unsubscription:
		return item.Clone()
	}
	return item
}

var _ klaviyo.Recorder = (*Fake)(nil)
