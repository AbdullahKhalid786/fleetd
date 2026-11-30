package controlplane

import (
	"context"
	"io"
	"log/slog"
	"net"
	"os"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"

	fleetdv1 "github.com/AbdullahKhalid786/fleetd/gen/fleetd/v1"
	"github.com/AbdullahKhalid786/fleetd/internal/testdb"
)

func TestMain(m *testing.M) { os.Exit(testdb.Main(m)) }

// TestRunServesAndShutsDown starts fleetd with --dev-seed, lists the seeded
// devices over gRPC, then cancels the context and expects a clean exit.
func TestRunServesAndShutsDown(t *testing.T) {
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- Run(ctx, Config{
			DatabaseURL: testdb.NewURL(t),
			Listener:    lis,
			DevSeed:     true,
			Log:         slog.New(slog.NewTextHandler(io.Discard, nil)),
		})
	}()

	conn, err := grpc.NewClient(lis.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	client := fleetdv1.NewFleetServiceClient(conn)

	var devices []*fleetdv1.Device
	deadline := time.Now().Add(10 * time.Second)
	for len(devices) != 3 && time.Now().Before(deadline) {
		res, err := client.ListDevices(ctx, &fleetdv1.ListDevicesRequest{})
		if err == nil {
			devices = res.GetDevices()
		}
		time.Sleep(50 * time.Millisecond)
	}
	if len(devices) != 3 {
		t.Fatalf("seeded devices = %v, want 3", devices)
	}

	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Errorf("Run returned %v, want nil", err)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("Run did not return after cancel")
	}
}
