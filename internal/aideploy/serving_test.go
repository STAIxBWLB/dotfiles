package aideploy

import (
	"testing"

	"github.com/STAIxBWLB/dotfiles/internal/aidecisions"
	"github.com/STAIxBWLB/dotfiles/internal/aiprofiles"
)

func ptr(v int64) *int64   { return &v }
func boolPtr(v bool) *bool { return &v }

func servingDecision() aidecisions.Decision {
	return aidecisions.Decision{Choices: []aidecisions.Choice{{
		Task: "coding",
		Primary: aidecisions.Selection{
			Profile: "local-profile",
			Variant: &aiprofiles.Variant{Revision: "r1", Quantization: "q4", ContextTokens: ptr(8192)},
			Routes:  []aidecisions.Route{{Gateway: "east", Model: "east/model"}},
		},
		Fallbacks: []aidecisions.Selection{{
			Profile: "fallback-profile",
			Routes:  []aidecisions.Route{{Gateway: "east", Model: "east/model-fallback"}},
		}},
	}}}
}

func servingProfiles() []aiprofiles.Profile {
	return []aiprofiles.Profile{
		{ID: "local-profile", Declared: &aiprofiles.Declared{Locality: "local"}, Variant: &aiprofiles.Variant{Revision: "r1", Quantization: "q4", ContextTokens: ptr(8192)}},
		{ID: "fallback-profile", Declared: &aiprofiles.Declared{Locality: "cloud"}},
	}
}

func servingBase() Serving {
	return Serving{
		Transition: "side-by-side",
		Hosts: []servingHost{{Host: "host-a", Devices: []servingDevice{
			{Device: "gpu0", MemoryBytes: ptr(100), Allowed: boolPtr(true)},
		}}},
		Services: []servingService{{
			Service: "svc-a", Host: "host-a",
			Routes: []servingRoute{{Gateway: "east", Model: "east/model"}},
			Before: servingState{State: "running", Revision: "r1", Quantization: "q4", ContextTokens: ptr(8192), Port: ptr(8000), Memory: []servingMemoryUse{{Device: "gpu0", Bytes: ptr(50)}}},
			After:  servingState{State: "running", Revision: "r1", Quantization: "q4", ContextTokens: ptr(8192), Port: ptr(8000), Memory: []servingMemoryUse{{Device: "gpu0", Bytes: ptr(50)}}},
		}},
	}
}

func servingBindings() []binding {
	return []binding{{Task: "coding", Gateway: "east", routes: []string{"east/model", "east/model-fallback"}}}
}

func checkByName(t *testing.T, r ServingReport, name string) ServingCheck {
	t.Helper()
	for _, c := range r.Checks {
		if c.Name == name {
			return c
		}
	}
	t.Fatalf("no %s check in %+v", name, r.Checks)
	return ServingCheck{}
}

func TestCheckServingCleanSideBySide(t *testing.T) {
	r := CheckServing(servingBase(), servingBindings(), servingDecision(), servingProfiles())
	if !r.Declared || r.Transition != "side-by-side" || len(r.Changes) != 0 {
		t.Fatalf("report: %+v", r)
	}
	for _, c := range r.Checks {
		if c.Status != "ok" {
			t.Fatalf("check %s = %s (%s)", c.Name, c.Status, c.Reason)
		}
	}
}

func TestCheckServingChangeListed(t *testing.T) {
	f := servingBase()
	f.Services[0].After.Memory = []servingMemoryUse{{Device: "gpu0", Bytes: ptr(60)}}
	r := CheckServing(f, servingBindings(), servingDecision(), servingProfiles())
	if len(r.Changes) != 1 || r.Changes[0].Service != "svc-a" || len(r.Changes[0].Fields) != 1 || r.Changes[0].Fields[0] != "memory" {
		t.Fatalf("changes: %+v", r.Changes)
	}
}

