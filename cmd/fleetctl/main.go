// Command fleetctl is the fleetd client for developers and CI (docs/spec.md section 12).
//
//	fleetctl ls
//	fleetctl reserve --model esp32-s3 --ttl 15m [--env-file lease.env]
//	fleetctl flash <lease> <file>
//	fleetctl probe-serial <lease>          console session: send PING, expect PONG
//	fleetctl release <lease> [--dirty]
//
// The fencing token comes from --token or FLEETCTL_TOKEN, and <lease> may be omitted when
// FLEETCTL_LEASE is set, so CI steps can chain: reserve writes both into an env file.
package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/protobuf/types/known/durationpb"

	fleetdv1 "github.com/AbdullahKhalid786/fleetd/gen/fleetd/v1"
)

var (
	addr  string
	token int64
)

func main() {
	root := &cobra.Command{Use: "fleetctl", Short: "Lease, flash and talk to fleetd devices", SilenceUsage: true}
	root.PersistentFlags().StringVar(&addr, "addr", envOr("FLEETD_ADDR", "localhost:7070"), "fleetd gRPC address (FLEETD_ADDR)")
	root.PersistentFlags().Int64Var(&token, "token", envInt("FLEETCTL_TOKEN"), "fencing token of the lease (FLEETCTL_TOKEN)")
	root.AddCommand(lsCmd(), reserveCmd(), flashCmd(), releaseCmd(), probeSerialCmd())
	if err := root.Execute(); err != nil {
		os.Exit(1)
	}
}

func client() (fleetdv1.FleetServiceClient, func(), error) {
	conn, err := grpc.NewClient(addr, grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithDefaultCallOptions(grpc.MaxCallSendMsgSize(17<<20)))
	if err != nil {
		return nil, nil, err
	}
	return fleetdv1.NewFleetServiceClient(conn), func() { conn.Close() }, nil
}

// leaseArg returns args[0] or FLEETCTL_LEASE.
func leaseArg(args []string) (string, error) {
	if len(args) > 0 {
		return args[0], nil
	}
	if l := os.Getenv("FLEETCTL_LEASE"); l != "" {
		return l, nil
	}
	return "", errors.New("lease ID required (argument or FLEETCTL_LEASE)")
}

func lsCmd() *cobra.Command {
	return &cobra.Command{Use: "ls", Short: "List devices", RunE: func(cmd *cobra.Command, _ []string) error {
		c, done, err := client()
		if err != nil {
			return err
		}
		defer done()
		res, err := c.ListDevices(cmd.Context(), &fleetdv1.ListDevicesRequest{})
		if err != nil {
			return err
		}
		fmt.Printf("%-8s %-12s %-12s %s\n", "ID", "MODEL", "STATE", "HOST")
		for _, d := range res.GetDevices() {
			fmt.Printf("%-8s %-12s %-12s %s\n", d.GetId(), d.GetModel(),
				strings.TrimPrefix(d.GetState().String(), "DEVICE_STATE_"), d.GetHostId())
		}
		return nil
	}}
}

