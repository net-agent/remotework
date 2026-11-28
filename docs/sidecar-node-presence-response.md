# Sidecar 节点上下线（Node Presence）需求响应

> 对应需求：`remotework-desktop/docs/SIDECAR_NODE_PRESENCE.md`（2026-10-26 Draft）
> 响应方：remotework agent / sidecar
> 状态：**已实现**（工作区改动，待评审合并）
> sidecar 协议版本：**3（未升级）**
> 代码基线：`b93e2f6` + 本次改动
> 日期：2026-11-04

## 1. 结论

需求**可行且合理**，已按文档实现。核心判断依据：

- 文档假设的 flex 能力在 `flex/v4 v4.0.0` 中已经成立：`node.Session.Watch/Unwatch`、`SetPresenceHandler`、`GetPresence/ListPresence`，且 `Session` 已实现断线重连后的自动重订阅与视图 reconcile（per-domain version、跨连接权威重置）。
- 本需求全部为 additive：新增 `/api/v1/nodes`、WS `node` 主题与 `features` 字段，`protocol` 保持 **3**，不触碰现有 `/status`、`/networks`、`/services`、`/streams` 语义。
- 观测状态与 link 状态解耦：link 不在线时只报 `unknown/link_not_online`，不会把本机断网误报为远端离线。

## 2. §13 逐项确认

| # | 需求问题 | 结论 |
|---|----------|------|
| 1 | 接受 `features: ["node-presence"]` + protocol 保持 3 | ✅ 接受并实现。`/status`、`hub.snapshot` 携带 `features`；`ready` 行 **MAY** 携带（已附带，Host 忽略未知字段）。protocol 仍为 3 |
| 2 | 接受 `/api/v1/nodes` 与 WS `node` 的 DTO 形状 | ✅ 原样实现：`observing` / `nodes` / `dependencies` / `kind` / `reason` / `source` 与文档一致 |
| 3 | 接受“首个订阅激活、最后一个退订停止”的观测生命周期 | ✅ 已实现，未退化为“首次激活后保持到进程退出”。订阅者计数覆盖 `setTopics`、topics→events 切换、空数组、连接断开；`resync`/REST 不激活 |
| 4 | 接受“只从 target vtcp 推导、listen 不产生依赖、self/VIP/invalid 不产生 Node” | ✅ 已实现，规则集中在 `configv2/nodes.go`，并有单测覆盖 |
| 5 | 动态挂载纳入依赖图但不写配置文件 | ✅ 已实现：`POST /tunnels` 成功进入 Running 后加入 `source=runtime`；卸载时移除（若 `tunnel/<name>` 被卸载）；不写配置 |
| 6 | 是否随需求补 `listen` host == `as` 校验 | ⚠️ 本次**只做启动告警，不做硬校验**。理由见 §5.1；符合文档“增加一条校验或至少一条警告”的备选 |
| 7 | 字段命名/语义调整需在合并前告知 | ✅ 未调整字段名与语义；与需求 §5.4 完全一致 |
| 8 | 合并后提供可用 ref/版本用于桌面端 pin | 合并后由 tag-driven release 提供版本标签；当前实现基线为 `b93e2f6` + 本次工作区改动，可用于本地联调 |

## 3. 实现概览

### 3.1 数据流

```
canonical config ──► configv2.DeriveNodeDependencies ──► plugins/api/presence.Manager
                                                           │
runtime POST /tunnels ─────────────────────────────────────┤
                                                           │
netflex.TopicState ──► Manager.OnNetworkState              │
                                                           │
flex Session.Watch/Unwatch ◄── Watch goroutine ────────────┤
flex Session.SetPresenceHandler ──► Manager.OnPresence     │
                                                           ▼
                                   api.NodeBackend.GetNodeSnapshot / ObserveNodes（可选）
                                                           │
                                              api.Server ──► REST /nodes + WS node
```

### 3.2 主要落点

