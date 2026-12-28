package klaviyo

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	laravel "go.laravel.com"
	"go.laravel.com/crypt"
	"go.laravel.com/db"
	"go.laravel.com/event"
	"go.laravel.com/httpclient"
	"go.laravel.com/queue"
)

// Send sends the items to Klaviyo now, in order: one request for each item, and one more for each
// list of a Profile. It returns the first error; the items before it stay sent. An invalid item is
// an *ItemError and nothing is sent.
//
// Under a fake (klaviyotest) Send checks the items and records them, and sends and marks nothing.
// Without a private key Send checks the items and sends nothing. Under the kill switch (a key and
// KLAVIYO_ENABLED=false) profiles and events are checked and dropped, and a Subscription or an
// Unsubscription ends the call with ErrDisabled: the consent write is still to be sent.
//
// An event without a UniqueID gets one for this call only: a caller that may repeat a call after
// an error sets Event.UniqueID itself, so that Klaviyo drops the events it already has.
//
// A Subscription or an Unsubscription first writes the consent mark of each of its channels in the
// application's cache, also under the kill switch, so that a queued write of the other kind that
// runs later leaves those channels out. The mark stays when the request fails. A Subscription whose
// mark cannot be written is refused with the cache's error as cause; an Unsubscription is sent, and
// the cache's error is reported. A Subscription leaves out each channel for which an
// Unsubscription wrote its mark while the Subscription was writing its own, and dispatches
// Superseded; with no channel left it makes no request, and that is not an error.
//
// Inside a database transaction use Queue: the framework holds Sent listeners until the commit,
// so their errors cannot reach Send's caller. A Subscription or an Unsubscription is refused there:
// its mark would roll back with the transaction after Klaviyo has the write.
func Send(ctx context.Context, items ...Item) error {
	c := From(ctx)
	cfg := c.Config()
	ps, err := prepare(ctx, items)
	if err != nil {
		return err
	}
	if inTransaction(ctx) && slices.ContainsFunc(ps, func(p prepared) bool { return consentKind(p.st.Kind) }) {
		return errConsentInTransaction
	}
	if c.recorded(ps, false) || cfg.PrivateKey == "" {
		return nil
	}
	var listeners error
	notify := func(e any) {
		if err := event.Dispatch(ctx, e); err != nil {
			listeners = errors.Join(listeners, err)
		}
	}
	for _, p := range ps {
		if !cfg.Enabled && !consentKind(p.st.Kind) {
			continue // the kill switch drops what is not a consent write
		}
		// A consent write is marked before its request, so that a queued opposite write that runs
		// later leaves its channels out. The mark stays whatever happens next.
		_, overtaken, err := claim(ctx, p.st)
		for _, ch := range overtaken {
			p.st.leaveOut(ch)
		}
		if err == nil && (len(overtaken) == 0 || p.st.anyChannel()) {
			err = ErrDisabled
			if cfg.Enabled {
				err = c.sendOne(ctx, cfg, p.st, notify)
			}
		}
		if len(overtaken) > 0 {
			notify(Superseded{Kind: p.st.Kind, Ref: p.st.ref(), Channels: overtaken})
		}
		if err != nil {
			if listeners != nil {
				return errors.Join(err, &DispatchError{Err: listeners})
			}
			return err
		}
	}
	if listeners != nil {
		return &DispatchError{Err: listeners}
	}
	return nil
}

