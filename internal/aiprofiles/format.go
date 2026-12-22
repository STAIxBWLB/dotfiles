package aiprofiles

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
	"unicode/utf8"

	"github.com/STAIxBWLB/dotfiles/internal/aieval"
)

const Schema = "dot.ai.profiles/v1"

type Document struct {
	Schema   string    `json:"schema"`
	Profiles []Profile `json:"profiles"`
}

type Profile struct {
	ID           string        `json:"id"`
	Model        string        `json:"model"`
	Aliases      []string      `json:"aliases,omitempty"`
	Supersedes   string        `json:"supersedes,omitempty"`
	Variant      *Variant      `json:"variant,omitempty"`
	Declared     *Declared     `json:"declared,omitempty"`
	Judgments    []Judgment    `json:"judgments,omitempty"`
	Observations []Observation `json:"observations,omitempty"`
	Limitations  []Limitation  `json:"limitations,omitempty"`
	Provenance   *Provenance   `json:"provenance,omitempty"`
}

type Variant struct {
	Revision       string   `json:"revision,omitempty"`
	RuntimeDigest  string   `json:"runtime_digest,omitempty"`
	Quantization   string   `json:"quantization,omitempty"`
	CacheDtype     string   `json:"cache_dtype,omitempty"`
	TensorParallel *int64   `json:"tensor_parallel,omitempty"`
	Devices        []string `json:"devices,omitempty"`
	Placement      string   `json:"placement,omitempty"`
	ContextTokens  *int64   `json:"context_tokens,omitempty"`
	DraftModel     string   `json:"draft_model,omitempty"`
	Reasoning      string   `json:"reasoning,omitempty"`
}

type Declared struct {
	Locality          string   `json:"locality,omitempty"`
	InputModalities   []string `json:"input_modalities,omitempty"`
	OutputModalities  []string `json:"output_modalities,omitempty"`
	Tools             *bool    `json:"tools,omitempty"`
	Streaming         *bool    `json:"streaming,omitempty"`
	ReasoningControls []string `json:"reasoning_controls,omitempty"`
	MaxOutputTokens   *int64   `json:"max_output_tokens,omitempty"`
}

type Judgment struct {
	Task     string     `json:"task"`
	Fit      string     `json:"fit"`
	Reason   string     `json:"reason"`
	Date     string     `json:"date"`
	Evidence []Evidence `json:"evidence,omitempty"`
}

type Observation struct {
	Metric      string     `json:"metric"`
	Value       *decimal   `json:"value,omitempty"`
	Cases       *int64     `json:"cases,omitempty"`
	Passed      *int64     `json:"passed,omitempty"`
	Concurrency *int64     `json:"concurrency,omitempty"`
	Scope       string     `json:"scope,omitempty"`
	State       string     `json:"state"`
	ObservedAt  string     `json:"observed_at,omitempty"`
	Evidence    []Evidence `json:"evidence,omitempty"`
}

type Limitation struct {
	Text     string     `json:"text"`
	Date     string     `json:"date,omitempty"`
	Evidence []Evidence `json:"evidence,omitempty"`
}

type Evidence struct {
	Run       string `json:"run,omitempty"`
	Checksum  string `json:"checksum,omitempty"`
	Reference string `json:"reference,omitempty"`
}

type Provenance struct {
	SourceName   string `json:"source_name,omitempty"`
	SourceSHA256 string `json:"source_sha256,omitempty"`
	ImportedAt   string `json:"imported_at,omitempty"`
}

// decimal mirrors aieval's shortest round-trip JSON number spelling.
type decimal float64

func (n decimal) MarshalJSON() ([]byte, error) {
	if n == 0 {
		return []byte("0"), nil
	}
	fixed := strconv.FormatFloat(float64(n), 'f', -1, 64)
	mantissa, exponent, ok := strings.Cut(strconv.FormatFloat(float64(n), 'e', -1, 64), "e")
	if !ok {
		return nil, errors.New("cannot encode a non-finite profile number. Use a finite decimal value")
	}
	scientific := mantissa + "e" + strings.TrimPrefix(exponent, "+")
	scientific = strings.Replace(scientific, "e-0", "e-", 1)
	scientific = strings.Replace(scientific, "e0", "e", 1)
	if len(scientific) < len(fixed) {
		return []byte(scientific), nil
	}
	return []byte(fixed), nil
}