| 层 | 文件 | 内容 |
|----|------|------|
| 配置推导 | `configv2/nodes.go` | `DeriveNodeDependencies` / `DeriveTunnelNodeDependency`：只读 target；分类 `remote`/`self`/`unsupported`；flex domain 校验；`ListenHostMismatches` 告警数据 |
| 虚拟网络能力 | `vnet/presence.go`、`vnet/flex.go` | 中立 `NodePresence` / `PresenceNetwork` 接口；`flexNetwork` 适配 `Session.Watch/Unwatch/SetPresenceHandler/GetPresence/ListPresence`，不向 `api` 泄漏 `flex/packet` |
| 观测管理器 | `plugins/api/presence.go` | 依赖图、观测生命周期、按 link 分组 Watch、255 分批、快照 reconcile、退避重试、generation 丢弃过期结果、runtime 依赖增删 |
| 控制面契约 | `api/nodes.go`、`api/dto.go`、`api/handlers.go`、`api/snapshot.go`、`api/server.go`、`api/websocket.go` | `NodeDTO`/`DependencyDTO`/`NodeSnapshotDTO`；可选 `api.NodeBackend` 能力；`GET /nodes`；`node` 主题；`features`；WS 订阅者 0↔1 边界计数 |
| 装配 | `plugins/api/api.go`、`cmd/main.go`、`cmd/handshake.go` | 注入 canonical config；转发 `network.state` 与 tunnel 卸载事件；manager 停止先于 API/WS 关闭；ready 行 `features` |
| 文档 | `api/README.md`、`docs/tauri-sidecar-protocol.md` | REST/WS 契约、DTO、feature 声明与兼容说明 |

## 4. 行为要点

### 4.1 能力声明

`GET /api/v1/status` 与 `hub.snapshot` 的 `features` 为 `["node-presence"]`；`ready` 行也携带（additive）。声明该 feature 的前提是 `/nodes` 与 `node` 主题同时可用——本实现的 `plugins/api` 后端实现了可选 `api.NodeBackend` 接口，因此 agent 构建始终声明；未实现该接口的自定义 Backend 不会被误声明。降级模式（配置整体不可解析）仍声明 feature，`/nodes` 返回空依赖图。

### 4.2 推导规则

- 只看 `Tunnel.Target`；`Listen` 的 host 完全忽略，`target` 为 `tcp://` / `socks5://` 时不产生依赖。
- target 为 `vtcp://vhost.alias:port`：
  - alias 不存在 → `unsupported/missing_link`；
  - vhost 为 `local`/`localhost` 或等于 `links[alias].as`（忽略大小写）→ `self`，domain 为小写本机 `as`；
  - vhost 为纯数字 → `unsupported/virtual_ip`（flex dialer 的虚拟 IP 语义，不能按 domain 订阅）；
  - 不满足 flex domain 规则 → `unsupported/invalid_domain`；
  - 其余 → `remote`，NodeRef = `(alias, lower(vhost))`。
- unsupported 条目保留原始 host 作为 `domain`；remote/self 统一小写。
- 同一 `(network, domain)` 的 Node 去重；dependency 按 tunnel 保留多条。

### 4.3 观测生命周期

1. `WSHub` 维护主题订阅者计数，只在 **0→1** 时调用 `Backend.ObserveNodes(true)`，**1→0** 时调用 `false`；多客户端订阅同一主题不会重复激活。
2. 激活时 manager 同步置 `observing=true`、初始化 Node 状态（`link_not_online` / `subscribing` / `link_unavailable`），先广播一条基线 `node.snapshot`，再异步对每个有依赖的 link 发起 Watch。
3. 停用时 manager 递增 generation、关闭观测 done channel、停止重试、尽力 `Unwatch`、把 Node 置 `unknown/not_observing`，不主动断开 link。
4. Watch 结果应用前校验 generation 与 link 在线状态；过期结果、link 非在线期间的结果一律丢弃。
5. `Unwatch` 是异步的，执行前会重新确认 domain 仍不需要观测，避免“停止后立即重新订阅”被旧退订误删。

### 4.4 Node 状态与优先级

- `online`：link 在线、Watch 已生效、relay 快照/事件表示已注册；
- `offline`：link 在线、Watch 已生效、relay 明确未注册；
- `unknown`：其余情况，看 `reason`。

`reason` 优先级与需求一致：`link_unavailable` > `link_not_online` > `watch_failed` > `subscribing`。非 `online` 时 `ip`/`mac` 一律清空；`lastChangedAtMs` 在 `not_observing` 时为 0。

### 4.5 Watch 与重试

- 每个 link 一组 Watch，按 domain 排序后每 255 个一批；同一 link 在正常观测期内保持 single-flight。
- Watch 快照缺少某个请求 domain 时，该 Node 置 `unknown/watch_failed` 并触发该 link 重试，不沿用旧 `online`。
- 失败按指数退避重试：1s 起、上限 60s；link 恢复在线时唤醒等待并重置退避；link `closed` / 网络不可用时取消重试。
- 日志按 link 的失败状态限流（首次失败 warn，成功复位），不会每次重试刷屏。
- Watch 期间依赖图新增 domain 时，会在本轮结束后用新集合重新订阅。

