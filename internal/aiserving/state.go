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
// one. From then on only that instance is ours. The state does not matter when
// the operation matches: it may be unknown in the only reading that shows this
// generation.
//
// When the operation is unknown, the first new generation under the name still
// goes to the last start there. It is a constraint and no proof: owner asks for
// the operation as well. A restart by somebody else before the operation is
// known again is then not ours. A wrong one only leaves the entry open.
//
// The limit: a generation that no reading shows, or that no journal write keeps,
// is not known to a later recovery. It takes the first one it reads with the
// operation, also when somebody else has restarted the instance since.
func (e *Entry) settleStarts(h HostState) {
	later := map[string]bool{} // names with a start after this one
	for i := len(e.Operations) - 1; i >= 0; i-- {
		op := &e.Operations[i]
		if op.Kind != KindStart {
			continue
		}
		last := !later[op.Service]
		later[op.Service] = true
		s := h.service(op.Service)
		generation, ok := text(s.Generation)
		if !ok || op.Generation != "" {
			continue
		}
		if is(s.Op, op.ID) || last && !s.Op.known && mayRun(s) && !e.hasGeneration(op.Service, generation) {
			op.Generation = generation
		}
	}
}

// mayRun reports whether a reading leaves it open that the service runs. One
// that does not run may still show its last generation.
func mayRun(s ServiceState) bool { return !s.State.known || s.State.v == Running }

// hasGeneration reports whether the entry already has a generation under a
// name: the one from before, or the one of another change.
func (e *Entry) hasGeneration(name, generation string) bool {
	return name == e.Service && generation == e.Before.Generation ||
		slices.ContainsFunc(e.Operations, func(op Operation) bool { return op.Service == name && op.Generation == generation })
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
