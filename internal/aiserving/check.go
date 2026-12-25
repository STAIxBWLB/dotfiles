package aiserving

import (
	"fmt"
	"maps"
	"slices"
)

// Reason says why a switch was refused.
type Reason string

const (
	ReasonChanged   Reason = "changed"
	ReasonLaunch    Reason = "launch"
	ReasonDevice    Reason = "device"
	ReasonMemory    Reason = "memory"
	ReasonPort      Reason = "port"
	ReasonBusy      Reason = "busy"
	ReasonUnhealthy Reason = "unhealthy"
	ReasonUnknown   Reason = "unknown"
)

// Refusal is a check that failed. Subject is the label or launch ID it is
// about, Field the value that was checked.
type Refusal struct {
	Reason         Reason
	Subject, Field string
}

const fieldRevision = "revision"

var nextStep = map[Reason]string{
	ReasonChanged:   "Inspect the host and start again from its current state",
	ReasonLaunch:    "Make the launch available on the host and retry",
	ReasonDevice:    "Choose a launch for a device that is present, allowed and healthy",
	ReasonMemory:    "Free memory on the device or choose a smaller launch",
	ReasonPort:      "Choose a launch with a free port",
	ReasonBusy:      "Wait until the service has no requests and retry",
	ReasonUnhealthy: "Bring the service back to health and retry",
	ReasonUnknown:   "Find out why the runtime does not report this value and retry",
}

func (r *Refusal) Error() string {
	next := nextStep[r.Reason]
	if r.Reason == ReasonLaunch && r.Field == fieldRevision {
		next = "The service runs another revision than its launch starts. Give it a launch of the revision that runs and retry"
	}
	return fmt.Sprintf("%s: %s of %s. %s", r.Reason, r.Field, r.Subject, next)
}

// must compares a value with the wanted one. A value that was not read is a
// refusal of its own.
func must[T comparable](v Value[T], want T, reason Reason, subject, field string) error {
	if !v.known {
		return &Refusal{ReasonUnknown, subject, field}
	}
	if v.v != want {
		return &Refusal{reason, subject, field}
	}
	return nil
}

// amount returns a count of bytes or requests. A negative one is no reading.
func amount(v Value[int64]) (int64, bool) { return v.v, v.known && v.v >= 0 }

// port returns a port number, or 0 for none. One out of range is no reading.
func port(v Value[int]) (int, bool) { return v.v, v.known && v.v >= 0 && v.v <= 65535 }

// text returns an ID. An empty one is no reading.
func text(v Value[string]) (string, bool) { return v.v, v.known && v.v != "" }

// service returns the state of a service. One that is not listed is absent.
func (h HostState) service(name string) ServiceState {
	s, ok := h.Services[name]
	if !ok {
		s.State = Known(Absent)
	}
	return s
}

func isRunning(s ServiceState, subject string) (bool, error) {
	switch state, _ := s.State.Get(); state {
	case Running:
		return true, nil
	case Stopped, Absent:
		return false, nil
	}
	return false, &Refusal{ReasonUnknown, subject, "state"}
}

