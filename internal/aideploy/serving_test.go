package aideploy

import (
	"math"
	"path/filepath"
	"strings"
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
	// Two individually valid allocations whose sum exceeds MaxInt64
	// on a MaxInt64 device: only the overflow guard blocks this.
	f := servingBase()
	f.Hosts[0].Devices[0].MemoryBytes = ptr(math.MaxInt64)
	f.Services[0].After.Memory = []servingMemoryUse{{Device: "gpu0", Bytes: ptr(1 << 62)}}
	f.Services = append(f.Services, servingService{
		Service: "svc-b", Host: "host-a",
		Routes: []servingRoute{{Gateway: "east", Model: "east/model-fallback"}},
		Before: servingState{State: "running", Port: ptr(8001), Memory: []servingMemoryUse{{Device: "gpu0", Bytes: ptr(1 << 62)}}},
		After:  servingState{State: "running", Port: ptr(8001), Memory: []servingMemoryUse{{Device: "gpu0", Bytes: ptr(1 << 62)}}},
	})
	c := checkByName(t, CheckServing(f, servingBindings(), servingDecision(), servingProfiles()), "memory")
	if c.Status != "blocked" || c.Reason != "memory sum overflows. Reduce the declared memory allocations and rerun the dry run" {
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
	// Exclusive: svc-b stops, so its port does not clash
	// with svc-a's after state; its before port differs.
	f.Transition = "exclusive"
	f.Services[1].Before = servingState{State: "running", Port: ptr(8001)}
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
	// Each row gives the result for the primary with each possible fallback.
	// Separate stopped and absent starts exercise both forms of no prior service.
	later := []string{"none", "undeclared", "unchanged", "changed", "stopped", "absent"}
	for _, tc := range []struct {
		first   string
		blocked []bool
	}{
		{"undeclared", nil},
		{"unchanged", nil},
		{"changed", []bool{true, false, false, true, true, true}},
		{"stopped", nil},
		{"absent", nil},
	} {
		for i, fallback := range later {
			for _, transition := range []string{"exclusive", "side-by-side"} {
				t.Run(transition+"/"+tc.first+"/"+fallback, func(t *testing.T) {
					f := servingBase()
					f.Transition = transition
					base := f.Services[0]
					f.Services = nil
					bindings := servingBindings()
					if fallback == "none" {
						bindings[0].routes = bindings[0].routes[:1]
					}
					for n, model := range bindings[0].routes {
						svc := base
						svc.Service = []string{"primary", "later"}[n]
						svc.Routes = []servingRoute{{Gateway: "east", Model: model}}
						svc.Before.Port, svc.After.Port = ptr(8000+int64(n)), ptr(8000+int64(n))
						state := [2]string{tc.first, fallback}[n]
						switch state {
						case "undeclared":
							continue
						case "changed":
							svc.Before.Revision = "old"
						case "stopped", "absent":
							svc.Before = servingState{State: state}
						}
						f.Services = append(f.Services, svc)
					}
					if len(f.Services) == 0 {
						// A service on another gateway cannot determine this route's state.
						base.Routes[0].Gateway = "west"
						base.Before.Revision = "old"
						f.Services = append(f.Services, base)
					}
					want := "ok"
					if transition == "exclusive" && tc.blocked != nil && tc.blocked[i] {
						want = "blocked"
					}
					r := CheckServing(f, bindings, servingDecision(), servingProfiles())
					if c := checkByName(t, r, "interruption"); c.Status != want {
						t.Fatalf("want %s, got %+v", want, c)
					}
					if tc.first == "undeclared" && checkByName(t, r, "route").Status != "blocked" {
						t.Fatal("unserved local route passed")
					}
				})
			}
		}
	}
}

func TestCheckServingInterruptionReplicas(t *testing.T) {
	f := servingBase()
	f.Transition = "exclusive"
	second := f.Services[0]
	second.Service = "second"
	second.Before.Port, second.After.Port = ptr(8001), ptr(8001)
	f.Services[0].After.State = "stopped"
	f.Services = append(f.Services, second)
	b := servingBindings()
	b[0].routes = b[0].routes[:1]
	for range 2 {
		if c := checkByName(t, CheckServing(f, b, servingDecision(), servingProfiles()), "interruption"); c.Status != "ok" {
			t.Fatal(c)
		}
		f.Services[0], f.Services[1] = f.Services[1], f.Services[0]
	}
}

func TestCheckServingMemoryZeroThenPositive(t *testing.T) {
	f := servingBase()
	f.Services[0].Before.Memory = []servingMemoryUse{{Device: "gpu0", Bytes: ptr(0)}}
	f.Services[0].After.Memory = []servingMemoryUse{{Device: "gpu0", Bytes: ptr(60)}}
	if c := checkByName(t, CheckServing(f, servingBindings(), servingDecision(), servingProfiles()), "memory"); c.Status != "ok" {
		t.Fatalf("zero then positive: %+v", c)
	}
}

func TestCheckServingMemoryMissingIsUnknown(t *testing.T) {
	f := servingBase()
	f.Services[0].Before.Memory = nil
	f.Services[0].After.Memory = nil
	if c := checkByName(t, CheckServing(f, servingBindings(), servingDecision(), servingProfiles()), "memory"); c.Status != "unknown" {
		t.Fatalf("missing memory: %+v", c)
	}
	// Explicit zero is not missing.
	f.Services[0].Before.Memory = []servingMemoryUse{{Device: "gpu0", Bytes: ptr(0)}}
	f.Services[0].After.Memory = []servingMemoryUse{{Device: "gpu0", Bytes: ptr(0)}}
	if c := checkByName(t, CheckServing(f, servingBindings(), servingDecision(), servingProfiles()), "memory"); c.Status != "ok" {
		t.Fatalf("explicit zero: %+v", c)
	}
}

func TestCheckServingMemoryExclusiveMissingBefore(t *testing.T) {
	f := servingBase()
	f.Transition = "exclusive"
	f.Services[0].Before.Memory = nil
	if c := checkByName(t, CheckServing(f, servingBindings(), servingDecision(), servingProfiles()), "memory"); c.Status != "unknown" {
		t.Fatalf("exclusive missing before: %+v", c)
	}
}

func TestCheckServingVariantAllSelectedProfiles(t *testing.T) {
	d := servingDecision()
	d.Choices[0].Fallbacks[0].Variant = &aiprofiles.Variant{Revision: "r2", Quantization: "q4", ContextTokens: ptr(8192)}
	d.Choices[0].Fallbacks[0].Routes = []aidecisions.Route{{Gateway: "east", Model: "east/model"}}
	f := servingBase()
	f.Services[0].Routes = []servingRoute{{Gateway: "east", Model: "east/model"}}
	f.Services = append(f.Services, servingService{
		Service: "svc-fb", Host: "host-a",
		Routes: []servingRoute{{Gateway: "east", Model: "east/model"}},
		Before: servingState{State: "running", Revision: "r2", Quantization: "q4", ContextTokens: ptr(8192), Port: ptr(8001)},
		After:  servingState{State: "running", Revision: "r2", Quantization: "q4", ContextTokens: ptr(8192), Port: ptr(8001)},
	})
	if c := checkByName(t, CheckServing(f, servingBindings(), d, servingProfiles()), "variant"); c.Status != "ok" {
		t.Fatalf("two variants on one route: %+v", c)
	}
	f.Services[1].After.Revision = "r9"
	if c := checkByName(t, CheckServing(f, servingBindings(), d, servingProfiles()), "variant"); c.Status != "blocked" {
		t.Fatalf("conflicting variant: %+v", c)
	}
}

func TestCheckServingVariantRetiredReplica(t *testing.T) {
	f := servingBase()
	f.Services = append(f.Services, servingService{
		Service: "svc-new", Host: "host-a",
		Routes: []servingRoute{{Gateway: "east", Model: "east/model"}},
		Before: servingState{State: "absent"},
		After:  servingState{State: "running", Revision: "r1", Quantization: "q4", ContextTokens: ptr(8192), Port: ptr(8001)},
	})
	f.Services[0].After = servingState{State: "absent"}
	if c := checkByName(t, CheckServing(f, servingBindings(), servingDecision(), servingProfiles()), "variant"); c.Status != "ok" {
		t.Fatalf("retired replica: %+v", c)
	}
}

func TestCheckServingVariantMissingIsUnknown(t *testing.T) {
	f := servingBase()
	f.Services[0].After.ContextTokens = nil
	if c := checkByName(t, CheckServing(f, servingBindings(), servingDecision(), servingProfiles()), "variant"); c.Status != "unknown" {
		t.Fatalf("missing context: %+v", c)
	}
}

func TestCheckServingDeviceExclusive(t *testing.T) {
	f := servingBase()
	f.Transition = "exclusive"
	f.Hosts[0].Devices[0].Allowed = boolPtr(false)
	if c := checkByName(t, CheckServing(f, servingBindings(), servingDecision(), servingProfiles()), "device"); c.Status != "blocked" {
		t.Fatalf("exclusive disabled: %+v", c)
	}
}

func TestCheckServingRouteExclusive(t *testing.T) {
	f := servingBase()
	f.Transition = "exclusive"
	f.Services[0].Routes = nil
	if c := checkByName(t, CheckServing(f, servingBindings(), servingDecision(), servingProfiles()), "route"); c.Status != "blocked" {
		t.Fatalf("exclusive uncovered: %+v", c)
	}
}

func TestCheckServingVariantExclusive(t *testing.T) {
	f := servingBase()
	f.Transition = "exclusive"
	f.Services[0].After.Revision = "r2"
	if c := checkByName(t, CheckServing(f, servingBindings(), servingDecision(), servingProfiles()), "variant"); c.Status != "blocked" {
		t.Fatalf("exclusive variant: %+v", c)
	}
}

func TestCheckServingOccupantExclusive(t *testing.T) {
	f := servingBase()
	f.Transition = "exclusive"
	f.Services = append(f.Services, servingService{
		Service: "shared", Host: "host-a",
		Before: servingState{State: "running", Port: ptr(9000)},
		After:  servingState{State: "running", Port: ptr(9001)},
	})
	if c := checkByName(t, CheckServing(f, servingBindings(), servingDecision(), servingProfiles()), "occupant"); c.Status != "blocked" {
		t.Fatalf("exclusive occupant: %+v", c)
	}
}

func TestValidateServingDevicesPresence(t *testing.T) {
	for _, tc := range []struct {
		name, field string
		valid       bool
	}{
		{"missing", "", false},
		{"null", `,"devices":null`, false},
		{"empty", `,"devices":[]`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			writeAgentConfig(t, home, "deployment.json", `{
				"schema":"dot.ai.deployment/v1","scope":"example",
				"bindings":[{"task":"coding","gateway":"east","clients":["pi"]}],
				"serving":{"transition":"exclusive","hosts":[{"host":"host-a"`+tc.field+`}],
					"services":[{"service":"cpu","host":"host-a","before":{"state":"stopped"},"after":{"state":"stopped"}}]}
			}`)
			d, err := readDeployment(filepath.Join(home, "deployment.json"))
			if err != nil || d.Serving == nil {
				t.Fatalf("decode: %v", err)
			}
			err = d.Serving.validateServing()
			if (err == nil) != tc.valid || err != nil && !strings.Contains(err.Error(), "devices") {
				t.Fatalf("devices validation: %v", err)
			}
			before := digest(d.Serving)
			CheckServing(*d.Serving, servingBindings(), servingDecision(), servingProfiles())
			if digest(d.Serving) != before {
				t.Fatal("CheckServing modified the declared hosts")
			}
		})
	}
}

