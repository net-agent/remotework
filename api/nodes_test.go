package api

import (
	"encoding/json"
	"sync"
	"testing"
	"time"
)

// nodeBackend 记录 ObserveNodes 调用并返回可控快照
type nodeBackend struct {
	fakeBackend
	mu           sync.Mutex
	observeCalls []bool
	snap         NodeSnapshotDTO
}

func (b *nodeBackend) GetNodeSnapshot() NodeSnapshotDTO {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.snap
}

func (b *nodeBackend) ObserveNodes(observe bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.observeCalls = append(b.observeCalls, observe)
}

func (b *nodeBackend) observeSeq() []bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	out := make([]bool, len(b.observeCalls))
	copy(out, b.observeCalls)
	return out
}

func (b *nodeBackend) waitObserve(t *testing.T, want bool) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		calls := b.observeSeq()
		if len(calls) > 0 && calls[len(calls)-1] == want {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("timeout waiting ObserveNodes(%v), calls=%v", want, b.observeSeq())
}

func testNodeSnapshot() NodeSnapshotDTO {
	return NodeSnapshotDTO{
		Observing: true,
		Nodes: []NodeDTO{{
			Network: "office", Domain: "db", State: NodeStateOnline,
			IP: 7, MAC: "aa:bb:cc:dd:ee:ff", LastChangedAtMs: 1708243200123,
		}},
		Dependencies: []DependencyDTO{{
			TunnelID: "tid-1", TunnelName: "access-db", Network: "office",
			Domain: "db", Port: 3306, Kind: DependencyKindRemote, Source: DependencySourceConfig,
		}},
	}
}

func TestStatusAndHubSnapshotCarryFeatures(t *testing.T) {
	b := &nodeBackend{snap: testNodeSnapshot()}
	s := startTestServerWith(t, b, Config{Meta: testMeta})
	base := "http://" + s.Addr()

	resp := doRequest(t, "GET", base+"/api/v1/status", "", nil)
	env := decodeEnvelope(t, resp)
	var status struct {
		Protocol int      `json:"protocol"`
		Features []string `json:"features"`
	}
	if err := json.Unmarshal(env.Data, &status); err != nil {
		t.Fatalf("unmarshal status: %v", err)
	}
	if status.Protocol != testMeta.Protocol {
		t.Fatalf("protocol must stay unchanged, got %d", status.Protocol)
	}
	if len(status.Features) != 1 || status.Features[0] != FeatureNodePresence {
		t.Fatalf("status features = %v, want [%s]", status.Features, FeatureNodePresence)
	}

	conn := dialTestWS(t, s)
	conn.WriteJSON(map[string]interface{}{"action": "subscribe", "topics": []string{"hub"}})
	evt := readWSMessage(t, conn)
	if evt.Type != "hub.snapshot" {
		t.Fatalf("want hub.snapshot, got %q", evt.Type)
	}
	data := evt.Data.(map[string]interface{})
	features, ok := data["features"].([]interface{})
	if !ok || len(features) != 1 || features[0] != FeatureNodePresence {
		t.Fatalf("hub.snapshot features = %v", data["features"])
	}
}

func TestNodesEndpointReturnsSnapshotWithoutObserving(t *testing.T) {
	b := &nodeBackend{snap: testNodeSnapshot()}
	s := startTestServerWith(t, b, Config{Meta: testMeta})

	resp := doRequest(t, "GET", "http://"+s.Addr()+"/api/v1/nodes", "", nil)
	env := decodeEnvelope(t, resp)
	if env.ErrCode != 0 {
		t.Fatalf("GET /nodes failed: %d %s", env.ErrCode, env.ErrMsg)
	}
	var snap NodeSnapshotDTO
	if err := json.Unmarshal(env.Data, &snap); err != nil {
		t.Fatalf("unmarshal nodes: %v", err)
	}
	if !snap.Observing || len(snap.Nodes) != 1 || snap.Nodes[0].Domain != "db" ||
		len(snap.Dependencies) != 1 || snap.Dependencies[0].Kind != DependencyKindRemote {
		t.Fatalf("unexpected snapshot: %+v", snap)
	}
	// REST 查询不得激活观测
	if calls := b.observeSeq(); len(calls) != 0 {
		t.Fatalf("GET /nodes must not activate observing, calls=%v", calls)
	}

	// 空快照的数组字段必须序列化为 []，不是 null
	b2 := &nodeBackend{}
	s2 := startTestServerWith(t, b2, Config{Meta: testMeta})
	resp = doRequest(t, "GET", "http://"+s2.Addr()+"/api/v1/nodes", "", nil)
	env = decodeEnvelope(t, resp)
	raw := string(env.Data)
	if raw != `{"observing":false,"nodes":[],"dependencies":[]}` {
		t.Fatalf("empty snapshot shape = %s", raw)
	}
}