// Queue checks the items and pushes one Sync job for each onto the queue. A job holds its item
// sealed with the application key; the private key is read when it runs. An invalid item is an
// *ItemError and nothing is queued.
//
// Under a fake (klaviyotest) Queue checks the items and records them, and queues and marks nothing.
// Without a private key Queue checks the items and queues nothing. Under the kill switch profiles
// and events are checked and dropped, and the jobs of a Subscription or an Unsubscription are
// pushed: a worker under the switch fails them with ErrDisabled, and queue:retry sends them once
// the switch is off.
//
// The consent marks of a Subscription or an Unsubscription are written just before the push, and
// the job carries their generations: when it runs, it leaves out each channel for which the
// application has since made a write of the other kind, and dispatches Superseded. A Subscription
// whose mark cannot be written is refused and nothing is pushed; an Unsubscription is pushed and
// the cache's error is reported.
//
// With Config.Debounce set, the job of a Profile waits that long, and a newer Queue call for the
// same profile, found by its first identifier (ID, email, phone, external ID), replaces it. Use it
// only when every call sends the whole profile: a replaced job is dropped without an event.
//
// Inside a database transaction the marks are written and the jobs pushed after the commit, and a
// rollback writes and pushes nothing. An error at the commit is reported with laravel.Report and
// not returned, and the application's later after-commit steps still run. A push that fails partway may have queued the earlier items of the call. On the sync
// connection each job runs at once, and Queue returns the first job's error and runs no later job.
func Queue(ctx context.Context, items ...Item) error {
	c := From(ctx)
	cfg := c.Config()
	ps, err := prepare(ctx, items)
	if err != nil || c.recorded(ps, true) || cfg.PrivateKey == "" {
		return err
	}
	if !cfg.Enabled {
		ps = slices.DeleteFunc(ps, func(p prepared) bool { return !consentKind(p.st.Kind) })
		if len(ps) == 0 {
			return nil
		}
	}
	if cfg.Connection != "" {
		if err := queue.From(ctx).CheckConnection(cfg.Connection); err != nil {
			return fmt.Errorf("klaviyo: the queue connection (KLAVIYO_QUEUE_CONNECTION) %q can't be used: %w", cfg.Connection, err)
		}
	}
	if _, err := crypt.From(ctx); err != nil {
		return err
	}
	keys := make([]string, len(ps))
	for i, p := range ps {
		if p.st.Kind == KindProfile && cfg.Debounce > 0 {
			if keys[i], err = debounceID(ctx, *p.st.Profile); err != nil {
				return err
			}
		}
	}
	deferred := inTransaction(ctx)
	return db.AfterCommit(ctx, func(ctx context.Context) error {
		err := push(ctx, cfg, ps, keys)
		if err != nil && deferred {
			// The framework stops at the first failed after-commit step, which would skip a
			// withdrawal queued later in the same transaction.
			laravel.Report(ctx, err)
			return nil
		}
		return err
	})
}

// inTransaction reports whether ctx is inside a database transaction that db.AfterCommit waits for:
// one that db.Outside leaves. A test harness's committed transaction, which runs after-commit work
// at once and which Outside cannot leave, is not one.
func inTransaction(ctx context.Context) bool {
	return db.InTransaction(ctx) && db.From(ctx) != db.From(db.Outside(ctx))
}

// push writes the marks of the consent items, seals each item into its job and pushes the jobs.
func push(ctx context.Context, cfg Config, ps []prepared, keys []string) error {
	var err error
	jobs := make([]any, len(ps))
	for i, p := range ps {
		if consentKind(p.st.Kind) {
			// The marks are written here, at the commit, and the generations go into the seal.
			// A job leaves out what was overtaken when it runs.
			if p.st.Gen, _, err = claim(ctx, p.st); err != nil {
				return err
			}
			if p.raw, err = json.Marshal(p.st, json.Deterministic(true)); err != nil {
				return &failure{text: "klaviyo: the item could not be encoded", cause: err}
			}
		}
		sealed, err := crypt.EncryptString(ctx, string(p.raw))
		if err != nil {
			return err
		}
		job := Sync{Kind: p.st.Kind, Ref: p.st.ref(), Key: keys[i], Sealed: sealed, Options: cfg.options()}
		if job.Key != "" {
			job.Options.DebounceFor, job.Options.MaxWait = cfg.Debounce, 10*cfg.Debounce
		}
		jobs[i] = job
	}
	_, err = queue.OnConnection(cfg.Connection).OnQueue(cfg.Queue).Bulk(ctx, jobs...)
	return err
}

// recorded hands the items to the installed recorder, if any, and reports whether it did.
func (c *Client) recorded(ps []prepared, queued bool) bool {
	rec := c.recorder()
	if rec == nil {
		return false
	}
	for _, p := range ps {
		rec.Record(p.item, queued)
	}
	return true
}

// sendOne delivers one item and, for a profile, adds it to its lists. It dispatches Sent after
// each accepted request.
func (c *Client) sendOne(ctx context.Context, cfg Config, st stored, notify func(any)) error {
	rc, err := c.deliver(ctx, cfg, st)
	if err != nil {
		return err
	}
	notify(Sent{Kind: st.Kind, Ref: st.ref(), ProfileID: rc.profileID, Created: rc.created, UniqueID: st.uniqueID()})
	for _, list := range st.lists() {
		if err := c.addToList(ctx, cfg, rc.profileID, list); err != nil {
			return err
		}
		notify(Sent{Kind: KindList, Ref: st.ref(), ProfileID: rc.profileID, ListID: list})
	}
	return nil
}

