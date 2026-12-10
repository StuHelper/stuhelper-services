// Package postgres owns only information-query audit data.
package postgres

import (
	"context"
	"embed"
	"encoding/json"
	"io/fs"
	"slices"
	"strconv"

	sq "github.com/Masterminds/squirrel"
	"github.com/StuHelper/stuhelper-platform/admin"
	"github.com/StuHelper/stuhelper-platform/migrate"
	iq "github.com/StuHelper/stuhelper-services/informationquery"
	"github.com/StuHelper/stuhelper-services/informationquery/postgres/internal/db"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
)

//go:embed migrations/*.sql
var migrations embed.FS

type Repository struct{ Pool *pgxpool.Pool }

// Migrate must run with a separate migration identity.
func (r Repository) Migrate(ctx context.Context) error {
	return MigrateFS(ctx, r.Pool, migrations, "migrations")
}

// MigrateFS applies ordered goose SQL migrations from dir with schema advisory
// locking and SHA-256 tamper protection.
func MigrateFS(ctx context.Context, pool *pgxpool.Pool, fsys fs.FS, dir string) error {
	if pool == nil {
		return iq.ErrUnavailable
	}
	return migrate.Up(ctx, pool, migrate.Options{
		Schema: "information_query",
		FS:     fsys,
		Dir:    dir,
	})
}

func (r Repository) Append(ctx context.Context, a iq.Audit) error {
	if r.Pool == nil {
		return iq.ErrUnavailable
	}
	_, err := appendAudit(ctx, db.New(r.Pool), a)
	return err
}

func appendAudit(ctx context.Context, queries *db.Queries, a iq.Audit) (int64, error) {
	a = iq.SanitizeAuditForContext(ctx, a)
	extra := slices.Clone(a.Scopes)
	for _, scopes := range a.TargetScopes {
		extra = append(extra, scopes...)
	}
	body, err := json.Marshal(a)
	if err != nil {
		return 0, err
	}
	targets, err := json.Marshal(a.TargetScopes)
	if err != nil {
		return 0, err
	}
	scopes, err := json.Marshal(append([]admin.Scope{}, extra...))
	if err != nil {
		return 0, err
	}
	return queries.AppendAudit(ctx, db.AppendAuditParams{
		School:       a.Scope.School,
		GroupID:      a.Scope.Group,
		Module:       a.Scope.Module,
		Body:         body,
		CreatedAt:    pgtype.Timestamptz{Time: a.CreatedAt.UTC(), Valid: true},
		TargetScopes: targets,
		Column7:      scopes,
	})
}

func buildAuditConditions(f iq.AuditFilter) (sq.And, error) {
	conds := sq.And{}
	if f.After != "" {
		after, err := strconv.ParseInt(f.After, 10, 64)
		if err != nil {
			return nil, err
		}
		conds = append(conds, sq.Lt{"id": after})
	}
	if f.Scope.School != "*" {
		conds = append(conds, sq.Eq{"school": f.Scope.School})
	}
	if f.Scope.Group != "*" {
		conds = append(conds, sq.Eq{"group_id": f.Scope.Group})
	}
	if f.Scope.Module != "*" {
		conds = append(conds, sq.Eq{"module": f.Scope.Module})
	}
	metadata := sq.And{}
	if f.Actor != "" {
		metadata = append(metadata, sq.Expr("a.body->>'actor' = ?", f.Actor))
	}
	if f.Target != "" {
		targetJSON, err := json.Marshal([]string{f.Target})
		if err != nil {
			return nil, err
		}
		metadata = append(metadata, sq.Expr("(a.body->'targets') @> ?::jsonb", string(targetJSON)))
		if f.Scope != admin.Global {
			// A target filter must have the same visibility as the returned target.
			required := map[string]string{}
			if f.Scope.School != "*" {
				required["school"] = f.Scope.School
			}
			if f.Scope.Group != "*" {
				required["group"] = f.Scope.Group
			}
			if f.Scope.Module != "*" {
				required["module"] = f.Scope.Module
			}
			tuple, err := json.Marshal([]map[string]string{required})
			if err != nil {
				return nil, err
			}
			metadata = append(metadata, sq.Expr(
				"COALESCE(NULLIF(a.target_scopes->(?::text), '[]'::jsonb),jsonb_build_array(a.body->'scope')) @> ?::jsonb",
				f.Target,
				string(tuple),
			))
		}
	}
	if f.Action != "" {
		metadata = append(metadata, sq.Expr("a.body->>'action' = ?", f.Action))
	}
	if f.Result != "" {
		metadata = append(metadata, sq.Expr("a.body->>'result' = ?", f.Result))
	}
	if f.Channel != "" {
		metadata = append(metadata, sq.Expr("a.body->>'channel' = ?", f.Channel))
	}
	if f.CreatedFrom != nil {
		metadata = append(metadata, sq.GtOrEq{"a.created_at": f.CreatedFrom.UTC()})
	}
	if f.CreatedUntil != nil {
		metadata = append(metadata, sq.LtOrEq{"a.created_at": f.CreatedUntil.UTC()})
	}
	if len(metadata) > 0 {
		sub := sq.Select("a.id").From("information_query.audit a").Where(metadata)
		conds = append(conds, sq.Expr("id IN (?)", sub))
	}
	return conds, nil
}

