package aiserving

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"slices"
	"time"
)

// Transition says whether the old and the new instance run at the same time.
type Transition string

const (
	SideBySide Transition = "side-by-side"
	Exclusive  Transition = "exclusive"
)

// Timing holds the time limits and the pause between two readings. Every call
// to the adapter has a limit: a stop has Idle, a start has Healthy, and every
// other call has Probe. In a restore, all calls together have Restore. The time
// of the reading right after a change is not taken from Idle or Healthy.
type Timing struct {
	Idle     time.Duration // for the old instance to get idle and stop
	Healthy  time.Duration // for the new instance to start and get healthy
	Probe    time.Duration
	Restore  time.Duration
	Interval time.Duration
}

func (t Timing) valid() bool {
	return min(t.Idle, t.Healthy, t.Probe, t.Restore, t.Interval) > 0
}

// Runtime is what a switch works with. Dir is the journal directory: it belongs
// to the caller and must exist with mode 0700.
type Runtime struct {
	Adapter Adapter
	Dir     string
	Clock   Clock

	saved func() // set by tests, called after each journal write
}

// Change is one switch.
type Change struct {
	Host    string
	Service string
	// Seen is the generation the caller saw, or empty for "not running".
	Seen       string
	Launch     string
	Transition Transition
	// Second is the free name under which a side-by-side instance runs. A
	// service that is not running is started under its own name.
	Second string
	// Others names all other services on the host.
	Others []string
	// Keep keeps a verified new instance, with the restart policy Restart.
	// Without it the state from before is always restored.
	Keep    bool
	Restart string
	Timing  Timing
	// Run runs while the new instance is up. The switch waits for it to return,
	// also after its context has ended.
	Run func(ctx context.Context) error
}

// beside reports whether the new instance runs next to the old one.
func (c Change) beside(was Instance) bool {
	return c.Transition == SideBySide && was.State == Running
}

func (c Change) validate() error {
	labels := append([]string{c.Host, c.Service}, c.Others...)
	if c.Transition == SideBySide && c.Seen != "" {
		labels = append(labels, c.Second)
	}
	names := map[string]bool{}
	for i, label := range labels {
		if !validLabel(label) {
			return errLabel
		}
		if i > 0 && names[label] {
			return errors.New("a service is named twice in one switch. The service, the second name and all others must differ. Remove the repeated name or choose a free second name")
		}
		names[label] = i > 0
	}
	if !validToken(c.Launch) || c.Seen != "" && !validToken(c.Seen) || c.Keep && !validToken(c.Restart) {
		return errors.New("invalid launch, generation or restart policy. Use the ID that the runtime reports; an IP address or a credential is not one")
	}
	if c.Transition != SideBySide && c.Transition != Exclusive {
		return errors.New("invalid transition. Use side-by-side or exclusive")
	}
	if !c.Timing.valid() || c.Run == nil {
		return errors.New("a switch needs a function, an interval and all time limits")
	}
	return nil
}

// Step names the part of a switch or restore that failed.
type Step string

const (
	StepJournal    Step = "journal"
	StepCheck      Step = "check"
	StepIdle       Step = "wait-idle"
	StepStopOld    Step = "stop-old"
	StepStartNew   Step = "start-new"
	StepHealthy    Step = "wait-healthy"
	StepProbe      Step = "probe"
	StepFunction   Step = "function"
	StepWatch      Step = "watch"
	StepKeep       Step = "keep"
	StepRead       Step = "restore-read"
	StepStopNew    Step = "restore-stop"
	StepStartOld   Step = "restore-start"
	StepPolicy     Step = "restore-policy"
	StepOldHealthy Step = "restore-healthy"
	StepOldProbe   Step = "restore-probe"
	StepOthers     Step = "restore-others"
)

// StepError is a step that failed. It never holds the error of the adapter,
// whose text could have an address or an argument in it.
type StepError struct {
	Step Step
	Err  error
}

