// Package apiplugin 把 api 控制面包装为 kernel 观察器插件。
// 通过 Catalog/EventBus 两个内核预置能力驱动 api.Backend。
package apiplugin

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync/atomic"
	"time"

	"github.com/net-agent/flex/v4/stream"
	"github.com/net-agent/remotework/api"
	"github.com/net-agent/remotework/configv2"
	"github.com/net-agent/remotework/kernel"
	"github.com/net-agent/remotework/plugins/netflex"
	"github.com/net-agent/remotework/plugins/tunnel"
	"github.com/net-agent/remotework/vnet"
	"github.com/net-agent/remotework/vservice"
)

// 插件命名约定（与 plugins/doc.go 一致）
const (
	networkNamePrefix = "network/"
	tunnelNamePrefix  = "tunnel/"
)

// Options 进程层注入的运行时选项（与文件配置分离）
type Options struct {
	Token string   // Bearer token，空表示 standalone 开放模式
	Meta  api.Meta // /status 元信息
	// Config 是启动时的 canonical config：Node 依赖只从这里推导（单一配置语义来源）。
	// 降级模式（配置整体不可解析）传 nil，/nodes 返回空依赖图。
	Config *configv2.CanonicalConfig
}

// Plugin api 观察器插件
type Plugin struct {
	cfg              configv2.APIInfo
	onStop           func()
	opts             Options
	backend          *backend
	server           *api.Server
	presencePumpStop func()
}

// New 创建 api 插件；onStop 为请求停止宿主的回调（由 cmd 注入）
func New(cfg configv2.APIInfo, onStop func(), opts Options) *Plugin {
	return &Plugin{cfg: cfg, onStop: onStop, opts: opts}
}

func (p *Plugin) Info() kernel.Info {
	return kernel.Info{Name: "api", Kind: "observer"}
}

func (p *Plugin) Init(c *kernel.Context) error {
	catalog, err := kernel.Inject[kernel.Catalog](c, "")
	if err != nil {
		return err
	}
	bus, err := kernel.Inject[kernel.EventBus](c, "")
	if err != nil {
		return err
	}

	p.backend = &backend{
		ctx:     c,
		catalog: catalog,
		bus:     bus,
		onStop:  p.onStop,
		log:     c.Logger(),
	}
	p.backend.running.Store(true)
	p.server = api.New(p.backend, api.Config{
		Listen:              p.cfg.Listen,
		PollInterval:        p.cfg.PollInterval,
		StreamStatsInterval: p.cfg.StreamStatsInterval,
		Token:               p.opts.Token,
		AllowNonLoopback:    p.cfg.AllowNonLoopback,
		Meta:                p.opts.Meta,
		Features:            []string{api.FeatureNodePresence},
	}, c.Logger())

	// Node presence 管理器：依赖来自 canonical config；link 能力经 kernel 动态查找。
	// broadcast 走 api.Server 的 WSHub（可靠事件，慢客户端由重连+快照恢复）。
	p.backend.nodes = newNodePresenceManager(nodePresenceManagerConfig{
		config:       p.opts.Config,
		log:          c.Logger().With("module", "api.nodes"),
		provider:     p.backend.presenceNetwork,
		networkState: p.backend.networkState,
		broadcast:    func(eventType string, data interface{}) { p.server.Broadcast(eventType, data) },
	})

	// 转发 link 状态变化与运行时 tunnel 卸载事件到 presence 管理器。
	netCh, unsubNet := bus.SubscribeTopic(128, netflex.TopicState)
	catCh, unsubCat := catalog.Subscribe(128)
	pumpDone := make(chan struct{})
	p.presencePumpStop = func() {
		close(pumpDone)
		unsubNet()
		unsubCat()
	}
	go p.runPresencePump(pumpDone, netCh, catCh)

	c.DeferCleanup(func(ctx context.Context) error {
		// 先停事件泵；Server.Stop 内部会先 ObserveNodes(false)（停止 Watch 意图与
		// 重试），再关闭 WS。最后再等待 presence 后台 goroutine 收尾，避免可用的
		// API 被卡住的 Watch 等待拖延。
		if p.presencePumpStop != nil {
			p.presencePumpStop()
		}
		p.backend.running.Store(false)
		p.server.Stop()
		p.backend.nodes.Stop()
		return nil
	})
	return nil
}

