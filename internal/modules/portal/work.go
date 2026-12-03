package portal

import (
	"context"
	"errors"
	"time"

	"atlas-api/internal/database"
	"github.com/google/uuid"
)

// ProcessDue is the bounded worker entrypoint; PostgreSQL, not browser polling
// or Redis delivery, owns work eligibility. Replica ticks tolerate duplicate IDs.
// Leases and the fulfillment marker separately fence HTTP and Atlas effects.
func (h *Handler) ProcessDue(ctx context.Context) error {
	if !h.dueMu.TryLock() {
		return nil
	}
	defer h.dueMu.Unlock()
	ctx, cancel := context.WithTimeout(ctx, 80*time.Second)
	defer cancel()
	rows, err := h.db.Query(ctx, `SELECT tenant_id FROM master.portal_registry ORDER BY (tenant_id<=$1::varchar),tenant_id LIMIT 100`, h.dueAfter)
	if err != nil {
		return errors.New("portal due enumeration unavailable")
	}
	var tenants []string
	for rows.Next() {
		var tenant string
		if err := rows.Scan(&tenant); err != nil {
			rows.Close()
			return errors.New("portal due enumeration unavailable")
		}
		tenants = append(tenants, tenant)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return errors.New("portal due enumeration unavailable")
	}
	remaining := 50
	failed := false
	for _, tenant := range tenants {
		if remaining == 0 {
			break
		}
		// Cursor only controls fair scan order, never work eligibility. Restart
		// may repeat a tenant; durable leases/attempt markers still decide effects.
		h.dueAfter = tenant
		rows, err := h.db.Query(ctx, `SELECT id FROM `+database.TenantTable(tenant, "portal_checkout")+` WHERE next_action_at<=NOW() AND purge_after>NOW() AND (lease_until IS NULL OR lease_until<=NOW())
		AND ((payment_state='succeeded' AND fulfillment_state IN ('not_started','attempting','unknown')) OR ($2::boolean AND payment_state IN ('creating','creation_unknown','pending','verifying')))
		ORDER BY (payment_state='succeeded') DESC,next_action_at,id LIMIT $1`, remaining, h.payments != nil)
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
			if ctx.Err() != nil {
				return errors.New("portal due processing unavailable")
			}
			if h.payments != nil {
				if err := h.payments.Process(ctx, tenant, id); err != nil {
					failed = true
					continue
				}
			}
			if err := h.fulfillment.Process(ctx, tenant, id); err != nil {
				failed = true
			}
		}
	}
	if err := h.cleanup(ctx, false); err != nil {
		failed = true
	}
	if failed {
		return errors.New("portal due processing unavailable")
	}
	return nil
}
