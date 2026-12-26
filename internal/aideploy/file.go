// Package aideploy compares a recorded decision with local deployment facts.
package aideploy

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"reflect"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/STAIxBWLB/dotfiles/internal/aidecisions"
	"github.com/STAIxBWLB/dotfiles/internal/aieval"
	"github.com/STAIxBWLB/dotfiles/internal/aiprofiles"
	"github.com/STAIxBWLB/dotfiles/internal/config"
)

type deployment struct {
	Schema   string    `json:"schema"`
	Scope    string    `json:"scope"`
	Bindings []binding `json:"bindings"`
	// Used only with --send.
	Requests []requestEntry `json:"requests,omitempty"`
	Served   []servedEntry  `json:"served,omitempty"`
	// Optional declared serving facts. dot never verifies them.
	Serving *Serving `json:"serving,omitempty"`
}

type binding struct {
	Task     string   `json:"task"`
	Gateway  string   `json:"gateway"`
	Combo    string   `json:"combo,omitempty"`
	Clients  []string `json:"clients,omitempty"`
	routes   []string
	fallback bool
}

func strict[T any](data []byte, dst *T) bool {
	return utf8.Valid(data) && json.Valid(data) && aieval.ValidJSONSurrogates(data) && aieval.CheckJSON(data, reflect.TypeFor[T](), "deployment", "dot.ai.deployment/v1") == nil && json.Unmarshal(data, dst) == nil
}

func readDeployment(file string) (deployment, error) {
	var d deployment
	f, err := os.Open(file)
	if err != nil {
		return d, errors.New("cannot open deployment. Check --deployment and file permissions")
	}
	defer f.Close()
	const limit = 1 << 20
	data, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil || len(data) > limit || !strict(data, &d) || d.Schema != "dot.ai.deployment/v1" || len(d.Bindings) == 0 {
		return d, errors.New("invalid deployment. Supply a strict dot.ai.deployment/v1 JSON object up to 1 MiB with at least one binding")
	}
	return d, nil
}

func (b binding) requiresFallbackOrder() bool {
	return b.Combo == "" && b.fallback
}

func (b binding) model() string {
	if b.Combo != "" {
		return b.Combo
	}
	if len(b.routes) == 0 {
		return ""
	}
	return b.routes[0]
}

func safeName(s string) bool {
	return receiptName(s) && !strings.Contains(s, "oma_") && !strings.Contains(s, "//")
}

// Preserve the v2.104.0 name rules for receipts already on disk.
func receiptName(s string) bool {
	return s != "" && aiprofiles.CheckText("name", s) == nil && !strings.ContainsAny(s, "\\\r\n\t") && !strings.Contains(s, "://") && !strings.HasPrefix(s, "/") && !strings.HasPrefix(s, "~/") && !strings.Contains(s, "../") && !strings.HasPrefix(s, "oma_")
}

func (d deployment) prepare(dec aidecisions.Decision, gateways config.GatewaysConfig, observe bool) ([]string, error) {
	if err := d.Serving.validateServing(); err != nil {
		return nil, err
	}
	if !safeName(dec.ID) || !safeName(d.Scope) || d.Scope != dec.Scope {
		return nil, errors.New("deployment scope mismatch. Use the decision scope")
	}
	choices := map[string]aidecisions.Choice{}
	for _, c := range dec.Choices {
		choices[c.Task] = c
	}
	bound := map[[2]string]bool{}
	combos := map[[2]string]binding{}
	agents := map[string]binding{}
	for i := range d.Bindings {
		b := &d.Bindings[i]
		c, ok := choices[b.Task]
		if !ok {
			return nil, errors.New("unknown task. Use a task from the decision")
		}
		if _, ok := gateways.Entries[b.Gateway]; !ok || !config.ValidGatewayName(b.Gateway) || !safeName(b.Gateway) {
			return nil, errors.New("unknown gateway. Choose a configured gateway")
		}
		k := [2]string{b.Task, b.Gateway}
		if bound[k] {
			return nil, errors.New("duplicate binding. Use each task and gateway pair once")
		}
		bound[k] = true
		for j, sel := range append([]aidecisions.Selection{c.Primary}, c.Fallbacks...) {
			for _, r := range sel.Routes {
				if r.Gateway == b.Gateway {
					if !safeName(r.Model) {
						return nil, errors.New("unsafe route. Select a public model ID")
					}
					b.routes = append(b.routes, r.Model)
					b.fallback = j > 0
				}
			}
			if j == 0 && len(b.routes) == 0 {
				if !observe {
					return nil, &eligibilityError{"primary has no route on the bound gateway", "Change the binding or use --observe", "Choose a gateway with a primary route in --deployment and rerun promote"}
				}
				break
			}
		}
		if b.Combo != "" {
			if !safeName(b.Combo) {
				return nil, errors.New("invalid combo. Supply a public combo name")
			}
			key := [2]string{b.Gateway, b.Combo}
			if old, ok := combos[key]; ok && !slices.Equal(old.routes, b.routes) {
				return nil, conflict(old.Task, b.Task)
			}
			combos[key] = *b
		}
		clients := []string{}
		for _, agent := range b.Clients {
			if agent == "" {
				continue
			}
			switch agent {
			case "qwen", "pi", "jcode", "opencode":
			default:
				return nil, errors.New("unknown client. Use an agent reported by dot ai models")
			}
			if old, ok := agents[agent]; ok && (old.Gateway != b.Gateway || old.model() != b.model() || old.requiresFallbackOrder() != b.requiresFallbackOrder()) {
				return nil, conflict(old.Task, b.Task)
			}
			agents[agent] = *b
			if !slices.Contains(clients, agent) {
				clients = append(clients, agent)
			}
		}
		b.Clients = clients
		if b.Combo == "" && len(clients) == 0 {
			return nil, errors.New("empty binding. Name a combo or a client")
		}
	}
	unbound := []string{}
	for _, c := range dec.Choices {
		if !slices.ContainsFunc(d.Bindings, func(b binding) bool { return b.Task == c.Task }) {
			unbound = append(unbound, c.Task)
		}
	}
	return unbound, nil
}

func conflict(a, b string) error {
	return fmt.Errorf("tasks %s and %s conflict. Give the shared combo or client the same expectation", a, b)
}
