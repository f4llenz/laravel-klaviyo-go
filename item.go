package klaviyo

import (
	"context"
	"crypto/rand"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"math"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"go.laravel.com/date"
)

// Item is one thing to send: a Profile, an Event, a Subscription or an Unsubscription. Pass items
// as values; a nil item or a pointer is an *ItemError.
type Item interface {
	kind() Kind
	ref() string
	check(now time.Time) error
}

// Kind names the kind of an item in the delivery events.
type Kind string

const (
	KindProfile     Kind = "profile"
	KindEvent       Kind = "event"
	KindSubscribe   Kind = "subscribe"
	KindUnsubscribe Kind = "unsubscribe"
	// KindList is one list add of a profile, in Sent and Failed. It is not an Item: a Profile's
	// Lists make it.
	KindList Kind = "list"
)

// Channel names one consent channel.
type Channel string

const (
	ChannelEmailMarketing   Channel = "email.marketing"
	ChannelSMSMarketing     Channel = "sms.marketing"
	ChannelSMSTransactional Channel = "sms.transactional"
)

// Profile creates or updates a profile (POST /api/profile-import). Empty fields are left out of
// the request, so Klaviyo keeps the value it has.
type Profile struct {
	// Ref is the caller's key for this item, such as an order or user key. It is copied to the
	// delivery events and stays readable in a queued job, so it must hold no personal data. At
	// most 255 bytes.
	Ref string
	// ID is Klaviyo's profile ID, when the caller has it.
	ID         string
	Email      string
	Phone      string // E.164, such as +15005550006
	ExternalID string

	FirstName    string
	LastName     string
	Organization string
	Title        string
	Image        string
	Locale       string
	Location     Location
	// Properties are custom properties. A value is nil, a bool, a string, a Go number, []any or
	// map[string]any; an integer must fit an int64. A nil value clears the property in Klaviyo.
	Properties map[string]any

	// Lists are list IDs to add the profile to after the upsert. A list add never changes the
	// profile's consent.
	Lists []string
}

// Location is a profile's location. Empty fields are left out.
type Location struct {
	Address1 string
	Address2 string
	City     string
	Region   string
	Country  string
	Zip      string
	Timezone string
	IP       string
}

// Event is one tracked event (POST /api/events).
type Event struct {
	// Ref is the caller's key for this item; see Profile.Ref.
	Ref string
	// Metric is the metric name, such as Placed Order: 1 to 127 characters.
	Metric string

	// Who did it: at least one of the four.
	ProfileID  string
	Email      string
	Phone      string // E.164
	ExternalID string

	// Properties are the event's properties; see Profile.Properties for the values allowed.
	Properties map[string]any
	// Time is when the event happened. Zero: the time of the Send or Queue call.
	Time time.Time
	// Value is the event's monetary value. It is sent when it is not zero or Currency is set.
	Value float64
	// Currency is the ISO 4217 code of Value, such as USD.
	Currency string
	// UniqueID makes a repeated event a duplicate that Klaviyo drops: 1 to 255 characters. Empty:
	// one is generated for this call only. A caller that may repeat a failed call sets its own.
	UniqueID string
	// Backfill records the event without starting flows, for imports of past events.
	Backfill bool
}

// Consent says that the person agreed to one channel. The zero value means no consent was given,
// and the channel is left out of the request.
type Consent struct {
	Given bool
	// At is when the consent was collected, for consent the application stored in the past. Zero
	// means now. When set, the request is a historical import: Klaviyo skips the double opt-in
	// message and the "Added to list" flows. Then every given channel needs a time in the past.
	At time.Time
}

// Subscription subscribes one profile to the channels that have a consent
// (POST /api/profile-subscription-bulk-create-jobs). A phone or email without a consent for its
// channel is stored on the profile and subscribes nothing.
type Subscription struct {
	// Ref is the caller's key for this item; see Profile.Ref.
	Ref       string
	ProfileID string
	Email     string // needed for EmailMarketing
	Phone     string // E.164; needed for an SMS consent

	EmailMarketing   Consent
	SMSMarketing     Consent
	SMSTransactional Consent

	// ListID is the list to subscribe to; its opt-in setting applies. Empty: the account's
	// default opt-in setting applies.
	ListID string
	// Source is stored on the consent record as its custom source.
	Source string
	// DateOfBirth is YYYY-MM-DD, for accounts with SMS age-gating.
	DateOfBirth string
}

