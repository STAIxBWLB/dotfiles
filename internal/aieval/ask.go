package aieval

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"net/http"
	"os"
	"strings"
	"time"
)

const (
	askTokens  = 16
	askTimeout = 120 * time.Second
)

// Question is one cold request to a gateway outside a trial.
type Question struct {
	URL    string // inference base, ending in /v1
	Key    string // from AskKey, or empty
	Model  string
	Accept []string // the names that the reply may report
}

// Answer is what a reply says about its origin. Its text is not kept.
type Answer struct {
	Served []string // every name the reply reports
	Cached bool     // the reply reports cached tokens
	// Failure is the failure_type that a trial would record, or empty.
	Failure string
	// Interrupted: ctx ended before the reply was complete.
	Interrupted bool
}

// AskKey reads the key for a Question by the rules of a trial. An empty name
// means a request without a key. No error repeats the name or the value: a
// name that is not a variable can be a pasted key.
func AskKey(name, url string, allowHTTP bool) (string, error) {
	if name == "" {
		return "", nil
	}
	if !validEnvName.MatchString(name) {
		return "", errors.New("key_env is not the name of an environment variable. Name a variable such as EVAL_KEY")
	}
	if SchemeIsHTTP(url) && !IsLoopback(url) && !allowHTTP {
		return "", errors.New("plain HTTP to a non-loopback gateway with a key requires allow_http. Set allow_http in the requests entry")
	}
	key := os.Getenv(name)
	if key == "" {
		return "", errors.New("the variable in key_env is not set. Set it and retry")
	}
	if strings.ContainsFunc(key, func(r rune) bool { return r < '!' || r > '~' }) {
		return "", errors.New("the variable in key_env holds a character that is not visible ASCII, such as a space or a line break. Correct it and retry")
	}
	return key, nil
}

// Ask sends one request with the request code of a trial and stores nothing.
func Ask(ctx context.Context, q Question) Answer {
	token := make([]byte, 16)
	_, _ = rand.Read(token) // It never fails.
	e := &executor{
		transport: http.DefaultTransport, url: q.URL, key: q.Key, timeout: askTimeout,
		plan: Plan{RandomToken: hex.EncodeToString(token), Route: "gateway", Trial: Trial{
			Model: q.Model, AcceptServed: q.Accept, MaxOutputTokens: ptrInt64(askTokens),
		}},
	}
	out := e.request(ctx, e.baseRequest(TrialCase{ID: "served", Prompt: "Reply with OK."}, false), false)
	return Answer{
		Served: out.served, Cached: out.cached != nil && *out.cached > 0,
		Failure: out.failureType, Interrupted: out.interrupted,
	}
}
