package aimodels

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode"
	"unicode/utf8"
)

func (t Target) probeKey() (string, error) {
	if t.Key.File == "" {
		return resolveKey(t.Agent, t.Key), nil
	}
	return readOpencodeFile(t.Key.File)
}

// readOpencodeFile reads a {file:path} value. OpenCode trims file contents
// with JavaScript trim(), including BOMs.
func readOpencodeFile(path string) (string, error) {
	data, present, err := readAgentFile(path)
	if err != nil {
		return "", err
	}
	if !present {
		return "", os.ErrNotExist
	}
	return jsTrim(string(data)), nil
}

// wireHeader contains only headers that the probe actually sends.
type wireHeader struct {
	name, value string
}

// Go computes the framing from the request and ignores Header.Set for it.
func transportOwnedHeader(name string) bool {
	switch http.CanonicalHeaderKey(name) {
	case "Content-Length", "Transfer-Encoding", "Trailer":
		return true
	}
	return false
}

// Resolve values once for the request, cache key and response filter. The
// error is the failed read behind the returned header, nil for every other
// failure, and it names the file, so only a hint may translate it.
func (t Target) resolveHeaders() ([]wireHeader, *providerHeader, error) {
	resolved := make([]wireHeader, 0, len(t.headers))
	for i, h := range t.headers {
		if h.broken || transportOwnedHeader(h.Name) {
			return nil, &t.headers[i], nil
		}
		var value string
		switch {
		case h.Value.File != "":
			v, err := readOpencodeFile(h.Value.File)
			if err != nil {
				return nil, &t.headers[i], err
			}
			value = v
		case h.Value.Env != "":
			v, ok := os.LookupEnv(h.Value.Env)
			if !ok {
				return nil, &t.headers[i], nil
			}
			value = v
		default:
			value = h.Value.Literal
		}
		if !dotOwnedHeader(h.Name) {
			// Match the HTTP writer's trimming before filtering echoes.
			resolved = append(resolved, wireHeader{h.Name, strings.Trim(value, " \t")})
		}
	}
	return resolved, nil, nil
}

// hint names the header and the config file that set it, never the
// value or the referenced file's content.
func (h providerHeader) hint(err error) string {
	if transportOwnedHeader(h.Name) {
		return "The HTTP transport sets request framing. Remove the provider header " + strconv.Quote(h.Name) + " from " + h.Source + " and retry with --probe."
	}
	if errors.Is(err, errAgentFileTooLarge) {
		return "Check the provider header " + strconv.Quote(h.Name) + " in " + h.Source +
			": the file it reads is larger than 4 MiB. Trim the file or point the header at a smaller file, then retry with --probe."
	}
	return "Check the provider header " + strconv.Quote(h.Name) + " in " + h.Source +
		": its value must be one {env:NAME} that is set, one {file:path} naming a readable regular file, or a literal without {. Then retry with --probe."
}

// maxKeyCommandOutput bounds a pi key command's stdout.
const maxKeyCommandOutput = 64 << 10

// keyCommandShell runs a pi key command, as pi does.
var keyCommandShell = "/bin/sh"

// runKeyCommand runs a pi `!command` key the way pi does: through /bin/sh -c
// with stdin closed and stderr discarded, using trimmed stdout as the key.
// The command text and output never leave this function except as the key.
func runKeyCommand(ctx context.Context, command string, timeout time.Duration, home string) (string, bool) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, keyCommandShell, "-c", command)
	// Start checks cancellation. Once started, the capture below owns
	// cancellation of the whole process group, even after the shell exits.
	cmd.Cancel = nil
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if home != "" {
		dir, err := filepath.Abs(home)
		if err != nil {
			return "", false
		}
		cmd.Dir = dir
		cmd.Env = append(cmd.Environ(), "HOME="+dir, "DOTFILES_HOME="+dir,
			"PI_CODING_AGENT_DIR="+filepath.Join(dir, ".pi", "agent"),
			"XDG_CONFIG_HOME="+filepath.Join(dir, ".config"),
			"XDG_DATA_HOME="+filepath.Join(dir, ".local", "share"),
			"XDG_STATE_HOME="+filepath.Join(dir, ".local", "state"),
			"XDG_CACHE_HOME="+filepath.Join(dir, ".cache"))
	}
	reader, writer, err := os.Pipe()
	if err == nil {
		defer reader.Close()
		cmd.Stdout = writer
		err = cmd.Start()
		_ = writer.Close()
	}
	if err != nil {
		return "", false
	}
	// The deadline covers the whole capture, not just the shell: a helper
	// may fork a child that keeps stdout open after the shell exits.
	kill := func() { _ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	type capture struct {
		data []byte
		err  error
	}
	done := make(chan capture, 1)
	go func() {
		data, err := io.ReadAll(io.LimitReader(reader, maxKeyCommandOutput+1))
		done <- capture{data, err}
	}()
	var out capture
	select {
	case out = <-done:
	case <-ctx.Done():
		kill()
		_ = reader.Close()
		<-done
		_ = cmd.Wait()
		return "", false
	}
	if out.err != nil || len(out.data) > maxKeyCommandOutput {
		kill()
		_ = cmd.Wait()
		return "", false
	}
	waited := make(chan error, 1)
	go func() { waited <- cmd.Wait() }()
	select {
	case err = <-waited:
	case <-ctx.Done():
		kill()
		err = <-waited
	}
	if err != nil || ctx.Err() != nil {
		return "", false
	}
	// pi trims the output with JavaScript trim(), which includes a BOM.
	key := jsTrim(string(out.data))
	return key, key != ""
}

