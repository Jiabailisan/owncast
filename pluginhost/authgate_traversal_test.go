package pluginhost

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestDecideGateBlocksPercentEncodedTraversalFromExemptRoutes(t *testing.T) {
	settings := AuthGateSettings{}

	// Uncleaned traversal from active gate plugin namespace to another plugin
	// must NOT match exemptActiveGatePluginRoutes.
	req := httptest.NewRequest(http.MethodGet, "/plugins/gate/%2e%2e/secret-plugin/data", nil)
	req.URL.Path = "/plugins/gate/../secret-plugin/data"
	outcome, _ := decideGate(req, "gate", true, true, false, settings)
	if outcome == gateAllow {
		t.Fatalf("traversal path %q bypassed auth gate", req.URL.Path)
	}

	// Uncleaned traversal from /admin/.. into gated viewer/websocket path must
	// NOT be exempted by exemptAdminRoutes.
	req2 := httptest.NewRequest(http.MethodGet, "/admin/%2e%2e/ws", nil)
	req2.URL.Path = "/admin/../ws"
	outcome2, _ := decideGate(req2, "gate", true, true, false, settings)
	if outcome2 == gateAllow {
		t.Fatalf("admin traversal path %q bypassed auth gate", req2.URL.Path)
	}

	// Direct active gate login route remains allowed.
	req3 := httptest.NewRequest(http.MethodGet, "/plugins/gate/login", nil)
	outcome3, _ := decideGate(req3, "gate", true, true, false, settings)
	if outcome3 != gateAllow {
		t.Fatalf("legitimate gate route %q was blocked", req3.URL.Path)
	}
}
