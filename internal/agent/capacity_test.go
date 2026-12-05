package agent

import (
	"context"
	"log/slog"
	"net"
	"testing"
	"time"

	"github.com/xtaci/smux"

	"github.com/Purestreams/xmesh/internal/protocol"
	"github.com/Purestreams/xmesh/internal/runtimecfg"
)

func TestAgentStreamSlotsRejectWithoutBlocking(t *testing.T) {
	runtime := New(runtimecfg.Config{MaxActiveStreams: 1}, slog.Default())
	if !runtime.acquireStreamSlot() {
		t.Fatal("first stream rejected")
	}
	if runtime.acquireStreamSlot() {
		t.Fatal("stream accepted past global limit")
	}
	runtime.releaseStreamSlot()
	if !runtime.acquireStreamSlot() {
		t.Fatal("released capacity was not reusable")
	}
	runtime.releaseStreamSlot()
}

func TestProbeRemainsAvailableAtBusinessCapacity(t *testing.T) {
	r := New(runtimecfg.Config{MaxActiveStreams: 1}, slog.Default())
	if !r.acquireStreamSlot() {
		t.Fatal("failed to reserve business capacity")
	}
	defer r.releaseStreamSlot()
	left, right := net.Pipe()
	cfg, err := protocol.NewSMuxConfig()
	if err != nil {
		t.Fatal(err)
	}
	server, err := smux.Server(left, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer server.Close()
	client, err := smux.Client(right, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	go func() {
		for {
			stream, err := client.AcceptStream()
			if err != nil {
				return
			}
			go r.handleStream(context.Background(), "link", stream)
		}
	}()
	for _, tc := range []struct {
		typeName protocol.Type
		want     protocol.Type
	}{
		{protocol.TypePing, protocol.TypePong},
		{protocol.TypeTCP, protocol.TypeResponse},
	} {
		stream, err := server.OpenStream()
		if err != nil {
			t.Fatal(err)
		}
		_ = stream.SetDeadline(time.Now().Add(time.Second))
		if err := protocol.WriteMessage(stream, protocol.Message{Type: tc.typeName, Version: protocol.Version}); err != nil {
			t.Fatal(err)
		}
		response, err := protocol.ReadMessage(stream)
		_ = stream.Close()
		if err != nil || response.Type != tc.want {
			t.Fatalf("%s response=%+v err=%v", tc.typeName, response, err)
		}
		if tc.typeName == protocol.TypeTCP && response.ErrorCode != "capacity" {
			t.Fatalf("expected explicit capacity rejection: %+v", response)
		}
	}
}

func TestHandshakeSlotReleasedOnAllControlResponses(t *testing.T) {
	r := New(runtimecfg.Config{MaxActiveStreams: 1}, slog.Default())
	if !r.acquireStreamSlot() {
		t.Fatal("failed to reserve business capacity")
	}
	defer r.releaseStreamSlot()
	left, right := net.Pipe()
	cfg, err := protocol.NewSMuxConfig()
	if err != nil {
		t.Fatal(err)
	}
	server, err := smux.Server(left, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer server.Close()
	client, err := smux.Client(right, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	for _, request := range []protocol.Message{
		{Type: protocol.TypePing, Version: protocol.Version},
		{Type: protocol.TypeTCP, Version: protocol.Version},
		{Type: protocol.TypeTCP, Version: -1},
	} {
		released := make(chan struct{}, 1)
		go func() {
			stream, err := client.AcceptStream()
			if err == nil {
				r.handleStreamWithHandshake(context.Background(), "link", stream, func() { released <- struct{}{} })
			}
		}()
		stream, err := server.OpenStream()
		if err != nil {
			t.Fatal(err)
		}
		_ = stream.SetDeadline(time.Now().Add(time.Second))
		if err := protocol.WriteMessage(stream, request); err != nil {
			t.Fatal(err)
		}
		if _, err := protocol.ReadMessage(stream); err != nil {
			t.Fatal(err)
		}
		_ = stream.Close()
		select {
		case <-released:
		case <-time.After(time.Second):
			t.Fatal("handshake slot was not released")
		}
		select {
		case <-released:
			t.Fatal("handshake slot released twice")
		default:
		}
	}
}
