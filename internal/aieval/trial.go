package aieval

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net"
	"net/url"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/STAIxBWLB/dotfiles/internal/config"
)

// TrialSchema is the exchange format for a service trial. A trial is an
// input, never a stored record: dot plan resolves it into a plan, and
// dot run executes the plan.
const TrialSchema = "dot.ai.eval.trial/v1"

type Trial struct {
	Schema             string        `json:"schema"`
	ID                 string        `json:"id"`
	RerunOf            string        `json:"rerun_of,omitempty"`
	CacheState         string        `json:"cache_state"`
	Endpoint           TrialEndpoint `json:"endpoint"`
	Model              string        `json:"model"`
	AcceptServed       []string      `json:"accept_served"`
	MaxOutputTokens    *int64        `json:"max_output_tokens"`
	Seed               *int64        `json:"seed,omitempty"`
	ReasoningEffort    string        `json:"reasoning_effort,omitempty"`
	RequestTimeoutSecs *int64        `json:"request_timeout_seconds"`
	TotalTimeoutSecs   *int64        `json:"total_timeout_seconds"`
	Config             *TrialConfig  `json:"config,omitempty"`
	Sandbox            *Sandbox      `json:"sandbox,omitempty"`
	Cases              []TrialCase   `json:"cases"`
}

// Sandbox names the container limits every repository case runs under.
// It is required exactly when the trial has a repository case.
type Sandbox struct {
	Runtime     string `json:"runtime"`
	MemoryBytes *int64 `json:"memory_bytes"`
	WorkBytes   *int64 `json:"work_bytes"`
	CPUs        *int64 `json:"cpus"`
	PIDs        *int64 `json:"pids"`
}

func (s *Sandbox) validate() error {
	if s == nil {
		return nil
	}
	if s.Runtime != "docker" && s.Runtime != "podman" {
		return errors.New("sandbox runtime must be docker or podman")
	}
	for _, f := range []struct {
		name string
		v    *int64
	}{{"memory_bytes", s.MemoryBytes}, {"work_bytes", s.WorkBytes}, {"cpus", s.CPUs}, {"pids", s.PIDs}} {
		if f.v == nil || *f.v <= 0 {
			return errors.New("sandbox " + f.name + " must be a positive integer")
		}
	}
	if *s.MemoryBytes <= *s.WorkBytes {
		return errors.New("sandbox memory_bytes must be larger than work_bytes, because the writable directory counts against the memory limit")
	}
	return nil
}

// TrialEndpoint names exactly one of a configured gateway or a direct
// inference URL. KeyEnv names the environment variable holding the key;
// the value is read only by run --send, never stored.
type TrialEndpoint struct {
	Gateway   string `json:"gateway,omitempty"`
	URL       string `json:"url,omitempty"`
	KeyEnv    string `json:"key_env,omitempty"`
	AllowHTTP bool   `json:"allow_http,omitempty"`
}

// TrialConfig carries the declared serving context. dot records it in the
// run but never verifies it: the harness has no access to the serving host.
type TrialConfig struct {
	Revision       string   `json:"revision,omitempty"`
	RuntimeDigest  string   `json:"runtime_digest,omitempty"`
	Quantization   string   `json:"quantization,omitempty"`
	CacheDtype     string   `json:"cache_dtype,omitempty"`
	TensorParallel *int64   `json:"tensor_parallel,omitempty"`
	Devices        []string `json:"devices,omitempty"`
	Placement      string   `json:"placement,omitempty"`
	ContextTokens  *int64   `json:"context_tokens,omitempty"`
	DraftModel     string   `json:"draft_model,omitempty"`
	Scenario       string   `json:"scenario,omitempty"`
}

type TrialCase struct {
	ID             string          `json:"id"`
	Kind           string          `json:"kind"`
	Check          string          `json:"check"`
	Category       string          `json:"category"`
	Prompt         string          `json:"prompt,omitempty"`
	ExpectContains []string        `json:"expect_contains,omitempty"`
	ExpectJSON     json.RawMessage `json:"expect_json,omitempty"`
	Tool           *TrialTool      `json:"tool,omitempty"`
	ExpectArgs     json.RawMessage `json:"expect_arguments,omitempty"`
	ToolResult     string          `json:"tool_result,omitempty"`
	Question       string          `json:"question,omitempty"`
	Needle         string          `json:"needle,omitempty"`
	FillerWords    *int64          `json:"filler_words,omitempty"`
	DepthPercent   *int64          `json:"depth_percent,omitempty"`
	Requests       *int64          `json:"requests,omitempty"`
	Concurrency    *int64          `json:"concurrency,omitempty"`
	Repository     *RepositoryCase `json:"repository,omitempty"`
}

