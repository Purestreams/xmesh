package agent

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"math/rand/v2"
	"net"
	"net/http"
	"net/netip"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"
	"github.com/xtaci/smux"

	"github.com/Purestreams/xmesh/internal/audit"
	"github.com/Purestreams/xmesh/internal/controller"
	"github.com/Purestreams/xmesh/internal/model"
	"github.com/Purestreams/xmesh/internal/nodeclient"
	"github.com/Purestreams/xmesh/internal/protocol"
	"github.com/Purestreams/xmesh/internal/relay"
	"github.com/Purestreams/xmesh/internal/runtimecfg"
)

type Runtime struct {
	parentGatewayID    string
	auditQueue         chan audit.Event
	auditMu            sync.Mutex
	auditDrops         map[auditDropKey]uint64
	local              runtimecfg.Config
	client             *nodeclient.Client
	logger             *slog.Logger
	mu                 sync.RWMutex
	config             controller.AgentConfig
	configFingerprint  string
	authorizationUntil time.Time
	authorizationEpoch uint64
	workers            map[string]context.CancelFunc
	activeStreams      map[*smux.Stream]*streamAuthorization
	statuses           map[string]*linkRuntimeStatus
	realityMu          sync.Mutex
	realities          map[string]*realityCore
	streamSlots        chan struct{}
	handshakeSlots     chan struct{}
	tcpConnections     atomic.Int64
	udpAssociations    atomic.Int64
	lastError          atomic.Value
}

type linkRuntimeStatus struct {
	mu sync.Mutex
	model.LinkStatus
}

type streamAuthorization struct {
	linkID, grantID string
	cancel          context.CancelFunc
	target          *net.TCPAddr
}

func New(local runtimecfg.Config, logger *slog.Logger) *Runtime {
	limit := local.MaxActiveStreams
	if limit <= 0 {
		limit = 1024
	}
	return &Runtime{local: local, client: nodeclient.New(local.ControllerURL, local.Credential), logger: logger, workers: map[string]context.CancelFunc{}, activeStreams: map[*smux.Stream]*streamAuthorization{}, statuses: map[string]*linkRuntimeStatus{}, realities: map[string]*realityCore{}, streamSlots: make(chan struct{}, limit), handshakeSlots: make(chan struct{}, 128), authorizationUntil: time.Now().Add(nodeclient.ConfigLease), auditQueue: make(chan audit.Event, audit.QueueSize), auditDrops: map[auditDropKey]uint64{}}
}

// NewEmbedded runs the exit inside its owning Gateway, with the same physical
// node credential and process lifetime. No second enrollment is needed.
func NewEmbedded(local runtimecfg.Config, logger *slog.Logger) *Runtime {
	parent := local.NodeID
	local.NodeID, local.Role = model.GatewayAgentID(parent), model.RoleAgent
	r := New(local, logger)
	r.parentGatewayID = parent
	r.client.EmbeddedAgent = true
	return r
}

func (r *Runtime) Run(ctx context.Context) error {
	if err := nodeclient.RetryInitialConfig(ctx, r.refresh, r.logger); err != nil {
		if ctx.Err() != nil {
			return nil
		}
		return fmt.Errorf("initial controller config: %w", err)
	}
	r.reconcile(ctx)
	go r.auditLoop(ctx)
	go r.watchAuthorization(ctx)
	poll := time.NewTicker(r.local.PollInterval.Value(15 * time.Second))
	defer poll.Stop()
	status := time.NewTicker(r.local.StatusInterval.Value(10 * time.Second))
	defer status.Stop()
	for {
		select {
		case <-ctx.Done():
			r.stopWorkers()
			return nil
		case <-poll.C:
			if err := r.refresh(ctx); err != nil {
				r.setError("config: " + err.Error())
			} else {
				r.reconcile(ctx)
			}
		case <-status.C:
			if err := r.report(ctx); err != nil {
				r.setError("status: " + err.Error())
			}
		}
	}
}