func TestNodeTopicSubscriptionLifecycle(t *testing.T) {
	b := &nodeBackend{snap: testNodeSnapshot()}
	s := startTestServerWith(t, b, Config{Meta: testMeta})

	conn := dialTestWS(t, s)
	if calls := b.observeSeq(); len(calls) != 0 {
		t.Fatalf("connect must not activate observing, calls=%v", calls)
	}

	// 首次订阅 node：激活观测 + 回发 node.snapshot（与其它主题快照顺序无关）
	if err := conn.WriteJSON(map[string]interface{}{
		"action": "subscribe",
		"topics": []string{"hub", "node"},
	}); err != nil {
		t.Fatalf("write subscribe: %v", err)
	}
	got := map[string]bool{}
	for i := 0; i < 2; i++ {
		evt := readWSMessage(t, conn)
		got[evt.Type] = true
	}
	if !got["hub.snapshot"] || !got["node.snapshot"] {
		t.Fatalf("subscribe should send both snapshots, got %v", got)
	}
	b.waitObserve(t, true)

	// 退订 node（重发 subscribe 不含 node）：观测停止
	conn.WriteJSON(map[string]interface{}{"action": "subscribe", "topics": []string{"hub"}})
	b.waitObserve(t, false)

	// 重新订阅 -> 再次激活；连接断开 -> 最后一个订阅者消失 -> 停止
	conn.WriteJSON(map[string]interface{}{"action": "subscribe", "topics": []string{"node"}})
	readWSMessage(t, conn) // node.snapshot
	b.waitObserve(t, true)
	conn.Close()
	b.waitObserve(t, false)
}

func TestNodeTopicResyncAndEventsFilterDoNotObserve(t *testing.T) {
	b := &nodeBackend{snap: testNodeSnapshot()}
	s := startTestServerWith(t, b, Config{Meta: testMeta})

	conn := dialTestWS(t, s)
	// resync 不改变订阅集、不激活观测，但会返回快照
	conn.WriteJSON(map[string]interface{}{"action": "resync", "topics": []string{"node"}})
	evt := readWSMessage(t, conn)
	if evt.Type != EventNodeSnapshot {
		t.Fatalf("want node.snapshot, got %q", evt.Type)
	}
	if calls := b.observeSeq(); len(calls) != 0 {
		t.Fatalf("resync must not activate observing, calls=%v", calls)
	}

	// v1 events 订阅（即使只订阅 node.presence）不激活观测
	conn.WriteJSON(map[string]interface{}{"action": "subscribe", "events": []string{EventNodePresence}})
	time.Sleep(50 * time.Millisecond)
	if calls := b.observeSeq(); len(calls) != 0 {
		t.Fatalf("events-only subscribe must not activate observing, calls=%v", calls)
	}
}

func TestNodeTopicMultipleClientsCountOnce(t *testing.T) {
	b := &nodeBackend{snap: testNodeSnapshot()}
	s := startTestServerWith(t, b, Config{Meta: testMeta})

	c1 := dialTestWS(t, s)
	c2 := dialTestWS(t, s)
	c1.WriteJSON(map[string]interface{}{"action": "subscribe", "topics": []string{"node"}})
	readWSMessage(t, c1)
	b.waitObserve(t, true)

	c2.WriteJSON(map[string]interface{}{"action": "subscribe", "topics": []string{"node"}})
	readWSMessage(t, c2)
	time.Sleep(50 * time.Millisecond)
	if calls := b.observeSeq(); len(calls) != 1 {
		t.Fatalf("second subscriber must not re-activate, calls=%v", calls)
	}

	// 仍有 c2 订阅：c1 断开不得停止观测
	c1.Close()
	time.Sleep(100 * time.Millisecond)
	if calls := b.observeSeq(); len(calls) != 1 {
		t.Fatalf("observing stopped while another subscriber remains: %v", calls)
	}

	// 最后一个订阅者断开 -> 停止
	c2.Close()
	b.waitObserve(t, false)
}