// consentKind reports whether k is a consent write: a subscribe or an unsubscribe.
func consentKind(k Kind) bool { return k == KindSubscribe || k == KindUnsubscribe }

// ref returns the Ref of the stored item.
func (st stored) ref() string {
	switch st.Kind {
	case KindProfile:
		return st.Profile.Ref
	case KindEvent:
		return st.Event.Ref
	case KindSubscribe:
		return st.Subscribe.Ref
	}
	return st.Unsubscribe.Ref
}

// uniqueID returns the unique ID of a stored event.
func (st stored) uniqueID() string {
	if st.Event != nil {
		return st.Event.UniqueID
	}
	return ""
}

// lists returns the lists of a stored profile.
func (st stored) lists() []string {
	if st.Profile != nil {
		return st.Profile.Lists
	}
	return nil
}

// receipt is what an accepted upsert returned.
type receipt struct {
	profileID string
	created   bool
}

// deliver sends one stored item: one request.
func (c *Client) deliver(ctx context.Context, cfg Config, st stored) (receipt, error) {
	switch st.Kind {
	case KindProfile:
		res, err := c.call(ctx, cfg, http.MethodPost, "/api/profile-import", nil, st.body(), http.StatusOK, http.StatusCreated)
		if res == nil {
			return receipt{}, err
		}
		var id string
		member(members(members(res.Body)["data"]), "id", &id)
		if partial, ok := errors.AsType[*PartialError](err); ok {
			partial.ProfileID = id
			return receipt{profileID: id}, partial
		}
		if id == "" {
			return receipt{}, fmt.Errorf("%w (status %d)", ErrUnexpectedAnswer, res.Status)
		}
		return receipt{profileID: id, created: res.Status == http.StatusCreated}, nil
	case KindEvent:
		_, err := c.call(ctx, cfg, http.MethodPost, "/api/events", nil, st.body(), http.StatusAccepted)
		return receipt{}, err
	case KindSubscribe:
		_, err := c.call(ctx, cfg, http.MethodPost, "/api/profile-subscription-bulk-create-jobs", nil, st.body(), http.StatusAccepted)
		return receipt{}, err
	case KindUnsubscribe:
		_, err := c.call(ctx, cfg, http.MethodPost, "/api/profile-subscription-bulk-delete-jobs", nil, st.body(), http.StatusAccepted)
		return receipt{}, err
	}
	return receipt{}, &failure{text: "klaviyo: the request could not be made"}
}

// addToList adds a profile to one list: one request.
func (c *Client) addToList(ctx context.Context, cfg Config, profileID, list string) error {
	_, err := c.call(ctx, cfg, http.MethodPost, "/api/lists/{list}/relationships/profiles", []any{"list", list}, listBody(profileID), http.StatusNoContent)
	return err
}

