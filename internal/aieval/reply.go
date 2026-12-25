package aieval

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

// A reply is handled in four steps, the same for a plain, a streamed and an
// HTTP error reply: readRaw records it, divide splits it once, modelNames
// collects the names in its parts, and decide alone gives the outcome. The
// parsers use the same parts.

const maxReplyBytes = 8 << 20

// rawReply is what was read of a reply and how the reading finished.
type rawReply struct {
	status  int      // 0 when there was no reply
	headers []string // the gateway's model headers
	data    []byte
	arrived []arrival // streamed replies only
	// err is nil when the reply has ended. Otherwise the reply is cut off.
	err error
	// interrupted: an interrupt or the total timeout cut the reply off.
	interrupted bool
	wallSeconds decimal
}

// arrival says that the first size bytes had been read after the given time.
type arrival struct {
	size    int
	seconds decimal
}

// replyOutcome is one request's classified result.
type replyOutcome struct {
	status       string // pass, fail, or error; empty until the check has run
	failureType  string
	finishReason string
	content      string
	toolCalls    []toolCallOut
	inputTokens  *int64
	outputTokens *int64
	reasoning    *int64
	cached       *int64
	firstOutput  *decimal
	wallSeconds  decimal
	// stop reports a served identity the trial does not accept, or none.
	// The trial must send nothing more.
	stop bool
	// served holds every name the reply reported.
	served []string
	// interrupted reports that an interrupt or the total timeout stopped the
	// request before its reply was complete.
	interrupted bool
}

var errReplyTooLarge = errors.New("reply exceeds the size limit")

// cutOff records a failed request or read.
func (raw *rawReply) cutOff(ctx context.Context, err error) {
	raw.err = err
	// At the size limit dot itself stopped reading.
	raw.interrupted = ctx.Err() != nil && !errors.Is(err, errReplyTooLarge)
}

// readRaw records a reply up to the size limit. A streamed reply is also
// complete at its end marker, since a server may keep the connection open.
func (raw *rawReply) readRaw(ctx context.Context, body io.Reader, start time.Time, stream bool) {
	buf := make([]byte, 32<<10)
	line := 0 // the start of the first line not yet looked at
	for {
		n, err := body.Read(buf)
		kept := min(n, maxReplyBytes-len(raw.data))
		raw.data = append(raw.data, buf[:kept]...)
		if stream && kept > 0 {
			raw.arrived = append(raw.arrived, arrival{len(raw.data), decimal(time.Since(start).Seconds())})
			for end := lineEnd(raw.data, len(raw.data)-kept); end > 0; end = lineEnd(raw.data, end) {
				if text, ok := dataField(raw.data[line:end]); ok && string(text) == endMarker {
					return
				}
				line = end
			}
		}
		switch {
		case kept < n:
			raw.cutOff(ctx, errReplyTooLarge)
			return
		case errors.Is(err, io.EOF):
			return
		case err != nil:
			raw.cutOff(ctx, err)
			return
		}
	}
}

const endMarker = "[DONE]"

// lineEnd returns the offset after the first line break at or after from, or 0
// when there is none. A line of an event stream ends with LF, CR LF or CR.
func lineEnd(data []byte, from int) int {
	i := bytes.IndexAny(data[from:], "\r\n")
	if i < 0 {
		return 0
	}
	end := from + i + 1
	if data[end-1] == '\r' && end < len(data) && data[end] == '\n' {
		end++
	}
	return end
}

// dataField returns the value of a data line of an event stream.
func dataField(line []byte) ([]byte, bool) {
	value, ok := bytes.CutPrefix(bytes.TrimSpace(line), []byte("data:"))
	return bytes.TrimSpace(value), ok
}

// replyParts is a reply as both the names and the check read it.
type replyParts struct {
	// events are the JSON texts. A plain reply is a single one.
	events []streamEvent
	other  []byte // stream text outside the event format
	plain  bool
}

// divide splits a reply. The request decides whether it is a stream, never the
// first characters of the text. Only a body that is one JSON value is a plain
// reply to a stream request too.
func divide(data []byte, stream bool) replyParts {
	text := bytes.TrimPrefix(data, []byte("\ufeff"))
	if !stream || json.Valid(text) {
		return replyParts{events: []streamEvent{{text, len(data)}}, plain: true}
	}
	events, other := streamEvents(text)
	for i := range events {
		events[i].end += len(data) - len(text)
	}
	return replyParts{events: events, other: other}
}

type streamEvent struct {
	data []byte
	end  int // offset after the event's last line
}

