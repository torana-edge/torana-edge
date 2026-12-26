// Package proxy implements the Torana Edge reverse proxy engine.
//
// It sits between a developer agent harness (e.g., oh-my-pi) and cloud
// LLM providers. Requests arrive at /provider/<name>/<path> and are routed
// to the matching upstream. A WASM plugin pipeline (internal/plugin +
// internal/wasm) intercepts every request/response pair.
package proxy

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/net/http/httpguts"
	"google.golang.org/protobuf/proto"

	credentialapi "github.com/torana-edge/torana-edge/credential"
	"github.com/torana-edge/torana-edge/internal/auditlog"
	"github.com/torana-edge/torana-edge/internal/bridge"
	"github.com/torana-edge/torana-edge/internal/cache"
	"github.com/torana-edge/torana-edge/internal/controlplane"
	"github.com/torana-edge/torana-edge/internal/conversation"
	"github.com/torana-edge/torana-edge/internal/credentialstore"
	"github.com/torana-edge/torana-edge/internal/economics"
	"github.com/torana-edge/torana-edge/internal/effort"
	"github.com/torana-edge/torana-edge/internal/engine"
	"github.com/torana-edge/torana-edge/internal/engine/pbconv"
	"github.com/torana-edge/torana-edge/internal/format"
	"github.com/torana-edge/torana-edge/internal/format/gemini"
	"github.com/torana-edge/torana-edge/internal/format/openai"
	"github.com/torana-edge/torana-edge/internal/mcpauth"
	"github.com/torana-edge/torana-edge/internal/mcpserver"
	"github.com/torana-edge/torana-edge/internal/metrics"
	"github.com/torana-edge/torana-edge/internal/mitm"
	"github.com/torana-edge/torana-edge/internal/plugin"
	"github.com/torana-edge/torana-edge/internal/pluginfiles"
	"github.com/torana-edge/torana-edge/internal/pluginhttp"
	"github.com/torana-edge/torana-edge/internal/pluginstate"
	"github.com/torana-edge/torana-edge/internal/provider"
	"github.com/torana-edge/torana-edge/internal/secret"
	"github.com/torana-edge/torana-edge/internal/suggest"
	"github.com/torana-edge/torana-edge/internal/wasm"
	pb "github.com/torana-edge/torana-plugin-sdk/pb/v1"
	pbjsontext "github.com/torana-edge/torana-plugin-sdk/pb/v1/jsontext"
)

const maxBodySize = 10 * 1024 * 1024 // 10 MB
const secretSetSentinel = "__set__"
const maxPluginResponseHeaders = 64
const maxPluginResponseHeaderBytes = 16 * 1024
const reverseProxyBufferBytes = 32 * 1024

func debugEnabled() bool {
	return strings.EqualFold(strings.TrimSpace(os.Getenv("TORANA_LOG_LEVEL")), "debug")
}

// reverseProxyBufferPool owns only httputil's transient response-copy buffers.
// ReverseProxy otherwise allocates 32 KiB for every request. The standard
// library's BufferPool contract makes this lifetime explicit: a buffer is not
// returned until that response copy has finished, so concurrent requests never
// alias it and sync.Pool may discard idle memory whenever the GC needs to.
type reverseProxyBufferPool struct {
	pool sync.Pool
}

type reverseProxyBuffer [reverseProxyBufferBytes]byte

func (p *reverseProxyBufferPool) Get() []byte {
	if buffer, ok := p.pool.Get().(*reverseProxyBuffer); ok {
		return buffer[:]
	}
	return new(reverseProxyBuffer)[:]
}

func (p *reverseProxyBufferPool) Put(buffer []byte) {
	if cap(buffer) < reverseProxyBufferBytes {
		return
	}
	p.pool.Put((*reverseProxyBuffer)(buffer[:reverseProxyBufferBytes]))
}

var allowedPluginResponseHeaders = map[string]struct{}{
	"Content-Language": {},
	"Content-Type":     {},
}

func applyPluginResponseHeaders(dst http.Header, encoded []byte) error {
	if len(encoded) == 0 {
		return nil
	}
	if len(encoded) > maxPluginResponseHeaderBytes {
		return fmt.Errorf("encoded response headers too large")
	}
	var headers map[string][]string
	if err := json.Unmarshal(encoded, &headers); err != nil {
		return err
	}
	if len(headers) > maxPluginResponseHeaders {
		return fmt.Errorf("too many response headers")
	}
	total := 0
	for name, values := range headers {
		canonical := http.CanonicalHeaderKey(name)
		if canonical == "" || !httpguts.ValidHeaderFieldName(canonical) {
			return fmt.Errorf("invalid header name")
		}
		if _, allowed := allowedPluginResponseHeaders[canonical]; !allowed {
			return fmt.Errorf("response header %q is not allowed", canonical)
		}
		for _, value := range values {
			total += len(canonical) + len(value)
			if total > maxPluginResponseHeaderBytes {
				return fmt.Errorf("response headers too large")
			}
			if !httpguts.ValidHeaderFieldValue(value) {
				return fmt.Errorf("invalid value for header %q", canonical)
			}
			dst.Add(canonical, value)
		}
	}
	return nil
}

// Config holds everything needed to start the proxy server.
type Config struct {
	// Port is the TCP port the proxy listens on (e.g. "8080").
	Port string
	// HostVersion is the executable build version used for optional plugin
	// compatibility checks. Development builds may leave it non-semantic.
	HostVersion string

	// Providers is the provider configuration (URLs, formats).
	Providers provider.Config

	// DefaultProvider routes requests without a /provider/<name>/ prefix
	// to this provider. Empty means no default — such requests get 502.
	DefaultProvider string

	// ConfigPath is the path to the config file on disk for persistence.
	ConfigPath string
	// InstanceRecordPath is set only by the binary while it owns instance.lock.
	InstanceRecordPath string
}

// Server wraps the HTTP listener, the reverse proxy, and the WASM plugin
// pipeline that runs on every request/response cycle.
type Server struct {
	configMu                sync.RWMutex
	controlPlaneRevisionKey string
	instanceID              string
	startedAt               time.Time
	stopRequested           chan struct{}
	stopOnce                sync.Once
	// controlPlaneMutationMu serializes the complete read-modify-persist-apply
	// transaction across every administrative write endpoint. Per-resource
	// locks are too narrow here: a settings save and a plugin save both replace
	// the same provider.Config file and in-memory snapshot.
	controlPlaneMutationMu sync.Mutex
	rebuildMu              sync.Mutex
	// retirement tracks every displaced generation, not just the last active
	// pipeline. Guarded by rebuildMu; cache closure joins a snapshot of these.
	retirements     []<-chan struct{}
	listenerMu      sync.Mutex
	mitmMu          sync.Mutex
	listener        net.Listener
	mitmSrv         *mitm.Server
	mitmCfg         provider.MITMConfig
	bindHost        string
	configPath      string
	config          Config
	secrets         *secret.Store
	credentialMu    sync.RWMutex
	credentials     *credentialapi.Registry
	credentialStore *credentialstore.Store
	pluginFiles     *pluginfiles.Store
	pluginHTTP      *pluginhttp.Client
	proxy           *httputil.ReverseProxy
	httpServer      *http.Server
	stats           *metrics.StatsTracker
	// feed is the bounded in-memory ring buffer of recent per-request events,
	// exposed via /_torana/api/feed (snapshot) and /_torana/api/stream (SSE).
	feed *metrics.RequestFeed
	// auditWriter is the default-off, operator-owned sensitive JSONL sink.
	// auditMu keeps a completed append on the old writer from racing an atomic
	// settings swap and close.
	auditMu           sync.RWMutex
	auditWriter       *auditlog.Writer
	auditNextErrorLog atomic.Int64
	// WASM plugin pipeline (loaded when configured)
	pluginPipeline atomic.Value // *plugin.PluginPipeline
	// True when a hot reload failed and the last known-good pipeline remains
	// active.
	pluginReloadDegraded atomic.Bool
	// sharedCache is the cross-request plugin state store shared by every
	// runtime this server builds (survives hot-reloads; redis backend
	// survives restarts). Closed on Shutdown, after the pipeline drains.
	sharedCache cache.Store
	// cacheMu guards sharedCache: ReconfigureCache may swap it at runtime while
	// other readers inspect it outside the pipeline rebuild transaction.
	cacheMu     sync.RWMutex
	rateLimiter *RateLimiter
	// conversations tracks recently seen conversations (metadata only, never
	// prompt content) so the control plane and plugins can name one. Bounded
	// and self-expiring; closed on Shutdown.
	conversations *conversation.Registry
	// watchCancel stops the plugin hot-reload watcher on Shutdown.
	watchCancel context.CancelFunc
	watchDone   <-chan struct{}
	// ticker drives run_on_tick. Nil when ticks are not configured.
	ticker *tickScheduler
	// pluginState is durable per-plugin storage (env.state_*), kept beside the
	// managed config. Nil when there is no config path to anchor it to.
	pluginState    *pluginstate.Store
	suggestions    *suggest.Store
	mcpTokens      *mcpauth.Manager
	mcpMu          sync.Mutex
	mcpHandler     *mcpserver.Handler
	mcpRetired     []*mcpserver.Handler
	mcpStopping    bool
	mcpLimits      *RateLimiter
	mcpCorrelation *mcpserver.Correlator
	// Protected by controlPlaneMutationMu, like its registry/config snapshot.
	mcpCatalog *mcpPolicySnapshot
	// egress meters plugin-originated provider requests against per-plugin
	// budgets, so a plugin cannot spend without a ceiling an operator set.
	egress *egressMeter
}

type routeContextKey struct{}

func isOpenAIResponsesRequest(chat *engine.ChatRequest) bool {
	// The variant is a typed host-only topology fact: plugins can neither
	// forge nor lose it (restored at the pipeline boundary).
	return chat != nil && chat.OpenAIVariant == engine.OpenAIResponses
}

func applyOpenAIResponsesCompaction(chat *engine.ChatRequest, p provider.Provider) bool {
	if !isOpenAIResponsesRequest(chat) || p.ResponsesCompaction == nil {
		return false
	}
	if !chat.ProviderExtensions.IsAbsent() {
		if m, _, err := chat.ProviderExtensions.DecodeObject(); err == nil {
			if _, supplied := m["context_management"]; supplied {
				return false
			}
		}
	}
	cm, _ := json.Marshal([]any{map[string]any{
		"type":              "compaction",
		"compact_threshold": p.ResponsesCompaction.CompactThreshold,
	}})
	upd, err := chat.ProviderExtensions.SetMember("context_management", cm)
	if err != nil {
		return false
	}
	chat.ProviderExtensions = upd
	return true
}

type RouteContext struct {
	ProviderName string
	StrippedPath string
	Identity     string
	// Block, when set by the Director, tells the transport to return this
	// synthetic provider-shaped response instead of calling upstream. Set by
	// plugin vetoes (env.block_request) and by the host's own input-validation
	// rejections (renderInvalidRequest).
	Block *BlockResponse
}

// BlockResponse is a synthetic, provider-shaped response the transport
// returns verbatim; no upstream call is made. Produced by plugin vetoes
// (env.block_request) and by the host's input-validation rejections
// (renderInvalidRequest); the constructor names the owner in each case.
type BlockResponse struct {
	Status      int
	ContentType string
	Body        []byte
}

// reqCounter issues unique request IDs used to scope plugin state.
var reqCounter atomic.Uint64

type reqStateKey struct{}

// reqState carries per-request data from the HTTP handler into the
// Director, ModifyResponse, and WASM host calls (via context).
type reqState struct {
	ID uint64
	// inboundBody is the immutable, size-checked body snapshot owned by the
	// HTTP boundary. Rewrite consumes the same bytes instead of reading the
	// reset request body a second time. inboundBodySet distinguishes an
	// accepted empty body from alternate ReverseProxy entry points that did
	// not pass through the boundary.
	inboundBody    []byte
	inboundBodySet bool
	// Intercepted is true only after a configured format positively recognizes
	// this method/path as inference traffic. Auxiliary harness/provider APIs
	// remain transparent and must never enter the sensitive audit.
	Intercepted bool
	// Audit fields are host-owned snapshots of the accepted request. They never
	// affect provider serialization or plugin input.
	InitialModel              string
	ReportedModel             string
	AuditUpstreamRequestBytes int64
	AuditErrorCode            string
	AuditToolCalls            []auditlog.ToolCall
	// CallerCredentials is an immutable ingress snapshot. Provider-managed
	// credentials may replace request headers later, so retries and routing
	// must never infer caller authentication from a mutated request.
	CallerCredentials callerCredentials
	// Pipeline is the plugin pipeline pinned for this request's entire
	// lifetime (Acquire held until the handler's deferred Release). Every
	// phase — Director, stream hooks, ModifyResponse, EndRequest — MUST
	// use this instead of re-loading s.pluginPipeline: a hot-reload swap
	// mid-request would otherwise drain and close the runtime holding this
	// request's meta state (fragment buffers, mutation registry).
	Pipeline *plugin.PluginPipeline

	// Observability fields, populated across phases and read by the handler
	// after ServeHTTP to emit host request metrics. Model/Provider are set in
	// the Director; UpstreamStatus in ModifyResponse.
	Model          string
	Provider       string
	UpstreamStatus int
	// Start marks when the handler began proxying (drives _response.duration_ms
	// and the host latency metric).
	Start time.Time
	// UsageIn/UsageOut are provider-reported token counts, captured from the
	// stream usage frame or the JSON usage object. Zero when the provider
	// didn't report.
	UsageIn  int
	UsageOut int
	// UsageFormat is the actual upstream response format, not the inbound
	// harness format. Anthropic reports cache tokens outside input_tokens.
	UsageFormat string
	// UsageReported distinguishes a provider-reported all-zero usage object
	// from a response that did not report usage at all.
	UsageReported bool
	// UsageCacheRead/UsageCacheWrite are the provider-reported prompt-cache
	// token counts (read = served from cache, write = written to cache).
	// Zero when the provider didn't report or nothing was cached.
	UsageCacheRead  int
	UsageCacheWrite int
	// UsageInjected marks that the Director opted an openai stream into
	// stream_options.include_usage on the caller's behalf; the resulting
	// usage frame is consumed host-side and never forwarded to the client.
	UsageInjected bool
	// ConversationID is the durable label for the conversation this request
	// belongs to, derived from the canonical IR before any plugin runs.
	// Empty when the request could not be identified.
	ConversationID string
	// NoticeEnabled is pinned at request admission. Unknown harnesses and
	// sources not explicitly approved for byte-stable replay stay UI/CLI only.
	NoticeEnabled bool
	NoticeProbe   bool
	NoticeSource  string
	// UserTurn is the durable suggestion-lifecycle counter. A tool-result
	// continuation retains the preceding user's ordinal.
	UserTurn uint64
	// CachePrefixKey fingerprints the provider-side cache entry this request
	// will hit, computed after routing and plugin mutation so it describes what
	// actually goes on the wire. Unlike ConversationID it moves whenever the
	// prefix or model changes.
	CachePrefixKey string
	// Path is the provider-stripped request path, kept because the proxy never
	// synthesizes a chat path and anything replaying this conversation needs
	// the one the caller used.
	Path string
	// Synthetic marks a complete host-local provider-shaped response: served
	// by a plugin (env.respond_request) or by the host's own input-validation
	// rejection (a body a known configured format cannot parse). The
	// transport returns it verbatim and ModifyResponse must not re-parse it,
	// record an upstream status, or run response hooks over it.
	Synthetic bool
	// Verdict is the control-plane outcome applied by the plugin pipeline:
	// "block" (env.block_request), "respond" (env.respond_request),
	// "route" (env.route_request), or "transform" (accepted request rewrite).
	// Empty when the pipeline passes the request without a verdict or rewrite.
	Verdict string
	// VerdictPlugin names the plugin that issued Verdict. v1 carried verdicts
	// as anonymous ToranaMeta keys, so an operator seeing a blocked request
	// could not tell which plugin blocked it — the first question anyone asks.
	VerdictPlugin string
	// TransformedBy names accepted request rewrites for the in-memory feed.
	TransformedBy []string
	// RouteAttempted includes refused plugin route verdicts, which otherwise
	// disappear behind the fail-open behavior of applyRoute.
	RouteAttempted bool
	RoutePlugin    string
	RouteRefused   string
	// RouteProvider/RouteModel describe the plugin verdict at application time.
	// Provider/Model can subsequently change when an upstream fails over.
	RouteProvider   string
	RouteModel      string
	RequestedEffort pb.Effort
	EffortLevel     string
	EffortStatus    string
	// PluginFailure marks a plugin failure on an OBSERVATIONAL path, where
	// failure_mode cannot be applied because the response has already gone to
	// the caller. Recorded so the failure is visible to an operator rather than
	// the host claiming a block it did not perform.
	PluginFailure bool
	// streamDone closes when the streaming goroutine has finished, INCLUDING
	// the observational after-response hook.
	//
	// That goroutine closes the pipe before running the hook, so EOF lets
	// ReverseProxy.ServeHTTP return while the hook is still executing. Without
	// waiting, the handler recorded the feed and ran EndRequest concurrently:
	// plugin_failure was nondeterministically missing, request-scoped metadata
	// could be deleted out from under the hook, and reqState was read and
	// written by two goroutines at once.
	//
	// COST, stated plainly: waiting here IS on the client's critical path.
	// Closing the pipe does not give the client EOF — Go's HTTP server writes
	// the chunked terminator (or HTTP/2 END_STREAM) when the HANDLER returns,
	// so a client reading to EOF waits for this hook and every preceding
	// drain. An earlier comment claimed the opposite; it was wrong, and wrong
	// in the same way as the deferred-cleanup comment it replaced.
	//
	// So an observational streaming hook can add up to the per-plugin call
	// timeout (90s by default), times the number of plugins declaring it, to transport
	// completion. Clients that stop on the protocol sentinel ([DONE], or the
	// provider's stop event) do not notice, because those bytes are already
	// written; clients that wait for HTTP completion do.
	//
	// This is a DELIBERATE first cut: correctness of request-state lifetime
	// over latency, while there are no users. Making observational
	// post-processing genuinely off the response path needs a non-cancelled
	// bounded context and moves cleanup and final metrics ownership to the
	// finalizer. Not done; no issue tracks it.
	//
	// Set in ModifyResponse, which runs inside ServeHTTP on the handler's own
	// goroutine, so the handler's later read is ordered after the write.
	streamDone chan struct{}
	// OriginalReq is the pristine pre-pipeline request (pb bytes), snapshotted
	// only when a loaded plugin holds env.original_request.
	OriginalReq []byte
	// OriginalReqSet marks that the snapshot was actually taken. Presence is
	// not length: an all-default ChatRequest marshals to zero bytes, so a
	// captured empty request and an uncaptured one are the same slice.
	OriginalReqSet bool
	// OriginalResp is the raw upstream response body (non-streaming JSON path
	// only), stashed before response hooks run, only when a loaded plugin
	// holds env.original_response.
	OriginalResp []byte
	// OriginalRespSet marks capture. An upstream body can legitimately be
	// empty, so again this is separate from length.
	OriginalRespSet bool
	// CompactionReports are queued by request-side WASM host calls and priced
	// only after routing has selected the final provider/model.
	CompactionReports []attributedCompactionReport
	InitialProvider   string
	InitialFormat     string
	// ActualFormat and ActualPath describe the most recent upstream attempt.
	// InitialFormat and Path remain the caller contract used by audit and the
	// conversation registry, even when a bridge synthesizes another endpoint.
	ActualFormat               string
	ActualPath                 string
	BridgeClient               bridge.Protocol
	PendingRoute               *wasm.RouteVerdict
	CompactionRequestPrepared  bool
	CompactionReportsCommitted bool
}

type attributedCompactionReport struct {
	Plugin     string
	Report     economics.CompactionReport
	Target     wasm.PricingResource
	Summarizer *wasm.PricingResource
}

// responseMeta builds the _response signal handed to run_after_response so
// plugins can observe latency, upstream status, and token usage.
func (rs *reqState) responseMeta() map[string]any {
	durationMs := 0.0
	if !rs.Start.IsZero() {
		durationMs = float64(time.Since(rs.Start).Microseconds()) / 1000
	}
	inputTotal, validInput := rs.canonicalInputTokens()
	if !validInput {
		inputTotal = 0
	}
	return map[string]any{
		"duration_ms":     durationMs,
		"upstream_status": rs.UpstreamStatus,
		"usage": map[string]any{
			"input_tokens":       inputTotal,
			"output_tokens":      rs.UsageOut,
			"cache_read_tokens":  rs.UsageCacheRead,
			"cache_write_tokens": rs.UsageCacheWrite,
		},
	}
}

// chatResponse builds the canonical response handed to run_after_response.
//
// One builder for all three paths on purpose. v1 had each path fill a
// ChatRequest its own way -- a synthesized assistant message, model plus
// metadata with no messages, and on the streaming path the outbound REQUEST --
// so what a plugin received depended on a path it could not observe. Sharing
// the construction is what stops that returning.
//
// msg is the assistant's reply, or nil when there is none (upstream error, or
// a streamed body already sent).
//
// id is the PROVIDER's message id, empty when the path does not surface one.
// reqState.ID is a host-internal counter and deliberately not used here:
// putting it in a provider-shaped field would hand plugins a value that looks
// like an upstream identifier and is not.
func (rs *reqState) chatResponse(model, id string, msg *engine.ResponseMessage, finishReason string) *engine.ChatResponse {
	var durationMS int64
	if !rs.Start.IsZero() {
		durationMS = time.Since(rs.Start).Milliseconds()
	}
	response := &engine.ChatResponse{
		Model:             model,
		Provider:          rs.Provider,
		CompletedAtUnixMS: time.Now().UnixMilli(),
		ID:                id,
		Message:           msg,
		FinishReason:      finishReason,
		UpstreamStatus:    rs.UpstreamStatus,
		DurationMS:        durationMS,
	}
	if rs.RouteAttempted {
		if rs.EffortStatus == "" {
			rs.EffortStatus = "unchanged"
		}
		var refused *string
		if rs.RouteRefused != "" {
			refused = &rs.RouteRefused
		}
		response.ToranaMetaJSON, _ = json.Marshal(map[string]any{
			"_route_applied": map[string]any{
				"provider": rs.RouteProvider, "model": rs.RouteModel,
				"effort": rs.EffortLevel, "effort_status": rs.EffortStatus,
				"verdict_plugin": rs.RoutePlugin, "refused": refused,
				"served_by": rs.Provider, "served_model": rs.Model,
				"failover": rs.Provider != rs.RouteProvider,
			},
		})
	}
	if inputTotal, ok := rs.canonicalInputTokens(); rs.UsageReported && ok {
		response.Usage = &engine.StreamUsage{
			InputTokens:      inputTotal,
			OutputTokens:     rs.UsageOut,
			CacheReadTokens:  rs.UsageCacheRead,
			CacheWriteTokens: rs.UsageCacheWrite,
		}
	}
	return response
}

// Plugin-visible input_tokens always means the full prompt size. Provider
// accounting in reqState stays in the native shape so billing and client wire
// serialization retain their existing semantics.
func (rs *reqState) canonicalInputTokens() (int, bool) {
	for _, count := range []int{rs.UsageIn, rs.UsageOut, rs.UsageCacheRead, rs.UsageCacheWrite} {
		if count < 0 || int64(count) > math.MaxInt32 {
			return 0, false
		}
	}
	total := int64(rs.UsageIn)
	if rs.UsageFormat == "anthropic" {
		total += int64(rs.UsageCacheRead) + int64(rs.UsageCacheWrite)
	}
	if total > math.MaxInt32 {
		return 0, false
	}
	return int(total), true
}

