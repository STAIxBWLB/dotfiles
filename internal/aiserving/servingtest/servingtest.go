// Package servingtest holds a serving runtime and a clock that exist only in
// memory. Only tests import it.
package servingtest

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"math"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/STAIxBWLB/dotfiles/internal/aiserving"
)

// Clock is a clock that moves only when somebody waits for it.
type Clock struct {
	mu     sync.Mutex
	now    time.Time
	limits []*limit
}

type limit struct {
	at     time.Time
	cancel context.CancelFunc
}

// NewClock returns a clock at a fixed time.
func NewClock() *Clock { return &Clock{now: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)} }

func (c *Clock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

// Limit returns a context that ends when the clock has moved by d.
func (c *Clock) Limit(ctx context.Context, d time.Duration) (context.Context, context.CancelFunc) {
	limited, cancel := context.WithCancel(ctx)
	c.mu.Lock()
	defer c.mu.Unlock()
	l := &limit{c.now.Add(d), cancel}
	c.limits = append(c.limits, l)
	return limited, func() {
		cancel()
		c.mu.Lock()
		defer c.mu.Unlock()
		c.limits = slices.DeleteFunc(c.limits, func(other *limit) bool { return other == l })
	}
}

// Wait moves the clock by d at once, limit by limit, and stops at the time of
// the one that ends ctx. It ends every limit that is due by then.
func (c *Clock) Wait(ctx context.Context, d time.Duration) error {
	runtime.Gosched() // Let the function of a switch run.
	c.mu.Lock()
	defer c.mu.Unlock()
	target := c.now.Add(d)
	for ctx.Err() == nil {
		var next *limit
		for _, l := range c.limits {
			if !l.at.After(target) && (next == nil || l.at.Before(next.at)) {
				next = l
			}
		}
		if next == nil {
			c.now = target
			return nil
		}
		if next.at.After(c.now) {
			c.now = next.at
		}
		c.limits = slices.DeleteFunc(c.limits, func(l *limit) bool {
			due := !l.at.After(c.now)
			if due {
				l.cancel()
			}
			return due
		})
	}
	return ctx.Err()
}

// Limits returns how many limits are still ahead.
func (c *Clock) Limits() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.limits)
}

// Received is one change that the runtime received.
type Received struct {
	Kind    aiserving.Kind
	Service string
	Target  string // the generation, or the launch of a start
	Policy  string
	Op      string
}

func (r Received) String() string {
	text := fmt.Sprintf("%s %s %s", r.Kind, r.Service, r.Target)
	if r.Policy != "" {
		text += " " + r.Policy
	}
	return text
}

// Fault is how one change goes wrong.
type Fault struct {
	Error    bool // the call returns an error
	NoEffect bool // the change does not happen
	Hang     bool // the call returns only when its context ends
}

// Secret is in every error of the runtime. It must not show up elsewhere.
const Secret = "http://user:secret@192.0.2.7/?token=x --api-key=y"

// Runtime is an aiserving.Adapter in memory. The hooks may be nil; n counts
// from 1.
type Runtime struct {
	Clock *Clock
	// Before runs before the n-th change is received, After when it is done.
	Before, After func(n int, r Received)
	// Fault says how the n-th change goes wrong.
	Fault func(n int, r Received) Fault
	// OnInspect may change the n-th reading, or fail it.
	OnInspect func(n int, h *aiserving.HostState) error
	// OnStart may change an instance that is started.
	OnStart func(launch string, s *aiserving.ServiceState)
	// OnProbe may change an answer, or fail it.
	OnProbe func(launch string, a *aiserving.Answer) error

	mu          sync.Mutex
	host        aiserving.HostState
	received    []Received
	inspections int
	calls       int
	generations int // the highest number given so far
}

// New returns a runtime with a host. It counts on from the generations there,
// also when the host comes from another runtime.
func New(host aiserving.HostState) *Runtime {
	r := &Runtime{Clock: NewClock(), host: clone(host)}
	r.countOn()
	return r
}