// Unsubscription withdraws consent for the named channels
// (POST /api/profile-subscription-bulk-delete-jobs). The email channel needs Email and an SMS
// channel needs Phone; ProfileID may be given with them.
type Unsubscription struct {
	// Ref is the caller's key for this item; see Profile.Ref.
	Ref       string
	ProfileID string
	Email     string
	Phone     string // E.164

	EmailMarketing   bool
	SMSMarketing     bool
	SMSTransactional bool
}

func (Profile) kind() Kind        { return KindProfile }
func (Event) kind() Kind          { return KindEvent }
func (Subscription) kind() Kind   { return KindSubscribe }
func (Unsubscription) kind() Kind { return KindUnsubscribe }

func (p Profile) ref() string        { return p.Ref }
func (e Event) ref() string          { return e.Ref }
func (s Subscription) ref() string   { return s.Ref }
func (u Unsubscription) ref() string { return u.Ref }

// Clone returns a copy of p that shares no map or slice with it.
func (p Profile) Clone() Profile {
	p.Properties = cloneProperties(p.Properties)
	p.Lists = slices.Clone(p.Lists)
	return p
}

// Clone returns a copy of e that shares no map or slice with it.
func (e Event) Clone() Event {
	e.Properties = cloneProperties(e.Properties)
	return e
}

// Clone returns a copy of s. A Subscription holds no map or slice.
func (s Subscription) Clone() Subscription { return s }

// Clone returns a copy of u. An Unsubscription holds no map or slice.
func (u Unsubscription) Clone() Unsubscription { return u }

// cloneProperties copies a properties map and every map and slice inside it.
func cloneProperties(m map[string]any) map[string]any {
	if m == nil {
		return nil
	}
	out := make(map[string]any, len(m))
	for k, v := range m {
		out[k] = cloneValue(v)
	}
	return out
}

func cloneValue(v any) any {
	switch x := v.(type) {
	case map[string]any:
		return cloneProperties(x)
	case []any:
		if x == nil {
			return x
		}
		out := make([]any, len(x))
		for i, e := range x {
			out[i] = cloneValue(e)
		}
		return out
	}
	return v
}

// NewUniqueID returns a random event ID: 26 characters, 130 bits.
func NewUniqueID() string { return rand.Text() }

// ItemError says why one item of a Send or Queue call was refused. Nothing was sent.
type ItemError struct {
	Index  int  // position in the call's arguments
	Kind   Kind // empty for a nil item or a pointer
	Ref    string
	Reason string // the rule that failed; never the value
}

func (e *ItemError) Error() string {
	if e.Kind == "" {
		return fmt.Sprintf("klaviyo: item %d is invalid: %s", e.Index, e.Reason)
	}
	return fmt.Sprintf("klaviyo: item %d (%s) is invalid: %s", e.Index, e.Kind, e.Reason)
}

// Limits of Klaviyo's API and of a queued job.
const (
	maxRef            = 255     // bytes of Ref
	maxEmail          = 99      // characters of an email address
	maxMetric         = 127     // characters of a metric name
	maxUniqueID       = 255     // characters of an event's unique ID
	maxEventProps     = 400     // top-level properties of an event
	maxEventString    = 100_000 // bytes of one string in an event's properties
	maxEventArray     = 4_000   // items of one array in an event's properties
	maxEventProfile   = 95_000  // bytes of the profile inside an event, as JSON
	maxProfileBody    = 100_000 // bytes of a profile upsert's request body
	maxStored         = 384 << 10
	maxPropertyLevels = 10 // maps and arrays below the top-level properties map
)

var (
	emailPattern    = regexp.MustCompile(`^[^\s@]+@[^\s@]+$`)
	phonePattern    = regexp.MustCompile(`^\+[1-9][0-9]{6,14}$`)
	currencyPattern = regexp.MustCompile(`^[A-Za-z]{3}$`)
	firstEventTime  = time.Date(1990, time.January, 1, 0, 0, 0, 0, time.UTC)
)

// reason is the text of a rule that failed.
type reason string

func (r reason) Error() string { return string(r) }

