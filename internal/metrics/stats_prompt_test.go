package metrics

import "testing"

func TestPromptUsageRequiresMatchingReadsAndInput(t *testing.T) {
	s := NewStatsTracker()
	s.RecordPromptUsage(0, 0, 0)
	s.RecordPromptUsage(0, 8, 0) // unusable canonical total
	s.RecordPromptUsage(5, 6, 0) // inconsistent report
	if got := s.Snapshot(); got.TotalPromptTokens != 0 || got.PromptCacheReadFraction != nil || got.TotalCacheReadTokens != 14 {
		t.Fatalf("unexpected initial stats: %+v", got)
	}
	s.RecordPromptUsage(100, 0, 40)
	if got := s.Snapshot(); got.PromptCacheReadFraction == nil || *got.PromptCacheReadFraction != 0 {
		t.Fatalf("zero hits with a positive denominator should have a fraction: %+v", got)
	}
	s.RecordPromptUsage(200, 150, 10)
	got := s.Snapshot()
	if got.TotalPromptTokens != 300 || got.PromptCacheReadFraction == nil || *got.PromptCacheReadFraction != 0.5 ||
		got.TotalCacheReadTokens != 164 || got.TotalCacheWriteTokens != 50 {
		t.Fatalf("expected 150 valid reads out of 300 prompt tokens: %+v", got)
	}
}
