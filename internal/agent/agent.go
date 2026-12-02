// Package agent is fleet-agent's runtime. It runs next to the devices,
// dials out to fleetd (so it works behind NAT, with no inbound ports),
// keeps one AgentService.Connect stream open, reports inventory and
// health, and executes fleetd's commands after a fencing check.
package agent

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/rand/v2"
	"sync"
	"sync/atomic"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"

	fleetdv1 "github.com/AbdullahKhalid786/fleetd/gen/fleetd/v1"
	"github.com/AbdullahKhalid786/fleetd/internal/driver"
	"github.com/AbdullahKhalid786/fleetd/internal/recovery"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"

	"github.com/AbdullahKhalid786/fleetd/internal/telemetry"
)

// device is one configured device and the driver that controls it.
type device struct {
	cfg DeviceConfig
	drv driver.Driver
	// mu serialises hardware access: one command at a time per device, and
	// heartbeat probes skip a device while a command holds it.
	mu sync.Mutex
	// dirty: user firmware (a non-empty image) was flashed since the last golden flash, so the
	// next recovery goes straight to reflash. Guarded by mu. Lost on agent restart; then the ladder
	// still reaches reflash, because user firmware does not answer PING.
	dirty bool
	// leased mirrors fleetd's LeaseState: a leased device is never PINGed. atomic.Bool because the
	// stream's receive loop writes it while heartbeats read it (C++: std::atomic<bool>).
	leased atomic.Bool
}

// Agent is a running fleet-agent.
type Agent struct {
	cfg     Config
	log     *slog.Logger
	devices map[string]*device
	order   []string // device IDs in config order, for stable reports
	fencing *Fencing

	sessMu  sync.Mutex
	session *session // current stream, nil while disconnected

	commands sync.WaitGroup // running commands; Run waits for them

	consoleMu sync.Mutex
	consoles  map[string]io.ReadWriteCloser // open console per device
}

// New builds an agent: one driver instance per driver type, and the
// fencing state loaded from cfg.StateFile.
func New(cfg Config, log *slog.Logger) (*Agent, error) {
	a := &Agent{cfg: cfg, log: log, devices: map[string]*device{}}
	byDriver := map[string][]DeviceConfig{}
	for _, d := range cfg.Devices {
		byDriver[d.Driver] = append(byDriver[d.Driver], d)
		a.order = append(a.order, d.ID)
	}
	for name, devs := range byDriver {
		factory, ok := driverFactories[name]
		if !ok {
			return nil, fmt.Errorf("%w: unknown driver %q", ErrInvalidConfig, name)
		}
		drv, err := factory(cfg, devs)
		if err != nil {
			return nil, fmt.Errorf("create %s driver: %w", name, err)
		}
		for _, d := range devs {
			a.devices[d.ID] = &device{cfg: d, drv: drv}
		}
	}
	var err error
	if a.fencing, err = LoadFencing(cfg.StateFile); err != nil {
		return nil, err
	}
	return a, nil
}

// Driver returns the driver controlling device id, or nil. Tests use it to
// reach the fake driver (e.g. to Break a device).
func (a *Agent) Driver(id string) driver.Driver {
	if d := a.devices[id]; d != nil {
		return d.drv
	}
	return nil
}

// Fencing exposes the agent's fencing state (read-only use in tests).
func (a *Agent) Fencing() *Fencing { return a.fencing }

// Run connects to fleetd and serves it until ctx is cancelled, reconnecting
// with exponential backoff (and jitter) whenever the stream breaks. Every
// new stream starts with a fresh Hello. It returns nil when ctx is done.
func (a *Agent) Run(ctx context.Context) error {
	defer a.commands.Wait() // commands see ctx cancelled and stop
	backoff := a.cfg.ReconnectMin
	for {
		start := time.Now()
		err := a.runSession(ctx)
		if ctx.Err() != nil {
			return nil
		}
		// A session that lasted a while was healthy: start backoff over.
		if time.Since(start) > a.cfg.ReconnectMax {
			backoff = a.cfg.ReconnectMin
		}
		// Jitter (±20%) stops many agents reconnecting in lockstep after a
		// fleetd restart.
		wait := time.Duration(float64(backoff) * (0.8 + 0.4*rand.Float64()))
		a.log.Warn("disconnected from fleetd; reconnecting", "err", err, "in", wait)
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(wait):
		}
		backoff = min(backoff*2, a.cfg.ReconnectMax)
	}
}