// identifiers checks the identifiers an item carries.
func identifiers(id, email, phone, external string) error {
	switch {
	case id == "" && email == "" && phone == "" && external == "":
		return reason("it has no profile identifier")
	case email != "" && (utf8.RuneCountInString(email) > maxEmail || !emailPattern.MatchString(email)):
		return reason("the email isn't an address shorter than 100 characters")
	case phone != "" && !phonePattern.MatchString(phone):
		return reason("the phone number isn't in E.164 form, such as +15005550006")
	}
	return nil
}

// listID checks an ID that becomes a path segment or a resource ID.
func listID(id string) error {
	if id == "" || id == "." || id == ".." || strings.ContainsAny(id, "/?# ") {
		return reason("a list ID is empty, . or .., or holds one of / ? # or a space")
	}
	return nil
}

func (p Profile) check(time.Time) error {
	if err := identifiers(p.ID, p.Email, p.Phone, p.ExternalID); err != nil {
		return err
	}
	for _, l := range p.Lists {
		if err := listID(l); err != nil {
			return err
		}
	}
	return nil
}

func (e Event) check(now time.Time) error {
	if err := identifiers(e.ProfileID, e.Email, e.Phone, e.ExternalID); err != nil {
		return err
	}
	switch {
	case e.Metric == "" || utf8.RuneCountInString(e.Metric) > maxMetric:
		return reason("the metric name is empty or 128 characters or longer")
	case len(e.Properties) > maxEventProps:
		return reason("it has more than 400 properties")
	}
	for _, v := range e.Properties {
		if err := eventLimits(v); err != nil {
			return err
		}
	}
	switch {
	case e.Time.Before(firstEventTime) || e.Time.After(now.AddDate(1, 0, 0)):
		return reason("the time is before 1990 or more than a year ahead")
	case e.UniqueID == "" || utf8.RuneCountInString(e.UniqueID) > maxUniqueID:
		return reason("the unique ID isn't 1 to 255 characters")
	}
	if raw, err := json.Marshal(eventProfile(e), json.Deterministic(true)); err == nil && len(raw) > maxEventProfile {
		return reason("the profile identifiers are larger than 95,000 bytes as JSON")
	}
	if e.Currency != "" && !currencyPattern.MatchString(e.Currency) {
		return reason("the currency isn't three letters, such as USD")
	}
	return nil
}

// eventLimits checks Klaviyo's limits on the strings and arrays of an event's properties.
func eventLimits(v any) error {
	switch x := v.(type) {
	case string:
		if len(x) > maxEventString {
			return reason("a property string is longer than 100,000 bytes")
		}
	case []any:
		if len(x) > maxEventArray {
			return reason("a property array has more than 4,000 items")
		}
		for _, e := range x {
			if err := eventLimits(e); err != nil {
				return err
			}
		}
	case map[string]any:
		for _, e := range x {
			if err := eventLimits(e); err != nil {
				return err
			}
		}
	}
	return nil
}

func (s Subscription) check(now time.Time) error {
	if err := identifiers(s.ProfileID, s.Email, s.Phone, ""); err != nil {
		return err
	}
	if s.ListID != "" {
		if err := listID(s.ListID); err != nil {
			return err
		}
	}
	consents := []Consent{s.EmailMarketing, s.SMSMarketing, s.SMSTransactional}
	given, historical := 0, 0
	for _, c := range consents {
		if c.Given {
			given++
			if !c.At.IsZero() {
				historical++
			}
		}
	}
	switch {
	case given == 0:
		return reason("no channel has a consent")
	case slices.ContainsFunc(consents, func(c Consent) bool { return !c.Given && !c.At.IsZero() }):
		return reason("a consent has a time but Given is false")
	case s.EmailMarketing.Given && s.Email == "":
		return reason("the email consent has no email address")
	case (s.SMSMarketing.Given || s.SMSTransactional.Given) && s.Phone == "":
		return reason("the SMS consent has no phone number")
	case historical != 0 && historical != given:
		return reason("some consents have a time and some have none: a historical import needs a time on each")
	case slices.ContainsFunc(consents, func(c Consent) bool { return c.Given && !c.At.IsZero() && !c.At.Before(now) }):
		return reason("a consent time isn't in the past")
	}
	if s.DateOfBirth != "" {
		if d, err := time.Parse(time.DateOnly, s.DateOfBirth); err != nil || d.Format(time.DateOnly) != s.DateOfBirth {
			return reason("the date of birth isn't a date in the form YYYY-MM-DD")
		}
	}
	return nil
}

