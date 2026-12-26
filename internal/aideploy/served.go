package aideploy

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/STAIxBWLB/dotfiles/internal/aieval"
)

// requestEntry says how requests reach one gateway.
type requestEntry struct {
	Gateway   string `json:"gateway"`
	KeyEnv    string `json:"key_env,omitempty"`
	AllowHTTP bool   `json:"allow_http,omitempty"`
}

// servedEntry names what a reply for one route may report.
type servedEntry struct {
	Gateway string   `json:"gateway"`
	Model   string   `json:"model"`
	Accept  []string `json:"accept_served"`
}

// question is one request of --send and the names that tell its first route
// from the later ones.
type question struct {
	aieval.Question
	gateway string
	later   []string
}

// questions checks everything that --send reads from FILE and lists one request
// for each combo and each expected route. It sends nothing.
func (d deployment) questions(s Store) ([]question, error) {
	entries := map[string]requestEntry{}
	for _, r := range d.Requests {
		if _, ok := entries[r.Gateway]; ok {
			return nil, errors.New("repeated gateway in requests. Give each gateway one entry")
		}
		entries[r.Gateway] = r
	}
	accept := map[[2]string][]string{}
	for _, e := range d.Served {
		pair := [2]string{e.Gateway, e.Model}
		if _, ok := accept[pair]; ok {
			return nil, errors.New("repeated route in served. Give each gateway and model pair one entry")
		}
		if len(e.Accept) == 0 || slices.Contains(e.Accept, "") {
			return nil, errors.New("invalid accept_served. Name at least one served model and no empty name")
		}
		if !slices.ContainsFunc(d.Bindings, func(b binding) bool { return b.Gateway == e.Gateway && slices.Contains(b.routes, e.Model) }) {
			return nil, errors.New("a route in served is not expected by a binding. Remove it or correct its gateway and model")
		}
		accept[pair] = e.Accept
	}
	targets := map[string]aieval.Question{}
	for _, b := range d.Bindings {
		if _, ok := targets[b.Gateway]; ok {
			continue
		}
		entry, ok := entries[b.Gateway]
		if !ok {
			return nil, fmt.Errorf("gateway %s has no requests entry. Add one to the deployment file or leave out --send", b.Gateway)
		}
		t, err := s.Manager.ResolveGateway(s.Gateways, b.Gateway)
		if err != nil {
			return nil, fmt.Errorf("gateway %s does not resolve. Check its entry in ai.gateways", b.Gateway)
		}
		url := aieval.URLFromConfig(t.Entry.URL)
		key, err := aieval.AskKey(entry.KeyEnv, url, entry.AllowHTTP)
		if err != nil {
			return nil, fmt.Errorf("requests entry for gateway %s: %w", b.Gateway, err)
		}
		targets[b.Gateway] = aieval.Question{URL: url, Key: key}
	}
	var out []question
	add := func(b binding, name string, routes []string) {
		if slices.ContainsFunc(out, func(q question) bool { return q.gateway == b.Gateway && q.Model == name }) {
			return
		}
		q := question{Question: targets[b.Gateway], gateway: b.Gateway}
		q.Model, q.Accept = name, accept[[2]string{b.Gateway, routes[0]}]
		for _, route := range routes[1:] {
			if route != routes[0] {
				q.later = append(q.later, accept[[2]string{b.Gateway, route}]...)
			}
		}
		out = append(out, q)
	}
	for _, b := range d.Bindings {
		for _, route := range b.routes {
			if accept[[2]string{b.Gateway, route}] == nil {
				return nil, fmt.Errorf("an expected route on gateway %s has no served entry. Add one for each route of its bindings", b.Gateway)
			}
		}
		// All combos first: a combo with the name of a route answers for its list.
		if b.Combo != "" && len(b.routes) > 0 {
			add(b, b.Combo, b.routes)
		}
	}
	for _, b := range d.Bindings {
		for _, route := range b.routes {
			add(b, route, []string{route})
		}
	}
	return out, nil
}

// code judges one answer. Only a name that belongs to the first route alone
// shows that the first route answered.
func (q question) code(a aieval.Answer) string {
	switch {
	case a.Failure == "served-not-accepted":
		for _, name := range a.Served {
			if !slices.Contains(q.Accept, name) && !slices.Contains(q.later, name) {
				return a.Failure
			}
		}
		return "served-fallback"
	case a.Failure != "":
		return a.Failure
	case slices.ContainsFunc(a.Served, func(name string) bool { return slices.Contains(q.later, name) }):
		return "ambiguous-served"
	case a.Cached:
		return "cached"
	}
	return ""
}

func announceQuestions(questions []question, announce func([]string)) {
	if announce != nil {
		names := make([]string, len(questions))
		for i, q := range questions {
			names[i] = q.gateway + " " + q.Model
		}
		announce(names)
	}
}

func (q question) check(code string) Check {
	return Check{Type: "served", Gateway: q.gateway, Name: q.Model, Status: status(code), Code: code}
}

// ask reports whether the request was interrupted before it could be judged.
func (q question) ask(ctx context.Context) (check Check, interrupted bool) {
	answer := aieval.Ask(ctx, q.Question)
	if answer.Interrupted {
		return Check{}, true
	}
	return q.check(q.code(answer)), false
}

// ask sends the requests one at a time and adds a check for each.
func (r *Receipt) ask(ctx context.Context, questions []question, announce func([]string)) error {
	announceQuestions(questions, announce)
	r.Requests = "sent"
	for _, q := range questions {
		check, interrupted := q.ask(ctx)
		if interrupted {
			return errors.New("interrupted while requests were sent. Nothing was stored. Run the command again to repeat all requests")
		}
		r.Checks = append(r.Checks, check)
	}
	return nil
}