// mergeUsage folds a usage frame into the request state without zeroing
// counts a previous frame already reported (Anthropic splits input and output
// usage across message_start and message_delta).
func (rs *reqState) mergeUsage(u *engine.StreamUsage) {
	if u == nil {
		return
	}
	rs.UsageReported = true
	if u.InputTokens > 0 {
		rs.UsageIn = u.InputTokens
	}
	if u.OutputTokens > 0 {
		rs.UsageOut = u.OutputTokens
	}
	if u.CacheReadTokens > 0 {
		rs.UsageCacheRead = u.CacheReadTokens
	}
	if u.CacheWriteTokens > 0 {
		rs.UsageCacheWrite = u.CacheWriteTokens
	}
}

// recordCompactionReports resolves prices after routing. Missing providers,
// models, or rates are intentionally passed through as nil so /stats records
// an explicit unavailable reason rather than a guessed dollar value.
func (s *Server) recordCompactionReports(rs *reqState) {
	if rs == nil || !rs.CompactionReportsCommitted || len(rs.CompactionReports) == 0 {
		return
	}
	defer func() {
		rs.CompactionReports = nil
		rs.CompactionReportsCommitted = false
	}()
	for _, attributed := range rs.CompactionReports {
		report := attributed.Report
		// Provider/model cross the guest envelope for observability only. The
		// request that actually reached the upstream owns their values.
		report.Provider = rs.Provider
		report.Model = rs.Model
		targetPricing, summarizerPricing := compactionPricing(rs.Provider, rs.Model, report, attributed.Target, attributed.Summarizer)
		s.stats.RecordCompactionReport(attributed.Plugin, report, targetPricing, summarizerPricing)
		metrics.RecordPluginSavings(context.Background(), attributed.Plugin, report.OriginalBytes-report.FinalBytes)
		metrics.RecordCompactionEconomics(context.Background(), attributed.Plugin, report, targetPricing, summarizerPricing)
	}
}

func discardCompactionReports(rs *reqState) {
	if rs == nil {
		return
	}
	rs.CompactionReports = nil
	rs.CompactionRequestPrepared = false
	rs.CompactionReportsCommitted = false
}

func economicsPricing(price *pb.ModelPricing) *economics.ModelPricing {
	if price == nil {
		return nil
	}
	return &economics.ModelPricing{
		InputUSDPerMTok:      price.InputUsdPerMtok,
		OutputUSDPerMTok:     price.OutputUsdPerMtok,
		CacheReadUSDPerMTok:  price.CacheReadUsdPerMtok,
		CacheWriteUSDPerMTok: price.CacheWriteUsdPerMtok,
	}
}

func compactionPricing(providerName, model string, report economics.CompactionReport, targetResource wasm.PricingResource, summarizerResource *wasm.PricingResource) (*economics.ModelPricing, *economics.ModelPricing) {
	targetPricing := economicsPricing(targetResource.Prices[wasm.PricingCoordinate(providerName, model)])
	var summarizerPricing *economics.ModelPricing
	if report.Summarizer != nil && summarizerResource != nil && len(summarizerResource.Prices) == 1 {
		for _, price := range summarizerResource.Prices {
			summarizerPricing = economicsPricing(price)
		}
	}
	return targetPricing, summarizerPricing
}

func (s *Server) evaluateCompaction(ctx context.Context, report economics.CompactionReport, targetResource wasm.PricingResource, summarizerResource *wasm.PricingResource) economics.CompactionDecision {
	rs := reqStateFrom(ctx)
	if rs == nil {
		return economics.CompactionDecision{Reason: economics.UnavailableRouteUnresolved}
	}
	targetName := rs.Provider
	report.Provider = rs.Provider
	report.Model = rs.Model
	// Read the route verdict directly rather than a copy cached when a plugin
	// happened to return a replacement.
	//
	// Routing is a host-call SIDE EFFECT in current ABI, so a route-only plugin
	// correctly returns PassRequest. The cached copy was only refreshed by
	// RequestMutationFunc, which fires on ReplaceRequest — so such a plugin
	// priced compaction against the ORIGINAL provider and model while the
	// request went somewhere else. The old router fixture hid this by
	// returning ReplaceRequest after routing, which is the v1
	// "return the same request" footgun current ABI exists to remove.
	pendingRoute := rs.PendingRoute
	if rs.Pipeline != nil {
		if v := rs.Pipeline.Verdicts(rs.ID).Route(); v != nil {
			pendingRoute = v
		}
	}
	if pendingRoute != nil {
		cfg := s.GetConfig().Providers
		targetName = pendingRoute.Provider
		if targetName == "" {
			targetName = rs.InitialProvider
		}
		targetProvider, ok := cfg.Providers[targetName]
		if !ok || (rs.InitialFormat != "" && targetProvider.Format != rs.InitialFormat) {
			return economics.CompactionDecision{Reason: economics.UnavailableRouteUnresolved}
		}
		report.Provider = targetName
		report.Model = pendingRoute.Model
		if report.Model == "" && exchangeFrom(ctx) != nil && targetProvider.Bridge != nil {
			report.Model = targetProvider.Bridge.Model
		}
		if report.Model == "" {
			report.Model = rs.Model
		}
	}
	target, summarizer := compactionPricing(report.Provider, report.Model, report, targetResource, summarizerResource)
	decision := economics.DecideCompaction(report, target, summarizer)
	if !decision.Apply {
		return decision
	}

	// A request may ultimately run on any configured fallback. Fail closed if
	// one of those routes is wire-incompatible, unpriced, or would make the
	// same batch uneconomic; otherwise a primary-priced decision could produce
	// an optimistic claim after failover.
	cfg := s.GetConfig().Providers
	primary, ok := cfg.Providers[targetName]
	if !ok {
		return economics.CompactionDecision{Reason: economics.UnavailableRouteUnresolved}
	}
	for _, fallbackName := range fallbackNamesForProvider(targetName, cfg) {
		fallback, ok := cfg.Providers[fallbackName]
		if !ok || (primary.Format != "" && fallback.Format != "" && fallback.Format != primary.Format) {
			return economics.CompactionDecision{Reason: economics.UnavailableFallbackUnpriced}
		}
		model := report.Model
		if exchangeFrom(ctx) != nil && fallback.Bridge != nil && fallback.Bridge.Model != "" {
			model = fallback.Bridge.Model
		}
		if model == "" {
			model = rs.Model
		}
		price := economicsPricing(targetResource.Prices[wasm.PricingCoordinate(fallbackName, model)])
		if price == nil || !economics.DecideCompaction(report, price, summarizer).Apply {
			return economics.CompactionDecision{Reason: economics.UnavailableFallbackUnpriced}
		}
	}
	return decision
}

// reqStateFrom returns the request state stashed by the HTTP handler. Missing
// state is explicit: returning a fresh throwaway object made writes appear to
// succeed while silently discarding them.
func reqStateFrom(ctx context.Context) *reqState {
	if rs, ok := ctx.Value(reqStateKey{}).(*reqState); ok {
		return rs
	}
	return nil
}

// ensureReqState repairs alternate ReverseProxy entry points by attaching one
// durable state object to the request. The normal HTTP handler has already
// installed the fully populated state before Rewrite runs.
func ensureReqState(req *http.Request) *reqState {
	if rs := reqStateFrom(req.Context()); rs != nil {
		return rs
	}
	rs := &reqState{}
	*req = *req.WithContext(context.WithValue(req.Context(), reqStateKey{}, rs))
	return rs
}

// requestBodyForRewrite returns the boundary-owned body snapshot. Direct
// ReverseProxy callers that bypass the HTTP boundary retain the historical
// read-once fallback.
func requestBodyForRewrite(req *http.Request) []byte {
	rs := ensureReqState(req)
	if rs.inboundBodySet {
		if req.Body != nil {
			req.Body.Close()
		}
		return rs.inboundBody
	}
	if req.Body == nil {
		return nil
	}
	body, _ := io.ReadAll(io.LimitReader(req.Body, maxBodySize+1))
	req.Body.Close()
	return body
}

// readRequestBody uses the declared length only as an allocation hint. The
// MaxBytesReader passed by the HTTP boundary remains the authority for the
// limit and error semantics. One spare byte lets an exact-length body reach
// EOF without io.ReadAll's geometric growth to roughly twice its size.
func readRequestBody(r io.Reader, contentLength int64) ([]byte, error) {
	if contentLength < 0 || contentLength > maxBodySize {
		return io.ReadAll(r)
	}
	body := make([]byte, 0, int(contentLength)+1)
	for {
		n, err := r.Read(body[len(body):cap(body)])
		body = body[:len(body)+n]
		if err != nil {
			if errors.Is(err, io.EOF) {
				return body, nil
			}
			return body, err
		}
		if len(body) == cap(body) {
			rest, readErr := io.ReadAll(r)
			body = append(body, rest...)
			return body, readErr
		}
	}
}

// --- Construction -----------------------------------------------------------

