// Package main implements loadgen, a CLI that drives the event-handler with
// synthetic publish traffic and reports a noisy-neighbor fairness verdict.
//
// fairness.go holds the pure computation: given the mock-receiver's /stats
// payload, decide whether the "normal" customer group drained fairly
// alongside a "noisy" customer that may have published a disproportionate
// volume (or been seeded with a slow endpoint).
package main

import (
	"fmt"
	"strings"
)

// CustomerStats mirrors the per-customer object in the mock-receiver's
// GET /stats response (see docs/TESTING.md §1).
type CustomerStats struct {
	Received    int            `json:"received"`
	ByStatus    map[string]int `json:"by_status"`
	FirstUnixMs int64          `json:"first_unix_ms"`
	LastUnixMs  int64          `json:"last_unix_ms"`
}

// TotalStats mirrors the "total" object in the mock-receiver's /stats
// response.
type TotalStats struct {
	Received int            `json:"received"`
	ByStatus map[string]int `json:"by_status"`
}

// Stats mirrors the full JSON body returned by the mock-receiver's
// GET /stats endpoint.
type Stats struct {
	Total     TotalStats               `json:"total"`
	Customers map[string]CustomerStats `json:"customers"`
}

// Report is the outcome of a fairness verdict computation, covering both
// the raw numbers used and the final pass/fail judgement.
type Report struct {
	// Pass is true when volume fairness held: the normal group's drain
	// time was within FairFraction of the noisy customer's drain time,
	// and every normal event that was published was also delivered.
	Pass bool

	NormalDelivered int
	NormalPublished int
	NormalDrainMs   int64

	NoisyDelivered int
	NoisyDrainMs   int64

	FairFraction float64

	// Reasons lists the specific conditions that failed, empty when Pass
	// is true.
	Reasons []string
}

// drainMs returns the wall-clock span, in milliseconds, from the earliest
// FirstUnixMs to the latest LastUnixMs across the given customer stats. It
// returns 0 for an empty slice instead of panicking, and ignores customers
// with no recorded receipts (FirstUnixMs == 0 and LastUnixMs == 0).
func drainMs(stats []CustomerStats) int64 {
	var first, last int64
	haveAny := false
	for _, s := range stats {
		if s.Received == 0 {
			continue
		}
		if !haveAny || s.FirstUnixMs < first {
			first = s.FirstUnixMs
		}
		if !haveAny || s.LastUnixMs > last {
			last = s.LastUnixMs
		}
		haveAny = true
	}
	if !haveAny {
		return 0
	}
	if last < first {
		return 0
	}
	return last - first
}

// Verdict computes the noisy-neighbor fairness verdict from a mock-receiver
// Stats snapshot. It is a pure function: it never mutates its inputs, never
// panics on missing or partial data (a customer absent from stats.Customers
// is treated as having delivered zero events), and never divides by zero.
//
// normalIDs is the list of "normal" customer ids to aggregate as the
// baseline group. noisyID is the single customer id treated as the noisy
// neighbor. normalPublished is the number of events published PER normal
// customer (so total normal published = normalPublished * len(normalIDs)).
// fairFraction is the configurable threshold: the normal group's drain time
// must be <= fairFraction * the noisy customer's drain time for the verdict
// to pass.
func Verdict(stats Stats, normalIDs []string, noisyID string, normalPublished int, fairFraction float64) Report {
	normalStats := make([]CustomerStats, 0, len(normalIDs))
	normalDelivered := 0
	for _, id := range normalIDs {
		cs := stats.Customers[id] // zero value if missing
		normalStats = append(normalStats, cs)
		normalDelivered += cs.Received
	}

	noisyStats := stats.Customers[noisyID] // zero value if missing
	noisyDelivered := noisyStats.Received

	normalDrain := drainMs(normalStats)
	noisyDrain := drainMs([]CustomerStats{noisyStats})

	totalNormalPublished := normalPublished * len(normalIDs)

	r := Report{
		NormalDelivered: normalDelivered,
		NormalPublished: totalNormalPublished,
		NormalDrainMs:   normalDrain,
		NoisyDelivered:  noisyDelivered,
		NoisyDrainMs:    noisyDrain,
		FairFraction:    fairFraction,
	}

	deliveredOK := normalDelivered == totalNormalPublished

	// Drain-time fairness: normalDrain <= fairFraction * noisyDrain.
	// When the noisy customer has no recorded drain time at all (e.g. it
	// never delivered anything), we cannot claim the normal group beat a
	// fraction of it, so fairness on that axis fails rather than being
	// vacuously true from a 0*fraction comparison — unless the normal
	// group also has zero drain time (nothing to compare, trivially
	// within bounds).
	var drainOK bool
	if noisyDrain == 0 {
		drainOK = normalDrain == 0
	} else {
		threshold := fairFraction * float64(noisyDrain)
		drainOK = float64(normalDrain) <= threshold
	}

	r.Pass = deliveredOK && drainOK

	if !deliveredOK {
		r.Reasons = append(r.Reasons, fmt.Sprintf(
			"normal delivered %d != normal published %d", normalDelivered, totalNormalPublished))
	}
	if !drainOK {
		r.Reasons = append(r.Reasons, fmt.Sprintf(
			"normal drain %dms exceeds %.2f x noisy drain %dms", normalDrain, fairFraction, noisyDrain))
	}

	return r
}

// String renders the Report as a human-readable table followed by the
// FAIRNESS verdict line.
func (r Report) String() string {
	var b strings.Builder

	fmt.Fprintf(&b, "%-24s %14s %14s\n", "group", "delivered", "drain_ms")
	fmt.Fprintf(&b, "%-24s %14d %14d\n", "normal (total)", r.NormalDelivered, r.NormalDrainMs)
	fmt.Fprintf(&b, "%-24s %14d %14d\n", "noisy", r.NoisyDelivered, r.NoisyDrainMs)
	fmt.Fprintf(&b, "normal published: %d  fair-fraction: %.2f\n", r.NormalPublished, r.FairFraction)

	if r.Pass {
		b.WriteString("FAIRNESS: PASS\n")
	} else {
		b.WriteString("FAIRNESS: OBSERVE")
		if len(r.Reasons) > 0 {
			b.WriteString(" (" + strings.Join(r.Reasons, "; ") + ")")
		}
		b.WriteString("\n")
	}

	return b.String()
}
