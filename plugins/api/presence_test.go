package apiplugin

import (
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/net-agent/remotework/api"
	"github.com/net-agent/remotework/configv2"
	"github.com/net-agent/remotework/vnet"
)

//
// fakes
//

type fakePresenceNetwork struct {
	mu          sync.Mutex
	states      map[string]vnet.NodePresence // 目标状态（Watch 返回什么）
	view        map[string]vnet.NodePresence // 已订阅/已推送的本地视图（GetPresence）
	watchCalls  [][]string
	unwatchCall [][]string
	handler     func(vnet.NodePresence)
	watchErr    error
	failFirst   int
	omit        map[string]bool
	block       chan struct{}
	started     chan struct{}
	startOnce   sync.Once
}

func newFakePresence(states map[string]vnet.NodePresence) *fakePresenceNetwork {
	if states == nil {
		states = make(map[string]vnet.NodePresence)
	}
	return &fakePresenceNetwork{states: states, view: make(map[string]vnet.NodePresence), started: make(chan struct{})}
}

func (f *fakePresenceNetwork) WatchPresence(timeout time.Duration, domains ...string) ([]vnet.NodePresence, error) {
	f.mu.Lock()
	block := f.block
	f.mu.Unlock()
	if block != nil {
		f.startOnce.Do(func() { close(f.started) })
		<-block
	}

	f.mu.Lock()
	defer f.mu.Unlock()
	f.watchCalls = append(f.watchCalls, append([]string(nil), domains...))
	if f.failFirst > 0 {
		f.failFirst--
		f.watchErr = nil
		return nil, errors.New("watch subscribe timeout")
	}
	if f.watchErr != nil {
		return nil, f.watchErr
	}
	out := make([]vnet.NodePresence, 0, len(domains))
	for _, d := range domains {
		if f.omit != nil && f.omit[d] {
			continue
		}
		st, ok := f.states[d]
		if !ok {
			st = vnet.NodePresence{Domain: d, Online: false}
		}
		// 模拟 flex PresenceView.applySnapshot：同连接内按 version 单调应用，
		// 晚到的旧快照不得覆盖已应用的新事件。
		if cur, exists := f.view[d]; !exists || st.Version >= cur.Version {
			f.view[d] = st
		}
		out = append(out, st)
	}
	return out, nil
}

func (f *fakePresenceNetwork) UnwatchPresence(timeout time.Duration, domains ...string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.unwatchCall = append(f.unwatchCall, append([]string(nil), domains...))
	return nil
}

func (f *fakePresenceNetwork) SetPresenceHandler(fn func(vnet.NodePresence)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.handler = fn
}

func (f *fakePresenceNetwork) GetPresence(domain string) (vnet.NodePresence, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	st, ok := f.view[domain]
	return st, ok
}

func (f *fakePresenceNetwork) ListPresence() []vnet.NodePresence {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]vnet.NodePresence, 0, len(f.view))
	for _, st := range f.view {
		out = append(out, st)
	}
	return out
}

func (f *fakePresenceNetwork) emit(st vnet.NodePresence) {
	f.mu.Lock()
	f.states[st.Domain] = st
	f.view[st.Domain] = st
	fn := f.handler
	f.mu.Unlock()
	if fn != nil {
		fn(st)
	}
}

func (f *fakePresenceNetwork) setState(st vnet.NodePresence) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.states == nil {
		f.states = make(map[string]vnet.NodePresence)
	}
	f.states[st.Domain] = st
}

func (f *fakePresenceNetwork) calls() [][]string {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([][]string, len(f.watchCalls))
	copy(out, f.watchCalls)
	return out
}

func (f *fakePresenceNetwork) unwatchCalls() [][]string {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([][]string, len(f.unwatchCall))
	copy(out, f.unwatchCall)
	return out
}

type fakeLinkStates struct {
	mu     sync.Mutex
	states map[string]string
}

func newFakeLinkStates(states map[string]string) *fakeLinkStates {
	return &fakeLinkStates{states: states}
}

func (f *fakeLinkStates) get(network string) (string, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	st, ok := f.states[network]
	return st, ok
}

func (f *fakeLinkStates) set(network, state string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.states[network] = state
}

type capturedEvent struct {
	Type string
	Data interface{}
}

type eventSink struct {
	mu     sync.Mutex
	events []capturedEvent
}

