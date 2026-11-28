package api

import (
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/websocket"
)

// WS 心跳参数：服务端按 pingPeriod 发 ping，客户端超过 pongWait 未回 pong 即判定死连。
// writePump 仅在写消息时占用连接，写超时用 writeWait 兜底。
const (
	wsWriteWait  = 10 * time.Second
	wsPongWait   = 60 * time.Second
	wsPingPeriod = 30 * time.Second // 必须小于 wsPongWait
)

// 客户端发送缓冲区容量；溢出策略见 Broadcast 的 droppable 语义
const wsSendBufferSize = 256

// wsMaxClients 并发 WebSocket 客户端上限：控制面观察器面向单桌面端，
// 超限直接拒绝升级，避免无界连接消耗内存与广播扇出成本。
const wsMaxClients = 64

var upgrader = websocket.Upgrader{
	// Origin 为空（非浏览器客户端）直接允许；否则必须在白名单内
	CheckOrigin: func(r *http.Request) bool {
		origin := r.Header.Get("Origin")
		return origin == "" || allowedOrigins[origin]
	},
}

// Event 推送给客户端的事件信封。
// Topic/Seq 为 sidecar 协议 v2 新增（additive）：
// Topic 为事件主题（事件类型 "." 前缀），Seq 在主题内单调递增；
// 快照事件（*.snapshot）的 Seq 表示"本快照已覆盖 ≤ Seq 的全部增量事件"。
type Event struct {
	Type      string      `json:"type"`
	Timestamp int64       `json:"timestamp"`
	Topic     string      `json:"topic"`
	Seq       int64       `json:"seq"`
	Data      interface{} `json:"data"`
}

// topicOf 从事件类型提取主题（"." 前缀）
func topicOf(eventType string) string {
	if i := strings.IndexByte(eventType, '.'); i > 0 {
		return eventType[:i]
	}
	return eventType
}

// subscribeMsg 客户端发送的订阅消息。
// Topics 与 Events 互斥（同一条消息同时携带时 Topics 优先）：
//   - Topics：v2 主题订阅，按主题过滤并对每个主题回发 *.snapshot；空数组 = 退订全部
//   - Events：v1 事件类型过滤（保持兼容，不触发快照）；空数组 = 退订全部
//   - 两者都缺省：不改变现有订阅
type subscribeMsg struct {
	Action string   `json:"action"`
	Events []string `json:"events"`
	Topics []string `json:"topics"`
}

// resyncMsg 客户端请求主题级重同步（seq 空洞或本地状态异常时）；
// 服务端对每个主题重发快照（无论是否已订阅该主题）
type resyncMsg struct {
	Action string   `json:"action"`
	Topics []string `json:"topics"`
}

// snapshotter 生成指定主题的快照事件；返回 ok=false 表示主题不存在。
// 实现在 Server 侧（snapshot.go），由 readPump 在处理订阅/重同步时回调。
type snapshotter func(topic string) (eventType string, data interface{}, ok bool)

type WSHub struct {
	mu      sync.RWMutex
	clients map[*WSClient]struct{}
	log     *slog.Logger

	topicsMu sync.Mutex
	seqs     map[string]int64 // 主题 -> 已分配的最大序列号

	// 主题订阅者计数：驱动按需观测（当前只有 node 主题：0→1 激活、1→0 停止）。
	// 未发送订阅消息（topics=nil）的客户端不计入，因此不会因“接收全部事件”
	// 的兼容客户端而偷偷激活观测。
	topicCounts        map[string]int
	onTopicSubscribers func(topic string, count int)
}

type WSClient struct {
	hub    *WSHub
	conn   *websocket.Conn
	send   chan []byte
	kicked chan struct{} // 可靠事件投递失败时关闭，通知 writePump 断连
	// kickOnce 保证 kicked 只关闭一次：多个广播 goroutine 可同时命中满缓冲，
	// 无幂等保护时第二次 close 会 panic: close of closed channel 并打崩进程。
	kickOnce sync.Once

	mu     sync.RWMutex
	events map[string]bool // 事件类型过滤（v1 events 订阅），nil 表示不过滤
	topics map[string]bool // 主题过滤（v2 topics 订阅），nil 表示不过滤

	snapshotFn snapshotter // 由 Server 注入；nil 时 resync/topics 快照不生效
}

func NewWSHub(log *slog.Logger) *WSHub {
	return &WSHub{
		clients:     make(map[*WSClient]struct{}),
		log:         log,
		seqs:        make(map[string]int64),
		topicCounts: make(map[string]int),
	}
}

func (h *WSHub) addClient(c *WSClient) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.clients[c] = struct{}{}
}

