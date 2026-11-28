package apiplugin

import (
	"log/slog"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/net-agent/remotework/api"
	"github.com/net-agent/remotework/configv2"
	"github.com/net-agent/remotework/utils"
	"github.com/net-agent/remotework/vnet"
)

// maxWatchDomains 单次 Watch 的域名上限（flex SubscribeRequest 的 count 字段为 1 字节）。
// 超出时按 255 分批，而不是每个 domain 一次往返。
const maxWatchDomains = 255

// nodePresenceManager 维护“配置推导出的远端 Node”在 relay 上的上下线状态。
//
// 职责边界：
//   - 依赖从 canonical config（+ 运行时挂载）推导，不接受客户端下发 watch 列表；
//   - 生命周期由 WS node 主题订阅者计数驱动（0→1 激活、1→0 停止）；
//   - Watch/重试全部异步，绝不阻塞 API 读循环或 flex dispatcher；
//   - 只产出观测数据，不对 tunnel 数据面做任何动作（不关流/不重连/failover）。
type nodePresenceManager struct {
	log          *slog.Logger
	provider     func(network string) (vnet.PresenceNetwork, bool)
	networkState func(network string) (string, bool)
	broadcast    func(eventType string, data interface{})

	watchTimeout time.Duration
	backoffBase  time.Duration
	backoffMax   time.Duration

	mu         sync.Mutex
	observing  bool
	closed     bool
	stopping   bool
	generation uint64
	obsDone    chan struct{}

	links          map[string]*presenceLink     // alias -> link/watch 状态
	deps           map[string]managedDependency // tunnel name -> 依赖
	runtimeTunnels map[string]bool              // 运行时挂载的 tunnel name
	nodes          map[presenceNodeKey]*presenceNode

	wg sync.WaitGroup
}

type presenceNodeKey struct {
	network string
	domain  string
}

type presenceLink struct {
	as          string
	watching    bool
	watchingGen uint64
	established bool
	lastErr     string
	failLogged  bool
	wake        chan struct{} // 唤醒退避等待（网络恢复在线/关闭时）
}

type presenceNode struct {
	network   string
	domain    string
	state     string
	reason    string
	ip        uint16
	mac       string
	lastError string
	version   uint64
	changedAt time.Time
}

type managedDependency struct {
	dep    configv2.NodeDependency
	source string
}

type nodePresenceManagerConfig struct {
	config       *configv2.CanonicalConfig
	log          *slog.Logger
	provider     func(network string) (vnet.PresenceNetwork, bool)
	networkState func(network string) (string, bool)
	broadcast    func(eventType string, data interface{})
}

func newNodePresenceManager(cfg nodePresenceManagerConfig) *nodePresenceManager {
	log := cfg.log
	if log == nil {
		log = utils.NewModuleLogger("api.nodes")
	}
	m := &nodePresenceManager{
		log:            log,
		provider:       cfg.provider,
		networkState:   cfg.networkState,
		broadcast:      cfg.broadcast,
		watchTimeout:   5 * time.Second,
		backoffBase:    time.Second,
		backoffMax:     60 * time.Second,
		links:          make(map[string]*presenceLink),
		deps:           make(map[string]managedDependency),
		runtimeTunnels: make(map[string]bool),
		nodes:          make(map[presenceNodeKey]*presenceNode),
	}
	if m.provider == nil {
		m.provider = func(string) (vnet.PresenceNetwork, bool) { return nil, false }
	}
	if m.networkState == nil {
		m.networkState = func(string) (string, bool) { return "", false }
	}

	if cfg.config != nil {
		for alias, link := range cfg.config.Links {
			m.links[alias] = newPresenceLink(link.As)
		}
		for _, dep := range configv2.DeriveNodeDependencies(cfg.config) {
			m.deps[dep.TunnelName] = managedDependency{dep: dep, source: api.DependencySourceConfig}
		}
	}
	m.rebuildNodesLocked()
	return m
}

func newPresenceLink(as string) *presenceLink {
	return &presenceLink{as: as, wake: make(chan struct{}, 1)}
}

//
// 观测生命周期
//

// Observe 切换观测：true=首个 node 订阅者出现，false=最后一个订阅者消失。
// 非阻塞：Watch 在后台 goroutine 执行；重复调用幂等。
func (m *nodePresenceManager) Observe(observe bool) {
	if observe {
		m.activate()
		return
	}
	m.deactivate()
}

