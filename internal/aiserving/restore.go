package aiserving

import (
	"context"
	"errors"
)

// Recover settles the entry that a dead process left behind, or one whose
// restore failed. It never continues a switch. A host without an open entry is
// left alone. A lock that could not be removed is an error too, and the result
// holds all the same.
func Recover(ctx context.Context, rt Runtime, host string, timing Timing) (result Result, err error) {
	if !validLabel(host) {
		return Result{}, errLabel
	}
	if !timing.valid() {
		return Result{}, errors.New("a recovery needs an interval and all time limits")
	}
	j, err := openJournal(rt.Dir)
	if err != nil {
		return Result{}, err
	}
	defer func() { err = j.close(err, "ran this recovery") }()
	last, ok := j.find(host)
	if !ok || last.State.Settled() {
		return Result{State: last.State}, nil
	}
	if err := callerEnded(ctx); err != nil {
		return Result{State: last.State}, err
	}
	s := &session{Runtime: rt, timing: timing, journal: j, entry: last}
	err = s.restore(ctx)
	return Result{State: s.entry.State, Restore: err}, err
}

// restore puts the state from before back and settles the entry. It has its own
// time limit and does not end with the context of the caller.
func (s *session) restore(ctx context.Context) error {
	s.restoring = true
	limited, cancel := s.Clock.Limit(context.WithoutCancel(ctx), s.timing.Restore)
	defer cancel()
	err := s.putBack(limited)
	if err != nil && limited.Err() != nil {
		if step, ok := errors.AsType[*StepError](err); ok && !errors.Is(err, ErrLimit) {
			err = &StepError{step.Step, errors.Join(step.Err, ErrLimit)}
		}
	}
	s.entry.State = StateRestored
	if err != nil {
		s.entry.State = StateRecoveryRequired
		s.fail(err)
	}
	if saveErr := s.save(); saveErr != nil {
		// The file still has the open entry, so the next switch is refused.
		s.entry.State = StateRecoveryRequired
		return errors.Join(err, &StepError{StepJournal, saveErr})
	}
	return err
}

func (s *session) putBack(ctx context.Context) error {
	e := &s.entry
	h, err := s.inspect(ctx)
	if err != nil {
		return &StepError{StepRead, err}
	}
	// Nothing is changed while it is not clear what runs here.
	whose, running := e.owner(h, e.Service)
	names := []string{e.Service}
	if e.Second != "" {
		names = append(names, e.Second)
	}
	for _, name := range names {
		if owned, _ := e.owner(h, name); owned == ownerUnknown {
			return &StepError{StepRead, &Refusal{ReasonUnknown, name, "state, generation or operation"}}
		}
	}
	if whose == ownerForeign {
		return &StepError{StepRead, errForeign}
	}
	stopped := false
	for _, name := range names {
		if owned, instance := e.owner(h, name); owned == ownerNew {
			stopped = true
			op := Operation{Kind: KindStop, Service: name, Generation: instance.Generation.v}
			if _, err := s.changeWithin(ctx, s.timing.Idle, StepStopNew, op); err != nil {
				return err
			}
		}
	}
	if e.Before.State == Running && stopped {
		// The reading from before the stop does not say who has the name now.
		if h, err = s.inspect(ctx); err != nil {
			return &StepError{StepStartOld, err}
		}
		switch whose, running = e.owner(h, e.Service); whose {
		case ownerNone, ownerOld:
		case ownerUnknown:
			return &StepError{StepStartOld, &Refusal{ReasonUnknown, e.Service, "state, generation or operation"}}
		case ownerNew:
			// Started again after the stop. The next recovery stops it.
			return &StepError{StepStartOld, &Refusal{ReasonChanged, e.Service, "state"}}
		default:
			return &StepError{StepStartOld, errForeign}
		}
	}
	generation := running.Generation.v
	if e.Before.State == Running {
		if whose != ownerOld {
			// The last reading, also when nothing had to be stopped.
			if err := startable(h, e.Before.Launch); err != nil {
				return &StepError{StepStartOld, err}
			}
			op, err := s.changeWithin(ctx, s.timing.Healthy, StepStartOld, Operation{Kind: KindStart, Service: e.Service, Launch: e.Before.Launch})
			if err != nil {
				return err
			}
			generation = op.Generation
		}
		if err := s.oldAsBefore(ctx, generation); err != nil {
			return err
		}
	}
	if h, err = s.inspect(ctx); err != nil {
		return &StepError{StepOthers, err}
	}
	return s.asBefore(h, generation)
}

// oldAsBefore gives the old launch its restart policy, waits until it is
// healthy and probes it.
func (s *session) oldAsBefore(ctx context.Context, generation string) error {
	e := &s.entry
	h, err := s.inspect(ctx)
	if err == nil {
		err = same(h, e.Service, generation)
	}
	if err != nil {
		return &StepError{StepPolicy, err}
	}
	policy, ok := text(h.Services[e.Service].Restart)
	if !ok {
		return &StepError{StepPolicy, &Refusal{ReasonUnknown, e.Service, "restart policy"}}
	}
	// Whatever the policy is by now: who set it does not count. Whose instance
	// it is does, in the reading that allows the change.
	if policy != e.Before.Restart {
		if err := s.setRestart(ctx, ctx, StepPolicy, e.Service, generation, policy, e.Before.Restart, func(h HostState) error {
			switch whose, _ := e.owner(h, e.Service); whose {
			case ownerOld:
				return nil
			case ownerUnknown:
				return &Refusal{ReasonUnknown, e.Service, "state, generation or operation"}
			default:
				return errForeign
			}
		}); err != nil {
			return err
		}
	}
	if err := s.waitHealthy(ctx, ctx, StepOldHealthy, e.Service, generation); err != nil {
		return err
	}
	return s.verify(ctx, StepOldProbe, e.Service, generation, h.Launches[e.Before.Launch].Revision)
}

// asBefore checks one last reading against the state from before.
func (s *session) asBefore(h HostState, generation string) error {
	e := &s.entry
	if e.Before.State == Running {
		if err := sameHealthy(h, e.Service, generation); err != nil {
			return &StepError{StepOldHealthy, err}
		}
		if err := must(h.Services[e.Service].Restart, e.Before.Restart, ReasonChanged, e.Service, "restart policy"); err != nil {
			return &StepError{StepPolicy, err}
		}
	} else if whose, _ := e.owner(h, e.Service); whose != ownerNone {
		return &StepError{StepStopNew, &Refusal{ReasonChanged, e.Service, "state"}}
	}
	if e.Second != "" {
		// Somebody else may use the second name by now.
		if whose, _ := e.owner(h, e.Second); whose != ownerNone && whose != ownerForeign {
			return &StepError{StepStopNew, &Refusal{ReasonChanged, e.Second, "state"}}
		}
	}
	if err := e.othersSteady(h); err != nil {
		return &StepError{StepOthers, err}
	}
	return nil
}
