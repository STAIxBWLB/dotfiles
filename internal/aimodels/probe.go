package aimodels

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

func (t Target) probeKey() (string, error) {
	if t.Key.File == "" {
		return resolveKey(t.Agent, t.Key), nil
	}
	data, _, err := readAgentFile(t.Key.File)
	if err != nil {
		return "", err
	}
	// OpenCode trims file contents with JavaScript trim(), including BOMs.
	bom, _ := utf8.DecodeRune(utf8BOM)
	return strings.TrimFunc(string(data), func(r rune) bool {
		return r == bom || ('\t' <= r && r <= '\r') || unicode.Is(unicode.Z, r)
	}), nil
}

// Look up the configured name and, for jcode, its legacy alias. Never
// source a shell file or add its assignments to the process environment.
func resolveKey(agent string, source KeySource) string {
	if source.Env == "" {
		return strings.TrimSpace(source.Literal)
	}
	if key, present := os.LookupEnv(source.Env); present {
		return strings.TrimSpace(key)
	}
	if !filepath.IsAbs(source.DotEnv) {
		return ""
	}
	// A provider can name a path such as a FIFO. Do not block before the
	// HTTP timeout starts, or treat a device as an env file.
	info, err := os.Stat(source.DotEnv)
	if err != nil || !info.Mode().IsRegular() {
		return ""
	}
	// Use discovery's bounded read. A partial file could hide a later
	// assignment that clears or replaces a key.
	data, present, err := readAgentFile(source.DotEnv)
	if err != nil || !present {
		return ""
	}
	if agent == "jcode" {
		return jcodeFileKey(string(data), source.Env)
	}
	return qwenFileKey(string(bytes.TrimPrefix(data, utf8BOM)), source.Env)
}

// Qwen accepts all Unicode separators (\s) after export, on either side
// of the equals sign and after a colon. Boundary padding (\h) excludes
// Zl and Zp so they end quoted assignments and comments but stay in values.
var dotenvAssignment = regexp.MustCompile(strings.NewReplacer(
	`\s`, `[\t\v\f\p{Z}`+string(utf8BOM)+`]`,
	`\h`, `[\t\v\f\p{Zs}`+string(utf8BOM)+`]`,
).Replace(
	`(?m)(?:^|[\p{Zl}\p{Zp}])\h*(?:export\s+)?([\w.-]+)(?:\s*=|:\s+)\s*` +
		`('(?:\\'|[^'])*'|"(?:\\"|[^"])*"|` + "`(?:\\\\`|[^`])*`" + `|[^#\n]*)` +
		`\h*(?:#[^\n\p{Zl}\p{Zp}]*)?(?:$|[\p{Zl}\p{Zp}])`))

func qwenFileKey(data, name string) string {
	data = strings.ReplaceAll(strings.ReplaceAll(data, "\r\n", "\n"), "\r", "\n")
	var value string
	for {
		match := dotenvAssignment.FindStringSubmatchIndex(data)
		if match == nil {
			break
		}
		if data[match[2]:match[3]] == name {
			value = strings.TrimSpace(data[match[4]:match[5]])
		}
		data = data[match[1]:]
	}
	if len(value) > 0 && strings.ContainsAny(value[:1], "'\"`") {
		if len(value) < 2 || value[0] != value[len(value)-1] {
			return ""
		}
		quoted := value[1 : len(value)-1]
		if value[0] == '"' {
			quoted = strings.ReplaceAll(strings.ReplaceAll(quoted, `\n`, "\n"), `\r`, "\r")
		}
		return quoted
	}
	return value
}

var jcodeKeyName = regexp.MustCompile(`^[A-Z0-9_]+$`)

// Match the exact set of invisible boundaries used by jcode-provider-env.
func jcodeKeyBoundary(r rune) bool {
	const (
		zeroWidthSpace     = '​'
		zeroWidthNonJoiner = '‌'
		zeroWidthJoiner    = '‍'
		wordJoiner         = '⁠'
	)
	bom, _ := utf8.DecodeRune(utf8BOM)
	return unicode.IsSpace(r) || r == bom || r == zeroWidthSpace ||
		r == zeroWidthNonJoiner || r == zeroWidthJoiner || r == wordJoiner
}

// jcode strips boundary whitespace and quotes but keeps literal hashes.
func jcodeKeyValue(value string) string {
	value = strings.Trim(strings.TrimFunc(value, jcodeKeyBoundary), `"`)
	return strings.TrimFunc(strings.Trim(value, "'"), jcodeKeyBoundary)
}

