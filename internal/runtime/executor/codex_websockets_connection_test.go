package executor

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"math/rand"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	log "github.com/sirupsen/logrus"
)

// A SOCKS5 proxy that accepts the connection but never answers the handshake
// must not hold the dial once the request is cancelled; otherwise an abandoned
// pooled request keeps its goroutine, proxy socket and pool reservation.
func TestNewProxyAwareWebsocketDialerSOCKS5HonoursCancellation(t *testing.T) {
	listener, errListen := net.Listen("tcp", "127.0.0.1:0")
	if errListen != nil {
		t.Fatalf("net.Listen() error = %v", errListen)
	}
	t.Cleanup(func() { _ = listener.Close() })
	greeted := make(chan struct{})
	go func() {
		conn, errAccept := listener.Accept()
		if errAccept != nil {
			return
		}
		t.Cleanup(func() { _ = conn.Close() })
		// Read the client greeting, then stall without replying.
		buf := make([]byte, 16)
		if _, errRead := conn.Read(buf); errRead == nil {
			close(greeted)
		}
	}()

	auth := &cliproxyauth.Auth{ProxyURL: "socks5://" + listener.Addr().String()}
	dialer := newProxyAwareWebsocketDialer(context.Background(), nil, auth)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	result := make(chan error, 1)
	go func() {
		conn, errDial := dialer.NetDialContext(ctx, "tcp", "chatgpt.com:443")
		if conn != nil {
			_ = conn.Close()
		}
		result <- errDial
	}()

	select {
	case <-greeted:
	case <-time.After(10 * time.Second):
		t.Fatal("SOCKS5 greeting never reached the proxy")
	}
	cancel()
	select {
	case errDial := <-result:
		if errDial == nil {
			t.Fatal("dial succeeded against a stalled proxy")
		}
		if !errors.Is(errDial, context.Canceled) {
			t.Logf("dial error = %v", errDial)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("dial ignored cancellation while the SOCKS5 handshake stalled")
	}
}

// compressionFrameRecorder observes the first WebSocket frame after HTTP hijacking.
type compressionFrameRecorder struct {
	net.Conn
	firstByte chan byte
	once      sync.Once
}

func (c *compressionFrameRecorder) Read(data []byte) (int, error) {
	n, errRead := c.Conn.Read(data)
	if n > 0 {
		c.once.Do(func() { c.firstByte <- data[0] })
	}
	return n, errRead
}

type compressionHijackRecorder struct {
	http.ResponseWriter
	firstByte chan byte
}

func (w *compressionHijackRecorder) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	conn, buffered, errHijack := w.ResponseWriter.(http.Hijacker).Hijack()
	if errHijack != nil {
		return nil, nil, errHijack
	}
	recorder := &compressionFrameRecorder{Conn: conn, firstByte: w.firstByte}
	return recorder, bufio.NewReadWriter(bufio.NewReader(recorder), buffered.Writer), nil
}

func TestWebsocketCompressionRoundTrip(t *testing.T) {
	enabled, disabled := true, false
	for _, provider := range []string{"codex", "xai"} {
		for _, tc := range []struct {
			name string
			cfg  *config.Config
			want bool
		}{
			{name: "nil_config", want: true},
			{name: "default", cfg: &config.Config{}, want: true},
			{name: "enabled", cfg: &config.Config{Codex: config.CodexConfig{WebsocketCompression: &enabled}}, want: true},
			{name: "disabled", cfg: &config.Config{Codex: config.CodexConfig{WebsocketCompression: &disabled}}},
		} {
			t.Run(provider+"/"+tc.name, func(t *testing.T) {
				firstByte := make(chan byte, 1)
				serverErr := make(chan error, 1)
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					upgrader := websocket.Upgrader{EnableCompression: true, ReadBufferSize: 1024}
					conn, errUpgrade := upgrader.Upgrade(&compressionHijackRecorder{ResponseWriter: w, firstByte: firstByte}, r, nil)
					if errUpgrade != nil {
						serverErr <- errUpgrade
						return
					}
					defer func() {
						if errClose := conn.Close(); errClose != nil {
							log.Errorf("close compression test server websocket: %v", errClose)
						}
					}()
					messageType, payload, errReadMessage := conn.ReadMessage()
					if errReadMessage != nil {
						serverErr <- errReadMessage
						return
					}
					serverErr <- conn.WriteMessage(messageType, payload)
				}))
				defer server.Close()
				wsURL := "ws" + strings.TrimPrefix(server.URL, "http")
				auth := &cliproxyauth.Auth{ProxyURL: "direct"}
				var conn *websocket.Conn
				var closer *websocketConnectionCloser
				var response *http.Response
				var errDial error
				if provider == "codex" {
					conn, closer, response, errDial = NewCodexWebsocketsExecutor(tc.cfg).dialCodexWebsocket(context.Background(), auth, wsURL, nil)
				} else {
					conn, closer, response, errDial = NewXAIWebsocketsExecutor(tc.cfg).dialXAIWebsocket(context.Background(), auth, wsURL, nil)
				}
				if errDial != nil {
					t.Fatal(errDial)
				}
				defer func() {
					if errClose := closer.Close(); errClose != nil {
						log.Errorf("close compression test client websocket: %v", errClose)
					}
				}()
				if !strings.Contains(response.Header.Get("Sec-WebSocket-Extensions"), "permessage-deflate") {
					t.Fatal("compression was not negotiated")
				}
				payload := make([]byte, 96*1024)
				random := rand.New(rand.NewSource(6905))
				for i := range payload {
					payload[i] = byte(' ' + random.Intn(95))
				}
				if errWriteMessage := conn.WriteMessage(websocket.TextMessage, payload); errWriteMessage != nil {
					t.Fatal(errWriteMessage)
				}
				_, echoed, errReadMessage := conn.ReadMessage()
				if errReadMessage != nil {
					t.Fatal(errReadMessage)
				}
				if !bytes.Equal(echoed, payload) {
					t.Fatal("large payload echo differs")
				}
				if errServer := <-serverErr; errServer != nil {
					t.Fatal(errServer)
				}
				if got := (<-firstByte)&0x40 != 0; got != tc.want {
					t.Fatalf("frame RSV1 = %v, want %v", got, tc.want)
				}
			})
		}
	}
}
