package api

import (
	"net/http"

	"github.com/net-agent/remotework/utils"
)

// node-presence 能力声明与 WS 主题/事件常量。
// 该能力是 additive 的：protocol 仍为 3，旧客户端忽略 features 与 node 主题。
const (
	// FeatureNodePresence 表示 sidecar 实现了 GET /api/v1/nodes 与 WS node 主题。
	// 只有两者同时可用时才允许在 /status、hub.snapshot（及可选 ready 行）声明。
	FeatureNodePresence = "node-presence"

	// TopicNode 远端 Node 上下线观测的 WS 主题。
	TopicNode = "node"

	EventNodeSnapshot = "node.snapshot" // 全量权威快照（整体替换）
	EventNodePresence = "node.presence" // 增量状态迁移（按 network+domain upsert）
)

// NodeDTO.state 取值。
const (
	NodeStateOnline  = "online"
	NodeStateOffline = "offline"
	NodeStateUnknown = "unknown"
)

// NodeDTO.reason 取值（仅 unknown 携带）。
const (
	NodeReasonNotObserving    = "not_observing"
	NodeReasonLinkNotOnline   = "link_not_online"
	NodeReasonLinkUnavailable = "link_unavailable"
	NodeReasonSubscribing     = "subscribing"
	NodeReasonWatchFailed     = "watch_failed"
)

// DependencyDTO.kind 取值。
const (
	DependencyKindRemote      = "remote"
	DependencyKindSelf        = "self"
	DependencyKindUnsupported = "unsupported"
)

// DependencyDTO.reason 取值（仅 unsupported 携带）。
const (
	DependencyReasonVirtualIP     = "virtual_ip"
	DependencyReasonInvalidDomain = "invalid_domain"
	DependencyReasonMissingLink   = "missing_link"
)

// DependencyDTO.source 取值。
const (
	DependencySourceConfig  = "config"
	DependencySourceRuntime = "runtime"
)

// NodeDTO 单个远端 Node 的观测状态。
//
// 语义约束：
//   - 只有 link online 且该 link 的 Watch 已生效时才可能为 online/offline；
//   - link 不在线时必须是 unknown/link_not_online，避免把本机断网显示成远端离线；
//   - ip/mac 仅在 online 时携带，非 online 一律清空；
//   - lastChangedAtMs 为 sidecar 观测到的最近一次状态/字段变化时刻；
//     unknown/not_observing 时为 0。
type NodeDTO struct {
	Network         string `json:"network"`
	Domain          string `json:"domain"`
	State           string `json:"state"`
	Reason          string `json:"reason,omitempty"`
	IP              uint16 `json:"ip,omitempty"`
	MAC             string `json:"mac,omitempty"`
	LastChangedAtMs int64  `json:"lastChangedAtMs"`
	LastError       string `json:"lastError,omitempty"` // 仅 watch_failed，已脱敏
}

// DependencyDTO 一条 tunnel target 侧的 Node 依赖。
// 同一 (network, domain) 被多个 tunnel 引用时 Node 只出现一次、dependency 出现多条。
type DependencyDTO struct {
	TunnelID   string `json:"tunnelId"`
	TunnelName string `json:"tunnelName"`
	Network    string `json:"network"`
	Domain     string `json:"domain"`
	Port       uint16 `json:"port"`
	Kind       string `json:"kind"`
	Reason     string `json:"reason,omitempty"` // 仅 unsupported
	Source     string `json:"source"`           // config / runtime
}

// NodeSnapshotDTO 是 GET /api/v1/nodes 的 Data，也是 node.snapshot 的 data，
// 两者完全同构。
type NodeSnapshotDTO struct {
	Observing    bool            `json:"observing"`
	Nodes        []NodeDTO       `json:"nodes"`
	Dependencies []DependencyDTO `json:"dependencies"`
}

// emptyNodeSnapshot 返回空依赖图；降级模式与观测未激活时使用。
func emptyNodeSnapshot() NodeSnapshotDTO {
	return NodeSnapshotDTO{
		Nodes:        []NodeDTO{},
		Dependencies: []DependencyDTO{},
	}
}

// nodeBackend 返回后端可选的 Node 观测能力。
func (s *Server) nodeBackend() (NodeBackend, bool) {
	nb, ok := s.backend.(NodeBackend)
	return nb, ok
}

// getNodeSnapshot 读取快照；后端未实现 Node 能力时返回空依赖图。
func (s *Server) getNodeSnapshot() NodeSnapshotDTO {
	if nb, ok := s.nodeBackend(); ok {
		return nb.GetNodeSnapshot()
	}
	return emptyNodeSnapshot()
}

// observeNodes 驱动观测生命周期；后端不支持 Node 能力时为 no-op。
func (s *Server) observeNodes(observe bool) {
	if nb, ok := s.nodeBackend(); ok {
		nb.ObserveNodes(observe)
	}
}

// handleNodes GET /api/v1/nodes：当前 Node 快照（REST 兜底/调试）。
// 调用本接口不会激活观测；实时状态需订阅 WS node 主题。
func (s *Server) handleNodes(w http.ResponseWriter, r *http.Request) {
	snap := s.getNodeSnapshot()
	// 保证数组字段永远为 [] 而不是 null，客户端无需做空值分支
	if snap.Nodes == nil {
		snap.Nodes = []NodeDTO{}
	}
	if snap.Dependencies == nil {
		snap.Dependencies = []DependencyDTO{}
	}
	utils.WriteJSON(w, nil, snap)
}

// nodeSnapshot 生成 node 主题快照；后端不可用时退化为空依赖图。
func (s *Server) nodeSnapshot() NodeSnapshotDTO {
	snap := s.getNodeSnapshot()
	if snap.Nodes == nil {
		snap.Nodes = []NodeDTO{}
	}
	if snap.Dependencies == nil {
		snap.Dependencies = []DependencyDTO{}
	}
	return snap
}