func (s *eventSink) broadcast(eventType string, data interface{}) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.events = append(s.events, capturedEvent{Type: eventType, Data: data})
}

func (s *eventSink) snapshotEvents() []api.NodeSnapshotDTO {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []api.NodeSnapshotDTO
	for _, evt := range s.events {
		if evt.Type == api.EventNodeSnapshot {
			out = append(out, evt.Data.(api.NodeSnapshotDTO))
		}
	}
	return out
}

func (s *eventSink) eventTypes() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]string, 0, len(s.events))
	for _, evt := range s.events {
		out = append(out, evt.Type)
	}
	return out
}

func (s *eventSink) presenceEvents() []api.NodeDTO {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []api.NodeDTO
	for _, evt := range s.events {
		if evt.Type != api.EventNodePresence {
			continue
		}
		data := evt.Data.(map[string]interface{})
		out = append(out, data["nodes"].([]api.NodeDTO)...)
	}
	return out
}

//
// helpers
//

func testVtcpTunnel(name, vhost, alias, port string) configv2.TunnelSpec {
	return configv2.TunnelSpec{
		ID:     "id-" + name,
		Name:   name,
		Listen: configv2.EndpointSpec{Kind: configv2.EndpointNet, Scheme: "tcp", Host: "127.0.0.1", Port: "10000"},
		Target: configv2.EndpointSpec{
			Kind: configv2.EndpointVNet, Scheme: "vtcp", Host: vhost + "." + alias,
			VHostname: vhost, Alias: alias, Port: port,
			RawURL: "vtcp://" + vhost + "." + alias + ":" + port + "?authcode=x",
		},
	}
}

func testNodeConfig() *configv2.CanonicalConfig {
	return &configv2.CanonicalConfig{
		Links: map[string]configv2.LinkSpec{
			"office": {Alias: "office", As: "pc-01"},
			"home":   {Alias: "home", As: "macbook"},
		},
		Tunnels: []configv2.TunnelSpec{
			testVtcpTunnel("access-db", "db", "office", "3306"),
			testVtcpTunnel("access-nas", "nas", "home", "80"),
			testVtcpTunnel("self-loop", "pc-01", "office", "9999"),
			testVtcpTunnel("vip-target", "7", "office", "9998"),
		},
	}
}

func newTestManager(t *testing.T, cfg *configv2.CanonicalConfig, providers map[string]*fakePresenceNetwork, links *fakeLinkStates, sink *eventSink) *nodePresenceManager {
	t.Helper()
	m := newNodePresenceManager(nodePresenceManagerConfig{
		config: cfg,
		log:    nil,
		provider: func(network string) (vnet.PresenceNetwork, bool) {
			p, ok := providers[network]
			if !ok {
				return nil, false
			}
			return p, true
		},
		networkState: links.get,
		broadcast:    sink.broadcast,
	})
	m.backoffBase = 10 * time.Millisecond
	m.backoffMax = 50 * time.Millisecond
	t.Cleanup(m.Stop)
	return m
}

func waitFor(t *testing.T, timeout time.Duration, what string, fn func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if fn() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("timeout waiting for %s", what)
}

func nodeOf(snap api.NodeSnapshotDTO, network, domain string) (api.NodeDTO, bool) {
	for _, n := range snap.Nodes {
		if n.Network == network && n.Domain == domain {
			return n, true
		}
	}
	return api.NodeDTO{}, false
}

//
// tests
//

func TestNodeManagerSnapshotNotObserving(t *testing.T) {
	providers := map[string]*fakePresenceNetwork{
		"office": newFakePresence(nil),
		"home":   newFakePresence(nil),
	}
	links := newFakeLinkStates(map[string]string{"office": "online", "home": "online"})
	sink := &eventSink{}
	m := newTestManager(t, testNodeConfig(), providers, links, sink)

	snap := m.Snapshot()
	if snap.Observing {
		t.Fatal("observing must be false before any node subscriber")
	}
	if len(snap.Nodes) != 2 {
		t.Fatalf("want 2 remote nodes (db@office, nas@home), got %+v", snap.Nodes)
	}
	for _, n := range snap.Nodes {
		if n.State != api.NodeStateUnknown || n.Reason != api.NodeReasonNotObserving {
			t.Errorf("node %s: got %+v, want unknown/not_observing", n.Domain, n)
		}
		if n.LastChangedAtMs != 0 || n.IP != 0 || n.MAC != "" {
			t.Errorf("node %s: not_observing must clear metadata: %+v", n.Domain, n)
		}
	}
	if len(snap.Dependencies) != 4 {
		t.Fatalf("want 4 dependencies (2 remote + self + unsupported), got %+v", snap.Dependencies)
	}
	// 未观测不得产生 Watch 副作用
	if calls := providers["office"].calls(); len(calls) != 0 {
		t.Fatalf("no watch expected before observing, got %v", calls)
	}
}

