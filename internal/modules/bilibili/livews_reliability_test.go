package bilibili

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"net"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/gobwas/ws"
	"github.com/gobwas/ws/wsutil"
)

// startDanmakuServerWithAfterHandshake starts a local plaintext websocket
// server that consumes the client enter packet and immediate heartbeat, then
// runs after on the same connection and keeps it open until the client closes.
func startDanmakuServerWithAfterHandshake(t *testing.T, after func(conn net.Conn)) (DanmuInfoHost, func()) {
	t.Helper()

	upgrader := ws.HTTPUpgrader{}
	httpSrv := &http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			conn, _, _, err := upgrader.Upgrade(r, w)
			if err != nil {
				return
			}
			go func() {
				defer conn.Close()
				// enter packet
				if _, err := wsutil.ReadClientMessage(conn, nil); err != nil {
					return
				}
				// immediate heartbeat
				if _, err := wsutil.ReadClientMessage(conn, nil); err != nil {
					return
				}
				if after != nil {
					after(conn)
				}
				for {
					if _, err := wsutil.ReadClientMessage(conn, nil); err != nil {
						return
					}
				}
			}()
		}),
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	go httpSrv.Serve(ln)

	host, portStr, err := net.SplitHostPort(ln.Addr().String())
	if err != nil {
		httpSrv.Close()
		t.Fatalf("split host port: %v", err)
	}
	port, err := strconv.Atoi(portStr)
	if err != nil {
		httpSrv.Close()
		t.Fatalf("parse port: %v", err)
	}
	return DanmuInfoHost{Host: host, WssPort: port}, func() { httpSrv.Close() }
}

func TestLiveMessageClientEnterRespValidation(t *testing.T) {
	cases := []struct {
		name    string
		body    string
		wantErr bool
	}{
		{name: "code zero", body: `{"code":0}`},
		{name: "rejected with message", body: `{"code":-101,"message":"SECRET_FIXTURE"}`, wantErr: true},
		{name: "missing code", body: `{}`, wantErr: true},
		{name: "non numeric code", body: `{"code":"0"}`, wantErr: true},
		{name: "null code", body: `{"code":null}`, wantErr: true},
		{name: "malformed json", body: `SECRET_FIXTURE`, wantErr: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			host, stop := startDanmakuServerWithAfterHandshake(t, func(conn net.Conn) {
				_ = wsutil.WriteServerMessage(conn, ws.OpBinary, encodePacket(opEnterResp, protoPlain, []byte(tc.body)))
			})
			defer stop()

			c := NewLiveMessageClient(1, 0, "")
			c.plainWS = true
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			runDone := make(chan error, 1)
			go func() { runDone <- c.Run(ctx, host, "") }()

			if tc.wantErr {
				select {
				case err := <-runDone:
					if err == nil {
						t.Fatal("Run returned nil for invalid enter response")
					}
					if strings.Contains(err.Error(), "SECRET_FIXTURE") {
						t.Fatalf("error leaks response body: %v", err)
					}
				case <-time.After(5 * time.Second):
					t.Fatal("Run kept waiting instead of failing on invalid enter response")
				}
				return
			}

			select {
			case err := <-runDone:
				t.Fatalf("Run exited for code=0: %v", err)
			case <-time.After(200 * time.Millisecond):
			}
			cancel()
			select {
			case <-runDone:
			case <-time.After(5 * time.Second):
				t.Fatal("Run did not return after cancel")
			}
		})
	}
}

