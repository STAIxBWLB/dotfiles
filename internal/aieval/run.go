package aieval

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"net/http"
	"os"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"time"
)

const maxReplyBytes = 8 << 20

const firstOutputDefinition = "first non-empty content, reasoning or tool-call fragment on a streamed reply"

// RunOptions controls a run --send. Out receives the summary; Version is
// the harness version the plan must bind to.
type RunOptions struct {
	KeepPrivate bool
	JSON        bool
	Out         io.Writer
	Version     string
	// Resolve re-resolves a gateway name to its inference URL at run
	// time; supplied by the CLI, which owns gateway config access.
	Resolve func(name string) (string, error)
}

type chatMessage struct {
	Role       string        `json:"role"`
	Content    any           `json:"content,omitempty"`
	ToolCallID string        `json:"tool_call_id,omitempty"`
	ToolCalls  []toolCallOut `json:"tool_calls,omitempty"`
	Name       string        `json:"name,omitempty"`
}

type toolCallOut struct {
	ID       string       `json:"id"`
	Type     string       `json:"type"`
	Function functionCall `json:"function"`
}

type functionCall struct {
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

type chatRequest struct {
	Model           string        `json:"model"`
	Messages        []chatMessage `json:"messages"`
	Stream          bool          `json:"stream,omitempty"`
	Seed            *int64        `json:"seed,omitempty"`
	MaxTokens       *int64        `json:"max_tokens,omitempty"`
	ReasoningEffort string        `json:"reasoning_effort,omitempty"`
	Tools           []toolSpec    `json:"tools,omitempty"`
	ToolChoice      any           `json:"tool_choice,omitempty"`
}

type toolSpec struct {
	Type     string       `json:"type"`
	Function toolFunction `json:"function"`
}

type toolFunction struct {
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	Parameters  json.RawMessage `json:"parameters"`
}

type chatReply struct {
	Choices []struct {
		FinishReason string `json:"finish_reason"`
		Message      struct {
			Role      string `json:"role"`
			Content   string `json:"content"`
			ToolCalls []struct {
				ID       string `json:"id"`
				Type     string `json:"type"`
				Function struct {
					Name      string `json:"name"`
					Arguments string `json:"arguments"`
				} `json:"function"`
			} `json:"tool_calls"`
		} `json:"message"`
	} `json:"choices"`
	Usage *chatReplyUsage `json:"usage"`
}

type streamChunk struct {
	Choices []struct {
		FinishReason string `json:"finish_reason"`
		Delta        struct {
			Role      string `json:"role"`
			Content   string `json:"content"`
			Reasoning string `json:"reasoning_content"`
			ToolCalls []struct {
				Index    int    `json:"index"`
				ID       string `json:"id"`
				Type     string `json:"type"`
				Function struct {
					Name      string `json:"name"`
					Arguments string `json:"arguments"`
				} `json:"function"`
			} `json:"tool_calls"`
		} `json:"delta"`
	} `json:"choices"`
	Usage *chatReplyUsage `json:"usage"`
}

type chatReplyUsage struct {
	PromptTokens        *int64 `json:"prompt_tokens"`
	CompletionTokens    *int64 `json:"completion_tokens"`
	TotalTokens         *int64 `json:"total_tokens"`
	PromptTokensDetails *struct {
		CachedTokens *int64 `json:"cached_tokens"`
	} `json:"prompt_tokens_details"`
	CompletionTokensDetails *struct {
		ReasoningTokens *int64 `json:"reasoning_tokens"`
	} `json:"completion_tokens_details"`
}

// replyOutcome is one request's classified result.
type replyOutcome struct {
	status       string // pass, fail, or error
	failureType  string
	finishReason string
	// models are the distinct served models the reply reported, in its body
	// and, on a gateway route, in its X-Omniroute-Model headers.
	models       []string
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
	// badUsage reports a negative token count.
	badUsage bool
}

type executor struct {
	client       *http.Client
	url          string
	key          string
	timeout      time.Duration
	plan         Plan
	keepPrivate  bool
	started      time.Time
	totalCtx     context.Context
	servedModels []string
	// cachedCases names the cases in which a reply reported cached tokens,
	// also when the stored total is missing.
	cachedCases map[string]bool
}

// CheckPlanEligible runs the read-only eligibility checks shared by
// run --send and the no-send preview: harness version, plain-HTTP key
// rule, gateway resolution and stored/journaled run ID. It sends nothing
// and does not read the key value.
func CheckPlanEligible(home string, plan Plan, opts RunOptions) error {
	store := NewStore(home)
	if err := store.checkHome(); err != nil {
		return err
	}
	if plan.Harness != opts.Version {
		return fmt.Errorf("plan was made by harness %s but this dot is %s. Run dot ai eval plan again", plan.Harness, opts.Version)
	}
	if plan.KeyEnv != "" && !IsLoopback(plan.URL) && SchemeIsHTTP(plan.URL) && !plan.AllowHTTP {
		return errors.New("plain HTTP to a non-loopback endpoint with a key requires allow_http. Set allow_http in the trial endpoint")
	}
	if err := store.checkPlanGateway(plan, opts.Resolve); err != nil {
		return err
	}
	if err := store.refuseDuplicate(plan.Trial.ID); err != nil {
		return err
	}
	return nil
}

// RunPlan executes a plan: checks it, acquires the run lock, writes the
// journal, runs cases serially, stores the run, and removes the journal.
// It returns nil only when every case has a result and the run stored.
func RunPlan(ctx context.Context, home string, plan Plan, opts RunOptions) error {
	store := NewStore(home)
	if err := CheckPlanEligible(home, plan, opts); err != nil {
		return err
	}
	key := ""
	if plan.KeyEnv != "" {
		key = os.Getenv(plan.KeyEnv)
		if key == "" {
			return fmt.Errorf("key variable %s is not set. Set %s and retry run --send", plan.KeyEnv, plan.KeyEnv)
		}
	}
	totalCtx, cancel := context.WithTimeout(ctx, time.Duration(*plan.Trial.TotalTimeoutSecs)*time.Second)
	defer cancel()
	ex := &executor{
		client: &http.Client{Timeout: time.Duration(*plan.Trial.RequestTimeoutSecs) * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		}},
		url:         plan.URL,
		key:         key,
		timeout:     time.Duration(*plan.Trial.RequestTimeoutSecs) * time.Second,
		plan:        plan,
		keepPrivate: opts.KeepPrivate,
		started:     time.Now().UTC(),
		cachedCases: map[string]bool{},
		totalCtx:    totalCtx,
	}
	stored, trialErr := store.runTrial(totalCtx, plan, ex)
	if !stored {
		// The store may hold nothing, or another run, under this ID.
		return trialErr
	}
	summary, err := store.runSummary(plan.Trial.ID, ex.cachedCases)
	if err != nil {
		return errors.Join(trialErr, err)
	}
	if err := printRunSummary(opts.Out, opts.JSON, summary); err != nil {
		return errors.Join(trialErr, err)
	}
	// Exit 0 when every case has a result and the run is stored; failed
	// cases still count as results.
	if trialErr != nil {
		return trialErr
	}
	if summary.Counts["missing"] > 0 {
		return errors.New("trial incomplete: some cases have no result. The run is stored; check dot ai eval show")
	}
	return nil
}