func (u Unsubscription) check(time.Time) error {
	if err := identifiers(u.ProfileID, u.Email, u.Phone, ""); err != nil {
		return err
	}
	switch {
	case !u.EmailMarketing && !u.SMSMarketing && !u.SMSTransactional:
		return reason("no channel is named")
	case u.EmailMarketing && u.Email == "":
		return reason("the email channel has no email address")
	case (u.SMSMarketing || u.SMSTransactional) && u.Phone == "":
		return reason("the SMS channel has no phone number")
	}
	return nil
}

// shape checks that a properties value has a JSON shape and that its integers fit an int64.
// level counts the maps and arrays above v, below the top-level map; a map that contains itself
// ends at the level limit.
func shape(v any, level int) error {
	switch x := v.(type) {
	case nil, bool, string, int, int8, int16, int32, int64, uint8, uint16, uint32, float32, float64:
		return nil
	case uint:
		if uint64(x) > math.MaxInt64 {
			return reason("a property number is above the signed 64-bit range")
		}
		return nil
	case uint64:
		if x > math.MaxInt64 {
			return reason("a property number is above the signed 64-bit range")
		}
		return nil
	case map[string]any:
		if level >= maxPropertyLevels {
			return reason("the properties are nested more than 10 levels deep")
		}
		for _, e := range x {
			if err := shape(e, level+1); err != nil {
				return err
			}
		}
		return nil
	case []any:
		if level >= maxPropertyLevels {
			return reason("the properties are nested more than 10 levels deep")
		}
		for _, e := range x {
			if err := shape(e, level+1); err != nil {
				return err
			}
		}
		return nil
	}
	return reason("a property value isn't nil, a bool, a string, a number, []any or map[string]any")
}

// properties returns the properties of an item that has them.
func properties(item Item) map[string]any {
	switch it := item.(type) {
	case Profile:
		return it.Properties
	case Event:
		return it.Properties
	}
	return nil
}

// stored is one item ready to deliver: its kind, its typed fields and its properties encoded
// once. Send builds the request from it; Queue seals its JSON into a job, and the job builds the
// same request from it. The properties stay bytes, so a large integer arrives as it was given.
type stored struct {
	Kind        Kind
	Profile     *Profile        `json:",omitzero"`
	Event       *Event          `json:",omitzero"`
	Subscribe   *Subscription   `json:",omitzero"`
	Unsubscribe *Unsubscription `json:",omitzero"`
	Props       jsontext.Value  `json:",omitzero"`
	// Gen is the generation of a queued consent write for each channel whose mark it wrote.
	Gen map[Channel]int64 `json:",omitzero"`
}

// prepared is one item of a Send or Queue call after the entry checks.
type prepared struct {
	item Item   // the caller's item, copied, with an event's UniqueID and Time filled in
	st   stored // what is delivered
	raw  []byte // the JSON of st
}

// prepare checks and copies the items of one call. The first failure is returned; then nothing
// may be sent.
func prepare(ctx context.Context, items []Item) ([]prepared, error) {
	now := date.Now(ctx)
	out := make([]prepared, len(items))
	for i, item := range items {
		switch item.(type) {
		case Profile, Event, Subscription, Unsubscription:
		case nil, *Profile, *Event, *Subscription, *Unsubscription:
			return nil, &ItemError{Index: i, Reason: "it is nil or a pointer: pass the item as a value"}
		default:
			// Another type that embeds one of the four has its methods, but not its stored form.
			return nil, &ItemError{Index: i, Reason: "it is not a Profile, Event, Subscription or Unsubscription"}
		}
		p, err := prepareOne(item, now)
		if err != nil {
			return nil, &ItemError{Index: i, Kind: item.kind(), Ref: item.ref(), Reason: err.Error()}
		}
		out[i] = p
	}
	return out, nil
}