// streamEvents splits an event stream. An event may have several data lines.
// Some servers leave out the blank line between events, so a line that is a
// JSON value on its own is an event too. other holds the lines that are not
// part of the format.
func streamEvents(data []byte) (events []streamEvent, other []byte) {
	var open streamEvent
	flush := func() {
		if open.data != nil {
			events = append(events, open)
			open = streamEvent{}
		}
	}
	for start, offset := 0, 0; start < len(data); start = offset {
		if offset = lineEnd(data, start); offset == 0 {
			offset = len(data)
		}
		line := data[start:offset]
		text := bytes.TrimSpace(line)
		value, isData := dataField(line)
		switch {
		case len(text) == 0:
			flush()
		case isData && open.data == nil && (string(value) == endMarker || json.Valid(value)):
			events = append(events, streamEvent{value, offset})
		case isData:
			open.data = append(append(open.data, value...), '\n')
			open.end = offset
		case !streamField.Match(text):
			other = append(other, line...)
		}
	}
	flush()
	return events, other
}

var streamField = regexp.MustCompile(`^(:|(event|id|retry):)`)

// modelNames returns the distinct model names a reply reports: in the gateway
// headers and in every part of the body that was read, also when the body is
// cut off or not valid.
func modelNames(headers []string, parts replyParts) []string {
	var names []string
	seen := map[string]bool{"": true} // An empty name is none.
	add := func(name string) {
		if !seen[name] {
			seen[name] = true
			names = append(names, name)
		}
	}
	for _, name := range headers {
		add(name)
	}
	for _, event := range parts.events {
		jsonModelNames(event.data, add)
	}
	looseModelNames(parts.other, add)
	return names
}

// jsonModelNames reads the model fields at the top level of an object, token
// by token: a struct would keep only the last of two fields. After a syntax
// error, which includes anything after the value, the structure is not known, so
// from there a field counts at any depth when it is written literally as "model".
func jsonModelNames(data []byte, add func(string)) {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber() // A number outside float64 must not end the scan.
	depth, object, key, isKey := 0, false, "", false
	last := int64(0) // where the last token starts
	for {
		start := dec.InputOffset()
		token, err := dec.Token()
		if err != nil {
			looseModelNames(data[last:], add)
			return
		}
		last = start
		switch token := token.(type) {
		case json.Delim:
			if token == '{' || token == '[' {
				depth++
				if depth == 1 {
					object = token == '{'
					isKey = object
				}
				continue
			}
			depth--
		case string:
			if depth == 1 && isKey {
				key, isKey = token, false
				continue
			}
			// encoding/json ignores the case of a field name too.
			if depth == 1 && object && strings.EqualFold(key, "model") {
				add(token)
			}
		}
		if depth == 0 {
			// The value has ended. The decoder would read another one, but a
			// reply is a single value, so the rest is a syntax error.
			looseModelNames(data[dec.InputOffset():], add)
			return
		}
		if depth == 1 {
			isKey = object // A value of the reply object has ended.
		}
	}
}

var looseModel = regexp.MustCompile(`(?is)"model"\s*:\s*("(?:[^"\\]|\\.)*")`)

func looseModelNames(data []byte, add func(string)) {
	for {
		match := looseModel.FindSubmatchIndex(data)
		if match == nil {
			return
		}
		value := data[match[2]:match[3]]
		var name string
		if json.Unmarshal(value, &name) != nil {
			name = string(value) // Not a valid string, so no accepted name.
		}
		add(name)
		data = data[match[2]:] // In broken text the value can be a field too.
	}
}

// decide gives the outcome of a request. No other code sets failure_type for
// a transport error, an HTTP status or a served identity. An empty status
// means that the check can run.
func (e *executor) decide(raw rawReply, stream bool) replyOutcome {
	out := replyOutcome{wallSeconds: raw.wallSeconds, interrupted: raw.interrupted}
	parts := divide(raw.data, stream)
	success := raw.status >= 200 && raw.status <= 299
	valid := false
	if success {
		// Also for a reply that fails below: what it reported is kept.
		valid = parse(raw, parts, stream, &out) &&
			!slices.ContainsFunc(out.toolCalls, func(call toolCallOut) bool { return e.hasKey(call.ID) })
	}
	if e.accepted == nil {
		e.accepted = make(map[string]bool, len(e.plan.Trial.AcceptServed))
		for _, name := range e.plan.Trial.AcceptServed {
			e.accepted[name] = true
		}
	}
	names := modelNames(raw.headers, parts)
	out.served = names
	fail := func(failureType string) { out.status, out.failureType = "error", failureType }
	switch {
	case slices.ContainsFunc(names, func(name string) bool { return !e.accepted[name] }):
		fail("served-not-accepted")
		out.stop = true
	case raw.interrupted:
		// No result: the case is missing.
	case success && raw.err == nil && len(names) == 0:
		fail("served-unknown")
		out.stop = true
	case raw.status != 0 && !success:
		fail("http-" + strconv.Itoa(raw.status))
	case errors.Is(raw.err, errReplyTooLarge):
		fail("reply-too-large")
	case raw.err != nil && isTimeoutErr(raw.err):
		fail("timeout")
	case raw.err != nil:
		fail("connection")
	case !valid:
		fail("invalid-reply")
	}
	e.noteServed(out, names)
	return out
}

