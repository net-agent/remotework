package configv2

import (
	"strconv"
	"strings"
)

// NodeDependencyKind 描述一条 tunnel target 与服务依赖的远端 Node 的关系。
//
// 只有 target 侧会产生依赖：listen 侧的 host 在 flex 运行时被忽略（只取 port），
// 把 listen 算进来会制造出配置里并不存在的依赖。
type NodeDependencyKind string

const (
	// NodeDependencyRemote：target 是合法远端 domain，可纳入 presence 观测。
	NodeDependencyRemote NodeDependencyKind = "remote"
	// NodeDependencySelf：target 指向本机 Node（local/localhost/links[alias].as）。
	NodeDependencySelf NodeDependencyKind = "self"
	// NodeDependencyUnsupported：target 无法按 domain 订阅（虚拟 IP/非法 domain/link 缺失）。
	NodeDependencyUnsupported NodeDependencyKind = "unsupported"
)

// NodeDependency 的 unsupported 原因。
const (
	NodeDependencyReasonVirtualIP     = "virtual_ip"
	NodeDependencyReasonInvalidDomain = "invalid_domain"
	NodeDependencyReasonMissingLink   = "missing_link"
)

// NodeDependency 是从 canonical config 推导出的一条远端 Node 依赖。
// Tiny 结构、纯数据，供控制面观测层构建依赖图与 Watch 列表。
type NodeDependency struct {
	TunnelID   string
	TunnelName string
	Network    string // target vtcp 端点使用的 link alias
	Domain     string // 归一化 domain；self 为本机 as；unsupported 为原始 host
	Port       uint16 // target 端口
	Kind       NodeDependencyKind
	Reason     string // 仅 unsupported 携带
}

// DeriveNodeDependencies 从 canonical config 推导全部 Node 依赖。
//
// 规则（与需求 §7.2 一致）：
//  1. target 不是 vtcp：不产生依赖；
//  2. target alias 不在可用 links 中：unsupported/missing_link；
//  3. target host 为 local/localhost 或等于 links[alias].as（忽略大小写）：
//     self，不产生 Node；
//  4. target host 为纯数字：它是 dialer 语义下的虚拟 IP，不是 domain：
//     unsupported/virtual_ip；
//  5. 不满足 flex domain 规则：unsupported/invalid_domain；
//  6. 其余为 remote，NodeRef = (alias, lower(host))。
//
// 绝不从 listen 推导依赖。坏项在 LoadAndCheck 阶段已被剔除，本函数只看到
// 校验后保留的 links/tunnels。
func DeriveNodeDependencies(cfg *CanonicalConfig) []NodeDependency {
	if cfg == nil {
		return nil
	}
	out := make([]NodeDependency, 0, len(cfg.Tunnels))
	for _, t := range cfg.Tunnels {
		if dep, ok := DeriveTunnelNodeDependency(cfg, t); ok {
			out = append(out, dep)
		}
	}
	return out
}

// DeriveTunnelNodeDependency 推导单条 tunnel 的 target 侧 Node 依赖；
// 返回 ok=false 表示该 tunnel 不产生依赖（target 不是 vtcp）。
func DeriveTunnelNodeDependency(cfg *CanonicalConfig, t TunnelSpec) (NodeDependency, bool) {
	target := t.Target
	if target.Kind != EndpointVNet {
		return NodeDependency{}, false
	}

	rawHost := strings.TrimSpace(target.VHostname)
	host := normalizeDependencyDomain(rawHost)
	dep := NodeDependency{
		TunnelID:   t.ID,
		TunnelName: t.Name,
		Network:    target.Alias,
		// unsupported 条目对外保留原始 host；remote/self 在下面统一改写为归一化值。
		Domain: rawHost,
		Port:   parseDependencyPort(target.Port),
		Kind:   NodeDependencyRemote,
	}

	var link LinkSpec
	linkOK := false
	if cfg != nil {
		link, linkOK = cfg.Links[target.Alias]
	}
	if !linkOK {
		dep.Kind = NodeDependencyUnsupported
		dep.Reason = NodeDependencyReasonMissingLink
		return dep, true
	}

	dep.Domain = host
	if host == "local" || host == "localhost" ||
		(link.As != "" && host == normalizeDependencyDomain(link.As)) {
		dep.Kind = NodeDependencySelf
		dep.Domain = normalizeDependencyDomain(link.As)
		if dep.Domain == "" {
			dep.Domain = host
		}
		return dep, true
	}

	// flex dialer 对纯数字 host 走虚拟 IP 语义（无论是否落在 uint16 范围），
	// 这类 target 无法按 domain 订阅 presence。
	if isAllDigits(host) {
		dep.Kind = NodeDependencyUnsupported
		dep.Reason = NodeDependencyReasonVirtualIP
		dep.Domain = rawHost
		return dep, true
	}

	if !IsFlexDomain(host) {
		dep.Kind = NodeDependencyUnsupported
		dep.Reason = NodeDependencyReasonInvalidDomain
		dep.Domain = rawHost
		return dep, true
	}

	return dep, true
}

// IsFlexDomain 判断归一化后的 domain 是否满足 flex 的节点命名规则
// （与 flex/v4/internal/domain.Normalize 保持一致）：
// 非空、≤63 字节、字符集 [a-z0-9_-]、首尾不是 '-'/'_'、不是 local/localhost。
func IsFlexDomain(domain string) bool {
	if domain == "" || len(domain) > 63 {
		return false
	}
	if domain == "local" || domain == "localhost" {
		return false
	}
	if domain[0] == '-' || domain[0] == '_' ||
		domain[len(domain)-1] == '-' || domain[len(domain)-1] == '_' {
		return false
	}
	for _, c := range domain {
		if (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '-' || c == '_' {
			continue
		}
		return false
	}
	return true
}

// ListenHostMismatch 描述一条语义可疑的 vtcp listen：host 与 links[alias].as 不一致。
// 运行时只读取 listen 的 port，host 被丢弃；这里仅用于启动告警（非校验）。
type ListenHostMismatch struct {
	TunnelName string
	Alias      string
	ListenHost string
	LocalAs    string
}

// ListenHostMismatches 返回 host 与 link 本机 as 不一致的 vtcp listen 列表。
// 故意不做成 ValidationError：该配置“能跑但语义易误导”，拒绝会破坏既有配置；
// 需求 D10 允许“一条校验或至少一条警告”，这里提供警告数据，由 cmd 输出。
func ListenHostMismatches(cfg *CanonicalConfig) []ListenHostMismatch {
	if cfg == nil {
		return nil
	}
	var out []ListenHostMismatch
	for _, t := range cfg.Tunnels {
		if t.Listen.Kind != EndpointVNet {
			continue
		}
		link, ok := cfg.Links[t.Listen.Alias]
		if !ok || link.As == "" {
			continue
		}
		if strings.EqualFold(t.Listen.VHostname, link.As) {
			continue
		}
		out = append(out, ListenHostMismatch{
			TunnelName: t.Name,
			Alias:      t.Listen.Alias,
			ListenHost: t.Listen.VHostname,
			LocalAs:    link.As,
		})
	}
	return out
}

func normalizeDependencyDomain(s string) string {
	return strings.ToLower(strings.TrimSpace(s))
}

func parseDependencyPort(s string) uint16 {
	v, err := strconv.ParseUint(strings.TrimSpace(s), 10, 16)
	if err != nil {
		return 0
	}
	return uint16(v)
}

func isAllDigits(s string) bool {
	if s == "" {
		return false
	}
	for _, c := range s {
		if c < '0' || c > '9' {
			return false
		}
	}
	return true
}