func (r *Runtime) refresh(ctx context.Context) error {
	r.mu.RLock()
	epoch := r.authorizationEpoch
	r.mu.RUnlock()
	config, err := nodeclient.FetchAgent(ctx, r.client)
	if err != nil {
		if nodeclient.AuthorizationRejected(err) {
			r.invalidateAuthorization()
		}
		return err
	}
	if r.parentGatewayID != "" {
		for i := range config.Links {
			link := &config.Links[i]
			if link.GatewayID == r.parentGatewayID {
				host, port, err := net.SplitHostPort(r.local.Gateway.TunnelListen)
				if err != nil {
					return fmt.Errorf("embedded tunnel address: %w", err)
				}
				if host == "" || host == "0.0.0.0" || host == "::" {
					host = "127.0.0.1"
				}
				link.URL = "ws://" + net.JoinHostPort(host, port) + r.local.Gateway.TunnelPath
				link.HTTPHost, link.TLSServerName = "", ""
			}
		}
	}
	return r.applyConfig(config, epoch)
}

// ApplyConfig validates and atomically installs a Controller snapshot.
func (r *Runtime) ApplyConfig(config controller.AgentConfig) error {
	r.mu.RLock()
	epoch := r.authorizationEpoch
	r.mu.RUnlock()
	return r.applyConfig(config, epoch)
}

func (r *Runtime) applyConfig(config controller.AgentConfig, epoch uint64) error {
	if config.Agent.ID != r.local.NodeID {
		return errors.New("controller returned another agent identity")
	}
	if config.Agent.Enabled {
		if _, err := compilePolicy(config.Agent); err != nil {
			return err
		}
	} else {
		config.Links, config.GrantIDs = nil, nil
	}
	// Config arrays are sets built from Controller maps. Their wire order may
	// change between polls without any actual configuration change.
	config.Agent.AllowedCIDRs = append([]string(nil), config.Agent.AllowedCIDRs...)
	config.Agent.DeniedCIDRs = append([]string(nil), config.Agent.DeniedCIDRs...)
	config.Agent.AllowedPorts = append([]int(nil), config.Agent.AllowedPorts...)
	config.AuditGrants = maps.Clone(config.AuditGrants)
	config.Links = append([]controller.AgentLinkConfig(nil), config.Links...)
	for i := range config.Links {
		config.Links[i].GrantIDs = append([]string(nil), config.Links[i].GrantIDs...)
		sort.Strings(config.Links[i].GrantIDs)
	}
	sort.Slice(config.Links, func(i, j int) bool { return config.Links[i].ID < config.Links[j].ID })
	config.GrantIDs = append([]string(nil), config.GrantIDs...)
	sort.Strings(config.GrantIDs)
	b, err := json.Marshal(config)
	if err != nil {
		return fmt.Errorf("encode agent configuration fingerprint: %w", err)
	}
	r.mu.Lock()
	if epoch != r.authorizationEpoch {
		r.mu.Unlock()
		return errors.New("authorization changed while applying configuration")
	}
	r.retireWorkersLocked(config)
	policyChanged := !sameAccessPolicy(r.config.Agent, config.Agent)
	r.config = config
	links := linkConfigs(config.Links)
	for id := range r.statuses {
		if _, exists := links[id]; !exists {
			delete(r.statuses, id)
		}
	}
	r.authorizationUntil = time.Now().Add(nodeclient.ConfigLease)
	r.configFingerprint = string(b)
	r.retireStreamsLocked(policyChanged)
	r.mu.Unlock()
	r.setError("")
	return nil
}

func (r *Runtime) invalidateAuthorization() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.invalidateAuthorizationLocked()
}

