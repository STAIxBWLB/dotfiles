// Package aiserving replaces the instance behind a serving service and puts the
// state from before back. It works on an Adapter and never reaches a runtime,
// a network or a process itself. No command uses it yet.
package aiserving

import (
	"context"
	"net/netip"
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
// ID of an immutable start specification that the adapter keeps. Launch IDs,
// generations and restart policies have up to 128 letters, digits, dots,
// underscores, colons and hyphens, and none may be an IP address or look like a
// credential: a reading with any other value counts as failed.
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
	labelText = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,63}$`)
	// tokenText covers what the journal takes from the adapter. It has no room
	// for a URL, a path or an argument.
	tokenText = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:-]{0,127}$`)
	// The parser of addresses takes neither leading zeros nor every port.
	leadingZeros = regexp.MustCompile(`(^|[.:])0+([0-9])`)
	portText     = regexp.MustCompile(`:[0-9]*$`)
	// credentialText has the token forms that the model profiles refuse. This
	// package cannot import them: they depend on packages that will import it.
	// Any separator may stand before one, but "disk-" has no "sk-" in it.
	credentialText = regexp.MustCompile(`(?:^|[^A-Za-z0-9])(?:sk-|ghp_|github_pat_|xoxb-|AKIA)[A-Za-z0-9_-]{16,}`)
)

// validLabel reports whether a name may stand for a host, service or device.
func validLabel(s string) bool { return labelText.MatchString(s) && !isPrivate(s) }

// validToken reports whether an ID, generation or policy may be kept.
func validToken(s string) bool { return tokenText.MatchString(s) && !isPrivate(s) }

// isPrivate reports whether all of a text is an IP address, with or without a
// port, or it has the form of a known credential. An address counts with leading
// zeros too, and with any number as its port. A host name cannot be told from
// an ID.
func isPrivate(s string) bool {
	plain := leadingZeros.ReplaceAllString(s, "$1$2")
	host := portText.ReplaceAllString(plain, "")
	return isAddress(plain) || isAddress(host) || credentialText.MatchString(s)
}

func isAddress(s string) bool {
	_, err := netip.ParseAddr(s)
	return err == nil
}

// wellFormed reports whether every name in a reading may enter the journal or
// an error. A reading that is not counts as a failed one.
func (h HostState) wellFormed() bool {
	for name := range h.Devices {
		if !validLabel(name) {
			return false
		}
	}
	for name, s := range h.Services {
		if !validLabel(name) {
			return false
		}
		for device := range s.Memory {
			if !validLabel(device) {
				return false
			}
		}
		for _, v := range []Value[string]{s.Launch, s.Restart, s.Generation} {
			if v.known && v.v != "" && !validToken(v.v) {
				return false
			}
		}
	}
	for name, l := range h.Launches {
		if !validToken(name) {
			return false
		}
		for device := range l.Memory {
			if !validLabel(device) {
				return false
			}
		}
	}
	return true
}