// servedModel is the one name that every reply so far reported.
type servedModel struct {
	Name string `json:"name,omitempty"`
	// Mixed: a reply reported another name, more than one or none. No later
	// reply undoes this, and neither does a case without a result.
	Mixed bool `json:"mixed,omitempty"`
}

// noteServed adds the names of one request and keeps a change in the journal.
// An interrupted request can only show a disagreement: its reply is not
// complete, so it confirms no name and lacks none.
func (e *executor) noteServed(out replyOutcome, names []string) {
	before := e.served
	for _, name := range names {
		name = e.redact(name)
		if e.served.Name == "" && !out.interrupted {
			e.served.Name = name
		}
		if e.served.Name != "" && e.served.Name != name {
			e.served.Mixed = true
		}
	}
	if out.stop || len(names) == 0 && !out.interrupted {
		e.served.Mixed = true
	}
	if e.served != before && e.saveServed != nil && e.saveErr == nil {
		e.saveErr = e.saveServed(e.served)
	}
}

// parse fills the outcome from a 2xx reply and reports whether the reply is
// valid. A reply with more than one meaning is not used at all. What an
// otherwise broken one reported before the break is kept.
func parse(raw rawReply, parts replyParts, stream bool, out *replyOutcome) bool {
	if parts.plain && stream {
		return false
	}
	events, ended := parts.events, raw.err == nil
	if stream {
		marker := slices.IndexFunc(events, func(event streamEvent) bool { return string(event.data) == endMarker })
		if ended = marker >= 0; ended {
			events = events[:marker]
		}
	}
	if !oneMeaning(events) {
		return false
	}
	if stream {
		return parseStream(raw, events, out) && ended
	}
	return ended && parsePlain(events[0].data, out)
}

// oneMeaning reports whether no object of the reply repeats a field and the
// reply holds at most one choice. encoding/json would keep the last of two
// fields and dot would use the first of two choices, both without a word.
func oneMeaning(events []streamEvent) bool {
	var answer *int
	for _, event := range events {
		if repeatedKey(event.data, true) {
			return false
		}
		var reply struct {
			Choices []struct {
				Index int `json:"index"`
			} `json:"choices"`
		}
		_ = json.Unmarshal(event.data, &reply) // Its parser judges the types.
		if len(reply.Choices) > 1 {
			return false
		}
		for _, choice := range reply.Choices {
			if answer != nil && *answer != choice.Index {
				return false
			}
			answer = &choice.Index
		}
	}
	return true
}

func parsePlain(data []byte, out *replyOutcome) bool {
	var reply chatReply
	if json.Unmarshal(data, &reply) != nil || len(reply.Choices) == 0 || reply.Choices[0].Message == nil {
		return false // A null choice has no message either.
	}
	out.finishReason = reply.Choices[0].FinishReason
	out.content = reply.Choices[0].Message.Content
	for _, call := range reply.Choices[0].Message.ToolCalls {
		out.toolCalls = append(out.toolCalls, toolCallOut{
			ID: call.ID, Type: call.Type,
			Function: functionCall{Name: call.Function.Name, Arguments: call.Function.Arguments},
		})
	}
	return applyUsage(out, reply.Usage)
}

// parseStream reads the events up to the first one that is not valid. After the
// finish reason the answer is over, so only usage and empty deltas may follow.
func parseStream(raw rawReply, events []streamEvent, out *replyOutcome) bool {
	var content strings.Builder
	for _, event := range events {
		var chunk streamChunk
		if json.Unmarshal(event.data, &chunk) != nil || !applyUsage(out, chunk.Usage) {
			return false
		}
		for _, choice := range chunk.Choices {
			if choice == nil {
				return false
			}
			d := choice.Delta
			output := d.Content != "" || d.Reasoning != "" || hasFragment(d.ToolCalls)
			if output && out.finishReason != "" {
				return false
			}
			if choice.FinishReason != "" {
				out.finishReason = choice.FinishReason
			}
			if output && out.firstOutput == nil {
				out.firstOutput = raw.arrivalOf(event.end)
			}
			content.WriteString(d.Content)
			out.toolCalls = append(out.toolCalls, callIDs(d.ToolCalls)...)
		}
	}
	out.content = content.String()
	return out.finishReason != ""
}

