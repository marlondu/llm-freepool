package gateway

import (
	"bytes"
	"encoding/json"
	"io"
)

// usageWindowBytes is how much of each end of a response is kept while it is
// relayed, in order to read the upstream's own usage report afterwards.
//
// Why a window instead of parsing the body: the gateway must not buffer
// responses (FR-6.4 passthrough, and the rule that streaming must never be
// batched), and a long completion is unbounded. Every protocol in use puts its
// usage object at one of the two ends of the response, so a bounded window is
// enough and costs a constant 2 x 8 KiB per in-flight request.
const usageWindowBytes = 8 << 10

// usageCapture keeps the head and tail of a relayed response without delaying
// or buffering it: bytes go straight to the client, and only the two windows
// are retained.
type usageCapture struct {
	w     io.Writer
	limit int
	head  []byte
	tail  []byte
	total int64
}

func newUsageCapture(w io.Writer) *usageCapture {
	return &usageCapture{w: w, limit: usageWindowBytes}
}

func (u *usageCapture) Write(b []byte) (int, error) {
	n, err := u.w.Write(b)
	if n <= 0 {
		return n, err
	}
	written := b[:n]
	u.total += int64(n)

	if len(u.head) < u.limit {
		room := u.limit - len(u.head)
		if room > len(written) {
			room = len(written)
		}
		u.head = append(u.head, written[:room]...)
	}
	u.tail = append(u.tail, written...)
	if len(u.tail) > u.limit {
		u.tail = append(u.tail[:0], u.tail[len(u.tail)-u.limit:]...)
	}
	return n, err
}

// Head returns the first bytes of the response.
func (u *usageCapture) Head() []byte { return u.head }

// Tail returns the last bytes of the response.
func (u *usageCapture) Tail() []byte { return u.tail }

// usage mirrors the two shapes in play: OpenAI's total/prompt/completion and
// Anthropic's input/output. Both appear in the relayed body, because the
// translated path emits the client's protocol and the passthrough path emits the
// upstream's.
//
// The fields are exported because encoding/json only populates exported ones —
// unexported fields with tags decode to nothing, silently.
type usage struct {
	Total      int64 `json:"total_tokens"`
	Prompt     int64 `json:"prompt_tokens"`
	Completion int64 `json:"completion_tokens"`
	Input      int64 `json:"input_tokens"`
	Output     int64 `json:"output_tokens"`
}

// tokens prefers the upstream's own total, then the OpenAI pair, then the
// Anthropic pair.
func (u usage) tokens() int64 {
	switch {
	case u.Total > 0:
		return u.Total
	case u.Prompt > 0 || u.Completion > 0:
		return u.Prompt + u.Completion
	case u.Input > 0 || u.Output > 0:
		return u.Input + u.Output
	}
	return 0
}

const usageKey = `"usage"`

// parseUsage finds a usage object in b, scanning from the end.
//
// Scanning backwards matters for streamed responses: a relay may repeat the
// object, and the last complete one is the authoritative count. A window can
// also cut an object in half at either edge, so an undecodable candidate means
// "try an earlier one", not "give up".
func parseUsage(b []byte) (usage, bool) {
	for i := bytes.LastIndex(b, []byte(usageKey)); i >= 0; {
		rest := b[i+len(usageKey):]
		if open := bytes.IndexByte(rest, '{'); open >= 0 {
			var u usage
			// A trailing fragment is fine: Decode reads one JSON value and stops.
			if err := json.NewDecoder(bytes.NewReader(rest[open:])).Decode(&u); err == nil {
				return u, true
			}
		}
		if i == 0 {
			break
		}
		i = bytes.LastIndex(b[:i], []byte(usageKey))
	}
	return usage{}, false
}

// responseUsage reads the token count the upstream reported, and reports whether
// a usable count was found at all.
//
// "Usable" means a positive number. An all-zero usage object does happen (a
// rejected or empty completion), and treating it as a reading would charge the
// client key zero — worse than the byte estimate, because it looks authoritative.
// Those fall back.
//
// The head is consulted for a specific reason: Anthropic's streamed response
// announces input_tokens in the opening message_start and reports only
// output_tokens in the closing message_delta, so a tail-only read would charge
// for the answer and silently ignore the prompt — which is the larger half for
// most requests.
func responseUsage(head, tail []byte) (int64, bool) {
	u, ok := parseUsage(tail)
	if !ok {
		// Nothing at the end: either the response carried no usage, or it is
		// somewhere the window missed. The head is a cheap second chance — some
		// relays put the whole object first.
		if h, okHead := parseUsage(head); okHead {
			return positive(h.tokens())
		}
		return 0, false
	}
	if u.Total > 0 || u.Prompt > 0 || u.Completion > 0 {
		return positive(u.tokens())
	}
	// Output-only in the tail: pair it with the input announced at the start.
	if h, okHead := parseUsage(head); okHead {
		in := h.Input
		if in == 0 {
			in = h.Prompt
		}
		if in > 0 {
			return positive(in + u.Output)
		}
	}
	return positive(u.tokens())
}

// positive reports whether n is a usable reading.
func positive(n int64) (int64, bool) { return n, n > 0 }