// New builds a Server and wires the WASM plugin pipeline.
func New(cfg Config) (*Server, error) {
	if cfg.Port == "" {
		cfg.Port = "8080"
	}
	if cfg.Providers.Providers == nil {
		cfg.Providers.Providers = map[string]provider.Provider{}
	}
	if cfg.Providers.Plugins.Dir == "" &&
		(len(cfg.Providers.Plugins.Order) > 0 ||
			len(cfg.Providers.Plugins.HookOrder) > 0 ||
			len(cfg.Providers.Plugins.Config) > 0 ||
			len(cfg.Providers.Plugins.Approvals) > 0) {
		cfg.Providers.Plugins.Dir = provider.DefaultPluginsDir
	}

	// --- stats tracker -----------------------------------------------------
	statsTracker := metrics.NewStatsTracker()
	// Bridge cumulative savings/throughput counters to OTLP (no-op if OTel
	// is disabled; InitOTel runs before New in main).
	metrics.RegisterStatsObservables(statsTracker)

	configPath := cfg.ConfigPath
	if configPath == "" {
		configPath = "config.json"
	}
	secStore, err := secret.Open(filepath.Dir(configPath))
	if err != nil {
		return nil, fmt.Errorf("proxy: secret store: %w", err)
	}
	localCredentials, err := credentialstore.Open(filepath.Join(filepath.Dir(configPath), "credentials.json"), secStore)
	if err != nil {
		return nil, fmt.Errorf("proxy: credential store: %w", err)
	}
	credentialRegistry, err := buildCredentialRegistry(cfg.Providers.Credentials, localCredentials)
	if err != nil {
		return nil, fmt.Errorf("proxy: credentials: %w", err)
	}
	privateFiles, err := pluginfiles.New(filepath.Join(filepath.Dir(configPath), "plugin-data"))
	if err != nil {
		return nil, fmt.Errorf("proxy: plugin files: %w", err)
	}
	// Durable plugin state lives beside the explicitly managed config in bbolt.
	// An embedding that supplies no ConfigPath gets an in-memory store; the CLI
	// always passes its resolved managed-config path.
	statePath := ""
	if cfg.ConfigPath != "" {
		statePath = filepath.Join(filepath.Dir(configPath), "plugin-state.db")
	}
	stateStore, err := pluginstate.New(pluginstate.Options{
		Path: statePath,
	})
	if err != nil {
		return nil, fmt.Errorf("proxy: durable plugin state: %w", err)
	}
	s := &Server{
		controlPlaneRevisionKey: rand.Text(),
		instanceID:              rand.Text(), startedAt: time.Now().UTC(), stopRequested: make(chan struct{}),
		config:          cfg,
		configPath:      configPath,
		secrets:         secStore,
		credentials:     credentialRegistry,
		credentialStore: localCredentials,
		pluginFiles:     privateFiles,
		pluginHTTP:      pluginhttp.New(),
		stats:           statsTracker,
		feed:            metrics.NewRequestFeed(0), // default 200-event ring buffer
		rateLimiter:     NewRateLimiter(cfg.Providers.Limits.RPM, cfg.Providers.Limits.Concurrency),
		conversations:   conversation.New(conversation.Options{}),
		pluginState:     stateStore,
		suggestions:     suggest.New(stateStore),
		mcpTokens:       mcpauth.New(stateStore, secStore),
		mcpLimits:       NewRateLimiter(120, 8),
		mcpCorrelation:  mcpserver.NewCorrelator(),
		egress:          newEgressMeter(),
	}
	cleanupConstruction := func() {
		if raw := s.pluginPipeline.Load(); raw != nil {
			raw.(*plugin.PluginPipeline).DrainAndClose()
		}
		s.cacheMu.Lock()
		if s.sharedCache != nil {
			s.sharedCache.Close()
			s.sharedCache = nil
		}
		s.cacheMu.Unlock()
		s.rateLimiter.Close()
		s.mcpLimits.Close()
		s.conversations.Close()
		_ = s.pluginState.Close()
		s.swapAuditWriter(nil)
	}
	auditWriter, err := openAuditWriter(cfg.Providers.Audit)
	if err != nil {
		cleanupConstruction()
		return nil, fmt.Errorf("proxy: %w", err)
	}
	s.auditWriter = auditWriter

	for name, p := range cfg.Providers.Providers {
		if err := p.ValidateBridge(name); err != nil {
			cleanupConstruction()
			return nil, fmt.Errorf("proxy: %w", err)
		}
		if err := p.ValidateResponsesCompaction(name); err != nil {
			cleanupConstruction()
			return nil, fmt.Errorf("proxy: %w", err)
		}
		if err := p.ValidateCache(name); err != nil {
			cleanupConstruction()
			return nil, fmt.Errorf("proxy: %w", err)
		}
	}
	// --- WASM plugin pipeline (optional) ---------------------------------
	if cfg.Providers.Plugins.Dir != "" {
		// One shared cross-request cache store for every runtime this server
		// ever builds: plugin state (compacted results, PII verdicts) must
		// survive hot-reload swaps, and the redis backend additionally makes
		// it survive restarts / span instances. Fail fast on a bad backend —
		// a deployment that asked for distributed state must not silently
		// fall back to per-process memory.
		cfg.Providers.Cache.Redis.Password = s.resolveSecret(cfg.Providers.Cache.Redis.PasswordEnv, cfg.Providers.Cache.Redis.PasswordEnc)
		sharedCache, err := cache.New(cfg.Providers.Cache)
		if err != nil {
			cleanupConstruction()
			return nil, fmt.Errorf("proxy: %w", err)
		}
		s.setCache(sharedCache)

		if err := s.RebuildPipeline(cfg.Providers.Plugins); err != nil {
			cleanupConstruction()
			return nil, fmt.Errorf("proxy: plugin pipeline: %w", err)
		} else {
			raw := s.pluginPipeline.Load()
			if raw != nil {
				pp := raw.(*plugin.PluginPipeline)
				log.Printf("plugin pipeline: %d plugins loaded", pp.Len())
			}
			watchCtx, watchCancel := context.WithCancel(context.Background())
			s.watchCancel = watchCancel
			watchDone := make(chan struct{})
			s.watchDone = watchDone
			if err := plugin.WatchPlugins(watchCtx, cfg.Providers.Plugins.Dir, s.reloadPluginsFromFilesystem, func(err error) {
				s.pluginReloadDegraded.Store(true)
				log.Printf("plugin reload degraded: %v", err)
			}, func() { close(watchDone) }); err != nil {
				close(watchDone)
				watchCancel()
				cleanupConstruction()
				return nil, fmt.Errorf("proxy: plugin watcher: %w", err)
			}
		}
	}

	// --- reverse proxy ---------------------------------------------------
	// Context keys for stashing format and chat between Director and ModifyResponse.
	type formatCtxKey struct{}

	proxy := &httputil.ReverseProxy{
		BufferPool: &reverseProxyBufferPool{},
		ErrorHandler: func(w http.ResponseWriter, req *http.Request, err error) {
			if rs := reqStateFrom(req.Context()); rs != nil && rs.BridgeClient.Valid() {
				result := bridgeResponseError(rs.BridgeClient, http.StatusBadGateway, nil)
				w.Header().Set("Content-Type", result.ContentType)
				w.WriteHeader(result.Status)
				_, _ = w.Write(result.Body)
				return
			}
			log.Printf("http: proxy error: %v", err)
			w.WriteHeader(http.StatusBadGateway)
		},
		// Rewrite, not Director: Director is deprecated as of Go 1.26. The body
		// below is unchanged — req is pr.Out, the clone ReverseProxy builds for
		// the upstream, which is exactly what Director received. Two behavioural
		// differences come from net/http/httputil itself, both wanted here:
		// inbound X-Forwarded-* and Forwarded headers are stripped rather than
		// appended to (this proxy talks to LLM providers; a caller's IP chain has
		// no business being forwarded to them, and we deliberately do not call
		// pr.SetXForwarded), and unparsable query parameters are dropped.
		Rewrite: func(pr *httputil.ProxyRequest) {
			req := pr.Out
			body := requestBodyForRewrite(req)

			currentCfg := s.GetConfig()
			prov, provName, strippedPath := provider.Resolve(req.URL.Path, currentCfg.Providers)

			// Try default provider fallback for non-prefixed paths.
			if prov == nil && currentCfg.DefaultProvider != "" {
				if dp, ok := currentCfg.Providers.Providers[currentCfg.DefaultProvider]; ok {
					prov = &dp
					provName = currentCfg.DefaultProvider
					strippedPath = req.URL.Path
				}
			}

			if prov == nil {
				// Pass-through: no provider match.
				req.Body = io.NopCloser(bytes.NewReader(body))
				req.ContentLength = int64(len(body))
				return
			}

			// Inject explicit routing metadata so the transport layer (failover)
			// doesn't have to guess from the mutated URL.
			ctx := context.WithValue(req.Context(), routeContextKey{}, &RouteContext{
				ProviderName: provName,
				StrippedPath: strippedPath,
			})
			*req = *req.WithContext(ctx)

			// The incoming contract belongs to the client. The provider's
			// configured family continues to own upstream transport and auth.
			var exchange *bridgeExchange
			clientFormat := prov.Format
			if prov.Bridge != nil {
				exchange = &bridgeExchange{Client: prov.Bridge.Client, Upstream: prov.Bridge.Upstream}
				clientFormat = exchange.Client.Format()
				ctx = context.WithValue(req.Context(), bridgeContextKey{}, exchange)
				*req = *req.WithContext(ctx)
				reqStateFrom(req.Context()).BridgeClient = exchange.Client
				if !exchange.Client.MatchesPath(req.Method, strippedPath) {
					rejectBridgeRequest(req, exchange.Client, &bridge.UnsupportedError{Feature: "auxiliary APIs on an inference bridge"})
					return
				}
			}
			fmt := format.Lookup(clientFormat)
			// Existing local errors use prov.Format as their client envelope.
			// Keep that convention without changing the configured provider.
			clientProvider := *prov
			clientProvider.Format = clientFormat
			prov = &clientProvider

			// Rewrite the URL to point at the provider's upstream.
			target, err := url.Parse(prov.URL)
			if err != nil {
				log.Printf("provider %s: invalid URL %q: %v", provName, prov.URL, err)
				req.Body = io.NopCloser(bytes.NewReader(body))
				req.ContentLength = int64(len(body))
				return
			}
			req.URL.Scheme = target.Scheme
			req.URL.Host = target.Host
			req.Host = target.Host
			req.URL.Path = joinURLPath(target.Path, strippedPath)
			req.URL.RawPath = ""

			if fmt == nil || !fmt.HandlesInference(req.Method, strippedPath) {
				// Only explicitly recognized inference endpoints enter the IR and
				// plugin pipeline. Provider account, status, telemetry, model-list,
				// and unknown auxiliary endpoints remain ordinary reverse-proxy
				// traffic even when they carry a non-empty JSON body.
				if err := s.applyUpstreamCredential(req, currentCfg.Providers, req.Context().Value(routeContextKey{}).(*RouteContext)); err != nil {
					markCredentialFailure(req, prov.Format, req.Context().Value(routeContextKey{}).(*RouteContext))
					return
				}
				req.Body = io.NopCloser(bytes.NewReader(body))
				req.ContentLength = int64(len(body))
				return
			}
			rs := reqStateFrom(req.Context())
			rs.Intercepted = true
			rs.Provider = provName
			rs.InitialProvider = provName
			rs.InitialFormat = prov.Format
			rs.Path = strippedPath

			// The response pipeline reads upstream bodies as plaintext. If the
			// caller's Accept-Encoding (e.g. Claude Code's gzip) were forwarded,
			// Go's transport would pass the compressed body through untouched —
			// json.Unmarshal fails and the response silently bypasses every
			// hook (caught live: plugin-injected fields leaked back to the
			// harness on every non-streamed response). Force identity for any
			// request we intend to parse.
			req.Header.Set("Accept-Encoding", "identity")

			// rejectMalformed is the single fail-closed path for every body a
			// KNOWN CONFIGURED format cannot parse (validator or adapter): a
			// value-free, provider-native HTTP 400 short-circuits before rate
			// limiting and upstream, identical with or without plugins and
			// independent of failure_mode (no valid IR exists, so no request
			// hook runs; the transport returns rc.Block verbatim). The
			// adapter/validator error is never logged or surfaced: several
			// adapters embed raw body fragments in their errors.
			rejectMalformed := func() {
				log.Printf("format %s: rejecting malformed request body", prov.Format)
				// Route context is an internal invariant, created immediately
				// above for every routed request: a missing context must never
				// silently turn the rejection into an empty-body upstream
				// request.
				rc := req.Context().Value(routeContextKey{}).(*RouteContext)
				rc.Block = renderInvalidRequest(prov.Format)
				rs := reqStateFrom(req.Context())
				rs.Synthetic = true
				rs.AuditErrorCode = "invalid_request"
				req.Body = io.NopCloser(bytes.NewReader(nil))
				req.ContentLength = 0
			}

			// Decode only a positively recognised inference request. Auxiliary
			// endpoints remain byte-for-byte pass-through, including their content
			// codings. Bound the decoded form independently so a small compressed
			// request cannot expand past the normal inference-body limit.
			if strings.EqualFold(strings.TrimSpace(req.Header.Get("Content-Encoding")), "gzip") {
				zr, zerr := gzip.NewReader(bytes.NewReader(body))
				if zerr == nil {
					body, zerr = io.ReadAll(io.LimitReader(zr, maxBodySize+1))
					_ = zr.Close()
					if zerr == nil && len(body) > maxBodySize {
						zerr = &http.MaxBytesError{Limit: maxBodySize}
					}
				}
				if zerr != nil {
					rejectMalformed()
					return
				}
				req.Header.Del("Content-Encoding")
				req.ContentLength = int64(len(body))
			}

			// JSON-text validation first: the format adapters decode with
			// encoding/json, which silently replaces invalid UTF-8 and lone
			// surrogates, accepts duplicate member names (last wins), and lets
			// escape-equivalent keys land in different logical positions — a
			// plugin and the provider could inspect different requests. One
			// shared, value-free check for every known configured format
			// rejects those parser-differential hazards before the adapter
			// sees the body. It is deliberately lenient beyond that (number
			// tokens, unknown members): it can only reject what the adapter
			// would also reject, never accept a document the adapter refuses.
			if err := pbjsontext.Validate(body); err != nil {
				rejectMalformed()
				return
			}
			isResponsesPath := clientFormat == "openai" && strings.HasSuffix(strings.TrimSuffix(strippedPath, "/"), "/responses")
			responsesParent := ""
			if isResponsesPath {
				responsesParent = responsesTurnParent(body)
			}
			// Decode the same endpoint metadata on the initial request and
			// when reparsing after removal of signed notices.
			parseRequest := func(body []byte) (*engine.ChatRequest, error) {
				if exchange != nil {
					return bridge.ParseRequest(exchange.Client, body, strippedPath)
				}
				chat, err := fmt.Request.Unmarshal(body)
				if err == nil && (clientFormat == gemini.FormatGemini || clientFormat == gemini.FormatCodeAssist) {
					gemini.ApplyInferencePath(chat, strippedPath)
				}
				return chat, err
			}
			chat, err := parseRequest(body)
			if err != nil {
				if exchange != nil {
					rejectBridgeRequest(req, exchange.Client, err)
				} else {
					rejectMalformed()
				}
				return
			}
			// The accepted-input closure, at the transport: an engine state
			// outside the SDK replacement domain (zero/multi-arm blocks,
			// nested conflicts, non-finite floats, out-of-range max tokens)
			// is a host-local failure — value-free 400, zero upstream, with
			// or without plugins. The adapter/validator error is never
			// surfaced (raw body fragments).
			if _, cerr := pbconv.ToPBChatRequestChecked(chat); cerr != nil {
				rejectMalformed()
				return
			}
			// Count the caller's actual user turns before removing Torana-only
			// command exchanges from provider history. Retries keep the same
			// signature, but the next local command is still a new user turn.
			admittedTurnSignature := userTurnSignature(chat)
			if isOpenAIResponsesRequest(chat) {
				admittedTurnSignature = userTurnSignatureWithParent(chat, responsesParent)
			}
			// Signed notices are a client-side display channel, never provider
			// history. Strip them before plugins, audit and bridge projection while
			// retaining every unrelated raw wire byte for prompt-cache stability.
			convIdentity := conversation.ResolveIdentity(req.Header, chat)
			if s.secrets != nil && convIdentity.ID != "" {
				shape := noticeShape(clientFormat, chat)
				clean, changed, stripErr := stripSignedNoticesJSON(body, shape, s.secrets, convIdentity.ID)
				if stripErr != nil {
					metrics.RecordNotice(req.Context(), convIdentity.Source, "strip_failed")
					if s.suggestions != nil {
						if err := s.suggestions.DisableNotices(convIdentity.ID); err != nil {
							log.Printf("[suggest] could not persist unsafe notice conversation: %v", err)
						}
					}
					rejectMalformed()
					rs.AuditErrorCode = "notice_strip_failed"
					return
				}
				if changed {
					body = clean
					chat, err = parseRequest(body)
					if err != nil {
						rejectMalformed()
						return
					}
					if _, cerr := pbconv.ToPBChatRequestChecked(chat); cerr != nil {
						rejectMalformed()
						return
					}
				}
			}
			if exchange != nil {
				clientCopy := *chat
				exchange.ClientRequest = &clientCopy
				rs.captureAuditRequest(chat)
				// A configured model alias is visible to all plugins and host
				// economics. OriginalReq below still captures the client model.
				if configured := currentCfg.Providers.Providers[provName].Bridge; configured.Model != "" {
					chat.Model = configured.Model
				}
			}
			rs.captureAuditRequest(chat)
			// Preserve the caller's validated provider wire bytes unless a
			// plugin or the host later changes provider-visible request state.
			// Torana still parses, validates, observes, routes, meters and runs
			// hooks on every supported inference endpoint. This flag controls
			// only whether the final provider body must be regenerated.
			wireChanged := false

			if chat.ToranaMeta.IsAbsent() {
				chat.ToranaMeta, _ = engine.ParseOptionalJSONObject([]byte(`{}`))
			}
			// Economic-gate host calls run inside request hooks, so make the
			// initially routed provider/model available before the pipeline.
			// A later content-routing verdict refreshes these fields as before.
			rs.Provider = provName
			rs.Model = chat.Model
			rs.InitialProvider = provName
			rs.InitialFormat = prov.Format

			// Prefer a stable harness/provider identity when one is present, then
			// fall back to Torana's format-independent content-root label. Resolve
			// before plugins run: a guard or compactor must not rename the durable
			// namespace by rewriting the request it is protecting.
			rs.ConversationID = convIdentity.ID
			rs.NoticeEnabled = currentCfg.Providers.Suggestions.Enabled &&
				knownNoticeHarnessSource(convIdentity.Source) && currentCfg.Providers.Suggestions.Notice.Harnesses[convIdentity.Source] &&
				s.secrets != nil && s.suggestions != nil
			if rs.NoticeEnabled {
				disabled, err := s.suggestions.NoticesDisabled(rs.ConversationID)
				if err != nil {
					log.Printf("[suggest] could not read notice safety state: %v", err)
				}
				rs.NoticeEnabled = err == nil && !disabled
			}
			rs.NoticeProbe = rs.NoticeEnabled && currentCfg.Providers.Suggestions.Notice.Probe
			if rs.NoticeEnabled {
				rs.NoticeSource = convIdentity.Source
			}
			if currentCfg.Providers.Suggestions.Enabled && rs.ConversationID != "" {
				turn, turnErr := s.suggestions.ObserveUserTurn(rs.ConversationID, admittedTurnSignature)
				if turnErr != nil {
					log.Printf("[suggest] could not record user turn: %v", turnErr)
				} else {
					rs.UserTurn = turn
					if accepted, acceptErr := s.suggestions.AcceptHarnessSwitch(rs.ConversationID, chat.Model, turn); acceptErr != nil {
						log.Printf("[suggest] could not record harness model switch: %v", acceptErr)
					} else {
						for _, item := range accepted {
							metrics.RecordSuggestion(req.Context(), item.Kind, item.Status, item.Via)
						}
					}
				}
			}
			if currentCfg.Providers.MCP.Enabled {
				// Consume authenticated transcript tickets before forwarding. This
				// intentionally blocks briefly so a retry cannot race a duplicate
				// confirmation into the durable suggestion store.
				s.observeTranscriptOperations(req.Context(), chat, rs.ConversationID, currentCfg.Providers.MCP.ResponseServerNames())
			}
			// Publish the routing decision so plugins can ask the host about
			// this provider — pricing and cache semantics are keyed by provider
			// name, and a plugin that cannot name its own provider cannot look
			// up the economics of what it is about to do. ToranaMeta never
			// reaches the wire and is excluded from the determinism check, so
			// this is safe to vary per request.
			if v, err := json.Marshal(provName); err == nil {
				chat.ToranaMeta, _ = chat.ToranaMeta.SetMember("_provider", v)
			}
			if v, err := json.Marshal(rs.ConversationID); err == nil {
				chat.ToranaMeta, _ = chat.ToranaMeta.SetMember("_conversation_id", v)
			}
			if currentCfg.Providers.MCP.Enabled {
				presence := mcpserver.ToolPresence(chat, currentCfg.Providers.MCP.ResponseServerNames())
				if v, err := json.Marshal(presence); err == nil {
					chat.ToranaMeta, _ = chat.ToranaMeta.SetMember("_torana_mcp", v)
				}
				metrics.RecordMCPConnection(req.Context(), convIdentity.Source, presence)
				if presence != "present" && s.mcpCorrelation != nil && s.mcpCorrelation.RecentlyConnected(rs.ConversationID, time.Now()) {
					presence = "present"
					chat.ToranaMeta, _ = chat.ToranaMeta.SetMember("_torana_mcp", json.RawMessage(`"present"`))
				}
				if presence == "absent" && rs.ConversationID != "" && s.suggestions != nil {
					if _, err := s.suggestions.SetupHint(rs.ConversationID, convIdentity.Source, rs.UserTurn, time.Now()); err != nil {
						log.Printf("[mcp] could not record setup hint: %v", err)
					}
				}
			}
			// The path too: Torana forwards whatever the caller sent rather
			// than synthesizing one, so a plugin replaying this conversation
			// has no other way to know where it goes.
			if v, err := json.Marshal(strippedPath); err == nil {
				chat.ToranaMeta, _ = chat.ToranaMeta.SetMember("_path", v)
			}

			// --- WASM plugin pipeline --------------------------------------

			if pl := reqStateFrom(req.Context()).Pipeline; pl != nil {

				// Pristine-request snapshot for env.original_request, taken
				// BEFORE any meta injection or plugin mutation. Plugins are
				// chained (each sees its predecessor's output); this host call
				// is the only way to see what the caller actually sent.
				if pl.HasGrant("env.original_request") {
					// The checked projection only: the snapshot is taken
					// after the entry validation, so a failure here is
					// unreachable in practice; skipping keeps the snapshot
					// from ever being a first-arm-wins path.
					original := chat
					if exchange != nil {
						original = exchange.ClientRequest
					}
					if pbReq, cerr := pbconv.ToPBChatRequestChecked(original); cerr == nil {
						if b, err := proto.Marshal(pbReq); err == nil {
							rsOrig := reqStateFrom(req.Context())
							rsOrig.OriginalReq = b
							rsOrig.OriginalReqSet = true
						}
					}
				}

				// Credential-bearing headers are projected into the request
				// PER PLUGIN inside the pipeline: the exact executing plugin
				// receives the allowlisted _request_headers only when IT
				// holds the approved env.request_headers grant. The raw
				// header map is untrusted caller input; the pipeline
				// snapshots and allowlists it. No pipeline-wide injection.
				pluginCtx := context.WithValue(req.Context(), syntheticResponseScopeKey{}, syntheticResponseScope{format: fmt, request: chat})
				modified, transformedBy, err := pl.RunBeforeRequestTracked(pluginCtx, reqStateFrom(req.Context()).ID, chat, req.Header)
				if err != nil {
					// failure_mode: block, applied at the TRANSPORT boundary.
					//
					// The pipeline already decided to refuse — only a plugin
					// configured to block produces an error here. Logging and
					// continuing sent the request upstream anyway, so a
					// security plugin whose manifest says "block" was fail-open
					// on the real HTTP path while unit-level pipeline tests
					// reported it blocked.
					//
					// The body has not been committed yet, so this can be a
					// proper refusal. The message is generic: which plugin
					// failed and why is operator information, not something to
					// hand the caller.
					log.Printf("plugin pipeline error (failure_mode=block): %v", err)
					if rc, ok := req.Context().Value(routeContextKey{}).(*RouteContext); ok {
						rc.Block = renderBlock(prov.Format, &wasm.BlockVerdict{
							Status:  502,
							Code:    "plugin_failure",
							Message: "a plugin required for this request failed",
						})
					}
					rsFail := reqStateFrom(req.Context())
					rsFail.Synthetic = true
					rsFail.Verdict = "block"
					rsFail.AuditErrorCode = "plugin_failure"
					req.Body = io.NopCloser(bytes.NewReader(nil))
					req.ContentLength = 0
					discardCompactionReports(rsFail)
					return
				} else if modified != nil {
					chat = modified
					if len(transformedBy) > 0 {
						wireChanged = true
						// An accepted rewrite is not an HTTP block. Make it
						// visible without inspecting or logging sensitive text.
						// Explicit block/respond/route verdicts below take precedence.
						rs.Verdict = "transform"
						rs.TransformedBy = transformedBy
					}
				}
				// Defense in depth: never let credentials linger in meta
				// past the request hook (format adapters don't serialize
				// ToranaMeta, but response hooks receive it).
				chat.ToranaMeta, _ = chat.ToranaMeta.DeleteMember("_request_headers")
				rs.captureAuditRequest(chat)

				// Verdicts are recorded by attributed, permission-checked host
				// calls now. The grant was verified per plugin at the call
				// site, so there is deliberately NO pipeline-wide HasGrant
				// check here: v1 asked "does ANY loaded plugin hold
				// env.block_request?", which meant one approved blocker let
				// every other plugin's verdict through. That was the hole in
				// the capability model.
				verdicts := pl.Verdicts(reqStateFrom(req.Context()).ID)

				// Request veto: render a provider-shaped error and
				// short-circuit — the transport returns rc.Block instead of
				// calling upstream.
				if block := verdicts.Block(); block != nil {
					if rc, ok := req.Context().Value(routeContextKey{}).(*RouteContext); ok {
						rc.Block = renderBlock(prov.Format, block)
					}
					rs := reqStateFrom(req.Context())
					rs.Synthetic = true
					rs.Verdict = "block"
					rs.VerdictPlugin = block.Plugin
					// The guest-controlled code may itself contain request-derived
					// data. Attribution is preserved separately; the durable audit
					// uses only this host-owned outcome class.
					rs.AuditErrorCode = "plugin_block"
					req.Body = io.NopCloser(bytes.NewReader(nil))
					req.ContentLength = 0
					discardCompactionReports(rs)
					return
				}

				// Respond-directly: a plugin may serve the full response itself
				// (response cache, mock mode). The host renders a
				// provider-shaped completion — SSE if the client streams — and
				// the transport returns it without calling upstream: zero
				// tokens spent. Block wins over respond, checked above.
				if respond := verdicts.Respond(); respond != nil {
					renderFailed := false
					if rc, ok := req.Context().Value(routeContextKey{}).(*RouteContext); ok {
						rendered, err := renderRespond(req.Context(), fmt, chat, respond)
						if err != nil {
							rc.Block = renderHostError(fmt.Name)
							renderFailed = true
						} else {
							rc.Block = rendered
						}
					}
					rs := reqStateFrom(req.Context())
					rs.Synthetic = true
					rs.Model = chat.Model
					rs.Provider = provName
					rs.Verdict = "respond"
					if renderFailed {
						rs.Verdict = "host-error"
						rs.PluginFailure = true
					}
					rs.VerdictPlugin = respond.Plugin
					req.Body = io.NopCloser(bytes.NewReader(nil))
					req.ContentLength = 0
					discardCompactionReports(rs)
					return
				}
			}

			// Record routing facts for host request metrics (read by the
			// handler after ServeHTTP).
			if rs := reqStateFrom(req.Context()); rs != nil {
				rs.Model = chat.Model
				rs.Provider = provName
			}

			// Identity override is an attributed, granted verdict now. An
			// earlier design read it from an unprefixed ToranaMeta["identity"]
			// key with NO permission check at all — it appeared in no
			// permission list and no published contract, so any plugin could
			// rewrite the rate-limit key.
			identity := ""
			if pl := reqStateFrom(req.Context()).Pipeline; pl != nil {
				if v := pl.Verdicts(reqStateFrom(req.Context()).ID).Identity(); v != nil {
					identity = v.Identity
				}
			}
			if identity == "" {
				identity = reqStateFrom(req.Context()).CallerCredentials.rateIdentity()
			}
			rc := req.Context().Value(routeContextKey{}).(*RouteContext)
			rc.Identity = identity

			// Content-based routing: a plugin holding env.route_request may
			// redirect this request to another configured provider (same wire
			// format) and/or override the model. Applied AFTER identity
			// extraction so rate limiting still keys on the caller, and
			// before marshal so the model override reaches the wire. Bad
			// verdicts fail open to the original route.
			// No pipeline-wide HasGrant: the grant was checked per plugin at
			// the host call, and asking whether ANY plugin holds it is the
			// capability hole; authorization remains bound to the plugin that
			// produced the already-validated verdict.
			if pl := reqStateFrom(req.Context()).Pipeline; pl != nil {
				if route := pl.Verdicts(reqStateFrom(req.Context()).ID).Route(); route != nil {
					modelBeforeRoute := chat.Model
					routeApplied := s.applyRoute(req, chat, prov.Format, provName, route, currentCfg.Providers)
					wireChanged = wireChanged || chat.Model != modelBeforeRoute
					// Model may have been overridden; refresh the metrics fact.
					rstate := reqStateFrom(req.Context())
					rstate.Model = chat.Model
					if routeApplied {
						rstate.Verdict = "route"
						rstate.VerdictPlugin = route.Plugin
						if route.Effort != pb.Effort_EFFORT_UNSPECIFIED && currentCfg.Providers.Effort.Enabled {
							rstate.RequestedEffort = route.Effort
						}
					}
				}
			}

			if exchange != nil {
				routedProvider := currentCfg.Providers.Providers[rc.ProviderName]
				upstream, ok := bridgeTargetProtocol(routedProvider, exchange.Client, exchange.Upstream)
				if !ok {
					rejectBridgeRequest(req, exchange.Client, &bridge.UnsupportedError{Feature: "unconfigured upstream protocol"})
					return
				}
				accepted, snapshotErr := bridge.ProjectRequest(chat, exchange.Client, exchange.Client, bridge.RequestOptions{})
				if snapshotErr != nil {
					rejectBridgeRequest(req, exchange.Client, snapshotErr)
					return
				}
				exchange.AcceptedRequest = accepted
				projected, projectionErr := bridge.ProjectRequest(accepted, exchange.Client, upstream, bridgeOptions(routedProvider))
				if projectionErr != nil {
					rejectBridgeRequest(req, exchange.Client, projectionErr)
					return
				}
				chat = projected
				if usageErr := prepareBridgeUsage(chat, upstream); usageErr != nil {
					rejectBridgeRequest(req, exchange.Client, usageErr)
					return
				}
				exchange.Upstream = upstream
				fmt = format.Lookup(upstream.Format())
				if transportErr := prepareBridgeTransport(req, routedProvider, upstream, chat); transportErr != nil {
					rejectBridgeRequest(req, exchange.Client, transportErr)
					return
				}
				wireChanged = true
			}

			// OpenAI can compact server-managed Responses history without Torana
			// rewriting an opaque previous_response_id chain. This is opt-in per
			// provider, applies only to Responses requests, and never overrides a
			// caller-supplied context_management policy.
			if fmt.Name == "openai" && isOpenAIResponsesRequest(chat) {
				routedProvider := currentCfg.Providers.Providers[rc.ProviderName]
				wireChanged = applyOpenAIResponsesCompaction(chat, routedProvider) || wireChanged
			}

			// Token usage on openai streams is opt-in; opt in on the caller's
			// behalf so the host can meter tokens. The resulting usage frame
			// is consumed host-side and suppressed from the client's stream
			// (see the usage tap in ModifyResponse) — unless the client asked
			// for it itself, in which case nothing is injected or suppressed.
			if fmt.Name == "openai" && chat.Stream && !isOpenAIResponsesRequest(chat) {
				has := false
				if !chat.ProviderExtensions.IsAbsent() {
					if m, _, err := chat.ProviderExtensions.DecodeObject(); err == nil {
						_, has = m["stream_options"]
					}
				}
				if !has {
					so, _ := json.Marshal(map[string]any{"include_usage": true})
					if chat.ProviderExtensions.IsAbsent() {
						chat.ProviderExtensions, _ = engine.ParseOptionalJSONObject([]byte(`{}`))
					}
					chat.ProviderExtensions, _ = chat.ProviderExtensions.SetMember("stream_options", so)
					reqStateFrom(req.Context()).UsageInjected = exchange == nil
					wireChanged = true
				}
			}
			rs.captureAuditRequest(chat)

			// Fingerprint the cache prefix as it will actually go on the wire:
			// after content routing may have changed the model, and after every
			// plugin has had its say. Computing it earlier would key the entry
			// on a request that was never sent.
			// The cache key consumes an ALREADY-VALIDATED PB: the checked
			// conversion is the owning gate (the transport validated this
			// request at entry and every replacement passed
			// ValidateReplacement), and the key operation re-runs the
			// SDK's full-domain validator on the PB itself — the fail-safe
			// "" is the only outcome for an out-of-domain request.
			recordAttemptState(rs, fmt.Name, req.URL.Path, chat)
			if err := s.applyUpstreamCredential(req, currentCfg.Providers, rc); err != nil {
				markCredentialFailure(req, prov.Format, rc)
				discardCompactionReports(rs)
				return
			}

			newBody := body
			if exchange != nil {
				newBody, err = bridge.MarshalRequest(exchange.Upstream, chat)
			} else if wireChanged {
				newBody, err = fmt.Request.Marshal(chat)
			}
			if err != nil {
				var unsupported *format.UnsupportedOutputFormatError
				if errors.As(err, &unsupported) {
					rc.Block = renderUnsupportedOutputFormat(prov.Format)
					rs.Synthetic = true
					rs.Verdict = "invalid_request"
					rs.AuditErrorCode = "unsupported_output_format"
					discardCompactionReports(rs)
					req.Body = io.NopCloser(bytes.NewReader(nil))
					req.ContentLength = 0
					return
				}
				// HOST MARSHAL FAILURE — the terminal host_error path: the
				// accepted IR passed the
				// SDK replacement contract (every plugin replacement is
				// ValidateReplacement-gated) but the provider adapter cannot
				// project it onto the wire. This is HOST-LOCAL and
				// independent of plugin failure mode (the replacement was
				// contract-valid, so failure_mode pass/block do not apply) —
				// never the silent original-body fallback. The provider-
				// native value-free 500 is served synthetically: zero
				// upstream, zero limiter acquisition, no response hooks /
				// upstream status, no compaction credit. Exactly ONE
				// sanitized log line carries the diagnostic (the body never
				// echoes raw error text); route/identity stay diagnostic
				// facts and the verdict is host_error, never route/block/
				// respond.
				// The adapter error is NEVER interpolated: it embeds guest-controlled
				// data (tool names, roles, kinds, raw fragments) that a
				// plugin could load with request secrets. Exactly one
				// value-free log line names the configured format and the
				// host marshal-failure category.
				// applyHostError OWNS the complete terminal state transition
				// (verdict, attribution, block response, compaction cleanup)
				// exactly once — no caller-side duplicate cleanup, so the
				// production path is byte-identical to the unit seam.
				applyHostError(reqStateFrom(req.Context()), rc, prov)
				req.Body = io.NopCloser(bytes.NewReader(nil))
				req.ContentLength = 0
				return
			}
			if rs.RequestedEffort != pb.Effort_EFFORT_UNSPECIFIED {
				shape := fmt.Name
				if shape == "openai" {
					shape = "openai-chat"
					if isOpenAIResponsesRequest(chat) {
						shape = "openai-responses"
					}
				}
				declaration := currentCfg.Providers.Providers[rs.Provider].Models[chat.Model]
				var applied []byte
				applied, rs.EffortLevel, rs.EffortStatus, err = effort.Apply(newBody, shape, rs.RequestedEffort, declaration)
				if err != nil {
					log.Printf("[effort] native request merge unavailable: %v", err)
					rs.EffortLevel, rs.EffortStatus = "", "omitted"
				} else {
					newBody = applied
				}
			}
			rs.AuditUpstreamRequestBytes = int64(len(newBody))
			reqStateFrom(req.Context()).CompactionRequestPrepared = true

			// Stash format and chat for ModifyResponse.
			ctx = req.Context()
			ctx = context.WithValue(ctx, formatCtxKey{}, fmt)
			ctx = context.WithValue(ctx, engine.ChatRequestKey, chat)
			*req = *req.WithContext(ctx)

			req.Body = io.NopCloser(bytes.NewReader(newBody))
			req.ContentLength = int64(len(newBody))
		},

		ModifyResponse: func(resp *http.Response) error {
			rs := reqStateFrom(resp.Request.Context())
			if rs != nil {
				// Complete host-local provider-shaped response (plugin
				// respond, host input rejection): NOT an upstream response —
				// record no upstream status and run no response hooks, so a
				// local 400 cannot masquerade as an upstream outcome or
				// trigger observational after-response plugins.
				if rs.Synthetic {
					return nil
				}
				rs.UpstreamStatus = resp.StatusCode
			}
			// Auxiliary provider endpoints are transparent reverse-proxy traffic.
			// They never entered the inference IR, so neither successful nor error
			// responses may enter inference hooks or response accounting.
			if rs == nil || !rs.Intercepted {
				return nil
			}
			// Skip the mutation pipeline for error responses — don't try to
			// reverse-translate a 4xx/5xx body that isn't a valid chat
			// completion response. Audit/metrics plugins still observe the
			// outcome through an observe-only hook carrying _response.
			if resp.StatusCode >= 400 {
				ctx := resp.Request.Context()
				if e := exchangeFrom(ctx); e != nil {
					rs.AuditErrorCode = "bridge_upstream_error"
					bridgeUpstreamError(ctx, resp, e, rs.Provider)
				}
				rs := reqStateFrom(ctx)
				// Intercepted, exactly as the success path below requires a
				// resolved format. Without it this branch ran response hooks
				// on ANY failing response, including auxiliary provider
				// traffic that never entered the IR — so an unauthenticated
				// model-discovery call reached every response plugin, and the
				// pass-through guarantee held only while the upstream
				// happened to answer 2xx.
				if pl := rs.Pipeline; pl != nil && rs.Intercepted {
					// No assistant message: upstream failed, so there is no
					// reply. UpstreamStatus carries the failure, and plugins
					// must not assume Message is set. Immutable — there is no
					// body to rewrite.
					errResp := rs.chatResponse(rs.Model, "", nil, "")
					// Observational only, and honestly so. This runs on the
					// upstream-ERROR path: the caller is already getting a
					// failure, there is no body to withhold, and refusing
					// again would replace one error with a less informative
					// one. failure_mode cannot apply here — recorded as a
					// blocked-but-unenforceable outcome so an operator can see
					// the plugin failed rather than the host claiming a block
					// it never performed.
					if _, err := pl.RunAfterResponse(ctx, rs.ID, errResp, false); err != nil {
						log.Printf("plugin run_after_response (error path, observational — "+
							"failure_mode cannot apply, upstream already failed): %v", err)
						rs.PluginFailure = true
					}
				}
				return nil
			}

			contentType := resp.Header.Get("Content-Type")
			missingContentType := strings.TrimSpace(contentType) == ""
			chat, _ := resp.Request.Context().Value(engine.ChatRequestKey).(*engine.ChatRequest)
			contentType = inferenceResponseMediaType(contentType, rs.Intercepted, chat != nil && chat.Stream)
			if e := exchangeFrom(resp.Request.Context()); e != nil {
				// A translated stream cannot be mistaken for a complete JSON
				// response, nor can an HTML/gzip error escape under another API.
				isStream := isEventStreamMediaType(contentType)
				if e.AcceptedRequest == nil || isStream != e.AcceptedRequest.Stream || (!isStream && !isJSONMediaType(contentType)) ||
					(isStream && resp.Header.Get("Content-Encoding") != "" && resp.Header.Get("Content-Encoding") != "identity") {
					setBridgeResponse(resp, bridgeResponseError(e.Client, http.StatusBadGateway, nil))
					return nil
				}
			}

			// SSE streaming: parse → pipeline → serialize.
			if isEventStreamMediaType(contentType) {
				if missingContentType {
					resp.Header.Set("Content-Type", "text/event-stream")
				}
				streamFormat, _ := resp.Request.Context().Value(formatCtxKey{}).(*format.Format)
				streamFormat = actualResponseFormat(resp.Request.Context(), streamFormat)
				if streamFormat == nil {
					return nil
				}
				rs.UsageFormat = streamFormat.Name

				// resp.Body is replaced with the serializer pipe below, so
				// nothing downstream ever closes the ORIGINAL upstream body
				// — which carries the rate-limiter release in its Close.
				// Close it explicitly when serialization finishes, or every
				// streamed request leaks a concurrency token.
				upstreamBody := resp.Body
				// A terminal stream failure must cancel serialization BEFORE an
				// adapter sees the closed event channel and writes its protocol
				// completion marker ([DONE], response.completed, Gemini finish,
				// ...). This context is deliberately separate from the request:
				// the request remains useful for logging/finalization while the
				// client response is being aborted.
				streamCtx, cancelStream := context.WithCancel(resp.Request.Context())

				var events <-chan engine.StreamEvent
				if e := exchangeFrom(resp.Request.Context()); e != nil {
					events = bridge.ParseStream(e.Upstream, upstreamBody)
				} else {
					events = streamFormat.Stream.ParseStream(upstreamBody)
				}

				// Host usage tap: record provider-reported tokens for metrics
				// and the _response signal. When the host injected the usage
				// opt-in (openai), the frame is dropped here so the client's
				// stream shape is exactly what it asked for; otherwise it
				// passes through (and on to plugins) untouched.
				tapDone := make(chan struct{})
				{
					in := events
					tapped := make(chan engine.StreamEvent)
					go func() {
						defer close(tapped)
						defer close(tapDone)
						for ev := range in {
							if ev.Usage != nil {
								// Merge rather than overwrite: Anthropic reports
								// input (+cache) tokens on message_start and
								// output tokens on message_delta as separate
								// usage frames.
								rs.mergeUsage(ev.Usage)
								if rs.UsageInjected {
									continue
								}
							}
							select {
							case tapped <- ev:
							case <-streamCtx.Done():
								// The parser may already be blocked trying to send its
								// next event to this tap. Drain its real input until the
								// abort closes upstreamBody and ParseStream exits; merely
								// closing tapped would strand that goroutine.
								for range in {
								}
								return
							}
						}
					}()
					events = tapped
				}

				// Hook WASM pipeline into the stream. Plugins may suppress,
				// replace, or fan out each event (e.g. buffer argument
				// fragments and emit one complete ToolCallDelta before
				// ToolCallEnd). Uses the request-pinned pipeline — never
				// re-load s.pluginPipeline mid-request.
				//
				// The verified entry point runs the stream-signature
				// enforcement (B2 2b): pre-commit returned-side discipline,
				// scope-close verification, and accepted-side (host)
				// validation. A TYPED terminal error — a plugin violation or
				// a host accepted-stream defect — aborts the response so the
				// client sees a truncated body instead of a clean completion.
				term := &streamTerminal{cancel: cancelStream}
				if pl := reqStateFrom(resp.Request.Context()).Pipeline; pl != nil {
					reqID := reqStateFrom(resp.Request.Context()).ID
					out := make(chan engine.StreamEvent)
					in := events
					go func() {
						defer close(out)
						abort := func(err error) {
							term.trigger(err)
							// ParseStream and the usage tap use channel sends. Closing
							// the upstream body releases a blocked parser; draining the
							// ACTUAL input (not the renamed final output) releases a
							// tap/parser event already in flight.
							_ = upstreamBody.Close()
							go func() {
								for range in {
								}
							}()
						}
						for event := range in {
							outEvents, err := pl.RunOnStreamChunkVerified(resp.Request.Context(), reqID, &event)
							if err != nil {
								var termErr *plugin.StreamTerminalError
								if errors.As(err, &termErr) {
									// Typed terminal: a signed-stream violation
									// (late, so failure_mode does not apply) or
									// an accepted-stream host defect. The
									// response must not appear to complete
									// normally: stop dispatch now and abort
									// after the partial body.
									log.Printf("plugin stream terminal (%s %s, block %d, scope %d): %v",
										termErr.Kind, termErr.Plugin, termErr.Index, termErr.Scope, termErr)
									if termErr.Kind == "plugin" {
										if rsObs := reqStateFrom(resp.Request.Context()); rsObs != nil {
											rsObs.PluginFailure = true
										}
									} else if rsObs := reqStateFrom(resp.Request.Context()); rsObs != nil {
										rsObs.AuditErrorCode = "host_error"
									}
									abort(err)
									return
								}
								// failure_mode: block on a stream whose
								// headers and body have already gone to the
								// caller. There is nothing to refuse any more,
								// so the honest action is to TERMINATE.
								//
								// Replaying the event was the fail-open: the
								// plugin refused it, and forwarding it anyway
								// delivers exactly the content the block
								// policy exists to withhold. A truncated
								// stream is visible to the caller; a silently
								// unfiltered one is not.
								log.Printf("plugin stream error (failure_mode=block), terminating stream: %v", err)
								if rsObs := reqStateFrom(resp.Request.Context()); rsObs != nil {
									rsObs.PluginFailure = true
								}
								abort(err)
								return
							}
							for _, ev := range outEvents {
								select {
								case out <- ev:
								case <-streamCtx.Done():
									return
								}
							}
						}
						// End of the upstream stream: close the final scope
						// (end-of-stream scope close, including the host-side
						// missing-stop check). Still late — the response is
						// already partially written — so a violation
						// terminates under both failure modes.
						if err := pl.EndStreamVerified(reqID); err != nil {
							var termErr *plugin.StreamTerminalError
							if errors.As(err, &termErr) {
								log.Printf("plugin stream terminal (%s %s, block %d, scope %d): %v",
									termErr.Kind, termErr.Plugin, termErr.Index, termErr.Scope, termErr)
								if termErr.Kind == "plugin" {
									if rsObs := reqStateFrom(resp.Request.Context()); rsObs != nil {
										rsObs.PluginFailure = true
									}
								} else if rsObs := reqStateFrom(resp.Request.Context()); rsObs != nil {
									rsObs.AuditErrorCode = "host_error"
								}
								abort(err)
								return
							}
							log.Printf("plugin stream end error, terminating stream: %v", err)
							if rsObs := reqStateFrom(resp.Request.Context()); rsObs != nil {
								rsObs.AuditErrorCode = "host_error"
							}
							abort(err)
							return
						}
					}()
					events = out
				}
				// Notice text is introduced after plugin stream verification and
				// after the provider/client bridge boundary. The final serializer
				// emits it in the client's API shape, only on a clean end-of-turn.
				if notice, _ := s.pendingNotice(rs); notice != "" {
					events = appendNoticeEvents(streamCtx, events, notice, func(outcome string) {
						metrics.RecordNotice(context.Background(), rs.NoticeSource, outcome)
					})
				}
				// Hold completion until the observer has validated the full stream
				// and published binding evidence. A harness may invoke a tool as
				// soon as its client-shaped finish marker arrives.
				var mcpStaged *mcpserver.Correlator
				mcpCfg := s.GetConfig().Providers.MCP
				if mcpCfg.Enabled && s.mcpCorrelation != nil && rs.ConversationID != "" && resp.StatusCode >= 200 && resp.StatusCode < 300 && rs.UpstreamStatus >= 200 && rs.UpstreamStatus < 300 {
					shape := noticeShape(streamFormat.Name, chat)
					if e := exchangeFrom(resp.Request.Context()); e != nil {
						shape = string(e.Client)
					}
					mcpStaged = mcpserver.NewCorrelator()
					events = mcpStaged.ObserveStream(streamCtx, events, shape, rs.ConversationID, strconv.FormatUint(rs.ID, 10), mcpCfg.ResponseServerNames(), func() { _ = upstreamBody.Close() })
					events = commitMCPStreamBeforeFinish(streamCtx, events, func() {
						if term.Err() == nil && s.GetConfig().Providers.MCP.Enabled {
							s.mcpCorrelation.CommitFrom(mcpStaged, time.Now())
						}
					})
				}

				// Pin the pipeline for the background goroutine's entire
				// lifetime. The goroutine outlives this handler (it keeps
				// running while ReverseProxy copies pr→client and then calls
				// RunAfterResponse). RunAfterResponse does its own Acquire, but
				// there's a window after the handler's deferred Release where
				// the wg counter can hit 0 — letting a concurrent
				// DrainAndClose().Wait() unblock and race Add(1) (data race +
				// use of a closing runtime). An explicit Acquire/Release around
				// the goroutine keeps the counter above 0 until it's fully done.
				var streamPl *plugin.PluginPipeline
				if pl := reqStateFrom(resp.Request.Context()).Pipeline; pl != nil {
					pl.Acquire()
					streamPl = pl
				}
				pr, pw := io.Pipe()
				done := make(chan struct{})
				rs.streamDone = done
				go func() {
					// Closed on EVERY exit, including a panic unwinding through
					// here: a handler blocked forever on this channel would be
					// worse than the race it exists to remove.
					defer close(done)
					defer cancelStream()
					if streamPl != nil {
						defer streamPl.Release()
					}
					var serErr error
					if e := exchangeFrom(resp.Request.Context()); e != nil {
						serErr = bridge.SerializeStream(streamCtx, pw, events, e.Upstream, e.Client, e.ClientRequest)
					} else {
						serErr = streamFormat.Stream.SerializeStream(streamCtx, pw, events)
					}
					if serErr != nil && term.Err() == nil {
						// A serializer failure is abnormal too. Trigger immediately
						// so the input pipeline exits and the pipe is never closed as
						// a clean successful response.
						term.trigger(serErr)
					}
					if terr := term.Err(); terr != nil {
						// The stream was terminated by enforcement: close the
						// pipe with the terminal error instead of a clean EOF,
						// so the client copy loop sees a non-EOF read error and
						// aborts the response (abortingReader panics with
						// http.ErrAbortHandler). The client observes a truncated
						// body with no finish marker — never a clean completion.
						pw.CloseWithError(terr)
					} else {
						_ = pw.Close()
					}
					// On client disconnect the request context is cancelled, so
					// the transport tears down the upstream connection and the
					// provider stops generating (see TestClientDisconnectCancels
					// Upstream). ReverseProxy also closes pr, ending
					// SerializeStream early. Belt-and-suspenders: close the
					// upstream body, then drain any events ParseStream still has
					// queued so its goroutine can't be left blocked on an
					// unconsumed send if it wins the race to produce one after
					// SerializeStream returns. On normal completion both are
					// no-ops (body at EOF, channel already closed).
					upstreamBody.Close()
					for range events { //nolint:revive // intentional drain
					}
					// The usage tap is the sole writer of streaming usage state.
					// A terminal plugin abort can close the final output before the
					// tap has drained a usage frame already buffered by the parser.
					// Join it before building the observational response or closing
					// streamDone, so the handler never reads reqState concurrently.
					//
					// This trades a data race for a liveness dependency, stated
					// plainly: the wait ends only when the tap's range over the
					// parser channel ends, which needs ParseStream to exit. Both
					// paths that reach here have already made that happen — the
					// abort path cancelled streamCtx (so the tap takes its
					// Done branch and drains) and every path closes upstreamBody
					// immediately above, which unblocks the parser's read. If a
					// future reader/adapter can ignore a closed body, this
					// becomes a hung request rather than a torn read, because
					// streamDone would never close. Keep that invariant: any
					// ParseStream implementation MUST terminate when its body is
					// closed.
					<-tapDone
					if serErr != nil {
						if rs.AuditErrorCode == "" {
							rs.AuditErrorCode = "stream_serialization_error"
						}
						log.Printf("format %s serialize error: %v", streamFormat.Name, serErr)
					}
					// Observational run_after_response for streaming
					// responses (metrics/audit plugins). Mutations are not
					// applied — the stream has already been written. The
					// _response signal (latency/status/usage) is complete
					// here: the whole stream has been serialized.
					ctx := resp.Request.Context()
					if pl := reqStateFrom(ctx).Pipeline; pl != nil {
						// v1 passed the outbound REQUEST here, so a plugin
						// reading the assistant's reply got the last USER
						// message instead — a real bug, not just confusing
						// naming, and invisible because the shape typechecked.
						//
						// The streamed body is already on the wire, so there
						// is no assembled reply to hand over and nothing can
						// be rewritten: Message is nil and mutable is false.
						// A plugin that needs the streamed content observes it
						// through run_on_stream_chunk, which sees every event.
						// Observational only. Every stream event has been
						// written, so there is nothing left to withhold and
						// failure_mode has nothing to act on. "Observational"
						// describes AUTHORITY, not timing: this still runs
						// before the handler returns, so it is on the client's
						// critical path (see reqState.streamDone).
						// Content filtering on a stream belongs to
						// run_on_stream_chunk, which CAN terminate — see the
						// stream hook above. Recorded so the failure is
						// visible rather than claimed as a block.
						// The client may close its response body immediately after the
						// terminal frame. That cancels the HTTP request context even
						// though this completion hook is deliberately part of handler
						// finalisation. Preserve request-scoped values but let the
						// pipeline's own bounded hook timeout govern this final
						// observational call, or usage/audit plugins lose successful
						// streaming requests nondeterministically.
						if err := runStreamingAfterResponse(ctx, pl); err != nil {
							log.Printf("plugin run_after_response (stream, observational — "+
								"failure_mode cannot apply, body already sent): %v", err)
							if rsObs := reqStateFrom(ctx); rsObs != nil {
								rsObs.PluginFailure = true
							}
						}
					}
				}()
				resp.Body = &abortingReader{r: pr}
				resp.ContentLength = -1
				if exchangeFrom(resp.Request.Context()) != nil {
					clearBridgeRepresentationHeaders(resp.Header)
				}
				resp.Header.Del("Content-Length")
				return nil
			}

			// Non-streaming JSON:
			if isJSONMediaType(contentType) {

				lr := io.LimitReader(resp.Body, maxBodySize+1)
				bodyBytes, err := io.ReadAll(lr)
				resp.Body.Close()
				if err != nil {
					return err
				}
				if len(bodyBytes) > maxBodySize {
					return fmt.Errorf("response body exceeds max size")
				}

				// Defense in depth: some upstreams compress even against
				// Accept-Encoding: identity. A compressed body would fail the
				// JSON parse below and silently bypass every response hook.
				if resp.Header.Get("Content-Encoding") == "gzip" {
					if zr, zerr := gzip.NewReader(bytes.NewReader(bodyBytes)); zerr == nil {
						plain, rerr := io.ReadAll(io.LimitReader(zr, maxBodySize+1))
						_ = zr.Close()
						if rerr == nil && len(plain) <= maxBodySize {
							bodyBytes = plain
							resp.Header.Del("Content-Encoding")
						}
					}
				}

				// Route the JSON response through the WASM response hooks
				// (run_on_stream_chunk over synthetic events, then
				// run_after_response) for every provider format. Uses the
				// request-pinned pipeline.
				ctx := resp.Request.Context()
				rs := reqStateFrom(ctx)
				f, _ := ctx.Value(formatCtxKey{}).(*format.Format)
				f = actualResponseFormat(ctx, f)
				if f != nil {
					rs.ReportedModel = reportedModelFromJSON(f.Name, bodyBytes)
				}
				if pl := rs.Pipeline; pl != nil && f != nil {
					// Raw-body snapshot for env.original_response, before any
					// hook mutates it.
					if pl.HasGrant("env.original_response") {
						rs.OriginalResp = bodyBytes
						rs.OriginalRespSet = true
					}
					// Records provider usage into rs as a side effect.
					modified, modErr := runJSONResponseHooks(ctx, pl, rs.ID, f.Name, chat, bodyBytes)
					if modErr != nil {
						// failure_mode: block on the non-streaming response.
						// The body has NOT been written yet — ModifyResponse
						// still owns it — so this is refusable, and forwarding
						// the provider's body after a plugin refused it is the
						// same fail-open as the request path.
						log.Printf("wasm json response hook error (failure_mode=block): %v", modErr)
						rs.Verdict = "block"
						rs.PluginFailure = true
						rs.AuditErrorCode = "plugin_failure"
						blocked := renderBlock(clientErrorFormat(ctx, f.Name), &wasm.BlockVerdict{
							Status:  502,
							Code:    "plugin_failure",
							Message: "a plugin required for this response failed",
						})
						resp.StatusCode = blocked.Status
						resp.Status = ""
						resp.Header.Set("Content-Type", blocked.ContentType)
						resp.Header.Del("Content-Length")
						resp.Body = io.NopCloser(bytes.NewReader(blocked.Body))
						resp.ContentLength = int64(len(blocked.Body))
						return nil
					}
					bodyBytes = modified
				} else if f != nil {
					// No pipeline — still meter provider-reported usage.
					rs.UsageFormat = f.Name
					var body map[string]any
					if json.Unmarshal(bodyBytes, &body) == nil {
						if u := extractResponse(f.Name, body).usage; u != nil {
							rs.mergeUsage(u)
						}
					}
				}

				if e := exchangeFrom(ctx); e != nil {
					translated, translationErr := bridge.TranslateResponseWithRequest(e.Upstream, e.Client, bodyBytes, rs.Model, e.ClientRequest)
					if translationErr != nil {
						setBridgeResponse(resp, bridgeResponseError(e.Client, http.StatusBadGateway, translationErr))
						rs.AuditErrorCode = "untranslatable_upstream_response"
						return nil
					}
					bodyBytes = translated
					clearBridgeRepresentationHeaders(resp.Header)
					resp.Header.Set("Content-Type", "application/json")
				}
				// This is the final CLIENT wire shape, after any bridge translation.
				if f != nil {
					shape := noticeShape(f.Name, chat)
					if e := exchangeFrom(ctx); e != nil {
						shape = string(e.Client)
					}
					s.observeMCPResponse(bodyBytes, shape, rs, resp.StatusCode)
				}
				// Unknown harnesses never enter this path. Streaming notices are
				// handled separately so a partial/tool-calling stream stays clean.
				if rs.NoticeEnabled && f != nil {
					shape := noticeShape(f.Name, chat)
					if e := exchangeFrom(ctx); e != nil {
						shape = string(e.Client)
					}
					bodyBytes = s.appendPendingNotice(bodyBytes, rs, shape)
				}
				resp.Body = io.NopCloser(bytes.NewReader(bodyBytes))
				resp.ContentLength = int64(len(bodyBytes))
				// ReverseProxy copies resp.Header verbatim — a stale
				// Content-Length after a body-mutating hook makes the server
				// write more bytes than declared and abort the connection.
				resp.Header.Set("Content-Length", strconv.Itoa(len(bodyBytes)))
				return nil
			}

			// Neither streaming nor JSON: the response passes through with no
			// hooks, no metering and no cost accounting. That is the right
			// outcome for a body this pipeline cannot decode — but it must not
			// be a SILENT one, or a provider quietly stops being governed and
			// nobody finds out until the numbers are questioned.
			s.warnUnpipelinedContentType(contentType)
			return nil
		},
	}

	// --- HTTP server -----------------------------------------------------
	mux := http.NewServeMux()
	mux.HandleFunc("/health", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if s.pluginState != nil && s.pluginState.ReadOnly() {
			w.WriteHeader(http.StatusServiceUnavailable)
			w.Write([]byte(`{"status":"degraded","component":"plugin_state","serving":"read_only","recovery":"repair_or_remove_plugin-state.db_and_restart"}`))
			return
		}
		if s.pluginReloadDegraded.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			w.Write([]byte(`{"status":"degraded","component":"plugin_pipeline","serving":"last_known_good"}`))
			return
		}
		w.WriteHeader(http.StatusOK)
		w.Write([]byte(`{"status":"ok"}`))
	})
	statsHandler := s.controlPlaneGuard(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		// Keep state usage on the operator endpoints. The model-facing
		// stats.get operation continues to receive only the traffic snapshot.
		b, _ := json.Marshal(struct {
			metrics.Stats
			PluginState *pluginstate.Usage `json:"plugin_state,omitempty"`
		}{Stats: s.stats.Snapshot(), PluginState: s.pluginState.Usage()})
		w.Write(b)
	})
	// Usage data can reveal provider, model, and traffic information. Keep the
	// legacy endpoint for local scripts, but protect it like the dashboard.
	mux.HandleFunc("/stats", statsHandler)

	// --- /_torana control-plane namespace --------------------------------
	// These routes MUST be registered before the "/" catch-all so that
	// Go's ServeMux routes them directly and they never reach the provider
	// proxy handler.

	// GET /_torana/api/config — JSON of current effective provider.Config.
	mux.HandleFunc("/_torana/api/config", s.controlPlaneGuard(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet:
			s.controlPlaneMutationMu.Lock()
			defer s.controlPlaneMutationMu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			current := s.GetConfig().Providers
			w.Header().Set("ETag", s.configRevision(current))
			cfg := redactConfigSecrets(current)
			b, err := json.Marshal(cfg)
			if err != nil {
				http.Error(w, "error marshalling config", http.StatusInternalServerError)
				return
			}
			w.Write(b)

		case http.MethodPut, http.MethodPost:
			s.controlPlaneMutationMu.Lock()
			defer s.controlPlaneMutationMu.Unlock()
			if !s.checkConfigRevision(w, r) {
				return
			}
			// Settings write-back: providers / limits / control_plane.
			// The plugin pipeline (order + per-plugin config) is owned by
			// /_torana/api/plugins and is preserved verbatim here.
			data, err := readControlPlaneBody(r.Body)
			if errors.Is(err, errControlPlaneBodyTooLarge) {
				http.Error(w, "request body too large", http.StatusRequestEntityTooLarge)
				return
			}
			if err != nil {
				http.Error(w, "failed to read body", http.StatusBadRequest)
				return
			}
			var incoming provider.Config
			if err := json.Unmarshal(data, &incoming); err != nil {
				http.Error(w, "invalid json body", http.StatusBadRequest)
				return
			}
			cur := s.GetConfig().Providers
			// The embedded settings form predates the sensitive audit surface and
			// rebuilds provider.Config. Omission means preserve; an explicit null
			// remains the operator's way to disable and remove the configuration.
			preserveAuditConfigIfOmitted(data, &cur, &incoming)
			var topLevel map[string]json.RawMessage
			_ = json.Unmarshal(data, &topLevel)
			if _, supplied := topLevel["credentials"]; !supplied {
				incoming.Credentials = cur.Credentials
			}
			if _, supplied := topLevel["suggestions"]; !supplied {
				incoming.Suggestions = cur.Suggestions
			}
			if _, supplied := topLevel["effort"]; !supplied {
				incoming.Effort = cur.Effort
			}
			if _, supplied := topLevel["mcp"]; !supplied {
				incoming.MCP = cur.MCP
			}
			// Never let the settings surface mutate the pipeline.
			incoming.Plugins = cur.Plugins
			cacheEnc, err := s.normalizeSecretField(incoming.Cache.Redis.PasswordEnc, cur.Cache.Redis.PasswordEnc)
			if err != nil {
				http.Error(w, "failed to encrypt secret", http.StatusInternalServerError)
				return
			}
			incoming.Cache.Redis.PasswordEnc = cacheEnc

			// Carry forward per-provider fields the caller did not mention.
			// The settings form renders only six fields per provider and sends
			// a rebuilt object, so without this an ordinary Save silently drops
			// pricing and cache semantics — which the compactor's economic gate
			// and the cache plugins depend on. Absent means preserve; an
			// explicit null or empty value still clears, so the fields stay
			// editable by any client that actually manages them.
			preserveUnmanagedProviderFields(cur.Providers, incoming.Providers, providerFieldsSent(data))

			incoming.Managed = true
			if err := incoming.Validate(); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}

			if err := s.applyProviderConfigTransaction(cur, incoming); err != nil {
				log.Printf("failed to apply config transaction: %v", err)
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			out := redactConfigSecrets(incoming)
			w.Header().Set("ETag", s.configRevision(incoming))
			b, _ := json.Marshal(out)
			w.Write(b)

		default:
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		}
	}))

	// PUT /_torana/api/plugins (or POST) — live plugin enable/disable/reorder/edit + persist.
	mux.HandleFunc("/_torana/api/plugins", s.controlPlaneGuard(func(w http.ResponseWriter, r *http.Request) {
		// GET — enumerate every plugin discovered on disk, marking which are
		// enabled (present in plugins.order) and which serve their own HTTP UI.
		if r.Method == http.MethodGet {
			s.controlPlaneMutationMu.Lock()
			defer s.controlPlaneMutationMu.Unlock()
			current := s.GetConfig().Providers
			w.Header().Set("ETag", s.configRevision(current))
			cur := current.Plugins
			orderIdx := make(map[string]int, len(cur.Order))
			for i, n := range cur.Order {
				orderIdx[n] = i
			}
			type pluginInfo struct {
				ID                  string                           `json:"id"`
				Name                string                           `json:"name"`
				Version             string                           `json:"version"`
				Digest              string                           `json:"digest"`
				FailureMode         string                           `json:"failure_mode"`
				Description         string                           `json:"description"`
				Hooks               []string                         `json:"hooks"`
				Permissions         []string                         `json:"permissions"`
				PermissionDetails   []plugin.Permission              `json:"permission_details,omitempty"`
				Credentials         []plugin.CredentialDeclaration   `json:"credentials,omitempty"`
				Files               []plugin.FileDeclaration         `json:"files,omitempty"`
				HTTPEndpoints       []plugin.HTTPEndpointDeclaration `json:"http_endpoints,omitempty"`
				ModelServices       []plugin.ModelServiceDeclaration `json:"model_services,omitempty"`
				PricingResources    []plugin.PricingDeclaration      `json:"pricing_resources,omitempty"`
				PromptCachePolicies []plugin.PromptCacheDeclaration  `json:"prompt_cache_policies,omitempty"`
				RequiresUpstream    []string                         `json:"requires_upstream"`
				ConflictsWith       []string                         `json:"conflicts_with"`
				Enabled             bool                             `json:"enabled"`
				Order               int                              `json:"order"`
				State               string                           `json:"state"`
				Loaded              bool                             `json:"loaded"`
				LoadedDigest        string                           `json:"loaded_digest,omitempty"`
				ServesHTTP          bool                             `json:"serves_http"`
				Schema              *plugin.ConfigSchema             `json:"schema,omitempty"`
				Agent               *plugin.AgentDescriptor          `json:"agent,omitempty"`
				LoadedAgent         *plugin.AgentDescriptor          `json:"loaded_agent,omitempty"`
				Config              json.RawMessage                  `json:"config,omitempty"`
				Approval            *provider.PluginApproval         `json:"approval,omitempty"`
			}
			loadedByName := make(map[string]plugin.LoadedPluginStatus)
			if rawPipeline := s.pluginPipeline.Load(); rawPipeline != nil {
				pipeline := rawPipeline.(*plugin.PluginPipeline)
				if pipeline.TryAcquire() {
					for _, status := range pipeline.LoadedPlugins() {
						loadedByName[status.Name] = status
					}
					pipeline.Release()
				}
			}
			bundles, discoveryErr := plugin.DiscoverPlugins(cur.Dir)
			if discoveryErr != nil {
				http.Error(w, "plugin discovery failed", http.StatusInternalServerError)
				return
			}
			infos := make([]pluginInfo, 0, len(bundles))
			seen := make(map[string]bool, len(bundles))
			for _, b := range bundles {
				m := b.Manifest
				hooks := make([]string, 0, len(m.Hooks))
				for _, h := range m.Hooks {
					hooks = append(hooks, h.Name)
				}
				perms := make([]string, 0, len(m.Permissions))
				for _, p := range m.Permissions {
					perms = append(perms, p.Name)
				}
				idx, enabled := orderIdx[m.Name]
				approval, approved := cur.Approvals[m.ID]
				if !approved {
					approval, approved = cur.Approvals[m.Name]
				}
				var approvalPtr *provider.PluginApproval
				if approved {
					owned := approval
					owned.Permissions = append([]string(nil), approval.Permissions...)
					approvalPtr = &owned
				}
				loadedStatus, loaded := loadedByName[m.Name]
				state := "disabled"
				if enabled {
					state = "unavailable"
					if loaded {
						state = "current"
						if loadedStatus.Digest != b.Digest {
							state = "stale"
						}
					}
				}
				infos = append(infos, pluginInfo{
					ID:                  m.ID,
					Name:                m.Name,
					Version:             m.Version,
					Digest:              b.Digest,
					FailureMode:         m.FailureMode,
					Description:         m.Description,
					Hooks:               hooks,
					Permissions:         perms,
					PermissionDetails:   append([]plugin.Permission(nil), m.Permissions...),
					Credentials:         append([]plugin.CredentialDeclaration(nil), m.Credentials...),
					Files:               append([]plugin.FileDeclaration(nil), m.Files...),
					HTTPEndpoints:       append([]plugin.HTTPEndpointDeclaration(nil), m.HTTPEndpoints...),
					ModelServices:       append([]plugin.ModelServiceDeclaration(nil), m.ModelServices...),
					PricingResources:    append([]plugin.PricingDeclaration(nil), m.PricingResources...),
					PromptCachePolicies: append([]plugin.PromptCacheDeclaration(nil), m.PromptCachePolicies...),
					RequiresUpstream:    append([]string{}, m.RequiresUpstream...),
					ConflictsWith:       append([]string{}, m.ConflictsWith...),
					Enabled:             enabled,
					Order:               idx,
					State:               state,
					Loaded:              loaded,
					LoadedDigest:        loadedStatus.Digest,
					ServesHTTP:          loaded && loadedStatus.ServesHTTP,
					Schema:              b.Schema,
					Agent:               b.Agent,
					LoadedAgent:         loadedStatus.Agent,
					Config:              cur.Config[m.Name],
					Approval:            approvalPtr,
				})
				seen[m.Name] = true
			}
			// Surface enabled-but-not-on-disk plugins so the operator can still
			// see and remove a stale pipeline entry from the UI.
			for _, n := range cur.Order {
				if !seen[n] {
					loadedStatus, loaded := loadedByName[n]
					infos = append(infos, pluginInfo{
						Name:         n,
						Enabled:      true,
						Order:        orderIdx[n],
						State:        "missing",
						Loaded:       loaded,
						LoadedDigest: loadedStatus.Digest,
						ServesHTTP:   loaded && loadedStatus.ServesHTTP,
						Hooks:        []string{},
						Permissions:  []string{},
						LoadedAgent:  loadedStatus.Agent,
						Config:       cur.Config[n],
					})
				}
			}
			w.Header().Set("Content-Type", "application/json")
			b, _ := json.Marshal(struct {
				Dir     string       `json:"dir"`
				Plugins []pluginInfo `json:"plugins"`
			}{Dir: cur.Dir, Plugins: infos})
			w.Write(b)
			return
		}

		if r.Method != http.MethodPut && r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		s.controlPlaneMutationMu.Lock()
		defer s.controlPlaneMutationMu.Unlock()

		var req struct {
			Protected *[]string                           `json:"protected,omitempty"`
			Order     *[]string                           `json:"order,omitempty"`
			HookOrder *map[string][]string                `json:"hook_order,omitempty"`
			Config    map[string]json.RawMessage          `json:"config,omitempty"`
			Approvals *map[string]provider.PluginApproval `json:"approvals,omitempty"`
		}
		if !s.checkConfigRevision(w, r) {
			return
		}
		if r.Body != nil {
			data, err := readControlPlaneBody(r.Body)
			if errors.Is(err, errControlPlaneBodyTooLarge) {
				http.Error(w, "request body too large", http.StatusRequestEntityTooLarge)
				return
			}
			if err != nil {
				http.Error(w, "failed to read body", http.StatusBadRequest)
				return
			}
			if len(data) > 0 {
				if err := json.Unmarshal(data, &req); err != nil {
					http.Error(w, "invalid json body", http.StatusBadRequest)
					return
				}
			}
		}

		oldPlugins := s.GetConfig().Providers.Plugins
		newPlugins := oldPlugins
		if req.Protected != nil {
			newPlugins.Protected = append([]string{}, (*req.Protected)...)
		}
		if req.Order != nil {
			newPlugins.Order = *req.Order
		}
		if req.HookOrder != nil {
			newPlugins.HookOrder = *req.HookOrder
		}
		if req.Config != nil {
			// Validate against each bundle's declared schema, exactly as the
			// per-plugin POST does. Only that endpoint checked, while the
			// dashboard's "Save & apply" button uses THIS one — so the path
			// operators actually click was the unvalidated one, and a
			// wrong-typed value reached the guest to misbehave silently.
			// A discovery failure must not silently disable validation. The
			// GET handler on this same directory returns 500 for it; skipping
			// the check here would let anything through on a transient error,
			// which is the opposite of what this endpoint is for.
			bundles, derr := plugin.DiscoverPlugins(oldPlugins.Dir)
			if derr != nil {
				log.Printf("plugin discovery failed while validating config: %v", derr)
				http.Error(w, "plugin discovery failed", http.StatusInternalServerError)
				return
			}
			schemaByName := make(map[string]*plugin.ConfigSchema, len(bundles))
			for _, b := range bundles {
				schemaByName[b.Manifest.Name] = b.Schema
			}
			for name, raw := range req.Config {
				schema, ok := schemaByName[name]
				if !ok {
					// No bundle on disk to check against. Configuration for
					// absent plugins is deliberately retained, so this is not
					// an error — it matches the per-plugin endpoint.
					continue
				}
				// Only entries the caller actually CHANGED. The dashboard's
				// Save & apply resubmits every enabled plugin's current config
				// on every reorder, so validating all of them means one stored
				// value that predates a schema change blocks enabling,
				// disabling or reordering anything until it is fixed by hand —
				// while the per-plugin endpoint would block only that plugin.
				if sameJSONConfig(oldPlugins.Config[name], raw) {
					continue
				}
				if verr := plugin.ValidateConfigAgainstSchema(schema, raw); verr != nil {
					http.Error(w, fmt.Sprintf("plugin %q: %v", name, verr), http.StatusBadRequest)
					return
				}
			}

			// PATCH-like semantics deliberately retain configurations for disabled
			// plugins. The old dashboard only submits enabled plugins, and replacing
			// this map silently discarded a disabled plugin's settings.
			newPlugins.Config = clonePluginConfig(oldPlugins.Config)
			for name, raw := range req.Config {
				newPlugins.Config[name] = raw
			}
		}
		if req.Approvals != nil {
			bundles, err := plugin.DiscoverPlugins(oldPlugins.Dir)
			if err != nil {
				http.Error(w, "plugin discovery failed", http.StatusInternalServerError)
				return
			}
			byID := make(map[string]plugin.PluginBundle, len(bundles)*2)
			for _, bundle := range bundles {
				byID[bundle.Manifest.ID] = bundle
				byID[bundle.Manifest.Name] = bundle
			}
			converted := pluginApprovals(*req.Approvals)
			for id, approval := range *req.Approvals {
				if old, ok := oldPlugins.Approvals[id]; ok && reflect.DeepEqual(old, approval) {
					continue
				}
				bundle, ok := byID[id]
				if !ok {
					http.Error(w, fmt.Sprintf("cannot approve unknown plugin %q", id), http.StatusBadRequest)
					return
				}
				if err := plugin.ValidateBundleApproval(bundle, converted[id]); err != nil {
					http.Error(w, fmt.Sprintf("plugin %q approval: %v", bundle.Manifest.Name, err), http.StatusBadRequest)
					return
				}
			}
			newPlugins.Approvals = make(map[string]provider.PluginApproval, len(*req.Approvals))
			for id, approval := range *req.Approvals {
				approval.Permissions = append([]string(nil), approval.Permissions...)
				newPlugins.Approvals[id] = approval
			}
		}

		candidate := s.GetConfig().Providers
		candidate.Plugins = newPlugins
		if err := candidate.Validate(); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		// Before anything is written or published, and the registry that is
		// built here is the one that goes live below. A registry that cannot
		// be built is the caller's mistake, and finding it here costs nothing
		// to undo — finding it after the pipeline is live means the process is
		// already running the rejected configuration.
		candidateRegistry, err := s.prepareCredentialRegistry(candidate.Credentials)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if err := s.persistProviders(candidate); err != nil {
			log.Printf("failed to persist config: %v", err)
			http.Error(w, "failed to persist config to disk", http.StatusInternalServerError)
			return
		}
		skipped, err := s.rebuildPipelineReportingSkips(newPlugins)
		if err != nil {
			if rollbackErr := s.persistProviders(s.GetConfig().Providers); rollbackErr != nil {
				log.Printf("failed to restore config after rejected plugin update: %v", rollbackErr)
			}
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		// The registry prepared above, not a second one built from the same
		// configuration. Nothing after the pipeline goes live can fail, so
		// there is no state in which disk, config and pipeline disagree.
		s.applyProviders(candidate, candidateRegistry)

		w.Header().Set("Content-Type", "application/json")
		writePluginsWithWarnings(w, newPlugins, skipped)
	}))

	// GET /_torana/api/plugin-files/path — resolve the local path owned by the
	// running instance. The CLI must ask the server rather than independently
	// guessing TORANA_DATA_DIR from a different terminal's environment.
	mux.HandleFunc("/_torana/api/plugin-files/path", s.controlPlaneGuard(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			w.Header().Set("Allow", http.MethodGet)
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		query := r.URL.Query()
		if len(query) != 2 || len(query["plugin"]) != 1 || len(query["logical"]) != 1 {
			http.Error(w, "plugin and logical must each be provided exactly once", http.StatusBadRequest)
			return
		}
		if s.pluginFiles == nil {
			http.Error(w, "plugin files are unavailable", http.StatusServiceUnavailable)
			return
		}
		path, err := s.pluginFiles.OperatorPath(query.Get("plugin"), query.Get("logical"))
		if err != nil {
			http.Error(w, "invalid plugin file path", http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(struct {
			Path string `json:"path"`
		}{Path: path})
	}))

	// POST /_torana/api/plugins/<name>/config — update single plugin config + rebuild + persist.
	mux.HandleFunc("/_torana/api/plugins/", s.controlPlaneGuard(func(w http.ResponseWriter, r *http.Request) {
		rest := strings.TrimPrefix(r.URL.Path, "/_torana/api/plugins/")
		if !strings.HasSuffix(rest, "/config") {
			http.Error(w, "not found", http.StatusNotFound)
			return
		}
		name := strings.TrimSuffix(rest, "/config")
		if name == "" || strings.Contains(name, "/") {
			http.Error(w, "not found", http.StatusNotFound)
			return
		}

		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		s.controlPlaneMutationMu.Lock()
		defer s.controlPlaneMutationMu.Unlock()

		cur := s.GetConfig().Providers.Plugins
		bundles, _ := plugin.DiscoverPlugins(cur.Dir)
		if !s.checkConfigRevision(w, r) {
			return
		}
		known := false
		for _, b := range bundles {
			if b.Manifest.Name == name {
				known = true
				break
			}
		}
		if !known {
			for _, o := range cur.Order {
				if o == name {
					known = true
					break
				}
			}
		}
		if !known {
			if _, ok := cur.Config[name]; ok {
				known = true
			}
		}
		if !known {
			http.Error(w, "plugin not found", http.StatusNotFound)
			return
		}

		if r.Body == nil {
			http.Error(w, "invalid json body", http.StatusBadRequest)
			return
		}
		data, err := readControlPlaneBody(r.Body)
		if errors.Is(err, errControlPlaneBodyTooLarge) {
			http.Error(w, "request body too large", http.StatusRequestEntityTooLarge)
			return
		}
		if err != nil || len(data) == 0 {
			http.Error(w, "invalid json body", http.StatusBadRequest)
			return
		}
		if !json.Valid(data) {
			http.Error(w, "invalid json body", http.StatusBadRequest)
			return
		}

		// Check the blob against the schema the bundle declares. Until this
		// existed, a wrong-typed value reached the guest and misbehaved
		// silently.
		for _, b := range bundles {
			if b.Manifest.Name != name {
				continue
			}
			if verr := plugin.ValidateConfigAgainstSchema(b.Schema, json.RawMessage(data)); verr != nil {
				http.Error(w, verr.Error(), http.StatusBadRequest)
				return
			}
			break
		}

		raw := json.RawMessage(data)
		oldPlugins := s.GetConfig().Providers.Plugins
		newPlugins := oldPlugins
		if newPlugins.Config == nil {
			newPlugins.Config = make(map[string]json.RawMessage)
		} else {
			cfgCopy := make(map[string]json.RawMessage, len(oldPlugins.Config))
			for k, v := range oldPlugins.Config {
				cfgCopy[k] = v
			}
			newPlugins.Config = cfgCopy
		}
		newPlugins.Config[name] = raw

		candidate := s.GetConfig().Providers
		candidate.Plugins = newPlugins
		// Before anything is written or published, and the registry that is
		// built here is the one that goes live below. A registry that cannot
		// be built is the caller's mistake, and finding it here costs nothing
		// to undo — finding it after the pipeline is live means the process is
		// already running the rejected configuration.
		candidateRegistry, err := s.prepareCredentialRegistry(candidate.Credentials)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if err := s.persistProviders(candidate); err != nil {
			log.Printf("failed to persist config: %v", err)
			http.Error(w, "failed to persist config to disk", http.StatusInternalServerError)
			return
		}
		skipped, err := s.rebuildPipelineReportingSkips(newPlugins)
		if err != nil {
			if rollbackErr := s.persistProviders(s.GetConfig().Providers); rollbackErr != nil {
				log.Printf("failed to restore config after rejected plugin update: %v", rollbackErr)
			}
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		// The registry prepared above, not a second one built from the same
		// configuration. Nothing after the pipeline goes live can fail, so
		// there is no state in which disk, config and pipeline disagree.
		s.applyProviders(candidate, candidateRegistry)

		w.Header().Set("Content-Type", "application/json")
		writePluginsWithWarnings(w, newPlugins, skipped)
	}))

	// GET /_torana/api/conversations — conversations seen recently, most
	// recently active first. Metadata only: identifiers, timestamps, and token
	// counts, never message content. The /v1/ prefix reaches this through the
	// same shim as every other route.
	mux.HandleFunc("/_torana/api/conversations", s.controlPlaneGuard(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		list := s.conversations.List()
		if list == nil {
			// An empty array rather than null, matching /feed.
			list = []conversation.Record{}
		}
		b, _ := json.Marshal(struct {
			Conversations []conversation.Record `json:"conversations"`
		}{Conversations: list})
		w.Write(b)
	}))

	// GET /_torana/api/feed — one-shot JSON snapshot of recent events,
	// newest-first (up to the ring-buffer capacity, default 200).
	mux.HandleFunc("/_torana/api/feed", s.controlPlaneGuard(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		snap := s.feed.Snapshot()
		if snap == nil {
			// Return an empty JSON array instead of null for API ergonomics.
			w.Write([]byte("[]"))
			return
		}
		b, _ := json.Marshal(snap)
		w.Write(b)
	}))

	// GET /_torana/api/stream — SSE stream of live RequestEvents.
	// On connect the current snapshot is replayed (oldest-to-newest) so the
	// client gets a consistent view, then new events are pushed as they arrive.
	// The stream honors request-context cancellation (client disconnect).
	mux.HandleFunc("/_torana/api/stream", s.controlPlaneGuard(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		flusher, ok := w.(http.Flusher)
		if !ok {
			http.Error(w, "streaming not supported", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Connection", "keep-alive")

		// Subscribe and capture the snapshot atomically under one lock, so an
		// event arriving between snapshot and subscribe is never delivered twice.
		snap, ch, unsub := s.feed.SubscribeWithSnapshot()
		defer unsub()

		// Replay existing events oldest-first so the client sees a coherent
		// history in chronological order before live events begin.
		if len(snap) > 0 {
			for i := len(snap) - 1; i >= 0; i-- {
				b, err := json.Marshal(snap[i])
				if err != nil {
					continue
				}
				fmt.Fprintf(w, "data: %s\n\n", b)
			}
			flusher.Flush()
		}
		// Send a comment as well as headers: browsers can wait for the first
		// body bytes before opening a quiet EventSource. This is not a feed event.
		fmt.Fprint(w, ": connected\n\n")
		flusher.Flush()

		ctx := r.Context()
		for {
			select {
			case <-ctx.Done():
				// Client disconnected.
				return
			case ev, ok := <-ch:
				if !ok {
					// Channel closed by unsub (shouldn't happen before ctx cancel,
					// but handle it gracefully).
					return
				}
				b, err := json.Marshal(ev)
				if err != nil {
					continue
				}
				fmt.Fprintf(w, "data: %s\n\n", b)
				flusher.Flush()
			}
		}
	}))

	// /_torana/plugin/<name>/* — per-plugin HTTP namespace.
	//
	// Plugins that declare the run_on_http_request hook and the env.serve_http
	// permission can serve their own HTTP UI/API under this prefix. The route
	// is NON-chat: it does NOT go through the Director or ReverseProxy.
	mux.HandleFunc("/_torana/plugin/", s.controlPlanePluginGuard(func(w http.ResponseWriter, r *http.Request) {
		// Parse plugin name: first path segment after /_torana/plugin/.
		rest := strings.TrimPrefix(r.URL.Path, "/_torana/plugin/")
		var pluginName, pluginRelPath string
		if idx := strings.IndexByte(rest, '/'); idx >= 0 {
			pluginName = rest[:idx]
			pluginRelPath = rest[idx:] // retains the leading '/'
		} else {
			pluginName = rest
			pluginRelPath = "/"
		}
		if pluginName == "" {
			http.Error(w, "plugin name required", http.StatusNotFound)
			return
		}

		// Load the pinned pipeline. No pipeline → service unavailable.
		raw := s.pluginPipeline.Load()
		if raw == nil {
			http.Error(w, "plugin pipeline not available", http.StatusServiceUnavailable)
			return
		}
		pp := raw.(*plugin.PluginPipeline)
		if !pp.TryAcquire() {
			http.Error(w, "plugin pipeline draining", http.StatusServiceUnavailable)
			return
		}
		defer pp.Release()

		// Build the pb.HttpRequest from the incoming net/http request.
		var bodyBytes []byte
		if r.Body != nil {
			lr := io.LimitReader(r.Body, maxBodySize+1)
			var readErr error
			bodyBytes, readErr = io.ReadAll(lr)
			r.Body.Close()
			if readErr != nil {
				http.Error(w, "read body", http.StatusInternalServerError)
				return
			}
			if int64(len(bodyBytes)) > maxBodySize {
				http.Error(w, "request body too large", http.StatusRequestEntityTooLarge)
				return
			}
		}
		httpReq := &pb.HttpRequest{
			Method:     r.Method,
			Path:       pluginRelPath,
			Query:      r.URL.RawQuery,
			Scheme:     requestScheme(r),
			RemoteAddr: r.RemoteAddr,
			Body:       bodyBytes,
		}
		// Headers are NOT serialized here: the raw incoming map travels to the
		// dispatch boundary, which applies the three-class header policy
		// against the exact executing plugin's grants.
		resp, err := dispatchPluginHTTPRequest(r.Context(), pp, pluginName, httpReq, r.Header)
		if err != nil {
			if errors.Is(err, plugin.ErrServeHTTPForbidden) {
				http.Error(w, "plugin lacks env.serve_http permission", http.StatusForbidden)
				return
			}
			log.Printf("[proxy] /_torana/plugin/%s: %v", pluginName, err)
			http.Error(w, "plugin dispatch error", http.StatusServiceUnavailable)
			return
		}
		if resp == nil {
			http.Error(w, "plugin not found or did not handle request", http.StatusNotFound)
			return
		}
		if len(resp.Body) > maxBodySize {
			http.Error(w, "plugin response body too large", http.StatusBadGateway)
			return
		}

		if err := applyPluginResponseHeaders(w.Header(), resp.HeadersJson); err != nil {
			http.Error(w, "plugin returned invalid response headers", http.StatusBadGateway)
			return
		}
		status := int(resp.Status)
		if status == 0 {
			status = http.StatusOK
		}
		if status < 100 || status > 599 {
			http.Error(w, "plugin returned invalid response status", http.StatusBadGateway)
			return
		}
		w.WriteHeader(status)
		if len(resp.Body) > 0 {
			w.Write(resp.Body)
		}
	}))

	// GET /_torana/ — embedded SPA dashboard.
	spaHandler := http.StripPrefix("/_torana/", controlplane.Handler())
	mux.Handle("/_torana/", s.controlPlaneGuard(spaHandler.ServeHTTP))

	// GET /_torana — redirect to /_torana/
	mux.HandleFunc("/_torana", s.controlPlaneGuard(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/_torana/", http.StatusMovedPermanently)
	}))

	// v1 is the canonical public control-plane API. The unversioned API remains
	// available for existing local scripts and the original dashboard route, but
	// all v1 requests are translated before dispatch so both paths share exactly
	// the same auth, validation, and response behavior.
	mux.HandleFunc("/_torana/api/v1", s.controlPlaneGuard(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/_torana/api/v1/", http.StatusMovedPermanently)
	}))
	// Enabled plugins may contribute digest-bound, JSON-only agent operations
	// through agent.json. Dispatch still uses the existing isolated
	// run_on_http_request hook and env.serve_http approval.
	mux.HandleFunc("/_torana/api/v1/agent/plugins/", s.controlPlaneGuard(s.handlePluginAgentOperation))
	mux.HandleFunc(changesAPIPath, s.controlPlaneGuard(s.handleOperatorChanges))
	mux.HandleFunc(changesAPIPath+"/", s.controlPlaneGuard(s.handleOperatorChanges))
	mux.HandleFunc(suggestionsAPIPath, s.controlPlaneGuard(s.handleAgentSuggestions))
	mux.HandleFunc(suggestionsAPIPath+"/", s.controlPlaneGuard(s.handleAgentSuggestions))
	mux.HandleFunc("/_torana/api/v1/system", s.controlPlaneGuard(s.systemStatus))
	mux.HandleFunc("/_torana/api/v1/system/stop", s.controlPlaneGuard(s.requestStop))
	mux.HandleFunc(mcpTokenAPIPath, s.controlPlaneGuard(s.handleMCPToken))
	mux.HandleFunc(mcpTokenAPIPath+"/setup", s.controlPlaneGuard(s.handleMCPToken))
	mux.HandleFunc(mcpTokenAPIPath+"/rotate", s.controlPlaneGuard(s.handleMCPToken))
	mux.HandleFunc("/_torana/mcp", s.handleMCP)
	mux.HandleFunc(claudeHooksPath, s.controlPlaneGuard(s.handleClaudeHook))
	mux.HandleFunc("/_torana/api/v1/", s.controlPlaneGuard(func(w http.ResponseWriter, r *http.Request) {
		legacyPath := strings.TrimPrefix(r.URL.Path, "/_torana/api/v1")
		if legacyPath == "/" || legacyPath == "/agent" {
			if r.Method != http.MethodGet {
				w.Header().Set("Allow", http.MethodGet)
				writeAgentError(w, http.StatusMethodNotAllowed, "method_not_allowed", "discovery only supports GET")
				return
			}
			writeAgentJSON(w, http.StatusOK, s.agentAPIDiscovery())
			return
		}
		if legacyPath == "/stats" {
			captured := newBufferedAgentResponse()
			statsHandler(captured, r)
			flushAgentResponse(w, captured)
			return
		}
		clone := r.Clone(r.Context())
		urlCopy := *r.URL
		clone.URL = &urlCopy
		clone.URL.Path = "/_torana/api" + legacyPath
		// Preserve streaming semantics for SSE. All bounded v1 responses pass
		// through a small adapter that turns legacy text errors into the stable
		// JSON error envelope advertised to agents.
		if legacyPath == "/stream" {
			if r.Method != http.MethodGet {
				w.Header().Set("Allow", http.MethodGet)
				writeAgentError(w, http.StatusMethodNotAllowed, "method_not_allowed", "stream only supports GET")
				return
			}
			mux.ServeHTTP(w, clone)
			return
		}
		captured := newBufferedAgentResponse()
		mux.ServeHTTP(captured, clone)
		flushAgentResponse(w, captured)
	}))

	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		currentCfg := s.GetConfig()
		// Panic recovery for the request handler goroutine.
		defer func() {
			if rec := recover(); rec != nil {
				// http.ErrAbortHandler is the sanctioned abort for client
				// disconnects (ReverseProxy panics with it by design) —
				// re-panic so net/http handles it quietly instead of
				// logging it as a crash.
				if err, ok := rec.(error); ok && err == http.ErrAbortHandler {
					panic(rec)
				}
				log.Printf("panic in request handler: %v", rec)
				http.Error(w, "internal server error", http.StatusInternalServerError)
			}
		}()

		// Assign a request ID scoping all plugin meta state, and stash
		// per-request data for the Director/ModifyResponse/summarizer path.
		// The pipeline is pinned (Acquire) for the whole request so a
		// hot-reload swap cannot drain-and-close the runtime that holds
		// this request's state mid-flight.
		rs := &reqState{
			ID:                reqCounter.Add(1),
			Start:             time.Now(),
			CallerCredentials: callerCredentialsFrom(r),
		}
		if pp := s.pluginPipeline.Load(); pp != nil {
			rs.Pipeline = s.acquireRequestPipeline(pp.(*plugin.PluginPipeline))
			if rs.Pipeline == nil {
				log.Printf("plugin request admission refused id=%d: pipeline unavailable after reload retries", rs.ID)
				w.Header().Set("Retry-After", "1")
				http.Error(w, "plugin pipeline unavailable; retry request", http.StatusServiceUnavailable)
				return
			}
		}
		r = r.WithContext(context.WithValue(r.Context(), reqStateKey{}, rs))
		// Drop request-scoped plugin state when the request completes, then
		// release the pinned pipeline.
		//
		// This runs after the streamDone wait below. ServeHTTP returning is NOT
		// sufficient on the streaming path: the goroutine closes the pipe
		// before its observational hook, so EOF releases ServeHTTP while the
		// hook still needs this state.
		defer func() {
			// Wait here too, not only after ServeHTTP.
			//
			// ReverseProxy panics with http.ErrAbortHandler when a client
			// disconnects mid-stream, and this handler re-panics it. During
			// that unwind the normal-path wait is skipped entirely, so
			// EndRequest could delete request-scoped metadata while the stream
			// goroutine was still draining or running its observational hook.
			// Putting the wait in the deferred cleanup gives normal return,
			// ErrAbortHandler and any other panic the same invariant.
			rs.finalizeRequest()
		}()
		// If no provider matches and no default, reject.
		prov, receivedProvider, _ := provider.Resolve(r.URL.Path, currentCfg.Providers)
		if prov == nil && currentCfg.DefaultProvider == "" {
			http.Error(w, "no provider configured for this path", http.StatusBadGateway)
			return
		}
		if receivedProvider == "" {
			receivedProvider = currentCfg.DefaultProvider
		}
		if prov == nil {
			if fallback, ok := currentCfg.Providers.Providers[receivedProvider]; ok {
				prov = &fallback
			}
		}
		if prov != nil && prov.Bridge != nil {
			rs.BridgeClient = prov.Bridge.Client
		}
		if debugEnabled() {
			log.Printf("[debug] request received id=%d method=%s provider=%s", rs.ID, r.Method, receivedProvider)
		}

		// Enforce request body limit before it reaches Director or failover
		if r.Body != nil {
			r.Body = http.MaxBytesReader(w, r.Body, maxBodySize)
			// Read the whole body now to trigger the limit before dispatch.
			bodyBytes, err := readRequestBody(r.Body, r.ContentLength)
			if err != nil {
				_ = r.Body.Close()
				var maxErr *http.MaxBytesError
				if errors.As(err, &maxErr) {
					if rs.BridgeClient.Valid() {
						writeBridgeLocalError(w, rs.BridgeClient, http.StatusRequestEntityTooLarge, "request body too large")
					} else {
						http.Error(w, "Request Entity Too Large", http.StatusRequestEntityTooLarge)
					}
				} else {
					if rs.BridgeClient.Valid() {
						writeBridgeLocalError(w, rs.BridgeClient, http.StatusBadRequest, "request body could not be read")
					} else {
						http.Error(w, "Bad Request", http.StatusBadRequest)
					}
				}
				return
			}
			r.Body.Close()
			rs.inboundBody = bodyBytes
			rs.inboundBodySet = true
			r.Body = io.NopCloser(bytes.NewReader(bodyBytes))
		}
		// The boundary read above consumed the caller's bytes. Rewrite reuses
		// that snapshot, so seed the accounting rather than counting a second
		// artificial read through trackingReader.
		tr := &trackingReader{ReadCloser: r.Body, bytesRead: int64(len(rs.inboundBody))}
		tw := &trackingWriter{ResponseWriter: w}
		r.Body = tr

		// ReverseProxy uses ErrAbortHandler to terminate a response whose body
		// failed after headers were written. Capture only that sentinel long
		// enough to finalize usage/feed/audit below, then re-panic it so net/http
		// still performs the sanctioned connection abort. Other panics retain
		// the ordinary outer recovery path.
		var responseAbort any
		func() {
			defer func() {
				if rec := recover(); rec != nil {
					if err, ok := rec.(error); ok && err == http.ErrAbortHandler {
						responseAbort = rec
						return
					}
					panic(rec)
				}
			}()
			proxy.ServeHTTP(tw, r)
		}()

		// Wait for the streaming goroutine's observational hook before reading
		// rs for stats and the feed. The deferred cleanup waits too; this one
		// orders the reads below, which happen before it.
		//
		// This is on the client's critical path — see reqState.streamDone.
		rs.awaitStreamDone()

		s.recordCompactionReports(rs)
		s.stats.RecordRequest(tr.bytesRead, tw.bytesWritten)
		canonicalInput, _ := rs.canonicalInputTokens()
		s.stats.RecordTokens(int64(rs.UsageIn), int64(rs.UsageOut))
		s.stats.RecordPromptUsage(int64(canonicalInput), int64(rs.UsageCacheRead), int64(rs.UsageCacheWrite))
		// Record the conversation here rather than in the Rewrite hook: the
		// provider's cache token counts only exist once the response has been
		// read, and they are the ground truth for whether a prefix was warm.
		s.conversations.Observe(conversation.Observation{
			ID:             rs.ConversationID,
			CachePrefixKey: rs.CachePrefixKey,
			Provider:       rs.Provider,
			Model:          rs.Model,
			Format:         rs.InitialFormat,
			Path:           rs.Path,
			CacheRead:      rs.UsageCacheRead,
			CacheWrite:     rs.UsageCacheWrite,
			TokensIn:       canonicalInput,
			TokensOut:      rs.UsageOut,
		})
		// Host request metrics: latency + outcome, labeled by model/provider.
		// The host sees every response (including errors and vetoes), so this
		// is the reliable source of truth for latency and status.
		latencyMS := float64(time.Since(rs.Start).Microseconds()) / 1000
		metrics.RecordProxyRequest(r.Context(), rs.Model, rs.Provider, tw.status, latencyMS)
		metrics.RecordTokens(r.Context(), rs.Model, rs.Provider, rs.UsageIn, rs.UsageOut)
		metrics.RecordCacheTokens(r.Context(), rs.Model, rs.Provider, rs.UsageCacheRead, rs.UsageCacheWrite)
		// Record explicitly intercepted inference requests in the live feed.
		// Auxiliary provider APIs are transparent and intentionally absent.
		var invokedPlugins []string
		if rs.Pipeline != nil {
			invokedPlugins = rs.Pipeline.InvokedPlugins(rs.ID)
		}
		if rs.Intercepted {
			var transformedBy []string
			if rs.Verdict == "transform" {
				transformedBy = rs.TransformedBy
			}
			s.feed.Add(metrics.RequestEvent{
				ConversationID:   rs.ConversationID,
				Timestamp:        rs.Start.UTC().Format(time.RFC3339Nano),
				Provider:         rs.Provider,
				RequestedModel:   rs.Model,
				ReportedModel:    rs.ReportedModel,
				Status:           tw.status,
				LatencyMS:        latencyMS,
				TokensIn:         int64(canonicalInput),
				TokensOut:        int64(rs.UsageOut),
				CacheReadTokens:  int64(rs.UsageCacheRead),
				CacheWriteTokens: int64(rs.UsageCacheWrite),
				BytesIn:          tr.bytesRead,
				BytesOut:         tw.bytesWritten,
				Verdict:          rs.Verdict,
				PluginFailure:    rs.PluginFailure,
				ErrorCode:        rs.AuditErrorCode,
				Plugins:          invokedPlugins,
				TransformedBy:    transformedBy,
			})
		}
		if debugEnabled() {
			log.Printf("[debug] request completed id=%d intercepted=%t provider=%s format=%s model=%s upstream_contacted=%t status=%d latency_ms=%.3f plugins=%v verdict=%s",
				rs.ID, rs.Intercepted, rs.Provider, rs.InitialFormat, rs.Model, rs.UpstreamStatus != 0, tw.status, latencyMS, invokedPlugins, rs.Verdict)
		}
		s.appendAudit(rs, tw.status, invokedPlugins)
		if responseAbort != nil {
			panic(responseAbort)
		}
	})

	srv := &http.Server{
		Addr:         ":" + cfg.Port,
		Handler:      mux,
		ReadTimeout:  30 * time.Second,
		WriteTimeout: 0, // disabled – SSE streams are long-lived
		IdleTimeout:  120 * time.Second,
	}

	// Wire failover transport so the proxy retries across fallback providers.
	proxy.Transport = &failoverRoundTripper{
		base: http.DefaultTransport,
		cfg: func() provider.Config {
			return s.GetConfig().Providers
		},
		resolveCredential: s.resolveCredential,
		rateLimiter:       s.rateLimiter,
	}

	s.proxy = proxy
	s.httpServer = srv
	// Background plugin ticks. Returns nil unless an operator configured an
	// interval; the loop additionally does nothing until some loaded plugin
	// both declares run_on_tick and holds env.background_tick.
	s.ticker = s.startTicker(cfg.Providers.Plugins.Runtime.TickInterval())
	return s, nil
}

