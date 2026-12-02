package media

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"time"

	"atlas-api/internal/database"

	"github.com/google/uuid"
)

// Recover resumes stale uploading/deleting records and removes old unregistered
// files. The existing API worker calls it; no extra worker service is needed.
func (h *Handler) Recover(ctx context.Context) error {
	rows, err := h.db.Query(ctx, `SELECT id FROM master.tenant ORDER BY id`)
	if err != nil {
		return err
	}
	var tenants []string
	for rows.Next() {
		var id string
		if rows.Scan(&id) != nil {
			rows.Close()
			return errors.New("cannot scan Media tenant")
		}
		tenants = append(tenants, id)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}
	for _, tenant := range tenants {
		var exists bool
		if err := h.db.QueryRow(ctx, `SELECT to_regclass($1) IS NOT NULL`, database.TenantTable(tenant, "media_asset")).Scan(&exists); err != nil {
			return err
		}
		if !exists {
			continue
		}
		rows, err := h.db.Query(ctx, `SELECT id FROM `+database.TenantTable(tenant, "media_asset")+` WHERE state='deleting' OR (state='uploading' AND upload_deadline<=NOW()) ORDER BY created_at LIMIT 200`)
		if err != nil {
			return err
		}
		var ids []uuid.UUID
		for rows.Next() {
			var id uuid.UUID
			if rows.Scan(&id) != nil {
				rows.Close()
				return errors.New("cannot scan Media recovery")
			}
			ids = append(ids, id)
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return err
		}
		for _, id := range ids {
			if err := h.recoverAsset(ctx, tenant, id); err != nil {
				return err
			}
		}
	}
	for _, folder := range []string{"tmp", "files"} {
		entries, err := os.ReadDir(filepath.Join(h.root, folder))
		if err != nil {
			return err
		}
		for _, entry := range entries {
			if entry.Type()&os.ModeSymlink != 0 || entry.IsDir() {
				continue
			}
			name := entry.Name()
			id, err := uuid.Parse(strings.TrimSuffix(strings.TrimSuffix(name, ".jpg"), ".png"))
			if err != nil {
				continue
			}
			if folder == "tmp" && name != id.String() {
				continue
			}
			if folder == "files" && !validKey(id, name) {
				continue
			}
			info, err := entry.Info()
			if err != nil {
				return err
			}
			if time.Since(info.ModTime()) < 15*time.Minute {
				continue
			}
			var registered bool
			if err := h.db.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM master.media_locator WHERE id=$1)`, id).Scan(&registered); err != nil {
				return err
			}
			if !registered {
				if err := os.Remove(filepath.Join(h.root, folder, name)); err != nil && !errors.Is(err, os.ErrNotExist) {
					return err
				}
			}
		}
	}
	return nil
}

func (h *Handler) recoverAsset(ctx context.Context, tenant string, id uuid.UUID) error {
	tx, err := h.db.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	var owner string
	if err := tx.QueryRow(ctx, `SELECT id FROM master.tenant WHERE id=$1 FOR UPDATE`, tenant).Scan(&owner); err != nil {
		return err
	}
	result, err := tx.Exec(ctx, `UPDATE `+database.TenantTable(tenant, "media_asset")+` SET state='deleting',updated_at=NOW() WHERE id=$1 AND (state='deleting' OR (state='uploading' AND upload_deadline<=NOW()))`, id)
	if err != nil {
		return err
	}
	if result.RowsAffected() == 0 {
		return nil
	}
	if err := tx.Commit(ctx); err != nil {
		return err
	}
	for _, path := range []string{filepath.Join(h.root, "tmp", id.String()), filepath.Join(h.root, "files", id.String()+".jpg"), filepath.Join(h.root, "files", id.String()+".png")} {
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	return h.finishDelete(ctx, tenant, id)
}