// runPresencePump 把内核事件翻译为 presence 管理器的输入；非阻塞、可退出。
func (p *Plugin) runPresencePump(done <-chan struct{}, netCh <-chan kernel.DomainEvent, catCh <-chan kernel.Event) {
	for netCh != nil || catCh != nil {
		select {
		case <-done:
			return
		case evt, ok := <-netCh:
			if !ok {
				netCh = nil
				continue
			}
			if se, ok := evt.Payload.(netflex.StateEvent); ok {
				p.backend.nodes.OnNetworkState(se.Network, se.New)
			}
		case evt, ok := <-catCh:
			if !ok {
				catCh = nil
				continue
			}
			if evt.Kind != kernel.EventUnloaded || !strings.HasPrefix(evt.Plugin, tunnelNamePrefix) {
				continue
			}
			p.backend.nodes.RemoveRuntimeTunnel(strings.TrimPrefix(evt.Plugin, tunnelNamePrefix))
		}
	}
}

func (p *Plugin) Start(c *kernel.Context) error {
	return p.server.Start()
}

// Addr 返回 API 服务器实际绑定地址；未初始化时返回空串
func (p *Plugin) Addr() string {
	if p.server == nil {
		return ""
	}
	return p.server.Addr()
}

//
// api.Backend 实现
//

type backend struct {
	ctx     *kernel.Context
	catalog kernel.Catalog
	bus     kernel.EventBus
	onStop  func()
	log     *slog.Logger
	running atomic.Bool
	nodes   *nodePresenceManager
}

var _ api.StreamAnnotator = (*backend)(nil)
var _ api.Backend = (*backend)(nil)
var _ api.NodeBackend = (*backend)(nil)

func (b *backend) IsRunning() bool { return b.running.Load() }

// GetNodeSnapshot 返回 Node 观测快照；未初始化时返回空依赖图（feature 仍可用）。
func (b *backend) GetNodeSnapshot() api.NodeSnapshotDTO {
	if b.nodes == nil {
		return api.NodeSnapshotDTO{Nodes: []api.NodeDTO{}, Dependencies: []api.DependencyDTO{}}
	}
	return b.nodes.Snapshot()
}

// ObserveNodes 由 WS node 主题订阅者计数驱动；非阻塞。
func (b *backend) ObserveNodes(observe bool) {
	if b.nodes == nil {
		return
	}
	b.nodes.Observe(observe)
}

// presenceNetwork 穿透 ReportingNetwork 装饰器取底层网络实现的可选 presence 能力。
func (b *backend) presenceNetwork(network string) (vnet.PresenceNetwork, bool) {
	mnet, ok := kernel.Lookup[vnet.Network](b.ctx, network)
	if !ok {
		return nil, false
	}
	p, ok := unwrapNetwork(mnet).(vnet.PresenceNetwork)
	return p, ok
}

// networkState 读取 link 当前会话状态；网络插件不存在或不可用时返回 ok=false。
func (b *backend) networkState(network string) (string, bool) {
	mnet, ok := kernel.Lookup[vnet.Network](b.ctx, network)
	if !ok {
		return "", false
	}
	if rp, ok := mnet.(interface{ Report() vnet.NetworkReport }); ok {
		return rp.Report().State, true
	}
	if mp, ok := unwrapNetwork(mnet).(vnet.NetworkMetaProvider); ok {
		return mp.Meta().State, true
	}
	return "", false
}

