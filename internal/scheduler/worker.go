package scheduler

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"strconv"
	"time"

	"atlas-api/internal/database"
	"atlas-api/internal/modules/accountselection"
	"atlas-api/internal/websocket"

	"github.com/hibiken/asynq"
	"github.com/jackc/pgx/v5/pgxpool"
)

// WorkerServer processes background tasks
type WorkerServer struct {
	dbPool        *pgxpool.Pool
	wsHub         *websocket.Hub
	asynqServer   *asynq.Server
	redisOpt      asynq.RedisConnOpt
	mediaRecovery func(context.Context) error
	portalTick    func(context.Context) error
	portalCleanup func(context.Context) error
	periodic      *asynq.Scheduler
}

// NewWorkerServer creates a new WorkerServer instance
func NewWorkerServer(redisURL string, dbPool *pgxpool.Pool, wsHub *websocket.Hub) (*WorkerServer, error) {
	opt, err := asynq.ParseRedisURI(redisURL)
	if err != nil {
		return nil, fmt.Errorf("failed to parse redis url for worker: %w", err)
	}

	// Create server with standard options
	srv := asynq.NewServer(opt, asynq.Config{
		Concurrency: 10,
		Queues: map[string]int{
			"default": 10,
		},
	})

	return &WorkerServer{
		dbPool:      dbPool,
		wsHub:       wsHub,
		asynqServer: srv,
		redisOpt:    opt,
	}, nil
}

const TypeMediaRecovery = "portal:media-recovery"
const TypePortalTick = "portal:tick"
const TypePortalCleanup = "portal:cleanup"

func (w *WorkerServer) SetPortalCleanup(cleanup func(context.Context) error) {
	w.portalCleanup = cleanup
}
func (w *WorkerServer) HandlePortalCleanup(ctx context.Context, t *asynq.Task) error {
	if w.portalCleanup == nil {
		return nil
	}
	if len(t.Payload()) != 0 {
		return fmt.Errorf("invalid portal cleanup payload: %w", asynq.SkipRetry)
	}
	if err := w.portalCleanup(ctx); err != nil {
		return fmt.Errorf("portal cleanup unavailable")
	}
	return nil
}

func (w *WorkerServer) SetPortalTick(tick func(context.Context) error) { w.portalTick = tick }

func (w *WorkerServer) HandlePortalTick(ctx context.Context, t *asynq.Task) error {
	if w.portalTick == nil {
		return nil
	}
	if len(t.Payload()) != 0 {
		return fmt.Errorf("invalid portal tick payload: %w", asynq.SkipRetry)
	}
	if err := w.portalTick(ctx); err != nil {
		return fmt.Errorf("portal due processing unavailable")
	}
	return nil
}

// SetMediaRecovery injects the Media lifecycle before Start. Keeping it optional
// leaves existing workers unchanged when portal features are off.
func (w *WorkerServer) SetMediaRecovery(recover func(context.Context) error) {
	w.mediaRecovery = recover
}