func runStreamingAfterResponse(ctx context.Context, pl *plugin.PluginPipeline) error {
	hookCtx := context.WithoutCancel(ctx)
	rs := reqStateFrom(hookCtx)
	if rs == nil {
		return errors.New("stream completion missing request state")
	}
	resp := rs.chatResponse(rs.Model, "", nil, "")
	_, err := pl.RunAfterResponse(hookCtx, rs.ID, resp, false)
	return err
}

// --- Lifecycle --------------------------------------------------------------

// Reload publishes its replacement before draining the old generation. Retry
// admission against that replacement, but bound retries so sustained reloads
// or shutdown cannot spin forever. A nil result must never bypass policy.
func (s *Server) acquireRequestPipeline(candidate *plugin.PluginPipeline) *plugin.PluginPipeline {
	for attempt := 0; attempt < 3; attempt++ {
		if attempt > 0 {
			candidate, _ = s.pluginPipeline.Load().(*plugin.PluginPipeline)
		}
		if candidate != nil && candidate.TryAcquire() {
			return candidate
		}
	}
	return nil
}

func (s *Server) controlPlaneGuard(next http.HandlerFunc) http.HandlerFunc {
	return s.controlPlaneGuardWithHeaders(next, false, false)
}

func (s *Server) controlPlanePluginGuard(next http.HandlerFunc) http.HandlerFunc {
	return s.controlPlaneGuardWithHeaders(next, true, true)
}