// RepositoryCase is the repository of a repository case. The path is
// read by plan and run only; only the source label is stored.
type RepositoryCase struct {
	Source       string   `json:"source"`
	Repository   string   `json:"repository"`
	Base         string   `json:"base"`
	Reference    string   `json:"reference"`
	Prompt       string   `json:"prompt"`
	ContextPaths []string `json:"context_paths,omitempty"`
	EditPaths    []string `json:"edit_paths"`
	CheckPaths   []string `json:"check_paths"`
	Image        string   `json:"image"`
	Command      []string `json:"command"`
	BuildCommand []string `json:"build_command,omitempty"`
	TimeoutSecs  *int64   `json:"timeout_seconds"`
}

type TrialTool struct {
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	Parameters  json.RawMessage `json:"parameters"`
}

// ResolvedTrial is a validated trial plus the endpoint resolution plan made.
type ResolvedTrial struct {
	Trial
	Route  string // "gateway" or "direct"
	Target string // gateway name, or "" for direct
	URL    string // inference base, ending in /v1
}

// DecodeTrial parses and validates a trial file. Unknown or repeated
// fields are refused, as with the run exchange format.
func DecodeTrial(data []byte) (Trial, error) {
	var trial Trial
	if !utf8.Valid(data) {
		return trial, errors.New("trial file is not UTF-8. Save it as UTF-8 and retry")
	}
	if !json.Valid(data) {
		return trial, errors.New("malformed trial JSON. Check the file syntax and retry")
	}
	if !ValidJSONSurrogates(data) {
		return trial, errors.New("trial JSON contains an unpaired UTF-16 surrogate escape. Correct the affected string and retry")
	}
	if err := CheckJSON(data, reflect.TypeFor[Trial](), "trial", TrialSchema); err != nil {
		return trial, err
	}
	if err := json.Unmarshal(data, &trial); err != nil {
		return trial, errors.New("invalid trial JSON value. Check the dot.ai.eval.trial/v1 field types and retry")
	}
	if err := trial.validate(); err != nil {
		return trial, err
	}
	return trial, trial.checkGiven(data)
}

// checkGiven refuses fields that a case's check does not use, in the text the
// trial was read from: a decoded case no longer tells an empty field from an
// absent one.
func (t Trial) checkGiven(data []byte) error {
	var given struct {
		Cases []map[string]json.RawMessage `json:"cases"`
	}
	if err := json.Unmarshal(data, &given); err != nil || len(given.Cases) != len(t.Cases) {
		return errors.New("invalid trial JSON value. Check the dot.ai.eval.trial/v1 field types and retry")
	}
	for i, c := range t.Cases {
		if err := unusedField(c.Check, given.Cases[i]); err != nil {
			return fmt.Errorf("case %s: %w", c.ID, err)
		}
	}
	return nil
}