// session wraps one Connect stream. gRPC allows one goroutine to Send
// while another Receives, but not two concurrent Sends, hence mu.
type session struct {
	mu     sync.Mutex
	stream grpc.BidiStreamingClient[fleetdv1.ConnectRequest, fleetdv1.ConnectResponse]
}

func (s *session) send(msg *fleetdv1.ConnectRequest) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.stream.Send(msg)
}

// runSession runs one stream until it breaks or ctx is done.
func (a *Agent) runSession(ctx context.Context) error {
	conn, err := grpc.NewClient(a.cfg.FleetdAddress, grpc.WithTransportCredentials(insecure.NewCredentials()),
		// Flash commands carry user firmware up to 16 MiB (an ESP32 merged image is 4 MiB).
		grpc.WithDefaultCallOptions(grpc.MaxCallRecvMsgSize(17<<20)))
	if err != nil {
		return fmt.Errorf("dial fleetd: %w", err)
	}
	defer conn.Close()

	sctx, cancel := context.WithCancel(ctx)
	var wg sync.WaitGroup
	defer wg.Wait() // runs second: wait for the heartbeat goroutine...
	defer cancel()  // ...runs first: tell it to stop

	stream, err := fleetdv1.NewAgentServiceClient(conn).Connect(sctx)
	if err != nil {
		return fmt.Errorf("open stream: %w", err)
	}
	sess := &session{stream: stream}
	if err := sess.send(a.hello()); err != nil {
		return fmt.Errorf("send hello: %w", err)
	}
	a.setSession(sess)
	defer a.clearSession(sess)
	a.log.Info("connected to fleetd", "addr", a.cfg.FleetdAddress, "devices", len(a.order))

	wg.Go(func() { a.heartbeatLoop(sctx, sess) })

	for {
		msg, err := stream.Recv()
		if err != nil {
			return fmt.Errorf("receive: %w", err)
		}
		if ls := msg.GetLeaseState(); ls != nil {
			a.applyLeaseState(ls.GetLeasedDeviceIds())
		}
		if cmd := msg.GetCommand(); cmd != nil {
			// Commands run on the agent's lifetime ctx, not this stream's:
			// a network blip must not abort a recovery halfway. The result
			// goes out on whichever stream is current when it finishes.
			a.commands.Go(func() { a.handleCommand(ctx, cmd) })
		}
	}
}

func (a *Agent) setSession(s *session) {
	a.sessMu.Lock()
	a.session = s
	a.sessMu.Unlock()
}

func (a *Agent) clearSession(s *session) {
	a.sessMu.Lock()
	if a.session == s {
		a.session = nil
	}
	a.sessMu.Unlock()
}

// sendCurrent sends on the current stream, if connected.
func (a *Agent) sendCurrent(msg *fleetdv1.ConnectRequest) error {
	a.sessMu.Lock()
	s := a.session
	a.sessMu.Unlock()
	if s == nil {
		return errors.New("not connected to fleetd")
	}
	return s.send(msg)
}

func (a *Agent) hello() *fleetdv1.ConnectRequest {
	h := &fleetdv1.Hello{HostId: a.cfg.HostID}
	for _, id := range a.order {
		d := a.devices[id]
		h.Devices = append(h.Devices, &fleetdv1.AgentDevice{Id: id, Model: d.cfg.Model, Labels: d.cfg.Labels})
	}
	return &fleetdv1.ConnectRequest{Msg: &fleetdv1.ConnectRequest_Hello{Hello: h}}
}

