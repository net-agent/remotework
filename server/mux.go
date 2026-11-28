package server

import (
	"bufio"
	"bytes"
	"log/slog"
	"net"
	"sync"
	"time"
)

// 分流前的协议探测超时：连接建立后必须尽快表明协议，
// 避免未认证的慢速连接长期占用 goroutine/fd。
const peekTimeout = 5 * time.Second

// muxMaxPending 是分流前同时处理的连接上限。协议探测/分流阶段
// 尚未进入 flex 的准入控制，必须在 mux 层兜住慢速连接洪泛。
const muxMaxPending = 4096

// peekBufferSize 是分流探测缓冲的大小；HTTP 请求行远小于该值。
const peekBufferSize = 4096

// httpMethodProbeLen 是 HTTP 方法 + 空格的最大字节数（"OPTIONS " / "CONNECT "）。
const httpMethodProbeLen = 8

// httpMethodPrefixes 是允许进入 HTTP 分支的请求行前缀（方法名 + 单个空格）。
//
// flex v4 的握手首帧是经 PSK 派生的 ChaCha20 流混淆后的 11 字节头，首字节
// 是随机字节，无法再像 v3 那样用“首字节 < 0x20”区分二进制协议与 HTTP 文本
// 协议。这里改为白名单：只有已知 HTTP 方法开头才判为 HTTP，其余全部按 flex
// 处理。随机 flex 握手命中任一前缀的概率不超过 10/2^32（≈2.3e-9），远低于
// 按“首字节是大写字母”判断的 26/256 误分流率。
var httpMethodPrefixes = [][]byte{
	[]byte("GET "),
	[]byte("POST "),
	[]byte("PUT "),
	[]byte("DELETE "),
	[]byte("HEAD "),
	[]byte("OPTIONS "),
	[]byte("TRACE "),
	[]byte("CONNECT "),
	[]byte("PATCH "),
	// PRI 是 HTTP/2 prior-knowledge 请求的固定前言；交给 HTTP 分支拒绝/处理，
	// 而不是误送进 flex。
	[]byte("PRI "),
}

// Mux 单端口多协议分流器
// 通过 peek 请求行前缀区分 flex 与 HTTP/WebSocket 文本协议
type Mux struct {
	listener net.Listener
	flex     *connChan
	http     *connChan
	logger   *slog.Logger
	slots    chan struct{}
}

func NewMux(l net.Listener, logger *slog.Logger) *Mux {
	addr := l.Addr()
	return &Mux{
		listener: l,
		flex:     newConnChan(addr),
		http:     newConnChan(addr),
		logger:   logger,
		slots:    make(chan struct{}, muxMaxPending),
	}
}

func (m *Mux) FlexListener() net.Listener { return m.flex }
func (m *Mux) HTTPListener() net.Listener { return m.http }

// CloseHTTP 关闭 HTTP 分流通道。WsEnable=false 时使用，避免无人消费的
// HTTP 连接把分流 goroutine 永久阻塞在 Offer 上。
func (m *Mux) CloseHTTP() { _ = m.http.Close() }

// Serve 阻塞式运行，accept 连接并按协议分流
func (m *Mux) Serve() error {
	defer m.flex.Close()
	defer m.http.Close()
	for {
		conn, err := m.listener.Accept()
		if err != nil {
			return err
		}
		select {
		case m.slots <- struct{}{}:
		default:
			// 分流阶段已达上限：快速拒绝，避免 goroutine/fd 无界增长。
			m.logger.Warn("too many pending connections, rejecting", "remote", conn.RemoteAddr())
			_ = conn.Close()
			continue
		}
		go func(c net.Conn) {
			defer func() { <-m.slots }()
			m.handle(c)
		}(conn)
	}
}

func (m *Mux) Close() error {
	_ = m.flex.Close()
	_ = m.http.Close()
	return m.listener.Close()
}

func (m *Mux) handle(conn net.Conn) {
	if tc, ok := conn.(*net.TCPConn); ok {
		_ = tc.SetKeepAlive(true)
		_ = tc.SetKeepAlivePeriod(30 * time.Second)
	}

	// 协议探测必须有超时；否则客户端连上后不发数据即可长期占用资源。
	_ = conn.SetReadDeadline(time.Now().Add(peekTimeout))
	br := bufio.NewReaderSize(conn, peekBufferSize)
	isHTTP, err := classifyProtocol(br)
	if err != nil {
		m.logger.Warn("peek failed", "remote", conn.RemoteAddr(), "error", err)
		_ = conn.Close()
		return
	}
	_ = conn.SetReadDeadline(time.Time{})

	pc := &peekConn{Conn: conn, reader: br}

	if isHTTP {
		m.http.Offer(pc)
	} else {
		m.flex.Offer(pc)
	}
}

// classifyProtocol 判断连接开头是否为 HTTP 请求行，只 Peek 不消费数据。
//
// flex v4 握手首字节随机，因此不能按首字节的数值范围判断；这里只在首字节
// 可能是 HTTP 方法首字母时继续读取最多 httpMethodProbeLen 字节做前缀匹配。
// 其余情况立即按 flex 处理，避免为随机二进制协议增加等待。
func classifyProtocol(br *bufio.Reader) (isHTTP bool, err error) {
	first, err := br.Peek(1)
	if err != nil {
		return false, err
	}
	// HTTP 方法区分大小写，且必须以大写字母开头。非大写字母开头的字节流
	// 不可能是本服务需要的 HTTP 请求（含 WebSocket upgrade）。
	if first[0] < 'A' || first[0] > 'Z' {
		return false, nil
	}

	// 可能是 HTTP：尝试匹配“方法名 + 空格”。Peek 在遇到 EOF/超时时仍会
	// 返回已缓冲的字节，因此短请求（如 "GET " 后立即半关闭）也能正确判断。
	prefix, peekErr := br.Peek(httpMethodProbeLen)
	if peekErr != nil && len(prefix) == 0 {
		return false, peekErr
	}
	for _, methodPrefix := range httpMethodPrefixes {
		if bytes.HasPrefix(prefix, methodPrefix) {
			return true, nil
		}
	}
	return false, nil
}

// peekConn 包装 net.Conn，使 peek 过的字节可以被后续正常读取
type peekConn struct {
	net.Conn
	reader *bufio.Reader
}

func (c *peekConn) Read(p []byte) (int, error) {
	return c.reader.Read(p)
}

// connChan 通过 channel 实现 net.Listener。
// Close 可重复调用；Offer 与 Close 并发时不会把连接投递到无人消费的通道。
type connChan struct {
	ch        chan net.Conn
	done      chan struct{}
	closeOnce sync.Once
	addr      net.Addr
}

func newConnChan(addr net.Addr) *connChan {
	return &connChan{
		ch:   make(chan net.Conn, 64),
		done: make(chan struct{}),
		addr: addr,
	}
}

func (l *connChan) Offer(conn net.Conn) {
	select {
	case <-l.done:
		_ = conn.Close()
		return
	default:
	}

	select {
	case l.ch <- conn:
		// Close 可能恰好在投递后发生；此时没有消费者，主动关闭连接。
		select {
		case <-l.done:
			_ = conn.Close()
		default:
		}
	case <-l.done:
		_ = conn.Close()
	}
}

func (l *connChan) Accept() (net.Conn, error) {
	select {
	case c := <-l.ch:
		return c, nil
	case <-l.done:
		return nil, net.ErrClosed
	}
}

func (l *connChan) Close() error {
	l.closeOnce.Do(func() { close(l.done) })
	return nil
}

func (l *connChan) Addr() net.Addr { return l.addr }