// checkBefore holds every check of step 2. It returns the service and the
// services beside it as they were.
func checkBefore(h HostState, c Change) (Instance, []Neighbor, error) {
	none := Instance{}
	s := h.service(c.Service)
	running, err := isRunning(s, c.Service)
	if err != nil {
		return none, nil, err
	}
	if running != (c.Seen != "") {
		return none, nil, &Refusal{ReasonChanged, c.Service, "state"}
	}
	was := Instance{State: s.State.v}
	if running {
		if err := must(s.Generation, c.Seen, ReasonChanged, c.Service, "generation"); err != nil {
			return none, nil, err
		}
		launch, okLaunch := text(s.Launch)
		restart, okRestart := text(s.Restart)
		if !okLaunch {
			return none, nil, &Refusal{ReasonUnknown, c.Service, "launch"}
		}
		if !okRestart {
			return none, nil, &Refusal{ReasonUnknown, c.Service, "restart policy"}
		}
		was.Generation, was.Launch, was.Restart = c.Seen, launch, restart
	}
	var others []Neighbor
	for _, name := range slices.Sorted(slices.Values(c.Others)) {
		other := h.service(name)
		up, err := isRunning(other, name)
		if err != nil {
			return none, nil, err
		}
		n := Neighbor{Service: name, State: other.State.v}
		if up {
			var ok bool
			if n.Generation, ok = text(other.Generation); !ok {
				return none, nil, &Refusal{ReasonUnknown, name, "generation"}
			}
		}
		others = append(others, n)
	}
	if !running {
		return was, others, checkStart(h, c, was, others)
	}
	if err := checkReplace(h, c, was, others); err != nil {
		return none, nil, err
	}
	if c.Transition == Exclusive {
		idle, err := isIdle(s, c.Service)
		if err != nil {
			return none, nil, err
		}
		if !idle {
			return none, nil, &Refusal{ReasonBusy, c.Service, "requests"}
		}
	}
	return was, others, nil
}

// checkReplace holds the checks of step 2 for an instance that runs, except the
// one for its requests. An exclusive switch repeats all of them in each reading
// that lets it take the instance down: the new launch could be started, and a
// restore could bring the healthy old one back.
func checkReplace(h HostState, c Change, was Instance, others []Neighbor) error {
	if err := replaceable(h, c.Service, was.Launch); err != nil {
		return err
	}
	if err := checkStart(h, c, was, others); err != nil {
		return err
	}
	return must(h.Services[c.Service].Healthy, true, ReasonUnhealthy, c.Service, "health")
}

// onlyPlanned refuses a service on the host that the call does not name. second
// is empty when there is none. Every reading that lets a switch go on, or that
// settles its entry, must pass it.
func onlyPlanned(h HostState, service, second string, others []Neighbor) error {
	for _, name := range slices.Sorted(maps.Keys(h.Services)) {
		planned := name == service || second != "" && name == second ||
			slices.ContainsFunc(others, func(n Neighbor) bool { return n.Service == name })
		if !planned && !is(h.Services[name].State, Absent) {
			return &Refusal{ReasonChanged, name, "presence"}
		}
	}
	return nil
}

// startable reports whether a launch can be started and its revision is known,
// which the probe afterwards needs. Every start goes by the last reading before
// it.
func startable(h HostState, launch string) error {
	l, ok := h.Launches[launch]
	if !ok {
		return &Refusal{ReasonLaunch, launch, "availability"}
	}
	if err := must(l.Available, true, ReasonLaunch, launch, "availability"); err != nil {
		return err
	}
	if _, ok := text(l.Revision); !ok {
		return &Refusal{ReasonUnknown, launch, fieldRevision}
	}
	return nil
}

// replaceable reports whether a restore could bring back what a service runs:
// its launch can be started and has the revision that runs. The old instance is
// taken down only by a reading for which this holds.
func replaceable(h HostState, service, launch string) error {
	if err := startable(h, launch); err != nil {
		return err
	}
	return must(h.Services[service].Revision, h.Launches[launch].Revision.v, ReasonLaunch, service, fieldRevision)
}

func isIdle(s ServiceState, name string) (bool, error) {
	running, ok := amount(s.Running)
	queued, okQueued := amount(s.Queued)
	if !ok {
		return false, &Refusal{ReasonUnknown, name, "running requests"}
	}
	if !okQueued {
		return false, &Refusal{ReasonUnknown, name, "queued requests"}
	}
	return running == 0 && queued == 0, nil
}