var (
	validID             = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,63}$`)
	validChecksum       = regexp.MustCompile(`^sha256:[a-f0-9]{64}$`)
	validSourceChecksum = regexp.MustCompile(`^(sha256:)?[a-f0-9]{64}$`)
	bearerValue         = regexp.MustCompile(`(?i)\bBearer\s+\S`)
	credentialToken     = regexp.MustCompile(`\b(sk-|ghp_|github_pat_|xoxb-|AKIA)[A-Za-z0-9_\-]{16,}`)
)

var (
	tasks          = []string{"coding", "bug-fix", "review", "long-context", "general"}
	fits           = []string{"preferred", "suitable", "limited", "unsuitable"}
	metrics        = []string{"cases", "tested_context_tokens", "first_output_seconds", "wall_seconds", "latency_seconds", "output_tokens_per_second", "memory_available_bytes"}
	integerMetrics = []string{"tested_context_tokens", "memory_available_bytes"}
	states         = []string{"measured", "simulated", "unverified"}
	localities     = []string{"local", "cloud"}
	modalities     = []string{"text", "image", "audio", "video"}
)

func Decode(data []byte) (Document, error) {
	var doc Document
	if !utf8.Valid(data) {
		return doc, errors.New("model profile file is not UTF-8. Save it as UTF-8 and retry")
	}
	if !json.Valid(data) {
		return doc, errors.New("malformed model profile JSON. Check the file syntax and retry")
	}
	if !validSurrogates(data) {
		return doc, errors.New("model profile JSON contains an unpaired UTF-16 surrogate escape. Correct the affected string and retry")
	}
	if err := aieval.CheckJSON(data, reflect.TypeFor[Document](), "model profile", Schema); err != nil {
		return doc, err
	}
	if err := json.Unmarshal(data, &doc); err != nil {
		return doc, errors.New("invalid model profile JSON value. Check the dot.ai.profiles/v1 field types and retry")
	}
	if doc.Schema != Schema {
		return doc, errors.New("unsupported model profile schema. Use a newer dot or a dot.ai.profiles/v1 document")
	}
	if doc.Profiles == nil {
		return doc, errors.New("model profile JSON has no profiles array. Add a profiles array and retry")
	}
	seen := make(map[string]bool, len(doc.Profiles))
	for i := range doc.Profiles {
		p := &doc.Profiles[i]
		if err := p.validate(); err != nil {
			return doc, fmt.Errorf("profile %d: %w", i+1, err)
		}
		if seen[p.ID] {
			return doc, fmt.Errorf("duplicate profile ID %s. Give each profile in a file a unique ID", p.ID)
		}
		seen[p.ID] = true
		p.normalize()
	}
	if err := checkCrossCatalog(doc.Profiles); err != nil {
		return doc, err
	}
	return doc, nil
}

func validSurrogates(data []byte) bool {
	const lowStart, lowEnd = 0xdc00, 0xdfff
	for i := 0; i < len(data); i++ {
		if data[i] != '\\' {
			continue
		}
		i++
		if data[i] != 'u' {
			continue
		}
		unit, _ := strconv.ParseUint(string(data[i+1:i+5]), 16, 16)
		i += 4
		if !isSurrogate(unit) {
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

func isSurrogate(unit uint64) bool { return unit >= 0xd800 && unit <= 0xdfff }

func (p Profile) validate() error {
	if looksLikeCredential(p.ID) {
		return errors.New("profile id looks like a credential. Replace the id and retry")
	}
	if !validID.MatchString(p.ID) {
		return errors.New("invalid profile id. Use 1 to 64 lowercase letters, digits, dots, underscores or hyphens, starting with a letter or digit")
	}
	if p.Model == "" {
		return errors.New("profile " + p.ID + " has no model. Set model and retry")
	}
	for _, a := range p.Aliases {
		if a == "" {
			return fmt.Errorf("profile %s has an empty alias. Remove empty aliases", p.ID)
		}
	}
	if dup := firstDuplicate(p.Aliases); dup != "" {
		return fmt.Errorf("profile %s repeats an alias. List each alias once", p.ID)
	}
	if p.Supersedes != "" {
		if !validID.MatchString(p.Supersedes) {
			return fmt.Errorf("profile %s has an invalid supersedes value. Use a profile ID", p.ID)
		}
		if p.Supersedes == p.ID {
			return fmt.Errorf("profile %s supersedes itself. Remove the self reference", p.ID)
		}
	}
	if err := scanText(p.ID, "aliases", p.Aliases...); err != nil {
		return err
	}
	if err := scanText(p.ID, "supersedes", p.Supersedes); err != nil {
		return err
	}
	if p.Variant != nil {
		if err := nonnegativePointers(*p.Variant); err != nil {
			return fmt.Errorf("profile %s variant: %w", p.ID, err)
		}
		if err := scanText(p.ID, "variant", variantTexts(*p.Variant)...); err != nil {
			return err
		}
		if err := scanText(p.ID, "variant devices", p.Variant.Devices...); err != nil {
			return err
		}
	}
	if p.Declared != nil {
		d := p.Declared
		if d.Locality != "" && !slices.Contains(localities, d.Locality) {
			return fmt.Errorf("profile %s has an invalid declared.locality. Use local or cloud", p.ID)
		}
		for _, list := range []struct {
			name string
			v    []string
		}{{"input_modalities", d.InputModalities}, {"output_modalities", d.OutputModalities}} {
			for _, m := range list.v {
				if !slices.Contains(modalities, m) {
					return fmt.Errorf("profile %s has an invalid declared.%s entry. Use text, image, audio or video", p.ID, list.name)
				}
			}
		}
		if d.MaxOutputTokens != nil && *d.MaxOutputTokens < 0 {
			return fmt.Errorf("profile %s has a negative declared.max_output_tokens. Use a non-negative value or omit the field", p.ID)
		}
		if err := scanText(p.ID, "declared", d.ReasoningControls...); err != nil {
			return err
		}
	}
	for _, j := range p.Judgments {
		if !slices.Contains(tasks, j.Task) {
			return fmt.Errorf("profile %s has an invalid judgment task. Use coding, bug-fix, review, long-context or general", p.ID)
		}
		if !slices.Contains(fits, j.Fit) {
			return fmt.Errorf("profile %s has an invalid judgment fit. Use preferred, suitable, limited or unsuitable", p.ID)
		}
		if j.Reason == "" {
			return fmt.Errorf("profile %s has a judgment without a reason. Add a reason and retry", p.ID)
		}
		if !validDate(j.Date) {
			return fmt.Errorf("profile %s has an invalid judgment date. Use YYYY-MM-DD", p.ID)
		}
		if err := scanText(p.ID, "judgment reason", j.Reason); err != nil {
			return err
		}
		if err := scanEvidence(p.ID, j.Evidence); err != nil {
			return err
		}
	}
	for _, o := range p.Observations {
		if !slices.Contains(metrics, o.Metric) {
			return fmt.Errorf("profile %s has an invalid observation metric. Use one of the documented metrics", p.ID)
		}
		if !slices.Contains(states, o.State) {
			return fmt.Errorf("profile %s has an invalid observation state. Use measured, simulated or unverified", p.ID)
		}
		if o.State == "measured" && !utcTime(o.ObservedAt) {
			return fmt.Errorf("profile %s has a measured observation without an RFC 3339 UTC observed_at. Add observed_at and retry", p.ID)
		}
		if o.ObservedAt != "" && !utcTime(o.ObservedAt) {
			return fmt.Errorf("profile %s has an invalid observed_at. Use an RFC 3339 UTC timestamp", p.ID)
		}
		if (o.Cases != nil && *o.Cases < 0) || (o.Passed != nil && *o.Passed < 0) {
			return fmt.Errorf("profile %s has a negative cases or passed count. Use non-negative counts", p.ID)
		}
		if o.Metric == "cases" {
			if o.Cases == nil || o.Passed == nil {
				return fmt.Errorf("profile %s has a cases observation without cases and passed. Add both and retry", p.ID)
			}
			if o.Value != nil {
				return fmt.Errorf("profile %s has a cases observation with a value. Use cases and passed only", p.ID)
			}
			if *o.Passed > *o.Cases {
				return fmt.Errorf("profile %s has invalid cases or passed. Use non-negative counts with passed <= cases", p.ID)
			}
		} else {
			if o.Value == nil {
				return fmt.Errorf("profile %s has an observation without a value. Add value and retry", p.ID)
			}
			if *o.Value < 0 {
				return fmt.Errorf("profile %s has a negative observation value. Use a non-negative value", p.ID)
			}
			if slices.Contains(integerMetrics, o.Metric) && float64(int64(*o.Value)) != float64(*o.Value) {
				return fmt.Errorf("profile %s has a non-integer observation value. Use an integer", p.ID)
			}
		}
		if o.Concurrency != nil && *o.Concurrency < 0 {
			return fmt.Errorf("profile %s has a negative concurrency. Use a non-negative value or omit the field", p.ID)
		}
		if err := scanText(p.ID, "observation scope", o.Scope); err != nil {
			return err
		}
		if err := scanEvidence(p.ID, o.Evidence); err != nil {
			return err
		}
	}
	for _, l := range p.Limitations {
		if l.Text == "" {
			return fmt.Errorf("profile %s has a limitation without text. Add text and retry", p.ID)
		}
		if l.Date != "" && !validDate(l.Date) {
			return fmt.Errorf("profile %s has an invalid limitation date. Use YYYY-MM-DD", p.ID)
		}
		if err := scanText(p.ID, "limitation", l.Text); err != nil {
			return err
		}
		if err := scanEvidence(p.ID, l.Evidence); err != nil {
			return err
		}
	}
	if p.Provenance != nil {
		if !utcTime(p.Provenance.ImportedAt) {
			return fmt.Errorf("profile %s has an invalid provenance imported_at. Use an RFC 3339 UTC timestamp", p.ID)
		}
		if p.Provenance.SourceSHA256 != "" && !validSourceChecksum.MatchString(p.Provenance.SourceSHA256) {
			return fmt.Errorf("profile %s has an invalid provenance source_sha256. Use a SHA-256 hexadecimal digest", p.ID)
		}
		if err := scanText(p.ID, "provenance", p.Provenance.SourceName); err != nil {
			return err
		}
	}
	if err := scanText(p.ID, "model", p.Model); err != nil {
		return err
	}
	return nil
}

func variantTexts(v Variant) []string {
	return []string{v.Revision, v.RuntimeDigest, v.Quantization, v.CacheDtype, v.Placement, v.DraftModel, v.Reasoning}
}

func firstDuplicate(list []string) string {
	seen := map[string]bool{}
	for _, s := range list {
		if seen[s] {
			return s
		}
		seen[s] = true
	}
	return ""
}

func validDate(value string) bool {
	if value == "" {
		return false
	}
	_, err := time.Parse("2006-01-02", value)
	return err == nil
}

func utcTime(value string) bool {
	if value == "" {
		return false
	}
	t, err := time.Parse(time.RFC3339, value)
	_, offset := t.Zone()
	return err == nil && offset == 0
}

func nonnegativePointers(v Variant) error {
	for _, f := range []*int64{v.TensorParallel, v.ContextTokens} {
		if f != nil && *f < 0 {
			return errors.New("negative variant value. Use a non-negative value or omit the field")
		}
	}
	return nil
}

func scanEvidence(id string, list []Evidence) error {
	for _, e := range list {
		run, ref := e.Run != "", e.Reference != ""
		if run == ref || (ref && e.Checksum != "") {
			return fmt.Errorf("profile %s has an evidence entry that is neither a run reference nor a text reference. Use run with checksum or reference", id)
		}
		if run {
			if !validID.MatchString(e.Run) || !validChecksum.MatchString(e.Checksum) {
				return fmt.Errorf("profile %s has an invalid run evidence entry. Use a valid run ID with a sha256: checksum", id)
			}
			if err := scanText(id, "evidence run", e.Run, e.Checksum); err != nil {
				return err
			}
		} else if err := scanText(id, "evidence reference", e.Reference); err != nil {
			return err
		}
	}
	return nil
}

// scanText refuses URLs carrying userinfo or a query and recognizable
// credentials. It never repeats the offending value; the message names
// only the profile and field. This catches common mistakes; it is not a
// proof that a file is free of secrets.
func scanText(id, field string, values ...string) error {
	for _, value := range values {
		if value == "" {
			continue
		}
		if looksLikeCredential(value) {
			return fmt.Errorf("profile %s field %s looks like a credential. Remove it and retry", id, field)
		}
		if textHoldsBadURL(value) {
			return fmt.Errorf("profile %s field %s holds a URL with user information or a query. Remove it and retry", id, field)
		}
	}
	return nil
}

var embeddedURL = regexp.MustCompile(`[A-Za-z][A-Za-z0-9+.-]*://[^\s<>"'{}]+`)

