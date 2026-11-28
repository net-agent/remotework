package server

import (
	"bufio"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/net-agent/flex/v4/node"
	"github.com/net-agent/flex/v4/packet"
	"github.com/net-agent/flex/v4/switcher"
)

var testLogger = slog.Default()

func TestMux_FlexRouting(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()

	var got []byte
	var wg sync.WaitGroup
	wg.Add(1)

	m := NewMux(l, testLogger)
	go func() {
		conn, err := m.FlexListener().Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		buf := make([]byte, 16)
		n, _ := conn.Read(buf)
		got = buf[:n]
		wg.Done()
	}()
	go m.Serve()

	conn, err := net.Dial("tcp", l.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	conn.Write([]byte{0x01, 0x02, 0x03})
	conn.Close()

	wg.Wait()
	if len(got) < 1 || got[0] != 0x01 {
		t.Fatalf("expected flex to receive [0x01 ...], got %v", got)
	}
}

func TestMux_HTTPRouting(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()

	m := NewMux(l, testLogger)
	go http.Serve(m.HTTPListener(), http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte("ok"))
	}))
	go m.Serve()

	resp, err := http.Get("http://" + l.Addr().String() + "/")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if string(body) != "ok" {
		t.Fatalf("expected 'ok', got %q", string(body))
	}
}

func TestMux_PeekFailure(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()

	m := NewMux(l, testLogger)
	go m.Serve()

	// 连接后立即关闭，peek 会失败
	conn, err := net.Dial("tcp", l.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	conn.Close()
	time.Sleep(50 * time.Millisecond)
}

func TestMux_Close(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}

	m := NewMux(l, testLogger)
	done := make(chan error, 1)
	go func() {
		done <- m.Serve()
	}()

	m.Close()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("expected error from Serve after Close")
		}
	case <-time.After(time.Second):
		t.Fatal("Serve did not return after Close")
	}
}

func TestMux_FlexByteBoundary(t *testing.T) {
	for _, b := range []byte{0x00, 0x0A, 0x1F} {
		l, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}

		var flexCalled bool
		var wg sync.WaitGroup
		wg.Add(1)

		m := NewMux(l, testLogger)
		go func() {
			conn, err := m.FlexListener().Accept()
			if err != nil {
				return
			}
			flexCalled = true
			conn.Close()
			wg.Done()
		}()
		go m.Serve()

		conn, err := net.Dial("tcp", l.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		conn.Write([]byte{b})
		wg.Wait()
		conn.Close()
		l.Close()

		if !flexCalled {
			t.Fatalf("byte 0x%02X should route to flex", b)
		}
	}
}

func TestMux_FlexRoutingHighFirstByte(t *testing.T) {
	// flex v4 握手首帧经 ChaCha20 混淆，首字节是随机值；不能仅因为首字节
	// 落在可打印 ASCII/高位区间就判成 HTTP。
	cases := [][]byte{
		{0x41, 0x01, 0x02, 0x03, 0x04, 0x05, 0x06, 0x07}, // 'A'，但不是 HTTP 方法
		{0x47, 0x45, 0x21, 0x00, 0x01, 0x02, 0x03, 0x04}, // "GE!"，不是 "GET "
		{0x80, 0x00, 0xFF, 0x7F, 0x10, 0x20, 0x30, 0x40},
		{0xFF, 0xFE, 0xFD, 0xFC, 0xFB, 0xFA, 0xF9, 0xF8},
	}
	for _, payload := range cases {
		l, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}

		var flexCalled bool
		var wg sync.WaitGroup
		wg.Add(1)

		m := NewMux(l, testLogger)
		go func() {
			conn, err := m.FlexListener().Accept()
			if err != nil {
				return
			}
			flexCalled = true
			conn.Close()
			wg.Done()
		}()
		go m.Serve()

		conn, err := net.Dial("tcp", l.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		conn.Write(payload)
		conn.Close()
		wg.Wait()
		l.Close()

		if !flexCalled {
			t.Fatalf("payload % X should route to flex", payload)
		}
	}
}

func TestClassifyProtocol(t *testing.T) {
	tests := []struct {
		name   string
		input  string
		isHTTP bool
	}{
		{"GET request line", "GET /ws HTTP/1.1\r\nHost: x\r\n\r\n", true},
		{"POST request line", "POST /api HTTP/1.1\r\n\r\n", true},
		{"minimal GET prefix", "GET ", true},
		{"HTTP2 preface", "PRI * HTTP/2.0\r\n\r\nSM\r\n\r\n", true},
		{"lowercase method is not HTTP", "get / HTTP/1.1\r\n", false},
		{"method without space", "GET", false},
		{"partial method", "G", false},
		{"binary leading zero", "\x00GET / HTTP/1.1\r\n", false},
		{"random flex handshake", "\x80\x00\xff\x7f\x10\x20\x30\x40", false},
		{"uppercase non-method", "HELLO / HTTP/1.1\r\n", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			br := bufio.NewReader(strings.NewReader(tt.input))
			got, err := classifyProtocol(br)
			if err != nil {
				t.Fatalf("classifyProtocol error: %v", err)
			}
			if got != tt.isHTTP {
				t.Fatalf("classifyProtocol(%q) = %v, want %v", tt.input, got, tt.isHTTP)
			}
			// 探测不得消费数据：后续读取必须仍从第一个字节开始。
			peeked, _ := br.Peek(len(tt.input))
			if string(peeked) != tt.input {
				t.Fatalf("probe consumed data: got %q, want %q", peeked, tt.input)
			}
		})
	}
}

func TestMuxRoutesV4HandshakeToSwitcher(t *testing.T) {
	// flex v4 握手首帧首字节随机；重复建立真实握手，确保分流器始终把
	// flex 流量交给 switcher，而不是偶然命中 HTTP 分支。
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	m := NewMux(l, testLogger)
	defer m.Close()

	relay := switcher.NewServer("test-password", testLogger, nil)
	defer relay.Close()

	go func() { _ = m.Serve() }()
	go func() { _ = relay.Serve(m.FlexListener()) }()

	const attempts = 12 // switcher 默认每 IP 握手突发额度为 40
	for i := 0; i < attempts; i++ {
		conn, err := net.Dial("tcp", l.Addr().String())
		if err != nil {
			t.Fatalf("dial relay: %v", err)
		}
		n, err := node.Connect(packet.NewWithConn(conn), fmt.Sprintf("agent-%02d", i), "", "test-password")
		if err != nil {
			conn.Close()
			t.Fatalf("v4 handshake through mux failed on attempt %d: %v", i, err)
		}
		go n.Serve()
		_ = n.Close()
	}
}

func TestConnChanOfferAfterClose(t *testing.T) {
	l := newConnChan(&net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err := l.Close(); err != nil {
		t.Fatal(err)
	}

	a, b := net.Pipe()
	defer b.Close()
	l.Offer(a)

	_ = a.SetReadDeadline(time.Now().Add(time.Second))
	if _, err := a.Read(make([]byte, 1)); err == nil {
		t.Fatal("connection offered after Close should be closed")
	}
}

func TestMux_HTTPDisabledClosesConnection(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()

	m := NewMux(l, testLogger)
	m.CloseHTTP()
	go m.Serve()

	conn, err := net.Dial("tcp", l.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if _, err := conn.Write([]byte("GET / HTTP/1.1\r\nHost: test\r\n\r\n")); err != nil {
		t.Fatal(err)
	}
	_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	if _, err := conn.Read(make([]byte, 1)); err == nil {
		t.Fatal("HTTP connection should be closed when WsEnable=false")
	}
}