// atCapacity 报告 hub 是否已达客户端上限
func (h *WSHub) atCapacity() bool {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return len(h.clients) >= wsMaxClients
}

// tryAddClient 在容量允许时登记客户端；超限返回 false（调用方负责关闭连接）
func (h *WSHub) tryAddClient(c *WSClient) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if len(h.clients) >= wsMaxClients {
		return false
	}
	h.clients[c] = struct{}{}
	return true
}

func (h *WSHub) removeClient(c *WSClient) {
	// 先复制主题集合（读取 c.mu），再进入 h.mu 临界区：
	// 广播路径是 h.mu.RLock → c.mu.RLock，反过来会形成锁序反转。
	c.mu.RLock()
	topics := make([]string, 0, len(c.topics))
	for t := range c.topics {
		topics = append(topics, t)
	}
	c.mu.RUnlock()

	h.mu.Lock()
	if _, ok := h.clients[c]; !ok {
		h.mu.Unlock()
		return
	}
	delete(h.clients, c)
	// 扇出全程持读锁（broadcast/sendSnapshot），此处写锁与其互斥，
	// 关闭 send 不会与推送交错
	close(c.send)
	changed := h.applyTopicDeltaLocked(nil, topics)
	cb := h.onTopicSubscribers
	h.mu.Unlock()

	notifyTopicChanges(cb, changed)
}

// applyTopicDeltaLocked 在 h.mu 临界区内增减主题订阅计数（added/removed 均为集合），
// 返回发生 0↔1 边界跃迁的主题 -> 新计数。调用方负责解锁与回调。
//
// 只在“首个订阅者出现/最后一个订阅者消失”时回调：多客户端订阅同一主题时
// 不应重复激活观测（否则每次新增订阅者都会触发一次 Observe(true)）。
func (h *WSHub) applyTopicDeltaLocked(added, removed []string) map[string]int {
	changed := make(map[string]int)
	for _, t := range added {
		before := h.topicCounts[t]
		h.topicCounts[t] = before + 1
		if before == 0 {
			changed[t] = 1
		}
	}
	for _, t := range removed {
		before := h.topicCounts[t]
		if before <= 1 {
			delete(h.topicCounts, t)
			if before == 1 {
				changed[t] = 0
			}
			continue
		}
		h.topicCounts[t] = before - 1
	}
	return changed
}

func notifyTopicChanges(cb func(topic string, count int), changed map[string]int) {
	if cb == nil {
		return
	}
	for topic, count := range changed {
		cb(topic, count)
	}
}

// noteTopicChange 在客户端主题订阅集全量替换后更新计数。
// 调用方不得持有 c.mu/h.mu；old/new 为 nil 表示“不过滤”。
func (h *WSHub) noteTopicChange(oldSet, newSet map[string]bool) {
	if h == nil {
		return
	}
	added := make([]string, 0, len(newSet))
	removed := make([]string, 0, len(oldSet))
	for t := range newSet {
		if oldSet == nil || !oldSet[t] {
			added = append(added, t)
		}
	}
	for t := range oldSet {
		if newSet == nil || !newSet[t] {
			removed = append(removed, t)
		}
	}

	h.mu.Lock()
	changed := h.applyTopicDeltaLocked(added, removed)
	cb := h.onTopicSubscribers
	h.mu.Unlock()

	notifyTopicChanges(cb, changed)
}

// Broadcast 广播可靠事件（生命周期/状态类）：客户端缓冲区满时踢掉该客户端
// （断连重连后走快照+增量恢复），保证事件不静默丢失。
func (h *WSHub) Broadcast(eventType string, data interface{}) {
	h.broadcast(eventType, data, false)
}

// BroadcastDroppable 广播可丢弃事件（计数器/速率类 stats）：
// 客户端缓冲区满时丢弃该条，客户端可等下一 tick 的全量 stats 补齐。
func (h *WSHub) BroadcastDroppable(eventType string, data interface{}) {
	h.broadcast(eventType, data, true)
}

func (h *WSHub) broadcast(eventType string, data interface{}, droppable bool) {
	// 无客户端时零成本返回：避免高频 stats 事件的无意义序列化
	if !h.hasClients() {
		return
	}

	topic := topicOf(eventType)
	evt := Event{
		Type:      eventType,
		Timestamp: time.Now().UnixMilli(),
		Topic:     topic,
		Seq:       h.nextSeq(topic),
		Data:      data,
	}
	buf, err := json.Marshal(evt)
	if err != nil {
		h.log.Error("marshal event failed", "err", err)
		return
	}

	// 整个扇出持读锁，保证 removeClient 与推送不会交错
	// （推送均为非阻塞操作，不会长时间持锁）
	h.mu.RLock()
	defer h.mu.RUnlock()
	for c := range h.clients {
		if !c.isSubscribed(eventType, topic) {
			continue
		}
		select {
		case c.send <- buf:
		default:
			if droppable {
				continue // stats 类允许丢旧补新
			}
			h.kickLocked(c)
		}
	}
}

