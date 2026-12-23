package aieval

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf16"
	"unicode/utf8"
)

const Schema = "dot.ai.eval/v1"

type Document struct {
	Schema string `json:"schema"`
	Runs   []Run  `json:"runs"`
}

type Run struct {
	ID              string      `json:"id"`
	RerunOf         string      `json:"rerun_of,omitempty"`
	CacheState      string      `json:"cache_state,omitempty"`
	StartedAt       string      `json:"started_at,omitempty"`
	Config          *Config     `json:"config,omitempty"`
	Totals          []Total     `json:"totals,omitempty"`
	Cases           []Case      `json:"cases,omitempty"`
	Provenance      *Provenance `json:"provenance,omitempty"`
	Checksum        string      `json:"checksum,omitempty"`
	PrivateChecksum string      `json:"private_checksum,omitempty"`
}

type Config struct {
	Target                string   `json:"target,omitempty"`
	Route                 string   `json:"route,omitempty"`
	RequestedModel        string   `json:"requested_model,omitempty"`
	ServedModel           string   `json:"served_model,omitempty"`
	Revision              string   `json:"revision,omitempty"`
	RuntimeDigest         string   `json:"runtime_digest,omitempty"`
	Quantization          string   `json:"quantization,omitempty"`
	CacheDtype            string   `json:"cache_dtype,omitempty"`
	TensorParallel        *int64   `json:"tensor_parallel,omitempty"`
	Devices               []string `json:"devices,omitempty"`
	Placement             string   `json:"placement,omitempty"`
	ContextTokens         *int64   `json:"context_tokens,omitempty"`
	Concurrency           *int64   `json:"concurrency,omitempty"`
	DraftModel            string   `json:"draft_model,omitempty"`
	Reasoning             string   `json:"reasoning,omitempty"`
	Seed                  *int64   `json:"seed,omitempty"`
	MaxOutputTokens       *int64   `json:"max_output_tokens,omitempty"`
	FirstOutputDefinition string   `json:"first_output_definition,omitempty"`
	Scenario              string   `json:"scenario,omitempty"`
	HarnessVersion        string   `json:"harness_version,omitempty"`
}

type Total struct {
	Kind              string   `json:"kind"`
	Category          string   `json:"category,omitempty"`
	Cases             *int64   `json:"cases,omitempty"`
	Passed            *int64   `json:"passed,omitempty"`
	MedianWallSeconds *decimal `json:"median_wall_seconds,omitempty"`
}

type Case struct {
	ID                    string   `json:"id"`
	Kind                  string   `json:"kind"`
	Status                string   `json:"status"`
	Category              string   `json:"category,omitempty"`
	Source                string   `json:"source,omitempty"`
	FailureType           string   `json:"failure_type,omitempty"`
	FinishReason          string   `json:"finish_reason,omitempty"`
	InputTokens           *int64   `json:"input_tokens,omitempty"`
	OutputTokens          *int64   `json:"output_tokens,omitempty"`
	ReasoningTokens       *int64   `json:"reasoning_tokens,omitempty"`
	CachedTokens          *int64   `json:"cached_tokens,omitempty"`
	Requests              *int64   `json:"requests,omitempty"`
	FailedRequests        *int64   `json:"failed_requests,omitempty"`
	Concurrency           *int64   `json:"concurrency,omitempty"`
	FirstOutputSeconds    *decimal `json:"first_output_seconds,omitempty"`
	WallSeconds           *decimal `json:"wall_seconds,omitempty"`
	LatencySeconds        *decimal `json:"latency_seconds,omitempty"`
	OutputTokensPerSecond *decimal `json:"output_tokens_per_second,omitempty"`
	MemoryAvailableBytes  *int64   `json:"memory_available_bytes,omitempty"`
	Private               *Private `json:"private,omitempty"`
}

// Decimal fields use the shortest round-trip spelling in the exchange
// format. Integer fields keep their exact integer representation.
type decimal float64