// Preview prints what run --send would do, without making requests.
func Preview(plan Plan, w io.Writer, asJSON bool) error {
	if asJSON {
		enc := json.NewEncoder(w)
		enc.SetIndent("", "  ")
		return enc.Encode(PlanSummary{
			Schema:      "dot.ai.eval.preview/v1",
			ID:          plan.Trial.ID,
			Route:       plan.Route,
			Gateway:     plan.Gateway,
			URL:         plan.URL,
			Model:       plan.Trial.Model,
			Harness:     plan.Harness,
			Requests:    plan.Requests,
			TokenBudget: plan.TokenBudget,
			Checksum:    plan.Checksum,
			KeyEnv:      plan.KeyEnv,
			KeySet:      plan.KeyEnv != "" && os.Getenv(plan.KeyEnv) != "",
		})
	}
	if _, err := fmt.Fprintf(w, "dry run: %d requests, %d output tokens maximum, url %s, model %s\n",
		plan.Requests, plan.TokenBudget, plan.URL, plan.Trial.Model); err != nil {
		return err
	}
	if _, err := fmt.Fprintln(w, "no requests sent. Add --send to run the plan."); err != nil {
		return err
	}
	return nil
}

func (e *executor) request(ctx context.Context, req chatRequest, stream bool) (replyOutcome, error) {
	body, err := json.Marshal(req)
	if err != nil {
		return replyOutcome{}, errors.New("cannot encode the request")
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, e.url+"/chat/completions", bytes.NewReader(body))
	if err != nil {
		return replyOutcome{}, errors.New("cannot build the request")
	}
	httpReq.Header.Set("Content-Type", "application/json")
	if e.key != "" {
		httpReq.Header.Set("Authorization", "Bearer "+e.key)
	}
	start := time.Now()
	resp, err := e.client.Do(httpReq)
	out := replyOutcome{}
	if err != nil {
		out.wallSeconds = decimal(time.Since(start).Seconds())
		if isTimeoutErr(err) {
			out.status, out.failureType = "error", "timeout"
		} else {
			out.status, out.failureType = "error", "connection"
		}
		return out, nil
	}
	defer resp.Body.Close()
	if e.plan.Route == "gateway" {
		for _, name := range resp.Header.Values("X-Omniroute-Model") {
			out.addModel(name)
		}
	}
	capped := &cappedReader{r: resp.Body, left: maxReplyBytes}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		data, err := io.ReadAll(capped)
		out.addModels(data)
		out.status, out.failureType = "error", "http-"+strconv.Itoa(resp.StatusCode)
		if err != nil && ctx.Err() != nil {
			// The interrupt or the total timeout cut the reply short.
			out.failRead(err)
		}
	} else if stream {
		readStream(capped, start, &out)
	} else {
		readReply(capped, &out)
	}
	out.wallSeconds = decimal(time.Since(start).Seconds())
	if out.badUsage {
		out.inputTokens, out.outputTokens, out.reasoning, out.cached = nil, nil, nil, nil
		out.status, out.failureType = "error", "invalid-reply"
	}
	e.checkIdentity(&out)
	return out, nil
}

