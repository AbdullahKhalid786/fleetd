package server

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sync"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	fleetdv1 "github.com/AbdullahKhalid786/fleetd/gen/fleetd/v1"
	"github.com/AbdullahKhalid786/fleetd/internal/fleet"
	"github.com/AbdullahKhalid786/fleetd/internal/reconcile"
	"github.com/AbdullahKhalid786/fleetd/internal/store"
	"github.com/AbdullahKhalid786/fleetd/internal/telemetry"
)

// ErrAgentNotConnected means the target host has no open Connect stream,
// or it closed before the command's result arrived.
var ErrAgentNotConnected = errors.New("agent not connected")

type agentStream = grpc.BidiStreamingServer[fleetdv1.ConnectRequest, fleetdv1.ConnectResponse]

// AgentServer implements fleetdv1.AgentServiceServer. It keeps a registry
// of agents (one per host), turns their Hellos and Heartbeats into database
// updates, and lets other parts of fleetd send them commands and wait for
// the results (Dispatch).
//
// The registry is in memory and lost on restart, which is fine: agents
// reconnect and send Hello again, and everything durable is in Postgres.
type AgentServer struct {
	fleetdv1.UnimplementedAgentServiceServer
	pool    *pgxpool.Pool
	log     *slog.Logger
	started time.Time

	shutdownOnce sync.Once
	shutdown     chan struct{}

	consoleMu sync.Mutex
	consoles  map[string]chan []byte // device ID -> the one client Console reading its output

	mu    sync.Mutex
	hosts map[string]*hostState
}

// hostState is what fleetd knows about one agent host.
type hostState struct {
	session   *agentSession     // nil while disconnected
	lastSeen  time.Time         // last message of any kind
	inventory []store.NewDevice // devices from the most recent Hello
}

// agentSession is one open Connect stream.
type agentSession struct {
	host   string
	stream agentStream
	sendMu sync.Mutex // one Send at a time on a gRPC stream

	mu      sync.Mutex
	pending map[string]chan *fleetdv1.CommandResult // command_id -> waiter

	replaced chan struct{} // closed when a newer stream for the host takes over
	done     chan struct{} // closed when this stream has ended
}

// NewAgentServer returns an AgentServer.
func NewAgentServer(pool *pgxpool.Pool, log *slog.Logger) *AgentServer {
	return &AgentServer{
		pool:     pool,
		log:      log,
		started:  time.Now(),
		shutdown: make(chan struct{}),
		hosts:    map[string]*hostState{},
	}
}

var _ fleetdv1.AgentServiceServer = (*AgentServer)(nil)

// Shutdown ends every Connect stream. Call it before grpc.Server.
// GracefulStop, which otherwise waits forever for these endless streams.
func (s *AgentServer) Shutdown() {
	s.shutdownOnce.Do(func() { close(s.shutdown) })
}

// Connect serves one agent's stream for as long as it stays open.
func (s *AgentServer) Connect(stream agentStream) error {
	ctx := stream.Context()
	first, err := stream.Recv()
	if err != nil {
		return err
	}
	hello := first.GetHello()
	if hello == nil || hello.GetHostId() == "" {
		return status.Error(codes.InvalidArgument, "first message must be a Hello with host_id")
	}
	host := hello.GetHostId()
	inventory, err := s.registerDevices(ctx, hello)
	if err != nil {
		s.log.Error("register devices failed", "host", host, "err", err)
		return status.Error(codes.Internal, "could not register devices")
	}

	sess := &agentSession{
		host:     host,
		stream:   stream,
		pending:  map[string]chan *fleetdv1.CommandResult{},
		replaced: make(chan struct{}),
		done:     make(chan struct{}),
	}
	s.attach(sess, inventory)
	defer s.detach(sess)
	s.log.Info("agent connected", "host", host, "devices", len(inventory))
	s.sendLeaseState(ctx, sess)

	// Receive in a separate goroutine so this one can also react to
	// shutdown or replacement. When Connect returns, gRPC cancels the
	// stream and the goroutine's Recv fails, so it never outlives us.
	recvErr := make(chan error, 1)
	go func() {
		for {
			msg, err := stream.Recv()
			if err != nil {
				recvErr <- err
				return
			}
			s.touch(host)
			s.handle(ctx, sess, msg)
		}
	}()

	select {
	case err := <-recvErr:
		s.log.Info("agent disconnected", "host", host, "err", err)
		return nil
	case <-sess.replaced:
		return status.Error(codes.Aborted, "replaced by a newer connection from the same host")
	case <-s.shutdown:
		return status.Error(codes.Unavailable, "fleetd shutting down")
	}
}