func (m *nodePresenceManager) activate() {
	m.mu.Lock()
	if m.observing || m.closed {
		m.mu.Unlock()
		return
	}
	m.observing = true
	m.generation++
	m.obsDone = make(chan struct{})
	for _, lw := range m.links {
		lw.watching = false
		lw.watchingGen = 0
		lw.established = false
		lw.lastErr = ""
		lw.failLogged = false
		lw.wake = make(chan struct{}, 1)
	}
	for k, n := range m.nodes {
		n.version = 0
		m.initializeNodeLocked(k, n)
	}
	nodeCount := len(m.nodes)
	networks := m.remoteNetworksLocked()
	m.mu.Unlock()

	m.log.Info("node presence observing started", "networks", networks, "nodes", nodeCount)
	// 先广播基线快照，再启动 Watch：保证任何 node.presence（含 Watch 快照应用的
	// 迁移）都排在至少一条 node.snapshot 之后，客户端不会先收到增量。
	m.broadcastSnapshot()
	for _, network := range networks {
		m.startWatch(network)
	}
}

func (m *nodePresenceManager) deactivate() {
	m.mu.Lock()
	if !m.observing {
		m.mu.Unlock()
		return
	}
	m.observing = false
	m.generation++
	if m.obsDone != nil {
		close(m.obsDone)
		m.obsDone = nil
	}
	inactiveAt := time.Time{}
	unwatch := make(map[string][]string)
	for network, lw := range m.links {
		lw.established = false
		lw.watching = false
		lw.watchingGen = 0
		if domains := m.linkDomainsLocked(network); len(domains) > 0 {
			unwatch[network] = domains
		}
	}
	for _, n := range m.nodes {
		n.version = 0
		m.updateNodeLocked(n, api.NodeStateUnknown, api.NodeReasonNotObserving, 0, "", "", inactiveAt)
	}
	m.mu.Unlock()

	m.log.Info("node presence observing stopped")
	m.unwatchAll(unwatch)
}

// Stop 终止观测并等待后台 goroutine 退出（受 cleanup 预算约束）。
func (m *nodePresenceManager) Stop() {
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return
	}
	m.closed = true
	m.mu.Unlock()

	m.deactivate()

	// 此后不再允许新的 WaitGroup Add（并发卸载事件可能在 deactivate 之后到达）。
	m.mu.Lock()
	m.stopping = true
	m.mu.Unlock()

	done := make(chan struct{})
	go func() {
		m.wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		// 卡住的 Watch 受 flex 内部超时约束，最终会自行返回。
		m.log.Warn("node presence manager stop timed out; pending watch will exit on its own")
	}
}

func (m *nodePresenceManager) unwatchAll(domains map[string][]string) {
	if len(domains) == 0 {
		return
	}
	// wg.Add 必须与 Stop 的 wg.Wait 串行化：stopping 置位后不再登记新 goroutine。
	m.mu.Lock()
	if m.stopping {
		m.mu.Unlock()
		return
	}
	m.wg.Add(1)
	m.mu.Unlock()

	go func() {
		defer m.wg.Done()
		for network, list := range domains {
			// 退订是异步的：执行前重新确认这些 domain 仍不需要观测。
			// 否则“停止后立即重新订阅”会被旧退订误删新订阅。
			list = m.stillUnneeded(network, list)
			if len(list) == 0 {
				continue
			}
			provider, ok := m.provider(network)
			if !ok {
				continue
			}
			for _, chunk := range chunkDomains(list, maxWatchDomains) {
				if err := provider.UnwatchPresence(time.Second, chunk...); err != nil {
					m.log.Debug("presence unwatch failed", "network", network, "err", err)
				}
			}
		}
	}()
}

// stillUnneeded 过滤掉当前仍被观测的 domain（观测已重新激活且 Node 仍在依赖图中）。
func (m *nodePresenceManager) stillUnneeded(network string, domains []string) []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.observing {
		return domains
	}
	out := domains[:0]
	for _, d := range domains {
		if _, ok := m.nodes[presenceNodeKey{network: network, domain: d}]; ok {
			continue
		}
		out = append(out, d)
	}
	return out
}

//
// 网络状态与 presence 事件
//