func (e *StepError) Error() string {
	return fmt.Sprintf("serving switch failed at %s: %v", e.Step, e.Err)
}
func (e *StepError) Unwrap() error { return e.Err }

var (
	errLabel      = errors.New("invalid host or service label. Use 1 to 64 lowercase letters, digits, dots, underscores or hyphens, begin with a letter or digit, and use no IP address or credential")
	errRuntime    = errors.New("the runtime did not give a usable answer. Check that it is reachable and reports valid IDs, then retry")
	errNotDone    = errors.New("the change did not take effect. Check the runtime for the reason, then retry")
	errUncertain  = errors.New("it is not certain whether the change took effect. Inspect the host before the next change")
	errForeign    = errors.New("an instance or value that is not part of this switch is in the place of the service. Inspect the host, settle that change by hand and recover again")
	errUnverified = errors.New("the answer did not verify the planned revision. Check the revision of the launch, and that neither a fallback nor a cache answered")
	errFunction   = errors.New("the function returned an error. See the function result")
	errNoReturn   = errors.New("the function ended without returning. Let it return an error instead of ending its goroutine")
	// ErrLimit is the end of a time limit of Timing.
	ErrLimit = errors.New("the time limit has passed. Check whether the runtime is stuck, or allow more time")
)

// Result keeps what the function and the restore returned apart.
type Result struct {
	// State is the state of the journal entry, or empty when the switch was
	// refused before it had one.
	State EntryState
	// Ran reports whether the function was called, Function what it returned.
	Ran      bool
	Function error
	// Restore is the error of the restore, or nil when it succeeded or there
	// was none.
	Restore error
}

type session struct {
	Runtime
	timing    Timing
	journal   *journal
	entry     Entry
	restoring bool // marks the changes of a restore
}

// Switch replaces the instance of a service, or starts it, and runs a function
// while the new instance is up. The error is nil when the function succeeded
// and the host is as asked: the new instance kept, or the state from before
// restored. A lock that could not be removed is an error too, and the result
// holds all the same.
func Switch(ctx context.Context, rt Runtime, c Change) (result Result, err error) {
	if err := c.validate(); err != nil {
		return Result{}, err
	}
	// 1. The lock, and no open entry of this host.
	j, err := openJournal(rt.Dir)
	if err != nil {
		return Result{}, err
	}
	defer func() { err = j.close(err, "ran the switch") }()
	if last, ok := j.find(c.Host); ok && !last.State.Settled() {
		return Result{State: last.State}, ErrUnsettled
	}
	s := &session{Runtime: rt, timing: c.Timing, journal: j, entry: Entry{
		Host: c.Host, Service: c.Service, Transition: c.Transition, Keep: c.Keep, Launch: c.Launch, State: StateRunning,
	}}
	// 2. The checks.
	h, err := s.inspect(ctx)
	if err != nil {
		return Result{}, &StepError{StepCheck, err}
	}
	if s.entry.Before, s.entry.Others, err = checkBefore(h, c); err != nil {
		return Result{}, err
	}
	// 3. The journal entry.
	if c.beside(s.entry.Before) {
		s.entry.Second = c.Second
	}
	if c.Keep {
		s.entry.Restart = c.Restart
	}
	s.entry.StartedAt = s.now()
	if err := s.save(); err != nil {
		return Result{}, &StepError{StepJournal, err}
	}
	failed := s.forward(ctx, c, &result)
	if s.entry.State == StateKept {
		result.State = StateKept
		return result, nil
	}
	// 8. In every other case the state from before.
	s.fail(failed)
	result.Restore = s.restore(ctx)
	result.State = s.entry.State
	return result, errors.Join(failed, result.Restore)
}

// fail notes the step of an error in the entry.
func (s *session) fail(err error) {
	if step, ok := errors.AsType[*StepError](err); ok {
		s.entry.FailedStep = step.Step
	}
}