func (b *backend) GetAllNetworkState() ([]vnet.NetworkReport, error) {
	var reports []vnet.NetworkReport
	for _, ps := range b.catalog.List() {
		if ps.Info.Kind != "network" {
			continue
		}
		alias := strings.TrimPrefix(ps.Info.Name, networkNamePrefix)
		rn, ok := kernel.Lookup[vnet.Network](b.ctx, alias)
		if !ok {
			continue
		}
		if rp, ok := rn.(interface{ Report() vnet.NetworkReport }); ok {
			reports = append(reports, rp.Report())
		}
	}
	return reports, nil
}

func (b *backend) GetAllServiceState() ([]*vservice.ServiceState, error) {
	var states []*vservice.ServiceState
	for _, ps := range b.catalog.List() {
		if ps.Info.Kind != "tunnel" {
			continue
		}
		name := strings.TrimPrefix(ps.Info.Name, tunnelNamePrefix)
		svc, ok := kernel.Lookup[*vservice.Service](b.ctx, name)
		if !ok {
			continue
		}
		states = append(states, &svc.ServiceState)
	}
	return states, nil
}

// streamStateProvider 用于获取数据流状态的可选接口
type streamStateProvider interface {
	GetStreamStates() (actives, closeds []*stream.State)
}

// unwrapNetwork 穿透 ReportingNetwork 装饰器取底层网络实现
func unwrapNetwork(mnet vnet.Network) vnet.Network {
	if rn, ok := mnet.(*vnet.ReportingNetwork); ok {
		return rn.Network
	}
	return mnet
}

// streamStatesOf 穿透 ReportingNetwork 装饰器读取流状态
func streamStatesOf(mnet vnet.Network) (actives, closeds []*stream.State) {
	provider, ok := unwrapNetwork(mnet).(streamStateProvider)
	if !ok {
		return nil, nil
	}
	return provider.GetStreamStates()
}

// CloseStream 手动关闭指定网络中的一条流（按 stream.State.Index）
func (b *backend) CloseStream(network string, index int32) error {
	mnet, ok := kernel.Lookup[vnet.Network](b.ctx, network)
	if !ok {
		return fmt.Errorf("network='%v' not found", network)
	}
	closer, ok := unwrapNetwork(mnet).(vnet.StreamCloser)
	if !ok {
		return fmt.Errorf("network='%v' does not support closing streams", network)
	}
	if !closer.CloseStream(index) {
		return fmt.Errorf("stream='%v/%v' not found", network, index)
	}
	return nil
}

// GetStreamService 遍历隧道服务匹配流的归属，命中返回服务名，未识别返回 ""
func (b *backend) GetStreamService(network string, index int64) string {
	for _, ps := range b.catalog.List() {
		if ps.Info.Kind != "tunnel" {
			continue
		}
		name := strings.TrimPrefix(ps.Info.Name, tunnelNamePrefix)
		svc, ok := kernel.Lookup[*vservice.Service](b.ctx, name)
		if !ok {
			continue
		}
		if svc.ServiceState.MatchConn(network, index) {
			return svc.Name
		}
	}
	return ""
}

// AnnotateStreams 一次枚举隧道服务并批量标注流的归属服务与 pipe 配对，
// 实现 api.StreamAnnotator：poller/handlers/snapshot 每条流不再各触发一次
// catalog.List() 与调度器往返。
func (b *backend) AnnotateStreams(network string, indexes []int64) map[int64]api.StreamAnnotation {
	if len(indexes) == 0 {
		return nil
	}
	var services []*vservice.Service
	for _, ps := range b.catalog.List() {
		if ps.Info.Kind != "tunnel" {
			continue
		}
		name := strings.TrimPrefix(ps.Info.Name, tunnelNamePrefix)
		if svc, ok := kernel.Lookup[*vservice.Service](b.ctx, name); ok {
			services = append(services, svc)
		}
	}
	return annotateWithServices(services, network, indexes)
}