// heartbeatLoop probes every device now and then every HeartbeatInterval,
// sending one Heartbeat each round.
func (a *Agent) heartbeatLoop(ctx context.Context, sess *session) {
	ticker := time.NewTicker(a.cfg.HeartbeatInterval)
	defer ticker.Stop()
	for {
		hb := &fleetdv1.Heartbeat{Health: a.probeAll(ctx)}
		if err := sess.send(&fleetdv1.ConnectRequest{Msg: &fleetdv1.ConnectRequest_Heartbeat{Heartbeat: hb}}); err != nil {
			return // the receive loop will see the broken stream too
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// applyLeaseState marks exactly the listed devices as leased (the message is the full set).
func (a *Agent) applyLeaseState(ids []string) {
	leased := make(map[string]bool, len(ids))
	for _, id := range ids {
		leased[id] = true
	}
	for id, d := range a.devices {
		d.leased.Store(leased[id])
	}
}

// health checks one device: a full probe normally, but for a leased device only a presence check
// (or nothing, if the driver can't check presence), so user firmware never sees a PING.
func (a *Agent) health(ctx context.Context, id string, d *device) error {
	if d.leased.Load() {
		if pc, ok := d.drv.(driver.PresenceChecker); ok {
			return pc.Present(ctx, id)
		}
		return nil
	}
	return d.drv.Probe(ctx, id)
}

// probeAll probes each idle device. A device busy with a command is left
// out of this round rather than probed mid-operation (a probe during a
// reflash would fail and look like a fault).
func (a *Agent) probeAll(ctx context.Context) []*fleetdv1.DeviceHealth {
	var health []*fleetdv1.DeviceHealth
	for _, id := range a.order {
		d := a.devices[id]
		if !d.mu.TryLock() {
			continue
		}
		pctx, cancel := context.WithTimeout(ctx, a.cfg.ProbeTimeout)
		err := a.health(pctx, id, d)
		cancel()
		d.mu.Unlock()
		if ctx.Err() != nil {
			return health
		}
		h := &fleetdv1.DeviceHealth{DeviceId: id, Healthy: err == nil}
		if err != nil {
			h.Error = err.Error()
		}
		health = append(health, h)
	}
	return health
}

// handleCommand executes cmd and sends the result on the current stream.
func (a *Agent) handleCommand(ctx context.Context, cmd *fleetdv1.Command) {
	res := a.execute(ctx, cmd)
	if res == nil {
		return // interrupted by shutdown: fleetd will time out and retry
	}
	msg := &fleetdv1.ConnectRequest{Msg: &fleetdv1.ConnectRequest_CommandResult{CommandResult: res}}
	if err := a.sendCurrent(msg); err != nil {
		a.log.Warn("could not deliver command result", "command_id", cmd.GetCommandId(), "err", err)
	}
}

// execute runs one command. Order matters: take the device lock, THEN
// check the fencing token, so a command admitted earlier can't run after a
// newer-token command that overtook it while it waited for the lock.
// It returns nil if the command was interrupted by agent shutdown.
func (a *Agent) execute(ctx context.Context, cmd *fleetdv1.Command) *fleetdv1.CommandResult {
	id := cmd.GetDeviceId()
	res := &fleetdv1.CommandResult{CommandId: cmd.GetCommandId()}
	d := a.devices[id]
	if d == nil {
		res.Status = fleetdv1.CommandStatus_COMMAND_STATUS_UNKNOWN_DEVICE
		res.Error = "no such device on this agent"
		return res
	}
	d.mu.Lock()
	defer d.mu.Unlock()

	if err := a.fencing.Admit(id, cmd.GetFencingToken()); err != nil {
		res.Status = fleetdv1.CommandStatus_COMMAND_STATUS_FAILED
		if errors.Is(err, ErrStaleToken) {
			res.Status = fleetdv1.CommandStatus_COMMAND_STATUS_STALE_TOKEN
		}
		res.Error = err.Error()
		a.log.Warn("command rejected", "device", id, "err", err)
		return res
	}

	ctx, cancel := context.WithTimeout(ctx, a.cfg.CommandTimeout)
	defer cancel()
	// Continue the trace fleetd started (Flash RPC, recovery): the command carries its context.
	ctx, span := otel.Tracer("fleet-agent").Start(telemetry.Extract(ctx, cmd.GetTraceContext()),
		fmt.Sprintf("agent.%T", cmd.GetAction()),
		trace.WithAttributes(attribute.String("device_id", id), attribute.Int64("fencing_token", cmd.GetFencingToken())))
	defer span.End()

	var err error
	switch action := cmd.GetAction().(type) {
	case *fleetdv1.Command_Recover:
		var step string
		step, err = a.recover(ctx, d, action.Recover.GetReflash())
		res.RecoveryStep = step
	case *fleetdv1.Command_Reboot:
		err = d.drv.Reboot(ctx, id)
	case *fleetdv1.Command_PowerCycle:
		err = d.drv.PowerCycle(ctx, id)
	case *fleetdv1.Command_Flash:
		img := action.Flash.GetImage()
		if len(img) > 0 {
			d.dirty = true // set before flashing: a half-written user image is dirty too
		}
		err = d.drv.Flash(ctx, id, img)
		if err == nil && len(img) == 0 {
			d.dirty = false
		}
	case *fleetdv1.Command_ConsoleOpen:
		err = a.consoleOpen(id, d)
	case *fleetdv1.Command_ConsoleData:
		err = a.consoleWrite(id, action.ConsoleData.GetData())
	case *fleetdv1.Command_ConsoleClose:
		err = a.consoleClose(id)
	default:
		res.Status = fleetdv1.CommandStatus_COMMAND_STATUS_NOT_SUPPORTED
		res.Error = fmt.Sprintf("action %T not supported yet", action)
		return res
	}

	switch {
	case err == nil:
		res.Status = fleetdv1.CommandStatus_COMMAND_STATUS_OK
	case ctx.Err() != nil && errors.Is(err, context.Canceled):
		// Agent shutting down: don't report FAILED, which would quarantine
		// a device that may be fine.
		return nil
	case errors.Is(err, driver.ErrUnknownDevice):
		res.Status = fleetdv1.CommandStatus_COMMAND_STATUS_UNKNOWN_DEVICE
		res.Error = err.Error()
	case errors.Is(err, driver.ErrNotSupported):
		res.Status = fleetdv1.CommandStatus_COMMAND_STATUS_NOT_SUPPORTED
		res.Error = err.Error()
	default:
		res.Status = fleetdv1.CommandStatus_COMMAND_STATUS_FAILED
		res.Error = err.Error()
	}
	return res
}

// recover runs the ladder, optionally reflashing the local golden image
// first. golden is nil: the driver uses its locally stored image.
//
// A Recover means the device is no longer leased (fleetd only recovers RECOVERING devices), so the
// leased flag is cleared. If fleetd asked for a reflash (Release mark_dirty) or the agent saw user
// firmware flashed during the lease (dirty), it reflashes first: rebooting user firmware can't
// restore golden, so trying reboot and power-cycle first would only waste time.
func (a *Agent) recover(ctx context.Context, d *device, reflash bool) (string, error) {
	id := d.cfg.ID
	d.leased.Store(false)
	preflashed := false
	if reflash || d.dirty {
		var t driver.StepTimeouts
		if tp, ok := d.drv.(driver.TimeoutProvider); ok {
			t = tp.StepTimeouts()
		}
		fctx, cancel := ctx, context.CancelFunc(func() {})
		if t.Flash > 0 {
			fctx, cancel = context.WithTimeout(ctx, t.Flash)
		}
		fctx, span := otel.Tracer("fleet-agent").Start(fctx, "recovery.reflash",
			trace.WithAttributes(attribute.String("device_id", id), attribute.Bool("up_front", true)))
		err := d.drv.Flash(fctx, id, nil)
		span.End()
		cancel()
		if err != nil {
			// Not fatal: the ladder below still tries everything.
			a.log.Warn("pre-recovery reflash failed", "device", id, "err", err)
		} else {
			d.dirty = false
			preflashed = true
		}
	}
	step, err := recovery.Recover(ctx, d.drv, id, nil)
	if err != nil {
		return "", err
	}
	if step == "" {
		step = "none"
		if preflashed {
			step = "reflash" // healthy because of the up-front golden flash
		}
	}
	return step, nil
}

// consoleOpen opens the device's console and pumps its output to fleetd as ConsoleOutput messages
// until it is closed. It uses the agent's lifetime, not the command's timeout.
func (a *Agent) consoleOpen(id string, d *device) error {
	a.consoleMu.Lock()
	defer a.consoleMu.Unlock()
	if a.consoles == nil {
		a.consoles = map[string]io.ReadWriteCloser{}
	}
	if a.consoles[id] != nil {
		return fmt.Errorf("console %s already open", id)
	}
	c, err := d.drv.Console(context.Background(), id)
	if err != nil {
		return err
	}
	a.consoles[id] = c
	go func() {
		buf := make([]byte, 1024)
		for {
			n, err := c.Read(buf)
			if n > 0 {
				msg := &fleetdv1.ConnectRequest{Msg: &fleetdv1.ConnectRequest_ConsoleOutput{
					ConsoleOutput: &fleetdv1.ConsoleOutput{DeviceId: id, Data: append([]byte(nil), buf[:n]...)}}}
				_ = a.sendCurrent(msg) // dropped while disconnected: a console is best-effort
			}
			if err != nil {
				return // closed (consoleClose) or the device vanished
			}
		}
	}()
	return nil
}

func (a *Agent) consoleWrite(id string, data []byte) error {
	a.consoleMu.Lock()
	c := a.consoles[id]
	a.consoleMu.Unlock()
	if c == nil {
		return fmt.Errorf("console %s not open", id)
	}
	_, err := c.Write(data)
	return err
}

func (a *Agent) consoleClose(id string) error {
	a.consoleMu.Lock()
	c := a.consoles[id]
	delete(a.consoles, id)
	a.consoleMu.Unlock()
	if c == nil {
		return nil
	}
	return c.Close()
}