// forward runs steps 4 to 7. The entry is kept afterwards, or the state from
// before is due.
func (s *session) forward(ctx context.Context, c Change, result *Result) error {
	was, beside, name := s.entry.Before, s.entry.Second != "", c.Service
	if beside {
		name = c.Second
	}
	// 4. An exclusive switch stops the old instance first.
	if was.State == Running && !beside {
		if err := s.retire(ctx, func(h HostState) error { return checkReplace(h, c, was, s.entry.Others) }); err != nil {
			return err
		}
	}
	// 5. The checks again, the start and the probe.
	h, err := s.inspect(ctx)
	if err == nil {
		err = checkStart(h, c, was, s.entry.Others)
	}
	if err == nil && was.State == Running && !beside {
		err = s.entry.retired(h)
	}
	if err != nil {
		return &StepError{StepCheck, err}
	}
	launch := h.Launches[c.Launch]
	starting := s.allow(ctx, c.Timing.Healthy)
	defer starting.close()
	op, err := s.change(ctx, starting, StepStartNew, Operation{Kind: KindStart, Service: name, Launch: c.Launch})
	if err != nil {
		return err
	}
	if err := s.waitHealthy(ctx, starting.ctx, StepHealthy, name, op.Generation); err != nil {
		return err
	}
	if err := s.verify(ctx, StepProbe, name, op.Generation, launch.Revision); err != nil {
		return err
	}
	// steady is the rule of step 6 for one reading.
	steady := func(h HostState, withOld bool) error {
		if err := sameHealthy(h, name, op.Generation); err != nil {
			return err
		}
		if withOld {
			if err := sameHealthy(h, c.Service, was.Generation); err != nil {
				return err
			}
		}
		if err := s.entry.othersSteady(h); err != nil {
			return err
		}
		for _, device := range slices.Sorted(maps.Keys(launch.Memory)) {
			if err := deviceUsable(h, device); err != nil {
				return err
			}
		}
		return nil
	}
	// 6. The function, under watch.
	if err := s.watch(ctx, c, result, func(h HostState) error { return steady(h, beside) }); err != nil || !c.Keep {
		return err
	}
	// 7. The new instance stays. A change needs its operation too: without it a
	// restore could not take the instance down again.
	ours := func(h HostState) error {
		return must(h.Services[name].Op, op.ID, ReasonChanged, name, "operation")
	}
	if beside {
		if err := s.retire(ctx, func(h HostState) error {
			if err := replaceable(h, c.Service, was.Launch); err != nil {
				return err
			}
			if err := steady(h, true); err != nil {
				return err
			}
			return ours(h)
		}); err != nil {
			return err
		}
	}
	// alone is the rule for the reading that allows the lasting policy and for
	// the last one, which allows kept: nothing is left of the old instance.
	alone := func(h HostState) error {
		if err := steady(h, false); err != nil || !beside {
			return err
		}
		return s.entry.retired(h)
	}
	if err := s.setRestart(ctx, ctx, StepKeep, name, op.Generation, RestartNo, c.Restart, func(h HostState) error {
		if err := alone(h); err != nil {
			return err
		}
		return ours(h)
	}); err != nil {
		return err
	}
	if h, err = s.inspect(ctx); err == nil {
		err = alone(h)
	}
	if err == nil {
		err = must(h.Services[name].Restart, c.Restart, ReasonChanged, name, "restart policy")
	}
	if err != nil {
		return &StepError{StepKeep, err}
	}
	// A cancellation counts until this write begins. Afterwards it is too late.
	s.entry.State = StateKept
	if err := s.saveIf(func() error { return callerEnded(ctx) }); err != nil {
		s.entry.State = StateRunning
		step := StepJournal
		if _, canceled := errors.AsType[*contextError](err); canceled {
			step = StepKeep
		}
		return &StepError{step, err}
	}
	return nil
}

