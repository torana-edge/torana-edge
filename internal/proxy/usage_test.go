package proxy

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/torana-edge/torana-edge/internal/metrics"
	"github.com/torana-edge/torana-edge/internal/provider"
)

func writeRawResponseWithoutContentType(t *testing.T, w http.ResponseWriter, body string) {
	t.Helper()
	hj, ok := w.(http.Hijacker)
	if !ok {
		t.Fatal("response writer cannot hijack")
	}
	conn, rw, err := hj.Hijack()
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	_, _ = rw.WriteString("HTTP/1.1 200 OK\r\nContent-Length: " + strconv.Itoa(len(body)) + "\r\nConnection: close\r\n\r\n" + body)
	_ = rw.Flush()
}

// startUsageProxy boots a proxy against the given upstream and returns its
// base URL plus a shutdown func.
func startUsageProxy(t *testing.T, upstreamURL string) string {
	t.Helper()
	srv, err := New(Config{Port: "0", Providers: testProviderConfig(upstreamURL, "test", "openai")})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	go srv.Serve(ln)
	t.Cleanup(func() { srv.Shutdown(context.Background()); ln.Close() })
	return "http://" + ln.Addr().String()
}

// statsSnapshot fetches /stats and returns the decoded counters.
func statsSnapshot(t *testing.T, proxyURL string) map[string]any {
	t.Helper()
	resp, err := http.Get(proxyURL + "/stats")
	if err != nil {
		t.Fatalf("GET /stats: %v", err)
	}
	defer resp.Body.Close()
	var m map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&m); err != nil {
		t.Fatalf("decode /stats: %v", err)
	}
	return m
}

