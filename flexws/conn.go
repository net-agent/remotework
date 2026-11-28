// Package flexws 把 gorilla WebSocket 连接适配为 flex v4 的 transport。
//
// 该包用于规避 flex v4.0.0 的一个分帧缺陷：link.readPayload() 对零长度
// payload 提前返回，因而不会调用 Transport.ReadPayload(0)；而
// framing.WSTransport 需要这次调用释放 header-only 帧缓存的空 body，否则
// 下一次 ReadHeader 会返回 ErrFrameNotConsumed。AckPushStreamData、
// CloseStream 等 header-only 命令很常见，没有该适配层时，WebSocket link
// 在收到第一个 ACK 后就会以 "link: previous frame body not consumed" 断开。
//
// Conn 维护 header/payload 两阶段读取并自行消费空 body，仍保持 flex
// “一帧一个 WebSocket 消息”的线上格式。上游修复零长度 body 的消费后即可
// 删除该适配层。
package flexws

import (
	"net"
	"time"

	"github.com/gorilla/websocket"
	"github.com/net-agent/flex/v4/link"
	"github.com/net-agent/flex/v4/packet"
	packetws "github.com/net-agent/flex/v4/packet/ws"
)

// Conn 同时实现 packet.Conn（旧的 packet 两阶段 API）与 link.Transport
// （帧原生 API），二者共享同一个 websocket.Conn。
//
// 两个视图不能并发使用；link 构建完成后只会使用 link.Transport 方法，
// 与 flex 自带的 packet/ws 实现约定一致。
type Conn struct {
	packet.Conn
	transport link.Transport

	// headerOnly 在 ReadHeader 成功后置位，直到对应的 ReadPayload /
	// ReadPayloadInto 被调用。link 在解码出的 payload 长度为 0 时会完全跳过
	// payload 读取，因此下一次 ReadHeader 必须先消费缓存的空 body。
	headerOnly bool
}

var _ link.Transport = (*Conn)(nil)
var _ packet.Conn = (*Conn)(nil)

// New 包装一个 gorilla WebSocket 连接；返回的 Conn 接管 wsconn 的所有权。
func New(wsconn *websocket.Conn) *Conn {
	return &Conn{
		Conn:      packetws.NewConn(wsconn),
		transport: link.NewWS(wsconn),
	}
}

// ReadHeader 读取下一帧的 header；若上一帧是 header-only 帧，先释放其缓存
// 的空 body（见包注释）。
func (c *Conn) ReadHeader(dst []byte) error {
	if c.headerOnly {
		// header-only 帧缓存的 body 为空，ReadPayload(0) 会成功并清空缓存。
		// 若这里读到非空 body，说明调用方遗弃了一帧，属于调用方 bug：
		// 返回错误并丢弃该 body。
		if _, err := c.transport.ReadPayload(0); err != nil {
			return err
		}
		c.headerOnly = false
	}
	if err := c.transport.ReadHeader(dst); err != nil {
		return err
	}
	c.headerOnly = true
	return nil
}

// ReadPayload 读取上一次 ReadHeader 返回帧的 body。
func (c *Conn) ReadPayload(n int) ([]byte, error) {
	c.headerOnly = false
	return c.transport.ReadPayload(n)
}

// ReadPayloadInto 是 link 优先使用的零拷贝读取变体。
func (c *Conn) ReadPayloadInto(dst []byte) error {
	c.headerOnly = false
	if pr, ok := c.transport.(interface{ ReadPayloadInto([]byte) error }); ok {
		return pr.ReadPayloadInto(dst)
	}
	p, err := c.transport.ReadPayload(len(dst))
	if err != nil {
		return err
	}
	copy(dst, p)
	return nil
}

// WriteFrames 每个帧写为一个 WebSocket 二进制消息。
func (c *Conn) WriteFrames(frames []link.FrameBytes) error {
	return c.transport.WriteFrames(frames)
}

func (c *Conn) SetReadDeadline(t time.Time) error  { return c.transport.SetReadDeadline(t) }
func (c *Conn) SetWriteDeadline(t time.Time) error { return c.transport.SetWriteDeadline(t) }
func (c *Conn) LocalAddr() net.Addr                { return c.transport.LocalAddr() }
func (c *Conn) RemoteAddr() net.Addr               { return c.transport.RemoteAddr() }
func (c *Conn) Close() error                       { return c.transport.Close() }
