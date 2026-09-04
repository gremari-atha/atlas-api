package database

import "github.com/jackc/pgx/v5"

// TenantTable safely quotes a tenant schema and table name for SQL assembly.
func TenantTable(tenantID, table string) string {
	return pgx.Identifier{tenantID, table}.Sanitize()
}
