package aigateway

import (
	"context"
	"errors"
	"net/http"
	"os"
)

// Listed returns the IDs doctor accepts in agent configurations.
func (routes Routes) Listed() map[string]bool {
	served := map[string]bool{}
	for _, id := range routes.Models {
		served[id] = true
	}
	for _, c := range routes.Combos {
		served[c.Name] = true
	}
	return served
}

func (m *Manager) comboSettings(ctx context.Context, t Target) (map[string]any, error) {
	v, err := m.api(ctx, t, http.MethodGet, "/api/settings", nil)
	var settings map[string]any
	if err == nil {
		settings, err = object(v, "settings")
	}
	return settings, err
}

func (m *Manager) comboEnvironment(ctx context.Context, t Target, routes Routes, settings map[string]any) (comboEnv, error) {
	// The release the server reports, not the configured pin: a remote or
	// mismatched installation may run another one.
	release, err := m.runningVersion(ctx, t)
	hidden, hiddenReason := m.hiddenModels(ctx, t)
	served := map[string]bool{}
	for _, id := range routes.Models {
		served[id] = true
	}
	env := comboEnv{
		conns:        routes.conns,
		hidden:       hidden,
		hiddenReason: hiddenReason,
		listed:       func(model string) bool { return served[model] },
		release:      release,
		nodes:        routes.Nodes,
		stripKnown:   settings != nil,
		// The model list is a veto only (spec #699).
		catalogProviders: func(model string) []string { return routes.owners[model] },
	}
	env.stripPrefix, _ = settings["stripModelPrefix"].(bool)
	env.comboDefaultsReason = settingsReason(settings["comboDefaults"], "comboDefaults in the gateway settings", true)
	env.expansion, _ = settings["connectionAwareExpansion"].(bool)
	if err != nil || release == "" || hidden == nil {
		return env, errors.New("cannot read gateway version or hidden models. Check gateway doctor")
	}
	return env, nil
}

var ErrNoToken = errors.New("no scoped gateway token. Configure a management token and retry")

// Observation contains configuration only. It carries no connection credentials.
type Observation struct {
	Listed map[string]bool
	Combos map[string]ObservedCombo
}

type ObservedCombo struct {
	Targets   []string
	Ambiguous bool
	First     string
	Reason    string
}

// Observe uses doctor's GETs, without testing connections or reading service state.
func (m *Manager) Observe(ctx context.Context, t Target) (Observation, error) {
	var out Observation
	if scopedToken(t.Entry.TokenEnv, os.Getenv(t.Entry.TokenEnv)) != nil {
		return out, ErrNoToken
	}
	settings, err := m.comboSettings(ctx, t)
	if err != nil {
		return out, err
	}
	routes, err := m.Routes(ctx, t)
	if err != nil {
		return out, err
	}
	env, err := m.comboEnvironment(ctx, t, routes, settings)
	if err != nil {
		return out, err
	}
	out.Listed = routes.Listed()
	out.Combos = map[string]ObservedCombo{}
	names := map[string]bool{}
	for _, c := range routes.Combos {
		names[c.Name] = true
	}
	for _, c := range routes.Combos {
		if _, dup := out.Combos[c.Name]; dup {
			return Observation{}, errors.New("duplicate combo name. Check the gateway dashboard")
		}
		first := resolveComboFirst(c, routes.Combos, env)
		result := ObservedCombo{First: first.step.model, Reason: first.reason, Targets: []string{}}
		_, listed := c.raw["hiddenMembers"].([]any)
		rows, ok := c.raw["models"].([]any)
		result.Ambiguous = !ok
		for i, row := range rows {
			step, _ := plainStep(row, c.Name, i, names, listed && env.release == providerAliasRelease)
			if step == nil {
				result.Ambiguous = true
				result.Targets = append(result.Targets, targetOf(row))
				continue
			}
			result.Targets = append(result.Targets, step.model)
			if _, why := stepProvider(*step, env); why != "" {
				result.Ambiguous = true
			}
		}
		out.Combos[c.Name] = result
	}
	return out, nil
}
