package otp

import (
	"context"
	"errors"
	"math"
	"time"

	"atlas-api/internal/database"
	"atlas-api/internal/security"
	"github.com/jackc/pgx/v5"
)

// AccountCode is internal caller-owned-transaction output, not a public DTO.
// The caller authorizes the account and commits any counter/result atomically.
type AccountCode struct {
	ID         int64
	Type, Code string
	Counter    *uint64
	PeriodEnd  *time.Time
	ServerTime time.Time
}

func ReadAccountCodeInTx(ctx context.Context, tx pgx.Tx, tenant string, accountID int64, crypto *security.OTPCrypto, consume bool) (AccountCode, error) {
	if crypto == nil {
		return AccountCode{}, errors.New("OTP encryption unavailable")
	}
	x, err := scanRecord(tx.QueryRow(ctx, `SELECT `+selectCols()+` FROM `+database.TenantTable(tenant, "otp")+` WHERE account_id=$1 FOR UPDATE`, accountID), &Handler{crypto: crypto}, tenant)
	if err != nil {
		return AccountCode{}, err
	}
	if err := Validate(x.Credential); err != nil {
		return AccountCode{}, errors.New("invalid stored OTP credential")
	}
	// Sample after the credential lock, never from before a blocking wait.
	var now time.Time
	if err := tx.QueryRow(ctx, `SELECT clock_timestamp()`).Scan(&now); err != nil {
		return AccountCode{}, err
	}
	now = now.UTC()
	code, err := Generate(x.Credential, now)
	if err != nil {
		return AccountCode{}, err
	}
	value := AccountCode{ID: x.ID, Type: x.Type, Code: code, ServerTime: now}
	if x.Type == "hotp" {
		value.Counter = x.Counter
		if consume {
			if x.Counter == nil || *x.Counter >= math.MaxInt64 {
				return AccountCode{}, errors.New("HOTP counter exhausted")
			}
			if _, err := tx.Exec(ctx, `UPDATE `+database.TenantTable(tenant, "otp")+` SET counter=counter+1 WHERE id=$1`, x.ID); err != nil {
				return AccountCode{}, err
			}
		}
	} else {
		end := time.Unix((now.Unix()/int64(*x.Period)+1)*int64(*x.Period), 0).UTC()
		value.PeriodEnd = &end
	}
	return value, nil
}
