package klaviyo

import (
	"cmp"
	"context"
	"encoding/json/v2"
	"errors"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	laravel "go.laravel.com"
	"go.laravel.com/crypt"
	"go.laravel.com/event"
	"go.laravel.com/queue"
)

// ErrUnreadable is the error of a job whose data cannot be read with the application's keys.
var ErrUnreadable = errors.New("klaviyo: the queued data cannot be read with the application key")

// Sync is the queued job: one item, or one list add of a profile. Its fields are the payload on
// the queue. The item is sealed with the application key; the kind, the Ref, a list job's two IDs,
// a debounced profile's keyed debounce ID and the options are in clear text. The options hold
// RetryFor, MaxErrors and Backoff, and DebounceFor and MaxWait for a debounced profile.
type Sync struct {
	Kind      Kind
	Ref       string
	Key       string        `json:",omitzero"` // a debounced profile: its debounce ID
	Sealed    string        `json:",omitzero"` // the item, encrypted with the application key
	ProfileID string        `json:",omitzero"` // a list job: the profile to add
	ListID    string        `json:",omitzero"` // a list job: the list
	Options   queue.Options // from the settings at Queue time; see Queue
}

// JobName implements the framework's job naming. The name is stable across releases.
func (Sync) JobName() string { return "klaviyo.sync" }

// JobOptions returns the options the job was queued with.
func (j Sync) JobOptions() queue.Options { return j.Options }

// DebounceID returns the debounce ID of a debounced profile job, and "" for any other job. The
// worker drops a waiting job when a newer one with the same ID was queued.
func (j Sync) DebounceID() string { return j.Key }

// debounceID returns the debounce ID of a profile: a keyed hash of the type and the text of its
// first identifier, so no address is stored in clear text. The email is lowercased.
func debounceID(ctx context.Context, p Profile) (string, error) {
	kind, who := "id", p.ID
	switch {
	case who != "":
	case p.Email != "":
		kind, who = "email", strings.ToLower(p.Email)
	case p.Phone != "":
		kind, who = "phone", p.Phone
	default:
		kind, who = "external", p.ExternalID
	}
	return keyedID(ctx, "klaviyo.profile", kind, who)
}

// options returns the options of a job queued now.
func (cfg Config) options() queue.Options {
	return queue.Options{RetryFor: cfg.RetryFor, MaxErrors: cfg.MaxErrors, Backoff: slices.Clone(cfg.Backoff)}
}

// Handle makes the job's one request, then, for a profile, queues one job for each of its lists.
func (j Sync) Handle(ctx context.Context) error {
	c := From(ctx)
	cfg := c.Config()
	if !cfg.Enabled {
		return queue.Fail(ErrDisabled)
	}
	if j.Kind == KindList {
		if err := c.addToList(ctx, cfg, j.ProfileID, j.ListID); err != nil {
			return c.settle(ctx, &syncError{ProfileID: j.ProfileID, Err: err})
		}
		dispatch(ctx, Sent{Kind: KindList, Ref: j.Ref, ProfileID: j.ProfileID, ListID: j.ListID, Queued: true})
		return nil
	}
	st, err := j.open(ctx)
	if err != nil {
		return err
	}
	if consentKind(st.Kind) {
		dropped, err := supersede(ctx, &st)
		if err != nil {
			return err
		}
		if len(dropped) > 0 {
			dispatch(ctx, Superseded{Kind: j.Kind, Ref: j.Ref, Channels: dropped})
			if !st.anyChannel() {
				return queue.Delete()
			}
		}
	}
	rc, err := c.deliver(ctx, cfg, st)
	if err != nil {
		return c.settle(ctx, &syncError{ProfileID: rc.profileID, UniqueID: st.uniqueID(), Err: err})
	}
	dispatch(ctx, Sent{Kind: j.Kind, Ref: j.Ref, ProfileID: rc.profileID, Created: rc.created, UniqueID: st.uniqueID(), Queued: true})
	return j.pushLists(ctx, rc.profileID, st.lists())
}

// pushLists queues one job for each list of a stored profile, on this attempt's connection and
// queue, so that a throttled list add waits alone and the upsert is not repeated. One push per
// list tells which lists have a job.
func (j Sync) pushLists(ctx context.Context, profileID string, lists []string) error {
	a := queue.AttemptOf(ctx)
	options := j.Options
	options.DebounceFor, options.MaxWait = 0, 0
	for i, list := range lists {
		job := Sync{Kind: KindList, Ref: j.Ref, ProfileID: profileID, ListID: list, Options: options}
		if _, err := queue.OnConnection(a.Connection()).OnQueue(a.Queue()).Dispatch(ctx, job); err != nil {
			if !queue.From(ctx).Delays(a.Connection()) {
				// The connection ran the list job in place: this is its error, and it reported it.
				return &childError{err: err}
			}
			// The upsert is done, so this job must not run again over a newer write.
			return queue.Fail(&ListPushError{ProfileID: profileID, ListIDs: slices.Clone(lists[i:]), err: err})
		}
	}
	return nil
}

// open decrypts and decodes the job's item.
func (j Sync) open(ctx context.Context) (stored, error) {
	raw, err := crypt.DecryptString(ctx, j.Sealed)
	switch {
	case errors.Is(err, crypt.ErrInvalidPayload), errors.Is(err, crypt.ErrInvalidMAC), errors.Is(err, crypt.ErrDecrypt):
		return stored{}, queue.Fail(ErrUnreadable)
	case err != nil:
		// The key is missing in this process; another attempt may have it.
		return stored{}, &failure{text: "klaviyo: the application key is not available", cause: err, retry: true}
	}
	var st stored
	if json.Unmarshal([]byte(raw), &st) != nil || st.Kind != j.Kind || !st.complete() {
		return stored{}, queue.Fail(ErrUnreadable)
	}
	return st, nil
}