func (r *Runtime) invalidateAuthorizationLocked() {
	r.authorizationEpoch++
	r.config.Agent.Enabled = false
	r.config.Links, r.config.GrantIDs = nil, nil
	r.configFingerprint = ""
	for _, cancel := range r.workers {
		cancel()
	}
	r.workers = map[string]context.CancelFunc{}
	r.retireStreamsLocked(false)
	r.closeRealities()
}

func (r *Runtime) watchAuthorization(ctx context.Context) {
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			r.mu.Lock()
			if r.config.Agent.Enabled && !time.Now().Before(r.authorizationUntil) {
				r.invalidateAuthorizationLocked()
			}
			r.mu.Unlock()
		}
	}
}

// RunLink runs one tunnel connection until the connection or context ends.
func (r *Runtime) RunLink(ctx context.Context, link controller.AgentLinkConfig) error {
	defer func() {
		if ctx.Err() != nil {
			r.mu.RLock()
			defer r.mu.RUnlock()
			for key := range r.workers {
				if strings.HasPrefix(key, link.ID+"#") {
					return
				}
			}
			r.closeReality(link.ID)
		}
	}()
	return r.runSession(ctx, link.ID+"#manual", link, 1, nil)
}

func (r *Runtime) reconcile(ctx context.Context) {
	r.mu.Lock()
	defer r.mu.Unlock()
	desired := map[string]controller.AgentLinkConfig{}
	for _, link := range r.config.Links {
		if !r.config.Agent.Enabled || !link.Enabled {
			continue
		}
		for i := 0; i < link.Connections; i++ {
			desired[link.ID+"#"+strconv.Itoa(i)] = link
		}
	}
	for key, cancel := range r.workers {
		if _, ok := desired[key]; !ok {
			cancel()
			delete(r.workers, key)
		}
	}
	for key, link := range desired {
		if _, ok := r.workers[key]; ok {
			continue
		}
		workerCtx, cancel := context.WithCancel(ctx)
		r.workers[key] = cancel
		if r.statuses[link.ID] == nil {
			r.statuses[link.ID] = &linkRuntimeStatus{LinkStatus: model.LinkStatus{LinkID: link.ID}}
		}
		go r.linkLoop(workerCtx, key, link)
	}
}

func (r *Runtime) stopWorkers() {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, cancel := range r.workers {
		cancel()
	}
	r.workers = map[string]context.CancelFunc{}
	r.closeRealities()
}

func (r *Runtime) linkLoop(ctx context.Context, key string, link controller.AgentLinkConfig) {
	backoff := time.Second
	generation := uint64(0)
	for {
		if ctx.Err() != nil {
			return
		}
		generation++
		var readyAt time.Time
		err := r.runSession(ctx, key, link, generation, func() { readyAt = time.Now() })
		if ctx.Err() != nil {
			return
		}
		r.recordDisconnect(link.ID, err)
		r.logger.Warn("agent tunnel disconnected; reconnecting", "link", link.ID, "worker", key, "error", err)
		backoff = reconnectDelay(backoff, readyAt, time.Now())
		timer := time.NewTimer(jitterReconnect(backoff))
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
		backoff = min(backoff*2, 30*time.Second)
	}
}

func (r *Runtime) recordDisconnect(linkID string, err error) {
	r.updateStatus(linkID, func(s *model.LinkStatus) {
		if s.Connections == 0 {
			s.Online, s.Ready = false, false
		}
		s.LastError = errString(err)
	})
}

func reconnectDelay(previous time.Duration, readyAt, now time.Time) time.Duration {
	if !readyAt.IsZero() && now.Sub(readyAt) >= 30*time.Second {
		return time.Second
	}
	return min(previous, 30*time.Second)
}

// Spread reconnects across workers and nodes after a shared outage.
func jitterReconnect(delay time.Duration) time.Duration {
	return time.Duration(float64(delay) * (0.8 + rand.Float64()*0.4))
}

