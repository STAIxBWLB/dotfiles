package aigateway

import (
	"context"
	"errors"
	"reflect"

	"github.com/STAIxBWLB/dotfiles/internal/aimodels"
	"github.com/STAIxBWLB/dotfiles/internal/config"
	"github.com/STAIxBWLB/dotfiles/internal/resourceguard"
)

type UsePlan struct {
	Gateway       string                         `json:"gateway"`
	Edits         []aimodels.GatewayURLEdit      `json:"edits"`
	Unknown       []aimodels.GatewaySkippedField `json:"unknown"`
	KeyReferences []aimodels.GatewayField        `json:"key_references"`
	target        Target
	state         hostState
	endpoint      EndpointRecord
	configs       aimodels.GatewayEditPlan
}

type UseResult struct {
	Record  string   `json:"change_record,omitempty"`
	Backups []string `json:"backups,omitempty"`
}

func (m *Manager) acquireSelection(ctx context.Context) (func(), error) {
	return m.acquire(ctx, resourceguard.Options{HomeDir: m.home, ScopeKey: "tooling", Purpose: "OmniRoute gateway selection"})
}

func (m *Manager) PlanUse(ctx context.Context, settings config.GatewaysConfig, name string, opts aimodels.Options, getenv func(string) string, force bool) (UsePlan, error) {
	var plan UsePlan
	target, err := m.ResolveGateway(settings, name)
	if err != nil {
		return plan, err
	}
	if err := settings.Validate(); err != nil {
		return plan, err
	}
	state, err := m.readState()
	if err != nil {
		return plan, err
	}
	endpoint, err := planEndpoint(settings, target)
	if err != nil {
		return plan, err
	}
	entry := target.Entry
	entry.URL, err = gatewayOrigin(entry.URL)
	if err != nil {
		return plan, err
	}
	if !force && !m.healthy(ctx, entry, hostState{}) {
		return plan, errors.New("selected gateway did not pass its public health check. Check its URL or pass --force to switch anyway")
	}
	known := map[string]bool{}
	for id, other := range settings.Entries {
		if id == target.Name {
			continue
		}
		for _, value := range gatewayURLs(other) {
			// Only credential-free, valid configured URLs ever enter a plan.
			known[value] = true
		}
	}
	for _, value := range gatewayURLs(target.Entry) {
		known[value] = false
	}
	edits, err := aimodels.PlanGatewayEdits(ctx, opts, getenv, aimodels.GatewayEditRequest{
		Action: "use", New: target.Entry.URL, SwitchURLs: known,
	})
	if err != nil {
		return plan, err
	}
	plan = UsePlan{
		Gateway: target.Name, Edits: append([]aimodels.GatewayURLEdit{}, edits.URLs...),
		Unknown: append([]aimodels.GatewaySkippedField{}, edits.Skipped...), KeyReferences: []aimodels.GatewayField{},
		target: target, state: state, endpoint: endpoint, configs: edits,
	}
	for _, field := range edits.Fields {
		if field.KeyReference {
			plan.KeyReferences = append(plan.KeyReferences, field)
		}
	}
	return plan, nil
}

func (p UsePlan) MatchesEndpoint(origin string) bool {
	for _, value := range gatewayURLs(p.target.Entry) {
		if candidate, err := gatewayOrigin(value); err == nil && candidate == origin {
			return true
		}
	}
	return false
}

func (m *Manager) ApplyUse(ctx context.Context, plan UsePlan) (UseResult, error) {
	var result UseResult
	release, err := m.acquireSelection(ctx)
	if err != nil {
		return result, err
	}
	defer release()
	// The whole state is written back below, so a setup in between would lose
	// its new bind address and its pending mark.
	unlock, err := m.lockChange()
	if err != nil {
		return result, err
	}
	defer unlock()
	state, err := m.readState()
	if err != nil {
		return result, err
	}
	if plan.target.Name == "" || !reflect.DeepEqual(state, plan.state) {
		return result, errors.New("gateway host state changed after planning. Review a new gateway use plan and retry")
	}

	files, applyErr := aimodels.ApplyGatewayEdits(ctx, plan.configs)
	for _, file := range files {
		if file.Backup != "" {
			result.Backups = append(result.Backups, file.Backup)
		}
	}
	if applyErr != nil && len(result.Backups) == 0 {
		return result, applyErr
	}
	record := gatewayChangeRecord{Gateway: plan.target.Name, Action: "use", Backups: result.Backups, IncompleteStep: "agent_configs"}
	if applyErr == nil {
		record.IncompleteStep = "host_state"
	}
	name := changeRecordName(record.Action)
	result.Record, err = m.writeChangeRecord(name, record)
	if err := errors.Join(applyErr, err); err != nil {
		return result, err
	}
	next := state
	next.Use = plan.target.Name
	if err := m.writeState(next); err != nil {
		return result, err
	}
	_, endpointErr := m.writeEndpoint(plan.endpoint)
	record.Completed = endpointErr == nil
	record.IncompleteStep = ""
	if endpointErr != nil {
		record.IncompleteStep = "endpoint"
	}
	_, recordErr := m.writeChangeRecord(name, record)
	return result, errors.Join(endpointErr, recordErr)
}
