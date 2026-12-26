package proxy

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/torana-edge/torana-edge/internal/provider"
)

func TestOperatorStatsIncludeStateUsageOnly(t *testing.T) {
	srv, err := New(Config{Providers: provider.DefaultConfig(), ConfigPath: filepath.Join(t.TempDir(), "config.json")})
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Shutdown(t.Context())
	if err := srv.pluginState.Set("test-guard", "private-key", "private-value"); err != nil {
		t.Fatal(err)
	}
	if err := srv.pluginState.Set("@torana/suggestions", "host-key", "host-value"); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"/stats", "/_torana/api/v1/stats"} {
		req := localControlPlaneRequest(http.MethodGet, path, nil)
		req.RemoteAddr = "127.0.0.1:12345"
		out := httptest.NewRecorder()
		srv.Handler().ServeHTTP(out, req)
		var stats map[string]any
		if out.Code != http.StatusOK || json.Unmarshal(out.Body.Bytes(), &stats) != nil {
			t.Fatalf("%s status %d: %s", path, out.Code, out.Body)
		}
		usage, ok := stats["plugin_state"].(map[string]any)
		if !ok || stats["total_requests"] == nil || usage["total_bytes"] != float64(srv.pluginState.TotalBytes()) ||
			usage["plugin_with_most_keys"] != "test-guard" || usage["highest_key_count"] != float64(1) {
			t.Fatalf("%s unexpected stats: %v", path, stats)
		}
		for _, private := range []string{"private-key", "private-value", "@torana/", "host-key", "host-value", "plugin-state.db"} {
			if strings.Contains(out.Body.String(), private) {
				t.Fatalf("%s exposed %q", path, private)
			}
		}
	}
	modelStats, failure, err := srv.executeNamespaceOperation(t.Context(), operationCall{Operation: namespaceOperation{Source: "core", ID: "stats.get"}})
	if err != nil || failure != nil {
		t.Fatalf("model stats: %v %v", failure, err)
	}
	raw, err := json.Marshal(modelStats)
	if err != nil || strings.Contains(string(raw), "plugin_state") || strings.Contains(string(raw), "test-guard") {
		t.Fatalf("unexpected model stats: %s %v", raw, err)
	}
}
