package aieval

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

// A reply is handled in three steps, the same for a plain, a streamed and an
// HTTP error reply: readRaw records it, modelNames collects the names in it,
// and decide alone gives the outcome.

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
			for scan := len(raw.data) - kept; ; {
				end := bytes.IndexByte(raw.data[scan:], '\n')
				if end < 0 {
					break
				}
				scan += end + 1
				if text, ok := dataField(raw.data[line:scan]); ok && string(text) == endMarker {
					return
				}
				line = scan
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

// dataField returns the value of a data line of an event stream.
func dataField(line []byte) ([]byte, bool) {
	value, ok := bytes.CutPrefix(bytes.TrimSpace(line), []byte("data:"))
	return bytes.TrimSpace(value), ok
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
	offset := 0
	for line := range bytes.Lines(data) {
		offset += len(line)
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
func modelNames(headers []string, data []byte) []string {
	var names []string
	add := func(name string) {
		if name != "" && !slices.Contains(names, name) {
			names = append(names, name)
		}
	}
	for _, name := range headers {
		add(name)
	}
	data = bytes.TrimSpace(bytes.TrimPrefix(data, []byte("\ufeff")))
	if len(data) > 0 && (data[0] == '{' || data[0] == '[') {
		jsonModelNames(data, add)
		return names
	}
	events, other := streamEvents(data)
	for _, event := range events {
		jsonModelNames(event.data, add)
	}
	looseModelNames(other, add)
	return names
}

// jsonModelNames reads the model fields at the top level of an object, token
// by token: a struct would keep only the last of two fields. After a syntax
// error the nesting is not known, so from there a model field counts at any
// depth.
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
		if depth == 1 {
			isKey = object // A value of the reply object has ended.
		}
	}
}

var looseModel = regexp.MustCompile(`(?is)"model"\s*:\s*("(?:[^"\\]|\\.)*")`)

func looseModelNames(data []byte, add func(string)) {
	for _, match := range looseModel.FindAllSubmatch(data, -1) {
		var name string
		if json.Unmarshal(match[1], &name) != nil {
			name = string(match[1]) // Not a valid string, so no accepted name.
		}
		add(name)
	}
}

// decide gives the outcome of a request. No other code sets failure_type for
// a transport error, an HTTP status or a served identity. An empty status
// means that the check can run.
func (e *executor) decide(raw rawReply, stream bool) replyOutcome {
	out := replyOutcome{wallSeconds: raw.wallSeconds, interrupted: raw.interrupted}
	success := raw.status >= 200 && raw.status <= 299
	valid := false
	if success {
		// Also for a reply that fails below: what it reported is kept.
		if stream {
			valid = parseStream(raw, &out)
		} else {
			valid = raw.err == nil && parsePlain(raw.data, &out)
		}
	}
	names := modelNames(raw.headers, raw.data)
	fail := func(failureType string) { out.status, out.failureType = "error", failureType }
	switch {
	case slices.ContainsFunc(names, func(name string) bool { return !slices.Contains(e.plan.Trial.AcceptServed, name) }):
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
	if !out.stop && !out.interrupted {
		e.servedModels = append(e.servedModels, names...)
	}
	return out
}

func parsePlain(data []byte, out *replyOutcome) bool {
	var reply chatReply
	if json.Unmarshal(data, &reply) != nil || len(reply.Choices) == 0 {
		return false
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

// parseStream reads the events up to the end marker or the first one that is
// not valid.
func parseStream(raw rawReply, out *replyOutcome) bool {
	tools := map[int]*toolCallOut{}
	var content strings.Builder
	var answer *int // the choice index of the reply
	events, _ := streamEvents(bytes.TrimPrefix(raw.data, []byte("\ufeff")))
	for _, event := range events {
		if string(event.data) == endMarker {
			out.content = content.String()
			for _, i := range slices.Sorted(maps.Keys(tools)) {
				out.toolCalls = append(out.toolCalls, *tools[i])
			}
			return out.finishReason != ""
		}
		var chunk streamChunk
		if json.Unmarshal(event.data, &chunk) != nil || !applyUsage(out, chunk.Usage) {
			return false
		}
		for _, choice := range chunk.Choices {
			// dot asks for one answer. Parts of two must not count as one.
			if answer == nil {
				answer = &choice.Index
			}
			if choice.Index != *answer {
				return false
			}
			if choice.FinishReason != "" {
				out.finishReason = choice.FinishReason
			}
			d := choice.Delta
			if out.firstOutput == nil && (d.Content != "" || d.Reasoning != "" || len(d.ToolCalls) > 0) {
				out.firstOutput = raw.arrivalOf(event.end)
			}
			content.WriteString(d.Content)
			for _, call := range d.ToolCalls {
				entry, ok := tools[call.Index]
				if !ok {
					entry = &toolCallOut{Type: "function"}
					tools[call.Index] = entry
				}
				if call.ID != "" {
					entry.ID = call.ID
				}
				if call.Function.Name != "" {
					entry.Function.Name = call.Function.Name
				}
				entry.Function.Arguments += call.Function.Arguments
			}
		}
	}
	return false // The end marker is missing.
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

// request sends one request and returns its outcome.
func (e *executor) request(ctx context.Context, req chatRequest, stream bool) replyOutcome {
	var raw rawReply
	start := time.Now()
	resp, err := e.post(ctx, req)
	if err != nil {
		raw.cutOff(ctx, err)
	} else {
		defer resp.Body.Close()
		raw.status = resp.StatusCode
		if e.plan.Route == "gateway" {
			raw.headers = resp.Header.Values("X-Omniroute-Model")
		}
		raw.readRaw(ctx, resp.Body, start, stream)
	}
	raw.wallSeconds = decimal(time.Since(start).Seconds())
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
	httpReq.Header.Set("Content-Type", "application/json")
	if e.key != "" {
		httpReq.Header.Set("Authorization", "Bearer "+e.key)
	}
	return e.client.Do(httpReq)
}