func (s *Server) controlPlaneGuardWithHeaders(next http.HandlerFunc, allowSameOriginFrame, sandboxDocument bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !isLoopbackRemote(r.RemoteAddr) {
			http.Error(w, "control plane is localhost-only", http.StatusForbidden)
			return
		}
		if !isControlPlaneHost(r.Host) {
			http.Error(w, "invalid control-plane host", http.StatusForbidden)
			return
		}
		if isControlPlaneMutation(r.Method) && !isSameOriginControlPlaneRequest(r) {
			http.Error(w, "invalid control-plane origin", http.StatusForbidden)
			return
		}
		setControlPlaneSecurityHeaders(w, allowSameOriginFrame, sandboxDocument)
		if expected := r.Header.Get("X-Torana-Instance-ID"); expected != "" && expected != s.instanceID {
			writeAgentError(w, http.StatusPreconditionFailed, "stale_instance", "the requested instance no longer owns this endpoint; inspect status and retry")
			return
		}
		next(w, r)
	}
}

// requestScheme reports the scheme of an inbound request for a plugin's
// HttpRequest, derived from the ACTUAL ACCEPTED CONNECTION only: "https" for
// a TLS connection, "http" otherwise. An absolute-form request URI is
// supplied by the caller and is not proof of transport security — trusting it
// would let a loopback client make a plaintext request appear secure to a
// plugin (plugins use scheme for absolute URLs, secure-cookie behavior, and
// security decisions). X-Forwarded-Proto is equally untrusted without a
// separately designed trusted-proxy boundary. Both HTTP dispatch routes
// (/_torana/plugin/ and /_torana/api/v1/agent/...) use this, so a plugin sees
// one scheme vocabulary no matter which route served it.
func requestScheme(r *http.Request) string {
	if r.TLS != nil {
		return "https"
	}
	return "http"
}

