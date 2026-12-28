package klaviyo

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strconv"
	"strings"
	"time"

	laravel "go.laravel.com"
	"go.laravel.com/cache"
	"go.laravel.com/crypt"
	"go.laravel.com/date"
)

// Superseded is dispatched when a queued Subscription or Unsubscription leaves channels out,
// because the application sent or queued a later write of the other kind for them. When no channel
// is left, the job made no request and ends without a failed_jobs row. Send dispatches it for a
// Subscription when an Unsubscription wrote its mark while Send was writing those of the
// Subscription.
type Superseded struct {
	Kind     Kind
	Ref      string
	Channels []Channel // the channels left out
}

// markTTL is how long a consent mark lives after its last write: a queued job retries for at most
// 24 hours, and a queue:retry may come a day later.
const markTTL = 48 * time.Hour

// keyedID returns the first 16 bytes, as hex, of an HMAC-SHA256 of the parts under the application
// key. The parts are joined with a zero byte. No address is stored in clear text, and a keyed hash
// cannot be confirmed by guessing.
func keyedID(ctx context.Context, parts ...string) (string, error) {
	enc, err := crypt.From(ctx)
	if err != nil {
		return "", err
	}
	mac := hmac.New(sha256.New, enc.Keys()[0])
	mac.Write([]byte(strings.Join(parts, "\x00")))
	return hex.EncodeToString(mac.Sum(nil)[:16]), nil
}

// mark is the cache key of one channel and address.
type mark struct {
	channel Channel
	key     string
}

// channels returns the channels a stored consent item writes, with the address of each: the
// lowercased email for the email channel, the phone for the SMS channels.
func (st stored) channels() (out []Channel, address map[Channel]string) {
	address = map[Channel]string{}
	var email, phone string
	var on [3]bool
	switch st.Kind {
	case KindSubscribe:
		s := st.Subscribe
		email, phone, on = s.Email, s.Phone, [3]bool{s.EmailMarketing.Given, s.SMSMarketing.Given, s.SMSTransactional.Given}
	case KindUnsubscribe:
		u := st.Unsubscribe
		email, phone, on = u.Email, u.Phone, [3]bool{u.EmailMarketing, u.SMSMarketing, u.SMSTransactional}
	default:
		return nil, nil
	}
	for i, ch := range []Channel{ChannelEmailMarketing, ChannelSMSMarketing, ChannelSMSTransactional} {
		if !on[i] {
			continue
		}
		out = append(out, ch)
		address[ch] = phone
		if ch == ChannelEmailMarketing {
			address[ch] = strings.ToLower(email)
		}
	}
	return out, address
}

// marks returns the cache keys of the channels a stored consent item writes.
func (st stored) marks(ctx context.Context) ([]mark, error) {
	channels, address := st.channels()
	out := make([]mark, 0, len(channels))
	for _, ch := range channels {
		id, err := keyedID(ctx, "klaviyo.consent", string(ch), address[ch])
		if err != nil {
			return nil, err
		}
		out = append(out, mark{channel: ch, key: "klaviyo:consent:" + id})
	}
	return out, nil
}

// parseMark reads a mark's value: "<sub>:<unsub>", the generation of the newest subscribe and of
// the newest unsubscribe; 0 means none.
func parseMark(raw string) (sub, unsub int64) {
	a, b, _ := strings.Cut(raw, ":")
	sub, _ = strconv.ParseInt(a, 10, 64)
	unsub, _ = strconv.ParseInt(b, 10, 64)
	return sub, unsub
}

// raise gives a consent write the next generation of its channel and records it as the newest
// write of its kind, in one compare-and-swap: two writers never share a generation, a generation
// never goes down, and nothing is removed. A generation is at least the clock in milliseconds, so
// a write after a mark expired still ranks above the jobs written before it.
//
// seen is the newest unsubscribe on record when a subscribe's call began to write its marks. An
// unsubscribe above it came during the call, and is the newer write: the subscribe records nothing
// more and gets seen as its generation, which ranks below. Without this rule a subscribe whose
// connection dropped would rank above every unsubscribe made until the repeat: the database and
// redis stores repeat such a swap, which then reports false, whether the first run was made or not.
// An unsubscribe always raises its mark: when the order is not known, the withdrawal wins.
func raise(ctx context.Context, key string, kind Kind, seen int64) (gen int64, overtaken bool, err error) {
	for {
		raw, found, err := cache.Get[string](ctx, key)
		if err != nil {
			return 0, false, err
		}
		sub, unsub := parseMark(raw)
		if kind == KindSubscribe && unsub > seen {
			return seen, true, nil
		}
		gen := max(max(sub, unsub)+1, date.Now(ctx).UnixMilli())
		if kind == KindSubscribe {
			sub = gen
		} else {
			unsub = gen
		}
		var old any
		if found {
			old = raw
		}
		swapped, err := cache.CompareAndSwap(ctx, key, old, fmt.Sprintf("%d:%d", sub, unsub), markTTL)
		if err != nil {
			return 0, false, err
		}
		if swapped {
			return gen, false, nil
		}
		if err := ctx.Err(); err != nil {
			return 0, false, err
		}
	}
}