// checkStart holds the checks that steps 2 and 5 share: the names, the launch,
// its devices, memory and port, and the services beside it. In step 5 of an
// exclusive switch the old instance is gone and frees nothing more.
func checkStart(h HostState, c Change, was Instance, others []Neighbor) error {
	beside := c.beside(was)
	second := ""
	if beside {
		second = c.Second
	}
	if err := onlyPlanned(h, c.Service, second, others); err != nil {
		return err
	}
	old := h.service(c.Service)
	oldRuns, err := isRunning(old, c.Service)
	if err != nil {
		return err
	}
	if oldRuns && was.State != Running || !oldRuns && beside {
		return &Refusal{ReasonChanged, c.Service, "state"}
	}
	if oldRuns {
		if err := must(old.Generation, was.Generation, ReasonChanged, c.Service, "generation"); err != nil {
			return err
		}
	}
	if beside {
		if err := must(old.Healthy, true, ReasonUnhealthy, c.Service, "health"); err != nil {
			return err
		}
		taken, err := isRunning(h.service(c.Second), c.Second)
		if err != nil {
			return err
		}
		if taken {
			return &Refusal{ReasonChanged, c.Second, "state"}
		}
	}
	if err := startable(h, c.Launch); err != nil {
		return err
	}
	launch := h.Launches[c.Launch]
	if _, ok := port(launch.Port); !ok {
		return &Refusal{ReasonUnknown, c.Launch, "port"}
	}
	if launch.Memory == nil {
		return &Refusal{ReasonUnknown, c.Launch, "memory"}
	}
	for _, name := range slices.Sorted(maps.Keys(launch.Memory)) {
		if err := deviceUsable(h, name); err != nil {
			return err
		}
		need, okNeed := amount(launch.Memory[name])
		free, okFree := amount(h.Devices[name].FreeBytes)
		if !okNeed {
			return &Refusal{ReasonUnknown, name, "memory of the launch"}
		}
		if !okFree {
			return &Refusal{ReasonUnknown, name, "free memory"}
		}
		held := int64(0)
		if oldRuns && !beside {
			if old.Memory == nil {
				return &Refusal{ReasonUnknown, c.Service, "memory"}
			}
			if v, holds := old.Memory[name]; holds {
				var ok bool
				if held, ok = amount(v); !ok {
					return &Refusal{ReasonUnknown, name, "memory of the service"}
				}
			}
		}
		if need-free > held {
			return &Refusal{ReasonMemory, name, "free memory"}
		}
	}
	for _, n := range others {
		if err := n.steady(h); err != nil {
			return err
		}
	}
	if launch.Port.v == 0 {
		return nil
	}
	var stay []string
	for _, n := range others {
		if n.State == Running {
			stay = append(stay, n.Service)
		}
	}
	if beside {
		stay = append(stay, c.Service)
	}
	for _, name := range stay {
		used, ok := port(h.Services[name].Port)
		if !ok {
			return &Refusal{ReasonUnknown, name, "port"}
		}
		if used == launch.Port.v {
			return &Refusal{ReasonPort, name, "port"}
		}
	}
	return nil
}

func deviceUsable(h HostState, name string) error {
	device, ok := h.Devices[name]
	if !ok {
		return &Refusal{ReasonDevice, name, "presence"}
	}
	if err := must(device.Allowed, true, ReasonDevice, name, "permission"); err != nil {
		return err
	}
	return must(device.Healthy, true, ReasonDevice, name, "health")
}

// steady reports whether a service beside the switched one is as it was: the
// same healthy generation, or still not running.
func (n Neighbor) steady(h HostState) error {
	s := h.service(n.Service)
	running, err := isRunning(s, n.Service)
	if err != nil {
		return err
	}
	if running != (n.State == Running) {
		return &Refusal{ReasonChanged, n.Service, "state"}
	}
	if !running {
		return nil
	}
	return sameHealthy(h, n.Service, n.Generation)
}

// sameHealthy reports whether a service runs that healthy generation.
func sameHealthy(h HostState, name, generation string) error {
	if err := same(h, name, generation); err != nil {
		return err
	}
	return must(h.Services[name].Healthy, true, ReasonUnhealthy, name, "health")
}

func same(h HostState, name, generation string) error {
	s := h.service(name)
	running, err := isRunning(s, name)
	if err != nil {
		return err
	}
	if !running {
		return &Refusal{ReasonChanged, name, "state"}
	}
	return must(s.Generation, generation, ReasonChanged, name, "generation")
}