// hasClients 报告当前是否有已登记的客户端
func (h *WSHub) hasClients() bool {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return len(h.clients) > 0
}

// kickLocked 踢掉慢客户端：关闭 kicked 通知 writePump 主动断开连接。
// 调用方必须持有 h.mu（读锁即可）。关闭动作由 kickOnce 保护——
// 多个广播者并发命中同一慢客户端的满缓冲时，只有第一个真正 close。
// 测试路径构造的 WSClient 可能没有 kicked channel，直接跳过关闭。
func (h *WSHub) kickLocked(c *WSClient) {
	c.kickOnce.Do(func() {
		if c.kicked != nil {
			close(c.kicked)
		}
		h.log.Warn("ws client kicked: send buffer full on reliable event")
	})
}

// nextSeq 分配主题内单调递增的序列号
func (h *WSHub) nextSeq(topic string) int64 {
	h.topicsMu.Lock()
	defer h.topicsMu.Unlock()
	h.seqs[topic]++
	return h.seqs[topic]
}

// sendSnapshot 向单个客户端发送主题快照。
// 先登记订阅（readPump 内）再发快照，且 Seq 必须在采集【前】读取：
// 采集期间广播的增量事件 Seq 一定大于快照 Seq，客户端据此保留（而非丢弃）这些事件，
// 配合幂等应用即可收敛；快照事件的 Seq 表示"本快照已覆盖 ≤ Seq 的全部增量事件"。
func (h *WSHub) sendSnapshot(c *WSClient, topic string) {
	if c.snapshotFn == nil {
		return
	}

	h.topicsMu.Lock()
	seq := h.seqs[topic]
	h.topicsMu.Unlock()

	eventType, data, ok := c.snapshotFn(topic)
	if !ok {
		return
	}

	evt := Event{
		Type:      eventType,
		Timestamp: time.Now().UnixMilli(),
		Topic:     topic,
		Seq:       seq,
		Data:      data,
	}
	buf, err := json.Marshal(evt)
	if err != nil {
		h.log.Error("marshal snapshot failed", "topic", topic, "err", err)
		return
	}

	h.mu.RLock()
	defer h.mu.RUnlock()
	if _, ok := h.clients[c]; !ok {
		return
	}
	select {
	case c.send <- buf:
	default:
		// 快照属可靠投递：发不出去说明客户端已跟不上，踢掉让其重连重来
		h.kickLocked(c)
	}
}

// CloseAll 关闭所有客户端连接
func (h *WSHub) CloseAll() {
	h.mu.RLock()
	clients := make([]*WSClient, 0, len(h.clients))
	for c := range h.clients {
		clients = append(clients, c)
	}
	h.mu.RUnlock()

	for _, c := range clients {
		if c.conn != nil {
			c.conn.Close()
		}
	}
}

func (c *WSClient) isSubscribed(eventType, topic string) bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	// topics 过滤优先（v2）；events 过滤兜底（v1）；都为 nil 表示接收全部
	if c.topics != nil {
		return c.topics[topic]
	}
	if c.events != nil {
		return c.events[eventType]
	}
	return true
}

// setTopics 全量替换主题订阅集（v2）；设置后 events 过滤失效。
// 返回本次需要回发快照的主题（新增的订阅项）。
func (c *WSClient) setTopics(topics []string) []string {
	set := make(map[string]bool, len(topics))
	for _, t := range topics {
		set[t] = true
	}
	c.mu.Lock()
	old := c.topics
	c.topics = set
	c.events = nil
	c.mu.Unlock()

	// 订阅者计数变化必须覆盖“接收全部（topics=nil）→ 显式订阅”的路径：
	// node 主题 0→1 时激活观测。
	if c.hub != nil {
		c.hub.noteTopicChange(old, set)
	}

	// 旧订阅为 nil（接收全部）时所有主题都视作"新增"，需要快照以建立基线
	var added []string
	for t := range set {
		if old == nil || !old[t] {
			added = append(added, t)
		}
	}
	return added
}

