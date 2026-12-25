package aiserving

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
	for _, op := range e.Operations {
		if op.Kind == KindStart && op.Service == name && op.ID == s.Op.v {
			if op.Restoring {
				return ownerOld, s
			}
			return ownerNew, s
		}
	}
	return ownerForeign, s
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

// notePolicy marks the changes whose restart policy a reading no longer shows,
// and reports whether there was a new one.
func (e *Entry) notePolicy(h HostState) bool {
	s := h.service(e.Service)
	generation, ok := text(s.Generation)
	policy, okPolicy := text(s.Restart)
	if !ok || !okPolicy {
		return false
	}
	found := false
	for i := range e.Operations {
		op := &e.Operations[i]
		gave := op.Policy
		switch {
		case op.Kind == KindRestart && op.Service == e.Service && op.Generation == generation:
		case op.Kind == KindStart && op.Restoring && is(s.Op, op.ID):
			gave = RestartNo
		default:
			continue
		}
		if gave != policy && !op.Lost {
			op.Lost, found = true, true
		}
	}
	return found
}

// setPolicy reports whether the restart policy of the old instance is the one
// from before, or one that this switch gave it. Any other policy is somebody
// else's. The last change that took effect counts; one that was seen not to
// take effect or that was lost proves nothing, and one with an uncertain result
// may have.
func (e *Entry) setPolicy(s ServiceState, policy string) bool {
	if policy == e.Before.Restart {
		return true
	}
	generation, _ := text(s.Generation)
	ours := map[string]bool{}
	for _, op := range e.Operations {
		switch {
		case op.Lost:
		case op.Kind == KindStart && op.Restoring && is(s.Op, op.ID):
			ours = map[string]bool{RestartNo: true}
		case op.Kind != KindRestart || op.Generation != generation:
		case op.Seen == SeenPlanned:
			ours = map[string]bool{op.Policy: true}
		case op.Seen == SeenUnknown || op.Seen == "":
			ours[op.Policy] = true
		}
	}
	return ours[policy]
}
