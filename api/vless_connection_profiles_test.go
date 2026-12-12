package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"account/internal/agentproto"
	"account/internal/agentserver"
)

func TestAgentNodesAdvancedVlessProfilesAreOptInAndAccountScoped(t *testing.T) {
	const nodeAddress = "japan.example"
	reader := stubAgentStatusReader{statuses: []agentserver.StatusSnapshot{{
		Agent:     agentserver.Identity{ID: "japan", Groups: []string{"resource:free"}},
		UpdatedAt: time.Now(),
		Report: agentproto.StatusReport{
			Role: "agent-proxy", Healthy: true,
			Xray: agentproto.XrayStatus{Running: true, Region: "jp", EntryPoint: nodeAddress},
		},
	}}}
	router, user, token := newAuthenticatedSyncHarness(t, WithAgentStatusReader(reader))
	otherRouter, otherUser, otherToken := newAuthenticatedSyncHarness(t, WithAgentStatusReader(reader))
	reality := vlessConnectionProfile{
		Kind: "raw-reality-vision",
		URI: "vless://" + user.ProxyUUID +
			"@edge.example:443?security=reality&type=tcp&pbk=test&flow=xtls-rprx-vision",
	}
	xhttp := vlessConnectionProfile{
		Kind: "xhttp-encryption-vision",
		URI: "vless://" + user.ProxyUUID +
			"@edge.example:443?security=tls&type=xhttp&path=%2Fsplit&encryption=mlkem768x25519.native.0rtt.test&flow=xtls-rprx-vision",
	}
	wrongUser := vlessConnectionProfile{Kind: reality.Kind, URI: "vless://" + otherUser.ProxyUUID +
		"@edge.example:443?security=reality&type=tcp&pbk=other&flow=xtls-rprx-vision"}
	file := filepath.Join(t.TempDir(), "profiles.json")
	payload, err := json.Marshal(map[string]any{"nodes": map[string][]vlessConnectionProfile{
		nodeAddress:      {wrongUser, reality, reality, xhttp},
		"closed.example": {reality},
	}})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, payload, 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("XRAY_CONNECTION_PROFILES_FILE", file)

	request := func(handler http.Handler, session, query string) VlessNode {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, "/api/agent-server/v1/nodes"+query, nil)
		req.Header.Set("Authorization", "Bearer "+session)
		recorder := httptest.NewRecorder()
		handler.ServeHTTP(recorder, req)
		var nodes []VlessNode
		if recorder.Code != http.StatusOK || json.Unmarshal(recorder.Body.Bytes(), &nodes) != nil || len(nodes) != 1 {
			t.Fatalf("expected one visible node, received status %d and %d nodes", recorder.Code, len(nodes))
		}
		return nodes[0]
	}
	legacy := request(router, token, "")
	advanced := request(router, token, "?connection_profiles=1")
	if legacy.URISchemeXHTTP == "" || legacy.URISchemeXHTTP != advanced.URISchemeXHTTP ||
		legacy.Path != "/split" || len(legacy.ConnectionProfiles) != 0 {
		t.Fatal("opt-in changed the existing XHTTP profile")
	}
	if len(advanced.ConnectionProfiles) != 2 || advanced.ConnectionProfiles[0] != reality ||
		advanced.ConnectionProfiles[1] != xhttp {
		t.Fatal("expected exactly the account's two eligible profiles")
	}
	other := request(otherRouter, otherToken, "?connection_profiles=1")
	if len(other.ConnectionProfiles) != 1 || other.ConnectionProfiles[0] != wrongUser {
		t.Fatal("advanced profiles crossed account boundaries")
	}
	if err := os.Remove(file); err != nil {
		t.Fatal(err)
	}
	if withdrawn := request(router, token, "?connection_profiles=1"); len(withdrawn.ConnectionProfiles) != 0 ||
		withdrawn.URISchemeXHTTP != legacy.URISchemeXHTTP {
		t.Fatal("withdrawing the advanced profiles must retain the legacy profile")
	}
}