func TestCheckServingDevice(t *testing.T) {
	f := servingBase()
	f.Hosts[0].Devices[0].Allowed = boolPtr(false)
	if c := checkByName(t, CheckServing(f, servingBindings(), servingDecision(), servingProfiles()), "device"); c.Status != "blocked" {
		t.Fatalf("disabled device: %+v", c)
	}
	f = servingBase()
	f.Services[0].After.Memory = []servingMemoryUse{{Device: "gpu9", Bytes: ptr(10)}}
	if c := checkByName(t, CheckServing(f, servingBindings(), servingDecision(), servingProfiles()), "device"); c.Status != "blocked" {
		t.Fatalf("undeclared device: %+v", c)
	}
}

func TestCheckServingMemorySideBySideUsesLarger(t *testing.T) {
	f := servingBase()
	f.Services[0].Before.Memory = []servingMemoryUse{{Device: "gpu0", Bytes: ptr(60)}}
	f.Services[0].After.Memory = []servingMemoryUse{{Device: "gpu0", Bytes: ptr(50)}}
	// 60 alone fits; two such services sum at the larger, 120 > 100.
	f.Services = append(f.Services, servingService{
		Service: "svc-b", Host: "host-a",
		Routes: []servingRoute{{Gateway: "east", Model: "east/model-fallback"}},
		Before: servingState{State: "running", Port: ptr(8001), Memory: []servingMemoryUse{{Device: "gpu0", Bytes: ptr(60)}}},
		After:  servingState{State: "running", Port: ptr(8001), Memory: []servingMemoryUse{{Device: "gpu0", Bytes: ptr(40)}}},
	})
	if c := checkByName(t, CheckServing(f, servingBindings(), servingDecision(), servingProfiles()), "memory"); c.Status != "blocked" {
		t.Fatalf("side-by-side memory: %+v", c)
	}
}

func TestCheckServingMemoryExclusiveSeparatePhases(t *testing.T) {
	f := servingBase()
	f.Transition = "exclusive"
	f.Services[0].Before.Memory = []servingMemoryUse{{Device: "gpu0", Bytes: ptr(60)}}
	f.Services[0].After.Memory = []servingMemoryUse{{Device: "gpu0", Bytes: ptr(50)}}
	f.Services = append(f.Services, servingService{
		Service: "svc-b", Host: "host-a",
		Routes: []servingRoute{{Gateway: "east", Model: "east/model-fallback"}},
		Before: servingState{State: "running", Port: ptr(8001), Memory: []servingMemoryUse{{Device: "gpu0", Bytes: ptr(40)}}},
		After:  servingState{State: "running", Port: ptr(8001), Memory: []servingMemoryUse{{Device: "gpu0", Bytes: ptr(50)}}},
	})
	if c := checkByName(t, CheckServing(f, servingBindings(), servingDecision(), servingProfiles()), "memory"); c.Status != "ok" {
		t.Fatalf("exclusive memory: %+v", c)
	}
}

func TestCheckServingMemoryOverflow(t *testing.T) {
	f := servingBase()
	f.Services[0].After.Memory = []servingMemoryUse{{Device: "gpu0", Bytes: ptr(1 << 62)}}
	if c := checkByName(t, CheckServing(f, servingBindings(), servingDecision(), servingProfiles()), "memory"); c.Status != "blocked" {
		t.Fatalf("overflow: %+v", c)
	}
}

func TestCheckServingPort(t *testing.T) {
	f := servingBase()
	f.Services = append(f.Services, servingService{
		Service: "svc-b", Host: "host-a",
		Routes: []servingRoute{{Gateway: "east", Model: "east/model-fallback"}},
		Before: servingState{State: "running", Port: ptr(8000)},
		After:  servingState{State: "running", Port: ptr(8000)},
	})
	if c := checkByName(t, CheckServing(f, servingBindings(), servingDecision(), servingProfiles()), "port"); c.Status != "blocked" {
		t.Fatalf("port clash: %+v", c)
	}
	// Exclusive: svc-b stops first, so its before port does not clash.
	f.Transition = "exclusive"
	f.Services[1].After = servingState{State: "stopped"}
	if c := checkByName(t, CheckServing(f, servingBindings(), servingDecision(), servingProfiles()), "port"); c.Status != "ok" {
		t.Fatalf("exclusive port: %+v", c)
	}
	// A running service without a port is unknown.
	f.Services[1].After = servingState{State: "running"}
	if c := checkByName(t, CheckServing(f, servingBindings(), servingDecision(), servingProfiles()), "port"); c.Status != "unknown" {
		t.Fatalf("missing port: %+v", c)
	}
}

