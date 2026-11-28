package vnet

import "time"

// NodePresence 是远端节点（flex domain）在 relay 上的注册状态快照。
// 该类型刻意与 flex 的 packet 类型解耦：控制面（api/plugins.api）只依赖本
// 中立视图，不 import flex 的内部协议包。
//
// 语义说明：
//   - Domain 是 relay 命名空间内归一化后的节点名；
//   - Online 只表示 relay 视角的注册状态，不代表目标服务端口可用；
//   - Version 是 relay 为单 domain 维护的迁移版本号，用于丢弃过期快照/事件；
//   - MAC 可能为空且可能变化，不可作为可信设备身份。
type NodePresence struct {
	Domain  string
	Online  bool
	IP      uint16
	Mac     string
	Version uint64
}

// PresenceNetwork 是虚拟网络的可选能力：按 domain 订阅一组远端节点的上下线。
//
// 实现方（netflex）约定：
//   - WatchPresence 返回的 states 是本次请求域名的当前状态快照，
//     快照与后续事件在 relay 侧原子衔接；
//   - 订阅生效后的迁移通过 SetPresenceHandler 注册的回调推送；
//   - 断线重连后由实现方自动重订阅，不需调用方感知；
//   - 回调在 flex dispatcher 的 cmd goroutine 上同步执行，必须非阻塞；
//   - UnwatchPresence 取消订阅意图；离线时允许返回错误（尽力而为）。
//
// 该接口是可选能力：调用方应通过类型断言判断网络实现是否支持。
type PresenceNetwork interface {
	WatchPresence(timeout time.Duration, domains ...string) ([]NodePresence, error)
	UnwatchPresence(timeout time.Duration, domains ...string) error
	SetPresenceHandler(fn func(NodePresence))
	GetPresence(domain string) (NodePresence, bool)
	ListPresence() []NodePresence
}