// textHoldsBadURL finds URLs embedded in prose, not only whole-field
// URLs, and reports any carrying userinfo or a query. Candidate tokens
// must parse and carry a host; bare words such as "Does it stream? Yes"
// never match the scheme:// shape.
func textHoldsBadURL(value string) bool {
	for _, token := range embeddedURL.FindAllString(value, -1) {
		u, err := url.Parse(strings.TrimRight(token, ".,;:!"))
		if err != nil || u.Host == "" {
			continue
		}
		if u.User != nil || u.RawQuery != "" || u.ForceQuery {
			return true
		}
	}
	return false
}

func looksLikeCredential(value string) bool {
	if strings.Contains(value, "-----BEGIN") && strings.Contains(value, "PRIVATE KEY-----") {
		return true
	}
	if bearerValue.MatchString(value) {
		return true
	}
	return credentialToken.MatchString(value)
}

// checkCrossCatalog enforces the two catalog-wide rules over a profile
// set: alias ownership and model+variant uniqueness among current
// profiles, and at most one superseder per profile with no cycles.
func checkCrossCatalog(profiles []Profile) error {
	byID := make(map[string]Profile, len(profiles))
	for _, p := range profiles {
		byID[p.ID] = p
	}
	current := make(map[string]bool, len(profiles))
	for _, p := range profiles {
		current[p.ID] = true
	}
	for _, p := range profiles {
		if p.Supersedes != "" {
			delete(current, p.Supersedes)
		}
	}
	aliasOwner := map[string]string{}
	for _, p := range profiles {
		if !current[p.ID] {
			continue
		}
		for _, a := range p.Aliases {
			if owner, ok := aliasOwner[a]; ok && owner != p.ID {
				return fmt.Errorf("an alias belongs to both %s and %s. Give the alias to one current profile or add supersedes", owner, p.ID)
			}
			aliasOwner[a] = p.ID
		}
	}
	type variantKey struct {
		model   string
		variant string
	}
	seenVariant := map[variantKey]string{}
	for _, p := range profiles {
		if !current[p.ID] {
			continue
		}
		k := variantKey{p.Model, variantDigest(p.Variant)}
		if owner, ok := seenVariant[k]; ok && owner != p.ID {
			return fmt.Errorf("profiles %s and %s share model %s and an equal variant. Give one a different variant or add supersedes", owner, p.ID, p.Model)
		}
		seenVariant[k] = p.ID
	}
	supersededBy := map[string][]string{}
	for _, p := range profiles {
		if p.Supersedes != "" {
			supersededBy[p.Supersedes] = append(supersededBy[p.Supersedes], p.ID)
		}
	}
	for id, by := range supersededBy {
		if len(by) > 1 {
			return fmt.Errorf("profile %s is superseded by both %s and %s. Keep one superseding profile", id, by[0], by[1])
		}
	}
	for _, p := range profiles {
		visited := map[string]bool{}
		var walk func(id string) error
		walk = func(id string) error {
			if visited[id] {
				return fmt.Errorf("supersedes links form a cycle involving %s. Remove the cycle", id)
			}
			visited[id] = true
			if next := byID[id].Supersedes; next != "" {
				if err := walk(next); err != nil {
					return err
				}
			}
			return nil
		}
		if err := walk(p.ID); err != nil {
			return err
		}
	}
	return nil
}

func variantDigest(v *Variant) string {
	if v == nil {
		return ""
	}
	data, _ := json.Marshal(v)
	sum := sha256.Sum256(data)
	return string(sum[:])
}

func (p *Profile) normalize() {
	if p.Variant != nil {
		p.Variant.Devices = slices.DeleteFunc(p.Variant.Devices, func(s string) bool { return s == "" })
		if len(p.Variant.Devices) == 0 {
			p.Variant.Devices = nil
		}
		if reflect.ValueOf(*p.Variant).IsZero() {
			p.Variant = nil
		}
	}
}

func contentDigest(p Profile) (string, error) {
	c := p
	c.Provenance = nil
	data, err := json.Marshal(c)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("sha256:%x", sha256.Sum256(data)), nil
}

func fileDigest(data []byte) string {
	return fmt.Sprintf("sha256:%x", sha256.Sum256(data))
}

func canonicalJSON(value any, indent bool) ([]byte, error) {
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

func sortProfiles(ps []Profile) {
	slices.SortFunc(ps, func(a, b Profile) int { return strings.Compare(a.ID, b.ID) })
}