// complete reports whether the stored form holds the part of its kind.
func (st stored) complete() bool {
	switch st.Kind {
	case KindProfile:
		return st.Profile != nil
	case KindEvent:
		return st.Event != nil
	case KindSubscribe:
		return st.Subscribe != nil
	case KindUnsubscribe:
		return st.Unsubscribe != nil
	}
	return false
}

// anyChannel reports whether a stored consent item still names a channel.
func (st stored) anyChannel() bool {
	channels, _ := st.channels()
	return len(channels) > 0
}

// maxWait is the longest wait a job asks the worker for. SQS hides a received message for at most
// 12 hours less the time it was held, so a longer wait would come back early there; Klaviyo's
// windows are one second and one minute, so a longer value is not a real wait.
const maxWait = 12*time.Hour - time.Minute

// settle turns a delivery error into what Handle returns. On a connection that delays jobs, a
// throttle, and a 503 that names a time, become a wait error: the worker releases the job for the
// wait without counting an error, or fails it when the wait ends after the RetryFor the job was
// queued with. On the sync connection the error is returned as it is.
func (c *Client) settle(ctx context.Context, err error) error {
	switch classOf(err) {
	case classThrottle, classWait:
		if !queue.From(ctx).Delays(queue.AttemptOf(ctx).Connection()) {
			return err
		}
		api, _ := errors.AsType[*APIError](err)
		delay := 15 * time.Second // a 429 without a valid Retry-After
		if api.waitAsked {
			delay = api.RetryAfter
		}
		if api.Status == http.StatusServiceUnavailable {
			delay = max(delay, time.Minute) // an outage: never once a second
		}
		if delay > maxWait { // checked before the sum, so the sum cannot overflow
			return queue.Fail(err)
		}
		if delay += c.jitter(); delay > maxWait {
			return queue.Fail(err)
		}
		return &waitError{seconds: max(int64((delay+time.Second-1)/time.Second), 1), err: err}
	case classRetry:
		return err
	}
	return queue.Fail(err)
}

// waitError asks the worker to run the job again after a wait. The worker's rate-limit rule
// releases an error with StatusCode 429 and a Retry-After header. It is created only in the job,
// on a connection that delays jobs, and never reaches a caller of Send or Queue: a web handler
// would answer with its status.
type waitError struct {
	seconds int64
	err     error
}

func (e *waitError) Error() string   { return e.err.Error() }
func (e *waitError) Unwrap() error   { return e.err }
func (e *waitError) StatusCode() int { return http.StatusTooManyRequests }
func (e *waitError) Header() http.Header {
	return http.Header{"Retry-After": []string{strconv.FormatInt(e.seconds, 10)}}
}

// syncError is a failed request of a job, with what the job knew of its item. It prints as its
// cause.
type syncError struct {
	ProfileID string
	UniqueID  string
	Err       error
}

func (e *syncError) Error() string { return e.Err.Error() }
func (e *syncError) Unwrap() error { return e.Err }

// childError is the error of a list job that the sync connection ran inside its profile job. The
// list job dispatched its own Failed event, so the profile job's Failed method dispatches nothing.
type childError struct{ err error }

func (e *childError) Error() string { return e.err.Error() }
func (e *childError) Unwrap() error { return e.err }

// ListPushError is the error of a queued profile that Klaviyo stored and whose list jobs could
// not all be queued. The profile job is not run again, so the upsert is never repeated over a
// newer write: add the lists with Profile{ID: ProfileID, Lists: ListIDs}.
type ListPushError struct {
	ProfileID string
	ListIDs   []string // the lists that have no job, in the profile's order
	err       error
}

func (e *ListPushError) Error() string {
	return "klaviyo: the profile was stored, and the jobs for its lists could not be queued"
}

// Unwrap returns the queue's error.
func (e *ListPushError) Unwrap() error { return e.err }

// Failed dispatches the Failed event of a job that failed for good. It needs no data of the item:
// the kind and the Ref are in clear text.
func (j Sync) Failed(ctx context.Context, err error) error {
	if _, ok := errors.AsType[*childError](err); ok {
		return nil
	}
	f := Failed{Kind: j.Kind, Ref: j.Ref, ProfileID: j.ProfileID, ListID: j.ListID, Error: err.Error(), Retryable: classOf(err) != classPermanent, Err: err}
	if se, ok := errors.AsType[*syncError](err); ok {
		f.ProfileID, f.UniqueID, f.Err = cmp.Or(f.ProfileID, se.ProfileID), se.UniqueID, se.Err
	}
	if lp, ok := errors.AsType[*ListPushError](err); ok {
		// The upsert was accepted: the job must not run again, whatever stopped the push.
		f.ProfileID, f.Err, f.Retryable = lp.ProfileID, lp, false
	}
	if api, ok := errors.AsType[*APIError](err); ok {
		f.Status = api.Status
	}
	dispatch(ctx, f)
	return nil
}

// dispatch dispatches a delivery event from the job. A listener's error is reported and does not
// change the delivery's outcome: the request was made.
func dispatch(ctx context.Context, e any) {
	if err := event.Dispatch(ctx, e); err != nil {
		laravel.Report(ctx, err)
	}
}
