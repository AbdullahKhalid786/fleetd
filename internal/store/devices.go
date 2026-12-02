package store

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/AbdullahKhalid786/fleetd/internal/fleet"
)

// Device is a row of the devices table: the domain fleet.Device plus the
// columns only the control plane cares about.
type Device struct {
	fleet.Device
	FencingToken  int64
	NeedsReflash  bool
	LastUsedAt    *time.Time // nil if never leased
	LastHeartbeat *time.Time // nil if never heard from
}

// NewDevice describes a device to insert (from an agent's Hello or a seed).
type NewDevice struct {
	ID     string
	Model  string
	HostID string
	Labels map[string]string
}

const deviceColumns = `id, model, host_id, labels, state, fencing_token,
	consecutive_failures, needs_reflash, last_used_at, last_heartbeat`

// scanDevice reads one row selected with deviceColumns.
func scanDevice(row pgx.Row) (Device, error) {
	var d Device
	var state string
	err := row.Scan(&d.ID, &d.Model, &d.HostID, &d.Labels, &state, &d.FencingToken,
		&d.ConsecutiveFailures, &d.NeedsReflash, &d.LastUsedAt, &d.LastHeartbeat)
	if err != nil {
		return Device{}, err
	}
	if d.State, err = fleet.ParseState(state); err != nil {
		return Device{}, err
	}
	return d, nil
}

// ListDevices returns every device, ordered by ID.
func ListDevices(ctx context.Context, db DBTX) ([]Device, error) {
	rows, err := db.Query(ctx, "SELECT "+deviceColumns+" FROM devices ORDER BY id")
	if err != nil {
		return nil, fmt.Errorf("list devices: %w", err)
	}
	devices, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (Device, error) {
		return scanDevice(r)
	})
	if err != nil {
		return nil, fmt.Errorf("list devices: %w", err)
	}
	return devices, nil
}

// GetDevice returns one device.
func GetDevice(ctx context.Context, db DBTX, id string) (Device, error) {
	d, err := scanDevice(db.QueryRow(ctx, "SELECT "+deviceColumns+" FROM devices WHERE id = $1", id))
	if errors.Is(err, pgx.ErrNoRows) {
		return Device{}, fmt.Errorf("get device %s: %w", id, ErrDeviceNotFound)
	}
	if err != nil {
		return Device{}, fmt.Errorf("get device %s: %w", id, err)
	}
	return d, nil
}

// LockDevice reads a device and locks its row until the transaction ends.
// Every transaction that touches both a device and its lease locks the
// device first, so two transactions can never wait on each other in a cycle.
func LockDevice(ctx context.Context, tx pgx.Tx, id string) (Device, error) {
	d, err := scanDevice(tx.QueryRow(ctx,
		"SELECT "+deviceColumns+" FROM devices WHERE id = $1 FOR UPDATE", id))
	if errors.Is(err, pgx.ErrNoRows) {
		return Device{}, fmt.Errorf("lock device %s: %w", id, ErrDeviceNotFound)
	}
	if err != nil {
		return Device{}, fmt.Errorf("lock device %s: %w", id, err)
	}
	return d, nil
}

// InsertDevice adds a device in the given state, or does nothing if a
// device with that ID already exists. It reports whether a row was added.
func InsertDevice(ctx context.Context, db DBTX, nd NewDevice, state fleet.State) (bool, error) {
	labels := nd.Labels
	if labels == nil {
		labels = map[string]string{}
	}
	tag, err := db.Exec(ctx, `INSERT INTO devices (id, model, host_id, labels, state)
		VALUES ($1, $2, $3, $4, $5) ON CONFLICT (id) DO NOTHING`,
		nd.ID, nd.Model, nd.HostID, labels, state.String())
	if err != nil {
		return false, fmt.Errorf("insert device %s: %w", nd.ID, err)
	}
	return tag.RowsAffected() == 1, nil
}

