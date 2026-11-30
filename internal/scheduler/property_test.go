package scheduler

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/AbdullahKhalid786/fleetd/internal/fleet"
	"github.com/AbdullahKhalid786/fleetd/internal/store"
	"github.com/AbdullahKhalid786/fleetd/internal/testdb"
)

// Property test (spec section 16): many random lease operations from many
// goroutines against real Postgres, with control-plane restarts, checking
// that the safety invariants never break.
//
// Run with: make property   (skipped by go test -short)

const (
	propOps      = 10_000
	propWorkers  = 50
	propDevices  = 20
	propRestarts = 4
)

// instance is one "fleetd process": its own pool, scheduler, listener,
// reaper and a stand-in for the recovery loop. Restarting means cancelling
// everything (in-flight transactions roll back, like a crash) and building
// a new instance against the same database.
type instance struct {
	ctx    context.Context
	cancel context.CancelFunc
	pool   *pgxpool.Pool
	sched  *Scheduler
	wg     sync.WaitGroup
}

func startInstance(t *testing.T, dbURL string) *instance {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	// 50 workers share one pool; the default (8 connections) would make
	// most operations time out waiting for a connection.
	pool, err := store.Open(ctx, dbURL+"&pool_max_conns=30")
	if err != nil {
		t.Fatalf("start instance: %v", err)
	}
	l := NewListener(pool, discard)
	in := &instance{ctx: ctx, cancel: cancel, pool: pool}
	in.sched = New(pool, l, Config{ExpiryGrace: 50 * time.Millisecond, PollInterval: 100 * time.Millisecond})
	in.wg.Go(func() { l.Run(ctx) })
	in.wg.Go(func() { in.sched.RunReaper(ctx, 20*time.Millisecond, discard) })
	in.wg.Go(func() { fakeRecoveryLoop(ctx, pool) })
	return in
}

func (in *instance) stop() {
	in.cancel()
	in.wg.Wait()
	in.pool.Close()
}

// fakeRecoveryLoop stands in for Phase 3's recovery: every RECOVERING
// device becomes AVAILABLE shortly after, so the pool doesn't drain.
func fakeRecoveryLoop(ctx context.Context, pool *pgxpool.Pool) {
	for ctx.Err() == nil {
		rows, err := pool.Query(ctx, "SELECT id FROM devices WHERE state = 'RECOVERING'")
		if err == nil {
			ids, _ := pgx.CollectRows(rows, pgx.RowTo[string])
			for _, id := range ids {
				store.InTx(ctx, pool, func(tx pgx.Tx) error {
					_, err := store.TransitionDevice(ctx, tx, id, fleet.Recovering, fleet.Available)
					return err
				})
			}
		}
		select {
		case <-ctx.Done():
		case <-time.After(10 * time.Millisecond):
		}
	}
}

// book is the test's own record of every token it was ever issued.
type book struct {
	mu     sync.Mutex
	issued map[string]map[int64]bool // device -> tokens issued
	latest map[string]int64          // device -> highest token issued so far
}

// record notes a newly issued token. Issuing the same token twice for a
// device is a violation.
func (b *book) record(l Lease) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.issued[l.DeviceID] == nil {
		b.issued[l.DeviceID] = map[int64]bool{}
	}
	if b.issued[l.DeviceID][l.FencingToken] {
		return fmt.Errorf("token %d issued twice for %s", l.FencingToken, l.DeviceID)
	}
	b.issued[l.DeviceID][l.FencingToken] = true
	b.latest[l.DeviceID] = max(b.latest[l.DeviceID], l.FencingToken)
	return nil
}

func (b *book) latestFor(device string) int64 {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.latest[device]
}

// stats counts what happened, by operation and outcome.
type stats struct {
	mu     sync.Mutex
	counts map[string]int
}

func (s *stats) add(key string) {
	s.mu.Lock()
	s.counts[key]++
	s.mu.Unlock()
}

