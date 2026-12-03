package portal_test

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"atlas-api/internal/modules/checkout"
	"atlas-api/internal/modules/transaction"
	"atlas-api/internal/testenv"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Crash barriers exist only in this test binary's documented pgx tracing seam.
// No environment switch, pause hook or fault endpoint is added to production.
type commitBarrier struct {
	stage   string
	commits int
	reached chan struct{}
	release <-chan struct{}
}

func (b *commitBarrier) block() {
	if b.reached != nil {
		close(b.reached)
		<-b.release
		return
	}
	fmt.Fprintln(os.Stdout, "BOUNDARY")
	select {}
}
func (b *commitBarrier) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	if strings.EqualFold(strings.TrimSpace(data.SQL), "commit") {
		b.commits++
		if (b.stage == "before-marker" && b.commits == 1) || (b.stage == "before-effect-commit" && b.commits == 2) {
			b.block()
		}
	}
	return ctx
}
func (b *commitBarrier) TraceQueryEnd(_ context.Context, _ *pgx.Conn, data pgx.TraceQueryEndData) {
	if data.Err == nil && data.CommandTag.String() == "COMMIT" && ((b.stage == "after-marker" && b.commits == 1) || (b.stage == "after-effect-commit" && b.commits == 2)) {
		b.block()
	}
}

func TestFulfillmentCrashChild(t *testing.T) {
	stage := os.Getenv("ATLAS_PORTAL_CRASH_STAGE")
	if stage == "" {
		return
	}
	config, err := pgxpool.ParseConfig(testenv.DatabaseURL(t))
	if err != nil {
		t.Fatal(err)
	}
	config.ConnConfig.Tracer = &commitBarrier{stage: stage}
	pool, err := pgxpool.NewWithConfig(context.Background(), config)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	id, err := uuid.Parse(os.Getenv("ATLAS_PORTAL_CRASH_CHECKOUT"))
	if err != nil {
		t.Fatal(err)
	}
	fulfiller := checkout.NewFulfiller(pool, func(ctx context.Context, tx pgx.Tx, tenant string, input transaction.PortalCreate) (transaction.CreateResult, error) {
		fmt.Fprintln(os.Stdout, "EFFECT")
		return transaction.CreatePortalInTx(ctx, tx, tenant, input)
	})
	if err := fulfiller.Process(context.Background(), "portal_http", id); err != nil {
		t.Fatal(err)
	}
	t.Fatal("crash child completed without reaching requested commit barrier")
}

func TestFulfillmentProcessCrashNeverReattemptsMarkedAtlasCreate(t *testing.T) {
	for _, stage := range []string{"before-marker", "after-marker", "before-effect-commit", "after-effect-commit"} {
		t.Run(stage, func(t *testing.T) {
			f := newCapacityFixture(t)
			store, scope, intent := paidCheckout(t, f)
			ctx := context.Background()
			command := exec.Command(os.Args[0], "-test.run=^TestFulfillmentCrashChild$")
			command.Env = append(os.Environ(), "ATLAS_PORTAL_CRASH_STAGE="+stage, "ATLAS_PORTAL_CRASH_CHECKOUT="+intent.ID.String())
			var stderr bytes.Buffer
			command.Stderr = &stderr
			pipe, err := command.StdoutPipe()
			if err != nil {
				t.Fatal(err)
			}
			if err := command.Start(); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = command.Process.Kill() })
			type outcome struct {
				effects int
				reached bool
			}
			result := make(chan outcome, 1)
			go func() {
				scanner := bufio.NewScanner(pipe)
				effects := 0
				for scanner.Scan() {
					switch scanner.Text() {
					case "EFFECT":
						effects++
					case "BOUNDARY":
						result <- outcome{effects, true}
						return
					}
				}
				result <- outcome{effects, false}
			}()
			var observed outcome
			select {
			case observed = <-result:
			case <-time.After(15 * time.Second):
				_ = command.Process.Kill()
				_ = command.Wait()
				t.Fatalf("child never reached %s: %s", stage, stderr.String())
			}
			if !observed.reached {
				_ = command.Wait()
				t.Fatalf("child exited before boundary: %s", stderr.String())
			}
			if err := command.Process.Kill(); err != nil {
				t.Fatal(err)
			}
			_ = command.Wait()
			var expectedChild int
			if stage == "before-effect-commit" || stage == "after-effect-commit" {
				expectedChild = 1
			}
			if observed.effects != expectedChild {
				t.Fatalf("effect invocation count child%d want%d", observed.effects, expectedChild)
			}
			var marker *uuid.UUID
			var state string
			if err := f.pool.QueryRow(ctx, `SELECT attempt_token,fulfillment_state FROM portal_http.portal_checkout WHERE id=$1`, intent.ID).Scan(&marker, &state); err != nil {
				t.Fatal(err)
			}
			if stage == "before-marker" && marker != nil {
				t.Fatal("uncommitted marker survived process death")
			}
			if stage != "before-marker" && marker == nil {
				t.Fatal("durable attempt marker lost on process death")
			}
			if marker != nil {
				if _, err := f.pool.Exec(ctx, `UPDATE portal_http.portal_checkout SET attempt_started_at=NOW()-INTERVAL '2 minutes' WHERE id=$1`, intent.ID); err != nil {
					t.Fatal(err)
				}
			}
			var recovered atomic.Int32
			recovery := checkout.NewFulfiller(f.pool, func(ctx context.Context, tx pgx.Tx, tenant string, input transaction.PortalCreate) (transaction.CreateResult, error) {
				recovered.Add(1)
				return transaction.CreatePortalInTx(ctx, tx, tenant, input)
			})
			for i := 0; i < 5; i++ {
				if err := recovery.Process(ctx, "portal_http", intent.ID); err != nil {
					t.Fatal(err)
				}
			}
			view, err := store.Read(ctx, scope, intent.ID)
			if err != nil {
				t.Fatal(err)
			}
			wantState, wantRecovered := "failed", int32(0)
			if stage == "before-marker" {
				wantState, wantRecovered = "ready", 1
			}
			if stage == "after-effect-commit" {
				wantState = "ready"
			}
			if view.PaymentState != "succeeded" || view.FulfillmentState != wantState || recovered.Load() != wantRecovered || observed.effects+int(recovered.Load()) > 1 {
				t.Fatalf("crash%s state%s calls(child%d/recovery%d)", stage, view.FulfillmentState, observed.effects, recovered.Load())
			}
			var users int
			if err := f.pool.QueryRow(ctx, `SELECT count(*) FROM portal_http.account_user`).Scan(&users); err != nil || (wantState == "ready" && users != 1) || (wantState == "failed" && users != 0) {
				t.Fatal("crash recovery left partial or duplicate user")
			}
			t.Logf("%s: actual Atlas effect calls child=%d recovery=%d; state=%s", stage, observed.effects, recovered.Load(), view.FulfillmentState)
		})
	}
}