### 4.6 快照与事件

- `GET /nodes` 与 `node.snapshot` 的 Data 完全同构；生成时与 `GetAllNetworkState()` 的 link 状态对账，不沿用旧内存状态。
- `node.presence` 只推送字段有变化的 Node；客户端按 `(network, domain)` upsert。
- 依赖图变化（runtime 挂载/卸载）只通过 `node.snapshot` 表达；新增 Node 的 snapshot 先于其 presence。
- 事件走 `WSHub.Broadcast`（可靠事件）：慢客户端缓冲满时断连，客户端重连后由 snapshot 恢复，不会静默丢迁移。

### 4.7 动态挂载

- `POST /api/v1/links` 成功只登记 alias/as，不产生 Node；后续挂载的 tunnel 再建立依赖。
- `POST /api/v1/tunnels` 成功进入 Running 后才加入依赖图；失败不加入。
- runtime tunnel 卸载（`tunnel/<name>` 被 unload）时移除依赖；若该 `(network, domain)` 不再被任何 tunnel 引用，同时移除 Node 并尽力 Unwatch。
- 静态配置依赖不随 tunnel 插件的运行状态增删；不写配置文件。

### 4.8 关闭

- API 插件 cleanup 先停止 presence pump；`server.Stop()` 内部先调 `ObserveNodes(false)`（停止 Watch 意图与重试、`observing=false`），再关闭 WS；最后 `manager.Stop()` 等待后台 goroutine 收尾。
- `manager.Stop` 有等待上限（5s）；卡住的 flex `Watch` 最终受其内部超时约束返回，不会泄漏 channel 或向已关闭 channel 发送。

## 5. 偏差与说明

### 5.1 D10（listen host == as）只告警、不硬校验

需求 D10 建议“增加一条校验，或至少一条警告”。本次选择**启动警告**：

- 触发点：`cmd.runAgent` 在配置加载后调用 `configv2.ListenHostMismatches`，逐条输出 warn，包含 tunnel、alias、listenHost、localAs；
- 不做成 `ValidationError` 的原因：`listen` 的 host 在运行时本来就被忽略（只取 port），既有配置可能“能跑”但这种写法确实误导。如果直接拒绝，会把纯展示语义的差异升级为 breaking 配置变更，超出本 API 需求范围；需求本身也允许“至少一条警告”。
- `/nodes` 与 presence 从不读取 listen host，不受该选择影响。

若评审认为应硬校验，可在 `configv2.validateTunnelEndpoint` 增加一条规则并作为独立变更发布。

### 5.2 presence 不做 50ms 合并窗口

需求允许“50ms 窗口内合并多个 Node 的变化”，但不是强制。本实现选择**变化即发**：presence 事件频率低，立即发送更满足验收 #4（≤100ms），也避免引入额外的定时器与关闭期清理成本。客户端仍应按 upsert 处理。

### 5.3 订阅激活时可能收到两条 `node.snapshot`

为保证任何 `node.presence` 之前至少有一条全量基线，manager 在观测激活时会先同步广播一条 `node.snapshot`；随后 WebSocket 订阅路径按既有 `snapshot-on-subscribe` 语义还会回发一次同构快照。两条均为全量替换、幂等，客户端按 `seq` 应用即可。若桌面端希望严格只收一条，可在后续把激活基线与订阅快照合并（不影响当前正确性）。

### 5.4 `features` 在 `ready` 行为可选字段

需求 §5.1 将 `ready.features` 列为 MAY；本实现附带，Host 未适配也不影响握手。协议版本保持 3。

### 5.5 观测激活会触发 idle link 懒连接

与需求 §6.2/§6.3 一致：首次 Watch 不等待 `online`，对 idle link 直接发起 Watch 以触发懒连接。stop 观测不会断开 link，不影响 tunnel 数据面。

## 6. 验收标准对照（需求 §10）