func TestProperty(t *testing.T) {
	if testing.Short() {
		t.Skip("property test skipped in -short mode; run make property")
	}
	start := time.Now()
	dbURL := testdb.NewURL(t)
	observer, err := store.Open(context.Background(), dbURL) // never restarted
	if err != nil {
		t.Fatal(err)
	}
	defer observer.Close()
	for i := range propDevices {
		nd := store.NewDevice{ID: fmt.Sprintf("dev-%02d", i), Model: "fake", HostID: "prop"}
		if _, err := store.InsertDevice(context.Background(), observer, nd, fleet.Available); err != nil {
			t.Fatal(err)
		}
	}

	var (
		current    atomic.Pointer[instance]
		opsStarted atomic.Int64
		violations atomic.Int64
		restarts   atomic.Int64
		bk         = &book{issued: map[string]map[int64]bool{}, latest: map[string]int64{}}
		st         = &stats{counts: map[string]int{}}
	)
	violate := func(format string, args ...any) {
		violations.Add(1)
		t.Errorf("VIOLATION: "+format, args...)
	}
	current.Store(startInstance(t, dbURL))

	// Continuous invariant checks from the observer connection.
	checkDone := make(chan struct{})
	stopCheck := make(chan struct{})
	checks := 0
	go func() {
		defer close(checkDone)
		for {
			for _, msg := range checkSnapshotInvariants(observer) {
				violate("%s", msg)
			}
			checks++
			select {
			case <-stopCheck:
				return
			case <-time.After(25 * time.Millisecond):
			}
		}
	}()

	// Restart controller: crash and recreate the control plane at evenly
	// spaced points in the run.
	restartDone := make(chan struct{})
	go func() {
		defer close(restartDone)
		for i := 1; i <= propRestarts; i++ {
			threshold := int64(propOps * i / (propRestarts + 1))
			for opsStarted.Load() < threshold {
				time.Sleep(5 * time.Millisecond)
			}
			current.Load().stop()
			time.Sleep(50 * time.Millisecond) // downtime: ops fail meanwhile
			current.Store(startInstance(t, dbURL))
			restarts.Add(1)
		}
	}()

	var wg sync.WaitGroup
	for w := range propWorkers {
		wg.Go(func() {
			rng := rand.New(rand.NewPCG(uint64(w), uint64(start.UnixNano())))
			var held []Lease
			// take removes and returns a random held lease.
			take := func() (Lease, bool) {
				if len(held) == 0 {
					return Lease{}, false
				}
				i := rng.IntN(len(held))
				l := held[i]
				held = append(held[:i], held[i+1:]...)
				return l, true
			}
			for {
				// Wait out restarts: an op only counts once a live control
				// plane exists. Ops already in flight during a crash still
				// fail, which is the realistic part.
				in := current.Load()
				for in.ctx.Err() != nil {
					time.Sleep(5 * time.Millisecond)
					in = current.Load()
				}
				if opsStarted.Add(1) > propOps {
					break
				}
				ctx, cancel := context.WithTimeout(in.ctx, 2*time.Second)
				p := rng.IntN(100)
				switch {
				case p < 35 || len(held) == 0: // reserve
					rctx, rcancel := context.WithTimeout(ctx, 500*time.Millisecond)
					ttl := time.Duration(100+rng.IntN(300)) * time.Millisecond
					l, err := in.sched.Reserve(rctx, ReserveRequest{Owner: fmt.Sprintf("w%d", w), TTL: ttl})
					rcancel()
					switch {
					case err == nil:
						st.add("reserve ok")
						if err := bk.record(l); err != nil {
							violate("%v", err)
						}
						held = append(held, l)
					case errors.Is(err, ErrNoDevice):
						st.add("reserve none-free")
					default:
						st.add("reserve error (restart or deadline)")
					}

				case p < 55: // renew with the real token
					l, _ := take()
					latest := bk.latestFor(l.DeviceID)
					nl, err := in.sched.Renew(ctx, l.ID, l.FencingToken, 300*time.Millisecond)
					switch {
					case err == nil:
						st.add("renew ok")
						if latest > l.FencingToken {
							violate("renew accepted token %d on %s after token %d was issued", l.FencingToken, l.DeviceID, latest)
						}
						held = append(held, nl)
					case errors.Is(err, ErrStaleToken):
						st.add("renew rejected (lease ended)")
					default:
						st.add("renew error (restart or deadline)")
					}

				case p < 75: // release with the real token
					l, _ := take()
					latest := bk.latestFor(l.DeviceID)
					err := in.sched.Release(ctx, l.ID, l.FencingToken, rng.IntN(4) == 0)
					switch {
					case err == nil:
						st.add("release ok")
						if latest > l.FencingToken {
							violate("release accepted token %d on %s after token %d was issued", l.FencingToken, l.DeviceID, latest)
						}
					case errors.Is(err, ErrStaleToken):
						st.add("release rejected (lease ended)")
					default:
						st.add("release error (restart or deadline)")
						held = append(held, l) // may still be active; keep it
					}

				case p < 85: // let it expire: just forget the lease
					take()
					st.add("let-expire")

				case p < 95: // paused client: wake up after the lease has ended
					l, _ := take()
					if !waitReleased(observer, l.ID, 5*time.Second) {
						st.add("paused inconclusive")
						break
					}
					in = current.Load()
					pctx, pcancel := context.WithTimeout(in.ctx, 2*time.Second)
					var err error
					if rng.IntN(2) == 0 {
						_, err = in.sched.Renew(pctx, l.ID, l.FencingToken, time.Second)
					} else {
						err = in.sched.Release(pctx, l.ID, l.FencingToken, false)
					}
					pcancel()
					switch {
					case err == nil:
						violate("paused client's ended lease %s on %s was accepted", l.ID, l.DeviceID)
					case errors.Is(err, ErrStaleToken):
						st.add("paused rejected (correct)")
					default:
						st.add("paused error (restart or deadline)")
					}

				default: // wrong token on a lease we hold
					l, _ := take()
					held = append(held, l)
					bad := l.FencingToken - 1 - int64(rng.IntN(3))
					_, err := in.sched.Renew(ctx, l.ID, bad, time.Second)
					switch {
					case err == nil:
						violate("renew accepted wrong token %d (lease token %d)", bad, l.FencingToken)
					case errors.Is(err, ErrStaleToken):
						st.add("wrong-token rejected (correct)")
					default:
						st.add("wrong-token error (restart or deadline)")
					}
				}
				cancel()
			}
		})
	}
	wg.Wait()
	<-restartDone
	current.Load().stop()
	close(stopCheck)
	<-checkDone

	for _, msg := range checkSnapshotInvariants(observer) {
		violate("final: %s", msg)
	}
	for _, msg := range checkHistoryInvariants(observer) {
		violate("final: %s", msg)
	}
	if restarts.Load() < 3 {
		t.Errorf("only %d restarts happened, want at least 3", restarts.Load())
	}

	var leases int
	observer.QueryRow(context.Background(), "SELECT count(*) FROM leases").Scan(&leases)
	t.Logf("PROPERTY SUMMARY: ops=%d workers=%d devices=%d restarts=%d leases=%d snapshot-checks=%d violations=%d duration=%v",
		propOps, propWorkers, propDevices, restarts.Load(), leases, checks, violations.Load(), time.Since(start).Round(time.Millisecond))
	for k, v := range st.counts {
		t.Logf("  %-32s %d", k, v)
	}
}