// jsTrim matches JavaScript String.prototype.trim, including the BOM.
func jsTrim(s string) string {
	bom, _ := utf8.DecodeRune(utf8BOM)
	return strings.TrimFunc(s, func(r rune) bool {
		return r == bom || ('\t' <= r && r <= '\r') || unicode.Is(unicode.Z, r)
	})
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
	return probeWithHeaders(ctx, target, key, nil)
}

// net/http reads http2debug at startup. Its frame diagnostics include raw
// header values, so use HTTP/1.1 for probes when those logs are enabled.
var probeHTTP2Debug = strings.Contains(os.Getenv("GODEBUG"), "http2debug=1") ||
	strings.Contains(os.Getenv("GODEBUG"), "http2debug=2")

func probeWithHeaders(ctx context.Context, target Target, key string, headers []wireHeader) (Observation, error) {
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
	for _, h := range headers {
		if strings.EqualFold(h.name, "Host") {
			req.Host = h.value
		} else {
			req.Header.Set(h.name, h.value)
		}
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+key)
	client := http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	if base, ok := http.DefaultTransport.(*http.Transport); ok && probeHTTP2Debug {
		tr := base.Clone()
		tr.Protocols = new(http.Protocols)
		tr.Protocols.SetHTTP1(true)
		// Clone can inherit an already initialized TLS list advertising h2.
		if tr.TLSClientConfig != nil {
			tr.TLSClientConfig.NextProtos = []string{"http/1.1"}
		}
		client.Transport = tr
		defer tr.CloseIdleConnections()
	}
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
	if strings.Contains(obs.ResolvedModel, key) || strings.Contains(obs.GatewayModel, key) || strings.Contains(obs.Provider, key) {
		return empty, failed
	}
	// Even a short routing label can be a credential. Omit only fields
	// containing a value we sent, retaining the successful observation.
	for _, h := range headers {
		if h.value == "" {
			continue
		}
		if strings.Contains(obs.ResolvedModel, h.value) {
			obs.ResolvedModel = ""
		}
		if strings.Contains(obs.GatewayModel, h.value) {
			obs.GatewayModel = ""
		}
		if strings.Contains(obs.Provider, h.value) {
			obs.Provider = ""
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

// headers is a digest of the resolved header set, so routes that differ only
// in headers are probed separately without keeping header values.
type requestID struct{ base, model, key, headers string }
type probeResult struct {
	Observation
	failure *probeError
	keyHint string
}
type keyCommandResult struct {
	key string
	ok  bool
}

// probeCache holds one probe run's results. Each distinct pi key command
// runs at most once per run.
type probeCache struct {
	results     map[requestID]probeResult
	commands    map[string]keyCommandResult
	commandHome string
}

func newProbeCache() probeCache {
	return probeCache{results: map[requestID]probeResult{}, commands: map[string]keyCommandResult{}}
}

// dotOwnedHeader names the headers dot sets itself; a configured one is ignored.
func dotOwnedHeader(name string) bool {
	return strings.EqualFold(name, "Content-Type") || strings.EqualFold(name, "Authorization")
}

// headerDigest covers only the headers that reach the wire.
func headerDigest(headers []wireHeader) string {
	if len(headers) == 0 {
		return ""
	}
	h := sha256.New()
	for _, pair := range headers {
		fmt.Fprintf(h, "%d:%s%d:%s", len(pair.name), pair.name, len(pair.value), pair.value)
	}
	return hex.EncodeToString(h.Sum(nil))
}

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
	var key string
	if t.keyCommand != nil {
		command := *t.keyCommand
		res, ran := probes.commands[command]
		if !ran && command != "" {
			res.key, res.ok = runKeyCommand(ctx, command, timeout, probes.commandHome)
			probes.commands[command] = res
		}
		if !res.ok {
			return probeResult{failure: &probeError{status: "auth-missing"}, keyHint: "Check the key command in " + t.Source + ": it must exit 0 within --timeout and print a key of at most 64 KiB. Then retry with --probe."}
		}
		key = res.key
	} else {
		var keyErr error
		key, keyErr = t.probeKey()
		if keyErr != nil || key == "" {
			return probeResult{failure: &probeError{status: "auth-missing"}, keyHint: t.Key.missingHint(keyErr)}
		}
	}
	headers, bad, cause := t.resolveHeaders()
	if bad != nil {
		return probeResult{failure: &probeError{status: "auth-missing"}, keyHint: bad.hint(cause)}
	}
	id := requestID{probeBase(t.BaseURL), t.Model, key, headerDigest(headers)}
	if res, ok := probes.results[id]; ok {
		return res
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	obs, err := probeWithHeaders(ctx, t, key, headers)
	res := probeResult{Observation: obs}
	if err != nil && !errors.As(err, &res.failure) {
		res.failure = &probeError{status: "unreachable"}
	}
	probes.results[id] = res
	return res
}
