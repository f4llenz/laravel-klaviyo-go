package klaviyo

import (
	"context"
	"encoding/json/v2"
)

// Prepared is one item as Send and Queue hand it on.
type Prepared struct {
	Item   Item   // the checked copy, with an event's UniqueID and Time filled in
	Stored string // the JSON of the stored form
	Props  string // the properties, encoded once
	Body   string // the request body built from the stored form
}

// Prepare checks, copies and encodes items as Send and Queue do.
func Prepare(ctx context.Context, items ...Item) ([]Prepared, error) {
	ps, err := prepare(ctx, items)
	if err != nil {
		return nil, err
	}
	out := make([]Prepared, len(ps))
	for i, p := range ps {
		var st stored
		if err := json.Unmarshal(p.raw, &st); err != nil {
			return nil, err
		}
		body, err := encode(st.body())
		if err != nil {
			return nil, err
		}
		out[i] = Prepared{Item: p.item, Stored: string(p.raw), Props: string(st.Props), Body: string(body)}
	}
	return out, nil
}

// ListBody is the body of a list add.
func ListBody(profileID string) string {
	body, _ := encode(listBody(profileID))
	return string(body)
}

// Class names the class of an error: permanent, retry, wait or throttle.
func Class(err error) string {
	return [...]string{classPermanent: "permanent", classRetry: "retry", classWait: "wait", classThrottle: "throttle"}[classOf(err)]
}

// SetConfig changes the settings of one application's started client, as a later deployment or
// the kill switch would.
func SetConfig(c *Client, change func(cfg *Config)) { change(&c.cfg) }