func TestMixedProviderPromptStats(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v1/chat/completions":
			io.WriteString(w, `{"model":"sample","choices":[],"usage":{"prompt_tokens":100,"prompt_tokens_details":{"cached_tokens":64}}}`)
		case "/v1/messages":
			io.WriteString(w, `{"model":"sample","content":[],"usage":{"input_tokens":36,"cache_read_input_tokens":64}}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer upstream.Close()
	cfg := testProviderConfig(upstream.URL, "oa", "openai")
	cfg.Providers["an"] = provider.Provider{URL: upstream.URL, Format: "anthropic"}
	srv, err := New(Config{Providers: cfg})
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Shutdown(context.Background())
	proxy := httptest.NewServer(srv.Handler())
	defer proxy.Close()

	for _, route := range []string{"oa/v1/chat/completions", "an/v1/messages", "oa/v1/chat/completions", "an/v1/messages", "oa/v1/chat/completions"} {
		resp, err := http.Post(proxy.URL+"/provider/"+route, "application/json",
			strings.NewReader(`{"model":"sample","max_tokens":10,"messages":[{"role":"user","content":"test"}]}`))
		if err != nil {
			t.Fatal(err)
		}
		body, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		if err != nil || resp.StatusCode != http.StatusOK {
			t.Fatalf("%s: status=%d body=%s err=%v", route, resp.StatusCode, body, err)
		}
	}
	stats := statsSnapshot(t, proxy.URL+"/_torana/api/v1")
	if stats["total_tokens_in"] != float64(372) || stats["total_cache_read_tokens"] != float64(320) {
		t.Fatalf("provider-native counts changed: %v", stats)
	}
	var feedInput int64
	for _, event := range srv.feed.Snapshot() {
		feedInput += event.TokensIn
	}
	if feedInput != 500 || stats["total_prompt_tokens"] != float64(feedInput) || stats["prompt_cache_read_fraction"] != 0.64 {
		t.Fatalf("expected 500 total prompt tokens and 64%% cache reads: feed=%d stats=%v", feedInput, stats)
	}
}

const openaiUsageSSE = "data: {\"id\":\"x\",\"object\":\"chat.completion.chunk\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"hi\"}}]}\n\n" +
	"data: {\"id\":\"x\",\"object\":\"chat.completion.chunk\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n" +
	"data: {\"id\":\"x\",\"object\":\"chat.completion.chunk\",\"choices\":[],\"usage\":{\"prompt_tokens\":10,\"completion_tokens\":5,\"total_tokens\":15}}\n\n" +
	"data: [DONE]\n\n"

// TestStreamUsageInjectedAndSuppressed: when an openai client streams WITHOUT
// asking for usage, the proxy opts in upstream (stream_options.include_usage),
// meters the tokens, and strips the usage frame from the client's stream — the
// client receives exactly the stream shape it asked for.
func TestStreamUsageInjectedAndSuppressed(t *testing.T) {
	var mu sync.Mutex
	var upstreamBody string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		upstreamBody = string(b)
		mu.Unlock()
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		io.WriteString(w, openaiUsageSSE)
	}))
	defer upstream.Close()

	proxyURL := startUsageProxy(t, upstream.URL)
	client := &http.Client{Timeout: 5 * time.Second}
	resp, err := client.Post(proxyURL+"/provider/test/v1/chat/completions", "application/json",
		strings.NewReader(`{"model":"gpt-x","stream":true,"messages":[{"role":"user","content":"hello"}]}`))
	if err != nil {
		t.Fatalf("POST: %v", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)

	mu.Lock()
	ub := upstreamBody
	mu.Unlock()
	if !strings.Contains(ub, `"stream_options"`) || !strings.Contains(ub, `"include_usage":true`) {
		t.Errorf("proxy should inject stream_options.include_usage upstream, sent: %s", ub)
	}
	if strings.Contains(string(body), "prompt_tokens") {
		t.Errorf("injected usage frame must be suppressed from the client stream:\n%s", body)
	}
	if !strings.Contains(string(body), "data: [DONE]") {
		t.Errorf("client stream missing [DONE]:\n%s", body)
	}
	if !strings.Contains(string(body), "hi") {
		t.Errorf("client stream missing content:\n%s", body)
	}

	stats := statsSnapshot(t, proxyURL)
	if stats["total_tokens_in"].(float64) != 10 || stats["total_tokens_out"].(float64) != 5 {
		t.Errorf("tokens not metered: in=%v out=%v", stats["total_tokens_in"], stats["total_tokens_out"])
	}
}

// TestStreamUsagePassThroughWhenClientAsks: a client that opted into usage
// itself keeps receiving the usage frame, and the proxy doesn't double-inject.
func TestStreamUsagePassThroughWhenClientAsks(t *testing.T) {
	var mu sync.Mutex
	var upstreamBody string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		upstreamBody = string(b)
		mu.Unlock()
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		io.WriteString(w, openaiUsageSSE)
	}))
	defer upstream.Close()

	proxyURL := startUsageProxy(t, upstream.URL)
	client := &http.Client{Timeout: 5 * time.Second}
	resp, err := client.Post(proxyURL+"/provider/test/v1/chat/completions", "application/json",
		strings.NewReader(`{"model":"gpt-x","stream":true,"stream_options":{"include_usage":true},"messages":[{"role":"user","content":"hello"}]}`))
	if err != nil {
		t.Fatalf("POST: %v", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)

	mu.Lock()
	ub := upstreamBody
	mu.Unlock()
	if strings.Count(ub, "include_usage") != 1 {
		t.Errorf("client's own stream_options should pass through un-duplicated: %s", ub)
	}
	if !strings.Contains(string(body), `"prompt_tokens":10`) {
		t.Errorf("client asked for usage — the frame must reach it:\n%s", body)
	}

	stats := statsSnapshot(t, proxyURL)
	if stats["total_tokens_in"].(float64) != 10 || stats["total_tokens_out"].(float64) != 5 {
		t.Errorf("tokens not metered: in=%v out=%v", stats["total_tokens_in"], stats["total_tokens_out"])
	}
}

// TestJSONResponseUsageRecorded: non-streaming responses have their usage
// object read (body untouched) and metered into /stats.
func TestJSONResponseUsageRecorded(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		io.WriteString(w, `{"id":"x","model":"gpt-x","choices":[{"message":{"role":"assistant","content":"hi"}}],"usage":{"prompt_tokens":7,"completion_tokens":3,"total_tokens":10}}`)
	}))
	defer upstream.Close()

	proxyURL := startUsageProxy(t, upstream.URL)
	client := &http.Client{Timeout: 5 * time.Second}
	resp, err := client.Post(proxyURL+"/provider/test/v1/chat/completions", "application/json",
		strings.NewReader(`{"model":"gpt-x","messages":[{"role":"user","content":"hello"}]}`))
	if err != nil {
		t.Fatalf("POST: %v", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if !strings.Contains(string(body), `"prompt_tokens":7`) {
		t.Errorf("usage object must survive in the response body:\n%s", body)
	}

	stats := statsSnapshot(t, proxyURL)
	if stats["total_tokens_in"].(float64) != 7 || stats["total_tokens_out"].(float64) != 3 {
		t.Errorf("tokens not metered: in=%v out=%v", stats["total_tokens_in"], stats["total_tokens_out"])
	}
}

func TestRecognisedResponsesRequestMetersJSONWithoutContentType(t *testing.T) {
	responseBody := `{"id":"x","object":"response","model":"gpt-x","status":"completed","output":[{"id":"m","type":"message","status":"completed","role":"assistant","content":[{"type":"output_text","text":"hi","annotations":[]}]}],"usage":{"input_tokens":7,"output_tokens":3,"total_tokens":10}}`
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		writeRawResponseWithoutContentType(t, w, responseBody)
	}))
	defer upstream.Close()

	proxyURL := startUsageProxy(t, upstream.URL)
	resp, err := http.Post(proxyURL+"/provider/test/v1/responses", "application/json",
		strings.NewReader(`{"model":"gpt-x","input":"hello"}`))
	if err != nil {
		t.Fatalf("POST: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if !bytes.Equal(body, []byte(responseBody)) {
		t.Fatalf("response changed: %s", body)
	}
	stats := statsSnapshot(t, proxyURL)
	if stats["total_tokens_in"].(float64) != 7 || stats["total_tokens_out"].(float64) != 3 {
		t.Fatalf("tokens not metered: in=%v out=%v", stats["total_tokens_in"], stats["total_tokens_out"])
	}
}

func TestRecognisedStreamWithoutContentTypeGetsSSERepresentationAndHooks(t *testing.T) {
	requireWASM(t, "../../examples/plugins/test-observer/plugin.wasm")
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		writeRawResponseWithoutContentType(t, w, openaiUsageSSE)
	}))
	defer upstream.Close()

	cfg := testProviderConfig(upstream.URL, "test", "openai")
	cfg.Plugins = provider.PluginsConfig{
		Dir: "../../examples/plugins", Order: []string{"test-observer"}, AllowUnapproved: true,
	}
	srv, err := New(Config{Providers: cfg})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	proxy := httptest.NewServer(srv.Handler())
	t.Cleanup(func() {
		proxy.Close()
		_ = srv.Shutdown(context.Background())
	})

	client := &http.Client{Timeout: 5 * time.Second}
	resp, err := client.Post(proxy.URL+"/provider/test/v1/chat/completions", "application/json",
		strings.NewReader(`{"model":"gpt-x","stream":true,"stream_options":{"include_usage":true},"messages":[{"role":"user","content":"hello"}]}`))
	if err != nil {
		t.Fatalf("POST: %v", err)
	}
	body, readErr := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if readErr != nil {
		t.Fatalf("read stream: %v", readErr)
	}
	if got := resp.Header.Get("Content-Type"); got != "text/event-stream" {
		t.Fatalf("Content-Type = %q, want text/event-stream", got)
	}
	if got := resp.Header.Get("Content-Length"); got != "" || resp.ContentLength != -1 {
		t.Fatalf("stale response length: header=%q ContentLength=%d", got, resp.ContentLength)
	}
	if !strings.Contains(string(body), "hi") || !strings.Contains(string(body), `"prompt_tokens":10`) ||
		!strings.Contains(string(body), "data: [DONE]") {
		t.Fatalf("stream was incomplete: %s", body)
	}
	stats := statsSnapshot(t, proxy.URL)
	if stats["total_tokens_in"].(float64) != 10 || stats["total_tokens_out"].(float64) != 5 {
		t.Fatalf("tokens not metered: in=%v out=%v", stats["total_tokens_in"], stats["total_tokens_out"])
	}
	v, ok, cacheErr := srv.sharedCache.Get(context.Background(), observerCacheKey("observed_error_status"))
	if cacheErr != nil || !ok || v != "200" {
		t.Fatalf("stream completion hook not observed: value=%q ok=%v err=%v", v, ok, cacheErr)
	}
}

func TestUpstreamResetDoesNotLookLikeCleanStreamingSuccess(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hj := w.(http.Hijacker)
		conn, rw, err := hj.Hijack()
		if err != nil {
			t.Error(err)
			return
		}
		defer conn.Close()
		_, _ = rw.WriteString("HTTP/1.1 200 OK\r\nContent-Type: text/event-stream\r\nContent-Length: 10000\r\n\r\n" +
			`data: {"choices":[{"index":0,"delta":{"content":"partial"}}]}` + "\n\n")
		_ = rw.Flush()
	}))
	defer upstream.Close()

	srv, err := New(Config{Providers: testProviderConfig(upstream.URL, "test", "openai")})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	proxy := httptest.NewServer(srv.Handler())
	t.Cleanup(func() {
		proxy.Close()
		_ = srv.Shutdown(context.Background())
	})
	feedEvents, unsubscribe := srv.feed.Subscribe()
	defer unsubscribe()
	client := &http.Client{Timeout: 5 * time.Second}
	resp, err := client.Post(proxy.URL+"/provider/test/v1/chat/completions", "application/json",
		strings.NewReader(`{"model":"gpt-x","stream":true,"messages":[{"role":"user","content":"hello"}]}`))
	if err != nil {
		t.Fatalf("POST: %v", err)
	}
	body, readErr := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if readErr == nil {
		t.Fatalf("reset stream ended cleanly: %s", body)
	}
	if strings.Contains(string(body), "data: [DONE]") {
		t.Fatalf("reset stream emitted a clean terminal marker: %s", body)
	}
	var event metrics.RequestEvent
	select {
	case event = <-feedEvents:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for reset stream feed event")
	}
	if event.ErrorCode != "stream_serialization_error" {
		t.Fatalf("feed did not preserve stream failure: %+v", event)
	}
	if event.Status != http.StatusOK {
		t.Fatalf("upstream status = %d, want factual 200 headers", event.Status)
	}
}