// waitReleased polls until the lease has ended (released or reaped).
func waitReleased(db *pgxpool.Pool, leaseID string, timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		var released bool
		err := db.QueryRow(context.Background(),
			"SELECT released_at IS NOT NULL FROM leases WHERE id = $1", leaseID).Scan(&released)
		if err == nil && released {
			return true
		}
		time.Sleep(10 * time.Millisecond)
	}
	return false
}

// checkSnapshotInvariants checks invariants that must hold at every
// instant. Each query is one statement, so it sees one consistent snapshot.
func checkSnapshotInvariants(db *pgxpool.Pool) []string {
	queries := []struct{ name, sql string }{
		{"device with two active leases", `SELECT count(*) FROM (SELECT device_id FROM leases
			WHERE released_at IS NULL GROUP BY device_id HAVING count(*) > 1) x`},
		{"LEASED state disagrees with active lease", `SELECT count(*) FROM devices d
			WHERE (d.state = 'LEASED') <> EXISTS (SELECT 1 FROM leases l
				WHERE l.device_id = d.id AND l.released_at IS NULL)`},
		{"active lease token differs from device token", `SELECT count(*) FROM leases l
			JOIN devices d ON d.id = l.device_id
			WHERE l.released_at IS NULL AND l.fencing_token <> d.fencing_token`},
	}
	return runCountChecks(db, queries)
}

// checkHistoryInvariants checks the whole lease history at the end.
func checkHistoryInvariants(db *pgxpool.Pool) []string {
	queries := []struct{ name, sql string }{
		// Ordered by token, each lease on a device must start after the
		// previous one ended: no overlap, and tokens strictly increase in
		// real time.
		{"overlapping or out-of-order leases on a device", `SELECT count(*) FROM (
			SELECT created_at,
				lag(created_at)  OVER w AS prev_created,
				lag(released_at) OVER w AS prev_released
			FROM leases WINDOW w AS (PARTITION BY device_id ORDER BY fencing_token)) x
			WHERE prev_created IS NOT NULL
			  AND (prev_released IS NULL OR prev_released > created_at OR prev_created >= created_at)`},
		// The token goes up once entering LEASED and once leaving, so it
		// must equal 2 x leases issued, minus 1 if a lease is still active.
		{"device token not explained by its lease history", `SELECT count(*) FROM devices d
			WHERE d.fencing_token <> 2 * (SELECT count(*) FROM leases l WHERE l.device_id = d.id)
				- (SELECT count(*) FROM leases l WHERE l.device_id = d.id AND l.released_at IS NULL)`},
	}
	return runCountChecks(db, queries)
}

func runCountChecks(db *pgxpool.Pool, queries []struct{ name, sql string }) []string {
	var problems []string
	for _, q := range queries {
		var n int
		if err := db.QueryRow(context.Background(), q.sql).Scan(&n); err != nil {
			problems = append(problems, fmt.Sprintf("%s: query failed: %v", q.name, err))
			continue
		}
		if n != 0 {
			problems = append(problems, fmt.Sprintf("%s: %d rows", q.name, n))
		}
	}
	return problems
}