// retire takes the old instance down: restart policy "no", idle, stop. check
// must hold for the reading before the change of the policy and for every one of
// the idle wait, the last of which allows the stop. The requests must be known
// in all of them too: nobody waits for an end that cannot be seen.
func (s *session) retire(ctx context.Context, check func(HostState) error) error {
	was, name := s.entry.Before, s.entry.Service
	idle := func(h HostState) (bool, error) {
		if err := check(h); err != nil {
			return false, err
		}
		return isIdle(h.Services[name], name)
	}
	known := func(h HostState) error {
		_, err := idle(h)
		return err
	}
	idling := s.allow(ctx, s.timing.Idle)
	defer idling.close()
	if err := s.restartWithin(ctx, idling, StepIdle, name, was.Generation, was.Restart, RestartNo, known); err != nil {
		return err
	}
	err := s.poll(ctx, idling.ctx, StepIdle, func(h HostState) (bool, error) {
		if err := same(h, name, was.Generation); err != nil {
			return false, err
		}
		return idle(h)
	})
	if err != nil {
		return err
	}
	_, err = s.change(ctx, idling, StepStopOld, Operation{Kind: KindStop, Service: name, Generation: was.Generation})
	return err
}

// watch runs the function and reads the host at the interval meanwhile, and
// once more when the function has returned.
func (s *session) watch(ctx context.Context, c Change, result *Result, steady func(HostState) error) error {
	if err := callerEnded(ctx); err != nil {
		return &StepError{StepFunction, err}
	}
	look := func() error {
		h, err := s.inspect(ctx)
		if err != nil {
			return err
		}
		return steady(h)
	}
	// The start may have harmed something else, so look before the first call.
	if err := look(); err != nil {
		if over := callerEnded(ctx); over != nil {
			return &StepError{StepFunction, over}
		}
		return &StepError{StepWatch, err}
	}
	running, stop := context.WithCancel(ctx)
	defer stop()
	// waiting ends when the function returns, which cuts the pause short.
	waiting, returned := context.WithCancel(context.WithoutCancel(ctx))
	result.Ran = true
	// Only a normal return replaces this. runtime.Goexit skips the assignment.
	result.Function = errNoReturn
	go func() {
		defer returned()
		result.Function = c.Run(running)
	}()
	var broken error
	for broken == nil && ctx.Err() == nil && s.Clock.Wait(waiting, c.Timing.Interval) == nil {
		broken = look()
	}
	if broken != nil {
		stop()
	}
	<-waiting.Done()
	if err := callerEnded(ctx); err != nil {
		return &StepError{StepFunction, err}
	}
	if broken == nil {
		broken = look()
	}
	if broken != nil {
		return &StepError{StepWatch, broken}
	}
	if result.Function != nil {
		return &StepError{StepFunction, errFunction}
	}
	return nil
}

func (s *session) now() time.Time { return s.Clock.Now().UTC() }

func (s *session) save() error { return s.saveIf(func() error { return nil }) }

// saveIf writes the entry unless last, which runs right before the write,
// returns an error.
func (s *session) saveIf(last func() error) error {
	s.entry.UpdatedAt = s.now()
	if err := s.journal.save(s.entry, last); err != nil {
		return err
	}
	if s.saved != nil {
		s.saved()
	}
	return nil
}

// contextError is the end of the caller's context, with a next step.
type contextError struct{ cause error }

func (e *contextError) Error() string {
	return e.cause.Error() + ". Look at the returned state. If it is not settled, recover the host with a new context, then retry"
}
func (e *contextError) Unwrap() error { return e.cause }

func callerEnded(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return &contextError{err}
	}
	return nil
}

// over tells whether ctx ended. The context of a restore is its time limit, not
// that of the caller.
func (s *session) over(ctx context.Context) error {
	if err := callerEnded(ctx); err == nil || !s.restoring {
		return err
	}
	return ErrLimit
}

