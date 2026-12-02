// Package e2e runs fleetd and fleet-agent together, in-process, against a
// real Postgres (testcontainers), talking real gRPC over localhost. Only
// the hardware is fake. Intervals are shortened so scenarios that take
// minutes in production take about a second here.
package e2e

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/durationpb"

	fleetdv1 "github.com/AbdullahKhalid786/fleetd/gen/fleetd/v1"
	"github.com/AbdullahKhalid786/fleetd/internal/agent"
	"github.com/AbdullahKhalid786/fleetd/internal/controlplane"
	"github.com/AbdullahKhalid786/fleetd/internal/driver/fake"
	"github.com/AbdullahKhalid786/fleetd/internal/fleet"
	"github.com/AbdullahKhalid786/fleetd/internal/scheduler"
	"github.com/AbdullahKhalid786/fleetd/internal/store"
	"github.com/AbdullahKhalid786/fleetd/internal/testdb"
)

func TestMain(m *testing.M) { os.Exit(testdb.Main(m)) }

// logger discards logs unless E2E_LOG=1, which is handy when debugging.
func logger() *slog.Logger {
	if os.Getenv("E2E_LOG") != "" {
		return slog.New(slog.NewTextHandler(os.Stderr, nil))
	}
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

var deviceIDs = []string{"dev-1", "dev-2", "dev-3"}

// env is one running fleetd plus a client for its FleetService.
type env struct {
	t      *testing.T
	cp     *controlplane.ControlPlane
	addr   string
	client fleetdv1.FleetServiceClient
	// metricsURL is fleetd's Prometheus endpoint.
	metricsURL string
	// stateFile is shared by every agent this test starts, so an agent
	// "restart" keeps its fencing tokens, as on a real host.
	stateFile string
}

func startFleetd(t *testing.T) *env {
	t.Helper()
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	mlis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cp, err := controlplane.New(ctx, controlplane.Config{
		DatabaseURL:       testdb.NewURL(t),
		Listener:          lis,
		MetricsListener:   mlis,
		Scheduler:         scheduler.Config{ExpiryGrace: 100 * time.Millisecond, PollInterval: 100 * time.Millisecond},
		ReaperInterval:    100 * time.Millisecond,
		RecoveryInterval:  50 * time.Millisecond,
		RecoveryTimeout:   5 * time.Second,
		ReconcileInterval: 100 * time.Millisecond,
		AgentSilence:      time.Second,
		ShutdownTimeout:   2 * time.Second,
		Log:               logger(),
	})
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- cp.Run(ctx) }()
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil {
			t.Errorf("fleetd Run: %v", err)
		}
	})

	conn, err := grpc.NewClient(lis.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	return &env{t: t, cp: cp, addr: lis.Addr().String(), client: fleetdv1.NewFleetServiceClient(conn),
		metricsURL: "http://" + mlis.Addr().String() + "/metrics",
		stateFile:  filepath.Join(t.TempDir(), "fencing.json")}
}

// runningAgent is an in-process fleet-agent that can be killed.
type runningAgent struct {
	*agent.Agent
	stop func()
}

func (e *env) startAgent() *runningAgent {
	e.t.Helper()
	var devs strings.Builder
	for _, id := range deviceIDs {
		fmt.Fprintf(&devs, "  - {id: %s, model: fake, driver: fake, labels: {rack: e2e}}\n", id)
	}
	cfg, err := agent.ParseConfig([]byte(fmt.Sprintf(`
host_id: host-e2e
fleetd_address: %s
state_file: %s
heartbeat_interval: 100ms
reconnect_min: 50ms
reconnect_max: 200ms
command_timeout: 4s
devices:
%s`, e.addr, e.stateFile, devs.String())))
	if err != nil {
		e.t.Fatal(err)
	}
	a, err := agent.New(cfg, logger())
	if err != nil {
		e.t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		a.Run(ctx)
		close(done)
	}()
	stopped := false
	stop := func() {
		if !stopped {
			stopped = true
			cancel()
			<-done
		}
	}
	e.t.Cleanup(stop)
	return &runningAgent{Agent: a, stop: stop}
}

func (a *runningAgent) fake(id string) *fake.Driver { return a.Driver(id).(*fake.Driver) }

func (e *env) device(id string) store.Device {
	d, err := store.GetDevice(context.Background(), e.cp.Pool, id)
	if err != nil {
		e.t.Fatalf("get %s: %v", id, err)
	}
	return d
}

// states describes every device's state, for failure messages.
func (e *env) states() string {
	devs, _ := store.ListDevices(context.Background(), e.cp.Pool)
	var parts []string
	for _, d := range devs {
		parts = append(parts, d.ID+"="+d.State.String())
	}
	return strings.Join(parts, " ")
}