// jcode-provider-env checks the configured name in the entire file before
// consulting the legacy environment variable and then its file entry.
func jcodeFileKey(data, name string) string {
	if !jcodeKeyName.MatchString(name) || !utf8.ValidString(data) {
		return ""
	}
	lookup := func(key string) string {
		prefix := key + "="
		for line := range strings.SplitSeq(data, "\n") {
			if raw, ok := strings.CutPrefix(line, prefix); ok {
				if value := jcodeKeyValue(raw); value != "" {
					return value
				}
			}
		}
		return ""
	}
	if value := lookup(name); value != "" || name != "ZHIPU_API_KEY" {
		return value
	}
	const legacy = "ZAI_API_KEY"
	if value := jcodeKeyValue(os.Getenv(legacy)); value != "" {
		return value
	}
	return lookup(legacy)
}

// Preserve the full base path for requests but never expose URL credentials,
// paths or query parameters in the report or its history.
func parseBaseURL(base string) *url.URL {
	u, err := url.Parse(base)
	if err != nil || u.Hostname() == "" || (u.Scheme != "http" && u.Scheme != "https") || u.User != nil {
		return nil
	}
	return u
}

// Keep error bodies and transport errors (which can include the request URL)
// inside probe. Only a status and a response code can cross this boundary.
type probeError struct {
	status string
	code   int
}

func (e *probeError) Error() string { return e.status }

func probe(ctx context.Context, target Target, key string) (Observation, error) {
	var empty Observation
	failed := &probeError{status: "unreachable"}
	u := parseBaseURL(target.BaseURL)
	if u == nil || target.Model == "" {
		return empty, failed
	}
	payload, _ := json.Marshal(map[string]any{
		"model":      target.Model,
		"max_tokens": 1,
		"messages":   []map[string]string{{"role": "user", "content": "Hi"}},
	})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u.JoinPath("chat", "completions").String(), bytes.NewReader(payload))
	if err != nil {
		return empty, failed
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+key)
	client := http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := client.Do(req)
	if err != nil {
		return empty, failed
	}
	defer resp.Body.Close()
	failed.code = resp.StatusCode
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		failed.status = "auth-rejected"
		return empty, failed
	}
	const maxBody = 1 << 20
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxBody+1))
	if err != nil || len(raw) > maxBody {
		return empty, failed
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		if (resp.StatusCode == http.StatusBadRequest || resp.StatusCode == http.StatusNotFound) && unknownModel(raw) {
			failed.status = "model-unknown"
		}
		return empty, failed
	}
	var answer struct {
		Model string `json:"model"`
	}
	if json.Unmarshal(raw, &answer) != nil || strings.TrimSpace(answer.Model) == "" {
		return empty, failed
	}
	obs := Observation{
		ResolvedModel: answer.Model,
		GatewayModel:  resp.Header.Get("X-Omniroute-Model"),
		Provider:      resp.Header.Get("X-Omniroute-Provider"),
		ObservedAt:    time.Now().UTC(),
	}
	for _, s := range []string{obs.ResolvedModel, obs.GatewayModel, obs.Provider} {
		if strings.Contains(s, key) {
			return empty, failed
		}
	}
	return obs, nil
}

// A 404 for the route itself is different from an unknown model. Do not
// classify an unrelated error by a model field echoed elsewhere in the body.
var missingModel = regexp.MustCompile(`(?i)\b(model[_ -]not[_ -]found|unknown model|no such model|model\b[^\n]{0,256}\b(does not exist|not found|not available))\b`)

func unknownModel(body []byte) bool {
	var response struct {
		Error   json.RawMessage
		Message string
		Code    string
		Detail  any
	}
	if json.Unmarshal(body, &response) != nil {
		return missingModel.Match(body)
	}
	detail, _ := response.Detail.(string)
	return missingModel.Match(response.Error) || missingModel.MatchString(response.Code) ||
		missingModel.MatchString(response.Message) || missingModel.MatchString(detail)
}

type requestID struct{ base, model, key string }
type probeResult struct {
	Observation
	failure *probeError
	keyHint string
}
type probeCache map[requestID]probeResult

// Keep the raw query intact. A slash there can select a different backend.
func probeBase(base string) string {
	end := strings.IndexAny(base, "?#")
	if end < 0 {
		end = len(base)
	}
	return strings.TrimRight(base[:end], "/") + base[end:]
}

// Cache failures too. A shared alias may be billed even if the response is lost.
func (probes probeCache) run(ctx context.Context, t Target, timeout time.Duration) probeResult {
	if t.keyCommand {
		return probeResult{failure: &probeError{status: "key-command"}}
	}
	key, keyErr := t.probeKey()
	if keyErr != nil || key == "" {
		return probeResult{failure: &probeError{status: "auth-missing"}, keyHint: t.Key.missingHint(keyErr)}
	}
	id := requestID{probeBase(t.BaseURL), t.Model, key}
	if res, ok := probes[id]; ok {
		return res
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	obs, err := probe(ctx, t, key)
	res := probeResult{Observation: obs}
	if err != nil && !errors.As(err, &res.failure) {
		res.failure = &probeError{status: "unreachable"}
	}
	probes[id] = res
	return res
}