func isLoopbackRemote(remoteAddr string) bool {
	host, _, err := net.SplitHostPort(remoteAddr)
	if err != nil {
		host = remoteAddr
	}
	ip := net.ParseIP(strings.Trim(host, "[]"))
	return ip != nil && ip.IsLoopback()
}

// isControlPlaneHost defends a localhost-bound browser session from DNS
// rebinding. Only literal loopback hosts and localhost are accepted; external
// names that happen to resolve to 127.0.0.1 are intentionally rejected.
func isControlPlaneHost(hostport string) bool {
	if hostport == "" {
		return false
	}
	host, _, err := net.SplitHostPort(hostport)
	if err != nil {
		host = hostport
	}
	host = strings.Trim(strings.ToLower(host), "[]")
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func isControlPlaneMutation(method string) bool {
	switch method {
	case http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete:
		return true
	default:
		return false
	}
}

// Browsers attach Origin to fetch/XHR mutations. Requiring it to match the
// loopback Host prevents a malicious website from issuing state-changing
// requests to a developer's local proxy. Non-browser tools can use the
// explicit X-Torana-Local-Request header instead of forging browser metadata.
func isSameOriginControlPlaneRequest(r *http.Request) bool {
	origin := r.Header.Get("Origin")
	if origin == "" {
		return r.Header.Get("X-Torana-Local-Request") == "1"
	}
	u, err := url.Parse(origin)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return false
	}
	if !isControlPlaneHost(u.Host) {
		return false
	}
	return strings.EqualFold(u.Host, r.Host)
}

func setControlPlaneSecurityHeaders(w http.ResponseWriter, allowSameOriginFrame, sandboxDocument bool) {
	h := w.Header()
	h.Set("Cache-Control", "no-store")
	h.Set("Pragma", "no-cache")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Referrer-Policy", "no-referrer")
	frameAncestors := "'none'"
	h.Set("X-Frame-Options", "DENY")
	if allowSameOriginFrame {
		frameAncestors = "'self'"
		h.Set("X-Frame-Options", "SAMEORIGIN")
	}
	// The embedded dashboard currently has an inline script and stylesheet, so
	// unsafe-inline is constrained to same-origin content rather than opening
	// the page to third-party script or frame sources.
	policy := "default-src 'self'; base-uri 'none'; object-src 'none'; frame-ancestors " + frameAncestors + "; form-action 'self'; connect-src 'self'; img-src 'self' data:; style-src 'self' 'unsafe-inline'; script-src 'self' 'unsafe-inline'"
	if !sandboxDocument {
		// Only the host UI loads public fonts. Plugin documents retain their
		// existing sandbox and same-origin-only resource policy.
		policy += "; font-src 'self' https://fonts.gstatic.com"
	}
	if sandboxDocument {
		// Plugin-served HTML shares the control-plane listener, but it must never
		// share the control-plane ORIGIN. CSP sandbox without allow-same-origin
		// gives the document an opaque origin even when it is opened directly in
		// a new tab. Its scripts therefore cannot read or mutate /_torana/api;
		// mutation requests carry Origin: null and fail the host origin guard.
		// Keep the iframe sandbox too: the response policy is the owning boundary
		// and protects every present and future navigation path.
		policy += "; sandbox allow-scripts allow-forms"
	}
	h.Set("Content-Security-Policy", policy)
}

func (s *Server) GetConfig() Config {
	s.configMu.RLock()
	defer s.configMu.RUnlock()
	return s.config
}

// Handler returns the server's HTTP handler (the provider-routing mux). The
// MITM ingress delegates decrypted chat requests to it so they run through the
// full plugin pipeline exactly like a direct /provider/<name>/… call.
func (s *Server) Handler() http.Handler {
	return s.httpServer.Handler
}

