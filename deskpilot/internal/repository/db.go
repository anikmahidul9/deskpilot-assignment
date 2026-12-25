package repository

import (
	"database/sql"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jackc/pgx/v5/stdlib"
)

// pgxPoolAsSQLDB exposes the existing pgx pool to goose (which expects *sql.DB)
// without opening a second connection pool. The caller closes the returned DB.
func pgxPoolAsSQLDB(pool *pgxpool.Pool) *sql.DB {
	return stdlib.OpenDBFromPool(pool)
}