// claim writes the marks of a consent item and returns its generation for each channel, and the
// channels of a Subscription for which an Unsubscription wrote its mark meanwhile. A Subscription
// whose mark cannot be written is refused: a subscribe that could not be checked is not sent. An
// Unsubscription goes on without that mark: the error is reported, and a withdrawal is never held
// back by the cache.
func claim(ctx context.Context, st stored) (gens map[Channel]int64, overtaken []Channel, err error) {
	if !consentKind(st.Kind) {
		return nil, nil, nil
	}
	const text = "klaviyo: the consent mark could not be written to the cache"
	ms, err := st.marks(ctx)
	if err != nil {
		return nil, nil, markError(ctx, st.Kind, text, err)
	}
	seen := make([]int64, len(ms))
	if st.Kind == KindSubscribe {
		// All channels are read before the first write: an unsubscribe of several channels may come
		// while the first one is written.
		for i, m := range ms {
			raw, _, err := cache.Get[string](ctx, m.key)
			if err != nil {
				return nil, nil, markError(ctx, st.Kind, text, err)
			}
			_, seen[i] = parseMark(raw)
		}
	}
	gens = map[Channel]int64{}
	for i, m := range ms {
		gen, late, err := raise(ctx, m.key, st.Kind, seen[i])
		if err != nil {
			if err := markError(ctx, st.Kind, text, err); err != nil {
				return nil, nil, err
			}
			continue
		}
		gens[m.channel] = gen
		if late {
			overtaken = append(overtaken, m.channel)
		}
	}
	return gens, overtaken, nil
}

// markError returns the error of a Subscription's mark, and reports that of an Unsubscription.
func markError(ctx context.Context, kind Kind, text string, err error) error {
	err = &failure{text: text, cause: err, retry: true}
	if kind == KindSubscribe {
		return err
	}
	laravel.Report(ctx, err)
	return nil
}

// supersede leaves out of a queued consent item each channel for which a later write of the other
// kind exists, and returns the channels it left out. A channel without a generation, whose mark
// could not be written, is sent unchecked.
func supersede(ctx context.Context, st *stored) ([]Channel, error) {
	ms, err := st.marks(ctx)
	if err != nil {
		return nil, markError(ctx, st.Kind, "klaviyo: the consent mark could not be read from the cache", err)
	}
	var dropped []Channel
	for _, m := range ms {
		own, ok := st.Gen[m.channel]
		if !ok {
			continue
		}
		raw, found, err := cache.Get[string](ctx, m.key)
		if err != nil {
			if err := markError(ctx, st.Kind, "klaviyo: the consent mark could not be read from the cache", err); err != nil {
				return nil, err
			}
			continue
		}
		sub, unsub := parseMark(raw)
		other := unsub
		if st.Kind == KindUnsubscribe {
			other = sub
		}
		if found && other > own {
			dropped = append(dropped, m.channel)
			st.leaveOut(m.channel)
		}
	}
	return dropped, nil
}

// leaveOut removes one channel from a stored consent item.
func (st *stored) leaveOut(ch Channel) {
	switch {
	case st.Kind == KindSubscribe && ch == ChannelEmailMarketing:
		st.Subscribe.EmailMarketing = Consent{}
	case st.Kind == KindSubscribe && ch == ChannelSMSMarketing:
		st.Subscribe.SMSMarketing = Consent{}
	case st.Kind == KindSubscribe:
		st.Subscribe.SMSTransactional = Consent{}
	case ch == ChannelEmailMarketing:
		st.Unsubscribe.EmailMarketing = false
	case ch == ChannelSMSMarketing:
		st.Unsubscribe.SMSMarketing = false
	default:
		st.Unsubscribe.SMSTransactional = false
	}
}