// OnNetworkState 处理 link 会话状态变化（netflex.TopicState）。
func (m *nodePresenceManager) OnNetworkState(network, newState string) {
	m.mu.Lock()
	if !m.observing || m.closed {
		m.mu.Unlock()
		return
	}
	lw, ok := m.links[network]
	if !ok {
		m.mu.Unlock()
		return
	}

	var (
		changed   []api.NodeDTO
		needWatch bool
	)
	switch newState {
	case "online":
		// link 恢复在线、Watch 快照返回前：显式置 unknown/subscribing，
		// 让客户端区分“正在重新订阅”与“网络仍断”。
		if !lw.established {
			changed = m.markLinkNodesLocked(network, api.NodeStateUnknown, api.NodeReasonSubscribing, "", false)
		}
		// 不等待 Watch：若没有在途 Watch，立即发起。
		if lw.watching {
			wakeLink(lw)
		} else if !lw.established {
			needWatch = true
		}
	case "closed":
		lw.established = false
		changed = m.markLinkNodesLocked(network, api.NodeStateUnknown, api.NodeReasonLinkUnavailable, "", false)
		wakeLink(lw) // 让退避等待立即退出；watchLoop 会在下一轮看到 closed
	default: // ready/idle/connecting 等
		lw.established = false
		changed = m.markLinkNodesLocked(network, api.NodeStateUnknown, api.NodeReasonLinkNotOnline, "", false)
		if lw.watching {
			wakeLink(lw)
		} else {
			needWatch = true
		}
	}
	m.mu.Unlock()

	m.broadcastPresence(changed)
	if needWatch {
		m.startWatch(network)
	}
}

// OnPresence 处理 relay presence 增量事件。回调运行在 flex dispatcher 的
// cmd goroutine 上，这里只做内存更新与非阻塞广播。
func (m *nodePresenceManager) OnPresence(network string, ev vnet.NodePresence) {
	m.mu.Lock()
	if !m.observing || m.closed {
		m.mu.Unlock()
		return
	}
	key := presenceNodeKey{network: network, domain: strings.ToLower(ev.Domain)}
	n := m.nodes[key]
	if n == nil {
		m.mu.Unlock()
		return
	}
	m.mu.Unlock()

	// 只在 link 在线时接受 relay 事件：link 断开后不得把远端误报为 online/offline。
	if state, ok := m.networkState(network); !ok || state != "online" {
		return
	}

	m.mu.Lock()
	if !m.observing || m.closed {
		m.mu.Unlock()
		return
	}
	n = m.nodes[key]
	if n == nil {
		m.mu.Unlock()
		return
	}
	changed := m.applyPresence(n, ev)
	var dto *api.NodeDTO
	if changed {
		d := m.nodeEntryDTO(n)
		dto = &d
	}
	m.mu.Unlock()

	if dto != nil {
		m.broadcastPresence([]api.NodeDTO{*dto})
	}
}

func (m *nodePresenceManager) broadcastPresence(dtos []api.NodeDTO) {
	if len(dtos) == 0 || m.broadcast == nil {
		return
	}
	sort.Slice(dtos, func(i, j int) bool {
		if dtos[i].Network != dtos[j].Network {
			return dtos[i].Network < dtos[j].Network
		}
		return dtos[i].Domain < dtos[j].Domain
	})
	m.broadcast(api.EventNodePresence, map[string]interface{}{"nodes": dtos})
}

func (m *nodePresenceManager) broadcastSnapshot() {
	if m.broadcast == nil {
		return
	}
	snap := m.Snapshot()
	if !snap.Observing {
		return
	}
	m.broadcast(api.EventNodeSnapshot, snap)
}

//
// Watch 管理
//

func (m *nodePresenceManager) startWatch(network string) {
	m.mu.Lock()
	if !m.observing || m.closed {
		m.mu.Unlock()
		return
	}
	lw, ok := m.links[network]
	if !ok {
		m.mu.Unlock()
		return
	}
	if lw.watching {
		wakeLink(lw)
		m.mu.Unlock()
		return
	}
	if len(m.linkDomainsLocked(network)) == 0 {
		m.mu.Unlock()
		return
	}
	provider, ok := m.provider(network)
	if !ok {
		changed := m.markLinkNodesLocked(network, api.NodeStateUnknown, api.NodeReasonLinkUnavailable, "", false)
		m.mu.Unlock()
		m.broadcastPresence(changed)
		return
	}

	lw.watching = true
	lw.watchingGen = m.generation
	gen := m.generation
	done := m.obsDone
	wake := lw.wake
	m.wg.Add(1)
	m.mu.Unlock()

	// 事件回调在 flex dispatcher 的 cmd goroutine 上同步执行；管理器只做内存
	// 更新与非阻塞广播。每次 startWatch 覆盖同一闭包，重复设置是幂等的。
	provider.SetPresenceHandler(func(ev vnet.NodePresence) {
		m.OnPresence(network, ev)
	})

	go m.watchLoop(network, gen, done, wake, provider)
}