// TransitionDevice moves a device from state from to state to, inside tx,
// applying every side effect of the move in one place:
//
//   - the move must be legal (fleet.CanTransition) and the device must
//     currently be in from, otherwise ErrStateMismatch;
//   - ConsecutiveFailures is updated by fleet.Device.Transition;
//   - the fencing token is incremented on entering LEASED and again on
//     leaving it, so an old lease holder's token is stale for every later
//     command, including recovery;
//   - leaving LEASED ends the device's active lease;
//   - entering LEASED stamps last_used_at;
//   - entering AVAILABLE clears needs_reflash and sends NOTIFY
//     device_available, delivered when tx commits.
func TransitionDevice(ctx context.Context, tx pgx.Tx, id string, from, to fleet.State) (Device, error) {
	d, err := LockDevice(ctx, tx, id)
	if err != nil {
		return Device{}, err
	}
	if d.State != from {
		return Device{}, fmt.Errorf("device %s is %s, expected %s: %w", id, d.State, from, ErrStateMismatch)
	}
	if err := d.Transition(to); err != nil {
		return Device{}, err
	}
	if from == fleet.Leased || to == fleet.Leased {
		d.FencingToken++
	}
	if from == fleet.Leased {
		if _, err := tx.Exec(ctx, `UPDATE leases SET released_at = clock_timestamp()
			WHERE device_id = $1 AND released_at IS NULL`, id); err != nil {
			return Device{}, fmt.Errorf("end lease of %s: %w", id, err)
		}
	}
	if to == fleet.Available {
		d.NeedsReflash = false
	}
	_, err = tx.Exec(ctx, `UPDATE devices SET state = $2, consecutive_failures = $3,
		fencing_token = $4, needs_reflash = $5,
		last_used_at = CASE WHEN $2 = 'LEASED' THEN clock_timestamp() ELSE last_used_at END
		WHERE id = $1`,
		id, to.String(), d.ConsecutiveFailures, d.FencingToken, d.NeedsReflash)
	if err != nil {
		return Device{}, fmt.Errorf("update device %s: %w", id, err)
	}
	if to == fleet.Available {
		if _, err := tx.Exec(ctx, "SELECT pg_notify($1, $2)", AvailableChannel, id); err != nil {
			return Device{}, fmt.Errorf("notify %s: %w", id, err)
		}
	}
	return d, nil
}

// AvailableChannel is the LISTEN/NOTIFY channel announcing that a device
// became AVAILABLE. The payload is the device ID.
const AvailableChannel = "device_available"

// MarkNeedsReflash makes the device's next recovery reflash it first.
func MarkNeedsReflash(ctx context.Context, db DBTX, id string) error {
	if _, err := db.Exec(ctx, "UPDATE devices SET needs_reflash = true WHERE id = $1", id); err != nil {
		return fmt.Errorf("mark %s for reflash: %w", id, err)
	}
	return nil
}

// UpsertReportedDevice records a device an agent reported in its Hello. A
// new device is inserted as RECOVERING (it is cleaned before first use);
// an existing one keeps its state but gets the reported model, labels and
// host. It reports whether the device was new.
func UpsertReportedDevice(ctx context.Context, db DBTX, nd NewDevice) (bool, error) {
	labels := nd.Labels
	if labels == nil {
		labels = map[string]string{}
	}
	var inserted bool
	// xmax = 0 is the standard Postgres trick to tell an INSERT from the
	// UPDATE branch of ON CONFLICT: freshly inserted rows have no xmax.
	err := db.QueryRow(ctx, `INSERT INTO devices (id, model, host_id, labels, state, last_heartbeat)
		VALUES ($1, $2, $3, $4, 'RECOVERING', clock_timestamp())
		ON CONFLICT (id) DO UPDATE SET model = EXCLUDED.model, host_id = EXCLUDED.host_id,
			labels = EXCLUDED.labels, last_heartbeat = EXCLUDED.last_heartbeat
		RETURNING xmax = 0`, nd.ID, nd.Model, nd.HostID, labels).Scan(&inserted)
	if err != nil {
		return false, fmt.Errorf("upsert device %s: %w", nd.ID, err)
	}
	return inserted, nil
}

// TouchDevices sets last_heartbeat to now for the given devices of a host.
func TouchDevices(ctx context.Context, db DBTX, hostID string, ids []string) error {
	_, err := db.Exec(ctx, `UPDATE devices SET last_heartbeat = clock_timestamp()
		WHERE host_id = $1 AND id = ANY($2)`, hostID, ids)
	if err != nil {
		return fmt.Errorf("touch devices of %s: %w", hostID, err)
	}
	return nil
}

// ListDevicesInState returns the devices currently in state, ordered by ID.
func ListDevicesInState(ctx context.Context, db DBTX, state fleet.State) ([]Device, error) {
	rows, err := db.Query(ctx, "SELECT "+deviceColumns+" FROM devices WHERE state = $1 ORDER BY id", state.String())
	if err != nil {
		return nil, fmt.Errorf("list %s devices: %w", state, err)
	}
	devices, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (Device, error) {
		return scanDevice(r)
	})
	if err != nil {
		return nil, fmt.Errorf("list %s devices: %w", state, err)
	}
	return devices, nil
}

// Move runs TransitionDevice in a transaction of its own.
func Move(ctx context.Context, pool *pgxpool.Pool, id string, from, to fleet.State) (Device, error) {
	var d Device
	err := InTx(ctx, pool, func(tx pgx.Tx) error {
		var err error
		d, err = TransitionDevice(ctx, tx, id, from, to)
		return err
	})
	return d, err
}

// LeasedDeviceIDs returns the IDs of host's devices that are currently LEASED.
func LeasedDeviceIDs(ctx context.Context, db DBTX, hostID string) ([]string, error) {
	rows, err := db.Query(ctx, `SELECT id FROM devices WHERE host_id = $1 AND state = 'LEASED' ORDER BY id`, hostID)
	if err != nil {
		return nil, fmt.Errorf("leased devices of %s: %w", hostID, err)
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return nil, fmt.Errorf("leased devices of %s: %w", hostID, err)
	}
	return ids, nil
}
