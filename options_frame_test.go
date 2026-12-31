//go:build linux

package sip

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/binary"
	"encoding/json"
	"io"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/coder/websocket"
	"github.com/quic-go/quic-go/http3"
	"github.com/quic-go/webtransport-go"
)

// TestOptionsFirst uses the public entry points and both live transports.
// A read-only session must say so before even the program's first output.
func TestOptionsFirst(t *testing.T) {
	for name, serve := range map[string]func(context.Context, *Server) error{
		"Serve": func(ctx context.Context, s *Server) error {
			return s.Serve(ctx, func(Session) (tea.Model, []tea.ProgramOption) {
				return idleModel{make(chan struct{})}, []tea.ProgramOption{tea.WithoutSignalHandler()}
			})
		},
		"ServeWithProgram": func(ctx context.Context, s *Server) error {
			return s.ServeWithProgram(ctx, func(sess Session) *tea.Program {
				return tea.NewProgram(idleModel{make(chan struct{})}, append(MakeOptions(sess), tea.WithoutSignalHandler())...)
			})
		},
		"ServeCommand": func(ctx context.Context, s *Server) error {
			return s.ServeCommand(ctx, "sh", []string{"-c", "printf ready; read line"}, "")
		},
	} {
		t.Run(name, func(t *testing.T) {
			cfg := DefaultConfig()
			cfg.Host = "127.0.0.1"
			cfg.ReadOnly = true
			srv, port := startServerOn(t, cfg, nil, serve)
			t.Run("WebSocket", func(t *testing.T) {
				ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
				defer cancel()
				c, _, err := websocket.Dial(ctx, "ws://127.0.0.1:"+port+"/ws", nil)
				if err != nil {
					t.Fatal(err)
				}
				defer func() { _ = c.CloseNow() }()
				if err := c.Write(ctx, websocket.MessageBinary, []byte(`2{"cols":80,"rows":24}`)); err != nil {
					t.Fatal(err)
				}
				_, first, err := c.Read(ctx)
				if err != nil {
					t.Fatal(err)
				}
				checkOptionsFrame(t, first)
			})
			t.Run("WebTransport", func(t *testing.T) {
				ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
				defer cancel()
				tr := &webtransport.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true, NextProtos: []string{http3.NextProtoH3}}}
				defer func() { _ = tr.Close() }()
				h := wtHarness{url: "https://" + srv.server.wtServer.H3.Addr + "/webtransport", tr: tr}
				c := h.dial(t, ctx)
				defer func() { _ = c.sess.CloseWithError(0, "") }()
				deadline, _ := ctx.Deadline()
				_ = c.stream.SetReadDeadline(deadline)
				var n uint32
				if err := binary.Read(c.stream, binary.BigEndian, &n); err != nil {
					t.Fatal(err)
				}
				if n > 1<<20 {
					t.Fatalf("unexpected first frame size %d", n)
				}
				first := make([]byte, n)
				if _, err := io.ReadFull(c.stream, first); err != nil {
					t.Fatal(err)
				}
				checkOptionsFrame(t, first)
			})
		})
	}
}

func checkOptionsFrame(t *testing.T, data []byte) {
	t.Helper()
	var opts OptionsMessage
	if len(data) == 0 || data[0] != MsgOptions || json.Unmarshal(data[1:], &opts) != nil || !opts.ReadOnly {
		t.Fatalf("the first frame must set read-only mode, got %q", data)
	}
}

func TestReadOnlyBeforeOptions(t *testing.T) {
	srv := newHTTPServer(Config{ReadOnly: true}, nil)
	index := srv.renderIndex([]byte(`<head>{{FONT_FACE_EXTRA}}</head>`))
	if !bytes.Contains(index, []byte(`"readOnly":true`)) {
		t.Fatalf("the page lacks the read-only setting: %s", index)
	}
}