func (r *Runtime) runSession(ctx context.Context, key string, link controller.AgentLinkConfig, generation uint64, onReady func()) error {
	var ws *websocket.Conn
	var err error
	if strings.HasPrefix(link.URL, "reality://") {
		var cleanup func()
		ws, cleanup, err = r.dialReality(ctx, link)
		if cleanup != nil {
			defer cleanup()
		}
	} else {
		tlsConfig := &tls.Config{MinVersion: tls.VersionTLS12, ServerName: link.TLSServerName, InsecureSkipVerify: !link.TLSVerify}
		transport := http.DefaultTransport.(*http.Transport).Clone()
		defer transport.CloseIdleConnections()
		transport.TLSClientConfig = tlsConfig
		ws, _, err = websocket.Dial(ctx, link.URL, &websocket.DialOptions{HTTPClient: &http.Client{Transport: transport, Timeout: 20 * time.Second}, Host: link.HTTPHost, CompressionMode: websocket.CompressionDisabled})
	}
	if err != nil {
		return fmt.Errorf("websocket dial: %w", err)
	}
	done := make(chan struct{})
	defer close(done)
	go func() {
		select {
		case <-ctx.Done():
			_ = ws.CloseNow()
		case <-done:
		}
	}()
	conn := websocket.NetConn(context.Background(), ws, websocket.MessageBinary)
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(15 * time.Second))
	registration := protocol.Message{Type: protocol.TypeRegister, Version: protocol.Version, AgentID: r.local.NodeID, LinkID: link.ID, Token: link.TunnelToken, SessionID: key, Generation: generation}
	if err := protocol.WriteMessage(conn, registration); err != nil {
		return err
	}
	response, err := protocol.ReadMessage(conn)
	if err != nil {
		return err
	}
	if response.Type != protocol.TypeReady || !response.Success {
		return fmt.Errorf("tunnel rejected: %s", response.Error)
	}
	_ = conn.SetDeadline(time.Time{})
	config, err := protocol.NewSMuxConfig()
	if err != nil {
		return fmt.Errorf("configure smux: %w", err)
	}
	session, err := smux.Client(conn, config)
	if err != nil {
		return err
	}
	defer session.Close()
	r.updateStatus(link.ID, func(s *model.LinkStatus) {
		s.Online = true
		s.Ready = true
		s.Generation = generation
		s.Connections++
		s.LastSuccess = time.Now().UTC()
		s.LastError = ""
	})
	defer r.updateStatus(link.ID, func(s *model.LinkStatus) {
		if s.Connections > 0 {
			s.Connections--
		}
		if s.Connections == 0 {
			s.Online = false
			s.Ready = false
		}
	})
	r.logger.Info("agent tunnel ready", "link", link.ID, "worker", key, "generation", generation)
	if onReady != nil {
		onReady()
	}
	for {
		stream, err := session.AcceptStream()
		if err != nil {
			return err
		}
		select {
		case r.handshakeSlots <- struct{}{}:
			go func() {
				r.handleStreamWithHandshake(ctx, link.ID, stream, func() { <-r.handshakeSlots })
			}()
		default:
			r.updateStatus(link.ID, func(s *model.LinkStatus) { s.QueueDrops++ })
			_ = stream.Close()
		}
	}
}

func (r *Runtime) acquireStreamSlot() bool {
	select {
	case r.streamSlots <- struct{}{}:
		return true
	default:
		return false
	}
}

func (r *Runtime) releaseStreamSlot() { <-r.streamSlots }

func (r *Runtime) handleStream(ctx context.Context, linkID string, stream *smux.Stream) {
	r.handleStreamWithHandshake(ctx, linkID, stream, func() {})
}