// hasFragment reports whether a delta brings part of a tool call. A null or an
// empty object is only a placeholder.
func hasFragment(calls []map[string]json.RawMessage) bool {
	return slices.ContainsFunc(calls, func(call map[string]json.RawMessage) bool { return len(call) > 0 })
}

// callIDs returns the IDs in a delta as calls without a function, for the check
// that no ID holds the key.
func callIDs(calls []map[string]json.RawMessage) []toolCallOut {
	var ids []toolCallOut
	for _, call := range calls {
		for field, value := range call {
			var id string
			// encoding/json ignores the case of a field name in a plain reply.
			if strings.EqualFold(field, "id") && json.Unmarshal(value, &id) == nil {
				ids = append(ids, toolCallOut{ID: id})
			}
		}
	}
	return ids
}

// arrivalOf returns when the first size bytes of the reply had arrived.
func (raw rawReply) arrivalOf(size int) *decimal {
	i, _ := slices.BinarySearchFunc(raw.arrived, size, func(a arrival, size int) int { return a.size - size })
	if i == len(raw.arrived) {
		return nil
	}
	return ptrDecimal(raw.arrived[i].seconds)
}

// applyUsage keeps the token counts of a reply. A negative count is
// impossible, so then none is kept and the reply is not valid.
func applyUsage(out *replyOutcome, u *chatReplyUsage) bool {
	if u == nil {
		return true
	}
	var cached, reasoning *int64
	if u.PromptTokensDetails != nil {
		cached = u.PromptTokensDetails.CachedTokens
	}
	if u.CompletionTokensDetails != nil {
		reasoning = u.CompletionTokensDetails.ReasoningTokens
	}
	for _, count := range []*int64{u.PromptTokens, u.CompletionTokens, u.TotalTokens, cached, reasoning} {
		if count != nil && *count < 0 {
			out.inputTokens, out.outputTokens, out.reasoning, out.cached = nil, nil, nil, nil
			return false
		}
	}
	for _, field := range []struct {
		to   **int64
		from *int64
	}{{&out.inputTokens, u.PromptTokens}, {&out.outputTokens, u.CompletionTokens}, {&out.cached, cached}, {&out.reasoning, reasoning}} {
		if field.from != nil {
			*field.to = field.from
		}
	}
	return true
}

func isTimeoutErr(err error) bool {
	var netErr interface{ Timeout() bool }
	if errors.As(err, &netErr) && netErr.Timeout() {
		return true
	}
	return errors.Is(err, context.DeadlineExceeded)
}

// request sends one request and returns its outcome. It is one exchange of the
// transport: http.Client would read the Location of a redirect and turn a
// malformed one into an error, without the status and the names of the reply.
func (e *executor) request(ctx context.Context, req chatRequest, stream bool) replyOutcome {
	var raw rawReply
	start := time.Now()
	reqCtx, cancel := context.WithTimeout(ctx, e.timeout)
	defer cancel()
	resp, err := e.post(reqCtx, req)
	if err != nil {
		raw.cutOff(ctx, err)
	} else {
		defer resp.Body.Close()
		raw.status = resp.StatusCode
		if e.plan.Route == "gateway" {
			raw.headers = resp.Header.Values("X-Omniroute-Model")
		}
		// The body of a 101 is the open connection, which no deadline ends.
		if raw.status != http.StatusSwitchingProtocols {
			raw.readRaw(ctx, resp.Body, start, stream)
		}
	}
	raw.wallSeconds = decimal(time.Since(start).Seconds())
	if raw.err != nil && !raw.interrupted && !errors.Is(raw.err, errReplyTooLarge) && reqCtx.Err() != nil {
		raw.err = reqCtx.Err() // The transport can name another error for it.
	}
	return e.decide(raw, stream)
}

func (e *executor) post(ctx context.Context, req chatRequest) (*http.Response, error) {
	body, err := json.Marshal(req)
	if err != nil {
		return nil, err
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, e.url+"/chat/completions", bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	// Without GetBody the transport cannot send the body a second time, as it
	// does when an HTTP/2 peer refuses the stream. The plan counts one request.
	httpReq.GetBody = nil
	httpReq.Header.Set("Content-Type", "application/json")
	// Otherwise the transport asks for gzip and unpacks the reply itself, and
	// the size limit would not see the bytes that were sent.
	httpReq.Header.Set("Accept-Encoding", "identity")
	if e.key != "" {
		httpReq.Header.Set("Authorization", "Bearer "+e.key)
	}
	return e.transport.RoundTrip(httpReq)
}