// prepareOne checks one item and builds its stored form.
func prepareOne(item Item, now time.Time) (prepared, error) {
	if len(item.ref()) > maxRef {
		return prepared{}, reason("the Ref is longer than 255 bytes")
	}
	for _, v := range properties(item) {
		if err := shape(v, 0); err != nil {
			return prepared{}, err
		}
	}
	switch it := item.(type) {
	case Profile:
		item = it.Clone()
	case Event:
		it = it.Clone()
		if it.Time.IsZero() {
			it.Time = now
		}
		if it.UniqueID == "" {
			it.UniqueID = NewUniqueID()
		}
		item = it
	}
	if err := item.check(now); err != nil {
		return prepared{}, err
	}
	st, err := store(item)
	if err != nil {
		return prepared{}, reason("it doesn't encode as JSON: a text isn't valid UTF-8 or a number isn't finite")
	}
	raw, err := json.Marshal(st, json.Deterministic(true))
	if err != nil {
		return prepared{}, reason("it doesn't encode as JSON: a text isn't valid UTF-8 or a number isn't finite")
	}
	if st.Kind == KindProfile {
		if body, err := encode(profileBody(*st.Profile, st.Props)); err != nil || len(body) > maxProfileBody {
			return prepared{}, reason("its request body is larger than 100,000 bytes")
		}
	}
	if len(raw) > maxStored {
		return prepared{}, reason("it is larger than 393,216 bytes as JSON")
	}
	return prepared{item: item, st: st, raw: raw}, nil
}

// store builds the stored form of a checked item. Its properties are encoded here, once.
func store(item Item) (stored, error) {
	st := stored{Kind: item.kind()}
	var props map[string]any
	switch it := item.(type) {
	case Profile:
		props, it.Properties = it.Properties, nil
		st.Profile = &it
	case Event:
		props, it.Properties = it.Properties, nil
		st.Event = &it
	case Subscription:
		st.Subscribe = &it
	case Unsubscription:
		st.Unsubscribe = &it
	}
	if props != nil {
		raw, err := json.Marshal(props, json.Deterministic(true))
		if err != nil {
			return stored{}, err
		}
		st.Props = raw
	}
	return st, nil
}

// body returns the request body of the stored item.
func (st stored) body() obj {
	switch st.Kind {
	case KindProfile:
		return profileBody(*st.Profile, st.Props)
	case KindEvent:
		return eventBody(*st.Event, st.Props)
	case KindSubscribe:
		return subscribeBody(*st.Subscribe)
	}
	return unsubscribeBody(*st.Unsubscribe)
}

// obj is one JSON object of a request body.
type obj = map[string]any

// encode encodes a request body: map keys in order, so the same item gives the same bytes.
func encode(body obj) ([]byte, error) {
	return json.Marshal(body, json.Deterministic(true))
}

// put sets key to value when value is not empty: a field the caller did not set is not sent.
func put(m obj, key, value string) {
	if value != "" {
		m[key] = value
	}
}

// resource returns a JSON:API resource object. attributes is always present, as the schemas
// require; id only when set.
func resource(kind, id string, attributes obj) obj {
	r := obj{"type": kind, "attributes": attributes}
	put(r, "id", id)
	return r
}

// profileBody is the body of POST /api/profile-import.
func profileBody(p Profile, props jsontext.Value) obj {
	attrs := obj{}
	put(attrs, "email", p.Email)
	put(attrs, "phone_number", p.Phone)
	put(attrs, "external_id", p.ExternalID)
	put(attrs, "first_name", p.FirstName)
	put(attrs, "last_name", p.LastName)
	put(attrs, "organization", p.Organization)
	put(attrs, "title", p.Title)
	put(attrs, "image", p.Image)
	put(attrs, "locale", p.Locale)
	loc := obj{}
	put(loc, "address1", p.Location.Address1)
	put(loc, "address2", p.Location.Address2)
	put(loc, "city", p.Location.City)
	put(loc, "region", p.Location.Region)
	put(loc, "country", p.Location.Country)
	put(loc, "zip", p.Location.Zip)
	put(loc, "timezone", p.Location.Timezone)
	put(loc, "ip", p.Location.IP)
	if len(loc) > 0 {
		attrs["location"] = loc
	}
	if len(props) > 0 && string(props) != "{}" {
		attrs["properties"] = props
	}
	return obj{"data": resource("profile", p.ID, attrs)}
}

// listBody is the body of POST /api/lists/{id}/relationships/profiles.
func listBody(profileID string) obj {
	return obj{"data": []any{obj{"type": "profile", "id": profileID}}}
}