// lastGeneration is the highest number that Start gives and countOn reads.
const lastGeneration = math.MaxInt32 - 1

// countOn makes sure that no generation on the host is given again.
func (r *Runtime) countOn() {
	for _, s := range r.host.Services {
		generation, _ := s.Generation.Get()
		if number, ok := strings.CutPrefix(generation, "started-"); ok {
			// A number that Start never reaches cannot be given again.
			if n, err := strconv.Atoi(number); err == nil && n <= lastGeneration {
				r.generations = max(r.generations, n)
			}
		}
	}
}

func clone(h aiserving.HostState) aiserving.HostState {
	out := aiserving.HostState{Devices: maps.Clone(h.Devices), Services: maps.Clone(h.Services), Launches: maps.Clone(h.Launches)}
	for name, s := range out.Services {
		s.Memory = maps.Clone(s.Memory)
		out.Services[name] = s
	}
	for name, l := range out.Launches {
		l.Memory = maps.Clone(l.Memory)
		out.Launches[name] = l
	}
	return out
}

// Host returns a copy of the host as it is.
func (r *Runtime) Host() aiserving.HostState {
	r.mu.Lock()
	defer r.mu.Unlock()
	return clone(r.host)
}

// Edit changes the host behind the back of the switch.
func (r *Runtime) Edit(edit func(h *aiserving.HostState)) {
	r.mu.Lock()
	defer r.mu.Unlock()
	edit(&r.host)
	r.countOn()
}

// Received returns the changes so far.
func (r *Runtime) Received() []Received {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]Received(nil), r.received...)
}

// Inspect implements aiserving.Adapter. Without a generation left, no launch is
// available.
func (r *Runtime) Inspect(ctx context.Context, _ string) (aiserving.HostState, error) {
	r.mu.Lock()
	r.inspections++
	n, h := r.inspections, clone(r.host)
	if r.generations >= lastGeneration {
		for name, l := range h.Launches {
			l.Available = aiserving.Known(false)
			h.Launches[name] = l
		}
	}
	r.mu.Unlock()
	if r.OnInspect != nil {
		if err := r.OnInspect(n, &h); err != nil {
			return aiserving.HostState{}, err
		}
	}
	return h, ctx.Err()
}

// Hang waits until the context ends, by moving the clock.
func (r *Runtime) Hang(ctx context.Context) {
	for ctx.Err() == nil && r.Clock.Limits() > 0 {
		_ = r.Clock.Wait(ctx, 1000*time.Hour)
	}
	<-ctx.Done()
}

func (r *Runtime) change(ctx context.Context, c Received, apply func() error) error {
	r.mu.Lock()
	r.calls++
	n := r.calls
	r.mu.Unlock()
	if r.Before != nil {
		r.Before(n, c)
	}
	var fault Fault
	if r.Fault != nil {
		fault = r.Fault(n, c)
	}
	r.mu.Lock()
	r.received = append(r.received, c)
	r.mu.Unlock()
	var err error
	if !fault.NoEffect {
		err = apply()
	}
	if r.After != nil {
		r.After(n, c)
	}
	if fault.Hang {
		r.Hang(ctx)
		return ctx.Err()
	}
	if fault.Error {
		return errors.New(Secret)
	}
	return err
}

func (r *Runtime) running(service, generation string) (aiserving.ServiceState, error) {
	s := r.host.Services[service]
	state, _ := s.State.Get()
	have, _ := s.Generation.Get()
	if state != aiserving.Running || have != generation {
		return s, errors.New("no such generation")
	}
	return s, nil
}

// SetRestart implements aiserving.Adapter.
func (r *Runtime) SetRestart(ctx context.Context, service, generation, policy, op string) error {
	return r.change(ctx, Received{aiserving.KindRestart, service, generation, policy, op}, func() error {
		r.mu.Lock()
		defer r.mu.Unlock()
		s, err := r.running(service, generation)
		if err == nil {
			s.Restart = aiserving.Known(policy)
			r.host.Services[service] = s
		}
		return err
	})
}