// annotateWithServices 纯标注逻辑：按服务顺序"首命中优先"，
// 与逐流调用 GetStreamService/GetStreamPipe 的结果保持一致。
func annotateWithServices(services []*vservice.Service, network string, indexes []int64) map[int64]api.StreamAnnotation {
	out := make(map[int64]api.StreamAnnotation, len(indexes))
	for _, index := range indexes {
		out[index] = api.StreamAnnotation{}
	}
	for _, svc := range services {
		if svc == nil {
			continue
		}
		for _, index := range indexes {
			ann := out[index]
			if ann.ServiceName == "" && svc.MatchConn(network, index) {
				ann.ServiceName = svc.Name
			}
			if ann.PipeID == "" {
				if pipeID := svc.MatchPipe(network, index); pipeID != "" {
					ann.PipeID = pipeID
				}
			}
			out[index] = ann
		}
	}
	return out
}

// GetStreamPipe 遍历隧道服务查询流的 pipe 配对标识，未配对返回 ""
func (b *backend) GetStreamPipe(network string, index int64) string {
	for _, ps := range b.catalog.List() {
		if ps.Info.Kind != "tunnel" {
			continue
		}
		name := strings.TrimPrefix(ps.Info.Name, tunnelNamePrefix)
		svc, ok := kernel.Lookup[*vservice.Service](b.ctx, name)
		if !ok {
			continue
		}
		if pipeID := svc.ServiceState.MatchPipe(network, index); pipeID != "" {
			return pipeID
		}
	}
	return ""
}

func (b *backend) GetDataStreamState(limit int, networks ...string) []*api.DataStreamState {
	resp := []*api.DataStreamState{}
	for _, network := range networks {
		mnet, ok := kernel.Lookup[vnet.Network](b.ctx, network)
		if !ok {
			resp = append(resp, nil)
			continue
		}
		actives, closeds := streamStatesOf(mnet)
		size := len(closeds)
		if size > limit {
			closeds = closeds[size-limit : size]
		}
		resp = append(resp, &api.DataStreamState{Network: network, Actives: actives, Closeds: closeds})
	}
	return resp
}

func (b *backend) PingDomain(network, domain string) (time.Duration, error) {
	mnet, ok := kernel.Lookup[vnet.Network](b.ctx, network)
	if !ok {
		return 0, fmt.Errorf("network='%v' not found", network)
	}
	return mnet.Ping(domain, time.Second*3)
}

func (b *backend) MountLink(alias string, link configv2.LinkSpec) error {
	p := netflex.New(alias, link)
	if err := b.catalog.Load(p); err != nil {
		return err
	}
	if err := b.waitSettled(p.Info().Name); err != nil {
		return err
	}
	// POST /links 本身不产生 Node；只登记 alias/as，供后续 runtime tunnel 推导。
	if b.nodes != nil {
		b.nodes.AddRuntimeLink(alias, link.As)
	}
	return nil
}

func (b *backend) MountTunnel(spec configv2.TunnelSpec) error {
	p := tunnel.New(spec)
	if err := b.catalog.Load(p); err != nil {
		return err
	}
	if err := b.waitSettled(p.Info().Name); err != nil {
		return err
	}
	// 仅成功进入 Running 后才纳入依赖图；失败/未就绪不产生 Node。
	if b.nodes != nil {
		b.nodes.AddRuntimeTunnel(spec)
	}
	return nil
}

const waitSettledPollInterval = 20 * time.Millisecond

// waitSettledTimeout 等待插件进入 Running 的上限；测试可覆盖。
var waitSettledTimeout = 3 * time.Second