func TestNodeManagerObserveWatchAndPresence(t *testing.T) {
	office := newFakePresence(map[string]vnet.NodePresence{
		"db": {Domain: "db", Online: true, IP: 7, Mac: "aa:bb", Version: 1},
	})
	home := newFakePresence(map[string]vnet.NodePresence{
		"nas": {Domain: "nas", Online: false, Version: 1},
	})
	links := newFakeLinkStates(map[string]string{"office": "online", "home": "online"})
	sink := &eventSink{}
	m := newTestManager(t, testNodeConfig(),
		map[string]*fakePresenceNetwork{"office": office, "home": home}, links, sink)

	m.Observe(true)
	waitFor(t, 2*time.Second, "watch snapshots applied", func() bool {
		snap := m.Snapshot()
		db, ok1 := nodeOf(snap, "office", "db")
		nas, ok2 := nodeOf(snap, "home", "nas")
		return ok1 && ok2 && db.State == api.NodeStateOnline && nas.State == api.NodeStateOffline
	})
	snap := m.Snapshot()
	db, _ := nodeOf(snap, "office", "db")
	if db.IP != 7 || db.MAC != "aa:bb" || db.LastChangedAtMs == 0 {
		t.Fatalf("unexpected online node: %+v", db)
	}
	// 新增 Node 的 node.snapshot 必须先于该 Node 的 node.presence 到达。
	types := sink.eventTypes()
	if len(types) == 0 || types[0] != api.EventNodeSnapshot {
		t.Fatalf("first node event must be node.snapshot, got %v", types)
	}

	if calls := office.calls(); len(calls) == 0 || strings.Join(calls[0], ",") != "db" {
		t.Fatalf("office watch should subscribe exactly [db], got %v", calls)
	}
	if calls := home.calls(); len(calls) == 0 || strings.Join(calls[0], ",") != "nas" {
		t.Fatalf("home watch should subscribe exactly [nas], got %v", calls)
	}

	// relay 事件 -> node.presence
	office.emit(vnet.NodePresence{Domain: "db", Online: false, Version: 2})
	waitFor(t, 2*time.Second, "offline presence broadcast", func() bool {
		for _, n := range sink.presenceEvents() {
			if n.Network == "office" && n.Domain == "db" && n.State == api.NodeStateOffline {
				return true
			}
		}
		return false
	})
	db, _ = nodeOf(m.Snapshot(), "office", "db")
	if db.State != api.NodeStateOffline || db.IP != 0 || db.MAC != "" {
		t.Fatalf("offline must clear ip/mac: %+v", db)
	}

	// link 断开：必须 unknown/link_not_online，不得残留 online
	links.set("office", "connecting")
	m.OnNetworkState("office", "connecting")
	waitFor(t, 2*time.Second, "link_not_online", func() bool {
		n, ok := nodeOf(m.Snapshot(), "office", "db")
		return ok && n.State == api.NodeStateUnknown && n.Reason == api.NodeReasonLinkNotOnline
	})

	// 观测停止：not_observing、observing=false、尽力 Unwatch
	m.Observe(false)
	snap = m.Snapshot()
	if snap.Observing {
		t.Fatal("observing must be false after last unsubscribe")
	}
	n, _ := nodeOf(snap, "office", "db")
	if n.State != api.NodeStateUnknown || n.Reason != api.NodeReasonNotObserving || n.LastChangedAtMs != 0 {
		t.Fatalf("deactivate must reset to unknown/not_observing: %+v", n)
	}
	waitFor(t, 2*time.Second, "unwatch calls", func() bool {
		return len(office.unwatchCalls()) > 0 && len(home.unwatchCalls()) > 0
	})
}

