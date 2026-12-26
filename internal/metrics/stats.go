// Package metrics owns Torana Edge's observability: token and cost accounting
// for proxied requests, the live control-plane feed those numbers are streamed
// to, and the OpenTelemetry exporter that publishes them.
//
// Independent counters use sync/atomic. Related prompt counters and per-plugin
// maps are mutex-guarded.
//
// The doc was declared twice, here and in feed.go, and described only the cost
// tracking — so `go doc` printed one of two identical half-truths depending on
// which file was read first.
package metrics

import (
	"encoding/json"
	"sync"
	"sync/atomic"

	"github.com/torana-edge/torana-edge/internal/economics"
)

// PluginSavings holds one plugin's cumulative compaction savings.
type PluginSavings struct {
	Compactions                int64   `json:"compactions"`
	BytesSaved                 int64   `json:"bytes_saved"`
	Applications               int64   `json:"applications"`
	Transformations            int64   `json:"transformations"`
	CacheReuses                int64   `json:"cache_reuses"`
	EstimatedTokensAvoided     int64   `json:"estimated_tokens_avoided"`
	EstimatedRewriteSpanTokens int64   `json:"estimated_rewrite_span_tokens"`
	EstimatedGrossUSD          float64 `json:"estimated_gross_usd,omitempty"`
	EstimatedNetUSD            float64 `json:"estimated_net_usd,omitempty"`
}

// Stats is an immutable snapshot of a StatsTracker.
type Stats struct {
	TotalRequests  int64 `json:"total_requests"`
	TotalBytesIn   int64 `json:"total_bytes_in"`
	TotalBytesOut  int64 `json:"total_bytes_out"`
	TotalTokensIn  int64 `json:"total_tokens_in"`
	TotalTokensOut int64 `json:"total_tokens_out"`
	// TotalTokensIn retains each provider's native input convention. Full
	// prompt totals count cache hits and writes exactly once across providers.
	TotalPromptTokens       int64    `json:"total_prompt_tokens"`
	PromptCacheReadFraction *float64 `json:"prompt_cache_read_fraction,omitempty"`
	// Prompt-cache accounting: read = input tokens served from the provider's
	// cache, write = tokens written to cache. Rates are provider/model-specific.
	TotalCacheReadTokens       int64                       `json:"total_cache_read_tokens"`
	TotalCacheWriteTokens      int64                       `json:"total_cache_write_tokens"`
	Compactions                int64                       `json:"compactions"`
	BytesSaved                 int64                       `json:"bytes_saved"`
	AuditWriteFailures         int64                       `json:"audit_write_failures"`
	CompactionApplications     int64                       `json:"compaction_applications"`
	CompactionTransformations  int64                       `json:"compaction_transformations"`
	CompactionCacheReuses      int64                       `json:"compaction_cache_reuses"`
	EstimatedTokensAvoided     int64                       `json:"estimated_input_tokens_avoided"`
	EstimatedRewriteSpanTokens int64                       `json:"estimated_cache_rewrite_tokens"`
	EstimatedGrossUSD          *float64                    `json:"estimated_gross_usd,omitempty"`
	EstimatedNetUSD            *float64                    `json:"estimated_net_usd,omitempty"`
	SavingsUnavailable         map[string]int64            `json:"savings_unavailable,omitempty"`
	PerPlugin                  map[string]PluginSavings    `json:"per_plugin,omitempty"`
	PluginCounters             map[string]map[string]int64 `json:"plugin_counters,omitempty"`
}

// StatsTracker records proxy request statistics and compaction savings —
// the numbers behind Torana's cost-saving value proposition.
type StatsTracker struct {
	totalRequests              int64
	totalBytesIn               int64
	totalBytesOut              int64
	totalTokensIn              int64
	totalTokensOut             int64
	compactions                int64
	bytesSaved                 int64
	auditWriteFailures         int64
	compactionApplications     int64
	compactionTransformations  int64
	compactionCacheReuses      int64
	estimatedTokensAvoided     int64
	estimatedRewriteSpanTokens int64

	mu                    sync.Mutex
	totalCacheReadTokens  int64
	totalCacheWriteTokens int64
	totalPromptTokens     int64
	promptReadTokens      int64
	perPlugin             map[string]*PluginSavings
	pluginCounters        map[string]map[string]int64
	estimatedGrossUSD     float64
	estimatedNetUSD       float64
	estimatedGrossCount   int64
	estimatedNetCount     int64
	savingsUnavailable    map[string]int64
}