func (m *nodePresenceManager) watchLoop(
	network string,
	gen uint64,
	done <-chan struct{},
	wake chan struct{},
	provider vnet.PresenceNetwork,
) {
	defer m.wg.Done()
	backoff := m.backoffBase

	for {
		if !m.watchActive(gen) {
			m.finishWatch(network, gen)
			return
		}
		// 每轮重新取一次 domain 集合：运行时挂载/卸载会改变依赖图。
		domains := m.watchDomains(network)
		if len(domains) == 0 {
			m.finishWatch(network, gen)
			return
		}
		// link 已永久关闭：取消重试，状态置 link_unavailable。
		if state, ok := m.networkState(network); ok && state == "closed" {
			m.finishWatch(network, gen)
			m.mu.Lock()
			var changed []api.NodeDTO
			if m.watchActiveLocked(gen) {
				changed = m.markLinkNodesLocked(network, api.NodeStateUnknown, api.NodeReasonLinkUnavailable, "", false)
			}
			m.mu.Unlock()
			m.broadcastPresence(changed)
			return
		}

		states, err := m.watchChunks(provider, domains)
		if !m.watchActive(gen) {
			m.finishWatch(network, gen)
			return
		}

		linkState, linkOK := m.networkState(network)

		if err != nil {
			watchErr := redactPresenceError(err)
			m.mu.Lock()
			if !m.watchActiveLocked(gen) {
				m.mu.Unlock()
				m.finishWatch(network, gen)
				return
			}
			lw := m.links[network]
			if lw != nil {
				lw.established = false
				lw.lastErr = watchErr
				if !lw.failLogged {
					lw.failLogged = true
					m.log.Warn("node presence watch failed", "network", network, "err", watchErr)
				}
			}
			// reason 优先级：link_unavailable > link_not_online > watch_failed。
			var changed []api.NodeDTO
			switch {
			case !linkOK:
				changed = m.markLinkNodesLocked(network, api.NodeStateUnknown, api.NodeReasonLinkUnavailable, "", false)
			case linkState != "online":
				changed = m.markLinkNodesLocked(network, api.NodeStateUnknown, api.NodeReasonLinkNotOnline, "", false)
			default:
				changed = m.markLinkNodesLocked(network, api.NodeStateUnknown, api.NodeReasonWatchFailed, watchErr, false)
			}
			m.mu.Unlock()
			m.broadcastPresence(changed)

			keep, woken := m.waitRetry(done, wake, backoff)
			if !keep {
				m.finishWatch(network, gen)
				return
			}
			if woken {
				backoff = m.backoffBase
			} else {
				backoff = nextBackoff(backoff, m.backoffMax)
			}
			continue
		}

		m.mu.Lock()
		if !m.watchActiveLocked(gen) {
			m.mu.Unlock()
			m.finishWatch(network, gen)
			return
		}
		lw := m.links[network]
		if lw == nil {
			m.mu.Unlock()
			m.finishWatch(network, gen)
			return
		}
		if !linkOK || linkState != "online" {
			// link 不在线时不得应用 online/offline（否则 node.presence 会误报）。
			// 保持 unknown，等 link 恢复在线后重新 Watch。
			lw.established = false
			reason := api.NodeReasonLinkNotOnline
			if !linkOK {
				reason = api.NodeReasonLinkUnavailable
			}
			changed := m.markLinkNodesLocked(network, api.NodeStateUnknown, reason, "", false)
			m.mu.Unlock()
			m.broadcastPresence(changed)
			if !linkOK {
				m.finishWatch(network, gen)
				return
			}
			keep, woken := m.waitRetry(done, wake, backoff)
			if !keep {
				m.finishWatch(network, gen)
				return
			}
			if woken {
				backoff = m.backoffBase
			} else {
				backoff = nextBackoff(backoff, m.backoffMax)
			}
			continue
		}

		lw.established = true
		lw.lastErr = ""
		lw.failLogged = false
		changed, missing := m.applyWatchSnapshotLocked(network, domains, states)
		m.mu.Unlock()

		m.broadcastPresence(changed)
		m.broadcastSnapshot()

		if missing == 0 {
			// Watch 执行期间依赖图可能新增 domain：若集合已变化，继续用新集合
			// 重订一轮，否则新 domain 永远拿不到状态。
			if !sameDomains(domains, m.watchDomains(network)) {
				continue
			}
			m.finishWatch(network, gen)
			return
		}

		// 快照缺少部分 domain：不得沿用旧 online，按 watch_failed 标记并重试。
		keep, woken := m.waitRetry(done, wake, backoff)
		if !keep {
			m.finishWatch(network, gen)
			return
		}
		if woken {
			backoff = m.backoffBase
		} else {
			backoff = nextBackoff(backoff, m.backoffMax)
		}
	}
}

