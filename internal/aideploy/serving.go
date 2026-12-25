package aideploy

import (
	"errors"
	"math"
	"slices"

	"github.com/STAIxBWLB/dotfiles/internal/aidecisions"
	"github.com/STAIxBWLB/dotfiles/internal/aiprofiles"
)

// Serving is the operator's declared view of what runs where. It is
// read-only input: dot never verifies it against a runtime, and every
// report labels it declared, not verified.
type Serving struct {
	Transition string           `json:"transition"`
	Hosts      []servingHost    `json:"hosts"`
	Services   []servingService `json:"services"`
}

type servingHost struct {
	Host    string          `json:"host"`
	Devices []servingDevice `json:"devices"`
}

type servingDevice struct {
	Device      string `json:"device"`
	MemoryBytes *int64 `json:"memory_bytes"`
	Allowed     *bool  `json:"allowed"`
}

type servingService struct {
	Service string         `json:"service"`
	Host    string         `json:"host"`
	Routes  []servingRoute `json:"routes,omitempty"`
	Before  servingState   `json:"before"`
	After   servingState   `json:"after"`
}

type servingRoute struct {
	Gateway string `json:"gateway"`
	Model   string `json:"model"`
}

type servingState struct {
	State            string             `json:"state"`
	ImageDigest      string             `json:"image_digest,omitempty"`
	Revision         string             `json:"revision,omitempty"`
	Quantization     string             `json:"quantization,omitempty"`
	ContextTokens    *int64             `json:"context_tokens,omitempty"`
	Port             *int64             `json:"port,omitempty"`
	RestartPolicy    string             `json:"restart_policy,omitempty"`
	TemplateDefaults string             `json:"template_defaults,omitempty"`
	Memory           []servingMemoryUse `json:"memory,omitempty"`
}

type servingMemoryUse struct {
	Device string `json:"device"`
	Bytes  *int64 `json:"bytes"`
}

// ServingCheck is one declared-resource check: ok, blocked or unknown.
type ServingCheck struct {
	Name     string   `json:"name"`
	Status   string   `json:"status"`
	Services []string `json:"services,omitempty"`
	Reason   string   `json:"reason,omitempty"`
}

// ServingChange lists one service whose before and after differ.
type ServingChange struct {
	Service string   `json:"service"`
	Fields  []string `json:"fields"`
}

// ServingReport is the declared-serving view of a promotion plan.
type ServingReport struct {
	Declared   bool            `json:"declared"`
	Transition string          `json:"transition,omitempty"`
	Checks     []ServingCheck  `json:"checks"`
	Changes    []ServingChange `json:"changes"`
}

var servingCheckNames = []string{"device", "memory", "port", "route", "variant", "occupant", "interruption"}

// validateServing checks the shape and numeric bounds of the declared
// facts. Missing values stay missing; the checks report them as
// unknown rather than refusing the file.
func (s *Serving) validateServing() error {
	if s == nil {
		return nil
	}
	if s.Transition != "side-by-side" && s.Transition != "exclusive" {
		return errors.New("invalid serving transition. Use side-by-side or exclusive")
	}
	if len(s.Hosts) == 0 {
		return errors.New("invalid serving hosts. Name at least one host")
	}
	hosts := map[string]bool{}
	for i := range s.Hosts {
		h := &s.Hosts[i]
		if !safeName(h.Host) {
			return errors.New("invalid serving host. Use a label, not an address")
		}
		if hosts[h.Host] {
			return errors.New("duplicate serving host. Name each host once")
		}
		hosts[h.Host] = true
		devices := map[string]bool{}
		for j := range h.Devices {
			d := &h.Devices[j]
			if !safeName(d.Device) {
				return errors.New("invalid serving device. Use a label")
			}
			if devices[d.Device] {
				return errors.New("duplicate serving device. Name each device on a host once")
			}
			devices[d.Device] = true
			if d.MemoryBytes == nil || d.Allowed == nil {
				return errors.New("invalid serving device. memory_bytes and allowed are required")
			}
			if *d.MemoryBytes < 0 {
				return errors.New("invalid serving device. memory_bytes must not be negative")
			}
		}
	}
	if len(s.Services) == 0 {
		return errors.New("invalid serving services. Name at least one service")
	}
	services := map[string]bool{}
	for i := range s.Services {
		svc := &s.Services[i]
		if !safeName(svc.Service) {
			return errors.New("invalid serving service. Use a label")
		}
		if services[svc.Service] {
			return errors.New("duplicate serving service. Name each service once")
		}
		services[svc.Service] = true
		if !hosts[svc.Host] {
			return errors.New("unknown serving host. Declare the host before its services")
		}
		for _, r := range svc.Routes {
			if !safeName(r.Gateway) || !safeName(r.Model) {
				return errors.New("invalid serving route. Use gateway and model names")
			}
		}
		for _, st := range []servingState{svc.Before, svc.After} {
			if err := validateServingState(st); err != nil {
				return err
			}
		}
	}
	return nil
}