var errReplyTooLarge = errors.New("reply exceeds the size limit")

// cappedReader fails when the reply holds more than left bytes, line endings
// included.
type cappedReader struct {
	r    io.Reader
	left int64
}

func (c *cappedReader) Read(p []byte) (int, error) {
	if c.left == 0 {
		var extra [1]byte
		n, err := c.r.Read(extra[:])
		if n > 0 {
			return 0, errReplyTooLarge
		}
		return 0, err
	}
	n, err := c.r.Read(p[:min(int64(len(p)), c.left)])
	c.left -= int64(n)
	return n, err
}

// failRead classifies an error met while the reply was read.
func (out *replyOutcome) failRead(err error) {
	out.status = "error"
	switch {
	case errors.Is(err, errReplyTooLarge):
		out.failureType = "reply-too-large"
	case isTimeoutErr(err):
		out.failureType = "timeout"
	default:
		out.failureType = "connection"
	}
}

func (out *replyOutcome) addModel(name string) {
	if name != "" && !slices.Contains(out.models, name) {
		out.models = append(out.models, name)
	}
}

// addModels adds every model name at the top level of a JSON reply. Decoding
// into a struct keeps only the last of two model fields and nothing of a reply
// that is cut or broken, so the names are read token by token.
func (out *replyOutcome) addModels(data []byte) {
	dec := json.NewDecoder(bytes.NewReader(data))
	depth, key, isKey := 0, "", false
	for {
		token, err := dec.Token()
		if err != nil {
			return
		}
		switch token := token.(type) {
		case json.Delim:
			if token == '{' || token == '[' {
				depth++
				isKey = depth == 1 && token == '{'
				if depth == 1 && token == '[' {
					return // Not a reply object.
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
			if depth == 1 && strings.EqualFold(key, "model") {
				out.addModel(token)
			}
		}
		if depth == 1 {
			isKey = true // A value of the reply object has ended.
		}
	}
}

func readReply(body io.Reader, out *replyOutcome) {
	data, err := io.ReadAll(body)
	// A reply that is cut or broken may still name another model.
	out.addModels(data)
	if err != nil {
		out.failRead(err)
		return
	}
	var reply chatReply
	err = json.Unmarshal(data, &reply)
	if err != nil || len(reply.Choices) == 0 {
		out.status, out.failureType = "error", "invalid-reply"
		return
	}
	out.finishReason = reply.Choices[0].FinishReason
	out.content = reply.Choices[0].Message.Content
	for _, call := range reply.Choices[0].Message.ToolCalls {
		out.toolCalls = append(out.toolCalls, toolCallOut{
			ID: call.ID, Type: call.Type,
			Function: functionCall{Name: call.Function.Name, Arguments: call.Function.Arguments},
		})
	}
	applyUsage(out, reply.Usage)
}

func applyUsage(out *replyOutcome, u *chatReplyUsage) {
	if u == nil {
		return
	}
	// A negative count is impossible, so none of the reply's counts is kept.
	for _, v := range []*int64{u.PromptTokens, u.CompletionTokens, u.TotalTokens} {
		if v != nil && *v < 0 {
			out.badUsage = true
		}
	}
	if u.PromptTokensDetails != nil && u.PromptTokensDetails.CachedTokens != nil && *u.PromptTokensDetails.CachedTokens < 0 {
		out.badUsage = true
	}
	if u.CompletionTokensDetails != nil && u.CompletionTokensDetails.ReasoningTokens != nil && *u.CompletionTokensDetails.ReasoningTokens < 0 {
		out.badUsage = true
	}
	if out.badUsage {
		return
	}
	if u.PromptTokens != nil {
		out.inputTokens = u.PromptTokens
	}
	if u.CompletionTokens != nil {
		out.outputTokens = u.CompletionTokens
	}
	if u.PromptTokensDetails != nil && u.PromptTokensDetails.CachedTokens != nil {
		out.cached = u.PromptTokensDetails.CachedTokens
	}
	if u.CompletionTokensDetails != nil && u.CompletionTokensDetails.ReasoningTokens != nil {
		out.reasoning = u.CompletionTokensDetails.ReasoningTokens
	}
}

// readStream reads server-sent events as they arrive, so the first output is
// timed when it comes in and not when the reply is complete. After a broken
// event it reads on, but only for the model names.
func readStream(body io.Reader, start time.Time, out *replyOutcome) {
	invalid := func() { out.status, out.failureType = "error", "invalid-reply" }
	tools := map[int]*toolCallOut{}
	var content strings.Builder
	var plain bytes.Buffer // a reply that is no event stream
	broken, started, isPlain := false, false, false
	lines := bufio.NewReader(body)
	for {
		line, err := lines.ReadString('\n')
		text := strings.TrimSpace(line)
		if !started && text != "" {
			started, isPlain = true, text[0] == '{'
		}
		data, isData := strings.CutPrefix(text, "data:")
		data = strings.TrimSpace(data)
		if isData {
			out.addModels([]byte(data))
		}
		if isPlain {
			plain.WriteString(line)
			if err != nil {
				out.addModels(plain.Bytes())
			}
		}
		if err != nil && !errors.Is(err, io.EOF) && !broken {
			out.failRead(err)
			return
		}
		if isData && data == "[DONE]" {
			break
		}
		var chunk streamChunk
		if isData && !broken {
			broken = json.Unmarshal([]byte(data), &chunk) != nil
		}
		if isData && !broken {
			applyUsage(out, chunk.Usage)
			for _, choice := range chunk.Choices {
				if choice.FinishReason != "" {
					out.finishReason = choice.FinishReason
				}
				d := choice.Delta
				if out.firstOutput == nil && (d.Content != "" || d.Reasoning != "" || len(d.ToolCalls) > 0) {
					out.firstOutput = ptrDecimal(decimal(time.Since(start).Seconds()))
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
		if err != nil {
			invalid() // The end marker is missing.
			return
		}
	}
	if broken || out.finishReason == "" {
		invalid()
		return
	}
	out.content = content.String()
	for _, i := range slices.Sorted(maps.Keys(tools)) {
		out.toolCalls = append(out.toolCalls, *tools[i])
	}
}

func isTimeoutErr(err error) bool {
	var netErr interface{ Timeout() bool }
	if errors.As(err, &netErr) && netErr.Timeout() {
		return true
	}
	return errors.Is(err, context.DeadlineExceeded)
}

func (e *executor) redact(text string) string {
	if e.key == "" {
		return text
	}
	return strings.ReplaceAll(text, e.key, "[key redacted]")
}

// caseResult builds the stored Case for one trial case.
func (e *executor) caseResult(tc TrialCase, prompts []string, outs []replyOutcome) Case {
	c := Case{
		ID: tc.ID, Kind: "service", Category: tc.Category,
		FinishReason: lastFinish(outs), Requests: ptrInt64(int64(len(outs))),
	}
	if len(outs) == 1 {
		applyOutcome(&c, outs[0])
	} else if len(outs) == 2 {
		// Tool case: one row, requests 2, summed tokens and wall time.
		c.WallSeconds = ptrDecimal(decimal(0))
		for _, o := range outs {
			*c.WallSeconds += o.wallSeconds
			if o.status == "error" {
				c.Status, c.FailureType = "error", o.failureType
			} else if o.status == "fail" && c.Status != "error" {
				c.Status, c.FailureType = "fail", o.failureType
			}
		}
		if c.Status == "" {
			c.Status = "pass"
		}
		// A total is stored only when both replies report the count.
		sumInt := func(f func(replyOutcome) *int64) *int64 {
			a, b := f(outs[0]), f(outs[1])
			if a == nil || b == nil {
				return nil
			}
			if *a > math.MaxInt64-*b {
				c.Status, c.FailureType = "error", "invalid-reply"
				return nil
			}
			return ptrInt64(*a + *b)
		}
		c.InputTokens = sumInt(func(o replyOutcome) *int64 { return o.inputTokens })
		c.OutputTokens = sumInt(func(o replyOutcome) *int64 { return o.outputTokens })
		c.ReasoningTokens = sumInt(func(o replyOutcome) *int64 { return o.reasoning })
		c.CachedTokens = sumInt(func(o replyOutcome) *int64 { return o.cached })
	}
	for _, o := range outs {
		if o.cached != nil && *o.cached > 0 && e.cachedCases != nil {
			e.cachedCases[tc.ID] = true
		}
	}
	if e.keepPrivate && len(prompts) > 0 {
		c.Private = &Private{Prompt: e.redact(prompts[len(prompts)-1])}
	}
	c.FinishReason = e.redact(c.FinishReason)
	return c
}

func applyOutcome(c *Case, o replyOutcome) {
	c.Status = o.status
	c.FailureType = o.failureType
	c.WallSeconds = ptrDecimal(o.wallSeconds)
	c.InputTokens, c.OutputTokens = o.inputTokens, o.outputTokens
	c.ReasoningTokens, c.CachedTokens = o.reasoning, o.cached
	c.FirstOutputSeconds = o.firstOutput
}

func lastFinish(outs []replyOutcome) string {
	if len(outs) == 0 {
		return ""
	}
	return outs[len(outs)-1].finishReason
}

func ptrInt64(v int64) *int64 { return &v }

func ptrDecimal(v decimal) *decimal { return &v }

func containsAll(text string, needles []string) bool {
	for _, n := range needles {
		if !strings.Contains(text, n) {
			return false
		}
	}
	return true
}

// jsonEqual compares two JSON documents. Key order and the way a number is
// written do not count; a repeated key or anything after the document does.
func jsonEqual(a, b json.RawMessage) bool {
	av, okA := comparableJSON(a)
	bv, okB := comparableJSON(b)
	return okA && okB && reflect.DeepEqual(av, bv)
}

func comparableJSON(raw json.RawMessage) (any, bool) {
	if !json.Valid(raw) || repeatedKey(raw) {
		return nil, false
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	d.UseNumber()
	var v any
	if d.Decode(&v) != nil {
		return nil, false
	}
	return exactNumbers(v), true
}

func exactNumbers(v any) any {
	switch v := v.(type) {
	case json.Number:
		return exactNumber(v.String())
	case []any:
		for i := range v {
			v[i] = exactNumbers(v[i])
		}
	case map[string]any:
		for k := range v {
			v[k] = exactNumbers(v[k])
		}
	}
	return v
}

// exactNumber gives equal JSON numbers one spelling: significant digits and a
// power of ten. It moves digits only and never expands an exponent, so a reply
// cannot make it build a huge number.
func exactNumber(text string) json.Number {
	mantissa, exponent, _ := strings.Cut(strings.ToLower(text), "e")
	sign := ""
	if rest, negative := strings.CutPrefix(mantissa, "-"); negative {
		sign, mantissa = "-", rest
	}
	whole, fraction, _ := strings.Cut(mantissa, ".")
	digits := strings.TrimLeft(whole+fraction, "0")
	if digits == "" {
		return "0"
	}
	power := int64(0)
	if exponent != "" {
		var err error
		if power, err = strconv.ParseInt(exponent, 10, 32); err != nil {
			return json.Number(text) // Equal only to the same text.
		}
	}
	short := strings.TrimRight(digits, "0")
	power += int64(len(digits)-len(short)) - int64(len(fraction))
	return json.Number(sign + short + "e" + strconv.FormatInt(power, 10))
}