func TestNodeManagerWatchFailedAndRedacted(t *testing.T) {
	office := newFakePresence(nil)
	office.watchErr = errors.New("watch failed for wss://user:pass@relay.example/ws?authcode=secret")
	links := newFakeLinkStates(map[string]string{"office": "online"})
	cfg := &configv2.CanonicalConfig{
		Links:   map[string]configv2.LinkSpec{"office": {Alias: "office", As: "pc-01"}},
		Tunnels: []configv2.TunnelSpec{testVtcpTunnel("db", "db", "office", "3306")},
	}
	sink := &eventSink{}
	m := newTestManager(t, cfg, map[string]*fakePresenceNetwork{"office": office}, links, sink)

	m.Observe(true)
	waitFor(t, 2*time.Second, "watch_failed", func() bool {
		n, ok := nodeOf(m.Snapshot(), "office", "db")
		return ok && n.State == api.NodeStateUnknown && n.Reason == api.NodeReasonWatchFailed
	})
	n, _ := nodeOf(m.Snapshot(), "office", "db")
	if n.LastError == "" {
		t.Fatal("watch_failed must carry lastError")
	}
	if strings.Contains(n.LastError, "secret") || strings.Contains(n.LastError, "user:pass") {
		t.Fatalf("lastError must be redacted, got %q", n.LastError)
	}
	if n.IP != 0 || n.MAC != "" {
		t.Fatalf("watch_failed must clear ip/mac: %+v", n)
	}
}

func TestNodeManagerMissingDomainRetries(t *testing.T) {
	office := newFakePresence(map[string]vnet.NodePresence{
		"db":    {Domain: "db", Online: true, Version: 1},
		"cache": {Domain: "cache", Online: true, Version: 1},
	})
	office.omit = map[string]bool{"cache": true}
	links := newFakeLinkStates(map[string]string{"office": "online"})
	cfg := &configv2.CanonicalConfig{
		Links: map[string]configv2.LinkSpec{"office": {Alias: "office", As: "pc-01"}},
		Tunnels: []configv2.TunnelSpec{
			testVtcpTunnel("db", "db", "office", "3306"),
			testVtcpTunnel("cache", "cache", "office", "6379"),
		},
	}
	sink := &eventSink{}
	m := newTestManager(t, cfg, map[string]*fakePresenceNetwork{"office": office}, links, sink)
	// 拉长重试间隔，确保能稳定观察到“快照缺失 domain”这一中间态。
	m.backoffBase = 200 * time.Millisecond
	m.backoffMax = 500 * time.Millisecond
	m.Observe(true)

	waitFor(t, 2*time.Second, "missing domain watch_failed", func() bool {
		n, ok := nodeOf(m.Snapshot(), "office", "cache")
		return ok && n.Reason == api.NodeReasonWatchFailed
	})
	// 快照缺失的 domain 不得沿用旧状态；重试后应恢复 online
	office.mu.Lock()
	office.omit = nil
	office.mu.Unlock()
	waitFor(t, 2*time.Second, "retry converges to online", func() bool {
		n, ok := nodeOf(m.Snapshot(), "office", "cache")
		return ok && n.State == api.NodeStateOnline
	})
	if len(office.calls()) < 2 {
		t.Fatalf("missing domain must trigger a retry watch, calls=%v", office.calls())
	}
}

func TestNodeManagerBatchesWatchDomains(t *testing.T) {
	cfg := &configv2.CanonicalConfig{
		Links: map[string]configv2.LinkSpec{"office": {Alias: "office", As: "pc-01"}},
	}
	for i := 0; i < 300; i++ {
		name := "t" + strings.Repeat("a", 1) + strings.Repeat("b", i%3) + "-" + itoa(i)
		cfg.Tunnels = append(cfg.Tunnels, testVtcpTunnel(name, "d"+itoa(i), "office", "3306"))
	}
	office := newFakePresence(nil)
	links := newFakeLinkStates(map[string]string{"office": "online"})
	m := newTestManager(t, cfg, map[string]*fakePresenceNetwork{"office": office}, links, &eventSink{})
	m.Observe(true)

	waitFor(t, 2*time.Second, "two watch chunks", func() bool { return len(office.calls()) >= 2 })
	calls := office.calls()
	if len(calls[0]) != maxWatchDomains || len(calls[1]) != 300-maxWatchDomains {
		t.Fatalf("unexpected chunk sizes: %d, %d", len(calls[0]), len(calls[1]))
	}
}