// Start registers task handlers and runs the Asynq server
func (w *WorkerServer) Start() error {
	mux := asynq.NewServeMux()
	mux.HandleFunc(TypeUnfreezeAccount, w.HandleUnfreezeAccount)
	mux.HandleFunc(TypeAccountSubsEndNotify, w.HandleAccountSubsEndNotify)
	mux.HandleFunc(TypeSubsEndDisable, w.HandleSubsEndDisable)
	mux.HandleFunc(TypeNetflixResetPassword, w.HandleNetflixResetPassword)
	if w.portalTick != nil {
		mux.HandleFunc(TypePortalTick, w.HandlePortalTick)
	}
	if w.portalCleanup != nil {
		mux.HandleFunc(TypePortalCleanup, w.HandlePortalCleanup)
	}
	if w.mediaRecovery != nil {
		mux.HandleFunc(TypeMediaRecovery, func(ctx context.Context, t *asynq.Task) error {
			if err := w.mediaRecovery(ctx); err != nil {
				return fmt.Errorf("Media recovery unavailable")
			}
			return nil
		})
	}

	slog.Info("starting asynq background worker server...")
	if err := w.asynqServer.Start(mux); err != nil {
		return err
	}
	if w.mediaRecovery != nil || w.portalTick != nil || w.portalCleanup != nil {
		w.periodic = asynq.NewScheduler(w.redisOpt, &asynq.SchedulerOpts{Location: time.UTC})
		if w.mediaRecovery != nil {
			if _, err := w.periodic.Register("@every 1m", asynq.NewTask(TypeMediaRecovery, nil), asynq.Timeout(45*time.Second), asynq.Unique(50*time.Second)); err != nil {
				w.asynqServer.Shutdown()
				return err
			}
		}
		if w.portalTick != nil {
			if _, err := w.periodic.Register("@every 10s", asynq.NewTask(TypePortalTick, nil), asynq.Timeout(90*time.Second), asynq.MaxRetry(3), asynq.Unique(8*time.Second)); err != nil {
				w.asynqServer.Shutdown()
				return err
			}
		}
		if w.portalCleanup != nil {
			if _, err := w.periodic.Register("15 3 * * *", asynq.NewTask(TypePortalCleanup, nil), asynq.Timeout(90*time.Second), asynq.MaxRetry(3), asynq.Unique(8*time.Second)); err != nil {
				w.asynqServer.Shutdown()
				return err
			}
		}
		if err := w.periodic.Start(); err != nil {
			w.asynqServer.Shutdown()
			return err
		}
		if w.portalTick != nil {
			client := asynq.NewClient(w.redisOpt)
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			_, err := client.EnqueueContext(ctx, asynq.NewTask(TypePortalTick, nil), asynq.Timeout(90*time.Second), asynq.MaxRetry(3), asynq.Unique(8*time.Second))
			cancel()
			client.Close()
			if err != nil {
				slog.Warn("portal startup tick enqueue unavailable; periodic recovery remains registered")
			}
		}
		if w.portalCleanup != nil {
			client := asynq.NewClient(w.redisOpt)
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			_, err := client.EnqueueContext(ctx, asynq.NewTask(TypePortalCleanup, nil), asynq.Timeout(90*time.Second), asynq.MaxRetry(3), asynq.Unique(8*time.Second))
			cancel()
			client.Close()
			if err != nil {
				slog.Warn("portal startup cleanup enqueue unavailable; periodic recovery remains registered")
			}
		}
	}
	return nil
}

// Shutdown terminates the worker server gracefully
func (w *WorkerServer) Shutdown() {
	slog.Info("stopping asynq background worker server...")
	if w.periodic != nil {
		w.periodic.Shutdown()
	}
	w.asynqServer.Shutdown()
}

// updateTaskStatus updates the status of a scheduled task in the master database queue
func (w *WorkerServer) updateTaskStatus(ctx context.Context, taskIDStr string, status string, errMsg string) error {
	if taskIDStr == "" {
		return nil
	}
	taskID, err := strconv.ParseInt(taskIDStr, 10, 64)
	if err != nil {
		slog.Error("failed to parse task ID for status update", "task_id", taskIDStr, "err", err)
		return err
	}

	result, err := w.dbPool.Exec(ctx, `
		UPDATE master.task_queue 
		SET status = $1, error_message = $2, updated_at = NOW() 
		WHERE id = $3
	`, status, errMsg, taskID)
	if err != nil {
		slog.Error("failed to update task status in task_queue", "task_id", taskID, "status", status, "err", err)
		return err
	}
	if result.RowsAffected() == 0 {
		return fmt.Errorf("task ledger %d not found", taskID)
	}
	return nil
}

// HandleUnfreezeAccount updates account to clear freeze timestamp
func (w *WorkerServer) HandleUnfreezeAccount(ctx context.Context, t *asynq.Task) error {
	var payload BasePayload[UnfreezeAccountPayload]
	if err := json.Unmarshal(t.Payload(), &payload); err != nil {
		return fmt.Errorf("failed to unmarshal payload: %w", err)
	}

	slog.Info("processing unfreezeAccount task", "tenant_id", payload.TenantID, "account_id", payload.Data.AccountID)

	// Update freeze_until to NULL in tenant's schema
	tx, err := accountselection.Begin(ctx, w.dbPool, payload.TenantID)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	query := `UPDATE ` + database.TenantTable(payload.TenantID, "account") + ` SET freeze_until = NULL, updated_at = NOW() WHERE id = $1`
	_, err = tx.Exec(ctx, query, payload.Data.AccountID)
	if err != nil {
		_ = w.updateTaskStatus(ctx, payload.TaskID, "FAILED", err.Error())
		return fmt.Errorf("failed to execute unfreeze account: %w", err)
	}

	if err := tx.Commit(ctx); err != nil {
		return err
	}
	return w.updateTaskStatus(ctx, payload.TaskID, "COMPLETED", "")
}

