package aideploy

import (
	"errors"
	"math"
	"net"
	"slices"
	"strings"

	"github.com/STAIxBWLB/dotfiles/internal/aidecisions"
	"github.com/STAIxBWLB/dotfiles/internal/aiprofiles"
	"github.com/STAIxBWLB/dotfiles/internal/config"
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
	Declared     bool            `json:"declared"`
	Verification string          `json:"verification"`
	Transition   string          `json:"transition,omitempty"`
	Checks       []ServingCheck  `json:"checks"`
	Changes      []ServingChange `json:"changes"`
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
		if !aiprofiles.ValidID(h.Host) || isAddress(h.Host) {
			return errors.New("invalid serving host. Use a label, not an address")
		}
		if err := aiprofiles.CheckText("serving host", h.Host); err != nil {
			return err
		}
		if hosts[h.Host] {
			return errors.New("duplicate serving host. Name each host once")
		}
		hosts[h.Host] = true
		devices := map[string]bool{}
		for j := range h.Devices {
			d := &h.Devices[j]
			if !aiprofiles.ValidID(d.Device) {
				return errors.New("invalid serving device. Use a label")
			}
			if err := aiprofiles.CheckText("serving device", d.Device); err != nil {
				return err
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
		if !aiprofiles.ValidID(svc.Service) {
			return errors.New("invalid serving service. Use a label")
		}
		if err := aiprofiles.CheckText("serving service", svc.Service); err != nil {
			return err
		}
		if services[svc.Service] {
			return errors.New("duplicate serving service. Name each service once")
		}
		services[svc.Service] = true
		if !hosts[svc.Host] {
			return errors.New("unknown serving host. Declare the host before its services")
		}
		for _, r := range svc.Routes {
			if !config.ValidGatewayName(r.Gateway) || !safeName(r.Gateway) || !safeName(r.Model) {
				return errors.New("invalid serving route. Use gateway and model names")
			}
			if err := aiprofiles.CheckText("serving route", r.Gateway); err != nil {
				return err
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

func isAddress(s string) bool {
	if net.ParseIP(s) != nil {
		return true
	}
	parts := strings.Split(s, ".")
	if len(parts) != 4 {
		return false
	}
	for _, p := range parts {
		if p == "" || len(p) > 3 {
			return false
		}
		n := 0
		for _, r := range p {
			if r < '0' || r > '9' {
				return false
			}
			n = n*10 + int(r-'0')
		}
		if n > 255 {
			return false
		}
	}
	return true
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
	for _, field := range []struct{ name, value string }{
		{"image_digest", st.ImageDigest}, {"revision", st.Revision},
		{"quantization", st.Quantization}, {"restart_policy", st.RestartPolicy},
		{"template_defaults", st.TemplateDefaults},
	} {
		if err := aiprofiles.CheckText(field.name, field.value); err != nil {
			return err
		}
	}
	seen := map[string]bool{}
	for _, m := range st.Memory {
		if !aiprofiles.ValidID(m.Device) {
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
	report := ServingReport{Declared: true, Verification: "declared, not verified", Transition: facts.Transition, Checks: []ServingCheck{}, Changes: []ServingChange{}}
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
				if dev.Reason == "" {
					if d == nil {
						dev.Reason = "a running service uses a device that is not declared on its host. Declare the device or remove the allocation"
					} else {
						dev.Reason = "a running service uses a device that is not allowed. Set allowed to true for the device or remove the allocation"
					}
				}
			}
		}
	}
	// memory: side-by-side sums each service at the larger of
	// before and after; exclusive checks each state separately.
	// A device omitted from a supplied allocation list counts as
	// unused; a running state with no allocation list at all is
	// unknown, since the check cannot tell whether it allocates.
	mem := find("memory")
	for _, host := range facts.Hosts {
		for _, d := range host.Devices {
			states := []string{"before", "after"}
			if facts.Transition == "side-by-side" {
				states = []string{"both"}
			}
			for _, side := range states {
				var total int64
				overflow, missing := false, false
				for _, svc := range facts.Services {
					if svc.Host != host.Host {
						continue
					}
					if side == "both" {
						// Completeness is checked on each
						// running state before the maxima
						// hide an omitted allocation.
						for _, st := range []servingState{svc.Before, svc.After} {
							if st.State == "running" && len(st.Memory) == 0 {
								missing = true
							}
						}
						state := largerState(svc)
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
						continue
					}
					state := svc.Before
					if side == "after" {
						state = svc.After
					}
					if state.State != "running" {
						continue
					}
					if len(state.Memory) == 0 {
						missing = true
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
					continue
				}
				if missing && mem.Status != "blocked" {
					mem.Status = "unknown"
					if mem.Reason == "" {
						mem.Reason = "a running service declares no memory allocations"
					}
				}
			}
		}
	}
	// A running state that allocates on a device the host does not
	// declare has no capacity to compare against: unknown, and the
	// allocation itself is blocked by the device check.
	for _, svc := range facts.Services {
		for _, st := range []servingState{svc.Before, svc.After} {
			if st.State != "running" {
				continue
			}
			for _, m := range st.Memory {
				declared := false
				for _, d := range hosts[svc.Host].Devices {
					if d.Device == m.Device {
						declared = true
					}
				}
				if !declared && mem.Status != "blocked" {
					mem.Status = "unknown"
					if mem.Reason == "" {
						mem.Reason = "a running service allocates on a device that is not declared on its host"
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
	// another. Exclusive runs one phase at a time, so the before
	// and after groups are checked independently.
	running := func(svc servingService, phase int) (servingState, bool) {
		st := svc.Before
		if phase == 1 {
			st = svc.After
		}
		return st, st.State == "running"
	}
	for _, svc := range facts.Services {
		for phase := 0; phase < 2; phase++ {
			st, ok := running(svc, phase)
			if !ok || st.Port != nil {
				continue
			}
			if port.Status != "blocked" {
				port.Status = "unknown"
				port.Reason = "a running service declares no port. Set port for each running service"
			}
		}
	}
	for _, pair := range [][2]int{{0, 1}, {0, 0}, {1, 1}} {
		// Side-by-side clashes across phases; exclusive only
		// within a phase.
		if facts.Transition == "exclusive" && pair[0] != pair[1] {
			continue
		}
		for i := 0; i < len(facts.Services); i++ {
			for j := i + 1; j < len(facts.Services); j++ {
				a, b := facts.Services[i], facts.Services[j]
				if a.Host != b.Host {
					continue
				}
				ast, aok := running(a, pair[0])
				bst, bok := running(b, pair[1])
				if aok && bok && ast.Port != nil && bst.Port != nil && *ast.Port == *bst.Port {
					port.Status = "blocked"
					port.Reason = "two services that run at the same time on one host declare the same port. Give each service its own port"
					for _, svc := range []string{a.Service, b.Service} {
						if !slices.Contains(port.Services, svc) {
							port.Services = append(port.Services, svc)
						}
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
	// variant: revision, quantization or context_tokens of a service
	// that answers a selected route after the change is not the value
	// in any selected profile of that route. Every selected profile's
	// constraints are checked; a missing value on either side is
	// unknown, a supplied unequal value is blocked.
	variant := find("variant")
	for _, svc := range facts.Services {
		if svc.After.State != "running" {
			continue
		}
		for _, sr := range svc.Routes {
			if !selectedSet[[2]string{sr.Gateway, sr.Model}] {
				continue
			}
			var wants []*aiprofiles.Variant
			seenVariant := map[*aiprofiles.Variant]bool{}
			for _, r := range selected {
				if r.gateway != sr.Gateway || r.model != sr.Model {
					continue
				}
				v := r.variant
				if v == nil {
					if p := profileByID[r.profile]; p != nil {
						v = p.Variant
					}
				}
				if v != nil && !seenVariant[v] {
					seenVariant[v] = true
					wants = append(wants, v)
				}
			}
			// A variant with no revision, quantization or
			// context_tokens declares nothing comparable.
			wants = slices.DeleteFunc(wants, func(w *aiprofiles.Variant) bool {
				return w.Revision == "" && w.Quantization == "" && w.ContextTokens == nil
			})
			if len(wants) == 0 {
				if variant.Status != "blocked" {
					variant.Status = "unknown"
					variant.Reason = "no selected profile declares a variant for the route"
				}
				continue
			}
			// A service matches a profile when every value that
			// profile declares agrees with the service's supplied
			// value and none is missing.
			matches := func(st servingState, w *aiprofiles.Variant) (bool, bool) {
				missing := false
				if w.Revision != "" {
					if st.Revision == "" {
						missing = true
					} else if st.Revision != w.Revision {
						return false, false
					}
				}
				if w.Quantization != "" {
					if st.Quantization == "" {
						missing = true
					} else if st.Quantization != w.Quantization {
						return false, false
					}
				}
				if w.ContextTokens != nil {
					if st.ContextTokens == nil {
						missing = true
					} else if *st.ContextTokens != *w.ContextTokens {
						return false, false
					}
				}
				return !missing, missing
			}
			matched, missingOnly := false, false
			for _, w := range wants {
				if ok, missing := matches(svc.After, w); ok {
					matched = true
				} else if missing {
					missingOnly = true
				}
			}
			switch {
			case matched:
			case missingOnly && variant.Status != "blocked":
				variant.Status = "unknown"
				variant.Reason = "a running service omits revision, quantization or context_tokens needed for the profile of the route"
			default:
				variant.Status = "blocked"
				if !slices.Contains(variant.Services, svc.Service) {
					variant.Services = append(variant.Services, svc.Service)
				}
				variant.Reason = "after values do not match the profile of the route. Set revision, quantization and context_tokens to the profile variant"
			}
		}
	}
	// Every selected profile of a route needs a service that
	// runs after the change and matches its variant.
	for _, r := range selected {
		want := r.variant
		if want == nil {
			if profile := profileByID[r.profile]; profile != nil {
				want = profile.Variant
			}
		}
		if want == nil {
			continue
		}
		if want.Revision == "" && want.Quantization == "" && want.ContextTokens == nil {
			continue
		}
		covered := false
		for _, svc := range facts.Services {
			if svc.After.State != "running" {
				continue
			}
			for _, sr := range svc.Routes {
				if sr.Gateway == r.gateway && sr.Model == r.model {
					if ok, _ := matchesVariant(svc.After, want); ok {
						covered = true
					}
				}
			}
		}
		if !covered && variant.Status != "blocked" {
			variant.Status = "unknown"
			variant.Reason = "no running service matches the variant of a selected profile"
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
	// stops has no later route that stays up across the change. A
	// provider counts as staying up only when it runs before and
	// after; one starting from stopped does not cover the gap.
	if facts.Transition == "exclusive" {
		interruption := find("interruption")
		for _, b := range bindings {
			if len(b.routes) == 0 {
				continue
			}
			// One service must run before and after, answering
			// the first route or a later one: two replicas
			// covering different phases leave a gap.
			staysUp := false
			for _, svc := range facts.Services {
				if svc.Before.State != "running" || svc.After.State != "running" {
					continue
				}
				for _, r := range svc.Routes {
					if r.Gateway != b.Gateway {
						continue
					}
					for _, route := range b.routes {
						if r.Model == route {
							staysUp = true
						}
					}
				}
			}
			if !staysUp {
				interruption.Status = "blocked"
				if !slices.Contains(interruption.Services, b.Task) {
					interruption.Services = append(interruption.Services, b.Task)
				}
				if interruption.Reason == "" {
					interruption.Reason = "the first route is interrupted and no later route stays up across the change. Keep a later route running before and after, or use side-by-side"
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
				byDevice[m.Device] = *m.Bytes
				continue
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

// matchesVariant reports whether st agrees with every value w
// declares, and whether any declared value is missing on st.
func matchesVariant(st servingState, w *aiprofiles.Variant) (bool, bool) {
	missing := false
	if w.Revision != "" {
		if st.Revision == "" {
			missing = true
		} else if st.Revision != w.Revision {
			return false, false
		}
	}
	if w.Quantization != "" {
		if st.Quantization == "" {
			missing = true
		} else if st.Quantization != w.Quantization {
			return false, false
		}
	}
	if w.ContextTokens != nil {
		if st.ContextTokens == nil {
			missing = true
		} else if *st.ContextTokens != *w.ContextTokens {
			return false, false
		}
	}
	return !missing, missing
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
