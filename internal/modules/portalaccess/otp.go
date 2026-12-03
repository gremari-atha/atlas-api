package portalaccess

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"errors"
	"time"

	"atlas-api/internal/database"
	"atlas-api/internal/modules/accountselection"
	"atlas-api/internal/modules/checkout"
	"atlas-api/internal/modules/otp"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

type Code struct {
	Window
	Type      string     `json:"otp_type"`
	Code      string     `json:"code"`
	PeriodEnd *time.Time `json:"period_end,omitempty"`
}

// Code never accepts an OTP/account identifier from the browser. The only
// mutation is an explicit copy operation, bound to this browser and checkout.
func (s *Store) Code(ctx context.Context, scope checkout.Scope, id uuid.UUID, operation *uuid.UUID) (_ Code, err error) {
	if operation != nil && *operation == uuid.Nil {
		return Code{}, denied(422, "invalid_operation", "")
	}
	tx, err := accountselection.Begin(ctx, s.db, scope.Tenant)
	if err != nil {
		return Code{}, err
	}
	defer tx.Rollback(ctx)
	g, err := load(ctx, tx, scope, id, "")
	if err != nil {
		return Code{}, err
	}
	defer withReference(&err, g.reference)
	if err := authorize(ctx, tx, scope, &g); err != nil {
		return Code{}, err
	}
	var enabled bool
	if err := tx.QueryRow(ctx, `SELECT enable_otp FROM `+database.TenantTable(scope.Tenant, "platform_product_portal")+` WHERE platform_product_id=$1`, g.listing).Scan(&enabled); err != nil {
		return Code{}, err
	}
	if !enabled {
		return Code{}, denied(403, "otp_disabled", g.reference)
	}
	if s.otpCrypto == nil {
		return Code{}, errors.New("OTP encryption unavailable")
	}
	value := Code{Window: Window{id, g.now, *g.deadline}}
	requestHash := sha256.Sum256([]byte("portal-hotp:v1:" + scope.BrowserID.String() + ":" + id.String()))
	resultContext := scope.Tenant + ":portal-hotp:" + id.String()
	if operation != nil {
		var encrypted string
		var savedHash []byte
		var savedOTP int64
		var live bool
		err := tx.QueryRow(ctx, `SELECT request_hash,code_encrypted,otp_id,expires_at>clock_timestamp() FROM `+database.TenantTable(scope.Tenant, "portal_hotp_operation")+` WHERE checkout_id=$1 AND operation_id=$2`, id, *operation).Scan(&savedHash, &encrypted, &savedOTP, &live)
		if err == nil {
			if !live {
				return Code{}, denied(410, "operation_expired", g.reference)
			}
			if subtle.ConstantTimeCompare(savedHash, requestHash[:]) != 1 {
				return Code{}, denied(409, "operation_conflict", g.reference)
			}
			var linked int64
			if err := tx.QueryRow(ctx, `SELECT id FROM `+database.TenantTable(scope.Tenant, "otp")+` WHERE id=$1 AND account_id=$2 AND otp_type='hotp' FOR SHARE`, savedOTP, g.account).Scan(&linked); errors.Is(err, pgx.ErrNoRows) {
				return Code{}, denied(404, "otp_unavailable", g.reference)
			} else if err != nil {
				return Code{}, err
			}
			plain, err := s.otpCrypto.Decrypt(resultContext+":"+operation.String(), encrypted)
			if err != nil {
				return Code{}, err
			}
			value.Type = "hotp"
			value.Code = plain
			if err := reauthorize(ctx, tx, scope, &g); err != nil {
				return Code{}, err
			}
			value.Window = Window{id, g.now, *g.deadline}
			if err := tx.Commit(ctx); err != nil {
				return Code{}, err
			}
			return value, nil
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return Code{}, err
		}
	}
	code, err := otp.ReadAccountCodeInTx(ctx, tx, scope.Tenant, *g.account, s.otpCrypto, operation != nil)
	if errors.Is(err, pgx.ErrNoRows) {
		return Code{}, denied(404, "otp_unavailable", g.reference)
	}
	if err != nil {
		return Code{}, err
	}
	value.Type = code.Type
	value.Code = code.Code
	value.PeriodEnd = code.PeriodEnd
	if operation != nil && code.Type == "hotp" {
		encrypted, err := s.otpCrypto.Encrypt(resultContext+":"+operation.String(), code.Code)
		if err != nil {
			return Code{}, err
		}
		_, err = tx.Exec(ctx, `INSERT INTO `+database.TenantTable(scope.Tenant, "portal_hotp_operation")+` (checkout_id,operation_id,request_hash,otp_id,consumed_counter,code_encrypted,expires_at) VALUES($1,$2,$3,$4,$5,$6,$7)`, id, *operation, requestHash[:], code.ID, code.Counter, encrypted, g.deadline)
		if err != nil {
			return Code{}, err
		}
	}
	if err := reauthorize(ctx, tx, scope, &g); err != nil {
		return Code{}, err
	}
	value.Window = Window{id, g.now, *g.deadline}
	if value.PeriodEnd != nil && !g.now.Before(*value.PeriodEnd) {
		return Code{}, denied(503, "otp_temporarily_unavailable", g.reference)
	}
	if err := tx.Commit(ctx); err != nil {
		return Code{}, err
	}
	return value, nil
}