// waitState waits until every listed device is in state.
func (e *env) waitState(state fleet.State, ids ...string) {
	e.t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		all := true
		for _, id := range ids {
			d, err := store.GetDevice(context.Background(), e.cp.Pool, id)
			if err != nil || d.State != state {
				all = false
				break
			}
		}
		if all {
			return
		}
		if time.Now().After(deadline) {
			e.t.Fatalf("timed out waiting for %v to be %s; now: %s", ids, state, e.states())
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestAgentConnectDevicesBecomeAvailable(t *testing.T) {
	e := startFleetd(t)
	a := e.startAgent()

	// Hello registers the devices as RECOVERING; the recoverer sends
	// Recover; the agent probes them healthy; fleetd marks them AVAILABLE.
	e.waitState(fleet.Available, deviceIDs...)
	for _, id := range deviceIDs {
		d := e.device(id)
		if d.HostID != "host-e2e" || d.Labels["rack"] != "e2e" || d.LastHeartbeat == nil {
			t.Errorf("%s = %+v", id, d)
		}
		if !slices.Contains(a.fake(id).Calls(), "probe "+id) {
			t.Errorf("%s was never probed", id)
		}
	}
}

func TestReserveReleaseRecovers(t *testing.T) {
	e := startFleetd(t)
	a := e.startAgent()
	e.waitState(fleet.Available, deviceIDs...)
	ctx := context.Background()

	res, err := e.client.Reserve(ctx, &fleetdv1.ReserveRequest{Owner: "ci", Labels: map[string]string{"rack": "e2e"},
		Ttl: durationpb.New(time.Minute)})
	if err != nil {
		t.Fatal(err)
	}
	lease := res.GetLease()
	id := lease.GetDeviceId()
	if e.device(id).State != fleet.Leased {
		t.Fatalf("%s not LEASED after Reserve", id)
	}

	if _, err := e.client.Release(ctx, &fleetdv1.ReleaseRequest{LeaseId: lease.GetLeaseId(),
		FencingToken: lease.GetFencingToken(), MarkDirty: true}); err != nil {
		t.Fatal(err)
	}
	e.waitState(fleet.Available, id)

	if !slices.Contains(a.fake(id).Calls(), "flash "+id) {
		t.Errorf("mark_dirty release did not reflash: calls %v", a.fake(id).Calls())
	}
	// The recovery command carried the post-release token, so the agent's
	// fence is now above the old lease's token.
	if got, want := a.Fencing().Highest(id), lease.GetFencingToken()+1; got != want {
		t.Errorf("agent's highest token for %s = %d, want %d", id, got, want)
	}
}

func TestBrokenDeviceQuarantined(t *testing.T) {
	e := startFleetd(t)
	a := e.startAgent()
	e.waitState(fleet.Available, deviceIDs...)

	// Every probe fails from now on: the heartbeat reports it unhealthy
	// (AVAILABLE -> RECOVERING), then probe, reboot, power-cycle and
	// reflash all fail to fix it (RECOVERING -> QUARANTINED).
	a.fake("dev-2").Break("dev-2", 1000)
	e.waitState(fleet.Quarantined, "dev-2")

	d := e.device("dev-2")
	if d.ConsecutiveFailures != 1 {
		t.Errorf("consecutive failures = %d, want 1", d.ConsecutiveFailures)
	}
	calls := strings.Join(a.fake("dev-2").Calls(), ",")
	for _, step := range []string{"reboot dev-2", "powercycle dev-2", "flash dev-2"} {
		if !strings.Contains(calls, step) {
			t.Errorf("ladder step %q never ran: %s", step, calls)
		}
	}
	// The other devices are unaffected.
	e.waitState(fleet.Available, "dev-1", "dev-3")
}

func TestAgentKilledThenReconnects(t *testing.T) {
	e := startFleetd(t)
	a := e.startAgent()
	e.waitState(fleet.Available, deviceIDs...)

	a.stop() // kill the agent
	e.waitState(fleet.Offline, deviceIDs...)

	e.startAgent() // same host, same fencing state file
	// The reconciler sees them reported again (OFFLINE -> RECOVERING); the
	// recoverer cleans them (RECOVERING -> AVAILABLE).
	e.waitState(fleet.Available, deviceIDs...)
}

func TestLeasedDeviceGoesOfflineAndLeaseIsRevoked(t *testing.T) {
	e := startFleetd(t)
	a := e.startAgent()
	e.waitState(fleet.Available, deviceIDs...)
	ctx := context.Background()
	res, err := e.client.Reserve(ctx, &fleetdv1.ReserveRequest{Owner: "ci"})
	if err != nil {
		t.Fatal(err)
	}
	lease := res.GetLease()

	a.stop()
	e.waitState(fleet.Offline, lease.GetDeviceId())
	_, err = e.client.Renew(ctx, &fleetdv1.RenewRequest{LeaseId: lease.GetLeaseId(), FencingToken: lease.GetFencingToken()})
	if err == nil {
		t.Error("renew succeeded on a lease whose device went OFFLINE; want FAILED_PRECONDITION")
	}
}

func TestStaleTokenRejectedByAgent(t *testing.T) {
	e := startFleetd(t)
	a := e.startAgent()
	e.waitState(fleet.Available, deviceIDs...)
	ctx := context.Background()

	// Lease a device, then release it: recovery runs with token+1, so the
	// agent's fence moves past the old holder's token.
	res, err := e.client.Reserve(ctx, &fleetdv1.ReserveRequest{Owner: "old-holder"})
	if err != nil {
		t.Fatal(err)
	}
	old := res.GetLease()
	id := old.GetDeviceId()
	if _, err := e.client.Release(ctx, &fleetdv1.ReleaseRequest{LeaseId: old.GetLeaseId(), FencingToken: old.GetFencingToken()}); err != nil {
		t.Fatal(err)
	}
	e.waitState(fleet.Available, id)

	// The old holder (paused, partitioned, ...) now sends a command with
	// its token. fleetd relays it; the agent must refuse to touch the device.
	before := len(a.fake(id).Calls())
	dctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	result, err := e.cp.Agents.Dispatch(dctx, "host-e2e", &fleetdv1.Command{
		DeviceId: id, FencingToken: old.GetFencingToken(),
		Action: &fleetdv1.Command_Reboot{Reboot: &fleetdv1.Reboot{}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if result.GetStatus() != fleetdv1.CommandStatus_COMMAND_STATUS_STALE_TOKEN {
		t.Errorf("status = %v, want STALE_TOKEN", result.GetStatus())
	}
	for _, c := range a.fake(id).Calls()[before:] {
		if strings.HasPrefix(c, "reboot") {
			t.Errorf("device was rebooted despite the stale token: %v", a.fake(id).Calls()[before:])
		}
	}
}

// TestMetricsScrape scrapes /metrics over HTTP after a reserve/release cycle and checks every
// fleetd metric from spec section 14 is present with plausible values.
func TestMetricsScrape(t *testing.T) {
	e := startFleetd(t)
	e.startAgent()
	e.waitState(fleet.Available, deviceIDs...)
	ctx := context.Background()
	res, err := e.client.Reserve(ctx, &fleetdv1.ReserveRequest{Owner: "metrics", Ttl: durationpb.New(time.Minute)})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.client.Reserve(ctx, &fleetdv1.ReserveRequest{}); err == nil { // no owner: invalid
		t.Fatal("reserve without owner succeeded")
	}
	l := res.GetLease()
	if _, err := e.client.Release(ctx, &fleetdv1.ReleaseRequest{LeaseId: l.GetLeaseId(), FencingToken: l.GetFencingToken()}); err != nil {
		t.Fatal(err)
	}
	e.waitState(fleet.Available, l.GetDeviceId())
	if err := e.cp.Metrics.RefreshDevices(ctx, e.cp.Pool); err != nil {
		t.Fatal(err)
	}

	resp, err := http.Get(e.metricsURL)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	text := string(body)
	for _, want := range []string{
		`fleetd_devices{model="fake",state="AVAILABLE"} 3`,
		`fleetd_leases_total{result="ok"} 1`,
		`fleetd_leases_total{result="invalid"} 1`,
		`fleetd_lease_wait_seconds_count 1`,
		`fleetd_recovery_total{result="AVAILABLE",step="none"}`, // 3 initial + 1 after release
		`fleetd_recovery_duration_seconds_count{step="none"}`,
		`fleetd_agent_connected 1`,
	} {
		if !strings.Contains(text, want) {
			t.Errorf("/metrics lacks %q", want)
		}
	}
	if t.Failed() {
		t.Logf("scrape:\n%s", text)
	}
}

// TestFlashRPC: empty image rejected, a valid flash is relayed to the agent and marks the device
// for reflash, and a flash with the wrong token is refused.
func TestFlashRPC(t *testing.T) {
	e := startFleetd(t)
	a := e.startAgent()
	e.waitState(fleet.Available, deviceIDs...)
	ctx := context.Background()
	res, err := e.client.Reserve(ctx, &fleetdv1.ReserveRequest{Owner: "flash", Ttl: durationpb.New(time.Minute)})
	if err != nil {
		t.Fatal(err)
	}
	l := res.GetLease()
	flash := func(token int64, img []byte) error {
		s, err := e.client.Flash(ctx, &fleetdv1.FlashRequest{LeaseId: l.GetLeaseId(), FencingToken: token, Image: img})
		if err != nil {
			return err
		}
		for {
			if _, err := s.Recv(); err != nil {
				if err == io.EOF {
					return nil
				}
				return err
			}
		}
	}
	if err := flash(l.GetFencingToken(), nil); status.Code(err) != codes.InvalidArgument {
		t.Errorf("empty image: %v, want InvalidArgument", err)
	}
	if err := flash(l.GetFencingToken()-1, []byte("fw")); status.Code(err) != codes.FailedPrecondition {
		t.Errorf("wrong token: %v, want FailedPrecondition", err)
	}
	if err := flash(l.GetFencingToken(), []byte("fw")); err != nil {
		t.Fatalf("flash: %v", err)
	}
	if !slices.Contains(a.fake(l.GetDeviceId()).Calls(), "flash "+l.GetDeviceId()) {
		t.Error("flash not relayed to the agent")
	}
	if !e.device(l.GetDeviceId()).NeedsReflash {
		t.Error("device not marked needs_reflash after a user flash")
	}
}