// HandleAccountSubsEndNotify terminally fails queued legacy reminder tasks.
func (w *WorkerServer) HandleAccountSubsEndNotify(ctx context.Context, t *asynq.Task) error {
	var payload BasePayload[AccountSubsEndNotifyPayload]
	if err := json.Unmarshal(t.Payload(), &payload); err != nil {
		return fmt.Errorf("failed to unmarshal payload: %w", err)
	}

	const reason = "notification system is not implemented"
	slog.Warn("account subscription reminder is unavailable", "tenant_id", payload.TenantID, "task_id", payload.TaskID, "reason", reason)
	if err := w.updateTaskStatus(ctx, payload.TaskID, "FAILED", reason); err != nil {
		slog.Error("failed to record terminal reminder status", "task_id", payload.TaskID, "err", err)
	}
	return nil
}

// HandleSubsEndDisable updates account status to 'disable'
func (w *WorkerServer) HandleSubsEndDisable(ctx context.Context, t *asynq.Task) error {
	var payload BasePayload[SubsEndDisableAccountPayload]
	if err := json.Unmarshal(t.Payload(), &payload); err != nil {
		return fmt.Errorf("failed to unmarshal payload: %w", err)
	}

	slog.Info("processing subsEndDisableAccount task", "tenant_id", payload.TenantID, "account_id", payload.Data.AccountID)

	// Update status to disable in tenant's schema
	tx, err := accountselection.Begin(ctx, w.dbPool, payload.TenantID)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	query := `UPDATE ` + database.TenantTable(payload.TenantID, "account") + ` SET status = 'disable', updated_at = NOW() WHERE id = $1`
	_, err = tx.Exec(ctx, query, payload.Data.AccountID)
	if err != nil {
		_ = w.updateTaskStatus(ctx, payload.TaskID, "FAILED", err.Error())
		return fmt.Errorf("failed to execute disable account: %w", err)
	}

	if err := tx.Commit(ctx); err != nil {
		return err
	}
	return w.updateTaskStatus(ctx, payload.TaskID, "COMPLETED", "")
}

// HandleNetflixResetPassword validates account/email, and triggers bot dispatch via WebSocket Hub
func (w *WorkerServer) HandleNetflixResetPassword(ctx context.Context, t *asynq.Task) error {
	var payload BasePayload[NetflixResetPasswordPayload]
	if err := json.Unmarshal(t.Payload(), &payload); err != nil {
		return fmt.Errorf("failed to unmarshal payload: %w", err)
	}

	slog.Info("processing netflixResetPassword task", "tenant_id", payload.TenantID, "account_id", payload.Data.AccountID, "email", payload.Data.Email)

	if payload.Data.AccountID == 0 || payload.Data.Email == "" {
		errMsg := fmt.Sprintf("Skip dispatch NETFLIX_RESET_PASSWORD task %s: missing required payload field(s)", payload.TaskID)
		w.logIssue(payload.TenantID, errMsg)
		return nil // Return nil so task is not retried due to validation error
	}

	// 1. Verify that account exists and joins email matches
	query := fmt.Sprintf(`
		SELECT a.id, a.account_password
		FROM "%s".account a
		JOIN "%s".email e ON a.email_id = e.id
		WHERE a.id = $1 AND e.email = $2
	`, payload.TenantID, payload.TenantID)

	var id int64
	var password string
	tx, err := accountselection.Begin(ctx, w.dbPool, payload.TenantID)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	err = tx.QueryRow(ctx, query, payload.Data.AccountID, payload.Data.Email).Scan(&id, &password)
	if err != nil {
		errMsg := fmt.Sprintf("[%s] Reset Password Netflix dispatch failed for accountId: %d, email: %s. Account or Email not found", payload.TenantID, payload.Data.AccountID, payload.Data.Email)
		w.logIssue(payload.TenantID, errMsg)
		return fmt.Errorf("account not found: %w", err)
	}
	payload.Data.Password = password
	// Never hold the capacity lock across WebSocket/network dispatch. The bot's
	// eventual PATCH independently revalidates the current natural batch boundary.
	if err := tx.Commit(ctx); err != nil {
		return err
	}

	// 2. Dispatch task via WebSocket Connection Hub
	_, err = w.wsHub.DispatchTask(ctx, payload.TaskID, payload.TenantID, "netflix", "resetPassword", payload.Data)
	if err != nil {
		errMsg := fmt.Sprintf("[%s] Reset Password Netflix dispatch failed for accountId: %d, email: %s. %s", payload.TenantID, payload.Data.AccountID, payload.Data.Email, err.Error())
		w.logIssue(payload.TenantID, errMsg)
		return err
	}

	return nil
}

func (w *WorkerServer) logIssue(tenantID string, message string) {
	slog.Error("netflix reset password issue", "tenant_id", tenantID, "message", message)
}