func (r *Runtime) handleStreamWithHandshake(ctx context.Context, linkID string, stream *smux.Stream, releaseHandshake func()) {
	defer stream.Close()
	var handshake sync.Once
	release := func() { handshake.Do(releaseHandshake) }
	defer release()
	_ = stream.SetDeadline(time.Now().Add(20 * time.Second))
	request, err := protocol.ReadMessage(stream)
	if err != nil {
		return
	}
	if request.Version != protocol.Version {
		_ = protocol.WriteMessage(stream, protocol.Message{Type: protocol.TypeResponse, Version: protocol.Version, ErrorCode: "version", Error: "unsupported protocol version"})
		return
	}
	if request.Type == protocol.TypePing {
		_ = protocol.WriteMessage(stream, protocol.Message{Type: protocol.TypePong, Version: protocol.Version, Success: true})
		return
	}
	if !r.acquireStreamSlot() {
		r.updateStatus(linkID, func(s *model.LinkStatus) { s.QueueDrops++ })
		_ = protocol.WriteMessage(stream, protocol.Message{Type: protocol.TypeResponse, Version: protocol.Version, ErrorCode: "capacity", Error: "agent stream capacity reached"})
		return
	}
	defer r.releaseStreamSlot()
	release()
	streamCtx, cancelStream := context.WithCancel(ctx)
	defer cancelStream()
	r.mu.Lock()
	allowed := r.grantAllowedLocked(linkID, request.GrantID) && streamCtx.Err() == nil
	if allowed {
		r.activeStreams[stream] = &streamAuthorization{linkID: linkID, grantID: request.GrantID, cancel: cancelStream}
	}
	r.mu.Unlock()
	if !allowed {
		_ = protocol.WriteMessage(stream, protocol.Message{Type: protocol.TypeResponse, Version: protocol.Version, ErrorCode: "unauthorized", Error: "grant is not authorized"})
		return
	}
	defer func() { r.mu.Lock(); delete(r.activeStreams, stream); r.mu.Unlock() }()
	stopRevocation := context.AfterFunc(streamCtx, func() { _ = stream.Close() })
	defer stopRevocation()
	policy, err := r.policy()
	if err != nil {
		_ = protocol.WriteMessage(stream, protocol.Message{Type: protocol.TypeResponse, Version: protocol.Version, ErrorCode: "policy", Error: "agent access policy is invalid"})
		return
	}
	switch request.Type {
	case protocol.TypeTCP:
		r.handleTCP(streamCtx, linkID, stream, policy, request)
	case protocol.TypeUDP:
		r.handleUDP(streamCtx, linkID, stream, policy, request)
	default:
		_ = protocol.WriteMessage(stream, protocol.Message{Type: protocol.TypeResponse, Version: protocol.Version, ErrorCode: "unsupported", Error: "unsupported stream type"})
	}
}

