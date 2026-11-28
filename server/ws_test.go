package server

import (
	"io"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/net-agent/flex/v4/node"
	"github.com/net-agent/remotework/flexws"
)

// TestWSHandlerRelayStream 通过真实的 WebSocket handler 建立两个 flex v4 节点，
// 并在它们之间打开一条虚拟流。它会触发 header-only 的 ACK 帧，因此同时覆盖
// flexws 对 flex v4.0.0 WSTransport 空载荷帧缺陷的适配。
func TestWSHandlerRelayStream(t *testing.T) {
	s := NewServer(&Config{Server: ServerInfo{
		Password: "test-password",
		WsEnable: true,
		WsPath:   "/ws",
	}})
	defer s.Close()

	httpSrv := httptest.NewServer(s.wsHandler())
	defer httpSrv.Close()
	wsURL := "ws" + strings.TrimPrefix(httpSrv.URL, "http")

	dialNode := func(domain string) *node.Node {
		t.Helper()
		wsConn, _, err := websocket.DefaultDialer.Dial(wsURL, nil)
		if err != nil {
			t.Fatalf("dial ws: %v", err)
		}
		n, err := node.Connect(flexws.New(wsConn), domain, "", "test-password")
		if err != nil {
			wsConn.Close()
			t.Fatalf("connect %s: %v", domain, err)
		}
		go n.Serve()
		t.Cleanup(func() { _ = n.Close() })
		return n
	}

	client := dialNode("ws-client")
	serverNode := dialNode("ws-server")

	ln, err := serverNode.Listen(8080)
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer ln.Close()

	const payload = "hello-over-websocket"
	serverErr := make(chan error, 1)
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			serverErr <- err
			return
		}
		defer conn.Close()
		_, err = conn.Write([]byte(payload))
		serverErr <- err
	}()

	conn, err := client.Dial("ws-server:8080")
	if err != nil {
		t.Fatalf("dial stream: %v", err)
	}
	defer conn.Close()

	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	buf := make([]byte, len(payload))
	if _, err := io.ReadFull(conn, buf); err != nil {
		t.Fatalf("read stream payload: %v", err)
	}
	if string(buf) != payload {
		t.Fatalf("payload = %q, want %q", buf, payload)
	}
	if err := <-serverErr; err != nil {
		t.Fatalf("server stream: %v", err)
	}
}
