package server

import (
	"context"
	"errors"
	"net"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"

	fleetdv1 "github.com/AbdullahKhalid786/fleetd/gen/fleetd/v1"
	"github.com/AbdullahKhalid786/fleetd/internal/fleet"
	"github.com/AbdullahKhalid786/fleetd/internal/store"
	"github.com/AbdullahKhalid786/fleetd/internal/testdb"
)

type agentClientStream = grpc.BidiStreamingClient[fleetdv1.ConnectRequest, fleetdv1.ConnectResponse]

// newAgentServer serves an AgentServer on localhost and returns it with a
// function that opens a Connect stream (acting as an agent).
func newAgentServer(t *testing.T) (*AgentServer, *pgxpool.Pool, func() agentClientStream) {
	t.Helper()
	pool := testdb.New(t)
	as := NewAgentServer(pool, discard)
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	gs := grpc.NewServer()
	fleetdv1.RegisterAgentServiceServer(gs, as)
	go gs.Serve(lis)
	t.Cleanup(func() { as.Shutdown(); gs.Stop() })

	conn, err := grpc.NewClient(lis.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	open := func() agentClientStream {
		s, err := fleetdv1.NewAgentServiceClient(conn).Connect(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	return as, pool, open
}

func hello(host string, ids ...string) *fleetdv1.ConnectRequest {
	h := &fleetdv1.Hello{HostId: host}
	for _, id := range ids {
		h.Devices = append(h.Devices, &fleetdv1.AgentDevice{Id: id, Model: "fake"})
	}
	return &fleetdv1.ConnectRequest{Msg: &fleetdv1.ConnectRequest_Hello{Hello: h}}
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func stateOf(t *testing.T, pool *pgxpool.Pool, id string) fleet.State {
	d, err := store.GetDevice(context.Background(), pool, id)
	if err != nil {
		return fleet.Unknown
	}
	return d.State
}

func TestHelloRegistersDevices(t *testing.T) {
	as, pool, open := newAgentServer(t)
	s := open()
	if err := s.Send(hello("host-a", "esp-01", "esp-02")); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "agent registered", func() bool { return as.Connected("host-a") })
	for _, id := range []string{"esp-01", "esp-02"} {
		if got := stateOf(t, pool, id); got != fleet.Recovering {
			t.Errorf("%s state = %s, want RECOVERING", id, got)
		}
	}
	reports := as.Reports()
	if len(reports) != 1 || !reports[0].Connected || len(reports[0].Devices) != 2 {
		t.Errorf("reports = %+v", reports)
	}
	s.CloseSend()
	waitFor(t, "agent disconnected", func() bool { return !as.Connected("host-a") })
}

func TestFirstMessageMustBeHello(t *testing.T) {
	_, _, open := newAgentServer(t)
	s := open()
	s.Send(&fleetdv1.ConnectRequest{Msg: &fleetdv1.ConnectRequest_Heartbeat{Heartbeat: &fleetdv1.Heartbeat{}}})
	if _, err := s.Recv(); status.Code(err) != codes.InvalidArgument {
		t.Errorf("err = %v, want InvalidArgument", err)
	}
}

func TestUnhealthyHeartbeatStartsRecovery(t *testing.T) {
	as, pool, open := newAgentServer(t)
	s := open()
	s.Send(hello("host-a", "esp-01"))
	waitFor(t, "agent registered", func() bool { return as.Connected("host-a") })
	if _, err := store.Move(context.Background(), pool, "esp-01", fleet.Recovering, fleet.Available); err != nil {
		t.Fatal(err)
	}
	s.Send(&fleetdv1.ConnectRequest{Msg: &fleetdv1.ConnectRequest_Heartbeat{Heartbeat: &fleetdv1.Heartbeat{
		Health: []*fleetdv1.DeviceHealth{{DeviceId: "esp-01", Healthy: false, Error: "no PONG"}},
	}}})
	waitFor(t, "esp-01 RECOVERING", func() bool { return stateOf(t, pool, "esp-01") == fleet.Recovering })
}

func TestDispatch(t *testing.T) {
	as, _, open := newAgentServer(t)
	ctx := context.Background()

	if _, err := as.Dispatch(ctx, "host-a", &fleetdv1.Command{}); !errors.Is(err, ErrAgentNotConnected) {
		t.Fatalf("dispatch before connect err = %v, want ErrAgentNotConnected", err)
	}

	s := open()
	s.Send(hello("host-a", "esp-01"))
	waitFor(t, "agent registered", func() bool { return as.Connected("host-a") })

	// Play the agent: answer the first command we receive.
	go func() {
		cmd, err := recvCommand(s)
		if err != nil {
			return
		}
		s.Send(&fleetdv1.ConnectRequest{Msg: &fleetdv1.ConnectRequest_CommandResult{CommandResult: &fleetdv1.CommandResult{
			CommandId: cmd.GetCommandId(), Status: fleetdv1.CommandStatus_COMMAND_STATUS_OK, RecoveryStep: "reboot",
		}}})
	}()
	res, err := as.Dispatch(ctx, "host-a", &fleetdv1.Command{DeviceId: "esp-01", FencingToken: 3,
		Action: &fleetdv1.Command_Recover{Recover: &fleetdv1.Recover{}}})
	if err != nil {
		t.Fatal(err)
	}
	if res.GetStatus() != fleetdv1.CommandStatus_COMMAND_STATUS_OK || res.GetRecoveryStep() != "reboot" {
		t.Errorf("result = %v", res)
	}

	// No answer this time: the stream closes while Dispatch waits.
	go func() {
		recvCommand(s)
		s.CloseSend()
	}()
	if _, err := as.Dispatch(ctx, "host-a", &fleetdv1.Command{DeviceId: "esp-01"}); !errors.Is(err, ErrAgentNotConnected) {
		t.Errorf("dispatch on closing stream err = %v, want ErrAgentNotConnected", err)
	}
}

func TestDispatchTimeout(t *testing.T) {
	as, _, open := newAgentServer(t)
	s := open()
	s.Send(hello("host-a", "esp-01"))
	waitFor(t, "agent registered", func() bool { return as.Connected("host-a") })

	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	if _, err := as.Dispatch(ctx, "host-a", &fleetdv1.Command{DeviceId: "esp-01"}); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("err = %v, want DeadlineExceeded", err)
	}
}

func TestNewStreamReplacesOld(t *testing.T) {
	as, _, open := newAgentServer(t)
	old := open()
	old.Send(hello("host-a", "esp-01"))
	waitFor(t, "first stream", func() bool { return as.Connected("host-a") })

	fresh := open()
	fresh.Send(hello("host-a", "esp-01"))
	if _, err := recvCommand(old); status.Code(err) != codes.Aborted {
		t.Errorf("old stream err = %v, want Aborted", err)
	}
	waitFor(t, "still connected via new stream", func() bool { return as.Connected("host-a") })
}

// recvCommand returns the next Command, skipping LeaseState messages (fleetd sends one after Hello
// and after every heartbeat).
func recvCommand(s agentClientStream) (*fleetdv1.Command, error) {
	for {
		msg, err := s.Recv()
		if err != nil {
			return nil, err
		}
		if cmd := msg.GetCommand(); cmd != nil {
			return cmd, nil
		}
	}
}

func TestLeaseStateSentAfterHelloAndHeartbeat(t *testing.T) {
	as, pool, open := newAgentServer(t)
	s := open()
	s.Send(hello("host-a", "esp-01", "esp-02"))
	msg, err := s.Recv()
	if err != nil || msg.GetLeaseState() == nil || len(msg.GetLeaseState().GetLeasedDeviceIds()) != 0 {
		t.Fatalf("after hello got %v, %v; want empty LeaseState", msg, err)
	}
	waitFor(t, "agent registered", func() bool { return as.Connected("host-a") })
	if _, err := pool.Exec(context.Background(), `UPDATE devices SET state = 'LEASED' WHERE id = 'esp-02'`); err != nil {
		t.Fatal(err)
	}
	s.Send(&fleetdv1.ConnectRequest{Msg: &fleetdv1.ConnectRequest_Heartbeat{Heartbeat: &fleetdv1.Heartbeat{}}})
	msg, err = s.Recv()
	if ids := msg.GetLeaseState().GetLeasedDeviceIds(); err != nil || len(ids) != 1 || ids[0] != "esp-02" {
		t.Fatalf("after heartbeat got %v, %v; want LeaseState [esp-02]", msg, err)
	}
}
