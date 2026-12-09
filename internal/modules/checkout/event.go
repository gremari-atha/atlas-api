package checkout

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"atlas-api/internal/database"
	"atlas-api/internal/modules/accountselection"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

type Event struct {
	ID              string    `json:"id"`
	Type            string    `json:"type"`
	ContractVersion int       `json:"contract_version"`
	OccurredAt      time.Time `json:"occurred_at"`
	Payment         Payment   `json:"payment"`
}

var ErrEventScopeMismatch = errors.New("event_scope_mismatch")

// UnmarshalJSON accepts the signed flat v2 body only. The nested Payment field
// is an internal normalized representation and is never a wire fallback.
func (e *Event) UnmarshalJSON(raw []byte) error {
	*e = Event{}
	var header struct {
		ID              string    `json:"id"`
		Type            string    `json:"type"`
		ContractVersion int       `json:"contract_version"`
		OccurredAt      time.Time `json:"occurred_at"`
	}
	if json.Unmarshal(raw, &header) != nil || header.ContractVersion != 2 {
		return errors.New("invalid event")
	}
	p, err := decodeRepresentation(raw)
	if err != nil {
		return err
	}
	value := Event{ID: header.ID, Type: header.Type, ContractVersion: header.ContractVersion, OccurredAt: header.OccurredAt, Payment: p}
	if !value.Valid() {
		return errors.New("invalid event")
	}
	*e = value
	return nil
}

func (e Event) Valid() bool {
	return len(e.ID) > 0 && len(e.ID) <= 128 && e.ContractVersion == 2 && !e.OccurredAt.IsZero() && e.Type == "payment."+e.Payment.Status && validPayment(e.Payment)
}

// AcceptEvent persists verified, normalized inbox and status/due atomically.
// Signature verification belongs to the HTTP boundary; acceptedScopes are only
// identities whose retained key actually verified the raw body. Unknown or
// mismatched signed events never invent/replace a checkout or fulfill inline.
func (s *Store) AcceptEvent(ctx context.Context, tenant string, portal uuid.UUID, acceptedScopes []uuid.UUID, event Event) error {
	if !event.Valid() {
		return errors.New("invalid event")
	}
	tx, err := accountselection.Begin(ctx, s.db, tenant)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	var id, scope uuid.UUID
	err = tx.QueryRow(ctx, `SELECT id,notipay_scope_id FROM `+database.TenantTable(tenant, "portal_checkout")+` WHERE portal_id=$1 AND notipay_reference=$2 AND purge_after>clock_timestamp() FOR UPDATE`, portal, event.Payment.Reference).Scan(&id, &scope)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	authorized := false
	for _, candidate := range acceptedScopes {
		if scope == candidate {
			authorized = true
			break
		}
	}
	if !authorized {
		return ErrEventScopeMismatch
	}
	var exists bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM `+database.TenantTable(tenant, "portal_webhook_event")+` WHERE event_id=$1)`, event.ID).Scan(&exists); err != nil {
		return err
	}
	if exists {
		return nil
	}
	_, err = applyPayment(ctx, tx, tenant, id, event.Payment)
	var issue *string
	if errors.Is(err, ErrPaymentMismatch) || errors.Is(err, ErrPaymentVersionConflict) {
		code := err.Error()
		issue = &code
	} else if err != nil {
		return err
	}
	// Payment contains only the declared minimum snapshot, never arbitrary
	// provider metadata, descriptions or raw responses supplied in the body.
	normalized, err := json.Marshal(event.Payment)
	if err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `INSERT INTO `+database.TenantTable(tenant, "portal_webhook_event")+` (event_id,checkout_id,status_version,event_type,normalized_payload,occurred_at,processed_at,last_error_code) VALUES($1,$2,$3,$4,$5,$6,NOW(),$7)`, event.ID, id, event.Payment.StatusVersion, event.Type, normalized, event.OccurredAt, issue); err != nil {
		return err
	}
	return tx.Commit(ctx)
}
