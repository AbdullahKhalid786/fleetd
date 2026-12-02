package agent

import (
	"context"
	"io"
	"log/slog"
	"net"
	"path/filepath"
	"testing"
	"time"

	"google.golang.org/grpc"

	fleetdv1 "github.com/AbdullahKhalid786/fleetd/gen/fleetd/v1"
	"github.com/AbdullahKhalid786/fleetd/internal/driver/fake"
)

type agentStream = grpc.BidiStreamingServer[fleetdv1.ConnectRequest, fleetdv1.ConnectResponse]

// fakeFleetd accepts Connect streams and hands each one to the test. A
// stream stays open until the test sends on kick (one send ends one stream).
type fakeFleetd struct {
	fleetdv1.UnimplementedAgentServiceServer
	streams chan agentStream
	kick    chan struct{}
}

func (f *fakeFleetd) Connect(stream agentStream) error {
	f.streams <- stream
	select {
	case <-f.kick:
	case <-stream.Context().Done():
	}
	return nil
}

func startAgent(t *testing.T) (*Agent, *fakeFleetd) {
	t.Helper()
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ff := &fakeFleetd{streams: make(chan agentStream, 4), kick: make(chan struct{})}
	gs := grpc.NewServer()
	fleetdv1.RegisterAgentServiceServer(gs, ff)
	go gs.Serve(lis)
	t.Cleanup(gs.Stop)

	cfg := Config{
		HostID:        "host-a",
		FleetdAddress: lis.Addr().String(),
		StateFile:     filepath.Join(t.TempDir(), "fencing.json"),
		Devices: []DeviceConfig{
			{ID: "esp-01", Model: "esp32s3", Driver: "fake", Labels: map[string]string{"rack": "a"}},
			{ID: "esp-02", Model: "esp32s3", Driver: "fake"},
		},
		HeartbeatInterval: 50 * time.Millisecond,
		ReconnectMin:      20 * time.Millisecond,
		ReconnectMax:      100 * time.Millisecond,
	}.withDefaults()
	a, err := New(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- a.Run(ctx) }()
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil {
			t.Errorf("Run: %v", err)
		}
	})
	return a, ff
}

func nextStream(t *testing.T, ff *fakeFleetd) agentStream {
	t.Helper()
	select {
	case s := <-ff.streams:
		return s
	case <-time.After(5 * time.Second):
		t.Fatal("agent did not connect")
		return nil
	}
}

// recvUntil reads messages until match returns true, skipping others.
func recvUntil(t *testing.T, s agentStream, match func(*fleetdv1.ConnectRequest) bool) *fleetdv1.ConnectRequest {
	t.Helper()
	got := make(chan *fleetdv1.ConnectRequest, 1)
	go func() {
		for {
			msg, err := s.Recv()
			if err != nil {
				close(got)
				return
			}
			if match(msg) {
				got <- msg
				return
			}
		}
	}()
	select {
	case msg, ok := <-got:
		if !ok {
			t.Fatal("stream closed while waiting")
		}
		return msg
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for message")
		return nil
	}
}

func sendCommand(t *testing.T, s agentStream, cmd *fleetdv1.Command) *fleetdv1.CommandResult {
	t.Helper()
	if err := s.Send(&fleetdv1.ConnectResponse{Msg: &fleetdv1.ConnectResponse_Command{Command: cmd}}); err != nil {
		t.Fatal(err)
	}
	msg := recvUntil(t, s, func(m *fleetdv1.ConnectRequest) bool {
		return m.GetCommandResult().GetCommandId() == cmd.GetCommandId()
	})
	return msg.GetCommandResult()
}

func recoverCmd(id, device string, token int64) *fleetdv1.Command {
	return &fleetdv1.Command{CommandId: id, DeviceId: device, FencingToken: token,
		Action: &fleetdv1.Command_Recover{Recover: &fleetdv1.Recover{}}}
}