func TestNodeManagerGenerationDropsStaleWatch(t *testing.T) {
	office := newFakePresence(map[string]vnet.NodePresence{"db": {Domain: "db", Online: true, Version: 1}})
	office.block = make(chan struct{})
	links := newFakeLinkStates(map[string]string{"office": "online"})
	cfg := &configv2.CanonicalConfig{
		Links:   map[string]configv2.LinkSpec{"office": {Alias: "office", As: "pc-01"}},
		Tunnels: []configv2.TunnelSpec{testVtcpTunnel("db", "db", "office", "3306")},
	}
	sink := &eventSink{}
	m := newTestManager(t, cfg, map[string]*fakePresenceNetwork{"office": office}, links, sink)

	m.Observe(true)
	select {
	case <-office.started:
	case <-time.After(2 * time.Second):
		t.Fatal("watch did not start")
	}
	// 激活时同步广播一条基线快照（先于任何 Watch 结果）。
	baseline := len(sink.snapshotEvents())
	if baseline == 0 {
		t.Fatal("activation must broadcast a baseline node.snapshot before watch results")
	}
	m.Observe(false)
	close(office.block)

	// 旧代次 Watch 完成后不得把状态改回 online，也不得再广播快照。
	time.Sleep(100 * time.Millisecond)
	snap := m.Snapshot()
	if snap.Observing {
		t.Fatal("observing must stay false")
	}
	n, _ := nodeOf(snap, "office", "db")
	if n.State != api.NodeStateUnknown || n.Reason != api.NodeReasonNotObserving {
		t.Fatalf("stale watch must be dropped: %+v", n)
	}
	if evts := sink.snapshotEvents(); len(evts) != baseline {
		t.Fatalf("stale watch must not broadcast snapshots, got %d (baseline %d)", len(evts), baseline)
	}
}

func TestNodeManagerSnapshotDoesNotRegressNewerEvent(t *testing.T) {
	office := newFakePresence(map[string]vnet.NodePresence{
		"db": {Domain: "db", Online: true, IP: 7, Version: 5},
	})
	office.block = make(chan struct{})
	links := newFakeLinkStates(map[string]string{"office": "online"})
	cfg := &configv2.CanonicalConfig{
		Links:   map[string]configv2.LinkSpec{"office": {Alias: "office", As: "pc-01"}},
		Tunnels: []configv2.TunnelSpec{testVtcpTunnel("db", "db", "office", "3306")},
	}
	m := newTestManager(t, cfg, map[string]*fakePresenceNetwork{"office": office}, links, &eventSink{})
	m.Observe(true)
	select {
	case <-office.started:
	case <-time.After(2 * time.Second):
		t.Fatal("watch did not start")
	}

	// Watch 尚未返回时先收到更新的 relay 事件（version 6 -> offline）
	office.emit(vnet.NodePresence{Domain: "db", Online: false, Version: 6})

	// 旧快照 version 5 晚到：不得把内部状态回滚成 online。
	close(office.block)
	time.Sleep(100 * time.Millisecond)

	m.mu.Lock()
	n := m.nodes[presenceNodeKey{network: "office", domain: "db"}]
	state, version := n.state, n.version
	m.mu.Unlock()
	if state != api.NodeStateOffline || version != 6 {
		t.Fatalf("stale snapshot regressed node state: state=%s version=%d", state, version)
	}
	// 对外快照（established 后读取 Session 视图）也应是 offline。
	dto, ok := nodeOf(m.Snapshot(), "office", "db")
	if !ok || dto.State != api.NodeStateOffline {
		t.Fatalf("snapshot view regressed: %+v", dto)
	}
}

func TestNodeManagerRuntimeTunnelLifecycle(t *testing.T) {
	office := newFakePresence(map[string]vnet.NodePresence{
		"db": {Domain: "db", Online: true, Version: 1},
	})
	links := newFakeLinkStates(map[string]string{"office": "online"})
	cfg := &configv2.CanonicalConfig{
		Links: map[string]configv2.LinkSpec{"office": {Alias: "office", As: "pc-01"}},
	}
	sink := &eventSink{}
	m := newTestManager(t, cfg, map[string]*fakePresenceNetwork{"office": office}, links, sink)

	m.Observe(true)
	snap := m.Snapshot()
	if len(snap.Nodes) != 0 || len(snap.Dependencies) != 0 {
		t.Fatalf("empty config must have empty graph: %+v", snap)
	}

	m.AddRuntimeTunnel(testVtcpTunnel("runtime-db", "db", "office", "3306"))
	waitFor(t, 2*time.Second, "runtime node online", func() bool {
		snap := m.Snapshot()
		n, ok := nodeOf(snap, "office", "db")
		return ok && n.State == api.NodeStateOnline
	})
	snap = m.Snapshot()
	if len(snap.Dependencies) != 1 || snap.Dependencies[0].Source != api.DependencySourceRuntime {
		t.Fatalf("runtime dependency missing/mislabeled: %+v", snap.Dependencies)
	}

	m.RemoveRuntimeTunnel("runtime-db")
	snap = m.Snapshot()
	if len(snap.Dependencies) != 0 || len(snap.Nodes) != 0 {
		t.Fatalf("runtime removal must drop dependency and node: %+v", snap)
	}
}