func (t Trial) validate() error {
	if t.Schema != TrialSchema {
		return errors.New("unsupported trial schema. Use a dot.ai.eval.trial/v1 document")
	}
	if !validID.MatchString(t.ID) || (t.RerunOf != "" && !validID.MatchString(t.RerunOf)) {
		return errors.New("invalid trial id or rerun_of. Use 1 to 64 lowercase letters, digits, dots, underscores or hyphens, starting with a letter or digit")
	}
	if t.CacheState != "cold" && t.CacheState != "warm" {
		return errors.New("invalid cache_state. Use cold or warm")
	}
	if t.Model == "" {
		return errors.New("trial model is required. Name the requested model")
	}
	if len(t.AcceptServed) == 0 {
		return errors.New("trial accept_served must name at least one served model. Add the model names the trial accepts")
	}
	for _, name := range t.AcceptServed {
		if name == "" {
			return errors.New("trial accept_served must not contain an empty model name")
		}
	}
	if t.MaxOutputTokens == nil || *t.MaxOutputTokens <= 0 {
		return errors.New("trial max_output_tokens must be a positive integer")
	}
	if t.Seed != nil && *t.Seed < 0 {
		return errors.New("trial seed must be a non-negative integer")
	}
	if t.RequestTimeoutSecs == nil || *t.RequestTimeoutSecs <= 0 || *t.RequestTimeoutSecs > maxTimeoutSecs {
		return errors.New("trial request_timeout_seconds must be a positive integer within the representable duration range")
	}
	if t.TotalTimeoutSecs == nil || *t.TotalTimeoutSecs <= 0 || *t.TotalTimeoutSecs > maxTimeoutSecs {
		return errors.New("trial total_timeout_seconds must be a positive integer within the representable duration range")
	}
	if err := t.Endpoint.validate(); err != nil {
		return err
	}
	if err := t.Config.validate(); err != nil {
		return err
	}
	if err := t.Sandbox.validate(); err != nil {
		return err
	}
	if len(t.Cases) == 0 {
		return errors.New("trial cases must contain at least one case")
	}
	hasRepository := false
	seen := make(map[string]bool, len(t.Cases))
	for _, c := range t.Cases {
		if !validID.MatchString(c.ID) {
			return errors.New("invalid case id. Use 1 to 64 lowercase letters, digits, dots, underscores or hyphens, starting with a letter or digit")
		}
		if seen[c.ID] {
			return fmt.Errorf("duplicate case id %s. Give each case in the trial a unique id", c.ID)
		}
		seen[c.ID] = true
		if c.Kind == "repository" {
			hasRepository = true
		}
		if err := c.validate(); err != nil {
			return fmt.Errorf("case %s: %w", c.ID, err)
		}
	}
	if hasRepository && t.Sandbox == nil {
		return errors.New("trial sandbox is required when it has a repository case. Add sandbox with runtime, memory_bytes, work_bytes, cpus and pids")
	}
	if !hasRepository && t.Sandbox != nil {
		return errors.New("trial sandbox is only used by repository cases. Remove sandbox or add a repository case")
	}
	requests := t.Requests()
	if requests == 0 {
		return errors.New("trial request count overflows. Reduce requests or the number of cases")
	}
	if *t.MaxOutputTokens > math.MaxInt64/int64(requests) {
		return errors.New("trial max_output_tokens is too large for the request count. Reduce max_output_tokens or the number of cases")
	}
	return nil
}

func (e TrialEndpoint) validate() error {
	if (e.Gateway == "") == (e.URL == "") {
		return errors.New("trial endpoint must name exactly one of gateway or url. Set one and remove the other")
	}
	if e.Gateway != "" && !config.ValidGatewayName(e.Gateway) {
		return errors.New("invalid trial endpoint gateway. Use a configured ai.gateways name")
	}
	if e.URL != "" {
		// The shared check names ai.gateways, which a direct URL does not use.
		if config.ValidateGatewayEndpointURL(e.URL) != nil {
			return errors.New("invalid endpoint.url in the trial file. Set it to an absolute HTTP(S) URL that ends in /v1, with a valid port and without credentials, query, or fragment")
		}
	}
	if e.KeyEnv != "" && !validEnvName.MatchString(e.KeyEnv) {
		return errors.New("invalid trial endpoint key_env. Name an environment variable such as EVAL_KEY")
	}
	return nil
}

func (c *TrialConfig) validate() error {
	if c == nil {
		return nil
	}
	return nonnegative(*c)
}