// registerDevices upserts the Hello's devices. New devices start in
// RECOVERING so they are cleaned before anyone can lease them.
func (s *AgentServer) registerDevices(ctx context.Context, hello *fleetdv1.Hello) ([]store.NewDevice, error) {
	var inventory []store.NewDevice
	for _, d := range hello.GetDevices() {
		nd := store.NewDevice{ID: d.GetId(), Model: d.GetModel(), HostID: hello.GetHostId(), Labels: d.GetLabels()}
		inserted, err := store.UpsertReportedDevice(ctx, s.pool, nd)
		if err != nil {
			return nil, err
		}
		if inserted {
			s.log.Info("new device registered", "device", nd.ID, "host", nd.HostID)
		}
		inventory = append(inventory, nd)
	}
	return inventory, nil
}

func (s *AgentServer) attach(sess *agentSession, inventory []store.NewDevice) {
	s.mu.Lock()
	defer s.mu.Unlock()
	h := s.hosts[sess.host]
	if h == nil {
		h = &hostState{}
		s.hosts[sess.host] = h
	}
	if h.session != nil {
		close(h.session.replaced)
	}
	h.session = sess
	h.lastSeen = time.Now()
	h.inventory = inventory
}

func (s *AgentServer) detach(sess *agentSession) {
	s.mu.Lock()
	if h := s.hosts[sess.host]; h != nil && h.session == sess {
		h.session = nil
	}
	s.mu.Unlock()
	close(sess.done) // wakes every Dispatch still waiting on this stream
}

func (s *AgentServer) touch(host string) {
	s.mu.Lock()
	if h := s.hosts[host]; h != nil {
		h.lastSeen = time.Now()
	}
	s.mu.Unlock()
}

func (s *AgentServer) handle(ctx context.Context, sess *agentSession, msg *fleetdv1.ConnectRequest) {
	switch m := msg.GetMsg().(type) {
	case *fleetdv1.ConnectRequest_Heartbeat:
		s.handleHeartbeat(ctx, sess.host, m.Heartbeat)
		s.sendLeaseState(ctx, sess)
	case *fleetdv1.ConnectRequest_CommandResult:
		sess.deliver(m.CommandResult)
	case *fleetdv1.ConnectRequest_Hello:
		s.log.Warn("ignoring Hello after the first message", "host", sess.host)
	case *fleetdv1.ConnectRequest_ConsoleOutput:
		s.deliverConsole(m.ConsoleOutput.GetDeviceId(), m.ConsoleOutput.GetData())
		// Console relay arrives in Phase 7.
	}
}

// handleHeartbeat records liveness and sends unhealthy idle devices to
// recovery (spec section 9: "failed probe while AVAILABLE").
func (s *AgentServer) handleHeartbeat(ctx context.Context, host string, hb *fleetdv1.Heartbeat) {
	var ids []string
	for _, h := range hb.GetHealth() {
		ids = append(ids, h.GetDeviceId())
	}
	if err := store.TouchDevices(ctx, s.pool, host, ids); err != nil {
		s.log.Error("heartbeat update failed", "host", host, "err", err)
		return
	}
	for _, h := range hb.GetHealth() {
		if h.GetHealthy() {
			continue
		}
		_, err := store.Move(ctx, s.pool, h.GetDeviceId(), fleet.Available, fleet.Recovering)
		switch {
		case err == nil:
			s.log.Info("device failed probe; recovering", "device", h.GetDeviceId(), "probe_error", h.GetError())
		case errors.Is(err, store.ErrStateMismatch), errors.Is(err, store.ErrDeviceNotFound):
			// Not AVAILABLE (leased, already recovering, ...): nothing to do.
		default:
			s.log.Error("move unhealthy device to recovering failed", "device", h.GetDeviceId(), "err", err)
		}
	}
}

// sendLeaseState tells the agent which of its devices are LEASED, so it stops PINGing them. Errors
// are only logged: the next heartbeat sends the full state again.
func (s *AgentServer) sendLeaseState(ctx context.Context, sess *agentSession) {
	ids, err := store.LeasedDeviceIDs(ctx, s.pool, sess.host)
	if err != nil {
		s.log.Error("lease state query failed", "host", sess.host, "err", err)
		return
	}
	msg := &fleetdv1.ConnectResponse{Msg: &fleetdv1.ConnectResponse_LeaseState{
		LeaseState: &fleetdv1.LeaseState{LeasedDeviceIds: ids}}}
	if err := sess.send(msg); err != nil {
		s.log.Warn("send lease state failed", "host", sess.host, "err", err)
	}
}

