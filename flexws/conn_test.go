package flexws

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gorilla/websocket"
	"github.com/net-agent/flex/v4/link"
	"github.com/net-agent/flex/v4/wire"
)

func newWSPair(t *testing.T) (client, server *Conn) {
	t.Helper()

	upgrader := websocket.Upgrader{}
	serverConn := make(chan *websocket.Conn, 1)
	httpSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			t.Errorf("upgrade: %v", err)
			return
		}
		serverConn <- c
	}))

	url := "ws" + strings.TrimPrefix(httpSrv.URL, "http")
	cc, _, err := websocket.DefaultDialer.Dial(url, nil)
	if err != nil {
		httpSrv.Close()
		t.Fatalf("dial: %v", err)
	}
	sc := <-serverConn

	t.Cleanup(func() {
		_ = cc.Close()
		_ = sc.Close()
		httpSrv.Close()
	})
	return New(cc), New(sc)
}

func encodeHeader(h wire.Header) [wire.HeaderSize]byte {
	var hdr [wire.HeaderSize]byte
	if err := (wire.Codec{}).EncodeHeader(h, hdr[:]); err != nil {
		panic(err)
	}
	return hdr
}

func ackHeader(ackSize uint16) [wire.HeaderSize]byte {
	return encodeHeader(wire.Header{
		Class: wire.ClassData,
		Cmd:   wire.Cmd(wire.AckPushStreamData),
		Src:   wire.Addr{IP: 2, Port: 1000},
		Dst:   wire.Addr{IP: 1, Port: 28080},
		Size:  ackSize,
	})
}

func dataFrame(payload []byte) link.FrameBytes {
	return link.FrameBytes{
		Header: encodeHeader(wire.Header{
			Class: wire.ClassData,
			Cmd:   wire.Cmd(wire.CmdPushStreamData),
			Src:   wire.Addr{IP: 1, Port: 28080},
			Dst:   wire.Addr{IP: 2, Port: 1000},
			Size:  uint16(len(payload)),
		}),
		Payload: payload,
	}
}

// TestConnHeaderOnlyFrameDrain 覆盖 flex v4.0.0 的回归点：header-only 帧
// （如 AckPushStreamData）不需要调用方读取 payload，下一帧的 ReadHeader 必须
// 仍然成功。
func TestConnHeaderOnlyFrameDrain(t *testing.T) {
	client, server := newWSPair(t)

	ack := ackHeader(4096)
	if err := client.WriteFrames([]link.FrameBytes{{Header: ack}}); err != nil {
		t.Fatalf("write ack: %v", err)
	}

	var got [wire.HeaderSize]byte
	if err := server.ReadHeader(got[:]); err != nil {
		t.Fatalf("read ack header: %v", err)
	}
	if got != ack {
		t.Fatalf("ack header mismatch: % X != % X", got, ack)
	}
	// link 对 PayloadLen()==0 的帧不会调用 ReadPayload；这里故意跳过。

	first := dataFrame([]byte("hello"))
	if err := client.WriteFrames([]link.FrameBytes{first}); err != nil {
		t.Fatalf("write data: %v", err)
	}
	if err := server.ReadHeader(got[:]); err != nil {
		t.Fatalf("read header after header-only frame: %v", err)
	}
	if got != first.Header {
		t.Fatalf("data header mismatch: % X != % X", got, first.Header)
	}
	payload, err := server.ReadPayload(len(first.Payload))
	if err != nil {
		t.Fatalf("read payload: %v", err)
	}
	if string(payload) != "hello" {
		t.Fatalf("payload = %q, want %q", payload, "hello")
	}
}

// TestConnExplicitZeroPayload 表示调用方仍然可以显式读取零长度 payload
// （握手代码就是这样做的），后续帧不受影响。
func TestConnExplicitZeroPayload(t *testing.T) {
	client, server := newWSPair(t)

	ack := ackHeader(1)
	if err := client.WriteFrames([]link.FrameBytes{{Header: ack}}); err != nil {
		t.Fatalf("write ack: %v", err)
	}
	var got [wire.HeaderSize]byte
	if err := server.ReadHeader(got[:]); err != nil {
		t.Fatalf("read header: %v", err)
	}
	p, err := server.ReadPayload(0)
	if err != nil {
		t.Fatalf("read empty payload: %v", err)
	}
	if p != nil {
		t.Fatalf("empty payload = %v, want nil", p)
	}

	next := ackHeader(2)
	if err := client.WriteFrames([]link.FrameBytes{{Header: next}}); err != nil {
		t.Fatalf("write second ack: %v", err)
	}
	if err := server.ReadHeader(got[:]); err != nil {
		t.Fatalf("read second header: %v", err)
	}
}

func TestConnReadPayloadInto(t *testing.T) {
	client, server := newWSPair(t)

	frame := dataFrame([]byte("zero-copy"))
	if err := client.WriteFrames([]link.FrameBytes{frame}); err != nil {
		t.Fatalf("write data: %v", err)
	}
	var hdr [wire.HeaderSize]byte
	if err := server.ReadHeader(hdr[:]); err != nil {
		t.Fatalf("read header: %v", err)
	}
	buf := make([]byte, len(frame.Payload))
	if err := server.ReadPayloadInto(buf); err != nil {
		t.Fatalf("read payload into: %v", err)
	}
	if string(buf) != "zero-copy" {
		t.Fatalf("payload = %q, want %q", buf, "zero-copy")
	}
}

func TestConnSatisfiesLinkTransport(t *testing.T) {
	var _ link.Transport = (*Conn)(nil)
}