func (r *Runtime) handleTCP(ctx context.Context, linkID string, stream *smux.Stream, policy accessPolicy, request protocol.Message) {
	trace := r.newAuditTrace(linkID, request)
	started := time.Now()
	trace.emit(audit.Event{Kind: "tcp", Result: "attempt"})
	dialCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	target, err := policy.dialTCPObserved(dialCtx, request.Host, request.Port, trace.observeDNS)
	if err != nil {
		result := "failed"
		if strings.Contains(err.Error(), "denied") || strings.Contains(err.Error(), "not allowed") {
			result = "denied"
		}
		trace.emit(audit.Event{Kind: "tcp", Result: result, Reason: err.Error(), ConnectMS: time.Since(started).Milliseconds()})
		_ = protocol.WriteMessage(stream, protocol.Message{Type: protocol.TypeResponse, Version: protocol.Version, ErrorCode: classifyTargetError(err), Error: err.Error()})
		return
	}
	defer target.Close()
	// A policy can change while DNS/dialing is in flight. Check the actual
	// connected address under the same lock used to retire established flows.
	r.mu.Lock()
	authorization := r.activeStreams[stream]
	currentPolicy, policyErr := compilePolicy(r.config.Agent)
	address, addressOK := target.RemoteAddr().(*net.TCPAddr)
	valid := authorization != nil && ctx.Err() == nil && r.grantAllowedLocked(linkID, request.GrantID) && policyErr == nil && addressOK && currentPolicy.permitsTCP(address)
	if valid {
		authorization.target = address
	}
	r.mu.Unlock()
	if !valid {
		trace.emit(audit.Event{Kind: "tcp", Result: "denied", Reason: "authorization or target policy changed", ConnectMS: time.Since(started).Milliseconds()})
		return
	}
	connected := time.Now()
	ip := address.IP.String()
	trace.emit(audit.Event{Kind: "tcp", Result: "connected", IP: ip, ConnectMS: connected.Sub(started).Milliseconds()})
	var up, down uint64
	defer func() {
		reason := ""
		if ctx.Err() != nil {
			reason = ctx.Err().Error()
		}
		trace.emit(audit.Event{Kind: "tcp", Result: "closed", IP: ip, Reason: reason, ConnectMS: connected.Sub(started).Milliseconds(), DurationMS: time.Since(connected).Milliseconds(), UploadBytes: up, DownloadBytes: down})
	}()
	stopCancellation := context.AfterFunc(ctx, func() {
		_ = target.Close()
		_ = stream.Close()
	})
	defer stopCancellation()
	r.tcpConnections.Add(1)
	defer r.tcpConnections.Add(-1)
	if err := protocol.WriteMessage(stream, protocol.Message{Type: protocol.TypeResponse, Version: protocol.Version, Success: true}); err != nil {
		target.Close()
		return
	}
	_ = stream.SetDeadline(time.Time{})
	relay.Bidirectional(stream, target, func(n int) { up += uint64(n); r.addTraffic(linkID, uint64(n), 0) }, func(n int) { down += uint64(n); r.addTraffic(linkID, 0, uint64(n)) }, relay.Options{WriteStallTimeout: r.local.WriteStallTimeout.Value(30 * time.Second)})
}

