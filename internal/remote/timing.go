package remote

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"time"
)

type timingPhase string

const (
	phasePathWait  timingPhase = "path_wait"
	phaseHostWait  timingPhase = "host_wait"
	phaseLoad      timingPhase = "load_probe"
	phaseReadiness timingPhase = "readiness"
	phaseListing   timingPhase = "listing"
	phaseSnapshot  timingPhase = "snapshot"
	phaseSync      timingPhase = "sync"
	phasePush      timingPhase = "push"
	phaseArtifacts timingPhase = "artifact_transfer"
	phaseExecution timingPhase = "execution"
	phaseCleanup   timingPhase = "cleanup"
)

type timingRecord struct {
	Schema          string                 `json:"schema"`
	Operation       string                 `json:"operation"`
	Outcome         string                 `json:"outcome"`
	TotalMillis     int64                  `json:"total_ms"`
	PhasesMillis    map[timingPhase]*int64 `json:"phases_ms"`
	CleanupFailures int                    `json:"cleanup_failures"`
}

// Timings measures one invocation. A nil recorder leaves diagnostics off.
type Timings struct {
	now         func() time.Time
	started     time.Time
	elapsed     map[timingPhase]time.Duration
	record      timingRecord
	interrupted bool
	finished    bool
}

// NewTimings starts a run or verify timer. The default clock is monotonic.
func NewTimings(verify bool, now func() time.Time) *Timings {
	if now == nil {
		now = time.Now
	}
	operation := "run"
	if verify {
		operation = "verify"
	}
	return &Timings{
		now: now, started: now(), elapsed: make(map[timingPhase]time.Duration),
		record: timingRecord{Schema: "dot.remote.timings/v1", Operation: operation},
	}
}

func (t *Timings) begin(phase timingPhase) func() {
	if t == nil {
		return func() {}
	}
	start := t.now()
	return func() { t.elapsed[phase] += max(0, t.now().Sub(start)) }
}

func (t *Timings) markInterrupted() {
	if t != nil {
		t.interrupted = true
	}
}

func (t *Timings) noteCleanup(failures int) {
	if t != nil {
		t.record.CleanupFailures += failures
	}
}

func (t *Timings) release(leases *Leases) {
	defer t.begin(phaseCleanup)()
	t.noteCleanup(leases.release())
}

// Finish writes the final record after the job has released its resources.
// The leading line break isolates JSON from a command's partial stderr line.
func (t *Timings) Finish(ctx context.Context, out io.Writer, err error) {
	if t == nil || t.finished {
		return
	}
	t.finished = true
	t.record.TotalMillis = max(0, t.now().Sub(t.started)).Milliseconds()
	t.record.PhasesMillis = make(map[timingPhase]*int64)
	for _, phase := range []timingPhase{
		phasePathWait, phaseHostWait, phaseLoad, phaseReadiness, phaseListing,
		phaseSnapshot, phaseSync, phasePush, phaseArtifacts, phaseExecution, phaseCleanup,
	} {
		t.record.PhasesMillis[phase] = nil
		if elapsed, ok := t.elapsed[phase]; ok {
			ms := elapsed.Milliseconds()
			t.record.PhasesMillis[phase] = &ms
		}
	}
	var deferred *Deferred
	switch {
	case errors.As(err, &deferred):
		t.record.Outcome = "deferred"
	case t.interrupted || ctx.Err() != nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded):
		t.record.Outcome = "canceled"
	case err != nil:
		t.record.Outcome = "failed"
	case t.record.CleanupFailures != 0:
		t.record.Outcome = "cleanup_failed"
	default:
		t.record.Outcome = "succeeded"
	}
	data, err := json.Marshal(t.record)
	if err == nil {
		_, _ = out.Write(append(append([]byte{'\n'}, data...), '\n'))
	}
}