func (sess *agentSession) send(msg *fleetdv1.ConnectResponse) error {
	sess.sendMu.Lock()
	defer sess.sendMu.Unlock()
	return sess.stream.Send(msg)
}

func (sess *agentSession) deliver(res *fleetdv1.CommandResult) {
	sess.mu.Lock()
	ch := sess.pending[res.GetCommandId()]
	sess.mu.Unlock()
	if ch == nil {
		return // nobody waiting any more (timed out); drop it
	}
	select {
	case ch <- res: // buffered 1, so this never blocks
	default:
	}
}

// Dispatch sends cmd to host's agent and waits for its result, until ctx
// is done or the stream closes. It assigns cmd.CommandId.
func (s *AgentServer) Dispatch(ctx context.Context, host string, cmd *fleetdv1.Command) (*fleetdv1.CommandResult, error) {
	cmd.TraceContext = telemetry.Inject(ctx)
	s.mu.Lock()
	var sess *agentSession
	if h := s.hosts[host]; h != nil {
		sess = h.session
	}
	s.mu.Unlock()
	if sess == nil {
		return nil, fmt.Errorf("dispatch to %s: %w", host, ErrAgentNotConnected)
	}

	cmd.CommandId = newCommandID()
	ch := make(chan *fleetdv1.CommandResult, 1)
	sess.mu.Lock()
	sess.pending[cmd.CommandId] = ch
	sess.mu.Unlock()
	defer func() {
		sess.mu.Lock()
		delete(sess.pending, cmd.CommandId)
		sess.mu.Unlock()
	}()

	if err := sess.send(&fleetdv1.ConnectResponse{Msg: &fleetdv1.ConnectResponse_Command{Command: cmd}}); err != nil {
		return nil, fmt.Errorf("dispatch to %s: %w: %w", host, ErrAgentNotConnected, err)
	}
	select {
	case res := <-ch:
		return res, nil
	case <-ctx.Done():
		return nil, fmt.Errorf("dispatch to %s: waiting for result: %w", host, ctx.Err())
	case <-sess.done:
		return nil, fmt.Errorf("dispatch to %s: stream closed: %w", host, ErrAgentNotConnected)
	}
}

// Connected reports whether host has an open stream.
func (s *AgentServer) Connected(host string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	h := s.hosts[host]
	return h != nil && h.session != nil
}

// Reports returns the current state of every host heard from since fleetd
// started (reconcile.Reporter).
func (s *AgentServer) Reports() []reconcile.HostReport {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []reconcile.HostReport
	for id, h := range s.hosts {
		out = append(out, reconcile.HostReport{
			HostID:    id,
			Connected: h.session != nil,
			LastSeen:  h.lastSeen,
			Devices:   slices.Clone(h.inventory),
		})
	}
	return out
}

// Started is when this AgentServer was created, i.e. when fleetd started.
// A host not heard from since then counts as silent from this moment.
func (s *AgentServer) Started() time.Time { return s.started }

func newCommandID() string {
	b := make([]byte, 8)
	rand.Read(b) // crypto/rand.Read never fails on supported platforms
	return hex.EncodeToString(b)
}

// ConnectedCount is the number of hosts with an open stream (fleetd_agent_connected).
func (s *AgentServer) ConnectedCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for _, h := range s.hosts {
		if h.session != nil {
			n++
		}
	}
	return n
}

// SubscribeConsole registers the single reader of a device's console output. It fails if a console
// is already open for the device. The returned func unregisters.
func (s *AgentServer) SubscribeConsole(deviceID string) (<-chan []byte, func(), error) {
	s.consoleMu.Lock()
	defer s.consoleMu.Unlock()
	if s.consoles == nil {
		s.consoles = map[string]chan []byte{}
	}
	if s.consoles[deviceID] != nil {
		return nil, nil, fmt.Errorf("console for %s already open", deviceID)
	}
	ch := make(chan []byte, 64)
	s.consoles[deviceID] = ch
	return ch, func() {
		s.consoleMu.Lock()
		delete(s.consoles, deviceID)
		s.consoleMu.Unlock()
	}, nil
}

// deliverConsole hands output to the subscribed client; if it is slow (buffer full) or gone, the
// bytes are dropped rather than blocking the agent's whole stream.
func (s *AgentServer) deliverConsole(deviceID string, data []byte) {
	s.consoleMu.Lock()
	ch := s.consoles[deviceID]
	s.consoleMu.Unlock()
	if ch == nil {
		return
	}
	select {
	case ch <- data:
	default:
	}
}