// waitSettled 等待插件真正进入 Running：
//   - Running → 成功；
//   - Failed → 卸载并返回错误（清理半成品，避免重试时同名冲突）；
//   - 超时仍 Pending/其他非运行态 → 返回错误（Pending 只是"依赖未就绪"，
//     不代表挂载成功；旧实现直接返回成功会让 UI 误判）。
func (b *backend) waitSettled(name string) error {
	deadline := time.Now().Add(waitSettledTimeout)
	for {
		st, err := b.catalog.State(name)
		if err != nil {
			return err
		}
		switch st.State {
		case kernel.StateRunning:
			return nil
		case kernel.StateFailed:
			b.catalog.Unload(name, kernel.UnloadOptions{})
			if st.LastErr != "" {
				return errors.New(st.LastErr)
			}
			return errors.New("plugin init failed")
		case kernel.StateUnloaded, kernel.StateStopping:
			return fmt.Errorf("plugin %q stopped before becoming running", name)
		}

		if !time.Now().Before(deadline) {
			if len(st.Missing) > 0 {
				return fmt.Errorf("plugin %q pending: missing capabilities [%s]",
					name, strings.Join(st.Missing, ", "))
			}
			return fmt.Errorf("plugin %q not running after %s (state=%s)",
				name, waitSettledTimeout, st.State)
		}
		time.Sleep(waitSettledPollInterval)
	}
}

func (b *backend) RequestStop() {
	if b.running.CompareAndSwap(true, false) && b.onStop != nil {
		go b.onStop()
	}
}

func (b *backend) SubscribeNetworkState(buf int) (<-chan api.NetworkStateEvent, func()) {
	src, unsub := b.bus.SubscribeTopic(buf, netflex.TopicState)
	out := make(chan api.NetworkStateEvent, buf)
	go func() {
		defer close(out)
		for evt := range src {
			if se, ok := evt.Payload.(netflex.StateEvent); ok {
				out <- api.NetworkStateEvent{
					Network:  se.Network,
					OldState: se.Old,
					NewState: se.New,
				}
			}
		}
	}()
	return out, unsub
}

func (b *backend) SubscribeStreamEvents(buf int) (<-chan api.StreamLifecycleEvent, func()) {
	src, unsub := b.bus.SubscribeTopic(buf, vnet.TopicStreamOpen, vnet.TopicStreamClosed)
	out := make(chan api.StreamLifecycleEvent, buf)
	go func() {
		defer close(out)
		for evt := range src {
			se, ok := evt.Payload.(vnet.StreamEvent)
			if !ok || se.State == nil {
				continue
			}
			out <- api.StreamLifecycleEvent{
				Network: se.Network,
				Closed:  evt.Topic == vnet.TopicStreamClosed,
				State:   se.State,
			}
		}
	}()
	return out, unsub
}

func (b *backend) SubscribeServiceStatus(buf int) (<-chan api.ServiceStatusEvent, func()) {
	src, unsub := b.catalog.Subscribe(buf)
	out := make(chan api.ServiceStatusEvent, buf)
	go func() {
		defer close(out)
		for evt := range src {
			if !strings.HasPrefix(evt.Plugin, tunnelNamePrefix) {
				continue
			}
			name := strings.TrimPrefix(evt.Plugin, tunnelNamePrefix)
			switch evt.Kind {
			case kernel.EventStateChanged:
				out <- api.ServiceStatusEvent{
					Name:      name,
					OldStatus: serviceStatusOf(evt.From),
					NewStatus: serviceStatusOf(evt.To),
				}
			case kernel.EventUnloaded:
				out <- api.ServiceStatusEvent{
					Name:      name,
					OldStatus: serviceStatusOf(evt.From),
					NewStatus: "stopped",
				}
			}
		}
	}()
	return out, unsub
}

// serviceStatusOf 将插件生命周期状态映射为旧版服务状态文案，保持 UI 兼容
func serviceStatusOf(s kernel.State) string {
	switch s {
	case kernel.StateRunning:
		return "running"
	case kernel.StatePending:
		return "pending"
	case kernel.StateFailed:
		return "init failed"
	case kernel.StateInitializing, kernel.StateReady, kernel.StateStarting:
		return "init"
	case kernel.StateStopping, kernel.StateUnloaded:
		return "stopped"
	default:
		return "uninit"
	}
}
