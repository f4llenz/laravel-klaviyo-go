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