func (m *nodePresenceManager) watchChunks(provider vnet.PresenceNetwork, domains []string) ([]vnet.NodePresence, error) {
	var out []vnet.NodePresence
	for _, chunk := range chunkDomains(domains, maxWatchDomains) {
		states, err := provider.WatchPresence(m.watchTimeout, chunk...)
		if err != nil {
			return nil, err
		}
		out = append(out, states...)
	}
	return out, nil
}

func (m *nodePresenceManager) finishWatch(network string, gen uint64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	lw := m.links[network]
	if lw != nil && lw.watchingGen == gen {
		lw.watching = false
	}
}

func (m *nodePresenceManager) watchActive(gen uint64) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.watchActiveLocked(gen)
}

func (m *nodePresenceManager) watchActiveLocked(gen uint64) bool {
	return m.observing && !m.closed && gen == m.generation
}

// waitRetry 等待一次重试；keep=false 表示观测已停止，woken=true 表示被链路事件唤醒
// （应立即重试并重置退避）。
func (m *nodePresenceManager) waitRetry(done <-chan struct{}, wake chan struct{}, d time.Duration) (keep, woken bool) {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-done:
		return false, false
	case <-wake:
		return true, true
	case <-timer.C:
		return true, false
	}
}

func nextBackoff(cur, max time.Duration) time.Duration {
	next := cur * 2
	if next > max {
		return max
	}
	return next
}

func wakeLink(lw *presenceLink) {
	select {
	case lw.wake <- struct{}{}:
	default:
	}
}

//
// 状态更新（调用方必须持有 m.mu）
//

func (m *nodePresenceManager) applyWatchSnapshotLocked(network string, domains []string, states []vnet.NodePresence) ([]api.NodeDTO, int) {
	byDomain := make(map[string]vnet.NodePresence, len(states))
	for _, st := range states {
		byDomain[strings.ToLower(st.Domain)] = st
	}

	var changed []api.NodeDTO
	missing := 0
	for _, domain := range domains {
		n := m.nodes[presenceNodeKey{network: network, domain: domain}]
		if n == nil {
			continue
		}
		st, ok := byDomain[domain]
		if !ok {
			missing++
			// 清零 version：下一次快照即使 version 回退/相同也必须能重新应用。
			n.version = 0
			if m.updateNodeLocked(n, api.NodeStateUnknown, api.NodeReasonWatchFailed, 0, "", "watch snapshot missing domain", time.Now()) {
				changed = append(changed, m.nodeEntryDTO(n))
			}
			continue
		}
		if m.applyPresence(n, st) {
			changed = append(changed, m.nodeEntryDTO(n))
		}
	}
	return changed, missing
}