// eventProfile is the profile inside an event: its identifiers.
func eventProfile(e Event) obj {
	who := obj{}
	put(who, "email", e.Email)
	put(who, "phone_number", e.Phone)
	put(who, "external_id", e.ExternalID)
	return resource("profile", e.ProfileID, who)
}

// eventBody is the body of POST /api/events.
func eventBody(e Event, props jsontext.Value) obj {
	if len(props) == 0 {
		props = jsontext.Value("{}")
	}
	attrs := obj{
		"properties": props,
		"time":       e.Time.UTC().Format(time.RFC3339),
		"unique_id":  e.UniqueID,
		"metric":     obj{"data": obj{"type": "metric", "attributes": obj{"name": e.Metric}}},
		"profile":    obj{"data": eventProfile(e)},
	}
	if e.Currency != "" || e.Value != 0 {
		attrs["value"] = e.Value
	}
	put(attrs, "value_currency", e.Currency)
	if e.Backfill {
		attrs["backfill"] = true
	}
	return obj{"data": obj{"type": "event", "attributes": attrs}}
}

// subscribed is the consent object of one subscribed channel.
func subscribed(c Consent) obj {
	out := obj{"consent": "SUBSCRIBED"}
	if !c.At.IsZero() {
		out["consented_at"] = c.At.UTC().Format(time.RFC3339)
	}
	return out
}

// subscriptions returns the subscriptions object with the channels that are set.
func subscriptions(email, smsMarketing, smsTransactional obj) obj {
	subs := obj{}
	if email != nil {
		subs["email"] = obj{"marketing": email}
	}
	sms := obj{}
	if smsMarketing != nil {
		sms["marketing"] = smsMarketing
	}
	if smsTransactional != nil {
		sms["transactional"] = smsTransactional
	}
	if len(sms) > 0 {
		subs["sms"] = sms
	}
	return subs
}

// subscribeBody is the body of POST /api/profile-subscription-bulk-create-jobs. A channel is in
// it only when its consent is given.
func subscribeBody(s Subscription) obj {
	var email, smsMarketing, smsTransactional obj
	historical := false
	if s.EmailMarketing.Given {
		email = subscribed(s.EmailMarketing)
		historical = historical || !s.EmailMarketing.At.IsZero()
	}
	if s.SMSMarketing.Given {
		smsMarketing = subscribed(s.SMSMarketing)
		historical = historical || !s.SMSMarketing.At.IsZero()
	}
	if s.SMSTransactional.Given {
		smsTransactional = subscribed(s.SMSTransactional)
		historical = historical || !s.SMSTransactional.At.IsZero()
	}
	who := obj{"subscriptions": subscriptions(email, smsMarketing, smsTransactional)}
	put(who, "email", s.Email)
	put(who, "phone_number", s.Phone)
	put(who, "age_gated_date_of_birth", s.DateOfBirth)
	attrs := obj{"profiles": obj{"data": []any{resource("profile", s.ProfileID, who)}}}
	put(attrs, "custom_source", s.Source)
	if historical {
		attrs["historical_import"] = true
	}
	data := obj{"type": "profile-subscription-bulk-create-job", "attributes": attrs}
	if s.ListID != "" {
		data["relationships"] = obj{"list": obj{"data": obj{"type": "list", "id": s.ListID}}}
	}
	return obj{"data": data}
}

// unsubscribeBody is the body of POST /api/profile-subscription-bulk-delete-jobs. It has no list.
func unsubscribeBody(u Unsubscription) obj {
	var email, smsMarketing, smsTransactional obj
	if u.EmailMarketing {
		email = obj{"consent": "UNSUBSCRIBED"}
	}
	if u.SMSMarketing {
		smsMarketing = obj{"consent": "UNSUBSCRIBED"}
	}
	if u.SMSTransactional {
		smsTransactional = obj{"consent": "UNSUBSCRIBED"}
	}
	who := obj{"subscriptions": subscriptions(email, smsMarketing, smsTransactional)}
	put(who, "email", u.Email)
	put(who, "phone_number", u.Phone)
	attrs := obj{"profiles": obj{"data": []any{resource("profile", u.ProfileID, who)}}}
	return obj{"data": obj{"type": "profile-subscription-bulk-delete-job", "attributes": attrs}}
}
