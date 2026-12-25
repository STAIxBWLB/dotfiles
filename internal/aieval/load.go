package aieval

import (
	"context"
	"slices"
	"sync"
	"sync/atomic"
	"time"
)

// warmUp sends one request with the case's own text before its measured
// requests. It returns the outcome when the measured requests must not
// be sent, or nil when they may proceed. A warm-up that is merely not
// usable is not a failure: identity stops and interruptions follow the
// normal rules through the outcome.
func (e *executor) warmUp(ctx context.Context, tc TrialCase) *replyOutcome {
	req := e.firstRequest(tc)
	out := e.request(ctx, req, req.Stream)
	if out.stop || out.interrupted || out.status != "" {
		return &out
	}
	return nil
}

// warmUpFailure turns a failed warm-up into the case's row. A failed
// warm-up gives the case its failure type; an interrupted one leaves
// the case missing.
func (e *executor) warmUpFailure(tc TrialCase, warm *replyOutcome) (Case, caseEnd) {
	end := caseEnd{stop: warm.stop, interrupted: warm.interrupted}
	if warm.interrupted && !warm.stop {
		return missingCase(tc), end
	}
	return Case{ID: tc.ID, Kind: tc.Kind, Category: tc.Category, Status: "error", FailureType: warm.failureType}, end
}

// executeLoad sends the case's requests bounded by its concurrency,
// streamed. The row is pass when every request completed, fail
// otherwise; medians use successful requests only, and throughput is
// missing when any successful request reports no output tokens.
func (e *executor) executeLoad(ctx context.Context, tc TrialCase) (Case, caseEnd) {
	if e.plan.Trial.CacheState == "warm" {
		if warm := e.warmUp(ctx, tc); warm != nil {
			return e.warmUpFailure(tc, warm)
		}
	}
	start := time.Now()
	total := int(*tc.Requests)
	outs := make([]replyOutcome, total)
	sent := make([]bool, total)
	var stopFlag atomic.Bool
	jobs := make(chan int)
	var wg sync.WaitGroup
	for range *tc.Concurrency {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range jobs {
				// A served-identity stop ends the trial: queued
				// requests never start, so the wrong model is
				// not sent more work.
				if stopFlag.Load() {
					continue
				}
				sent[i] = true
				// Each request judges against its own copy, so the
				// shared served state and journal callback stay
				// race-free; the merge below folds the outcomes
				// back in request order.
				worker := *e
				worker.saveServed = nil
				outs[i] = worker.request(ctx, e.roundRequest(tc, i, true), true)
				if outs[i].stop {
					stopFlag.Store(true)
				}
			}
		}()
	}
	for i := range total {
		jobs <- i
	}
	close(jobs)
	wg.Wait()
	for _, out := range outs {
		e.noteServed(out, out.served)
	}
	// A stop outranks an interruption, as in caseResult: an
	// interrupted request must not hide a served identity.
	stop, interrupted, sentCount := false, false, 0
	for i, out := range outs {
		if !sent[i] {
			continue
		}
		sentCount++
		stop = stop || out.stop
		interrupted = interrupted || out.interrupted
	}
	if stop {
		c := Case{ID: tc.ID, Kind: tc.Kind, Category: tc.Category, Status: "error",
			Requests: ptrInt64(*tc.Requests), Concurrency: ptrInt64(*tc.Concurrency)}
		for _, out := range outs {
			if out.stop {
				c.FailureType = out.failureType
				break
			}
		}
		return c, caseEnd{stop: true, interrupted: interrupted, early: sentCount < total}
	}
	if interrupted {
		return missingCase(tc), caseEnd{interrupted: true}
	}
	c := Case{ID: tc.ID, Kind: "load", Category: tc.Category,
		Requests: ptrInt64(*tc.Requests), Concurrency: ptrInt64(*tc.Concurrency),
		WallSeconds: ptrDecimal(decimal(time.Since(start).Seconds()))}
	var failed int64
	var firsts, latencies []decimal
	var outputTokens int64
	allReported := true
	for i, out := range outs {
		if !sent[i] {
			continue
		}
		if out.cached != nil && *out.cached > 0 && e.cachedCases != nil {
			e.cachedCases[tc.ID] = true
		}
		if out.status == "error" {
			failed++
			continue
		}
		// A successful request: a complete reply decide left unchecked.
		if out.firstOutput != nil {
			firsts = append(firsts, *out.firstOutput)
		}
		latencies = append(latencies, out.wallSeconds)
		if out.outputTokens == nil {
			allReported = false
		} else {
			outputTokens += *out.outputTokens
		}
	}
	c.FailedRequests = ptrInt64(failed)
	if failed == 0 {
		c.Status = "pass"
	} else {
		c.Status = "fail"
	}
	if len(firsts) > 0 {
		c.FirstOutputSeconds = medianDecimal(firsts)
	}
	if len(latencies) > 0 {
		c.LatencySeconds = medianDecimal(latencies)
	}
	if allReported && len(latencies) > 0 && *c.WallSeconds > 0 {
		c.OutputTokensPerSecond = ptrDecimal(decimal(outputTokens) / *c.WallSeconds)
	}
	return c, caseEnd{}
}

func medianDecimal(values []decimal) *decimal {
	sorted := slices.Clone(values)
	slices.Sort(sorted)
	mid := len(sorted) / 2
	if len(sorted)%2 == 1 {
		return ptrDecimal(sorted[mid])
	}
	return ptrDecimal((sorted[mid-1] + sorted[mid]) / 2)
}
