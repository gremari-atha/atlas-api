package portalaccess

import (
	"context"
	"errors"
	"time"

	"atlas-api/internal/database"
	"atlas-api/internal/modules/accountselection"
	"atlas-api/internal/modules/checkout"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

type Message struct {
	ID         int64     `json:"id,string"`
	Subject    string    `json:"subject"`
	ReceivedAt time.Time `json:"received_at"`
	Method     string    `json:"extract_method"`
	Value      string    `json:"value,omitempty"`
}
type Inbox struct {
	Window
	Messages []Message `json:"messages"`
}
type Content struct{ Method, Value string }

// List and detail use exactly the same predicate, including provider/header
// message time, not ingestion time alone (old backfill may have a new created_at).
func messagePredicate(tenant string) string {
	return ` FROM ` + database.TenantTable(tenant, "email_message_ts") + ` m
	JOIN ` + database.TenantTable(tenant, "account") + ` a ON a.id=$1
	JOIN ` + database.TenantTable(tenant, "email") + ` e ON e.id=a.email_id
	WHERE m.tenant_id=$2 AND LOWER(BTRIM(m.from_email))=LOWER(BTRIM(e.email))
	AND m.email_date>=$3 AND m.email_date<=clock_timestamp() AND m.created_at>=$3
	AND EXISTS(SELECT 1 FROM ` + database.TenantTable(tenant, "portal_listing_subject") + ` ls JOIN ` + database.TenantTable(tenant, "email_subject") + ` s ON s.id=ls.email_subject_id
	WHERE ls.platform_product_id=$4 AND LOWER(BTRIM(s.subject))=LOWER(BTRIM(m.subject)))`
}

func inboxEnabled(ctx context.Context, tx pgx.Tx, scope checkout.Scope, g grant) error {
	var enabled bool
	if err := tx.QueryRow(ctx, `SELECT enable_inbox FROM `+database.TenantTable(scope.Tenant, "platform_product_portal")+` WHERE platform_product_id=$1`, g.listing).Scan(&enabled); err != nil {
		return err
	}
	if !enabled {
		return denied(403, "inbox_disabled", g.reference)
	}
	return nil
}

func (s *Store) Inbox(ctx context.Context, scope checkout.Scope, id uuid.UUID, before int64) (_ Inbox, err error) {
	tx, err := accountselection.Begin(ctx, s.db, scope.Tenant)
	if err != nil {
		return Inbox{}, err
	}
	defer tx.Rollback(ctx)
	g, err := load(ctx, tx, scope, id, "")
	if err != nil {
		return Inbox{}, err
	}
	defer withReference(&err, g.reference)
	if err := authorize(ctx, tx, scope, &g); err != nil {
		return Inbox{}, err
	}
	if err := inboxEnabled(ctx, tx, scope, g); err != nil {
		return Inbox{}, err
	}
	value := Inbox{Window: Window{id, g.now, *g.deadline}, Messages: []Message{}}
	rows, err := tx.Query(ctx, `SELECT m.id,m.subject,m.email_date,m.extract_method,CASE WHEN UPPER(BTRIM(m.extract_method))='RAW' THEN '' ELSE m.parsed_data END`+messagePredicate(scope.Tenant)+` AND ($5::bigint=0 OR m.id<$5) ORDER BY m.id DESC LIMIT 50`, g.account, scope.Tenant, g.opened, g.listing, before)
	if err != nil {
		return Inbox{}, err
	}
	for rows.Next() {
		var message Message
		if err := rows.Scan(&message.ID, &message.Subject, &message.ReceivedAt, &message.Method, &message.Value); err != nil {
			rows.Close()
			return Inbox{}, err
		}
		message.ReceivedAt = message.ReceivedAt.UTC()
		value.Messages = append(value.Messages, message)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return Inbox{}, err
	}
	if err := reauthorize(ctx, tx, scope, &g); err != nil {
		return Inbox{}, err
	}
	value.Window = Window{id, g.now, *g.deadline}
	if err := tx.Commit(ctx); err != nil {
		return Inbox{}, err
	}
	return value, nil
}

func (s *Store) Message(ctx context.Context, scope checkout.Scope, id uuid.UUID, messageID int64) (_ Content, err error) {
	tx, err := accountselection.Begin(ctx, s.db, scope.Tenant)
	if err != nil {
		return Content{}, err
	}
	defer tx.Rollback(ctx)
	g, err := load(ctx, tx, scope, id, "")
	if err != nil {
		return Content{}, err
	}
	defer withReference(&err, g.reference)
	if err := authorize(ctx, tx, scope, &g); err != nil {
		return Content{}, err
	}
	if err := inboxEnabled(ctx, tx, scope, g); err != nil {
		return Content{}, err
	}
	var value Content
	err = tx.QueryRow(ctx, `SELECT m.extract_method,m.parsed_data`+messagePredicate(scope.Tenant)+` AND m.id=$5 LIMIT 1`, g.account, scope.Tenant, g.opened, g.listing, messageID).Scan(&value.Method, &value.Value)
	if errors.Is(err, pgx.ErrNoRows) {
		return Content{}, denied(404, "message_not_found", g.reference)
	}
	if err != nil {
		return Content{}, err
	}
	if err := reauthorize(ctx, tx, scope, &g); err != nil {
		return Content{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return Content{}, err
	}
	return value, nil
}