func TestFulfillmentRecoveryFencesPausedExecutorOrWaitsForInFlightCommit(t *testing.T) {
	for _, stage := range []string{"after-marker", "before-effect-commit"} {
		t.Run(stage, func(t *testing.T) {
			f := newCapacityFixture(t)
			store, scope, intent := paidCheckout(t, f)
			ctx := context.Background()
			reached, release := make(chan struct{}), make(chan struct{})
			var releaseOnce sync.Once
			unblock := func() { releaseOnce.Do(func() { close(release) }) }
			config, err := pgxpool.ParseConfig(testenv.DatabaseURL(t))
			if err != nil {
				t.Fatal(err)
			}
			config.ConnConfig.Tracer = &commitBarrier{stage: stage, reached: reached, release: release}
			pool, err := pgxpool.NewWithConfig(ctx, config)
			if err != nil {
				t.Fatal(err)
			}
			defer pool.Close()
			defer unblock()
			var calls atomic.Int32
			effect := func(ctx context.Context, tx pgx.Tx, tenant string, input transaction.PortalCreate) (transaction.CreateResult, error) {
				calls.Add(1)
				return transaction.CreatePortalInTx(ctx, tx, tenant, input)
			}
			done := make(chan error, 1)
			go func() { done <- checkout.NewFulfiller(pool, effect).Process(ctx, "portal_http", intent.ID) }()
			select {
			case <-reached:
			case <-time.After(5 * time.Second):
				t.Fatal("executor didn't reach barrier")
			}
			recovery := checkout.NewFulfiller(f.pool, effect)
			if stage == "after-marker" {
				if _, err := f.pool.Exec(ctx, `UPDATE portal_http.portal_checkout SET attempt_started_at=NOW()-INTERVAL '2 minutes' WHERE id=$1`, intent.ID); err != nil {
					t.Fatal(err)
				}
				if err := recovery.Process(ctx, "portal_http", intent.ID); err != nil {
					t.Fatal(err)
				}
			} else {
				short, cancel := context.WithTimeout(ctx, 150*time.Millisecond)
				defer cancel()
				if err := recovery.Process(short, "portal_http", intent.ID); err == nil {
					t.Fatal("recovery failed to wait for in-flight tenant/checkout lock")
				}
				view, err := store.Read(ctx, scope, intent.ID)
				if err != nil || view.FulfillmentState != "attempting" {
					t.Fatal("blocked recovery prematurely released uncertain effect")
				}
			}
			unblock()
			if err := <-done; err != nil {
				t.Fatal(err)
			}
			if err := recovery.Process(ctx, "portal_http", intent.ID); err != nil {
				t.Fatal(err)
			}
			view, err := store.Read(ctx, scope, intent.ID)
			want, callsWant := "failed", int32(0)
			if stage == "before-effect-commit" {
				want, callsWant = "ready", 1
			}
			if err != nil || view.FulfillmentState != want || calls.Load() != callsWant {
				t.Fatalf("late executor/fence wrong: state%s calls%d err%v", view.FulfillmentState, calls.Load(), err)
			}
		})
	}
}