func (c TrialCase) validate() error {
	if c.Kind == "load" {
		if c.Prompt == "" || c.Requests == nil || *c.Requests < 1 || c.Concurrency == nil || *c.Concurrency < 1 || *c.Concurrency > *c.Requests {
			return errors.New("load cases need prompt, a positive requests count and a concurrency between 1 and requests")
		}
		if c.Check != c.Category {
			return errors.New("case check must equal category. Set category to the check name")
		}
		return nil
	}
	if c.Kind == "repository" {
		if c.Check != c.Category {
			return errors.New("case check must equal category. Set category to the check name")
		}
		return c.Repository.validate(c.Check)
	}
	if c.Kind != "service" {
		return errors.New("invalid case kind. Service cases use kind service or load with prompt, requests and concurrency; repository cases use kind repository")
	}
	if c.Check != c.Category {
		return errors.New("case check must equal category. Set category to the check name")
	}
	switch c.Check {
	case "text", "stream":
		if c.Prompt == "" {
			return errors.New("prompt is required for this case kind")
		}
		if err := validExpectContains(c.ExpectContains); err != nil {
			return err
		}
	case "structured":
		if c.Prompt == "" {
			return errors.New("prompt is required for this case kind")
		}
		if len(c.ExpectJSON) == 0 {
			return errors.New("expect_json is required for this case kind")
		}
		if !isJSONObject(c.ExpectJSON) {
			return errors.New("expect_json must be a JSON object")
		}
	case "tool":
		if c.Prompt == "" || c.Tool == nil || c.Tool.Name == "" || len(c.Tool.Parameters) == 0 ||
			len(c.ExpectArgs) == 0 || c.ToolResult == "" {
			return errors.New("tool cases need prompt, tool with name and parameters, expect_arguments, tool_result and expect_contains")
		}
		if err := validExpectContains(c.ExpectContains); err != nil {
			return err
		}
		if !isJSONObject(c.Tool.Parameters) || !isJSONObject(c.ExpectArgs) {
			return errors.New("tool parameters and expect_arguments must be JSON objects")
		}
	case "retrieval":
		if c.Question == "" || c.Needle == "" || c.FillerWords == nil || *c.FillerWords < 0 || *c.FillerWords > maxRetrievalFillerWords ||
			c.DepthPercent == nil || *c.DepthPercent < 0 || *c.DepthPercent > 100 {
			return errors.New("retrieval cases need question, needle, filler_words from 0 to 100000, depth_percent from 0 to 100 and expect_contains")
		}
		if err := validExpectContains(c.ExpectContains); err != nil {
			return err
		}
	default:
		return errors.New("invalid case check. Use text, stream, structured, tool or retrieval")
	}
	if c.Repository != nil {
		return errors.New("repository is only used by repository cases. Remove it")
	}
	data, err := json.Marshal(c)
	if err != nil {
		return errors.New("cannot encode the case. Check its JSON fields")
	}
	var given map[string]json.RawMessage
	if err := json.Unmarshal(data, &given); err != nil {
		return errors.New("cannot read the case. Check its JSON fields")
	}
	return unusedField(c.Check, given)
}

// caseFields names the checks that use a field.
var caseFields = []struct {
	name   string
	checks []string
}{
	{"prompt", []string{"text", "stream", "structured", "tool", "load"}},
	{"expect_contains", []string{"text", "stream", "tool", "retrieval"}},
	{"expect_json", []string{"structured"}},
	{"tool", []string{"tool"}},
	{"expect_arguments", []string{"tool"}},
	{"tool_result", []string{"tool"}},
	{"question", []string{"retrieval"}},
	{"needle", []string{"retrieval"}},
	{"filler_words", []string{"retrieval"}},
	{"depth_percent", []string{"retrieval"}},
	{"requests", []string{"load"}},
	{"concurrency", []string{"load"}},
	{"repository", []string{"function", "patch", "build"}},
}

// unusedField refuses a field that the case's check ignores, also an empty one.
// Without this a trial would seem to test something it does not. Only null
// counts as absent.
func unusedField(check string, given map[string]json.RawMessage) error {
	for _, f := range caseFields {
		if raw, ok := given[f.name]; ok && string(raw) != "null" && !slices.Contains(f.checks, check) {
			return fmt.Errorf("field %s does not apply to check %s. Remove it or use another check", f.name, check)
		}
	}
	return nil
}

func isJSONObject(raw json.RawMessage) bool {
	var fields map[string]json.RawMessage // Numbers stay text: 1e400 is valid.
	return json.Unmarshal(raw, &fields) == nil && fields != nil
}

const maxRetrievalFillerWords = 100000

// maxTimeoutSecs bounds timeout values to the range a time.Duration
// (int64 nanoseconds) can represent, so a huge positive value cannot
// overflow into an immediately expired deadline.
const maxTimeoutSecs = int64(math.MaxInt64 / time.Second)