// NewStatsTracker creates a zeroed StatsTracker.
func NewStatsTracker() *StatsTracker {
	return &StatsTracker{
		perPlugin:          map[string]*PluginSavings{},
		pluginCounters:     map[string]map[string]int64{},
		savingsUnavailable: map[string]int64{},
	}
}

// RecordRequest records a single proxied request.
func (s *StatsTracker) RecordRequest(bytesIn, bytesOut int64) {
	atomic.AddInt64(&s.totalRequests, 1)
	atomic.AddInt64(&s.totalBytesIn, bytesIn)
	atomic.AddInt64(&s.totalBytesOut, bytesOut)
}

// RecordTokens accumulates provider-reported token usage. Zero counts
// (provider didn't report) are a no-op.
func (s *StatsTracker) RecordTokens(in, out int64) {
	if in > 0 {
		atomic.AddInt64(&s.totalTokensIn, in)
	}
	if out > 0 {
		atomic.AddInt64(&s.totalTokensOut, out)
	}
}

// RecordPromptUsage keeps the native cache counters for compatibility. Pair
// reads with their full input at ingestion: a missing or overflowing total
// must not count its cache hits against another request's prompt.
func (s *StatsTracker) RecordPromptUsage(total, read, write int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.totalCacheReadTokens += max(read, 0)
	s.totalCacheWriteTokens += max(write, 0)
	if total > 0 && read >= 0 && read <= total {
		s.totalPromptTokens += total
		s.promptReadTokens += read
	}
}

// RecordCompaction records one tool-result compaction and its savings,
// attributed to the plugin that reported it.
func (s *StatsTracker) RecordCompaction(plugin string, originalBytes, finalBytes int64) {
	atomic.AddInt64(&s.compactions, 1)
	saved := originalBytes - finalBytes
	if saved > 0 {
		atomic.AddInt64(&s.bytesSaved, saved)
	}
	if plugin == "" {
		return
	}
	atomic.AddInt64(&s.compactionApplications, 1)
	s.mu.Lock()
	defer s.mu.Unlock()
	ps := s.perPlugin[plugin]
	if ps == nil {
		ps = &PluginSavings{}
		s.perPlugin[plugin] = ps
	}
	ps.Compactions++
	ps.Applications++
	if saved > 0 {
		ps.BytesSaved += saved
	}
}