func TestNodeManagerRuntimeAddWatchesNewDomain(t *testing.T) {
	office := newFakePresence(map[string]vnet.NodePresence{
		"db":    {Domain: "db", Online: true, Version: 1},
		"cache": {Domain: "cache", Online: true, Version: 1},
	})
	links := newFakeLinkStates(map[string]string{"office": "online"})
	cfg := &configv2.CanonicalConfig{
		Links:   map[string]configv2.LinkSpec{"office": {Alias: "office", As: "pc-01"}},
		Tunnels: []configv2.TunnelSpec{testVtcpTunnel("db", "db", "office", "3306")},
	}
	m := newTestManager(t, cfg, map[string]*fakePresenceNetwork{"office": office}, links, &eventSink{})
	m.Observe(true)
	waitFor(t, 2*time.Second, "initial db online", func() bool {
		n, ok := nodeOf(m.Snapshot(), "office", "db")
		return ok && n.State == api.NodeStateOnline
	})

	// 观测已激活、link 在线时新增依赖：必须把新 domain 纳入 Watch。
	m.AddRuntimeTunnel(testVtcpTunnel("cache", "cache", "office", "6379"))
	waitFor(t, 2*time.Second, "new domain included in a watch call", func() bool {
		for _, call := range office.calls() {
			for _, d := range call {
				if d == "cache" {
					return true
				}
			}
		}
		return false
	})
	waitFor(t, 2*time.Second, "new domain online", func() bool {
		n, ok := nodeOf(m.Snapshot(), "office", "cache")
		return ok && n.State == api.NodeStateOnline
	})
}

func TestNodeManagerRuntimeLinkThenTunnel(t *testing.T) {
	office := newFakePresence(map[string]vnet.NodePresence{
		"db": {Domain: "db", Online: true, Version: 1},
	})
	links := newFakeLinkStates(map[string]string{"rt": "online"})
	cfg := &configv2.CanonicalConfig{}
	sink := &eventSink{}
	m := newTestManager(t, cfg, map[string]*fakePresenceNetwork{}, links, sink)

	// 未登记 link 前挂载 tunnel：target alias 缺失 -> unsupported，不产生 Node/Watch。
	m.AddRuntimeTunnel(testVtcpTunnel("early", "db", "rt", "3306"))
	snap := m.Snapshot()
	if len(snap.Nodes) != 0 {
		t.Fatalf("missing link must not create nodes: %+v", snap)
	}
	if len(snap.Dependencies) != 1 || snap.Dependencies[0].Kind != api.DependencyKindUnsupported ||
		snap.Dependencies[0].Reason != api.DependencyReasonMissingLink {
		t.Fatalf("unexpected dependency: %+v", snap.Dependencies)
	}

	// POST /links 本身不产生 Node；后续挂载的 tunnel 才建立依赖。
	m.AddRuntimeLink("rt", "pc-01")
	providers := map[string]*fakePresenceNetwork{"rt": office}
	m.provider = func(network string) (vnet.PresenceNetwork, bool) {
		p, ok := providers[network]
		return p, ok
	}
	m.Observe(true)
	m.AddRuntimeTunnel(testVtcpTunnel("late", "db", "rt", "3306"))
	waitFor(t, 2*time.Second, "runtime link node online", func() bool {
		n, ok := nodeOf(m.Snapshot(), "rt", "db")
		return ok && n.State == api.NodeStateOnline
	})
}

func itoa(v int) string {
	if v == 0 {
		return "0"
	}
	var buf [8]byte
	i := len(buf)
	for v > 0 {
		i--
		buf[i] = byte('0' + v%10)
		v /= 10
	}
	return string(buf[i:])
}