// ended tells how a context ended: the caller canceled, or a limit passed.
func (s *session) ended(ctx, limited context.Context) error {
	if err := s.over(ctx); err != nil {
		return err
	}
	if limited.Err() != nil {
		return ErrLimit
	}
	return nil
}

func (s *session) inspect(ctx context.Context) (HostState, error) {
	if err := s.over(ctx); err != nil {
		return HostState{}, err
	}
	limited, cancel := s.Clock.Limit(ctx, s.timing.Probe)
	defer cancel()
	h, err := s.Adapter.Inspect(limited, s.entry.Host)
	if over := s.ended(ctx, limited); over != nil {
		return HostState{}, over
	}
	if err != nil || !h.wellFormed() {
		return HostState{}, errRuntime
	}
	return h, nil
}

// budget is a time limit for several calls and the waits between them.
type budget struct {
	ctx    context.Context // ends with the limit; a new one after each resume
	parent context.Context
	clock  Clock
	end    time.Time
	cancel context.CancelFunc // nil without a limit of its own
}

func (s *session) allow(ctx context.Context, d time.Duration) *budget {
	b := &budget{parent: ctx, clock: s.Clock, end: s.Clock.Now().Add(d)}
	b.ctx, b.cancel = s.Clock.Limit(ctx, d)
	return b
}

// resume gives back the time since a moment. What was left then is left now.
func (b *budget) resume(since time.Time) {
	if b.cancel == nil {
		return
	}
	b.cancel()
	left := b.end.Sub(since)
	b.end = b.clock.Now().Add(left)
	b.ctx, b.cancel = b.clock.Limit(b.parent, left)
}

func (b *budget) close() {
	if b.cancel != nil {
		b.cancel()
	}
}

// change is the only sender of a change. It writes the operation, sends it
// once, reads the host and writes what it saw. The answer of the adapter does
// not count: the change is done when the reading shows it. A restore goes on
// from a change that is done, however long the call took. The time of the
// reading is given back to the budget.
func (s *session) change(ctx context.Context, b *budget, step Step, op Operation) (Operation, error) {
	limited := b.ctx
	if op.Kind == KindRestart {
		var cancel context.CancelFunc
		limited, cancel = s.Clock.Limit(limited, s.timing.Probe)
		defer cancel()
	}
	if err := s.ended(ctx, limited); err != nil {
		return op, &StepError{step, err}
	}
	id := make([]byte, 16)
	_, _ = rand.Read(id) // It never fails.
	op.ID, op.At, op.Restoring = hex.EncodeToString(id), s.now(), s.restoring
	s.entry.Operations = append(s.entry.Operations, op)
	// From here on only the entry holds the operation.
	sent := &s.entry.Operations[len(s.entry.Operations)-1]
	if err := s.save(); err != nil {
		return *sent, &StepError{StepJournal, err}
	}
	if err := s.ended(ctx, limited); err != nil {
		// Not sent. The next journal write says so.
		sent.Seen = SeenBefore
		return *sent, &StepError{step, err}
	}
	switch op.Kind {
	case KindRestart:
		_ = s.Adapter.SetRestart(limited, op.Service, op.Generation, op.Policy, op.ID)
	case KindStop:
		_ = s.Adapter.Stop(limited, op.Service, op.Generation, op.ID)
	case KindStart:
		_ = s.Adapter.Start(limited, op.Service, op.Launch, op.ID)
	}
	// A call that used up its limit ends the switch, also when it took effect.
	// Only this moment counts: the reading after it has its own limit.
	late, returned := s.ended(ctx, limited), s.Clock.Now()
	h, failed := s.inspect(ctx)
	if late == nil {
		b.resume(returned)
	}
	sent.Seen = SeenUnknown
	if failed == nil {
		sent.Seen = s.entry.sees(h, *sent)
		switch sent.Seen {
		case SeenPlanned:
			if sent.Kind == KindStart {
				sent.Generation = h.Services[sent.Service].Generation.v
			}
			if !s.restoring {
				failed = late
			}
		case SeenBefore:
			failed = errNotDone
		case SeenForeign:
			failed = errForeign
		default:
			failed = errUncertain
		}
	}
	if errors.Is(late, ErrLimit) && failed != nil && !errors.Is(failed, ErrLimit) {
		failed = errors.Join(failed, late) // The cause first.
	}
	if err := s.save(); err != nil {
		if failed != nil {
			return *sent, &StepError{step, errors.Join(failed, err)}
		}
		return *sent, &StepError{StepJournal, err}
	}
	if failed != nil {
		return *sent, &StepError{step, failed}
	}
	return *sent, nil
}