// RecordCompactionReport records the canonical batch report. Pricing arguments are
// optional; absent or incomplete prices preserve token/byte metrics and add an
// explicit reason instead of inventing a dollar estimate.
func (s *StatsTracker) RecordCompactionReport(plugin string, report economics.CompactionReport, targetPricing, summarizerPricing *economics.ModelPricing) {
	report.Normalize()
	// Preserve the application-oriented aggregate counters. A batch is one
	// application regardless of candidate count.
	s.RecordCompaction(plugin, report.OriginalBytes, report.FinalBytes)
	atomic.AddInt64(&s.estimatedTokensAvoided, report.EstimatedTokensRemoved)
	if report.Source == "transformation" {
		atomic.AddInt64(&s.compactionTransformations, 1)
		atomic.AddInt64(&s.estimatedRewriteSpanTokens, report.EstimatedRewriteSpanTokens)
	} else if report.Source == "cache_reuse" {
		atomic.AddInt64(&s.compactionCacheReuses, 1)
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	ps := s.perPlugin[plugin]
	if ps != nil {
		ps.EstimatedTokensAvoided += report.EstimatedTokensRemoved
		if report.Source == "transformation" {
			ps.Transformations++
			ps.EstimatedRewriteSpanTokens += report.EstimatedRewriteSpanTokens
		} else if report.Source == "cache_reuse" {
			ps.CacheReuses++
		}
	}
	if targetPricing == nil {
		s.savingsUnavailable[economics.UnavailablePricing]++
		return
	}
	est := economics.EstimateApplicationSavings(report, *targetPricing, summarizerPricing)
	if est.EstimatedGrossUSD != nil {
		s.estimatedGrossUSD += *est.EstimatedGrossUSD
		s.estimatedGrossCount++
		if ps != nil {
			ps.EstimatedGrossUSD += *est.EstimatedGrossUSD
		}
	}
	if est.EstimatedNetUSD != nil {
		s.estimatedNetUSD += *est.EstimatedNetUSD
		s.estimatedNetCount++
		if ps != nil {
			ps.EstimatedNetUSD += *est.EstimatedNetUSD
		}
	}
	if est.UnavailableReason != "" {
		s.savingsUnavailable[est.UnavailableReason]++
	}
}

// RecordAuditWriteFailure records a durable audit sink failure. The request is
// never retried and the caller response is never rewritten after delivery.
func (s *StatsTracker) RecordAuditWriteFailure() {
	atomic.AddInt64(&s.auditWriteFailures, 1)
}

// RecordPluginCounter adds delta to a named counter scoped to the calling
// plugin. A zero delta is a no-op.
func (s *StatsTracker) RecordPluginCounter(plugin, counter string, delta int64) {
	if delta == 0 || plugin == "" || counter == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	m := s.pluginCounters[plugin]
	if m == nil {
		m = map[string]int64{}
		s.pluginCounters[plugin] = m
	}
	if !validPluginTelemetryName(counter) {
		m[pluginCounterOverflow]++
		return
	}
	if _, exists := m[counter]; !exists {
		regularNames := len(m)
		if _, hasOverflow := m[pluginCounterOverflow]; hasOverflow {
			regularNames--
		}
		if regularNames >= maxPluginCounterNames {
			m[pluginCounterOverflow]++
			return
		}
	}
	m[counter] += delta
}

// Snapshot returns a copy of the current state.
func (s *StatsTracker) Snapshot() Stats {
	snap := Stats{
		TotalRequests:              atomic.LoadInt64(&s.totalRequests),
		TotalBytesIn:               atomic.LoadInt64(&s.totalBytesIn),
		TotalBytesOut:              atomic.LoadInt64(&s.totalBytesOut),
		TotalTokensIn:              atomic.LoadInt64(&s.totalTokensIn),
		TotalTokensOut:             atomic.LoadInt64(&s.totalTokensOut),
		Compactions:                atomic.LoadInt64(&s.compactions),
		BytesSaved:                 atomic.LoadInt64(&s.bytesSaved),
		AuditWriteFailures:         atomic.LoadInt64(&s.auditWriteFailures),
		CompactionApplications:     atomic.LoadInt64(&s.compactionApplications),
		CompactionTransformations:  atomic.LoadInt64(&s.compactionTransformations),
		CompactionCacheReuses:      atomic.LoadInt64(&s.compactionCacheReuses),
		EstimatedTokensAvoided:     atomic.LoadInt64(&s.estimatedTokensAvoided),
		EstimatedRewriteSpanTokens: atomic.LoadInt64(&s.estimatedRewriteSpanTokens),
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	snap.TotalCacheReadTokens = s.totalCacheReadTokens
	snap.TotalCacheWriteTokens = s.totalCacheWriteTokens
	snap.TotalPromptTokens = s.totalPromptTokens
	if s.totalPromptTokens > 0 {
		fraction := float64(s.promptReadTokens) / float64(s.totalPromptTokens)
		snap.PromptCacheReadFraction = &fraction
	}
	if s.estimatedGrossCount > 0 {
		gross := s.estimatedGrossUSD
		snap.EstimatedGrossUSD = &gross
	}
	if s.estimatedNetCount > 0 {
		net := s.estimatedNetUSD
		snap.EstimatedNetUSD = &net
	}
	if len(s.savingsUnavailable) > 0 {
		snap.SavingsUnavailable = make(map[string]int64, len(s.savingsUnavailable))
		for reason, count := range s.savingsUnavailable {
			snap.SavingsUnavailable[reason] = count
		}
	}
	if len(s.perPlugin) > 0 {
		snap.PerPlugin = make(map[string]PluginSavings, len(s.perPlugin))
		for name, ps := range s.perPlugin {
			snap.PerPlugin[name] = *ps
		}
	}
	if len(s.pluginCounters) > 0 {
		snap.PluginCounters = make(map[string]map[string]int64, len(s.pluginCounters))
		for plugin, counters := range s.pluginCounters {
			cp := make(map[string]int64, len(counters))
			for k, v := range counters {
				cp[k] = v
			}
			snap.PluginCounters[plugin] = cp
		}
	}
	return snap
}

// MarshalJSON implements json.Marshaler.
func (s *StatsTracker) MarshalJSON() ([]byte, error) {
	return json.Marshal(s.Snapshot())
}
