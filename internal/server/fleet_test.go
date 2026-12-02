package server

import (
	"context"
	"io"
	"log/slog"
	"net"
	"os"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/durationpb"

	fleetdv1 "github.com/AbdullahKhalid786/fleetd/gen/fleetd/v1"
	"github.com/AbdullahKhalid786/fleetd/internal/fleet"
	"github.com/AbdullahKhalid786/fleetd/internal/scheduler"
	"github.com/AbdullahKhalid786/fleetd/internal/store"
	"github.com/AbdullahKhalid786/fleetd/internal/testdb"
)

func TestMain(m *testing.M) { os.Exit(testdb.Main(m)) }

var discard = slog.New(slog.NewTextHandler(io.Discard, nil))

// newClient serves a FleetServer over real gRPC on localhost, with the
// given devices seeded as AVAILABLE, and returns a client for it.
func newClient(t *testing.T, deviceIDs ...string) fleetdv1.FleetServiceClient {
	t.Helper()
	pool := testdb.New(t)
	for _, id := range deviceIDs {
		nd := store.NewDevice{ID: id, Model: "esp32s3", HostID: "h", Labels: map[string]string{"k": "v"}}
		if _, err := store.InsertDevice(context.Background(), pool, nd, fleet.Available); err != nil {
			t.Fatal(err)
		}
	}
	sched := scheduler.New(pool, nil, scheduler.Config{})

	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	gs := grpc.NewServer()
	fleetdv1.RegisterFleetServiceServer(gs, NewFleetServer(pool, sched, discard))
	go gs.Serve(lis)
	t.Cleanup(gs.Stop)

	conn, err := grpc.NewClient(lis.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	return fleetdv1.NewFleetServiceClient(conn)
}

func TestLeaseLifecycle(t *testing.T) {
	c := newClient(t, "esp-01")
	ctx := context.Background()

	res, err := c.Reserve(ctx, &fleetdv1.ReserveRequest{Model: "esp32s3", Owner: "alice", Ttl: durationpb.New(time.Minute)})
	if err != nil {
		t.Fatal(err)
	}
	lease := res.GetLease()
	if lease.GetDeviceId() != "esp-01" || lease.GetFencingToken() != 1 || lease.GetOwner() != "alice" {
		t.Fatalf("lease = %v", lease)
	}
	if got := lease.GetExpiresAt().AsTime().Sub(lease.GetCreatedAt().AsTime()); got != time.Minute {
		t.Errorf("lease length = %v, want 1m", got)
	}

	list, err := c.ListDevices(ctx, &fleetdv1.ListDevicesRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if d := list.GetDevices()[0]; d.GetState() != fleetdv1.DeviceState_DEVICE_STATE_LEASED || d.GetLabels()["k"] != "v" {
		t.Errorf("device = %v", d)
	}

	if _, err := c.Renew(ctx, &fleetdv1.RenewRequest{LeaseId: lease.GetLeaseId(), FencingToken: 1, Ttl: durationpb.New(time.Hour)}); err != nil {
		t.Fatalf("renew: %v", err)
	}
	if _, err := c.Release(ctx, &fleetdv1.ReleaseRequest{LeaseId: lease.GetLeaseId(), FencingToken: 1, MarkDirty: true}); err != nil {
		t.Fatalf("release: %v", err)
	}
	list, _ = c.ListDevices(ctx, &fleetdv1.ListDevicesRequest{})
	if s := list.GetDevices()[0].GetState(); s != fleetdv1.DeviceState_DEVICE_STATE_RECOVERING {
		t.Errorf("state after release = %v, want RECOVERING", s)
	}
}

func TestErrorCodes(t *testing.T) {
	c := newClient(t, "esp-01")
	ctx := context.Background()
	res, err := c.Reserve(ctx, &fleetdv1.ReserveRequest{Owner: "alice"})
	if err != nil {
		t.Fatal(err)
	}
	lease := res.GetLease()

	tests := []struct {
		name string
		call func() error
		want codes.Code
	}{
		{"nothing free", func() error {
			_, err := c.Reserve(ctx, &fleetdv1.ReserveRequest{Owner: "bob"})
			return err
		}, codes.ResourceExhausted},
		{"no owner", func() error {
			_, err := c.Reserve(ctx, &fleetdv1.ReserveRequest{})
			return err
		}, codes.InvalidArgument},
		{"ttl too long", func() error {
			_, err := c.Reserve(ctx, &fleetdv1.ReserveRequest{Owner: "bob", Ttl: durationpb.New(5 * time.Hour)})
			return err
		}, codes.InvalidArgument},
		{"stale token", func() error {
			_, err := c.Renew(ctx, &fleetdv1.RenewRequest{LeaseId: lease.GetLeaseId(), FencingToken: 99})
			return err
		}, codes.FailedPrecondition},
		{"unknown lease", func() error {
			_, err := c.Release(ctx, &fleetdv1.ReleaseRequest{LeaseId: "00000000-0000-0000-0000-000000000000", FencingToken: 1})
			return err
		}, codes.NotFound},
		{"flash with empty image", func() error {
			stream, err := c.Flash(ctx, &fleetdv1.FlashRequest{LeaseId: lease.GetLeaseId(), FencingToken: lease.GetFencingToken()})
			if err != nil {
				return err
			}
			_, err = stream.Recv()
			return err
		}, codes.InvalidArgument},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := status.Code(tc.call()); got != tc.want {
				t.Errorf("code = %v, want %v", got, tc.want)
			}
		})
	}
}