func (n decimal) MarshalJSON() ([]byte, error) {
	if n == 0 {
		return []byte("0"), nil
	}
	fixed := strconv.FormatFloat(float64(n), 'f', -1, 64)
	mantissa, exponent, ok := strings.Cut(strconv.FormatFloat(float64(n), 'e', -1, 64), "e")
	if !ok {
		return nil, errors.New("cannot encode a non-finite evaluation number. Use a finite decimal value")
	}
	// FormatFloat pads the exponent and adds a plus sign for positive values.
	scientific := mantissa + "e" + strings.TrimPrefix(exponent, "+")
	scientific = strings.Replace(scientific, "e-0", "e-", 1)
	scientific = strings.Replace(scientific, "e0", "e", 1)
	if len(scientific) < len(fixed) {
		return []byte(scientific), nil
	}
	return []byte(fixed), nil
}

type Private struct {
	Prompt string `json:"prompt,omitempty"`
	Output string `json:"output,omitempty"`
	Patch  string `json:"patch,omitempty"`
}

type Provenance struct {
	SourceName   string `json:"source_name,omitempty"`
	SourceSHA256 string `json:"source_sha256,omitempty"`
	ImportedAt   string `json:"imported_at,omitempty"`
}

var validID = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,63}$`)
var validChecksum = regexp.MustCompile(`^sha256:[a-f0-9]{64}$`)
var validSourceChecksum = regexp.MustCompile(`^(sha256:)?[a-f0-9]{64}$`)

func Decode(data []byte, csv bool) (Document, error) {
	var doc Document
	if !utf8.Valid(data) {
		return doc, errors.New("evaluation file is not UTF-8. Save it as UTF-8 and retry")
	}
	if csv {
		var err error
		doc, err = decodeCSV(data)
		if err != nil {
			return doc, err
		}
	} else {
		if !json.Valid(data) {
			return doc, errors.New("malformed evaluation JSON. Check the file syntax and retry")
		}
		if !ValidJSONSurrogates(data) {
			return doc, errors.New("evaluation JSON contains an unpaired UTF-16 surrogate escape. Correct the affected string and retry")
		}
		if err := checkJSON(data, reflect.TypeFor[Document]()); err != nil {
			return doc, err
		}
		if err := json.Unmarshal(data, &doc); err != nil {
			return doc, errors.New("invalid evaluation JSON value. Check the dot.ai.eval/v1 field types and retry")
		}
	}
	if doc.Schema != Schema {
		return doc, errors.New("unsupported evaluation schema. Use a newer dot or a dot.ai.eval/v1 document")
	}
	if doc.Runs == nil {
		return doc, errors.New("evaluation JSON has no runs array. Add a runs array and retry")
	}
	seen := make(map[string]bool, len(doc.Runs))
	for i := range doc.Runs {
		run := &doc.Runs[i]
		if err := run.validate(); err != nil {
			return doc, fmt.Errorf("run %d: %w", i+1, err)
		}
		if seen[run.ID] {
			return doc, fmt.Errorf("duplicate run ID %s. Give each run in a JSON file a unique ID", run.ID)
		}
		seen[run.ID] = true
		run.normalize()
	}
	return doc, nil
}

// ValidJSONSurrogates rejects unpaired surrogate escapes. Check the
// original bytes before encoding/json replaces it with U+FFFD. The caller
// has already validated the syntax, so every backslash begins a complete
// string escape, including in object keys.
func ValidJSONSurrogates(data []byte) bool {
	const lowStart, lowEnd = 0xdc00, 0xdfff
	for i := 0; i < len(data); i++ {
		if data[i] != '\\' {
			continue
		}
		i++ // Skip the escaped byte, including an escaped backslash.
		if data[i] != 'u' {
			continue
		}
		unit, _ := strconv.ParseUint(string(data[i+1:i+5]), 16, 16)
		i += 4
		if !utf16.IsSurrogate(rune(unit)) {
			continue
		}
		if unit >= lowStart || i+6 >= len(data) || data[i+1] != '\\' || data[i+2] != 'u' {
			return false
		}
		low, _ := strconv.ParseUint(string(data[i+3:i+7]), 16, 16)
		if low < lowStart || low > lowEnd {
			return false
		}
		i += 6
	}
	return true
}

// Check keys before unmarshaling because encoding/json also accepts aliases
// that differ only in case, and silently uses the last of duplicate keys.
func checkJSON(raw json.RawMessage, schema reflect.Type) error {
	return CheckJSON(raw, schema, "evaluation", Schema)
}

// CheckJSON is the strict structural check behind checkJSON, shared with
// other exchange formats. noun names the format in refusal messages
// ("evaluation", "model profile") and schemaName is its versioned name
// ("dot.ai.eval/v1", "dot.ai.profiles/v1"). It refuses unknown fields,
// duplicate keys, and values whose JSON shape does not match the schema type.
func CheckJSON(raw json.RawMessage, schema reflect.Type, noun, schemaName string) error {
	schema = indirectType(schema)
	if bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		return nil
	}
	switch schema.Kind() {
	case reflect.Struct:
		dec := json.NewDecoder(bytes.NewReader(raw))
		open, err := dec.Token()
		if err != nil || open != json.Delim('{') {
			return errors.New(noun + " JSON expected an object. Check the " + schemaName + " field types")
		}
		seen := make(map[string]bool)
		for dec.More() {
			token, err := dec.Token()
			key, ok := token.(string)
			if err != nil || !ok {
				return errors.New("invalid " + noun + " JSON object. Check the file syntax")
			}
			fieldType := jsonField(schema, key)
			if fieldType == nil {
				return errors.New("unknown " + noun + " JSON field. Use " + schemaName + " field names or a newer dot")
			}
			if seen[key] {
				return fmt.Errorf("duplicate %s JSON field %s. Give each field one value", noun, key)
			}
			seen[key] = true
			var child json.RawMessage
			if err := dec.Decode(&child); err != nil {
				return fmt.Errorf("invalid %s JSON value for %s. Check the file syntax", noun, key)
			}
			if err := CheckJSON(child, fieldType, noun, schemaName); err != nil {
				return fmt.Errorf("%s: %w", key, err)
			}
		}
	case reflect.Slice:
		if schema.Elem().Kind() == reflect.Uint8 {
			// json.RawMessage: the field's own validation decides what it
			// may hold. Repeated keys are refused here, because a checksum
			// over the decoded value would not show them.
			if repeatedKey(raw, false) {
				return errors.New("duplicate " + noun + " JSON field in a free-form value. Give each field one value")
			}
			return nil
		}
		var list []json.RawMessage
		if err := json.Unmarshal(raw, &list); err != nil {
			return errors.New(noun + " JSON expected an array. Check the " + schemaName + " field types")
		}
		for i, child := range list {
			if err := CheckJSON(child, schema.Elem(), noun, schemaName); err != nil {
				return fmt.Errorf("array entry %d: %w", i+1, err)
			}
		}
	}
	return nil
}

// repeatedKey reports whether an object at any depth of a valid JSON value
// names one key twice. ignoreCase also takes names that differ only in letter
// case as one.
func repeatedKey(raw json.RawMessage, ignoreCase bool) bool {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	type level struct {
		object bool
		keys   map[string]bool
		wanted bool // the next token of an object is a key
	}
	var open []level
	for {
		token, err := dec.Token()
		if err != nil {
			return false // io.EOF: the caller has already checked the syntax.
		}
		top := len(open) - 1
		if key, ok := token.(string); ok && top >= 0 && open[top].object && open[top].wanted {
			if ignoreCase {
				key = foldCase(key)
			}
			if open[top].keys[key] {
				return true
			}
			if open[top].keys == nil {
				open[top].keys = map[string]bool{}
			}
			open[top].keys[key], open[top].wanted = true, false
			continue
		}
		switch token {
		case json.Delim('{'):
			open = append(open, level{object: true, wanted: true})
			continue
		case json.Delim('['):
			open = append(open, level{})
			continue
		case json.Delim('}'), json.Delim(']'):
			open = open[:top]
		}
		if len(open) > 0 {
			open[len(open)-1].wanted = true
		}
	}
}

// foldCase gives names that differ only in letter case one spelling, by the
// rule encoding/json uses to match a field.
func foldCase(name string) string {
	return strings.Map(func(r rune) rune {
		for {
			next := unicode.SimpleFold(r)
			if next <= r {
				return next
			}
			r = next
		}
	}, name)
}

func indirectType(t reflect.Type) reflect.Type {
	if t.Kind() == reflect.Pointer {
		return t.Elem()
	}
	return t
}

func jsonField(t reflect.Type, key string) reflect.Type {
	for i := range t.NumField() {
		f := t.Field(i)
		if f.Tag.Get("json") == "-" {
			continue // Never read from JSON, so no field of the format.
		}
		name, _, _ := strings.Cut(f.Tag.Get("json"), ",")
		if name == key {
			return f.Type
		}
	}
	return nil
}

func (r Run) validate() error {
	if !validID.MatchString(r.ID) || (r.RerunOf != "" && !validID.MatchString(r.RerunOf)) {
		return errors.New("invalid run ID or rerun_of. Use 1 to 64 lowercase letters, digits, dots, underscores or hyphens, starting with a letter or digit")
	}
	if r.CacheState != "" && !slices.Contains([]string{"cold", "warm", "unknown"}, r.CacheState) {
		return errors.New("invalid cache_state. Use cold, warm or unknown")
	}
	if !utcTime(r.StartedAt) || (r.Provenance != nil && !utcTime(r.Provenance.ImportedAt)) {
		return errors.New("invalid evaluation time. Use an RFC 3339 UTC timestamp")
	}
	if r.Provenance != nil && r.Provenance.SourceSHA256 != "" && !validSourceChecksum.MatchString(r.Provenance.SourceSHA256) {
		return errors.New("invalid provenance source_sha256. Use a SHA-256 hexadecimal digest")
	}
	if (r.Checksum != "" && !validChecksum.MatchString(r.Checksum)) ||
		(r.PrivateChecksum != "" && !validChecksum.MatchString(r.PrivateChecksum)) {
		return errors.New("invalid declared checksum. Use sha256: followed by 64 lowercase hexadecimal digits")
	}
	if r.Config != nil {
		if err := r.Config.validate(); err != nil {
			return err
		}
	}
	caseIDs := make(map[string]bool, len(r.Cases))
	for _, c := range r.Cases {
		if !validID.MatchString(c.ID) {
			return errors.New("invalid case ID. Use 1 to 64 lowercase letters, digits, dots, underscores or hyphens, starting with a letter or digit")
		}
		if caseIDs[c.ID] {
			return fmt.Errorf("duplicate case ID %s. Give each case in the run a unique ID", c.ID)
		}
		caseIDs[c.ID] = true
		if !validKind(c.Kind) || !slices.Contains([]string{"pass", "fail", "error", "skipped", "missing"}, c.Status) {
			return fmt.Errorf("invalid kind or status for case %s. Use the dot.ai.eval/v1 case kinds and statuses", c.ID)
		}
		if err := nonnegative(c); err != nil {
			return fmt.Errorf("case %s: %w", c.ID, err)
		}
	}
	seenTotals := make(map[[2]string]bool, len(r.Totals))
	for _, total := range r.Totals {
		if !validKind(total.Kind) {
			return errors.New("invalid totals kind. Use service, repository or load")
		}
		pair := [2]string{total.Kind, total.Category}
		if seenTotals[pair] {
			return errors.New("duplicate totals kind and category. Provide one entry per pair")
		}
		seenTotals[pair] = true
		if err := nonnegative(total); err != nil {
			return err
		}
	}
	return nil
}

func (c Config) validate() error {
	if c.Target != "" {
		target, err := url.Parse(c.Target)
		if err != nil || target.User != nil || target.RawQuery != "" || target.ForceQuery {
			return errors.New("invalid config.target. Use a target without URL user information or a query")
		}
	}
	if c.Route != "" && c.Route != "direct" && c.Route != "gateway" {
		return errors.New("invalid config.route. Use direct or gateway")
	}
	return nonnegative(c)
}

func utcTime(value string) bool {
	if value == "" {
		return true
	}
	t, err := time.Parse(time.RFC3339, value)
	_, offset := t.Zone()
	return err == nil && offset == 0
}

func validKind(kind string) bool {
	return kind == "service" || kind == "repository" || kind == "load"
}

func nonnegative(value any) error {
	v := reflect.ValueOf(value)
	for i := range v.NumField() {
		field := v.Field(i)
		if field.Kind() != reflect.Pointer || field.IsNil() {
			continue
		}
		field = field.Elem()
		switch field.Kind() {
		case reflect.Int64:
			if field.Int() >= 0 {
				continue
			}
		case reflect.Float64:
			if field.Float() >= 0 {
				continue
			}
		default:
			continue
		}
		name, _, _ := strings.Cut(v.Type().Field(i).Tag.Get("json"), ",")
		return fmt.Errorf("negative evaluation field %s. Use a non-negative value or omit the field", name)
	}
	return nil
}

func (r *Run) normalize() {
	if r.Config != nil {
		r.Config.Devices = slices.DeleteFunc(r.Config.Devices, func(s string) bool { return s == "" })
		if len(r.Config.Devices) == 0 {
			r.Config.Devices = nil
		}
		if reflect.ValueOf(*r.Config).IsZero() {
			r.Config = nil
		}
	}
	for i := range r.Cases {
		if p := r.Cases[i].Private; p != nil && *p == (Private{}) {
			r.Cases[i].Private = nil
		}
	}
	slices.SortFunc(r.Cases, func(a, b Case) int { return strings.Compare(a.ID, b.ID) })
	slices.SortFunc(r.Totals, func(a, b Total) int {
		if order := strings.Compare(a.Kind, b.Kind); order != 0 {
			return order
		}
		return strings.Compare(a.Category, b.Category)
	})
}

func (r Run) withoutPrivate() (Run, int) {
	r.PrivateChecksum = ""
	r.Cases = slices.Clone(r.Cases)
	var removed int
	for i := range r.Cases {
		if r.Cases[i].Private != nil {
			removed++
			r.Cases[i].Private = nil
		}
	}
	return r, removed
}

func (r Run) publicDigest() (string, error) {
	r.Checksum, r.Provenance = "", nil
	public, _ := r.withoutPrivate()
	return contentDigest(public)
}

func (r Run) privateDigest() (string, error) {
	private := make(map[string]*Private)
	for _, c := range r.Cases {
		if c.Private != nil {
			private[c.ID] = c.Private
		}
	}
	if len(private) == 0 {
		return "", nil
	}
	return contentDigest(private)
}

func contentDigest(value any) (string, error) {
	data, err := CanonicalJSON(value, false)
	if err != nil {
		return "", err
	}
	return FileDigest(data), nil
}

// FileDigest returns the SHA-256 digest used in import provenance.
func FileDigest(data []byte) string {
	return fmt.Sprintf("sha256:%x", sha256.Sum256(data))
}

// CanonicalJSON marshals ordered objects independently of Go struct field order.
// UseNumber preserves integer precision in the second encoding pass.
func CanonicalJSON(value any, indent bool) ([]byte, error) {
	wire, err := json.Marshal(value)
	if err != nil {
		return nil, err
	}
	d := json.NewDecoder(bytes.NewReader(wire))
	d.UseNumber()
	var normalized any
	if err := d.Decode(&normalized); err != nil {
		return nil, err
	}
	var out bytes.Buffer
	e := json.NewEncoder(&out)
	e.SetEscapeHTML(false)
	if indent {
		e.SetIndent("", "  ")
	}
	if err := e.Encode(normalized); err != nil {
		return nil, err
	}
	if !indent {
		return bytes.TrimSuffix(out.Bytes(), []byte("\n")), nil
	}
	return out.Bytes(), nil
}
