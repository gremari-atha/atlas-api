package checkout

import (
	"context"
	"time"

	"atlas-api/internal/database"
	"atlas-api/internal/modules/catalog"
	"github.com/google/uuid"
)

type View struct {
	Access              *AccessView          `json:"access,omitempty"`
	Snapshot            catalog.SaleSnapshot `json:"snapshot"`
	CustomerName        string               `json:"customer_name"`
	ID                  uuid.UUID            `json:"id"`
	SupportReference    string               `json:"support_reference"`
	PaymentState        string               `json:"payment_state"`
	PaymentPhase        string               `json:"payment_phase"`
	FulfillmentState    string               `json:"fulfillment_state"`
	Principal           int64                `json:"principal"`
	UniqueCode          *int64               `json:"unique_code"`
	Total               *int64               `json:"total"`
	QRISPayload         *string              `json:"qris_payload,omitempty"`
	MerchantName        *string              `json:"merchant_name"`
	ExpiresAt           *time.Time           `json:"expires_at"`
	CheckingEndsAt      *time.Time           `json:"checking_ends_at"`
	ServerTime          time.Time            `json:"server_time"`
	APID                *string              `json:"ap_id,omitempty"`
	Whatsapp            string               `json:"whatsapp"`
	AccessWindowMinutes int                  `json:"access_window_minutes"`
}

type AccessView struct {
	State           string     `json:"state"`
	AccessExpiresAt *time.Time `json:"access_expires_at,omitempty"`
}

func (s *Store) Read(ctx context.Context, scope Scope, id uuid.UUID) (View, error) {
	var view View
	var ap string
	var qr *string
	err := s.db.QueryRow(ctx, `SELECT c.id,c.support_reference,c.payment_state,c.fulfillment_state,c.principal,c.unique_code,c.total,c.qris_payload,c.merchant_name,c.expires_at,c.checking_ends_at,c.ap_id,NOW(),cfg.whatsapp,c.snapshot,c.customer_name,x.access_window_minutes
		FROM `+database.TenantTable(scope.Tenant, "portal_checkout")+` c JOIN `+database.TenantTable(scope.Tenant, "portal_browser_link")+` b ON b.checkout_id=c.id AND b.browser_id=$2 AND b.expires_at>NOW()
		JOIN `+database.TenantTable(scope.Tenant, "portal_config")+` cfg ON cfg.portal_id=c.portal_id
		JOIN `+database.TenantTable(scope.Tenant, "platform_product_portal")+` x ON x.platform_product_id=c.listing_id
		WHERE c.id=$1 AND c.portal_id=$3 AND c.purge_after>NOW()`, id, scope.BrowserID, scope.PortalID).Scan(&view.ID, &view.SupportReference, &view.PaymentState, &view.FulfillmentState, &view.Principal, &view.UniqueCode, &view.Total, &qr, &view.MerchantName, &view.ExpiresAt, &view.CheckingEndsAt, &ap, &view.ServerTime, &view.Whatsapp, &view.Snapshot, &view.CustomerName, &view.AccessWindowMinutes)
	if err != nil {
		return View{}, err
	}
	view.ServerTime = view.ServerTime.UTC()
	if view.ExpiresAt != nil {
		utc := view.ExpiresAt.UTC()
		view.ExpiresAt = &utc
	}
	if view.CheckingEndsAt != nil {
		utc := view.CheckingEndsAt.UTC()
		view.CheckingEndsAt = &utc
	}
	view.PaymentPhase = view.PaymentState
	if view.PaymentState == "pending" && view.ExpiresAt != nil {
		if view.ServerTime.Before(*view.ExpiresAt) {
			view.QRISPayload = qr
		} else {
			view.PaymentPhase = "verifying"
		}
	}
	if (view.PaymentState == "pending" || view.PaymentState == "verifying") && view.CheckingEndsAt != nil && !view.ServerTime.Before(*view.CheckingEndsAt) {
		view.PaymentPhase = "unknown"
		view.QRISPayload = nil
	}
	if view.FulfillmentState == "ready" {
		view.APID = &ap
	}
	return view, nil
}

func (s *Store) Active(ctx context.Context, scope Scope) (View, error) {
	var id uuid.UUID
	err := s.db.QueryRow(ctx, `SELECT c.id FROM `+database.TenantTable(scope.Tenant, "portal_checkout")+` c
		LEFT JOIN `+database.TenantTable(scope.Tenant, "portal_access")+` a ON a.checkout_id=c.id
		WHERE c.portal_id=$1 AND c.browser_id=$2 AND c.purge_after>NOW()
		AND (c.holds_capacity OR (c.fulfillment_state='ready' AND (a.opened_at IS NULL OR (a.owner_browser_id=$2 AND a.access_expires_at>NOW()))))
		ORDER BY c.holds_capacity DESC,c.created_at DESC LIMIT 1`, scope.PortalID, scope.BrowserID).Scan(&id)
	if err != nil {
		return View{}, err
	}
	return s.Read(ctx, scope, id)
}
