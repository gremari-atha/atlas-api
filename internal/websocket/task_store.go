package websocket

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

type taskLedgerStore struct {
	pool *pgxpool.Pool
}

func newTaskLedgerStore(pool *pgxpool.Pool) *taskLedgerStore {
	if pool == nil {
		return nil
	}
	return &taskLedgerStore{pool: pool}
}

func (s *taskLedgerStore) assign(ctx context.Context, taskID string, route taskRoute) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)

	if _, err := tx.Exec(ctx, `
		UPDATE master.websocket_task_ledger
		SET state = 'EXPIRED', updated_at = NOW()
		WHERE task_id = $1 AND tenant_id = $2 AND state = 'DISPATCHED'
		  AND delivery_deadline < NOW()
	`, taskID, route.TenantID); err != nil {
		return err
	}

	_, err = tx.Exec(ctx, `
		INSERT INTO master.websocket_task_ledger
			(task_id, execution_id, tenant_id, bot_name, bot_client_id, legacy_event_name, state, delivery_deadline)
		VALUES ($1, $2, $3, $4, $5, NULLIF($6, ''), 'DISPATCHED', NOW() + INTERVAL '2 minutes')
	`, taskID, route.ExecutionID, route.TenantID, route.BotName, route.ClientID, route.LegacyEventName)
	if err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func (s *taskLedgerStore) deleteAssignment(ctx context.Context, taskID, executionID string) error {
	_, err := s.pool.Exec(ctx, `
		DELETE FROM master.websocket_task_ledger
		WHERE task_id = $1 AND execution_id = $2 AND state = 'DISPATCHED'
	`, taskID, executionID)
	return err
}

func (s *taskLedgerStore) taskBelongsToTenant(ctx context.Context, taskID, tenantID string) (bool, error) {
	taskIDValue, ok := numericTaskIDValue(taskID)
	if !ok {
		return false, nil
	}
	var owned bool
	err := s.pool.QueryRow(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM master.task_queue WHERE id = $1 AND tenant_id = $2
		)
	`, taskIDValue, tenantID).Scan(&owned)
	return owned, err
}

func (s *taskLedgerStore) ledgerTaskBelongsToTenant(ctx context.Context, taskID, tenantID string) (bool, error) {
	var owned bool
	err := s.pool.QueryRow(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM master.websocket_task_ledger
			WHERE task_id = $1 AND tenant_id = $2
		)
	`, taskID, tenantID).Scan(&owned)
	return owned, err
}

func (s *taskLedgerStore) resolveAssignment(ctx context.Context, taskID, executionID, tenantID, botName string) (taskRoute, error) {
	query := `
		SELECT bot_client_id, tenant_id, bot_name, execution_id, COALESCE(legacy_event_name, '')
		FROM master.websocket_task_ledger
		WHERE task_id = $1 AND tenant_id = $2 AND bot_name = $3`
	args := []any{taskID, tenantID, botName}
	if executionID != "" {
		query += " AND execution_id = $4"
		args = append(args, executionID)
	}
	query += " ORDER BY updated_at DESC LIMIT 1"

	var route taskRoute
	err := s.pool.QueryRow(ctx, query, args...).Scan(
		&route.ClientID,
		&route.TenantID,
		&route.BotName,
		&route.ExecutionID,
		&route.LegacyEventName,
	)
	if err != nil {
		if err == pgx.ErrNoRows {
			return taskRoute{}, fmt.Errorf("task is not assigned to authenticated bot")
		}
		return taskRoute{}, err
	}
	return route, nil
}

func (s *taskLedgerStore) legacyEventBelongsToBot(ctx context.Context, eventName, tenantID, botName string) (bool, error) {
	var allowed bool
	err := s.pool.QueryRow(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM master.websocket_task_ledger
			WHERE tenant_id = $1 AND bot_name = $2 AND legacy_event_name = $3
			  AND state IN ('DISPATCHED', 'ACCEPTED')
		)
	`, tenantID, botName, eventName).Scan(&allowed)
	return allowed, err
}

func (s *taskLedgerStore) accept(ctx context.Context, taskID string, route taskRoute) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)

	result, err := tx.Exec(ctx, `
		UPDATE master.websocket_task_ledger
		SET state = 'ACCEPTED', updated_at = NOW()
		WHERE task_id = $1 AND execution_id = $2 AND tenant_id = $3 AND bot_name = $4
		  AND state IN ('DISPATCHED', 'ACCEPTED')
	`, taskID, route.ExecutionID, route.TenantID, route.BotName)
	if err != nil {
		return err
	}
	if result.RowsAffected() == 0 {
		return fmt.Errorf("task is not assigned to authenticated bot")
	}

	if isNumericTaskID(taskID) {
		taskIDValue, _ := numericTaskIDValue(taskID)
		result, err = tx.Exec(ctx, `
			UPDATE master.task_queue
			SET status = 'DISPATCHED', updated_at = NOW()
			WHERE id = $1 AND tenant_id = $2
		`, taskIDValue, route.TenantID)
		if err != nil {
			return err
		}
		if result.RowsAffected() == 0 {
			return fmt.Errorf("task does not belong to authenticated tenant")
		}
	}

	return tx.Commit(ctx)
}

func (s *taskLedgerStore) finalize(ctx context.Context, taskID string, route taskRoute, completionID, status, message string) (bool, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return false, err
	}
	defer tx.Rollback(ctx)

	var state, storedCompletionID string
	err = tx.QueryRow(ctx, `
		SELECT state, COALESCE(completion_id, '')
		FROM master.websocket_task_ledger
		WHERE task_id = $1 AND execution_id = $2 AND tenant_id = $3 AND bot_name = $4
		FOR UPDATE
	`, taskID, route.ExecutionID, route.TenantID, route.BotName).Scan(&state, &storedCompletionID)
	if err != nil {
		if err == pgx.ErrNoRows {
			return false, fmt.Errorf("task is not assigned to authenticated bot")
		}
		return false, err
	}

	if state == "FINALIZED" {
		if storedCompletionID != completionID {
			return false, fmt.Errorf("task was already finalized with a different completionId")
		}
		if err := tx.Commit(ctx); err != nil {
			return false, err
		}
		return true, nil
	}

	if isNumericTaskID(taskID) {
		taskIDValue, _ := numericTaskIDValue(taskID)
		result, err := tx.Exec(ctx, `
			UPDATE master.task_queue
			SET status = $1, error_message = $2, updated_at = NOW()
			WHERE id = $3 AND tenant_id = $4
		`, status, message, taskIDValue, route.TenantID)
		if err != nil {
			return false, err
		}
		if result.RowsAffected() == 0 {
			return false, fmt.Errorf("task does not belong to authenticated tenant")
		}
	}

	result, err := tx.Exec(ctx, `
		UPDATE master.websocket_task_ledger
		SET state = 'FINALIZED', completion_id = $1, final_status = $2,
		    error_message = $3, completed_at = NOW(), updated_at = NOW()
		WHERE task_id = $4 AND execution_id = $5 AND tenant_id = $6 AND bot_name = $7
	`, completionID, status, message, taskID, route.ExecutionID, route.TenantID, route.BotName)
	if err != nil {
		return false, err
	}
	if result.RowsAffected() == 0 {
		return false, fmt.Errorf("task is not assigned to authenticated bot")
	}

	if err := tx.Commit(ctx); err != nil {
		return false, err
	}
	return false, nil
}