// changeWithin sends a change with a time limit for its call.
func (s *session) changeWithin(ctx context.Context, limit time.Duration, step Step, op Operation) (Operation, error) {
	b := s.allow(ctx, limit)
	defer b.close()
	return s.change(ctx, b, step, op)
}

// setRestart is restartWithin for a change that no wait follows.
func (s *session) setRestart(ctx, limited context.Context, step Step, service, generation, previous, policy string, check func(HostState) error) error {
	return s.restartWithin(ctx, &budget{ctx: limited}, step, service, generation, previous, policy, check)
}

// restartWithin changes a restart policy that is still the previous one. Nothing
// is sent once the budget has ended, and the call has no more time than it. check
// must hold for the reading before the change.
func (s *session) restartWithin(ctx context.Context, b *budget, step Step, service, generation, previous, policy string, check func(HostState) error) error {
	h, err := s.inspect(b.ctx)
	if err == nil {
		err = same(h, service, generation)
	}
	if err == nil {
		err = must(h.Services[service].Restart, previous, ReasonChanged, service, "restart policy")
	}
	if err == nil {
		err = check(h)
	}
	if over := s.ended(ctx, b.ctx); over != nil {
		err = over
	}
	if err != nil {
		return &StepError{step, err}
	}
	_, err = s.change(ctx, b, step, Operation{Kind: KindRestart, Service: service, Generation: generation, Previous: previous, Policy: policy})
	return err
}

// poll reads the host at the interval until done, an error or the limit.
func (s *session) poll(ctx, limited context.Context, step Step, done func(HostState) (bool, error)) error {
	for {
		h, err := s.inspect(limited)
		if err == nil {
			var ok bool
			if ok, err = done(h); ok && err == nil {
				return nil
			}
		}
		if err == nil {
			err = s.Clock.Wait(limited, s.timing.Interval)
		}
		if over := s.ended(ctx, limited); over != nil {
			err = over
		}
		if err != nil {
			return &StepError{step, err}
		}
	}
}

// waitHealthy waits for one generation. A health that is not known yet is not
// healthy; another generation ends the wait.
func (s *session) waitHealthy(ctx, limited context.Context, step Step, service, generation string) error {
	return s.poll(ctx, limited, step, func(h HostState) (bool, error) {
		return is(h.Services[service].Healthy, true), same(h, service, generation)
	})
}

// verify probes an instance once. Only the planned revision, without a fallback
// and with zero cached tokens, counts.
func (s *session) verify(ctx context.Context, step Step, service, generation string, revision Value[string]) error {
	limited, cancel := s.Clock.Limit(ctx, s.timing.Probe)
	defer cancel()
	answer, err := s.Adapter.Probe(limited, service, generation)
	if over := s.ended(ctx, limited); over != nil {
		return &StepError{step, over}
	}
	if err != nil {
		return &StepError{step, errRuntime}
	}
	want, ok := text(revision)
	if !ok || !is(answer.Revision, want) || !is(answer.Fallback, false) || !is(answer.CachedTokens, 0) {
		return &StepError{step, errUnverified}
	}
	return nil
}
