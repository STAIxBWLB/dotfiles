package aiserving

import "slices"

// Seen is what a reading shows about one change.
type Seen string

const (
	SeenPlanned Seen = "planned" // the change is in effect
	SeenBefore  Seen = "before"  // the state from before the change
	SeenForeign Seen = "foreign" // an instance or value that is not part of this switch
	SeenUnknown Seen = "unknown"
)

// owner says whose instance runs under a service name.
type owner int

const (
	ownerUnknown owner = iota
	ownerNone          // nothing runs there
	ownerOld           // the instance from before, or the one a restore started for it
	ownerNew           // the instance the switch started
	ownerForeign
)

// owner is the only place that decides whose instance runs under a name. The
// switch, the restore and Recover all go by it.
func (e *Entry) owner(h HostState, name string) (owner, ServiceState) {
	s := h.service(name)
	running, err := isRunning(s, name)
	if err != nil {
		return ownerUnknown, s
	}
	if !running {
		return ownerNone, s
	}
	generation, ok := text(s.Generation)
	if !ok {
		return ownerUnknown, s
	}
	if name == e.Service && e.Before.State == Running && generation == e.Before.Generation {
		return ownerOld, s
	}
	if !s.Op.known {
		return ownerUnknown, s
	}
	// The operation alone decides only while no reading has shown the generation
	// it made. Another one with the same operation is a restart by somebody else.
	for _, op := range e.Operations {
		if op.Kind == KindStart && op.Service == name && op.ID == s.Op.v && (op.Generation == "" || op.Generation == generation) {
			if op.Restoring {
				return ownerOld, s
			}
			return ownerNew, s
		}
	}
	return ownerForeign, s
}

// settleStarts records the generation that a reading shows for a start without
// one. From then on only that instance is ours. The state does not matter here:
// it may be unknown in the only reading that shows this generation.
//
// The limit: when no journal write succeeds after that reading, a recovery in a
// later run does not know the generation. It takes the first one it reads with
// the operation, also when somebody else has restarted the instance since.
func (e *Entry) settleStarts(h HostState) {
	for i := range e.Operations {
		op := &e.Operations[i]
		if op.Kind != KindStart || op.Generation != "" {
			continue
		}
		s := h.service(op.Service)
		if generation, ok := text(s.Generation); ok && is(s.Op, op.ID) {
			op.Generation = generation
		}
	}
}

// othersSteady checks the rest of the host: every other service is as it was,
// and no service is there that the call does not name.
func (e *Entry) othersSteady(h HostState) error {
	for _, n := range e.Others {
		if err := n.steady(h); err != nil {
			return err
		}
	}
	return onlyPlanned(h, e.Service, e.Second, e.Others)
}

// retired checks that nothing runs under the name of the service any more.
func (e *Entry) retired(h HostState) error {
	switch whose, _ := e.owner(h, e.Service); whose {
	case ownerNone:
		return nil
	case ownerUnknown:
		return &Refusal{ReasonUnknown, e.Service, "state, generation or operation"}
	case ownerForeign:
		return errForeign
	default:
		return &Refusal{ReasonChanged, e.Service, "state"}
	}
}

// started reports whether an instance carries an operation of this switch,
// whatever its generation.
func (e *Entry) started(s ServiceState) bool {
	return slices.ContainsFunc(e.Operations, func(op Operation) bool { return op.Kind == KindStart && is(s.Op, op.ID) })
}

// sees decides from a reading what became of a change.
func (e *Entry) sees(h HostState, op Operation) Seen {
	whose, s := e.owner(h, op.Service)
	if whose == ownerUnknown {
		return SeenUnknown
	}
	exact := whose != ownerNone && s.Generation.v == op.Generation
	switch {
	case op.Kind == KindStart && whose == ownerNone:
		return SeenBefore
	case op.Kind == KindStart && is(s.Op, op.ID):
		return SeenPlanned
	case op.Kind == KindStop && whose == ownerNone:
		return SeenPlanned
	case op.Kind == KindStop && exact:
		return SeenBefore
	case op.Kind == KindRestart && exact && !s.Restart.known:
		return SeenUnknown
	case op.Kind == KindRestart && exact && s.Restart.v == op.Policy:
		return SeenPlanned
	case op.Kind == KindRestart && exact && s.Restart.v == op.Previous:
		return SeenBefore
	}
	return SeenForeign
}