| # | 验收项 | 结果 |
|---|--------|------|
| 1 | 推导正确（§7.3 配置） | ✅ 单测覆盖 remote/self/VIP/invalid/missing_link/listen 忽略；`/nodes` 只产生应有 Node |
| 2 | 未观测不产生副作用 | ✅ `observing=false`、Node `unknown/not_observing`；无 Watch、无懒连接 |
| 3 | 订阅即快照；每 link 一组 Watch、>255 分批 | ✅ 单测验证 300 domain 分为 255 + 45 两次 Watch |
| 4 | 上下线实时 | ✅ presence 事件在回调内立即更新并广播（无 50ms 延迟） |
| 5 | link 离线不误报 | ✅ `network.state` 非在线同步置 `unknown/link_not_online`；Watch 结果在 link 非在线时丢弃 |
| 6 | 旧 relay 降级 | ✅ Watch 失败置 `unknown/watch_failed` + 脱敏 `lastError`；指数退避；link/tunnel 不重启 |
| 7 | 动态挂载 | ✅ 成功后才加依赖；Node 出现/状态 unknown；观测激活且 link 在线时 Watch 包含新 domain |
| 8 | 边界项 | ✅ self/VIP/invalid/missing_link 不产生 Node/Watch；reason 正确 |
| 9 | 可靠性 | ✅ 可靠事件走 `Broadcast`；慢客户端断连重连 + snapshot 恢复 |
| 10 | 安全 | ✅ 复用 token/Origin/Host；DTO 不含 authcode/authRef/userinfo/原始 URL；`lastError` 脱敏 |
| 11 | 兼容性 | ✅ protocol 保持 3；旧桌面端不订阅 `node` 不受影响；新桌面端按 `features` 门控 |
| 12 | 资源与关闭 | ✅ manager Stop 停止重试/等待 Watch、Unwatch；API Stop 先停观测再关 WS；无向已关闭 channel 发送 |

## 7. 测试与验证

已执行：

```bash
gofmt -w <changed files>
go build ./...
go test ./...
go vet ./...
go test -race ./api ./plugins/api ./configv2 ./vnet
```

新增测试：

| 文件 | 覆盖 |
|------|------|
| `configv2/nodes_test.go` | target 推导、self/local/VIP/invalid/missing_link、listen 忽略、domain 规则、listen host mismatch |
| `plugins/api/presence_test.go` | 未观测无副作用、Watch 快照/增量、link 离线不误报、Watch 失败脱敏、缺失 domain 重试、255 分批、generation 丢弃旧结果、runtime tunnel/link 生命周期、新 domain 追加、snapshot 先于 presence |
| `api/nodes_test.go` | `/status` + `hub.snapshot` features、`/nodes` 不激活观测、空数组序列化、`node` 订阅激活/退订/断连、多客户端计数、resync/events 不激活 |
| `plugins/api/wiring_test.go` | 真实 kernel 装载 api 插件，验证 `/status` feature、`/nodes` 依赖推导与卸载清理 |

## 8. 桌面端对接要点（与需求 §11 一致）

1. 用 `status.features?.includes("node-presence")` 门控；不要用超时探测。
2. WS 连接后订阅 `["hub","network","service","stream","node"]`（仅 feature 可用时加 `node`）。
3. `node.snapshot` 整体替换 `nodes` + `dependencies`；`node.presence` 按 `(network, domain)` upsert。
4. 维护 `node` 主题 `seq`；空洞发 `resync`；不要轮询 `/nodes`。
5. `unknown` 由 `reason` 区分展示：`not_observing`（未观测）/`link_not_online`（本机网络未连接）/`link_unavailable`（link 不可用）/`subscribing`（检测中）/`watch_failed`（无法订阅，可展示 `lastError`）。
6. `kind=self` 显示“本地节点”，`kind=unsupported` 显示“不可订阅”；两者不要当远端 Node。
7. 不在桌面端解析 JSONC/TOML 推导依赖；runtime 挂载后依赖图变化由 `node.snapshot` 推送。

## 9. 交付物索引

- 依赖推导：`configv2/nodes.go`
- 中立 presence 能力：`vnet/presence.go`、`vnet/flex.go`
- presence manager：`plugins/api/presence.go`
- DTO/握手与路由：`api/nodes.go`、`api/dto.go`、`api/handlers.go`、`api/snapshot.go`、`api/server.go`、`api/websocket.go`
- 装配与 feature：`plugins/api/api.go`、`cmd/main.go`、`cmd/handshake.go`
- 契约文档：[api/README.md](../api/README.md)、[tauri-sidecar-protocol.md](tauri-sidecar-protocol.md)
- 测试：`configv2/nodes_test.go`、`plugins/api/presence_test.go`、`api/nodes_test.go`、`plugins/api/wiring_test.go`

## 10. 后续可选项

- D10 若评审确认需要硬校验，可独立补 `configv2` 校验规则与迁移说明。
- 若桌面端有严格单快照需求，可把“激活基线”与“订阅快照”合并为一条。
- 若未来需要统计观测开销，可考虑把 presence 状态暴露到 `network.stats`（当前不需要）。