// applyPresence 应用一次 relay 状态（快照与增量共用，按 version 丢弃 stale）。
//
// Watch 快照也按 version 单调应用，而不是无条件覆盖：ACK 唤醒的 goroutine 与
// 后续事件在本地可能乱序，无条件覆盖会让已应用的新事件回滚。跨连接（relay 重启/
// 条目淘汰导致 version 归零）由 link 状态迁移时的 version 重置处理——非在线、
// 重新激活、Watch 失败/缺失 domain 都会把对应 Node 的 version 清零。
func (m *nodePresenceManager) applyPresence(n *presenceNode, st vnet.NodePresence) bool {
	if st.Version != 0 && st.Version <= n.version {
		return false
	}
	state := api.NodeStateOffline
	var ip uint16
	var mac string
	if st.Online {
		state = api.NodeStateOnline
		ip = st.IP
		mac = st.Mac
	}
	// 快照的 version=0 也是有效信息（relay 重启/条目淘汰后可能从 0 重新计数），
	// 必须落盘，否则后续 version 1 的事件会被旧的高 version 永久丢弃。
	n.version = st.Version
	return m.updateNodeLocked(n, state, "", ip, mac, "", time.Now())
}

func (m *nodePresenceManager) markLinkNodesLocked(network, state, reason, lastErr string, resetChangeTime bool) []api.NodeDTO {
	var changed []api.NodeDTO
	at := time.Now()
	if resetChangeTime {
		at = time.Time{}
	}
	for k, n := range m.nodes {
		if k.network != network {
			continue
		}
		n.version = 0
		if m.updateNodeLocked(n, state, reason, 0, "", lastErr, at) {
			changed = append(changed, m.nodeEntryDTO(n))
		}
	}
	return changed
}

// updateNodeLocked 更新节点字段；at 为零值时把 changedAt 清零（not_observing）。
func (m *nodePresenceManager) updateNodeLocked(n *presenceNode, state, reason string, ip uint16, mac, lastErr string, at time.Time) bool {
	changed := n.state != state || n.reason != reason || n.ip != ip || n.mac != mac || n.lastError != lastErr
	if state != api.NodeStateUnknown {
		reason = ""
		lastErr = ""
	}
	n.state = state
	n.reason = reason
	n.ip = ip
	n.mac = mac
	n.lastError = lastErr
	if at.IsZero() {
		n.changedAt = time.Time{}
	} else if changed {
		n.changedAt = at
	}
	return changed
}

func (m *nodePresenceManager) nodeEntryDTO(n *presenceNode) api.NodeDTO {
	return api.NodeDTO{
		Network:         n.network,
		Domain:          n.domain,
		State:           n.state,
		Reason:          n.reason,
		IP:              n.ip,
		MAC:             n.mac,
		LastChangedAtMs: n.changedAt.UnixMilli(),
		LastError:       n.lastError,
	}
}

func (m *nodePresenceManager) initializeNodeLocked(k presenceNodeKey, n *presenceNode) {
	_, pok := m.provider(k.network)
	state, sok := m.networkState(k.network)
	switch {
	case !pok || !sok || m.links[k.network] == nil:
		m.updateNodeLocked(n, api.NodeStateUnknown, api.NodeReasonLinkUnavailable, 0, "", "", time.Now())
	case state == "online":
		m.updateNodeLocked(n, api.NodeStateUnknown, api.NodeReasonSubscribing, 0, "", "", time.Now())
	default:
		m.updateNodeLocked(n, api.NodeStateUnknown, api.NodeReasonLinkNotOnline, 0, "", "", time.Now())
	}
}

func (m *nodePresenceManager) linkDomainsLocked(network string) []string {
	seen := make(map[string]bool)
	var out []string
	for k := range m.nodes {
		if k.network == network && !seen[k.domain] {
			seen[k.domain] = true
			out = append(out, k.domain)
		}
	}
	sort.Strings(out)
	return out
}

func (m *nodePresenceManager) watchDomains(network string) []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.linkDomainsLocked(network)
}

func sameDomains(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func (m *nodePresenceManager) remoteNetworksLocked() []string {
	seen := make(map[string]bool)
	for k := range m.nodes {
		seen[k.network] = true
	}
	out := make([]string, 0, len(seen))
	for network := range seen {
		out = append(out, network)
	}
	sort.Strings(out)
	return out
}

//
// 依赖图
//

// rebuildNodesLocked 按当前依赖集合增删 Node；返回新增的 Node key。
func (m *nodePresenceManager) rebuildNodesLocked() []presenceNodeKey {
	needed := make(map[presenceNodeKey]bool)
	for _, md := range m.deps {
		if md.dep.Kind != configv2.NodeDependencyRemote {
			continue
		}
		needed[presenceNodeKey{network: md.dep.Network, domain: md.dep.Domain}] = true
	}
	for k := range m.nodes {
		if !needed[k] {
			delete(m.nodes, k)
		}
	}
	var added []presenceNodeKey
	for k := range needed {
		if _, ok := m.nodes[k]; ok {
			continue
		}
		m.nodes[k] = &presenceNode{
			network:   k.network,
			domain:    k.domain,
			state:     api.NodeStateUnknown,
			reason:    api.NodeReasonNotObserving,
			changedAt: time.Now(),
		}
		added = append(added, k)
	}
	return added
}

// AddRuntimeLink 记录运行时挂载的 link，供后续 runtime tunnel 推导依赖使用。
// POST /links 本身不产生 Node。
func (m *nodePresenceManager) AddRuntimeLink(alias, as string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return
	}
	if lw, ok := m.links[alias]; ok {
		if as != "" {
			lw.as = as
		}
		return
	}
	m.links[alias] = newPresenceLink(as)
}

