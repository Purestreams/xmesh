package gateway

import (
	"context"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/xtaci/smux"

	"github.com/Purestreams/xmesh/internal/controller"
	"github.com/Purestreams/xmesh/internal/model"
	"github.com/Purestreams/xmesh/internal/protocol"
	"github.com/Purestreams/xmesh/internal/runtimecfg"
	"github.com/Purestreams/xmesh/internal/scheduler"
)

func TestRepeatedProbeFailureClosesTunnelForReconnect(t *testing.T) {
	left, right := net.Pipe()
	config, err := protocol.NewSMuxConfig()
	if err != nil {
		t.Fatal(err)
	}
	server, err := smux.Server(left, config)
	if err != nil {
		t.Fatal(err)
	}
	defer server.Close()
	client, err := smux.Client(right, config)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	r := New(runtimecfg.Config{}, slog.Default())
	entry := &scheduler.Session{ID: "session", AgentID: "agent", LinkID: "link", SMux: server, Ready: true}
	r.pool.Add(entry)
	// Accept probes but never respond, simulating a live transport with a stuck peer.
	go func() {
		for {
			if _, err := client.AcceptStream(); err != nil {
				return
			}
		}
	}()
	done := make(chan struct{})
	go func() {
		defer close(done)
		r.probeSessionWithTiming(entry, 10*time.Millisecond, 20*time.Millisecond, 3)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("unresponsive tunnel was not closed")
	}
	if !server.IsClosed() {
		t.Fatal("failed probes left tunnel open")
	}
}

func TestXrayUnexpectedExitAutomaticallyRestarts(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("test helper requires a POSIX shell")
	}
	dir := t.TempDir()
	starts := filepath.Join(dir, "starts")
	binary := filepath.Join(dir, "xray")
	script := "#!/bin/sh\nif [ \"$2\" = '-test' ]; then exit 0; fi\nprintf '%s\\n' $$ >> " + strconv.Quote(starts) + "\nexec sleep 30\n"
	if err := os.WriteFile(binary, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	r := New(runtimecfg.Config{NodeID: "g", Gateway: runtimecfg.Gateway{SOCKSListen: "127.0.0.1:18080", XrayBinary: binary, XrayConfigPath: filepath.Join(dir, "xray.json")}}, slog.Default())
	r.config = controller.GatewayConfig{Gateway: model.Gateway{ID: "g", Enabled: true, VMessPort: 8080}}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	defer func() { cancel(); <-done }()
	go func() { done <- r.xrayLoop(ctx) }()
	r.xrayApply <- struct{}{}
	waitFor(t, 5*time.Second, r.xrayReady.Load)
	data, err := os.ReadFile(starts)
	if err != nil {
		t.Fatal(err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil {
		t.Fatal(err)
	}
	process, err := os.FindProcess(pid)
	if err != nil {
		t.Fatal(err)
	}
	if err := process.Kill(); err != nil {
		t.Fatal(err)
	}
	waitFor(t, 8*time.Second, func() bool {
		data, err := os.ReadFile(starts)
		return err == nil && len(strings.Fields(string(data))) >= 2 && r.xrayReady.Load()
	})
}
