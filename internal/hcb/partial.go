package hcb

import (
	"bytes"
	"encoding/json"
	"math"
	"strconv"
	"strings"
)

// partial reads what it can of an answer about a transfer, even when it is cut
// off or has fields of the wrong type. It is only good for finding a conflict,
// never as proof of a payment. Fields that are missing stay empty. A field that
// is there but makes no sense keeps its text, or -1 for the amount, and so
// matches nothing.
func partial(raw []byte) *Transfer {
	out := &Transfer{}
	d := json.NewDecoder(bytes.NewReader(raw))
	if start, err := d.Token(); err != nil || start != json.Delim('{') {
		return out
	}
	for d.More() {
		key, err := d.Token()
		if err != nil {
			break
		}
		var value json.RawMessage
		if d.Decode(&value) != nil {
			break
		}
		name, _ := key.(string)
		switch strings.ToLower(name) {
		case "id":
			out.ID = text(value)
		case "reason":
			out.Reason = text(value)
		case "status":
			out.Status = text(value)
		case "amount_cents":
			out.AmountCents = amount(value)
		case "from":
			out.From = party(value)
		case "to":
			out.To = party(value)
		}
	}
	return out
}

// text is a JSON string, the source of any other value, or "" for null.
func text(raw json.RawMessage) string {
	var s string
	if json.Unmarshal(raw, &s) != nil {
		return string(raw)
	}
	return s
}

func amount(raw json.RawMessage) int64 {
	s := text(raw)
	if s == "" {
		return 0
	}
	f, err := strconv.ParseFloat(s, 64)
	if err != nil || f < 1 || f > 1<<53 || f != math.Trunc(f) {
		return -1
	}
	return int64(f)
}

func party(raw json.RawMessage) Org {
	var fields struct{ ID, Slug json.RawMessage }
	if json.Unmarshal(raw, &fields) != nil {
		return Org{ID: text(raw)}
	}
	var o Org
	if fields.ID != nil {
		o.ID = text(fields.ID)
	}
	if fields.Slug != nil {
		o.Slug = text(fields.Slug)
	}
	return o
}