// call makes one request to Klaviyo. It returns the answer when its status is one of want, with a
// *PartialError when Klaviyo marked it as a partial failure. Any other outcome is an error that
// holds no text of the answer: an *APIError, ErrUnexpectedAnswer, or a *failure.
//
// The request goes out once, as JSON:API, and a redirect is not followed, whatever the
// application's HTTP client settings are: a followed redirect would send the key and the body to
// another origin.
func (c *Client) call(ctx context.Context, cfg Config, method, path string, params []any, body obj, want ...int) (*httpclient.Response, error) {
	req := httpclient.BaseURL(cfg.BaseURL).
		URLParameters(params...).
		Header("Authorization", "Klaviyo-API-Key "+cfg.PrivateKey).
		Header("revision", cfg.Revision).
		Accept("application/vnd.api+json").
		Timeout(cfg.Timeout).
		CheckRedirect(func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }).
		Retry(1)
	if body == nil {
		// A GET: no body and no Content-Type, whatever the application's client defaults hold.
		req = req.Body(nil, "").BeforeSending(func(r *http.Request) error {
			// The application's defaults may hold attachments, which Body does not clear.
			if r.Body != nil {
				_ = r.Body.Close()
			}
			r.Body, r.GetBody, r.ContentLength, r.TransferEncoding = nil, nil, 0, nil
			r.Header.Del("Content-Type")
			r.Header.Del("Content-Length")
			return nil
		})
	} else {
		raw, err := encode(body)
		if err != nil {
			return nil, &failure{text: "klaviyo: the request could not be made", cause: err}
		}
		req = req.Body(raw, "application/vnd.api+json").Header("Content-Type", "application/vnd.api+json")
	}
	res, err := req.Send(ctx, method, path)
	if status, ok := errors.AsType[*httpclient.StatusError](err); ok {
		res, err = status.Response, nil
	}
	if err != nil {
		conn, ok := errors.AsType[*httpclient.ConnectionError](err)
		switch {
		case ok && strings.Contains(conn.Error(), "failed to parse Location header"):
			// Go reads a redirect's Location before the rule above runs, and its error quotes the
			// value. The same request fails the same way, so the error keeps no cause.
			return nil, &failure{text: "klaviyo: Klaviyo answered with a redirect that cannot be read"}
		case ok && conn.Timeout():
			return nil, &failure{text: "klaviyo: the request to Klaviyo timed out", cause: err, retry: true}
		case ok:
			return nil, &failure{text: "klaviyo: the request to Klaviyo failed", cause: err, retry: true}
		}
		return nil, &failure{text: "klaviyo: the request could not be made", cause: err}
	}
	if !res.Successful() {
		return nil, apiError(ctx, res)
	}
	if !slices.Contains(want, res.Status) {
		return nil, fmt.Errorf("%w (status %d)", ErrUnexpectedAnswer, res.Status)
	}
	if fields := res.Header.Values("X-Klaviyo-Partial-Failure"); len(fields) > 0 {
		return res, &PartialError{Fields: slices.Clone(fields)}
	}
	return res, nil
}

// APIError is an answer from Klaviyo that is not a success. Error prints the status only: the
// fields of Errors are Klaviyo's text and can repeat the email, the phone or other data of the
// request.
type APIError struct {
	Status     int           // HTTP status
	Errors     []ErrorDetail // the JSON:API errors, as Klaviyo sent them; empty when the body had none
	RetryAfter time.Duration // from the Retry-After header of a 429 or a 503, else 0

	// waitAsked reports that a 429 or a 503 had a valid Retry-After, which may be zero.
	waitAsked bool
}

// ErrorDetail is one error of Klaviyo's answer.
type ErrorDetail struct {
	ID, Code, Title, Detail string
	Pointer, Parameter      string // source.pointer, source.parameter
	DuplicateProfileID      string // meta.duplicate_profile_id, on a 409
}

func (e *APIError) Error() string { return fmt.Sprintf("klaviyo: Klaviyo answered %d", e.Status) }

// Throttled reports whether Klaviyo asked to slow down: HTTP 429.
func (e *APIError) Throttled() bool { return e.class() == classThrottle }

// Retryable reports whether the same request may succeed later: it was throttled, or failed for
// a passing reason (HTTP 5xx, 408).
func (e *APIError) Retryable() bool { return e.class() != classPermanent }

// class says what to do after an error.
type class int

const (
	classPermanent class = iota
	classRetry
	classWait // a 503 that names a time: waited out like a throttle
	classThrottle
)

// class sorts the answer by its status: the first matching rule wins.
func (e *APIError) class() class {
	switch {
	case e.Status == http.StatusTooManyRequests:
		return classThrottle
	case e.Status == http.StatusServiceUnavailable && e.waitAsked:
		return classWait
	case e.Status >= 500 && e.Status <= 599, e.Status == http.StatusRequestTimeout:
		return classRetry
	}
	return classPermanent
}

// classOf sorts any error of a delivery.
func classOf(err error) class {
	if api, ok := errors.AsType[*APIError](err); ok {
		return api.class()
	}
	if f, ok := errors.AsType[*failure](err); ok && f.retry {
		return classRetry
	}
	if errors.Is(err, ErrUnexpectedAnswer) {
		return classRetry
	}
	if _, ok := errors.AsType[*queue.TimeoutError](err); ok {
		return classRetry // the worker retries an attempt that ran out of time
	}
	if _, ok := errors.AsType[*queue.PanicError](err); ok {
		return classRetry // and one that panicked
	}
	return classPermanent
}

