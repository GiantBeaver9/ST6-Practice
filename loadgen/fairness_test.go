package main

import (
	"strings"
	"testing"
)

// statsWith is a small test helper building a Stats snapshot with the given
// total received count and per-customer entries.
func statsWith(total int, customers map[string]CustomerStats) Stats {
	return Stats{
		Total:     TotalStats{Received: total},
		Customers: customers,
	}
}

// TestVerdict_PassesWhenNormalGroupDrainsFastAndFullyDelivered pins the
// happy path: the normal group finishes well within fair-fraction of the
// noisy customer's (much longer) drain time, and every published normal
// event was delivered.
func TestVerdict_PassesWhenNormalGroupDrainsFastAndFullyDelivered(t *testing.T) {
	normalIDs := []string{"cust-000", "cust-001", "cust-002"}
	noisyID := "noisy"
	normalPublished := 50 // per customer

	customers := map[string]CustomerStats{
		"cust-000": {Received: 50, FirstUnixMs: 1000, LastUnixMs: 1200},
		"cust-001": {Received: 50, FirstUnixMs: 1010, LastUnixMs: 1300},
		"cust-002": {Received: 50, FirstUnixMs: 1005, LastUnixMs: 1250},
		"noisy":    {Received: 5000, FirstUnixMs: 1000, LastUnixMs: 11000},
	}
	stats := statsWith(150+5000, customers)

	got := Verdict(stats, normalIDs, noisyID, normalPublished, 0.5)

	if !got.Pass {
		t.Fatalf("expected Pass=true, got Report=%+v", got)
	}
	if got.NormalDelivered != 150 {
		t.Errorf("NormalDelivered = %d, want 150", got.NormalDelivered)
	}
	if got.NormalPublished != 150 {
		t.Errorf("NormalPublished = %d, want 150", got.NormalPublished)
	}
	// drain: min(first)=1000, max(last)=1300 -> 300ms
	if got.NormalDrainMs != 300 {
		t.Errorf("NormalDrainMs = %d, want 300", got.NormalDrainMs)
	}
	if got.NoisyDrainMs != 10000 {
		t.Errorf("NoisyDrainMs = %d, want 10000", got.NoisyDrainMs)
	}
	if len(got.Reasons) != 0 {
		t.Errorf("expected no Reasons on pass, got %v", got.Reasons)
	}
}

// TestVerdict_FailsWhenNormalDeliveredLessThanPublished pins that
// under-delivery to the normal group fails the verdict even when the drain
// time comparison would otherwise look fine.
func TestVerdict_FailsWhenNormalDeliveredLessThanPublished(t *testing.T) {
	normalIDs := []string{"cust-000", "cust-001"}
	noisyID := "noisy"
	normalPublished := 50 // per customer, so 100 total expected

	customers := map[string]CustomerStats{
		"cust-000": {Received: 50, FirstUnixMs: 1000, LastUnixMs: 1100},
		"cust-001": {Received: 30, FirstUnixMs: 1000, LastUnixMs: 1100}, // short 20
		"noisy":    {Received: 5000, FirstUnixMs: 1000, LastUnixMs: 11000},
	}
	stats := statsWith(80+5000, customers)

	got := Verdict(stats, normalIDs, noisyID, normalPublished, 0.5)

	if got.Pass {
		t.Fatalf("expected Pass=false, got Report=%+v", got)
	}
	if got.NormalDelivered != 80 {
		t.Errorf("NormalDelivered = %d, want 80", got.NormalDelivered)
	}
	if got.NormalPublished != 100 {
		t.Errorf("NormalPublished = %d, want 100", got.NormalPublished)
	}
	if len(got.Reasons) == 0 {
		t.Errorf("expected at least one Reason explaining the failure")
	}
}

// TestVerdict_EmptyStatsDoesNotPanicAndFails ensures a completely empty
// Stats snapshot (nothing recorded yet, or wrong mock hit) is handled
// gracefully: no panic, and the verdict is not a pass.
func TestVerdict_EmptyStatsDoesNotPanicAndFails(t *testing.T) {
	stats := Stats{} // zero value: nil Customers map, zero Total

	defer func() {
		if r := recover(); r != nil {
			t.Fatalf("Verdict panicked on empty stats: %v", r)
		}
	}()

	got := Verdict(stats, []string{"cust-000", "cust-001"}, "noisy", 50, 0.5)

	if got.Pass {
		t.Fatalf("expected Pass=false for empty stats, got Report=%+v", got)
	}
	if got.NormalDelivered != 0 {
		t.Errorf("NormalDelivered = %d, want 0", got.NormalDelivered)
	}
	if got.NormalDrainMs != 0 {
		t.Errorf("NormalDrainMs = %d, want 0", got.NormalDrainMs)
	}
	if got.NoisyDrainMs != 0 {
		t.Errorf("NoisyDrainMs = %d, want 0", got.NoisyDrainMs)
	}
}

// TestVerdict_NoisyMissingDoesNotDivideByZero ensures that when the noisy
// customer is entirely absent from stats.Customers (e.g. it never
// published or was never seeded), the fairness comparison against a
// zero-length noisy drain time does not panic or produce Inf/NaN, and does
// not spuriously pass.
func TestVerdict_NoisyMissingDoesNotDivideByZero(t *testing.T) {
	normalIDs := []string{"cust-000"}
	customers := map[string]CustomerStats{
		"cust-000": {Received: 50, FirstUnixMs: 1000, LastUnixMs: 1500},
		// "noisy" intentionally absent
	}
	stats := statsWith(50, customers)

	defer func() {
		if r := recover(); r != nil {
			t.Fatalf("Verdict panicked with noisy customer missing: %v", r)
		}
	}()

	got := Verdict(stats, normalIDs, "noisy", 50, 0.5)

	if got.NoisyDelivered != 0 {
		t.Errorf("NoisyDelivered = %d, want 0", got.NoisyDelivered)
	}
	if got.NoisyDrainMs != 0 {
		t.Errorf("NoisyDrainMs = %d, want 0", got.NoisyDrainMs)
	}
	// Normal group had nonzero drain but noisy had none to compare
	// against: fairness on the drain axis cannot be claimed, so this
	// must not pass.
	if got.Pass {
		t.Fatalf("expected Pass=false when noisy customer has no drain data, got Report=%+v", got)
	}
}

// TestReport_StringContainsVerdictLine pins that String() always emits a
// recognizable FAIRNESS: PASS or FAIRNESS: OBSERVE line, which main.go
// relies on for its printed output.
func TestReport_StringContainsVerdictLine(t *testing.T) {
	pass := Report{Pass: true}
	if got := pass.String(); !strings.Contains(got, "FAIRNESS: PASS") {
		t.Errorf("String() = %q, want it to contain FAIRNESS: PASS", got)
	}

	fail := Report{Pass: false, Reasons: []string{"some reason"}}
	if got := fail.String(); !strings.Contains(got, "FAIRNESS: OBSERVE") {
		t.Errorf("String() = %q, want it to contain FAIRNESS: OBSERVE", got)
	}
}
