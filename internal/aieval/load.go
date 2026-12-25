package aieval

import (
	"context"
	"math"
	"slices"
	"sync"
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
	c := Case{ID: tc.ID, Kind: tc.Kind, Category: tc.Category, Status: "error", FailureType: warm.failureType}
	if e.keepPrivate {
		prompt := tc.Prompt
		if tc.Check == "retrieval" {
			prompt = retrievalPrompt(tc)
		}
		c.Private = &Private{Prompt: e.redact(prompt)}
	}
	return c, end
}

// executeLoad sends the case's requests bounded by its concurrency,
// streamed. The row is pass when every request completed, fail
// otherwise; medians use successful requests only, and throughput is
// missing when any successful request reports no output tokens.
func (e *executor) executeLoad(ctx context.Context, tc TrialCase) (Case, caseEnd) {
	start := time.Now()
	c := Case{ID: tc.ID, Kind: tc.Kind, Category: tc.Category,
		Concurrency: ptrInt64(*tc.Concurrency)}
	var end caseEnd
	var next int
	var firsts, latencies []decimal
	var failed, cached int64
	var outputTokens decimal
	allReported, allCached := true, true

	// Keep only the samples needed for exact medians. Reserve each round
	// under the same lock that records stops, without queuing future work.
	var mu sync.Mutex
	var wg sync.WaitGroup
	template := *e
	template.saveServed = nil
	claim := func() (int, bool) {
		mu.Lock()
		defer mu.Unlock()
		if e.saveErr != nil || end.stop || end.interrupted || next == int(*tc.Requests) || ctx.Err() != nil {
			return 0, false
		}
		next++
		return next - 1, true
	}
	record := func(out replyOutcome) {
		mu.Lock()
		defer mu.Unlock()
		e.noteServed(out, out.served)
		end.interrupted = end.interrupted || out.interrupted
		if out.stop && (!end.stop || out.failureType == "served-not-accepted") {
			end.stop = true
			c.Status, c.FailureType = "error", out.failureType
		}
		if out.cached != nil && *out.cached > 0 && e.cachedCases != nil {
			e.cachedCases[tc.ID] = true
		}
		if out.cached == nil || *out.cached > math.MaxInt64-cached {
			allCached = false
		} else {
			cached += *out.cached
		}
		if out.status == "error" || out.interrupted {
			failed++
		} else {
			if out.firstOutput != nil {
				firsts = append(firsts, *out.firstOutput)
			}
			latencies = append(latencies, out.wallSeconds)
			if out.outputTokens == nil {
				allReported = false
			} else {
				outputTokens += decimal(*out.outputTokens)
			}
		}
	}
	for range *tc.Concurrency {
		i, ok := claim()
		if !ok {
			break
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			worker := template
			for ; ok; i, ok = claim() {
				record(worker.request(ctx, worker.roundRequest(tc, i, true), true))
			}
		}()
	}
	wg.Wait()
	if e.saveErr != nil {
		return missingCase(tc), end
	}
	c.Requests = ptrInt64(int64(next))
	c.FailedRequests = ptrInt64(failed)
	if e.keepPrivate {
		c.Private = &Private{Prompt: e.redact(tc.Prompt)}
	}
	if next < int(*tc.Requests) && !end.stop {
		end.interrupted = true
	}
	if end.stop {
		return c, end
	}
	if end.interrupted {
		return missingCase(tc), end
	}
	if allCached {
		c.CachedTokens = ptrInt64(cached)
	}
	c.WallSeconds = ptrDecimal(decimal(time.Since(start).Seconds()))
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
		c.OutputTokensPerSecond = ptrDecimal(outputTokens / *c.WallSeconds)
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