// apiError decodes a failed answer. Each member is decoded on its own, so a mistyped one does not
// erase the others.
func apiError(ctx context.Context, res *httpclient.Response) *APIError {
	e := &APIError{Status: res.Status}
	var list []jsontext.Value
	member(members(res.Body), "errors", &list)
	for _, raw := range list {
		m := members(raw)
		var d ErrorDetail
		member(m, "id", &d.ID)
		member(m, "code", &d.Code)
		member(m, "title", &d.Title)
		member(m, "detail", &d.Detail)
		source := members(m["source"])
		member(source, "pointer", &d.Pointer)
		member(source, "parameter", &d.Parameter)
		member(members(m["meta"]), "duplicate_profile_id", &d.DuplicateProfileID)
		e.Errors = append(e.Errors, d)
	}
	e.RetryAfter, e.waitAsked = res.RetryAfter(ctx)
	return e
}

// members returns the members of a JSON object, each still encoded; nil when data is not one.
func members(data []byte) map[string]jsontext.Value {
	var m map[string]jsontext.Value
	if json.Unmarshal(data, &m) != nil {
		return nil
	}
	return m
}

// member decodes the member name of m into v. v keeps its value when the member is absent or of
// another type.
func member[T any](m map[string]jsontext.Value, name string, v *T) {
	var decoded T
	if raw, ok := m[name]; ok && json.Unmarshal(raw, &decoded) == nil {
		*v = decoded
	}
}

// PartialError reports a success that Klaviyo marked as a partial failure with the
// X-Klaviyo-Partial-Failure header, such as a profile stored without its invalid phone number. It
// is not retried.
type PartialError struct {
	Fields    []string // the header's values: Klaviyo's text
	ProfileID string   // profiles: the profile Klaviyo stored
}

func (e *PartialError) Error() string { return "klaviyo: Klaviyo accepted only part of the request" }

// ErrUnexpectedAnswer is the error of a 2xx answer that is not the documented success of its
// route, or of an upsert answer with no profile ID. The write may or may not have happened; the
// error is retryable.
var ErrUnexpectedAnswer = errors.New("klaviyo: Klaviyo's answer is not the documented success")

// failure is an error with the package's own text. Its cause, often the framework's error with a
// URL and upstream text, is reachable with errors.As and never printed.
type failure struct {
	text  string
	cause error
	retry bool
}

func (e *failure) Error() string { return e.text }
func (e *failure) Unwrap() error { return e.cause }

// errConsentInTransaction is the error of Send for a consent write inside a database transaction.
var errConsentInTransaction = errors.New("klaviyo: Send cannot write a Subscription or Unsubscription inside a database transaction: use Queue, which writes the consent mark and pushes the job after the commit, or Send after the commit")

// DispatchError reports that Klaviyo accepted an item and a Sent listener then failed, or that a
// Superseded listener failed.
type DispatchError struct{ Err error }

func (e *DispatchError) Error() string {
	return "klaviyo: Klaviyo accepted the item, but a Sent listener failed"
}

func (e *DispatchError) Unwrap() error { return e.Err }

// Sent is dispatched after each request Klaviyo accepted, from Send and from the queued job. For
// a profile it means stored and for a list added; for an event, a subscription and an
// unsubscription it means accepted, and Klaviyo processes it later. A listener may run more than
// once for the same item, so it must be idempotent.
type Sent struct {
	Kind      Kind // KindList for one list add of a profile
	Ref       string
	ProfileID string // profiles and lists: Klaviyo's profile ID
	Created   bool   // profiles: Klaviyo created the profile
	ListID    string // lists
	UniqueID  string // events
	Queued    bool
}

// Failed is dispatched when a queued job fails for good. A listener may run more than once for
// the same item, so it must be idempotent.
type Failed struct {
	Kind      Kind
	Ref       string
	ProfileID string // lists; a profile whose upsert was partial or whose list jobs were not queued
	ListID    string // lists
	UniqueID  string // events
	Error     string // the error's text: the package's own
	Status    int    // zero unless the cause is an *APIError
	Retryable bool   // the window or the error limit ran out on a retryable error
	// Err is the cause. Its fields can hold Klaviyo's text and personal data, so it is left out
	// of JSON.
	Err error `json:"-"`
}
