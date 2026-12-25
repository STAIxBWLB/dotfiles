package aieval

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
)

func TestAskSendsOneColdRequest(t *testing.T) {
	const key = "synthetic-ask-key"
	var prompts []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req chatRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || r.Method != http.MethodPost || r.URL.Path != "/v1/chat/completions" ||
			req.Model != "combo" || req.Stream || req.MaxTokens == nil || *req.MaxTokens != 16 || len(req.Tools) != 0 || len(req.Messages) != 1 {
			t.Errorf("%s %s: %+v, %v", r.Method, r.URL.Path, req, err)
		}
		if got := r.Header.Get("Authorization"); got != "Bearer "+key {
			t.Errorf("authorization = %q", got)
		}
		prompt, _ := req.Messages[0].Content.(string)
		prompts = append(prompts, prompt)
		w.Header().Set("X-Omniroute-Model", "b")
		_, _ = io.WriteString(w, `{"model":"a","choices":[{"finish_reason":"stop","message":{"content":"x"}}],"usage":{"prompt_tokens_details":{"cached_tokens":2}}}`)
	}))
	defer srv.Close()
	q := Question{URL: srv.URL + "/v1", Key: key, Model: "combo", Accept: []string{"a", "b"}}
	for range 2 {
		a := Ask(t.Context(), q)
		if !slices.Equal(a.Served, []string{"b", "a"}) || !a.Cached || a.Failure != "" || a.Interrupted {
			t.Errorf("answer = %+v", a)
		}
	}
	first, second, _ := strings.Cut(prompts[0], "\n")
	if len(prompts) != 2 || prompts[0] == prompts[1] || !strings.HasPrefix(first, "cold-") || second == "" || !strings.HasSuffix(prompts[1], second) {
		t.Errorf("prompts = %q", prompts)
	}
	q.Accept = []string{"a"}
	if a := Ask(t.Context(), q); a.Failure != "served-not-accepted" || !slices.Equal(a.Served, []string{"b", "a"}) {
		t.Errorf("answer = %+v", a)
	}
}

// Ask goes by the rules of a trial for redirects, size and interruption.
func TestAskFailures(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		switch r.URL.Path {
		case "/redirect/chat/completions":
			http.Redirect(w, r, "/v1/chat/completions", http.StatusTemporaryRedirect)
		case "/large/chat/completions":
			_, _ = io.WriteString(w, strings.Repeat(" ", maxReplyBytes+1))
		case "/cancel/chat/completions":
			// The server sees the end of the connection only after the body.
			_, _ = io.Copy(io.Discard, r.Body)
			cancel()
			<-r.Context().Done()
		default:
			t.Errorf("unexpected %s", r.URL.Path)
		}
	}))
	defer srv.Close()
	for path, want := range map[string]string{"redirect": "http-307", "large": "reply-too-large"} {
		if a := Ask(t.Context(), Question{URL: srv.URL + "/" + path, Model: "m", Accept: []string{"m"}}); a.Failure != want || a.Interrupted {
			t.Errorf("%s: answer = %+v", path, a)
		}
	}
	if a := Ask(ctx, Question{URL: srv.URL + "/cancel", Model: "m", Accept: []string{"m"}}); !a.Interrupted {
		t.Errorf("answer = %+v", a)
	}
	if hits.Load() != 3 {
		t.Errorf("%d requests", hits.Load())
	}
}

func TestAskKey(t *testing.T) {
	t.Setenv("ASK_KEY", "synthetic-ask-key")
	t.Setenv("ASK_SPACE", "with space")
	t.Setenv("ASK_EMPTY", "")
	for name, tc := range map[string]struct {
		env, url string
		allow    bool
		key      string
		want     string
	}{
		"none":                {"", "http://gateway.invalid/v1", false, "", ""},
		"HTTPS":               {"ASK_KEY", "https://gateway.invalid/v1", false, "synthetic-ask-key", ""},
		"loopback":            {"ASK_KEY", "http://127.0.0.1:1/v1", false, "synthetic-ask-key", ""},
		"plain HTTP":          {"ASK_KEY", "http://gateway.invalid/v1", false, "", "allow_http"},
		"plain HTTP, allowed": {"ASK_KEY", "http://gateway.invalid/v1", true, "synthetic-ask-key", ""},
		"unset":               {"ASK_EMPTY", "https://gateway.invalid/v1", false, "", "not set"},
		"space":               {"ASK_SPACE", "https://gateway.invalid/v1", false, "", "visible ASCII"},
		"no variable":         {"pasted-key", "https://gateway.invalid/v1", false, "", "not the name"},
	} {
		key, err := AskKey(tc.env, tc.url, tc.allow)
		if key != tc.key || (err == nil) != (tc.want == "") || err != nil && !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: %q, %v", name, key, err)
		}
		if err != nil && (strings.Contains(err.Error(), tc.env) || strings.Contains(err.Error(), "with space")) {
			t.Errorf("%s: %v", name, err)
		}
	}
}