func TestCheckServingRouteLocalCoverage(t *testing.T) {
	f := servingBase()
	f.Services[0].Routes = nil
	if c := checkByName(t, CheckServing(f, servingBindings(), servingDecision(), servingProfiles()), "route"); c.Status != "blocked" {
		t.Fatalf("uncovered local route: %+v", c)
	}
}

func TestCheckServingVariantMismatch(t *testing.T) {
	f := servingBase()
	f.Services[0].After.Revision = "r2"
	if c := checkByName(t, CheckServing(f, servingBindings(), servingDecision(), servingProfiles()), "variant"); c.Status != "blocked" {
		t.Fatalf("variant: %+v", c)
	}
}

func TestCheckServingOccupant(t *testing.T) {
	f := servingBase()
	f.Services = append(f.Services, servingService{
		Service: "shared", Host: "host-a",
		Before: servingState{State: "running", Port: ptr(9000)},
		After:  servingState{State: "running", Port: ptr(9001)},
	})
	if c := checkByName(t, CheckServing(f, servingBindings(), servingDecision(), servingProfiles()), "occupant"); c.Status != "blocked" {
		t.Fatalf("occupant: %+v", c)
	}
}

func TestCheckServingInterruption(t *testing.T) {
	// Exclusive: first route's service stops, fallback stays up.
	f := servingBase()
	f.Transition = "exclusive"
	f.Services[0].After.State = "stopped"
	f.Services = append(f.Services, servingService{
		Service: "svc-fb", Host: "host-a",
		Routes: []servingRoute{{Gateway: "east", Model: "east/model-fallback"}},
		Before: servingState{State: "stopped"},
		After:  servingState{State: "running", Port: ptr(8001)},
	})
	if c := checkByName(t, CheckServing(f, servingBindings(), servingDecision(), servingProfiles()), "interruption"); c.Status != "ok" {
		t.Fatalf("fallback stays up: %+v", c)
	}
	// No fallback service runs after: blocked.
	f.Services[1].After.State = "stopped"
	if c := checkByName(t, CheckServing(f, servingBindings(), servingDecision(), servingProfiles()), "interruption"); c.Status != "blocked" {
		t.Fatalf("all routes down: %+v", c)
	}
	// Side-by-side never interrupts.
	f.Transition = "side-by-side"
	if c := checkByName(t, CheckServing(f, servingBindings(), servingDecision(), servingProfiles()), "interruption"); c.Status != "ok" {
		t.Fatalf("side-by-side: %+v", c)
	}
}

func TestValidateServingRejectsBadShapes(t *testing.T) {
	for _, mutate := range []func(*Serving){
		func(s *Serving) { s.Transition = "rolling" },
		func(s *Serving) { s.Hosts[0].Devices[0].MemoryBytes = nil },
		func(s *Serving) { s.Services[0].Host = "host-x" },
		func(s *Serving) { s.Services[0].Before.State = "paused" },
		func(s *Serving) { s.Services[0].After.Port = ptr(70000) },
		func(s *Serving) { s.Hosts[0].Host = "10.0.0.1" },
	} {
		f := servingBase()
		mutate(&f)
		if err := f.validateServing(); err == nil {
			t.Fatalf("accepted bad shape: %+v", f)
		}
	}
	clean := servingBase()
	if err := clean.validateServing(); err != nil {
		t.Fatalf("clean shape rejected: %v", err)
	}
}