func validateServingState(st servingState) error {
	switch st.State {
	case "running", "stopped", "absent":
	default:
		return errors.New("invalid serving state. Use running, stopped or absent")
	}
	if st.ContextTokens != nil && *st.ContextTokens < 0 {
		return errors.New("invalid serving context_tokens. The count must not be negative")
	}
	if st.Port != nil && (*st.Port < 0 || *st.Port > math.MaxUint16) {
		return errors.New("invalid serving port. Use a port number from 0 to 65535")
	}
	seen := map[string]bool{}
	for _, m := range st.Memory {
		if !safeName(m.Device) {
			return errors.New("invalid serving memory device. Use a label")
		}
		if seen[m.Device] {
			return errors.New("duplicate serving memory device. Name each device once per state")
		}
		seen[m.Device] = true
		if m.Bytes == nil || *m.Bytes < 0 {
			return errors.New("invalid serving memory. bytes is required and must not be negative")
		}
	}
	return nil
}

type selectedRoute struct {
	gateway, model string
	variant        *aiprofiles.Variant
	profile        string
}

// CheckServing evaluates the declared serving facts against the
// decision's selected routes and the profile catalog. Every value is
// declared, not verified. A check that needs a value the declaration
// does not carry is unknown; unknown blocks the plan.
func CheckServing(facts Serving, bindings []binding, decision aidecisions.Decision, profiles []aiprofiles.Profile) ServingReport {
	report := ServingReport{Declared: true, Transition: facts.Transition, Checks: []ServingCheck{}, Changes: []ServingChange{}}
	for _, name := range servingCheckNames {
		report.Checks = append(report.Checks, ServingCheck{Name: name, Status: "ok"})
	}
	find := func(name string) *ServingCheck {
		for i := range report.Checks {
			if report.Checks[i].Name == name {
				return &report.Checks[i]
			}
		}
		return nil
	}
	hosts := map[string]*servingHost{}
	for i := range facts.Hosts {
		hosts[facts.Hosts[i].Host] = &facts.Hosts[i]
	}
	var selected []selectedRoute
	for _, choice := range decision.Choices {
		for _, sel := range append([]aidecisions.Selection{choice.Primary}, choice.Fallbacks...) {
			for _, r := range sel.Routes {
				selected = append(selected, selectedRoute{gateway: r.Gateway, model: r.Model, variant: sel.Variant, profile: sel.Profile})
			}
		}
	}
	selectedSet := map[[2]string]bool{}
	for _, r := range selected {
		selectedSet[[2]string{r.gateway, r.model}] = true
	}
	profileByID := map[string]*aiprofiles.Profile{}
	for i := range profiles {
		profileByID[profiles[i].ID] = &profiles[i]
	}
	changed := map[string]bool{}
	for _, svc := range facts.Services {
		if fields := servingStateDiff(svc.Before, svc.After); len(fields) > 0 {
			changed[svc.Service] = true
			report.Changes = append(report.Changes, ServingChange{Service: svc.Service, Fields: fields})
		}
	}
	// device: a service that runs after the change uses a device
	// that is not declared or not allowed.
	dev := find("device")
	for _, svc := range facts.Services {
		if svc.After.State != "running" {
			continue
		}
		for _, m := range svc.After.Memory {
			var d *servingDevice
			for i := range hosts[svc.Host].Devices {
				if hosts[svc.Host].Devices[i].Device == m.Device {
					d = &hosts[svc.Host].Devices[i]
				}
			}
			if d == nil || !*d.Allowed {
				dev.Status = "blocked"
				if !slices.Contains(dev.Services, svc.Service) {
					dev.Services = append(dev.Services, svc.Service)
				}
			}
		}
	}
	// memory: side-by-side sums each service at the larger of
	// before and after; exclusive checks each state separately.
	mem := find("memory")
	for _, host := range facts.Hosts {
		for _, d := range host.Devices {
			states := []string{"before", "after"}
			if facts.Transition == "side-by-side" {
				states = []string{"both"}
			}
			for _, side := range states {
				var total int64
				overflow := false
				for _, svc := range facts.Services {
					if svc.Host != host.Host {
						continue
					}
					state := svc.Before
					switch side {
					case "after":
						state = svc.After
					case "both":
						state = largerState(svc)
					}
					if state.State != "running" {
						continue
					}
					for _, m := range state.Memory {
						if m.Device != d.Device {
							continue
						}
						if total > math.MaxInt64-*m.Bytes {
							overflow = true
							break
						}
						total += *m.Bytes
					}
					if overflow {
						break
					}
				}
				if overflow {
					mem.Status = "blocked"
					mem.Reason = "memory sum overflows"
					continue
				}
				if total > *d.MemoryBytes {
					mem.Status = "blocked"
					if mem.Reason == "" {
						mem.Reason = "declared memory exceeds the device capacity"
					}
				}
			}
		}
	}
	// port: two services that run at the same time on one host
	// have the same port. A running service without a port is
	// unknown: the check needs the value.
	port := find("port")
	// Side-by-side runs old and new together, so every running
	// state of a service can clash with every running state of
	// another. Exclusive runs one phase at a time, so only the
	// after phase matters.
	runningStates := func(svc servingService) []servingState {
		if facts.Transition == "side-by-side" {
			var out []servingState
			for _, st := range []servingState{svc.Before, svc.After} {
				if st.State == "running" {
					out = append(out, st)
				}
			}
			return out
		}
		if svc.After.State == "running" {
			return []servingState{svc.After}
		}
		return nil
	}
	for _, svc := range facts.Services {
		for _, st := range runningStates(svc) {
			if st.Port == nil {
				port.Status = "unknown"
				port.Reason = "a running service declares no port"
			}
		}
	}
	for i := 0; i < len(facts.Services); i++ {
		for j := i + 1; j < len(facts.Services); j++ {
			a, b := facts.Services[i], facts.Services[j]
			if a.Host != b.Host {
				continue
			}
			clash := false
			for _, ast := range runningStates(a) {
				for _, bst := range runningStates(b) {
					if ast.Port != nil && bst.Port != nil && *ast.Port == *bst.Port {
						clash = true
					}
				}
			}
			if clash {
				port.Status = "blocked"
				for _, svc := range []string{a.Service, b.Service} {
					if !slices.Contains(port.Services, svc) {
						port.Services = append(port.Services, svc)
					}
				}
			}
		}
	}
	// route: a selected route whose profile declares locality
	// local has no service that runs after the change.
	route := find("route")
	for _, r := range selected {
		p := profileByID[r.profile]
		if p == nil {
			route.Status = "unknown"
			route.Reason = "a selected profile is not in the catalog"
			continue
		}
		if p.Declared == nil || p.Declared.Locality != "local" {
			continue
		}
		covered := false
		for _, svc := range facts.Services {
			if svc.After.State != "running" {
				continue
			}
			for _, sr := range svc.Routes {
				if sr.Gateway == r.gateway && sr.Model == r.model {
					covered = true
				}
			}
		}
		if !covered {
			route.Status = "blocked"
			if route.Reason == "" {
				route.Reason = "a local route has no service that runs after the change"
			}
		}
	}
	// variant: revision, quantization or context_tokens after the
	// change is not the value in the profile of that route.
	variant := find("variant")
	for _, svc := range facts.Services {
		for _, sr := range svc.Routes {
			if !selectedSet[[2]string{sr.Gateway, sr.Model}] {
				continue
			}
			var want *aiprofiles.Variant
			for _, r := range selected {
				if r.gateway == sr.Gateway && r.model == sr.Model && r.variant != nil {
					want = r.variant
					break
				}
			}
			if want == nil {
				for _, r := range selected {
					if r.gateway == sr.Gateway && r.model == sr.Model {
						if p := profileByID[r.profile]; p != nil {
							want = p.Variant
						}
						break
					}
				}
			}
			if want == nil || (want.Revision == "" && want.Quantization == "" && want.ContextTokens == nil) {
				if svc.After.Revision != "" || svc.After.Quantization != "" || svc.After.ContextTokens != nil {
					variant.Status = "unknown"
					variant.Reason = "no profile variant declares the expected revision, quantization or context_tokens"
				}
				continue
			}
			if want.Revision != "" && svc.After.Revision != want.Revision ||
				want.Quantization != "" && svc.After.Quantization != want.Quantization ||
				want.ContextTokens != nil && (svc.After.ContextTokens == nil || *svc.After.ContextTokens != *want.ContextTokens) {
				variant.Status = "blocked"
				if !slices.Contains(variant.Services, svc.Service) {
					variant.Services = append(variant.Services, svc.Service)
				}
				if variant.Reason == "" {
					variant.Reason = "after values do not match the profile of the route"
				}
			}
		}
	}
	// occupant: a service without a selected route changes.
	occupant := find("occupant")
	for _, svc := range facts.Services {
		if !changed[svc.Service] {
			continue
		}
		hasSelected := false
		for _, sr := range svc.Routes {
			if selectedSet[[2]string{sr.Gateway, sr.Model}] {
				hasSelected = true
			}
		}
		if !hasSelected {
			occupant.Status = "blocked"
			if !slices.Contains(occupant.Services, svc.Service) {
				occupant.Services = append(occupant.Services, svc.Service)
			}
			if occupant.Reason == "" {
				occupant.Reason = "a service without a selected route changes"
			}
		}
	}
	// interruption: exclusive, and a bound list whose first route
	// is interrupted has no later route that stays up.
	if facts.Transition == "exclusive" {
		interruption := find("interruption")
		for _, b := range bindings {
			if len(b.routes) < 2 {
				continue
			}
			if serviceRunningAfter(facts, b.Gateway, b.routes[0]) {
				continue
			}
			staysUp := false
			for _, later := range b.routes[1:] {
				if serviceRunningAfter(facts, b.Gateway, later) {
					staysUp = true
				}
			}
			if !staysUp {
				interruption.Status = "blocked"
				if !slices.Contains(interruption.Services, b.Task) {
					interruption.Services = append(interruption.Services, b.Task)
				}
				if interruption.Reason == "" {
					interruption.Reason = "the first route stops and no later route stays up"
				}
			}
		}
	}
	return report
}