// Stop implements aiserving.Adapter.
func (r *Runtime) Stop(ctx context.Context, service, generation, op string) error {
	return r.change(ctx, Received{aiserving.KindStop, service, generation, "", op}, func() error {
		r.mu.Lock()
		defer r.mu.Unlock()
		s, err := r.running(service, generation)
		if err == nil {
			r.reserve(s.Memory, -1)
			// The generation stays, so that New never gives it again.
			r.host.Services[service] = aiserving.ServiceState{State: aiserving.Known(aiserving.Stopped), Generation: s.Generation}
		}
		return err
	})
}

func (r *Runtime) startable(service, launch string) (aiserving.LaunchState, error) {
	l, ok := r.host.Launches[launch]
	available, _ := l.Available.Get()
	if state, _ := r.host.Services[service].State.Get(); !ok || !available || state == aiserving.Running {
		return l, errors.New("cannot start")
	}
	return l, nil
}

// Start implements aiserving.Adapter.
func (r *Runtime) Start(ctx context.Context, service, launch, op string) error {
	return r.change(ctx, Received{aiserving.KindStart, service, launch, "", op}, func() error {
		r.mu.Lock()
		defer r.mu.Unlock()
		l, err := r.startable(service, launch)
		if err != nil {
			return err
		}
		if r.generations >= lastGeneration {
			return errors.New("no generation is left")
		}
		r.generations++
		s := aiserving.ServiceState{
			State:      aiserving.Known(aiserving.Running),
			Generation: aiserving.Known(fmt.Sprintf("started-%d", r.generations)),
			Op:         aiserving.Known(op), Launch: aiserving.Known(launch), Revision: l.Revision, Port: l.Port,
			Memory: maps.Clone(l.Memory), Restart: aiserving.Known(aiserving.RestartNo), Healthy: aiserving.Known(true),
			Running: aiserving.Known[int64](0), Queued: aiserving.Known[int64](0),
		}
		if r.OnStart != nil {
			// The hook may look at the runtime and change the host.
			func() {
				r.mu.Unlock()
				defer r.mu.Lock() // also after a panic in the hook
				r.OnStart(launch, &s)
			}()
			if _, err := r.startable(service, launch); err != nil {
				return err
			}
		}
		r.reserve(s.Memory, 1)
		if r.host.Services == nil {
			r.host.Services = map[string]aiserving.ServiceState{}
		}
		r.host.Services[service] = s
		r.countOn() // The hook may have set the generation.
		return nil
	})
}

// reserve takes the memory of an instance from the devices, or gives it back.
// Without a map nobody knows which devices the instance uses, so the free
// memory of each becomes unknown. An empty map means that it uses none.
func (r *Runtime) reserve(memory map[string]aiserving.Value[int64], sign int64) {
	if memory == nil {
		for name, device := range r.host.Devices {
			device.FreeBytes = aiserving.Value[int64]{}
			r.host.Devices[name] = device
		}
	}
	for name, v := range memory {
		device, ok := r.host.Devices[name]
		if !ok {
			continue
		}
		bytes, known := v.Get()
		free, knownFree := device.FreeBytes.Get()
		device.FreeBytes = aiserving.Value[int64]{}
		if known && knownFree && bytes >= 0 && free >= 0 {
			device.FreeBytes = aiserving.Known(free - sign*bytes)
		}
		r.host.Devices[name] = device
	}
}

// Probe implements aiserving.Adapter.
func (r *Runtime) Probe(ctx context.Context, service, generation string) (aiserving.Answer, error) {
	r.mu.Lock()
	s, err := r.running(service, generation)
	r.mu.Unlock()
	if err != nil {
		return aiserving.Answer{}, err
	}
	answer := aiserving.Answer{Revision: s.Revision, CachedTokens: aiserving.Known[int64](0), Fallback: aiserving.Known(false)}
	launch, _ := s.Launch.Get()
	if r.OnProbe != nil {
		if err := r.OnProbe(launch, &answer); err != nil {
			return aiserving.Answer{}, err
		}
	}
	return answer, ctx.Err()
}