// setEvents 全量替换事件类型订阅集（v1 兼容路径）；设置后 topics 过滤失效。
// 从 topics 切到 events 时同步退出主题计数（可能触发 node 观测停止）。
func (c *WSClient) setEvents(events []string) {
	set := make(map[string]bool, len(events))
	for _, e := range events {
		set[e] = true
	}
	c.mu.Lock()
	old := c.topics
	c.events = set
	c.topics = nil
	c.mu.Unlock()

	if c.hub != nil {
		c.hub.noteTopicChange(old, nil)
	}
}

// wsAuthorized 校验 WebSocket 访问凭证：
// 兼容 webview 的 ?token=（无法自定义请求头）与标准 Authorization: Bearer。
// token 为空（standalone 模式）时直接放行。
func (s *Server) wsAuthorized(r *http.Request) bool {
	if s.token == "" {
		return true
	}
	if token := r.URL.Query().Get("token"); token != "" && secureEqual(token, s.token) {
		return true
	}
	if auth := r.Header.Get("Authorization"); strings.HasPrefix(auth, "Bearer ") {
		if secureEqual(strings.TrimPrefix(auth, "Bearer "), s.token) {
			return true
		}
	}
	return false
}

// handleWebSocket 处理 WebSocket 连接升级
func (s *Server) handleWebSocket(w http.ResponseWriter, r *http.Request) {
	if !s.wsAuthorized(r) {
		writeError(w, http.StatusUnauthorized, errors.New("unauthorized"))
		return
	}
	// 升级前先做容量预检：超限返回明确错误，避免先接管连接再关闭
	if s.wsHub.atCapacity() {
		writeError(w, http.StatusServiceUnavailable, errors.New("too many websocket clients"))
		return
	}

	conn, err := upgrader.Upgrade(w, r, nil)
	if err != nil {
		s.log.Error("websocket upgrade failed", "err", err)
		return
	}

	client := &WSClient{
		hub:        s.wsHub,
		conn:       conn,
		send:       make(chan []byte, wsSendBufferSize),
		kicked:     make(chan struct{}),
		snapshotFn: s.snapshotOf,
	}
	// 预检与登记之间可能有并发连接，登记失败时关闭连接（严格上限）
	if !s.wsHub.tryAddClient(client) {
		s.log.Warn("ws client rejected: hub at capacity")
		conn.Close()
		return
	}

	go s.wsWritePump(client)
	go s.wsReadPump(client)
}

// wsReadPump 读取客户端订阅/重同步指令；未发送任何订阅消息时接收全部事件
func (s *Server) wsReadPump(c *WSClient) {
	defer func() {
		s.wsHub.removeClient(c)
		c.conn.Close()
	}()

	c.conn.SetReadLimit(4096)
	c.conn.SetReadDeadline(time.Now().Add(wsPongWait))
	c.conn.SetPongHandler(func(string) error {
		c.conn.SetReadDeadline(time.Now().Add(wsPongWait))
		return nil
	})

	for {
		_, msg, err := c.conn.ReadMessage()
		if err != nil {
			return
		}

		var sub subscribeMsg
		if json.Unmarshal(msg, &sub) != nil {
			continue
		}
		switch sub.Action {
		case "subscribe":
			if sub.Topics != nil {
				// 先登记订阅再发快照：快照生成后发生的事件都会经正常广播送达
				for _, topic := range c.setTopics(sub.Topics) {
					s.wsHub.sendSnapshot(c, topic)
				}
			} else if sub.Events != nil {
				c.setEvents(sub.Events)
			}
		case "resync":
			for _, topic := range sub.Topics {
				s.wsHub.sendSnapshot(c, topic)
			}
		}
	}
}

// wsWritePump 将事件写入 WebSocket 连接，并周期发送 ping 保活
func (s *Server) wsWritePump(c *WSClient) {
	ticker := time.NewTicker(wsPingPeriod)
	defer func() {
		ticker.Stop()
		c.conn.Close()
	}()

	for {
		select {
		case msg, ok := <-c.send:
			if !ok {
				return // removeClient 关闭 send，连接已由 readPump 侧关闭
			}
			c.conn.SetWriteDeadline(time.Now().Add(wsWriteWait))
			if err := c.conn.WriteMessage(websocket.TextMessage, msg); err != nil {
				return
			}
		case <-ticker.C:
			c.conn.SetWriteDeadline(time.Now().Add(wsWriteWait))
			if err := c.conn.WriteMessage(websocket.PingMessage, nil); err != nil {
				return
			}
		case <-c.kicked:
			// 可靠事件投递失败：主动断连，客户端重连后走快照+增量恢复
			c.conn.WriteControl(websocket.CloseMessage, nil, time.Now().Add(time.Second))
			return
		}
	}
}