func TestDispatchExtendedHeader(t *testing.T) {
	c := NewLiveMessageClient(123, 0, "")
	fn, ch := collectHandler()
	c.HandleFunc("DANMU_MSG", fn)

	body := []byte(`{"cmd":"DANMU_MSG","info":[]}`)
	ext := []byte{0xde, 0xad, 0xbe, 0xef}
	pkt := make([]byte, liveWSHeaderSize+len(ext)+len(body))
	binary.BigEndian.PutUint32(pkt[0:4], uint32(len(pkt)))
	binary.BigEndian.PutUint16(pkt[4:6], uint16(liveWSHeaderSize+len(ext)))
	binary.BigEndian.PutUint16(pkt[6:8], protoPlain)
	binary.BigEndian.PutUint32(pkt[8:12], opMessage)
	binary.BigEndian.PutUint32(pkt[12:16], 1)
	copy(pkt[liveWSHeaderSize:], ext)
	copy(pkt[liveWSHeaderSize+len(ext):], body)

	c.dispatch(pkt)

	select {
	case raw := <-ch:
		if !bytes.Equal(raw, body) {
			t.Fatalf("body = %q, want %q", raw, body)
		}
	case <-time.After(time.Second):
		t.Fatal("handler not called for extended-header packet")
	}
	if err := c.fatalError(); err != nil {
		t.Fatalf("valid extended-header packet set fatal error: %v", err)
	}
}

func TestDispatchRejectsMalformedHeaders(t *testing.T) {
	body := []byte(`{"cmd":"DANMU_MSG","info":[]}`)
	good := encodePacket(opMessage, protoPlain, body)

	shortHeader := append([]byte(nil), good...)
	binary.BigEndian.PutUint16(shortHeader[4:6], liveWSHeaderSize-8)

	packShorterThanHeader := append([]byte(nil), good...)
	binary.BigEndian.PutUint16(packShorterThanHeader[4:6], uint16(len(good)+4))

	packLongerThanPayload := append([]byte(nil), good...)
	binary.BigEndian.PutUint32(packLongerThanPayload[0:4], uint32(len(good)+1))

	cases := []struct {
		name string
		pkt  []byte
	}{
		{name: "header length below 16", pkt: shortHeader},
		{name: "pack length below header length", pkt: packShorterThanHeader},
		{name: "pack length beyond payload", pkt: packLongerThanPayload},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := NewLiveMessageClient(123, 0, "")
			fn, ch := collectHandler()
			c.HandleFunc("DANMU_MSG", fn)
			c.dispatch(tc.pkt)
			if err := c.fatalError(); err == nil {
				t.Fatal("malformed packet did not set a fatal connection error")
			}
			select {
			case raw := <-ch:
				t.Fatalf("malformed packet dispatched body %q", raw)
			default:
			}
		})
	}

	t.Run("truncated trailing bytes", func(t *testing.T) {
		c := NewLiveMessageClient(123, 0, "")
		fn, ch := collectHandler()
		c.HandleFunc("DANMU_MSG", fn)
		c.dispatch(append(append([]byte(nil), good...), 0x01, 0x02, 0x03))
		if err := c.fatalError(); err == nil {
			t.Fatal("truncated trailing bytes did not set a fatal connection error")
		}
		select {
		case raw := <-ch:
			if !bytes.Equal(raw, body) {
				t.Fatalf("leading valid packet body = %q, want %q", raw, body)
			}
		case <-time.After(time.Second):
			t.Fatal("leading valid packet was not dispatched")
		}
	})
}

func TestLiveMessageClientMalformedFrameDisconnects(t *testing.T) {
	host, stop := startDanmakuServerWithAfterHandshake(t, func(conn net.Conn) {
		pkt := encodePacket(opMessage, protoPlain, []byte(`{"cmd":"DANMU_MSG","info":[]}`))
		binary.BigEndian.PutUint16(pkt[4:6], liveWSHeaderSize-8)
		_ = wsutil.WriteServerMessage(conn, ws.OpBinary, pkt)
	})
	defer stop()

	c := NewLiveMessageClient(1, 0, "")
	c.plainWS = true
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	err := c.Run(ctx, host, "")
	if err == nil {
		t.Fatal("Run returned nil for malformed frame header")
	}
	if errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Run waited for read timeout instead of failing fast: %v", err)
	}
}