// SetProviders hot-reloads the provider configuration without restarting.
// SetProviders publishes a configuration to the live server, or reports why it
// could not.
//
// It RETURNS the rejection rather than only logging it. Control-plane handlers
// persist a candidate to disk before publishing it; when this swallowed a bad
// credential registry, the write had already landed, the handler still
// answered 200, and disk and memory disagreed from then on — the operator was
// told their change took effect while the running proxy kept the old one, and
// the next restart would load the config that had been rejected.
func (s *Server) SetProviders(cfg provider.Config) error {
	registry, err := s.prepareCredentialRegistry(cfg.Credentials)
	if err != nil {
		log.Printf("config hot-reload rejected credential registry: %v", err)
		return err
	}
	s.applyProviders(cfg, registry)
	return nil
}

func clonePluginConfig(src map[string]json.RawMessage) map[string]json.RawMessage {
	if src == nil {
		return make(map[string]json.RawMessage)
	}
	dst := make(map[string]json.RawMessage, len(src))
	for key, raw := range src {
		dst[key] = append(json.RawMessage(nil), raw...)
	}
	return dst
}

func pluginApprovals(src map[string]provider.PluginApproval) map[string]plugin.Approval {
	if src == nil {
		return nil
	}
	dst := make(map[string]plugin.Approval, len(src))
	for key, approval := range src {
		httpBindings := make(map[string]plugin.HTTPApproval, len(approval.HTTPEndpoints))
		for name, binding := range approval.HTTPEndpoints {
			httpBindings[name] = plugin.HTTPApproval{Origin: binding.Origin, Methods: append([]string(nil), binding.Methods...), TimeoutMS: binding.TimeoutMS, MaxRequestBytes: binding.MaxRequestBytes, MaxResponseBytes: binding.MaxResponseBytes, MaxCallsPerMinute: binding.MaxCallsPerMinute}
		}
		fileBindings := make(map[string]plugin.FileApproval, len(approval.Files))
		for path, binding := range approval.Files {
			fileBindings[path] = plugin.FileApproval{MaxBytes: binding.MaxBytes, RetainedFiles: binding.RetainedFiles}
		}
		credentialBindings := make(map[string]string, len(approval.Credentials))
		for slot, id := range approval.Credentials {
			credentialBindings[slot] = id
		}
		modelBindings := make(map[string]plugin.ModelServiceApproval, len(approval.ModelServices))
		for name, binding := range approval.ModelServices {
			modelBindings[name] = plugin.ModelServiceApproval{Provider: binding.Provider, Model: binding.Model, Path: binding.Path, TimeoutMS: binding.TimeoutMS, MaxTokens: binding.MaxTokens, MaxInputBytes: binding.MaxInputBytes, MaxCallsPerMinute: binding.MaxCallsPerMinute, MaxTokensPerHour: binding.MaxTokensPerHour}
		}
		pricingBindings := make(map[string]plugin.PricingApproval, len(approval.PricingResources))
		for name, binding := range approval.PricingResources {
			models := make([]plugin.PricingModelApproval, 0, len(binding.Models))
			for _, model := range binding.Models {
				models = append(models, plugin.PricingModelApproval{Provider: model.Provider, Model: model.Model, InputUSDPerMTok: model.InputUSDPerMTok, OutputUSDPerMTok: model.OutputUSDPerMTok, CacheReadUSDPerMTok: model.CacheReadUSDPerMTok, CacheWriteUSDPerMTok: model.CacheWriteUSDPerMTok})
			}
			pricingBindings[name] = plugin.PricingApproval{Models: models}
		}
		cacheBindings := make(map[string]plugin.PromptCacheApproval, len(approval.PromptCachePolicies))
		for name, binding := range approval.PromptCachePolicies {
			models := make([]plugin.PromptCacheModelApproval, 0, len(binding.Models))
			for _, model := range binding.Models {
				tiers := make([]plugin.PromptCacheTierApproval, 0, len(model.Tiers))
				for _, tier := range model.Tiers {
					tiers = append(tiers, plugin.PromptCacheTierApproval{TTLSeconds: tier.TTLSeconds, WriteMultiplier: tier.WriteMultiplier, Marker: append(json.RawMessage(nil), tier.Marker...)})
				}
				models = append(models, plugin.PromptCacheModelApproval{Provider: model.Provider, Model: model.Model, CacheReadUSDPerMTok: model.CacheReadUSDPerMTok, CacheWriteUSDPerMTok: model.CacheWriteUSDPerMTok, RefreshOnRead: model.RefreshOnRead, WarmIntervalSeconds: model.WarmIntervalSeconds, Tiers: tiers})
			}
			cacheBindings[name] = plugin.PromptCacheApproval{Models: models}
		}
		dst[key] = plugin.Approval{
			Digest:              approval.Digest,
			Permissions:         append([]string(nil), approval.Permissions...),
			FailureMode:         approval.FailureMode,
			Credentials:         credentialBindings,
			Files:               fileBindings,
			HTTPEndpoints:       httpBindings,
			ModelServices:       modelBindings,
			PricingResources:    pricingBindings,
			PromptCachePolicies: cacheBindings,
		}
	}
	return dst
}

func (s *Server) persistProviders(cfg provider.Config) error {
	path := s.configPath
	if path == "" {
		path = "config.json"
	}
	return provider.Save(path, cfg)
}

var errControlPlaneBodyTooLarge = errors.New("control-plane request body too large")

func readControlPlaneBody(body io.Reader) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(body, maxBodySize+1))
	if err != nil {
		return nil, err
	}
	if len(data) > maxBodySize {
		return nil, errControlPlaneBodyTooLarge
	}
	return data, nil
}

// applyProviderConfigTransaction keeps persisted state and in-memory state in
// lockstep. Candidate resources are brought up before persistence, and every
// live change is rolled back if a later step or the atomic save fails. Config
// file polling is intentionally not used: all live mutation comes through this
// coordinated path.
func (s *Server) applyProviderConfigTransaction(current, incoming provider.Config) error {
	if incoming.Port <= 0 || incoming.Port > 65535 {
		return fmt.Errorf("port must be between 1 and 65535")
	}

	c1, c2 := incoming.Cache, current.Cache
	c1.Redis.Password, c2.Redis.Password = "", ""
	cacheChanged := c1 != c2
	mitmChanged := !reflect.DeepEqual(incoming.MITM, current.MITM)
	portChanged := incoming.Port != current.Port
	auditChanged := !reflect.DeepEqual(incoming.Audit, current.Audit)
	var candidateAudit *auditlog.Writer
	if auditChanged {
		var err error
		candidateAudit, err = openAuditWriter(incoming.Audit)
		if err != nil {
			return err
		}
		defer func() {
			if candidateAudit != nil {
				_ = candidateAudit.Close()
			}
		}()
	}
	candidateCredentials, err := s.prepareCredentialRegistry(incoming.Credentials)
	if err != nil {
		return err
	}
	// The registry that is serving requests right now. A rollback restores the
	// object that was already working rather than building a new one, which
	// could itself fail — at the one moment the process has nothing else to
	// fall back to.
	liveCredentials := s.liveCredentialRegistry()

	rollbackLive := func() {
		if portChanged {
			if err := s.SetPort(current.Port); err != nil {
				log.Printf("failed to roll back listener port: %v", err)
			}
		}
		if mitmChanged {
			if err := s.applyMITM(current.MITM); err != nil {
				log.Printf("failed to roll back MITM config: %v", err)
			}
		}
		if cacheChanged {
			if err := s.ReconfigureCache(current.Cache); err != nil {
				log.Printf("failed to roll back cache config: %v", err)
			}
		}
		s.applyProviders(current, liveCredentials)
	}

	if cacheChanged {
		if err := s.ReconfigureCache(incoming.Cache); err != nil {
			return err
		}
	}
	if mitmChanged {
		if err := s.applyMITM(incoming.MITM); err != nil {
			if cacheChanged {
				_ = s.ReconfigureCache(current.Cache)
			}
			return err
		}
	}
	if portChanged {
		if err := s.SetPort(incoming.Port); err != nil {
			if mitmChanged {
				_ = s.applyMITM(current.MITM)
			}
			if cacheChanged {
				_ = s.ReconfigureCache(current.Cache)
			}
			return err
		}
	}
	if err := s.persistProviders(incoming); err != nil {
		rollbackLive()
		return fmt.Errorf("failed to persist config to disk: %w", err)
	}
	if auditChanged {
		// Publish the persisted config and its already-opened writer under one
		// lock ordering. A request can finish on the old sink or the new sink,
		// never on a closed writer and never on an unvalidated destination.
		s.configMu.Lock()
		s.auditMu.Lock()
		oldAudit := s.auditWriter
		s.auditWriter = candidateAudit
		candidateAudit = nil
		s.config.Providers = incoming
		s.credentialMu.Lock()
		s.credentials = candidateCredentials
		s.credentialMu.Unlock()
		s.auditMu.Unlock()
		s.configMu.Unlock()
		s.rateLimiter.Update(incoming.Limits.RPM, incoming.Limits.Concurrency)
		if oldAudit != nil {
			_ = oldAudit.Close()
		}
		log.Printf("config hot-reload: %d providers loaded", len(incoming.Providers))
	} else {
		// Same registry that was validated at the top of this function.
		s.applyProviders(incoming, candidateCredentials)
	}
	return nil
}

func (s *Server) resolveSecret(envName, encVal string) string {
	if envName != "" {
		if val := os.Getenv(envName); val != "" {
			return val
		}
	}
	if encVal != "" {
		if s.secrets == nil {
			log.Printf("failed to decrypt secret: store is not initialized")
			return ""
		}
		val, err := s.secrets.Decrypt(encVal)
		if err != nil {
			log.Printf("failed to decrypt secret: %v", err)
			return ""
		}
		return val
	}
	return ""
}

func buildCredentialRegistry(config provider.CredentialsConfig, local *credentialstore.Store) (*credentialapi.Registry, error) {
	sources := make(map[string]credentialapi.Source, len(config.Sources))
	for name, source := range config.Sources {
		sources[name] = credentialapi.Source{Type: source.Type, Config: append(json.RawMessage(nil), source.Config...)}
	}
	return credentialapi.NewRegistryWithProviders(sources, map[string]credentialapi.Provider{"local": local})
}

func (s *Server) resolveCredential(ctx context.Context, id string) ([]byte, error) {
	cfg := s.GetConfig().Providers.Credentials
	entry, ok := cfg.Entries[id]
	if !ok {
		return nil, fmt.Errorf("credential %q is not configured", id)
	}
	s.credentialMu.RLock()
	registry := s.credentials
	s.credentialMu.RUnlock()
	return registry.Resolve(ctx, entry.Source, entry.Key)
}

// prepareCredentialRegistry builds the registry a candidate would run with,
// WITHOUT installing it, and RETURNS IT so the same object can be published
// later.
//
// Returning it is the whole point. Checking that a registry *can* be built and
// then building a second one at publication time is not a check: credential
// providers are pluggable and their construction can be stateful, hold
// resources, or fail transiently, so the object that was validated and the
// object that goes live are not the same object. A factory that succeeded
// during the check and failed afterwards reached exactly the state the check
// existed to prevent — old config, old file, new pipeline, and a 500 admitting
// the two no longer agree.
//
// So preparation happens once, before anything is written or published, and
// what is published is what was prepared.
func (s *Server) prepareCredentialRegistry(config provider.CredentialsConfig) (*credentialapi.Registry, error) {
	registry, err := buildCredentialRegistry(config, s.credentialStore)
	if err != nil {
		return nil, fmt.Errorf("credential registry rejected: %w", err)
	}
	return registry, nil
}

// applyProviders publishes a configuration together with the registry prepared
// for it. It cannot fail — every fallible step happened before the caller
// reached this point, which is what makes "validate before publishing" true
// rather than merely intended.
func (s *Server) applyProviders(cfg provider.Config, registry *credentialapi.Registry) {
	s.credentialMu.Lock()
	s.credentials = registry
	s.credentialMu.Unlock()
	s.configMu.Lock()
	s.config.Providers = cfg
	s.configMu.Unlock()
	if !cfg.MCP.Enabled {
		s.retireMCPHandler()
	}
	s.rateLimiter.Update(cfg.Limits.RPM, cfg.Limits.Concurrency)
	log.Printf("config hot-reload: %d providers loaded", len(cfg.Providers))
}

// liveCredentialRegistry returns the registry currently serving requests, so a
// rollback can restore the object that was already working instead of building
// a new one that might not.
func (s *Server) liveCredentialRegistry() *credentialapi.Registry {
	s.credentialMu.RLock()
	defer s.credentialMu.RUnlock()
	return s.credentials
}

func (s *Server) normalizeSecretField(incomingEnc, storedEnc string) (string, error) {
	switch {
	case incomingEnc == secretSetSentinel:
		return storedEnc, nil
	case incomingEnc == "":
		return "", nil
	case secret.IsEncrypted(incomingEnc):
		return incomingEnc, nil
	default:
		if s.secrets == nil {
			return "", fmt.Errorf("secret store is not initialized")
		}
		return s.secrets.Encrypt(incomingEnc)
	}
}

// providerFieldsSent reports which keys the caller actually wrote for each
// provider, keyed by provider name. Presence is the whole point: encoding/json
// cannot distinguish "field omitted" from "field set to its zero value", and
// that distinction is what separates "the settings form doesn't manage pricing"
// from "the caller means to delete pricing". A malformed or unparseable body
// yields nil, which preserves nothing — the request will fail validation anyway.
func providerFieldsSent(body []byte) map[string]map[string]struct{} {
	var envelope struct {
		Providers map[string]map[string]json.RawMessage `json:"providers"`
	}
	if err := json.Unmarshal(body, &envelope); err != nil {
		return nil
	}
	sent := make(map[string]map[string]struct{}, len(envelope.Providers))
	for name, fields := range envelope.Providers {
		keys := make(map[string]struct{}, len(fields))
		for key := range fields {
			keys[key] = struct{}{}
		}
		sent[name] = keys
	}
	return sent
}

// sameJSONConfig reports whether two stored config blobs are the same JSON.
//
// Not bytes.Equal: provider.Save writes with json.MarshalIndent, which
// RE-INDENTS nested json.RawMessage. So a value written to disk comes back
// pretty-printed while the dashboard PUTs it compact, the byte comparison never
// matches after a restart, and every plugin's config is re-validated on every
// bulk write — which is precisely the lockout this comparison exists to avoid.
func sameJSONConfig(stored, incoming json.RawMessage) bool {
	if len(stored) == 0 || len(incoming) == 0 {
		return len(stored) == len(incoming)
	}
	var a, b bytes.Buffer
	if json.Compact(&a, stored) != nil || json.Compact(&b, incoming) != nil {
		// Unparseable on either side: treat as changed and let validation speak.
		return false
	}
	return a.String() == b.String()
}

// unmanagedProviderFields are per-provider settings that no control-plane form
// currently renders. A client that rebuilds a provider object from a form would
// drop them, so they are carried forward unless explicitly written.
var unmanagedProviderFields = []string{"pricing", "models", "responses_compaction", "cache", "bridge"}

// preserveUnmanagedProviderFields copies unmanaged fields from the stored config
// into the incoming one wherever the caller left them out. It mutates incoming.
func preserveUnmanagedProviderFields(stored, incoming map[string]provider.Provider, sent map[string]map[string]struct{}) {
	for name, incP := range incoming {
		curP, existed := stored[name]
		if !existed {
			continue
		}
		for _, field := range unmanagedProviderFields {
			if _, written := sent[name][field]; written {
				continue
			}
			switch field {
			case "pricing":
				incP.Pricing = curP.Pricing
			case "models":
				incP.Models = curP.Models
			case "responses_compaction":
				incP.ResponsesCompaction = curP.ResponsesCompaction
			case "cache":
				incP.Cache = curP.Cache
			case "bridge":
				incP.Bridge = curP.Bridge
			}
		}
		incoming[name] = incP
	}
}

func redactConfigSecrets(cfg provider.Config) provider.Config {
	if cfg.Cache.Redis.PasswordEnc != "" {
		cfg.Cache.Redis.PasswordEnc = secretSetSentinel
	}
	return cfg
}

// currentCache returns the active cache store under the guard mutex.
func (s *Server) currentCache() cache.Store {
	s.cacheMu.RLock()
	defer s.cacheMu.RUnlock()
	return s.sharedCache
}

// setCache atomically swaps the active cache store.
func (s *Server) setCache(c cache.Store) {
	s.cacheMu.Lock()
	s.sharedCache = c
	s.cacheMu.Unlock()
}

// newRuntime wires host callbacks for a WASM runtime.
func (s *Server) newRuntime() *wasm.Runtime {
	runtimeCfg := s.GetConfig().Providers.Plugins.Runtime
	memoryPages := uint32(0)
	if runtimeCfg.MemoryLimitMiB > 0 {
		if runtimeCfg.MemoryLimitMiB > 4096 {
			memoryPages = 65536
		} else {
			memoryPages = runtimeCfg.MemoryLimitMiB * 16
		}
	}
	rt := wasm.NewRuntimeWithCacheAndOptions(context.Background(), s.currentCache(), wasm.RuntimeOptions{
		PoolSize:            runtimeCfg.PoolSize,
		CallTimeout:         time.Duration(runtimeCfg.CallTimeoutMS) * time.Millisecond,
		MemoryLimitPages:    memoryPages,
		InstanceIdleTimeout: runtimeCfg.InstanceIdleTimeout(),
	})
	rt.CompactionReportFunc = func(ctx context.Context, pluginName string, report economics.CompactionReport, target wasm.PricingResource, summarizer *wasm.PricingResource) {
		rs := reqStateFrom(ctx)
		if rs == nil {
			return
		}
		rs.CompactionReports = append(rs.CompactionReports, attributedCompactionReport{Plugin: pluginName, Report: report, Target: target, Summarizer: summarizer})
	}
	rt.EvaluateCompactionFunc = s.evaluateCompaction
	// Compaction savings are priced against the FINAL provider/model, so the
	// pending route has to be known before pricing runs. It used to be sniffed
	// out of the mutated request's ToranaMeta["_route"]; the verdict is
	// recorded at the host call now, so read it directly rather than
	// re-deriving it from a request the plugin happened to return.
	rt.RequestMutationFunc = func(ctx context.Context, requestPB []byte) {
		rs := reqStateFrom(ctx)
		if rs == nil {
			return
		}
		rs.PendingRoute = rt.VerdictsFor(rs.ID).Route()
	}
	// Plugins report compaction savings via torana_record_savings. The
	// canonical CompactionReportFunc queues the report request-scoped;
	// recordCompactionReports prices and records it (including the aggregate
	// compactions counter and the OTLP savings gauge) only once the route is
	// committed.
	rt.PluginCounterFunc = func(pluginName string, counter string, delta int64) {
		s.stats.RecordPluginCounter(pluginName, counter, delta)
	}
	// Durable plugin state (env.state_*). The plugin name is supplied by the
	// host from the calling module, never by the guest payload, so one plugin
	// cannot address another's namespace.
	if s.pluginState != nil {
		rt.StateGetFunc = s.pluginState.Get
		rt.StateSetFunc = s.pluginState.Set
		rt.StateKeysFunc = s.pluginState.Keys
		rt.StateDeleteFunc = s.pluginState.Delete
		rt.StateGetVersionedFunc = s.pluginState.GetVersioned
		rt.StateCompareAndSetFunc = s.pluginState.CompareAndSet
		rt.StateCompareAndDeleteFunc = s.pluginState.CompareAndDelete
		rt.StateScanFunc = s.pluginState.Scan
	}
	rt.ModelCapabilitiesFunc = func(_ context.Context, args *pb.ModelCapabilitiesArgs) (*pb.ModelCapabilities, *pb.HostError) {
		capabilities, found := s.GetConfig().Providers.ModelCapabilities(args.Provider, args.Model)
		if !found {
			return nil, &pb.HostError{Code: pb.ErrorCode_ERROR_CODE_NOT_FOUND, Message: "model is not declared"}
		}
		return capabilities, nil
	}
	rt.SuggestFunc = func(ctx context.Context, pluginName string, args *pb.SuggestArgs) (string, *pb.HostError) {
		if !s.GetConfig().Providers.Suggestions.Enabled {
			return "", &pb.HostError{Code: pb.ErrorCode_ERROR_CODE_NOT_CONFIGURED, Message: "suggestions are disabled"}
		}
		rs := reqStateFrom(ctx)
		if rs == nil || rs.ConversationID == "" {
			return "", &pb.HostError{Code: pb.ErrorCode_ERROR_CODE_UNAVAILABLE, Message: "conversation identity is unavailable"}
		}
		if rs.UserTurn == 0 {
			return "", &pb.HostError{Code: pb.ErrorCode_ERROR_CODE_UNAVAILABLE, Message: "user turn is unavailable"}
		}
		id, err := s.suggestions.Create(rs.ConversationID, pluginName, rs.UserTurn, args)
		if err != nil {
			return "", &pb.HostError{Code: pb.ErrorCode_ERROR_CODE_UNAVAILABLE, Message: "suggestion could not be saved"}
		}
		metrics.RecordSuggestion(ctx, args.Kind, "pending", "plugin")
		return id, nil
	}
	rt.SuggestionOutcomesFunc = func(ctx context.Context, pluginName string) ([]byte, error) {
		if !s.GetConfig().Providers.Suggestions.Enabled {
			return nil, nil
		}
		rs := reqStateFrom(ctx)
		if rs == nil || rs.ConversationID == "" {
			return nil, nil
		}
		items, err := s.suggestions.List(rs.ConversationID, pluginName, rs.UserTurn)
		if err != nil {
			return nil, err
		}
		outcomes := make([]map[string]string, 0, len(items))
		for _, item := range items {
			outcomes = append(outcomes, map[string]string{
				"id": item.ID, "status": item.Status, "action": item.Action, "via": item.Via,
			})
		}
		return json.Marshal(outcomes)
	}
	rt.RouteEffortEnabledFunc = func(context.Context) bool {
		return s.GetConfig().Providers.Effort.Enabled
	}
	rt.ValidateRouteFunc = s.validateRouteHost
	rt.ValidateSyntheticResponseFunc = func(ctx context.Context, response *pb.SyntheticResponse) *pb.HostError {
		scope, ok := ctx.Value(syntheticResponseScopeKey{}).(syntheticResponseScope)
		if !ok {
			return &pb.HostError{Code: pb.ErrorCode_ERROR_CODE_UNAVAILABLE, Message: "synthetic response context is unavailable"}
		}
		if err := validateSyntheticForFormat(scope.format, scope.request, response); err != nil {
			return &pb.HostError{Code: pb.ErrorCode_ERROR_CODE_INVALID_ARGUMENT, Message: err.Error()}
		}
		return nil
	}
	rt.ExecutionInfoFunc = func(ctx context.Context) *pb.ExecutionInfo {
		rs := reqStateFrom(ctx)
		info := &pb.ExecutionInfo{}
		if rs == nil {
			return info
		}
		info.Provider, info.Model, info.SyntheticResponse = rs.Provider, rs.Model, rs.Synthetic
		if rs.ConversationID != "" {
			v := rs.ConversationID
			info.ConversationId = &v
		}
		if d, ok := ctx.Deadline(); ok {
			v := d.UnixMilli()
			info.DeadlineUnixMs = &v
		}
		return info
	}
	// Plugin-originated egress: refusals return framed in the HostError arm
	// (INVALID_ARGUMENT / NOT_CONFIGURED / UNAVAILABLE); the value arm carries
	// provider outcomes only.
	rt.SendRequestFunc = s.sendPluginRequest
	rt.ModelCompleteFunc = s.completeModel
	rt.ModelPricingFunc = s.modelPricing
	rt.PromptCachePolicyFunc = s.promptCachePolicy
	rt.CredentialGetFunc = func(ctx context.Context, pluginName, credentialID string) ([]byte, error) {
		return s.resolveCredential(ctx, credentialID)
	}
	if s.pluginFiles != nil {
		rt.FileAppendFunc = s.pluginFiles.Append
		rt.FileReadFunc = s.pluginFiles.Read
		rt.FileWriteFunc = s.pluginFiles.Write
		rt.FileListFunc = s.pluginFiles.List
		rt.FileDeleteFunc = s.pluginFiles.Delete
	}
	if s.pluginHTTP != nil {
		rt.HTTPRequestFunc = s.pluginHTTP.Do
	}
	// Virtual-key verification is an enterprise capability: the OSS proxy does
	// not wire it, so an absent callback frames NOT_CONFIGURED at dispatch
	// (never UNAVAILABLE — a declared permission that can never succeed in
	// this host is a configuration gap, not a transient outage).
	// Pristine request/response snapshots (env.original_request /
	// env.original_response), read from the request state the same
	// way summarizer does.
	// (bytes, captured). The callbacks are installed unconditionally, so
	// "returned nil" cannot mean "unavailable" — on the streaming and
	// upstream-error paths nothing is ever snapshotted, and framing that as a
	// successful empty value is the NOT_FOUND-vs-empty ambiguity current ABI removes.
	rt.OriginalRequestFunc = func(ctx context.Context) ([]byte, bool) {
		rs := reqStateFrom(ctx)
		if rs == nil {
			return nil, false
		}
		return rs.OriginalReq, rs.OriginalReqSet
	}
	rt.OriginalResponseFunc = func(ctx context.Context) ([]byte, bool) {
		rs := reqStateFrom(ctx)
		if rs == nil {
			return nil, false
		}
		return rs.OriginalResp, rs.OriginalRespSet
	}
	return rt
}

