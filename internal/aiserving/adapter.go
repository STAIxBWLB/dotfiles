// Package aiserving replaces the instance behind a serving service and puts the
// state from before back. It works on an Adapter and never reaches a runtime,
// a network or a process itself. No command uses it yet.
package aiserving

import (
	"context"
	"regexp"
)

// Value is a value that the adapter read. The zero Value is unknown, so a value
// that was not read never passes for a zero.
type Value[T any] struct {
	v     T
	known bool
}

// Known returns a value that was read.
func Known[T any](v T) Value[T] { return Value[T]{v, true} }

// Get returns the value and whether it is known.
func (v Value[T]) Get() (T, bool) { return v.v, v.known }

func is[T comparable](v Value[T], want T) bool { return v.known && v.v == want }

// RunState says whether a service has a running instance.
type RunState string

const (
	Running RunState = "running"
	Stopped RunState = "stopped"
	Absent  RunState = "absent"
)

// RestartNo is the restart policy of an instance that is not kept.
const RestartNo = "no"

// Adapter is the interface to a serving runtime. Host, service and device names
// are labels: only the adapter knows addresses and credentials. A launch is the
// ID of an immutable start specification that the adapter keeps.
type Adapter interface {
	// Inspect reads the host and changes nothing.
	Inspect(ctx context.Context, host string) (HostState, error)
	// SetRestart sets the restart policy of exactly that generation.
	SetRestart(ctx context.Context, service, generation, policy, op string) error
	// Stop stops exactly that generation.
	Stop(ctx context.Context, service, generation, op string) error
	// Start starts a launch with the restart policy "no". The new instance
	// carries op.
	Start(ctx context.Context, service, launch, op string) error
	// Probe sends one direct request to that instance, past any gateway.
	Probe(ctx context.Context, service, generation string) (Answer, error)
}

// HostState is one reading of a host.
type HostState struct {
	Devices  map[string]DeviceState
	Services map[string]ServiceState
	Launches map[string]LaunchState
}

// DeviceState is one device of a host.
type DeviceState struct {
	TotalBytes, FreeBytes Value[int64]
	Allowed, Healthy      Value[bool]
}

// ServiceState is one service of a host.
type ServiceState struct {
	State Value[RunState]
	// Generation changes with every start. Op is empty for an instance that no
	// switch started.
	Generation, Op, Launch, Revision Value[string]
	// Port 0 means that the instance has no port.
	Port Value[int]
	// Memory is what the instance holds per device. A nil map is unknown.
	Memory          map[string]Value[int64]
	Restart         Value[string]
	Healthy         Value[bool]
	Running, Queued Value[int64]
}

// LaunchState is one launch that the adapter keeps for a host.
type LaunchState struct {
	Available Value[bool]
	Revision  Value[string]
	Port      Value[int]
	// Memory names the devices of the launch. A nil map is unknown.
	Memory map[string]Value[int64]
}

// Answer is what one probe reported.
type Answer struct {
	Revision     Value[string]
	CachedTokens Value[int64]
	Fallback     Value[bool]
}

var (
	validLabel = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,63}$`)
	// validToken covers what the journal takes from the adapter. It has no room
	// for a URL, a path or an argument.
	validToken = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:-]{0,127}$`)
)

// wellFormed reports whether every name in a reading may enter the journal or
// an error. A reading that is not counts as a failed one.
func (h HostState) wellFormed() bool {
	for name := range h.Devices {
		if !validLabel.MatchString(name) {
			return false
		}
	}
	for name, s := range h.Services {
		if !validLabel.MatchString(name) {
			return false
		}
		for _, v := range []Value[string]{s.Launch, s.Restart, s.Generation} {
			if v.known && v.v != "" && !validToken.MatchString(v.v) {
				return false
			}
		}
	}
	for name, l := range h.Launches {
		if !validToken.MatchString(name) {
			return false
		}
		for device := range l.Memory {
			if !validLabel.MatchString(device) {
				return false
			}
		}
	}
	return true
}