// largerState returns a synthetic running state whose memory holds
// the per-device maximum of before and after.
func largerState(svc servingService) servingState {
	out := servingState{State: "running"}
	if svc.Before.State != "running" && svc.After.State != "running" {
		out.State = "stopped"
		return out
	}
	byDevice := map[string]int64{}
	order := []string{}
	for _, st := range []servingState{svc.Before, svc.After} {
		if st.State != "running" {
			continue
		}
		for _, m := range st.Memory {
			if _, ok := byDevice[m.Device]; !ok {
				order = append(order, m.Device)
			}
			if *m.Bytes > byDevice[m.Device] {
				byDevice[m.Device] = *m.Bytes
			}
		}
	}
	for _, d := range order {
		v := byDevice[d]
		out.Memory = append(out.Memory, servingMemoryUse{Device: d, Bytes: &v})
	}
	return out
}

func serviceRunningAfter(facts Serving, gateway, model string) bool {
	for _, svc := range facts.Services {
		if svc.After.State != "running" {
			continue
		}
		for _, r := range svc.Routes {
			if r.Gateway == gateway && r.Model == model {
				return true
			}
		}
	}
	return false
}

func servingStateDiff(a, b servingState) []string {
	var fields []string
	add := func(name string, differs bool) {
		if differs {
			fields = append(fields, name)
		}
	}
	add("state", a.State != b.State)
	add("image_digest", a.ImageDigest != b.ImageDigest)
	add("revision", a.Revision != b.Revision)
	add("quantization", a.Quantization != b.Quantization)
	add("context_tokens", !ptrEq(a.ContextTokens, b.ContextTokens))
	add("port", !ptrEq(a.Port, b.Port))
	add("restart_policy", a.RestartPolicy != b.RestartPolicy)
	add("template_defaults", a.TemplateDefaults != b.TemplateDefaults)
	add("memory", !slices.EqualFunc(a.Memory, b.Memory, func(x, y servingMemoryUse) bool {
		return x.Device == y.Device && ptrEq(x.Bytes, y.Bytes)
	}))
	return fields
}

func ptrEq(a, b *int64) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}