func TestAgentSession(t *testing.T) {
	a, ff := startAgent(t)
	s := nextStream(t, ff)

	first, err := s.Recv()
	if err != nil {
		t.Fatal(err)
	}
	hello := first.GetHello()
	if hello.GetHostId() != "host-a" || len(hello.GetDevices()) != 2 ||
		hello.GetDevices()[0].GetLabels()["rack"] != "a" {
		t.Fatalf("first message = %v, want Hello with 2 devices", first)
	}
	hb := recvUntil(t, s, func(m *fleetdv1.ConnectRequest) bool { return m.GetHeartbeat() != nil }).GetHeartbeat()
	if len(hb.GetHealth()) != 2 || !hb.GetHealth()[0].GetHealthy() {
		t.Errorf("heartbeat = %v, want 2 healthy devices", hb)
	}

	a.Driver("esp-02").(*fake.Driver).Break("esp-02", 1000)
	tests := []struct {
		name     string
		cmd      *fleetdv1.Command
		want     fleetdv1.CommandStatus
		wantStep string
	}{
		{"recover healthy", recoverCmd("c1", "esp-01", 2), fleetdv1.CommandStatus_COMMAND_STATUS_OK, "none"},
		{"recover broken", recoverCmd("c2", "esp-02", 2), fleetdv1.CommandStatus_COMMAND_STATUS_FAILED, ""},
		{"stale token", recoverCmd("c3", "esp-01", 1), fleetdv1.CommandStatus_COMMAND_STATUS_STALE_TOKEN, ""},
		{"unknown device", recoverCmd("c4", "nope", 9), fleetdv1.CommandStatus_COMMAND_STATUS_UNKNOWN_DEVICE, ""},
		{"reboot", &fleetdv1.Command{CommandId: "c5", DeviceId: "esp-01", FencingToken: 2,
			Action: &fleetdv1.Command_Reboot{Reboot: &fleetdv1.Reboot{}}}, fleetdv1.CommandStatus_COMMAND_STATUS_OK, ""},
		{"console not yet", &fleetdv1.Command{CommandId: "c6", DeviceId: "esp-01", FencingToken: 2,
			Action: &fleetdv1.Command_ConsoleOpen{ConsoleOpen: &fleetdv1.ConsoleOpen{}}}, fleetdv1.CommandStatus_COMMAND_STATUS_NOT_SUPPORTED, ""},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			res := sendCommand(t, s, tc.cmd)
			if res.GetStatus() != tc.want || res.GetRecoveryStep() != tc.wantStep {
				t.Errorf("result = %v, want status %v step %q", res, tc.want, tc.wantStep)
			}
		})
	}
	if got := a.Fencing().Highest("esp-01"); got != 2 {
		t.Errorf("highest token for esp-01 = %d, want 2", got)
	}
}

func TestAgentReconnectsAndResendsHello(t *testing.T) {
	_, ff := startAgent(t)
	s := nextStream(t, ff)
	if msg, err := s.Recv(); err != nil || msg.GetHello() == nil {
		t.Fatalf("first message = %v, %v", msg, err)
	}
	ff.kick <- struct{}{} // end the stream from the server side

	s2 := nextStream(t, ff)
	msg, err := s2.Recv()
	if err != nil || msg.GetHello() == nil {
		t.Fatalf("after reconnect first message = %v, %v; want Hello", msg, err)
	}
}

// A leased device must not be probed (the fake has no presence check, so it is skipped entirely);
// once fleetd's LeaseState no longer lists it, probing resumes.
func TestLeasedDeviceNotProbed(t *testing.T) {
	a, ff := startAgent(t)
	s := nextStream(t, ff)
	recvUntil(t, s, func(m *fleetdv1.ConnectRequest) bool { return m.GetHello() != nil })
	f := a.Driver("esp-01").(*fake.Driver)

	if err := s.Send(&fleetdv1.ConnectResponse{Msg: &fleetdv1.ConnectResponse_LeaseState{
		LeaseState: &fleetdv1.LeaseState{LeasedDeviceIds: []string{"esp-01"}}}}); err != nil {
		t.Fatal(err)
	}
	time.Sleep(100 * time.Millisecond) // let the in-flight heartbeat round finish
	before := countCalls(f, "probe esp-01")
	time.Sleep(200 * time.Millisecond) // ~4 heartbeat rounds
	if n := countCalls(f, "probe esp-01") - before; n != 0 {
		t.Fatalf("leased device probed %d times", n)
	}

	if err := s.Send(&fleetdv1.ConnectResponse{Msg: &fleetdv1.ConnectResponse_LeaseState{
		LeaseState: &fleetdv1.LeaseState{}}}); err != nil {
		t.Fatal(err)
	}
	time.Sleep(200 * time.Millisecond)
	if countCalls(f, "probe esp-01") == before {
		t.Fatal("probing did not resume after the lease ended")
	}
}

// User firmware flashed during a lease makes the next Recover reflash first.
func TestDirtyDeviceReflashedOnRecover(t *testing.T) {
	a, ff := startAgent(t)
	s := nextStream(t, ff)
	f := a.Driver("esp-01").(*fake.Driver)
	res := sendCommand(t, s, &fleetdv1.Command{CommandId: "c1", DeviceId: "esp-01", FencingToken: 1,
		Action: &fleetdv1.Command_Flash{Flash: &fleetdv1.Flash{Image: []byte("user")}}})
	if res.GetStatus() != fleetdv1.CommandStatus_COMMAND_STATUS_OK {
		t.Fatalf("flash: %v", res)
	}
	flashes := countCalls(f, "flash esp-01")
	res = sendCommand(t, s, recoverCmd("c2", "esp-01", 2))
	if res.GetStatus() != fleetdv1.CommandStatus_COMMAND_STATUS_OK || res.GetRecoveryStep() != "reflash" {
		t.Fatalf("recover: %v, want OK with step reflash", res)
	}
	if countCalls(f, "flash esp-01") != flashes+1 {
		t.Error("no golden flash before the ladder")
	}
	// Clean now: another Recover does not reflash.
	res = sendCommand(t, s, recoverCmd("c3", "esp-01", 2))
	if res.GetRecoveryStep() != "none" {
		t.Errorf("second recover step %q, want none", res.GetRecoveryStep())
	}
}

func countCalls(f *fake.Driver, call string) int {
	n := 0
	for _, c := range f.Calls() {
		if c == call {
			n++
		}
	}
	return n
}
