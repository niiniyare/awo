package pgx

import (
	"context"

	"github.com/jackc/pgx/v5/pgxpool"

	"awo.so/awo/dbschema"
)

// NewSchemaQuerier adapts a pgx pool to [dbschema.Querier].
//
// The adapter exists so dbschema can introspect a live database without
// importing pgx: schema generation, rendering and diffing are pure functions
// over metadata and should not drag a database driver into every package that
// reasons about them (the CLI's `schema generate` needs no database at all).
// contrib is where driver-specific adapters belong.
func NewSchemaQuerier(pool *pgxpool.Pool) dbschema.Querier {
	return &schemaQuerier{pool: pool}
}

type schemaQuerier struct{ pool *pgxpool.Pool }

func (q *schemaQuerier) Query(ctx context.Context, sql string, args ...any) (dbschema.Rows, error) {
	rows, err := q.pool.Query(ctx, sql, args...)
	if err != nil {
		return nil, err
	}
	return &schemaRows{rows: rows}, nil
}

type schemaRows struct {
	rows interface {
		Next() bool
		Scan(dest ...any) error
		Err() error
		Close()
	}
}

func (r *schemaRows) Next() bool             { return r.rows.Next() }
func (r *schemaRows) Scan(dest ...any) error { return r.rows.Scan(dest...) }
func (r *schemaRows) Err() error             { return r.rows.Err() }
func (r *schemaRows) Close()                 { r.rows.Close() }