// AddRuntimeTunnel 把运行时挂载成功的 tunnel 纳入依赖图（不写配置文件）。
func (m *nodePresenceManager) AddRuntimeTunnel(spec configv2.TunnelSpec) {
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return
	}
	dep, ok := configv2.DeriveTunnelNodeDependency(m.deriveConfigLocked(), spec)
	if !ok {
		m.mu.Unlock()
		return
	}
	m.deps[spec.Name] = managedDependency{dep: dep, source: api.DependencySourceRuntime}
	m.runtimeTunnels[spec.Name] = true
	added := m.rebuildNodesLocked()
	observing := m.observing
	network := dep.Network
	if observing {
		for _, k := range added {
			m.initializeNodeLocked(k, m.nodes[k])
		}
	}
	m.mu.Unlock()

	if observing {
		m.broadcastSnapshot()
		if dep.Kind == configv2.NodeDependencyRemote {
			m.startWatch(network)
		}
	}
}

// RemoveRuntimeTunnel 移除运行时挂载 tunnel 的依赖；静态配置依赖不受影响。
func (m *nodePresenceManager) RemoveRuntimeTunnel(name string) {
	m.mu.Lock()
	if m.closed || !m.runtimeTunnels[name] {
		m.mu.Unlock()
		return
	}
	delete(m.runtimeTunnels, name)
	dep, hadDep := m.deps[name]
	delete(m.deps, name)
	m.rebuildNodesLocked()
	observing := m.observing
	m.mu.Unlock()

	if !observing || !hadDep {
		return
	}
	// 被移除的 Node 不再需要订阅；尽力退订（仍被其他 tunnel 引用的 domain 仍在 nodes 中）。
	stillNeeded := make(map[presenceNodeKey]bool)
	m.mu.Lock()
	for k := range m.nodes {
		stillNeeded[k] = true
	}
	m.mu.Unlock()
	var unwatch []string
	if dep.dep.Kind == configv2.NodeDependencyRemote {
		key := presenceNodeKey{network: dep.dep.Network, domain: dep.dep.Domain}
		if !stillNeeded[key] {
			unwatch = append(unwatch, dep.dep.Domain)
		}
	}
	if len(unwatch) > 0 {
		m.unwatchAll(map[string][]string{dep.dep.Network: unwatch})
	}
	m.broadcastSnapshot()
}

func (m *nodePresenceManager) deriveConfigLocked() *configv2.CanonicalConfig {
	links := make(map[string]configv2.LinkSpec, len(m.links))
	for alias, lw := range m.links {
		links[alias] = configv2.LinkSpec{Alias: alias, As: lw.as}
	}
	return &configv2.CanonicalConfig{Links: links}
}

//
// 快照
//

// Snapshot 返回当前依赖图与 Node 状态。调用不会激活观测。
func (m *nodePresenceManager) Snapshot() api.NodeSnapshotDTO {
	m.mu.Lock()
	defer m.mu.Unlock()

	deps := m.dependencyDTOsLocked()
	if !m.observing {
		nodes := make([]api.NodeDTO, 0, len(m.nodes))
		for k := range m.nodes {
			nodes = append(nodes, api.NodeDTO{
				Network: k.network,
				Domain:  k.domain,
				State:   api.NodeStateUnknown,
				Reason:  api.NodeReasonNotObserving,
			})
		}
		sortNodeDTOs(nodes)
		return api.NodeSnapshotDTO{Observing: false, Nodes: nodes, Dependencies: deps}
	}

	nodes := make([]api.NodeDTO, 0, len(m.nodes))
	for k, n := range m.nodes {
		nodes = append(nodes, m.nodeViewLocked(k, n))
	}
	sortNodeDTOs(nodes)
	return api.NodeSnapshotDTO{Observing: true, Nodes: nodes, Dependencies: deps}
}

