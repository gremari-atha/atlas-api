package portal

import (
	"context"
	"errors"
	"time"

	"atlas-api/internal/database"
	"github.com/google/uuid"
)

// Cleanup is bounded and repeatable. PostgreSQL cutoffs authorize deletion;
// Redis task delivery and process-local scan order never grant financial rights.
func (h *Handler) Cleanup(ctx context.Context) error {
	return h.cleanup(ctx, true)
}

func (h *Handler) cleanup(ctx context.Context, force bool) error {
	if !h.cleanupMu.TryLock() {
		return nil
	}
	defer h.cleanupMu.Unlock()
	if !force && time.Now().Before(h.cleanupNext) {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, 80*time.Second)
	defer cancel()
	rows, err := h.db.Query(ctx, `SELECT tenant_id FROM master.portal_registry ORDER BY (tenant_id<=$1::varchar),tenant_id LIMIT 100`, h.cleanupAfter)
	if err != nil {
		return errors.New("portal cleanup unavailable")
	}
	var tenants []string
	for rows.Next() {
		var tenant string
		if err := rows.Scan(&tenant); err != nil {
			rows.Close()
			return errors.New("portal cleanup unavailable")
		}
		tenants = append(tenants, tenant)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return errors.New("portal cleanup unavailable")
	}
	remaining := 200
	failed := false
	for _, tenant := range tenants {
		if remaining == 0 {
			break
		}
		h.cleanupAfter = tenant
		rows, err := h.db.Query(ctx, `SELECT id FROM `+database.TenantTable(tenant, "portal_checkout")+` WHERE purge_after<=clock_timestamp() ORDER BY purge_after,id LIMIT $1`, remaining)
		if err != nil {
			failed = true
			continue
		}
		var ids []uuid.UUID
		for rows.Next() {
			var id uuid.UUID
			if err := rows.Scan(&id); err != nil {
				failed = true
				break
			}
			ids = append(ids, id)
		}
		if rows.Err() != nil {
			failed = true
		}
		rows.Close()
		for _, id := range ids {
			remaining--
			if err := h.checkouts.PurgeExpired(ctx, tenant, id); err != nil {
				failed = true
			}
			if ctx.Err() != nil {
				return errors.New("portal cleanup unavailable")
			}
		}
		if err := h.checkouts.CleanOrphans(ctx, tenant); err != nil {
			failed = true
		}
	}
	if _, err := h.db.Exec(ctx, `DELETE FROM master.portal_browser WHERE expires_at<=clock_timestamp() AND id IN (SELECT id FROM master.portal_browser WHERE expires_at<=clock_timestamp() ORDER BY expires_at,id LIMIT 200)`); err != nil {
		failed = true
	}
	if failed {
		return errors.New("portal cleanup unavailable")
	}
	// Full batches resume on the next existing tick; a fresh process always
	// catches up from PostgreSQL. This hint never authorizes a deletion.
	if remaining == 0 || len(tenants) == 100 {
		h.cleanupNext = time.Time{}
	} else {
		h.cleanupNext = time.Now().Add(time.Minute)
	}
	return nil
}