// rebuildPipelineLocked swaps in a fresh pipeline (using the current
// s.sharedCache) and returns the displaced pipeline, undrained. Caller holds rebuildMu.
func (s *Server) rebuildPipelineLocked(pcfg provider.PluginsConfig) (*plugin.PluginPipeline, error) {
	rt := s.newRuntime()
	pp, err := plugin.NewPipeline(rt, s.pipelinePluginConfig(pcfg))
	if err != nil {
		rt.Close()
		return nil, err
	}

	old := s.pluginPipeline.Swap(pp)
	if old != nil {
		return old.(*plugin.PluginPipeline), nil
	}
	return nil, nil
}

// pipelinePluginConfig is the single construction seam for initial builds and
// filesystem-triggered hot reloads. Security/format validation belongs to the
// immutable pipeline generation; omitting it on either path would let the same
// guest output be refused before a reload and accepted after one.
func (s *Server) pipelinePluginConfig(pcfg provider.PluginsConfig) plugin.PluginConfig {
	// Provider-specific candidate validation, dispatched on the ACCEPTED
	// host topology (never pipeline-global format policy): a Code Assist
	// replacement envelope smuggling canonical members is plugin-output
	// invalidity — pass rolls back to the accepted input, block produces
	// the plugin refusal. Construction-bound (immutable, race-free).
	return plugin.PluginConfig{
		Dir:             pcfg.Dir,
		Order:           pcfg.Order,
		HookOrder:       pcfg.HookOrder,
		Config:          pcfg.Config,
		Approvals:       pluginApprovals(pcfg.Approvals),
		AllowUnapproved: pcfg.AllowUnapproved,
		Strict:          true,
		HostVersion:     s.config.HostVersion,
		CandidateValidator: func(topo engine.TopologyFacts, current, replacement *pb.ChatRequest) error {
			if topo.CodeAssist {
				if err := gemini.VerifyCodeAssistEnvelopePB(replacement.ProviderExtensionsJson); err != nil {
					return err
				}
			}
			if topo.OpenAIVariant == engine.OpenAIResponses {
				if err := openai.VerifyResponsesInstructionsTopologyPB(topo.ResponsesInstructions, replacement); err != nil {
					return err
				}
				if err := openai.VerifyResponsesToolTopologyPB(current, replacement); err != nil {
					return err
				}
			}
			return nil
		},
	}
}

// reloadPluginsFromFilesystem joins the complete administrative transaction
// before capturing config, then holds rebuildMu through runtime construction and
// publication. In particular it cannot observe the gap between an admin pipeline
// swap and applyProviders, or retain a cache while ReconfigureCache retires it.
func (s *Server) reloadPluginsFromFilesystem(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	s.controlPlaneMutationMu.Lock()
	defer s.controlPlaneMutationMu.Unlock()
	s.rebuildMu.Lock()
	defer s.rebuildMu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	old, err := s.rebuildPipelineLocked(s.GetConfig().Providers.Plugins)
	if err != nil {
		return err
	}
	if old != nil {
		s.retireAsyncLocked(old.DrainAndClose)
	}
	s.pluginReloadDegraded.Store(false)
	return nil
}

// RebuildPipeline builds a fresh runtime + plugin pipeline using pcfg,
// then atomically swaps the active pipeline and drains the old one.
// If reloading fails (e.g. ordering constraint violation), returns the error
// without swapping the active pipeline.
func (s *Server) RebuildPipeline(pcfg provider.PluginsConfig) error {
	_, err := s.rebuildPipelineReportingSkips(pcfg)
	s.pluginReloadDegraded.Store(err != nil)
	return err
}

// writePluginsWithWarnings emits the saved plugin configuration plus, when
// any enabled plugin was not loaded for want of an operator approval, a
// warnings block naming each one and how to resolve it. The save itself
// succeeds: unapproved plugins are skipped, never executed, so refusing the
// whole write would strand the operator — unrelated settings could not be
// changed while any stale entry sat in plugins.order.
func writePluginsWithWarnings(w http.ResponseWriter, plugins provider.PluginsConfig, skipped []plugin.SkippedPlugin) {
	if len(skipped) == 0 {
		b, _ := json.Marshal(plugins)
		w.Write(b)
		return
	}
	type warning struct {
		Name   string `json:"name"`
		Digest string `json:"digest"`
		Reason string `json:"reason"`
		Remedy string `json:"remedy"`
	}
	payload := struct {
		provider.PluginsConfig
		Warnings []warning `json:"warnings"`
	}{PluginsConfig: plugins}
	for _, sk := range skipped {
		payload.Warnings = append(payload.Warnings, warning{
			Name:   sk.Name,
			Digest: sk.Digest,
			Reason: sk.Reason,
			Remedy: "Open " + sk.Name + " in the control plane, review its requested capabilities, and approve this digest. Until then the plugin is enabled in configuration but not running.",
		})
	}
	b, _ := json.Marshal(payload)
	w.Write(b)
}

// rebuildPipelineReportingSkips is RebuildPipeline plus the list of enabled
// plugins that were not loaded for want of a digest-bound operator approval.
// A missing approval does not fail the rebuild: the plugin's code never runs,
// and the condition is reported to the caller so the control plane can tell
// the operator what to approve. Callers that only care about success can use
// RebuildPipeline.
func (s *Server) rebuildPipelineReportingSkips(pcfg provider.PluginsConfig) ([]plugin.SkippedPlugin, error) {
	s.rebuildMu.Lock()
	defer s.rebuildMu.Unlock()

	old, err := s.rebuildPipelineLocked(pcfg)
	if err != nil {
		return nil, err
	}
	if old != nil {
		s.retireAsyncLocked(old.DrainAndClose)
	}
	var skipped []plugin.SkippedPlugin
	if pp, ok := s.pluginPipeline.Load().(*plugin.PluginPipeline); ok {
		skipped = pp.Skipped()
	}
	return skipped, nil
}

// ReconfigureCache rebuilds the shared cache store from newCache and atomically
// swaps the plugin pipeline to use the new store. The displaced pipeline and
// old store are drained and closed asynchronously after in-flight requests finish.
func (s *Server) ReconfigureCache(newCache cache.Config) error {
	s.rebuildMu.Lock()
	defer s.rebuildMu.Unlock()

	newCache.Redis.Password = s.resolveSecret(newCache.Redis.PasswordEnv, newCache.Redis.PasswordEnc)
	newStore, err := cache.New(newCache)
	if err != nil {
		return err
	}

	oldStore := s.currentCache()
	s.setCache(newStore)

	old, err := s.rebuildPipelineLocked(s.GetConfig().Providers.Plugins)
	if err != nil {
		s.setCache(oldStore)
		newStore.Close()
		return err
	}

	if old != nil {
		s.retireAsyncLocked(old.DrainAndClose)
	}
	retiring := append([]<-chan struct{}(nil), s.retirements...)
	s.retireAsyncLocked(func() {
		for _, done := range retiring {
			<-done
		}
		if oldStore != nil {
			oldStore.Close()
		}
	})

	s.configMu.Lock()
	s.config.Providers.Cache = newCache
	s.configMu.Unlock()

	return nil
}

// retireAsyncLocked registers retirement before releasing rebuildMu. Completed
// generations are pruned; a later cache replacement can wait on every remaining
// user without delaying new requests or holding the rebuild lock while draining.
func (s *Server) retireAsyncLocked(retire func()) {
	pending := s.retirements[:0]
	for _, done := range s.retirements {
		select {
		case <-done:
		default:
			pending = append(pending, done)
		}
	}
	done := make(chan struct{})
	s.retirements = append(pending, done)
	go func() {
		defer close(done)
		retire()
	}()
}

// PersistConfig saves the current in-memory provider configuration to disk.
// Atomic rename prevents a half-written read.
//
// Nothing reads the file back on its own: this comment used to describe a 5s
// modtime poller (provider.WatchConfig) re-applying the write, and that poller
// was never started by anything. Editing config.json by hand takes effect on
// the next start, not while the proxy is running.
func (s *Server) PersistConfig() error {
	path := s.configPath
	if path == "" {
		path = "config.json"
	}
	return provider.Save(path, s.GetConfig().Providers)
}

func (s *Server) setListener(ln net.Listener) {
	s.listenerMu.Lock()
	defer s.listenerMu.Unlock()
	s.listener = ln
}

func (s *Server) swapListener(ln net.Listener) net.Listener {
	s.listenerMu.Lock()
	defer s.listenerMu.Unlock()
	old := s.listener
	s.listener = ln
	return old
}

func (s *Server) currentPort() int {
	s.configMu.RLock()
	defer s.configMu.RUnlock()
	if s.config.Providers.Port > 0 {
		return s.config.Providers.Port
	}
	if p, err := strconv.Atoi(s.config.Port); err == nil {
		return p
	}
	return 8080
}

// applyMITM (re)configures the MITM ingress to match cfg with no restart:
// it tears down any running ingress, then starts a fresh one if enabled.
func (s *Server) applyMITM(cfg provider.MITMConfig) error {
	s.mitmMu.Lock()
	defer s.mitmMu.Unlock()
	if !cfg.Enabled {
		if s.mitmSrv != nil {
			_ = s.mitmSrv.Close() // stops the old CONNECT listener; frees the addr
			s.mitmSrv = nil
		}
		s.mitmCfg = provider.MITMConfig{}
		return nil
	}
	// Build (and validate) the new ingress BEFORE tearing down the old one. A
	// bad config (e.g. missing ca_dir) must not take down a running ingress —
	// otherwise a rejected settings PUT leaves the operator with no MITM at all.
	m, err := mitm.New(cfg, s.Handler())
	if err != nil {
		return err
	}
	old, oldCfg := s.mitmSrv, s.mitmCfg
	// A different address can be bound before the old listener is touched.
	if old == nil || oldCfg.Listen != cfg.Listen {
		ln, err := m.Listen()
		if err != nil {
			return err
		}
		s.mitmSrv, s.mitmCfg = m, cfg
		go serveMITM(m, ln)
		if old != nil {
			_ = old.Close()
		}
		return nil
	}

	// Reusing the same address necessarily has a short handoff gap. Validate
	// the candidate first, then close and bind. If the replacement bind fails,
	// reconstruct the previous server and restore it before returning failure.
	_ = old.Close()
	ln, err := m.Listen()
	if err != nil {
		rollback, buildErr := mitm.New(oldCfg, s.Handler())
		if buildErr != nil {
			s.mitmSrv = nil
			return errors.Join(err, fmt.Errorf("restore previous MITM config: %w", buildErr))
		}
		rollbackLn, bindErr := rollback.Listen()
		if bindErr != nil {
			s.mitmSrv = nil
			return errors.Join(err, fmt.Errorf("restore previous MITM listener: %w", bindErr))
		}
		s.mitmSrv, s.mitmCfg = rollback, oldCfg
		go serveMITM(rollback, rollbackLn)
		return err
	}
	s.mitmSrv, s.mitmCfg = m, cfg
	go serveMITM(m, ln)
	return nil
}

func serveMITM(server *mitm.Server, ln net.Listener) {
	if err := server.Serve(ln); err != nil && !errors.Is(err, net.ErrClosed) && !errors.Is(err, http.ErrServerClosed) {
		log.Printf("mitm ingress stopped: %v", err)
	}
}

// Start binds the initial listener on bindHost:<current port> and serves it in
// the background. Non-blocking; returns the bind error only.
func (s *Server) Start(bindHost string) error {
	if bindHost == "" {
		bindHost = "127.0.0.1"
	}
	s.listenerMu.Lock()
	s.bindHost = bindHost
	s.listenerMu.Unlock()
	ln, err := net.Listen("tcp", net.JoinHostPort(bindHost, strconv.Itoa(s.currentPort())))
	if err != nil {
		return err
	}
	s.setListener(ln)
	if err := s.recordListener(ln.Addr()); err != nil {
		_ = ln.Close()
		return err
	}
	if err := s.applyMITM(s.config.Providers.MITM); err != nil {
		_ = ln.Close()
		return fmt.Errorf("mitm: %w", err)
	}
	// Do not publish a ready control API before fallible startup work finishes.
	// Otherwise `torana start` can succeed immediately before this process exits.
	s.serveOnListener(ln)
	return nil
}

// serveOnListener runs httpServer.Serve(ln) in a goroutine. A listener closed
// for a port swap surfaces as a non-ErrServerClosed error here — that is
// expected and must NOT be fatal.
func (s *Server) serveOnListener(ln net.Listener) {
	go func() {
		if err := s.httpServer.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) && !errors.Is(err, net.ErrClosed) {
			log.Printf("listener %s stopped: %v", ln.Addr(), err)
		}
	}()
}

// SetPort rebinds to newPort with no restart: bind the new listener, start
// serving it, then close the old listener (drains in-flight). On bind failure
// the old listener keeps serving and an error is returned.
func (s *Server) SetPort(newPort int) error {
	s.listenerMu.Lock()
	bindHost := s.bindHost
	s.listenerMu.Unlock()

	ln, err := net.Listen("tcp", net.JoinHostPort(bindHost, strconv.Itoa(newPort)))
	if err != nil {
		return err
	}
	if err := s.recordListener(ln.Addr()); err != nil {
		_ = ln.Close()
		return err
	}
	s.serveOnListener(ln)
	old := s.swapListener(ln)
	if old != nil {
		old.Close()
	}
	// reflect the new port in config + the http.Server Addr
	s.configMu.Lock()
	s.config.Providers.Port = newPort
	s.config.Port = strconv.Itoa(newPort)
	if s.httpServer != nil {
		s.httpServer.Addr = ":" + strconv.Itoa(newPort)
	}
	s.configMu.Unlock()
	return nil
}

func (s *Server) ListenAndServe() error {
	cfg := s.GetConfig()
	log.Printf("Torana Edge → :%s  providers: %d", cfg.Port, len(cfg.Providers.Providers))
	if err := s.httpServer.ListenAndServe(); err != nil && err != http.ErrServerClosed {
		return fmt.Errorf("proxy: listen error: %w", err)
	}
	return nil
}

func (s *Server) Serve(ln net.Listener) error {
	s.setListener(ln)
	cfg := s.GetConfig()
	log.Printf("Torana Edge → %s  providers: %d", ln.Addr(), len(cfg.Providers.Providers))
	if err := s.httpServer.Serve(ln); err != nil && err != http.ErrServerClosed {
		return fmt.Errorf("proxy: serve error: %w", err)
	}
	return nil
}

func (s *Server) Shutdown(ctx context.Context) error {
	// Close only stops these background janitors; in-flight users can still
	// access their state. Stop them on every return, including deadline paths.
	defer s.rateLimiter.Close()
	defer s.mcpLimits.Close()
	defer s.conversations.Close()
	if s.pluginHTTP != nil {
		defer s.pluginHTTP.CloseIdleConnections()
	}
	if s.watchCancel != nil {
		s.watchCancel()
	}
	if s.watchDone != nil {
		select {
		case <-s.watchDone:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	// Stop background ticks before the pipeline drains below: a tick in flight
	// holds the pipeline and may be mid-way through an outbound request, and
	// letting it outlive the runtime it is calling into is how a shutdown turns
	// into a crash.
	s.ticker.Close()
	s.mitmMu.Lock()
	if s.mitmSrv != nil {
		_ = s.mitmSrv.Close()
		s.mitmSrv = nil
	}
	s.mitmMu.Unlock()
	if err := s.shutdownMCP(ctx); err != nil {
		return err
	}
	// Stop accepting new requests and let HTTP cancellation unblock streams
	// before waiting for their pinned plugin pipeline.
	if s.httpServer != nil {
		if err := s.httpServer.Shutdown(ctx); err != nil {
			return err
		}
	}
	// Retire the active generation through the same bounded wait as older
	// generations. Hijacked connections can outlive http.Server.Shutdown.
	s.rebuildMu.Lock()
	defer s.rebuildMu.Unlock()
	if pp := s.pluginPipeline.Load(); pp != nil {
		s.retireAsyncLocked(pp.(*plugin.PluginPipeline).DrainAndClose)
	}
	for _, done := range s.retirements {
		select {
		case <-done:
		case <-ctx.Done():
			// Retain the cache and audit writer for in-flight work: request
			// completion still appends audit records. A subsequent Shutdown
			// drains and closes both. The independent janitors stop via defer.
			return ctx.Err()
		}
	}
	s.swapAuditWriter(nil)
	s.cacheMu.Lock()
	if s.sharedCache != nil {
		s.sharedCache.Close()
		s.sharedCache = nil
	}
	s.cacheMu.Unlock()
	if s.pluginState != nil {
		if err := s.pluginState.Close(); err != nil {
			return fmt.Errorf("close plugin state: %w", err)
		}
	}
	return nil
}

// double slashes where appropriate (mirrors httputil.singleJoiningSlash).
func joinURLPath(base, rel string) string {
	bs := strings.TrimSuffix(base, "/")
	rs := strings.TrimPrefix(rel, "/")
	if rs == "" {
		if bs == "" {
			return "/"
		}
		return bs
	}
	return bs + "/" + rs
}

type trackingWriter struct {
	http.ResponseWriter
	bytesWritten int64
	status       int
}

func (tw *trackingWriter) WriteHeader(code int) {
	tw.status = code
	tw.ResponseWriter.WriteHeader(code)
}

func (tw *trackingWriter) Write(b []byte) (int, error) {
	if tw.status == 0 {
		tw.status = http.StatusOK // implicit 200 on first write
	}
	n, err := tw.ResponseWriter.Write(b)
	tw.bytesWritten += int64(n)
	return n, err
}

func (tw *trackingWriter) Flush() {
	if f, ok := tw.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

// Hijack preserves the optional ResponseWriter capability required by
// httputil.ReverseProxy for WebSocket and other HTTP upgrades.
func (tw *trackingWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	h, ok := tw.ResponseWriter.(http.Hijacker)
	if !ok {
		return nil, nil, errors.New("response writer does not support hijacking")
	}
	return h.Hijack()
}

func (tw *trackingWriter) Unwrap() http.ResponseWriter { return tw.ResponseWriter }

type trackingReader struct {
	io.ReadCloser
	bytesRead int64
}

func (tr *trackingReader) Read(p []byte) (n int, err error) {
	n, err = tr.ReadCloser.Read(p)
	tr.bytesRead += int64(n)
	return n, err
}

// awaitStreamDone blocks until the streaming goroutine has finished, including
// its observational hook. It is idempotent and safe on a non-streaming request.
//
// Called from BOTH the normal path and the deferred cleanup, because a client
// disconnect mid-stream unwinds through http.ErrAbortHandler and skips the
// normal path entirely — which would drop request-scoped state while the hook
// was still using it.
func (rs *reqState) awaitStreamDone() {
	if rs == nil || rs.streamDone == nil {
		return
	}
	<-rs.streamDone
}

// finalizeRequest is the exceptional-and-normal cleanup order for one request:
// wait for the streaming goroutine (if any), then drop request-scoped state.
//
// The deferred handler cleanup calls this so http.ErrAbortHandler unwind shares
// the same order as a normal return. Factored so a unit test can prove the
// wait gates cleanup without standing up a guest or network disconnect.
func (rs *reqState) finalizeRequest() {
	if rs == nil {
		return
	}
	finalizeRequestState(rs.streamDone, func() {
		if rs.Pipeline != nil {
			rs.Pipeline.EndRequest(rs.ID)
			rs.Pipeline.Release()
		}
	})
}

// finalizeRequestState waits for stream completion then runs drop.
// streamDone may be nil (non-streaming). Exported to tests in this package via
// the same symbol — do not call from handlers directly; use finalizeRequest.
func finalizeRequestState(streamDone <-chan struct{}, drop func()) {
	if streamDone != nil {
		<-streamDone
	}
	if drop != nil {
		drop()
	}
}

// streamTerminal is the shared abort signal between the pipeline goroutine
// (which detects a typed *plugin.StreamTerminalError) and the serializer
// goroutine (which closes the pipe with that error so the client copy loop
// aborts). The first trigger wins; the serializer reads Err() only after
// SerializeStream has drained the closed output channel, so the trigger
// happens-before the read via the channel close.
//
// The terminal error is NEVER written to the wire as a StreamError: Torana
// defines its own terminal semantics (a typed internal error the proxy maps
// to an abnormal abort), so the client sees a truncated/incomplete response,
// not a provider-originated error frame.
//
// Concurrency: trigger runs on the pipeline goroutine; Err() runs on the
// serializer goroutine. The mutex makes the race formally safe even though
// the pipe drain already orders them.
type streamTerminal struct {
	mu     sync.Mutex
	err    error
	cancel context.CancelFunc
}

func (t *streamTerminal) trigger(err error) {
	t.mu.Lock()
	first := false
	if t.err == nil {
		t.err = err
		first = true
	}
	cancel := t.cancel
	t.mu.Unlock()
	if first && cancel != nil {
		cancel()
	}
}

func (t *streamTerminal) Err() error {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.err
}

// abortingReader wraps the serializer pipe so that a typed terminal error
// aborts the HTTP response instead of completing it cleanly. The serializer
// goroutine closes the pipe with the terminal error; this reader converts
// that non-EOF read error into panic(http.ErrAbortHandler), which propagates
// through ReverseProxy's copy loop into net/http — the connection is closed
// WITHOUT the chunked terminator, so the client observes an incomplete body
// (unexpected EOF) rather than a cleanly ended stream.
//
// The only non-EOF error this reader can ever see is the terminal error:
// io.Pipe returns errors only from CloseWithError (EOF from Close), and the
// serializer only calls CloseWithError after enforcement terminated.
// ReverseProxy closes this reader after the copy loop ends; Close delegates
// to the pipe so the existing disconnect path is unchanged.
type abortingReader struct {
	r io.ReadCloser
}

func (a *abortingReader) Read(p []byte) (int, error) {
	n, err := a.r.Read(p)
	if err != nil && err != io.EOF {
		panic(http.ErrAbortHandler)
	}
	return n, err
}

func (a *abortingReader) Close() error { return a.r.Close() }
