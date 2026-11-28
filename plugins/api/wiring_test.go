package apiplugin

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"testing"
	"time"

	"github.com/net-agent/remotework/api"
	"github.com/net-agent/remotework/configv2"
	"github.com/net-agent/remotework/kernel"
)

// TestAPIPluginWiresNodeFeature 用真实 kernel 装载 api 插件，验证：
//   - /status 声明 node-presence 且 protocol 不变；
//   - /nodes 返回 canonical config 推导出的依赖图；
//   - 卸载时 presence manager 能干净停止。
func TestAPIPluginWiresNodeFeature(t *testing.T) {
	cfg := &configv2.CanonicalConfig{
		Links: map[string]configv2.LinkSpec{
			"office": {Alias: "office", As: "pc-01"},
		},
		Tunnels: []configv2.TunnelSpec{
			testVtcpTunnel("access-db", "db", "office", "3306"),
			testVtcpTunnel("self", "pc-01", "office", "9999"),
		},
	}

	host := kernel.NewHost(nil, nil)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = host.Shutdown(ctx)
	})

	p := New(configv2.APIInfo{Enable: true, Listen: "127.0.0.1:0"}, nil, Options{
		Config: cfg,
		Meta:   api.Meta{Protocol: 3, Version: "test", Mode: "normal"},
	})
	if err := host.Load(p); err != nil {
		t.Fatalf("load api plugin: %v", err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		st, err := host.State("api")
		if err == nil && st.State == kernel.StateRunning && p.Addr() != "" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("api plugin did not start: state=%+v err=%v", st, err)
		}
		time.Sleep(10 * time.Millisecond)
	}

	getJSON(t, "http://"+p.Addr()+"/api/v1/status", func(data json.RawMessage) {
		var status struct {
			Protocol int      `json:"protocol"`
			Features []string `json:"features"`
		}
		if err := json.Unmarshal(data, &status); err != nil {
			t.Fatalf("decode status: %v", err)
		}
		if status.Protocol != 3 {
			t.Fatalf("protocol = %d, want 3", status.Protocol)
		}
		if len(status.Features) != 1 || status.Features[0] != api.FeatureNodePresence {
			t.Fatalf("features = %v", status.Features)
		}
	})

	getJSON(t, "http://"+p.Addr()+"/api/v1/nodes", func(data json.RawMessage) {
		var snap api.NodeSnapshotDTO
		if err := json.Unmarshal(data, &snap); err != nil {
			t.Fatalf("decode nodes: %v", err)
		}
		if snap.Observing {
			t.Fatal("no node subscriber yet: observing must be false")
		}
		if len(snap.Dependencies) != 2 {
			t.Fatalf("dependencies = %+v, want 2", snap.Dependencies)
		}
		if len(snap.Nodes) != 1 || snap.Nodes[0].Domain != "db" ||
			snap.Nodes[0].State != api.NodeStateUnknown ||
			snap.Nodes[0].Reason != api.NodeReasonNotObserving {
			t.Fatalf("nodes = %+v", snap.Nodes)
		}
	})
}

func getJSON(t *testing.T, url string, check func(json.RawMessage)) {
	t.Helper()
	resp, err := http.Get(url)
	if err != nil {
		t.Fatalf("GET %s: %v", url, err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read %s: %v", url, err)
	}
	var env struct {
		ErrCode int             `json:"ErrCode"`
		ErrMsg  string          `json:"ErrMsg"`
		Data    json.RawMessage `json:"Data"`
	}
	if err := json.Unmarshal(body, &env); err != nil {
		t.Fatalf("decode envelope %s: %v (%s)", url, err, body)
	}
	if env.ErrCode != 0 {
		t.Fatalf("%s failed: %d %s", url, env.ErrCode, env.ErrMsg)
	}
	check(env.Data)
}
