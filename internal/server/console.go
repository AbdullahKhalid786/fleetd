package server

import (
	"context"
	"fmt"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	fleetdv1 "github.com/AbdullahKhalid786/fleetd/gen/fleetd/v1"
)

// Console relays a leased device's console: client data -> ConsoleData commands to the agent;
// agent ConsoleOutput -> client. Minimal relay: one console per device, output dropped if the
// client can't keep up.
func (s *FleetServer) Console(stream grpc.BidiStreamingServer[fleetdv1.ConsoleRequest, fleetdv1.ConsoleResponse]) error {
	ctx := stream.Context()
	first, err := stream.Recv()
	if err != nil {
		return err
	}
	start := first.GetStart()
	if start == nil {
		return status.Error(codes.InvalidArgument, "first message must be ConsoleStart")
	}
	if s.Agents == nil {
		return status.Error(codes.Unavailable, "no agent server")
	}
	deviceID, host, err := s.activeLease(ctx, start.GetLeaseId(), start.GetFencingToken())
	if err != nil {
		return err
	}
	out, unsubscribe, err := s.Agents.SubscribeConsole(deviceID)
	if err != nil {
		return status.Error(codes.FailedPrecondition, err.Error())
	}
	defer unsubscribe()

	token := start.GetFencingToken()
	command := func(c context.Context, cmd *fleetdv1.Command) error {
		cmd.DeviceId, cmd.FencingToken = deviceID, token
		c, cancel := context.WithTimeout(c, 30*time.Second)
		defer cancel()
		res, err := s.Agents.Dispatch(c, host, cmd)
		if err != nil {
			return status.Error(codes.Unavailable, fmt.Sprintf("agent: %v", err))
		}
		if res.GetStatus() != fleetdv1.CommandStatus_COMMAND_STATUS_OK {
			return status.Error(codes.Aborted, fmt.Sprintf("console %s: %s", res.GetStatus(), res.GetError()))
		}
		return nil
	}
	if err := command(ctx, &fleetdv1.Command{Action: &fleetdv1.Command_ConsoleOpen{ConsoleOpen: &fleetdv1.ConsoleOpen{}}}); err != nil {
		return err
	}
	// Always close on the agent side, even if the client vanished (ctx is then cancelled).
	defer command(context.WithoutCancel(ctx), &fleetdv1.Command{Action: &fleetdv1.Command_ConsoleClose{ConsoleClose: &fleetdv1.ConsoleClose{}}})

	// Client -> agent in its own goroutine; this goroutine forwards agent -> client.
	clientErr := make(chan error, 1)
	go func() {
		for {
			msg, err := stream.Recv()
			if err != nil {
				clientErr <- err
				return
			}
			if data := msg.GetData(); len(data) > 0 {
				if err := command(ctx, &fleetdv1.Command{Action: &fleetdv1.Command_ConsoleData{ConsoleData: &fleetdv1.ConsoleData{Data: data}}}); err != nil {
					clientErr <- err
					return
				}
			}
		}
	}()
	for {
		select {
		case data := <-out:
			if err := stream.Send(&fleetdv1.ConsoleResponse{Data: data}); err != nil {
				return err
			}
		case <-clientErr: // client closed its side (io.EOF) or failed: end the session
			return nil
		case <-ctx.Done():
			return nil
		}
	}
}