func TestValidateServingRejectsBadShapes(t *testing.T) {
	for _, mutate := range []func(*Serving){
		func(s *Serving) { s.Transition = "rolling" },
		func(s *Serving) { s.Hosts[0].Devices[0].MemoryBytes = nil },
		func(s *Serving) { s.Services[0].Host = "host-x" },
		func(s *Serving) { s.Services[0].Before.State = "paused" },
		func(s *Serving) { s.Services[0].After.Port = ptr(70000) },
		func(s *Serving) { s.Hosts[0].Host = "10.0.0.1"; s.Services[0].Host = "10.0.0.1" },
		func(s *Serving) { s.Services[0].Service = "worker /srv/models/worker" },
		func(s *Serving) { s.Services[0].Before.Revision = "https://user:secret@example.invalid/v1?token=x" },
		func(s *Serving) { s.Services[0].After.TemplateDefaults = "sk-abcdefghijklmnopqrstuvwx" },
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

func TestCheckServingInterruptionNeedsSameService(t *testing.T) {
	// Exclusive: the old replica answers the primary before, a
	// different replica answers it after. No one service spans
	// the change, so the primary is interrupted.
	f := servingBase()
	f.Transition = "exclusive"
	f.Services[0].After = servingState{State: "absent"}
	f.Services = append(f.Services, servingService{
		Service: "svc-new", Host: "host-a",
		Routes: []servingRoute{{Gateway: "east", Model: "east/model"}},
		Before: servingState{State: "absent"},
		After:  servingState{State: "running", Revision: "r1", Quantization: "q4", ContextTokens: ptr(8192), Port: ptr(8000)},
	})
	bindings := servingBindings()
	bindings[0].routes = bindings[0].routes[:1]
	if c := checkByName(t, CheckServing(f, bindings, servingDecision(), servingProfiles()), "interruption"); c.Status != "blocked" {
		t.Fatalf("different replicas: %+v", c)
	}
}

func TestCheckServingMemoryOneStateOmittedSideBySide(t *testing.T) {
	f := servingBase()
	f.Services[0].Before.Memory = nil
	if c := checkByName(t, CheckServing(f, servingBindings(), servingDecision(), servingProfiles()), "memory"); c.Status != "unknown" {
		t.Fatalf("one state omitted: %+v", c)
	}
}

func TestCheckServingUnusedDeviceDoesNotBlock(t *testing.T) {
	f := servingBase()
	f.Hosts[0].Devices = append(f.Hosts[0].Devices, servingDevice{
		Device: "gpu1", MemoryBytes: ptr(100), Allowed: boolPtr(false),
	})
	if c := checkByName(t, CheckServing(f, servingBindings(), servingDecision(), servingProfiles()), "device"); c.Status != "ok" {
		t.Fatalf("unused disabled device: %+v", c)
	}
}

func TestCheckServingPortExclusiveBeforePhase(t *testing.T) {
	f := servingBase()
	f.Transition = "exclusive"
	f.Services = append(f.Services, servingService{
		Service: "svc-b", Host: "host-a",
		Routes: []servingRoute{{Gateway: "east", Model: "east/model-fallback"}},
		Before: servingState{State: "running", Port: ptr(8000)},
		After:  servingState{State: "stopped"},
	})
	if c := checkByName(t, CheckServing(f, servingBindings(), servingDecision(), servingProfiles()), "port"); c.Status != "blocked" {
		t.Fatalf("before-phase clash: %+v", c)
	}
}

func TestCheckServingVariantCoveragePerRoute(t *testing.T) {
	// Two selected profiles share one route; the single service
	// matches only the primary's variant.
	d := servingDecision()
	d.Choices[0].Fallbacks[0].Variant = &aiprofiles.Variant{Revision: "r2", Quantization: "q4", ContextTokens: ptr(8192)}
	d.Choices[0].Fallbacks[0].Routes = []aidecisions.Route{{Gateway: "east", Model: "east/model"}}
	if c := checkByName(t, CheckServing(servingBase(), servingBindings(), d, servingProfiles()), "variant"); c.Status == "ok" {
		t.Fatalf("second profile's variant ignored: %+v", c)
	}
}

func TestValidateServingLabelCredentialsAndGatewayCase(t *testing.T) {
	f := servingBase()
	f.Services[0].Service = "sk-abcdefghijklmnopqrstuvwx"
	if err := f.validateServing(); err == nil {
		t.Fatal("credential in service label accepted")
	}
	f = servingBase()
	f.Hosts[0].Host = "https://user:secret@example.invalid"
	f.Services[0].Host = "https://user:secret@example.invalid"
	if err := f.validateServing(); err == nil {
		t.Fatal("credential in host label accepted")
	}
	f = servingBase()
	f.Services[0].Routes[0].Gateway = "Lab"
	f.Services[0].Routes[0].Model = "Lab/model"
	if err := f.validateServing(); err != nil {
		t.Fatalf("uppercase gateway name rejected: %v", err)
	}
}

func TestCheckServingVariantEmptyWantsKeepsBlocked(t *testing.T) {
	// First service omits variant fields (unknown candidate);
	// second contradicts a declared variant. Result must be
	// blocked regardless of service order.
	mk := func() Serving {
		f := servingBase()
		f.Services = append(f.Services, servingService{
			Service: "svc-b", Host: "host-a",
			Routes: []servingRoute{{Gateway: "east", Model: "east/model"}},
			Before: servingState{State: "running", Port: ptr(8001)},
			After:  servingState{State: "running", Revision: "r9", Port: ptr(8001)},
		})
		return f
	}
	for _, f := range []Serving{mk(), func() Serving { f := mk(); f.Services[0], f.Services[1] = f.Services[1], f.Services[0]; return f }()} {
		if c := checkByName(t, CheckServing(f, servingBindings(), servingDecision(), servingProfiles()), "variant"); c.Status != "blocked" {
			t.Fatalf("order-dependent variant: %+v", c)
		}
	}
}

func TestVariantMismatchNamesOnlyDefiniteMismatches(t *testing.T) {
	f := servingBase()
	missing := f.Services[0]
	missing.Service = "missing"
	missing.After.Revision = ""
	missing.After.Port = ptr(8001)
	missing.Before = missing.After
	f.Services[0].After.Revision = "other"
	f.Services = append(f.Services, missing)
	for range 2 {
		c := checkByName(t, CheckServing(f, servingBindings(), servingDecision(), servingProfiles()), "variant")
		if c.Status != "blocked" || len(c.Services) != 1 || c.Services[0] != "svc-a" {
			t.Errorf("mixed variant evidence: %+v", c)
		}
		f.Services[0], f.Services[1] = f.Services[1], f.Services[0]
	}
}

func TestServingTransitionMatrix(t *testing.T) {
	for _, transition := range []string{"side-by-side", "exclusive"} {
		for _, tc := range []struct {
			name, check, side, exclusive string
			change                       func(*Serving)
		}{
			{"empty", "memory", "ok", "ok", func(f *Serving) { f.Services[0].After.Memory = []servingMemoryUse{} }},
			{"cpu only", "memory", "ok", "ok", func(f *Serving) {
				f.Hosts[0].Devices = []servingDevice{}
				f.Services[0].Before.Memory = []servingMemoryUse{}
				f.Services[0].After.Memory = []servingMemoryUse{}
			}},
			{"cpu missing", "memory", "unknown", "unknown", func(f *Serving) {
				f.Hosts[0].Devices = []servingDevice{}
				f.Services[0].Before.Memory = []servingMemoryUse{}
				f.Services[0].After.Memory = nil
			}},
			{"cpu missing before", "memory", "unknown", "unknown", func(f *Serving) {
				f.Hosts[0].Devices = []servingDevice{}
				f.Services[0].Before.Memory = nil
				f.Services[0].After.Memory = []servingMemoryUse{}
			}},
			{"zero", "memory", "ok", "ok", func(f *Serving) {
				f.Hosts[0].Devices[0].MemoryBytes = ptr(0)
				f.Services[0].Before.Memory[0].Bytes = ptr(0)
				f.Services[0].After.Memory[0].Bytes = ptr(0)
			}},
			{"missing stopped", "memory", "ok", "ok", func(f *Serving) { f.Services[0].Before = servingState{State: "stopped"} }},
			{"no device", "device", "blocked", "blocked", func(f *Serving) { f.Hosts[0].Devices = []servingDevice{} }},
			{"zero port", "port", "ok", "ok", func(f *Serving) { f.Services[0].After.Port = ptr(0) }},
			{"missing port", "port", "unknown", "unknown", func(f *Serving) { f.Services[0].After.Port = nil }},
			{"reverse overlap", "port", "blocked", "ok", func(f *Serving) {
				f.Services[0].Before.Port = ptr(8001)
				f.Services = append(f.Services, servingService{Service: "other", Host: "host-a", Before: servingState{State: "running", Port: ptr(8000)}, After: servingState{State: "stopped"}})
			}},
			{"empty routes", "route", "blocked", "blocked", func(f *Serving) { f.Services[0].Routes = []servingRoute{} }},
			{"missing route", "occupant", "blocked", "blocked", func(f *Serving) { f.Services[0].Routes = nil; f.Services[0].After.Port = ptr(0) }},
			{"multiple routes", "occupant", "ok", "ok", func(f *Serving) {
				f.Services[0].Routes = append(f.Services[0].Routes, servingRoute{Gateway: "east", Model: "other"})
				f.Services[0].After.Port = ptr(0)
			}},
			{"zero context", "variant", "blocked", "blocked", func(f *Serving) { f.Services[0].After.ContextTokens = ptr(0) }},
			{"absent context", "variant", "unknown", "unknown", func(f *Serving) { f.Services[0].After.ContextTokens = nil }},
		} {
			t.Run(transition+"/"+tc.name, func(t *testing.T) {
				f := servingBase()
				f.Transition = transition
				tc.change(&f)
				if err := f.validateServing(); err != nil {
					t.Fatal(err)
				}
				want := tc.side
				if transition == "exclusive" {
					want = tc.exclusive
				}
				c := checkByName(t, CheckServing(f, servingBindings(), servingDecision(), servingProfiles()), tc.check)
				if c.Status != want {
					t.Fatalf("want %s, got %+v", want, c)
				}
			})
		}
	}
}

func TestServingEmptyAllocationDigest(t *testing.T) {
	f := servingBase()
	f.Services[0].After.Memory = nil
	omitted := digest(f)
	f.Services[0].After.Memory = []servingMemoryUse{}
	if digest(f) == omitted {
		t.Fatal("empty declaration lost in deployment checksum")
	}
}

func TestVariantNoComparableProfile(t *testing.T) {
	for _, v := range []*aiprofiles.Variant{nil, {}} {
		d := servingDecision()
		d.Choices[0].Primary.Variant = v
		profiles := servingProfiles()
		profiles[0].Variant = v
		c := checkByName(t, CheckServing(servingBase(), servingBindings(), d, profiles), "variant")
		if c.Status != "unknown" || len(c.Services) != 0 {
			t.Fatal(c)
		}
	}
}