func (r Repository) Read(ctx context.Context, f iq.AuditFilter) (out iq.AuditPage, err error) {
	if r.Pool == nil {
		return out, iq.ErrUnavailable
	}
	if f.Limit < 1 || f.Limit > 100 {
		return out, iq.ErrInvalid
	}
	conds, err := buildAuditConditions(f)
	if err != nil {
		return out, err
	}
	psql := sq.StatementBuilder.PlaceholderFormat(sq.Dollar)
	limit := uint64(f.Limit + 1)

	var query string
	var args []any
	if f.Scope == admin.Global {
		b := psql.Select("id", "body", "target_scopes").
			From("information_query.audit").
			OrderBy("id DESC").
			Limit(limit)
		if len(conds) > 0 {
			b = b.Where(conds)
		}
		query, args, err = b.ToSql()
	} else {
		// Cap each ordered input before merging. An audit may match multiple observed scopes.
		base := sq.Select("id").From("information_query.audit").OrderBy("id DESC").Limit(limit)
		extra := sq.Select("id").Distinct().From("information_query.audit_scopes").OrderBy("id DESC").Limit(limit)
		if len(conds) > 0 {
			base = base.Where(conds)
			extra = extra.Where(conds)
		}
		cte := sq.ConcatExpr(
			"WITH page AS ((",
			base,
			") UNION (",
			extra,
			") ORDER BY id DESC LIMIT ",
			strconv.FormatUint(limit, 10),
			")",
		)
		outer := psql.Select("a.id", "a.body", "a.target_scopes").
			PrefixExpr(cte).
			From("page").
			Join("information_query.audit a USING (id)").
			OrderBy("a.id DESC")
		query, args, err = outer.ToSql()
	}
	if err != nil {
		return out, err
	}
	rows, err := r.Pool.Query(ctx, query, args...)
	if err != nil {
		return out, err
	}
	defer rows.Close()
	out.Items = []iq.Audit{}
	for rows.Next() {
		var id int64
		var b, tsBytes []byte
		if err = rows.Scan(&id, &b, &tsBytes); err != nil {
			return out, err
		}
		var a iq.Audit
		if err = json.Unmarshal(b, &a); err != nil {
			return out, err
		}
		if f.Scope != admin.Global && len(a.Targets) > 0 {
			var targets map[string][]admin.Scope
			if err = json.Unmarshal(tsBytes, &targets); err != nil {
				return out, err
			}
			filtered := make([]string, 0, len(a.Targets))
			for _, target := range a.Targets {
				scopes := targets[target]
				// Legacy/provider rows only have the original request scope.
				if (len(scopes) == 0 && f.Scope.Contains(a.Scope)) || slices.ContainsFunc(scopes, f.Scope.Contains) {
					filtered = append(filtered, target)
				}
			}
			a.Targets = filtered
		}
		a = iq.SanitizeAudit(a)
		a.ID = strconv.FormatInt(id, 10)
		out.Items = append(out.Items, a)
	}
	if len(out.Items) > f.Limit {
		out.Items = out.Items[:f.Limit]
		out.NextCursor = out.Items[len(out.Items)-1].ID
	}
	return out, rows.Err()
}