func (r *Runtime) handleUDP(ctx context.Context, linkID string, stream *smux.Stream, policy accessPolicy, request protocol.Message) {
	socket, err := net.ListenUDP("udp", nil)
	if err != nil {
		_ = protocol.WriteMessage(stream, protocol.Message{Type: protocol.TypeResponse, Version: protocol.Version, ErrorCode: "udp_socket", Error: err.Error()})
		return
	}
	defer socket.Close()
	r.udpAssociations.Add(1)
	defer r.udpAssociations.Add(-1)
	if err := protocol.WriteMessage(stream, protocol.Message{Type: protocol.TypeResponse, Version: protocol.Version, Success: true}); err != nil {
		return
	}
	_ = stream.SetDeadline(time.Time{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer socket.Close()
		for {
			datagram, err := protocol.ReadDatagram(stream)
			if err != nil {
				r.logger.Debug("agent UDP tunnel reader ended", "link", linkID, "error", err)
				return
			}
			if !r.grantAllowed(linkID, request.GrantID) {
				return
			}
			dnsRequest := request
			dnsRequest.Host, dnsRequest.Port = datagram.Host, datagram.Port
			trace := r.newAuditTrace(linkID, dnsRequest)
			addresses, err := policy.resolveObserved(ctx, datagram.Host, datagram.Port, trace.observeDNS)
			if err != nil {
				r.logger.Warn("agent UDP target denied", "link", linkID, "target", net.JoinHostPort(datagram.Host, fmt.Sprint(datagram.Port)), "error", err)
				continue
			}
			target := net.UDPAddrFromAddrPort(netip.AddrPortFrom(addresses[0], uint16(datagram.Port)))
			if _, err = socket.WriteToUDP(datagram.Payload, target); err != nil {
				r.logger.Warn("agent UDP target write failed", "link", linkID, "bytes", len(datagram.Payload), "error", err)
				return
			}
			r.addTraffic(linkID, uint64(len(datagram.Payload)), 0)
		}
	}()
	buffer := make([]byte, protocol.MaxDatagramPayload)
	for {
		_ = socket.SetReadDeadline(time.Now().Add(2 * time.Minute))
		n, source, err := socket.ReadFromUDP(buffer)
		if err != nil {
			if !errors.Is(err, net.ErrClosed) {
				r.logger.Debug("agent UDP socket reader ended", "link", linkID, "error", err)
			}
			return
		}
		reply := protocol.Datagram{Host: source.IP.String(), Port: source.Port, Payload: append([]byte(nil), buffer[:n]...)}
		if err := protocol.WriteDatagramWithTimeout(stream, reply, r.local.WriteStallTimeout.Value(30*time.Second)); err != nil {
			r.logger.Warn("agent UDP tunnel write failed", "link", linkID, "bytes", n, "error", err)
			return
		}
		r.addTraffic(linkID, 0, uint64(n))
		select {
		case <-done:
			return
		default:
		}
	}
}

func (r *Runtime) grantAllowed(linkID, id string) bool {
	if id == "" {
		return false
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.grantAllowedLocked(linkID, id)
}

func (r *Runtime) grantAllowedLocked(linkID, id string) bool {
	if id == "" || !r.config.Agent.Enabled || !time.Now().Before(r.authorizationUntil) {
		return false
	}
	for _, link := range r.config.Links {
		if link.ID != linkID || !link.Enabled {
			continue
		}
		for _, allowed := range link.GrantIDs {
			if allowed == id {
				return true
			}
		}
	}
	return false
}
func (r *Runtime) policy() (accessPolicy, error) {
	r.mu.RLock()
	agent := r.config.Agent
	r.mu.RUnlock()
	return compilePolicy(agent)
}
func (r *Runtime) updateStatus(linkID string, fn func(*model.LinkStatus)) {
	r.mu.RLock()
	status := r.statuses[linkID]
	r.mu.RUnlock()
	if status == nil {
		return
	}
	status.mu.Lock()
	fn(&status.LinkStatus)
	status.mu.Unlock()
}
func (r *Runtime) addTraffic(linkID string, up, down uint64) {
	r.updateStatus(linkID, func(s *model.LinkStatus) { s.UploadBytes += up; s.DownloadBytes += down })
}
func (r *Runtime) report(ctx context.Context) error {
	r.mu.RLock()
	config := r.config
	statuses := make([]*linkRuntimeStatus, 0, len(r.statuses))
	for _, status := range r.statuses {
		statuses = append(statuses, status)
	}
	r.mu.RUnlock()
	links := make([]model.LinkStatus, 0, len(statuses))
	tunnels := 0
	ready := false
	for _, status := range statuses {
		status.mu.Lock()
		copy := status.LinkStatus
		status.mu.Unlock()
		links = append(links, copy)
		tunnels += copy.Connections
		ready = ready || copy.Ready
	}
	last, _ := r.lastError.Load().(string)
	node := model.NodeStatus{NodeID: r.local.NodeID, Role: model.RoleAgent, BinaryVersion: r.local.BinaryVersion, InstanceID: r.local.InstanceID, Online: true, Ready: ready, DesiredVersion: config.Revision, AppliedVersion: config.Revision, LastSeen: time.Now().UTC(), TunnelConnections: tunnels, TCPConnections: int(r.tcpConnections.Load()), UDPAssociations: int(r.udpAssociations.Load()), LastError: last}
	err := r.client.Report(ctx, node, links, nil)
	if nodeclient.AuthorizationRejected(err) {
		r.invalidateAuthorization()
	}
	return err
}
func (r *Runtime) setError(value string) { r.lastError.Store(value) }
func errString(err error) string {
	if err == nil {
		return "session ended"
	}
	return err.Error()
}
func classifyTargetError(err error) string {
	var dns *net.DNSError
	if errors.As(err, &dns) {
		return "target_dns"
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return "target_timeout"
	}
	return "target_dial"
}