func validExpectContains(list []string) error {
	if len(list) == 0 {
		return errors.New("expect_contains must name at least one string for this case kind")
	}
	for _, entry := range list {
		if entry == "" {
			return errors.New("expect_contains must not contain empty or null entries")
		}
	}
	return nil
}

// ResolveTrial binds a validated trial to a concrete inference URL.
// The gateways settings come from the caller's config; the CLI resolves
// the gateway name through the gateway manager so host state is honored.
func ResolveTrial(t Trial, resolve func(name string) (string, error)) (ResolvedTrial, error) {
	out := ResolvedTrial{Trial: t}
	if t.Endpoint.Gateway != "" {
		url, err := resolve(t.Endpoint.Gateway)
		if err != nil {
			return ResolvedTrial{}, err
		}
		if err := config.ValidateGatewayEndpointURL(url); err != nil {
			return ResolvedTrial{}, err
		}
		out.Route, out.Target, out.URL = "gateway", t.Endpoint.Gateway, url
		return out, nil
	}
	out.Route, out.URL = "direct", t.Endpoint.URL
	return out, nil
}

// URLFromConfig turns a configured gateway URL into the inference base
// planEndpoint publishes: a single trailing /v1.
func URLFromConfig(configured string) string {
	return strings.TrimSuffix(strings.TrimRight(configured, "/"), "/v1") + "/v1"
}

// Requests returns the number of HTTP requests the trial makes,
// including the warm-up request of every case in a warm trial.
// An unrepresentable total returns zero and fails validation.
func (t Trial) Requests() int {
	var n int64
	for _, c := range t.Cases {
		count := int64(1)
		if c.Kind == "load" {
			if c.Requests == nil || *c.Requests < 1 {
				return 0
			}
			count = *c.Requests
		} else if c.Check == "tool" {
			count++
		}
		// A repository case makes one request; the warm-up above
		// counts one more in a warm trial.
		if count > math.MaxInt-n {
			return 0
		}
		n += count
		if t.CacheState == "warm" {
			if n == math.MaxInt {
				return 0
			}
			n++
		}
	}
	return int(n)
}

// TokenBudget is the largest number of output tokens the trial's requests
// may produce in total.
func (t Trial) TokenBudget() int64 {
	requests := int64(t.Requests())
	if requests == 0 || t.MaxOutputTokens == nil || *t.MaxOutputTokens > math.MaxInt64/requests {
		return 0
	}
	return requests * *t.MaxOutputTokens
}

// ConfigForRun projects the trial's declared context into the stored
// run's Config, with the plan-time values filled in.
func (t ResolvedTrial) ConfigForRun(harnessVersion string) *Config {
	c := &Config{
		Target:          t.URL,
		Route:           t.Route,
		RequestedModel:  t.Model,
		MaxOutputTokens: t.MaxOutputTokens,
		Reasoning:       t.ReasoningEffort,
		Seed:            t.Seed,
		HarnessVersion:  harnessVersion,
	}
	if tc := t.Config; tc != nil {
		c.Revision, c.RuntimeDigest = tc.Revision, tc.RuntimeDigest
		c.Quantization, c.CacheDtype = tc.Quantization, tc.CacheDtype
		c.TensorParallel, c.Devices, c.Placement = tc.TensorParallel, tc.Devices, tc.Placement
		c.ContextTokens, c.DraftModel, c.Scenario = tc.ContextTokens, tc.DraftModel, tc.Scenario
	}
	if reflect.ValueOf(*c).IsZero() {
		return nil
	}
	return c
}

var validEnvName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]{0,127}$`)

// IsLoopback reports whether the URL's host is a loopback address.
func IsLoopback(rawURL string) bool {
	u, err := url.Parse(rawURL)
	if err != nil {
		return false
	}
	host := strings.ToLower(u.Hostname())
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// SchemeIsHTTP reports whether the URL uses plain HTTP.
func SchemeIsHTTP(rawURL string) bool {
	u, err := url.Parse(rawURL)
	return err == nil && u.Scheme == "http"
}

// ValidRunID reports whether text can be the ID of a run.
func ValidRunID(text string) bool { return validID.MatchString(text) }