// nodeViewLocked 生成带 reconc 的只读视图：快照必须与当前网络状态对账，
// 不能沿用内存里的旧 online。
func (m *nodePresenceManager) nodeViewLocked(k presenceNodeKey, n *presenceNode) api.NodeDTO {
	dto := api.NodeDTO{
		Network:         k.network,
		Domain:          k.domain,
		LastChangedAtMs: n.changedAt.UnixMilli(),
	}
	provider, pok := m.provider(k.network)
	state, sok := m.networkState(k.network)
	lw := m.links[k.network]

	switch {
	case !pok || !sok || lw == nil:
		dto.State = api.NodeStateUnknown
		dto.Reason = api.NodeReasonLinkUnavailable
	case state != "online":
		dto.State = api.NodeStateUnknown
		dto.Reason = api.NodeReasonLinkNotOnline
	case lw.established:
		// Watch 快照缺失的 domain 必须报 watch_failed，不能被 Session 视图里的旧
		// online 覆盖（否则会出现“快照不完整却仍显示在线”）。
		if n.state == api.NodeStateUnknown && n.reason == api.NodeReasonWatchFailed {
			dto.State = api.NodeStateUnknown
			dto.Reason = api.NodeReasonWatchFailed
			dto.LastError = n.lastError
			return dto
		}
		if ps, ok := provider.GetPresence(k.domain); ok {
			if ps.Online {
				dto.State = api.NodeStateOnline
				dto.IP = ps.IP
				dto.MAC = ps.Mac
			} else {
				dto.State = api.NodeStateOffline
			}
			return dto
		}
		if n.state == api.NodeStateOnline || n.state == api.NodeStateOffline {
			dto.State = n.state
			dto.IP = n.ip
			dto.MAC = n.mac
			return dto
		}
		dto.State = api.NodeStateUnknown
		dto.Reason = api.NodeReasonSubscribing
	case n.state == api.NodeStateUnknown && n.reason == api.NodeReasonWatchFailed:
		dto.State = api.NodeStateUnknown
		dto.Reason = api.NodeReasonWatchFailed
		dto.LastError = n.lastError
	default:
		dto.State = api.NodeStateUnknown
		dto.Reason = api.NodeReasonSubscribing
	}
	return dto
}

func (m *nodePresenceManager) dependencyDTOsLocked() []api.DependencyDTO {
	out := make([]api.DependencyDTO, 0, len(m.deps))
	for _, md := range m.deps {
		out = append(out, api.DependencyDTO{
			TunnelID:   md.dep.TunnelID,
			TunnelName: md.dep.TunnelName,
			Network:    md.dep.Network,
			Domain:     md.dep.Domain,
			Port:       md.dep.Port,
			Kind:       string(md.dep.Kind),
			Reason:     md.dep.Reason,
			Source:     md.source,
		})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].TunnelName != out[j].TunnelName {
			return out[i].TunnelName < out[j].TunnelName
		}
		if out[i].Network != out[j].Network {
			return out[i].Network < out[j].Network
		}
		return out[i].Domain < out[j].Domain
	})
	return out
}

func sortNodeDTOs(nodes []api.NodeDTO) {
	sort.Slice(nodes, func(i, j int) bool {
		if nodes[i].Network != nodes[j].Network {
			return nodes[i].Network < nodes[j].Network
		}
		return nodes[i].Domain < nodes[j].Domain
	})
}

//
// 工具函数
//

func chunkDomains(domains []string, size int) [][]string {
	if len(domains) == 0 {
		return nil
	}
	if size <= 0 {
		size = len(domains)
	}
	var chunks [][]string
	for start := 0; start < len(domains); start += size {
		end := start + size
		if end > len(domains) {
			end = len(domains)
		}
		chunks = append(chunks, domains[start:end])
	}
	return chunks
}

func redactPresenceError(err error) string {
	if err == nil {
		return ""
	}
	s := utils.RedactURL(err.Error())
	const maxLen = 200
	if len(s) > maxLen {
		s = s[:maxLen] + "..."
	}
	return s
}
