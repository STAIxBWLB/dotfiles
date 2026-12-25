package aieval

import (
	"context"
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
	req := chatRequest{
		Model:           e.plan.Trial.Model,
		Messages:        []chatMessage{{Role: "user", Content: e.coldPrefix(tc.ID, 0) + "\n" + tc.Prompt}},
		Stream:          tc.Kind == "load",
		Seed:            e.plan.Trial.Seed,
		MaxTokens:       e.plan.Trial.MaxOutputTokens,
		ReasoningEffort: e.plan.Trial.ReasoningEffort,
	}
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
	sem := make(chan struct{}, *tc.Concurrency)
	var wg sync.WaitGroup
	for i := range total {
		wg.Add(1)
		go func() {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			// Each request judges against its own copy, so the shared
			// served state and journal callback stay race-free; the
			// merge below folds the outcomes back in request order.
			worker := *e
			worker.saveServed = nil
			outs[i] = worker.request(ctx, e.baseRequest(tc, true), true)
		}()
	}
	wg.Wait()
	for _, out := range outs {
		e.noteServed(out, out.served)
	}
	c := Case{ID: tc.ID, Kind: "load", Category: tc.Category,
		Requests: ptrInt64(*tc.Requests), Concurrency: ptrInt64(*tc.Concurrency),
		WallSeconds: ptrDecimal(decimal(time.Since(start).Seconds()))}
	var failed int64
	var firsts, latencies []decimal
	var outputTokens int64
	allReported := true
	for _, out := range outs {
		if out.stop {
			c.Status = "error"
			c.FailureType = "served-not-accepted"
		}
		if out.interrupted {
			return missingCase(tc), caseEnd{stop: out.stop, interrupted: true}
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
	if c.Status == "" {
		if failed == 0 {
			c.Status = "pass"
		} else {
			c.Status = "fail"
		}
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
	end := caseEnd{}
	for _, out := range outs {
		end.stop = end.stop || out.stop
	}
	return c, end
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