func reserveCmd() *cobra.Command {
	var model, owner, envFile string
	var ttl, wait time.Duration
	cmd := &cobra.Command{Use: "reserve", Short: "Lease a free device", RunE: func(cmd *cobra.Command, _ []string) error {
		c, done, err := client()
		if err != nil {
			return err
		}
		defer done()
		ctx, cancel := context.WithTimeout(cmd.Context(), wait)
		defer cancel()
		res, err := c.Reserve(ctx, &fleetdv1.ReserveRequest{Model: model, Owner: owner, Ttl: durationpb.New(ttl)})
		if err != nil {
			return err
		}
		l := res.GetLease()
		fmt.Printf("lease %s device %s token %d expires %s\n", l.GetLeaseId(), l.GetDeviceId(),
			l.GetFencingToken(), l.GetExpiresAt().AsTime().Format(time.RFC3339))
		if envFile != "" { // KEY=value lines: works for `source` and for $GITHUB_ENV
			env := fmt.Sprintf("FLEETCTL_LEASE=%s\nFLEETCTL_TOKEN=%d\nFLEETCTL_DEVICE=%s\n",
				l.GetLeaseId(), l.GetFencingToken(), l.GetDeviceId())
			f, err := os.OpenFile(envFile, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
			if err != nil {
				return err
			}
			defer f.Close()
			if _, err := f.WriteString(env); err != nil {
				return err
			}
		}
		return nil
	}}
	cmd.Flags().StringVar(&model, "model", "", "device model, e.g. esp32-s3")
	cmd.Flags().StringVar(&owner, "owner", envOr("USER", "fleetctl"), "lease owner")
	cmd.Flags().DurationVar(&ttl, "ttl", 30*time.Minute, "lease TTL")
	cmd.Flags().DurationVar(&wait, "wait", 5*time.Minute, "how long to wait for a free device")
	cmd.Flags().StringVar(&envFile, "env-file", "", "append FLEETCTL_LEASE/TOKEN/DEVICE lines here (e.g. $GITHUB_ENV)")
	return cmd
}

func flashCmd() *cobra.Command {
	return &cobra.Command{Use: "flash [lease] <file>", Short: "Flash user firmware (ESP32: a merged .bin)", Args: cobra.RangeArgs(1, 2),
		RunE: func(cmd *cobra.Command, args []string) error {
			lease, err := leaseArg(args[:len(args)-1])
			if err != nil {
				return err
			}
			img, err := os.ReadFile(args[len(args)-1])
			if err != nil {
				return err
			}
			c, done, err := client()
			if err != nil {
				return err
			}
			defer done()
			stream, err := c.Flash(cmd.Context(), &fleetdv1.FlashRequest{LeaseId: lease, FencingToken: token, Image: img})
			if err != nil {
				return err
			}
			for {
				p, err := stream.Recv()
				if errors.Is(err, io.EOF) {
					return nil
				}
				if err != nil {
					return err
				}
				fmt.Printf("flash: %3d%% %s\n", p.GetPercent(), p.GetStage())
			}
		}}
}

func releaseCmd() *cobra.Command {
	var dirty bool
	cmd := &cobra.Command{Use: "release [lease]", Short: "End a lease (device is cleaned before reuse)", Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			lease, err := leaseArg(args)
			if err != nil {
				return err
			}
			c, done, err := client()
			if err != nil {
				return err
			}
			defer done()
			if _, err := c.Release(cmd.Context(), &fleetdv1.ReleaseRequest{LeaseId: lease, FencingToken: token, MarkDirty: dirty}); err != nil {
				return err
			}
			fmt.Println("released", lease)
			return nil
		}}
	cmd.Flags().BoolVar(&dirty, "dirty", false, "force a golden reflash before reuse")
	return cmd
}

// probeSerialCmd opens a console session, sends PING and expects a PONG line: the CI serial test.
func probeSerialCmd() *cobra.Command {
	var timeout time.Duration
	cmd := &cobra.Command{Use: "probe-serial [lease]", Short: "Send PING over the console, expect PONG", Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			lease, err := leaseArg(args)
			if err != nil {
				return err
			}
			c, done, err := client()
			if err != nil {
				return err
			}
			defer done()
			ctx, cancel := context.WithTimeout(cmd.Context(), timeout)
			defer cancel()
			stream, err := c.Console(ctx)
			if err != nil {
				return err
			}
			if err := stream.Send(&fleetdv1.ConsoleRequest{Msg: &fleetdv1.ConsoleRequest_Start{
				Start: &fleetdv1.ConsoleStart{LeaseId: lease, FencingToken: token}}}); err != nil {
				return err
			}
			// The firmware may still be booting right after a flash: re-send PING every second.
			go func() {
				for ctx.Err() == nil {
					_ = stream.Send(&fleetdv1.ConsoleRequest{Msg: &fleetdv1.ConsoleRequest_Data{Data: []byte("\nPING\n")}})
					time.Sleep(time.Second)
				}
			}()
			var got strings.Builder
			for {
				res, err := stream.Recv()
				if err != nil {
					return fmt.Errorf("no PONG (received %q): %w", got.String(), err)
				}
				got.Write(res.GetData())
				if strings.Contains(got.String(), "PONG") {
					fmt.Println("probe-serial: PONG received")
					_ = stream.CloseSend()
					return nil
				}
			}
		}}
	cmd.Flags().DurationVar(&timeout, "timeout", 20*time.Second, "give up after this long")
	return cmd
}

func envOr(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

func envInt(k string) int64 {
	n, _ := strconv.ParseInt(os.Getenv(k), 10, 64)
	return n
}
