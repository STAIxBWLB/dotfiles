package aieval

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"reflect"
	"strconv"
	"strings"
	"time"
)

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
	// Show makes text from the plan file safe for a terminal.
	Show func(text string) string
}

func (o RunOptions) show(text string) string {
	if o.Show == nil {
		return strconv.Quote(text)
	}
	return o.Show(text)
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
		Message      *struct {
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
	Choices []*struct {
		Index        int    `json:"index"`
		FinishReason string `json:"finish_reason"`
		Delta        struct {
			Role      string `json:"role"`
			Content   string `json:"content"`
			Reasoning string `json:"reasoning_content"`
			// Only the arrival of a fragment and its ID count. No streamed check
			// calls a tool.
			ToolCalls []map[string]json.RawMessage `json:"tool_calls"`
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

type executor struct {
	transport   http.RoundTripper
	url         string
	key         string
	timeout     time.Duration
	plan        Plan
	keepPrivate bool
	started     time.Time
	totalCtx    context.Context
	// served is what the replies so far agree on. saveServed keeps it in the
	// journal at once, since a tool case has two replies.
	served     servedModel
	saveServed func(servedModel) error
	saveErr    error
	// accepted holds the accept_served names, built with the first reply.
	accepted map[string]bool
	// cachedCases names the cases in which a reply reported cached tokens,
	// also when the stored total is missing.
	cachedCases map[string]bool
	// interrupted reports that a request was stopped before its reply was
	// complete.
	interrupted bool
}

// CheckPlanEligible runs the read-only eligibility checks shared by
// run --send and the no-send preview: harness version, plain-HTTP key
// rule, gateway resolution and stored/journaled run ID. It sends nothing
// and does not read the key value.
func CheckPlanEligible(home string, plan Plan, opts RunOptions) error {
	if err := plan.checkTrial(); err != nil {
		return err
	}
	store := NewStore(home)
	if err := store.checkHome(); err != nil {
		return err
	}
	if plan.Harness != opts.Version {
		return fmt.Errorf("plan was made by harness %s but this dot is %s. Run dot ai eval plan again", opts.show(plan.Harness), opts.Version)
	}
	if plan.KeyEnv != "" && !IsLoopback(plan.URL) && SchemeIsHTTP(plan.URL) && !plan.AllowHTTP {
		return errors.New("plain HTTP to a non-loopback endpoint with a key requires allow_http. Set allow_http in the trial endpoint")
	}
	if err := store.checkPlanGateway(plan, opts); err != nil {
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
	if hasRepositoryCases(plan.Trial) {
		// Before the key is read or a journal is written.
		return errors.New("this dot does not send repository cases yet. Check them with dot ai eval run PLAN-FILE --controls, or remove them from the trial to send its other cases")
	}
	key := ""
	if plan.KeyEnv != "" {
		key = os.Getenv(plan.KeyEnv)
		if key == "" {
			return fmt.Errorf("key variable %s is not set. Set %s and retry run --send", plan.KeyEnv, plan.KeyEnv)
		}
		// The transport trims or refuses other values, and then the value dot
		// looks for in a reply would not be the value it sent.
		if strings.ContainsFunc(key, func(r rune) bool { return r < '!' || r > '~' }) {
			return fmt.Errorf("key variable %s holds a character that is not visible ASCII, such as a space or a line break. Correct %s and retry run --send", plan.KeyEnv, plan.KeyEnv)
		}
	}
	totalCtx, cancel := context.WithTimeout(ctx, time.Duration(*plan.Trial.TotalTimeoutSecs)*time.Second)
	defer cancel()
	ex := &executor{
		transport:   http.DefaultTransport,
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
		return errors.Join(trialErr, fmt.Errorf("run %s is stored, but its summary cannot be written: %w. Do not send the plan again. Run dot ai eval show %s", summary.ID, err, summary.ID))
	}
	// Exit 0 when every case has a result and the run is stored; failed
	// cases still count as results.
	if trialErr != nil {
		return trialErr
	}
	if summary.Counts["missing"] > 0 {
		return errors.New("trial incomplete: some cases have no result. The run is stored; check dot ai eval show")
	}
	if ex.interrupted {
		return errors.New("trial interrupted: a request was stopped before its reply was complete. The run is stored; check dot ai eval show")
	}
	return nil
}

// Preview prints what run --send would do, without making requests.
func Preview(plan Plan, opts RunOptions) error {
	w := opts.Out
	if opts.JSON {
		enc := json.NewEncoder(w)
		enc.SetIndent("", "  ")
		return enc.Encode(PlanSummary{
			Schema:       "dot.ai.eval.preview/v1",
			ID:           plan.Trial.ID,
			Route:        plan.Route,
			Gateway:      plan.Gateway,
			URL:          plan.URL,
			Model:        plan.Trial.Model,
			Harness:      plan.Harness,
			Requests:     plan.Requests,
			TokenBudget:  plan.TokenBudget,
			Checksum:     plan.Checksum,
			KeyEnv:       plan.KeyEnv,
			KeySet:       plan.KeyEnv != "" && os.Getenv(plan.KeyEnv) != "",
			Repositories: plan.Repositories,
		})
	}
	if _, err := fmt.Fprintf(w, "dry run: %d requests, %d output tokens maximum, url %s, model %s\n",
		plan.Requests, plan.TokenBudget, opts.show(plan.URL), opts.show(plan.Trial.Model)); err != nil {
		return err
	}
	if hasRepositoryCases(plan.Trial) {
		if err := PrintRepositories(w, plan, opts.show); err != nil {
			return err
		}
		_, err := fmt.Fprintln(w, "no requests sent and no container started. Add --controls to check the repository cases. This dot does not send them yet.")
		return err
	}
	_, err := fmt.Fprintln(w, "no requests sent. Add --send to run the plan.")
	return err
}

// redact replaces the key in reply text that dot keeps or prints.
func (e *executor) redact(text string) string {
	if e.key == "" {
		return text
	}
	return strings.ReplaceAll(text, e.key, "[key redacted]")
}

// hasKey reports whether reply text that dot would send on holds the key.
func (e *executor) hasKey(text string) bool {
	return e.key != "" && strings.Contains(text, e.key)
}

// caseEnd tells the trial how a case ended, apart from its result.
type caseEnd struct {
	stop        bool // a served identity ends the trial
	interrupted bool // an interrupt or the total timeout stopped a request
}

// caseResult builds the stored Case for one trial case. A case with a stopped
// request has no result, unless the reply named a model that is not accepted.
func (e *executor) caseResult(tc TrialCase, prompt, output string, outs ...replyOutcome) (Case, caseEnd) {
	var end caseEnd
	for _, o := range outs {
		end.stop = end.stop || o.stop
		end.interrupted = end.interrupted || o.interrupted
	}
	if end.interrupted && !end.stop {
		return missingCase(tc), end
	}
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
				if c.Status != "error" {
					c.Status, c.FailureType = "error", "invalid-reply"
				}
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
	if e.keepPrivate {
		c.Private = &Private{Prompt: e.redact(prompt), Output: e.redact(output)}
	}
	c.FinishReason = e.redact(c.FinishReason)
	return c, end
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
	if !json.Valid(raw) || repeatedKey(raw, false) {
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
	short := strings.TrimRight(digits, "0")
	shift := int64(len(digits)-len(short)) - int64(len(fraction))
	return json.Number(sign + short + "e" + addToExponent(exponent, shift))
}

// addToExponent adds n to an exponent of any length, digit by digit.
func addToExponent(exponent string, n int64) string {
	digits, negative := strings.CutPrefix(exponent, "-")
	digits = strings.TrimLeft(strings.TrimPrefix(digits, "+"), "0")
	sign := ""
	if negative {
		sign, n = "-", -n
	}
	if len(digits) <= 18 { // It fits an int64, and the sum can change sign.
		value, _ := strconv.ParseInt("0"+digits, 10, 64)
		if value += n; negative {
			value = -value
		}
		return strconv.FormatInt(value, 10)
	}
	sum := []byte(digits)
	for i := len(sum) - 1; i >= 0 && n != 0; i-- {
		n += int64(sum[i] - '0')
		digit := n % 10
		n /= 10
		if digit < 0 {
			digit += 10
			n--
		}
		sum[i] = byte('0' + digit)
	}
	text := string(sum)
	if n > 0 {
		text = strconv.FormatInt(n, 10) + text
	}
	return sign + strings.TrimLeft(text, "0")
}
