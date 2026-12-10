package postgres

import (
	"context"
	"errors"

	f "github.com/StuHelper/stuhelper-services/favorites"
	"github.com/StuHelper/stuhelper-services/favorites/postgres/internal/db"
	"github.com/jackc/pgx/v5"
)

var _ f.ExportReader = (*Repository)(nil)

func (r *Repository) ExportFavorites(ctx context.Context, owner, folderID, kind string, pos f.ExportPosition, limit int) ([]f.Folder, []f.ExportItem, error) {
	if !r.readyDB() {
		return nil, nil, f.ErrUnavailable
	}
	tx, e := r.Pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if e != nil {
		return nil, nil, safe(e)
	}
	defer tx.Rollback(ctx)
	q := db.New(tx)

	closed, e := q.IsOwnerClosed(ctx, owner)
	if errors.Is(e, pgx.ErrNoRows) {
		if folderID != "" {
			return nil, nil, f.ErrNotFound
		}
		return []f.Folder{}, []f.ExportItem{}, safe(tx.Commit(ctx))
	}
	if e != nil {
		return nil, nil, safe(e)
	}
	if closed {
		return nil, nil, f.WithReason(f.ErrForbidden, f.ReasonOwnerClosed)
	}

	// Page folders before counting their items so a small export page cannot aggregate the entire owner.
	folderRows, e := q.ListExportFolders(ctx, db.ListExportFoldersParams{
		OwnerKey: owner,
		Column2:  folderID,
		Column3:  pos.FolderAfter,
		Column4:  pos.LastFolderDefault,
		Limit:    int32(limit),
		Column6:  pos.FoldersDone,
	})
	if e != nil {
		return nil, nil, safe(e)
	}
	folders := make([]f.Folder, 0, len(folderRows))
	for _, row := range folderRows {
		folders = append(folders, folderFromCounts(row.ID, row.Name, row.IsDefault, row.Revision, row.Position, row.CreatedAt, row.Total, row.Courses, row.Teachers, row.Resources))
	}
	if folderID != "" && len(folders) == 0 {
		exists, e := q.FolderExists(ctx, db.FolderExistsParams{OwnerKey: owner, ID: folderID})
		if e != nil {
			return nil, nil, safe(e)
		}
		if !exists {
			return nil, nil, f.ErrNotFound
		}
	}

	itemRows, e := q.ListExportItems(ctx, db.ListExportItemsParams{
		OwnerKey: owner,
		Column2:  folderID,
		Column3:  kind,
		Column4:  pos.ID,
		Column5:  pos.CreatedAt,
		Limit:    int32(limit),
		Column7:  pos.ItemsDone,
	})
	if e != nil {
		return nil, nil, safe(e)
	}
	items := make([]f.ExportItem, 0, len(itemRows))
	for _, row := range itemRows {
		items = append(items, f.ExportItem{
			ID:         row.ID,
			Kind:       row.Kind,
			TargetID:   row.CanonicalTargetID,
			Title:      row.Title,
			FolderID:   row.FolderID,
			FolderName: row.FolderName,
			CreatedAt:  row.CreatedAt,
		})
	}
	if e = tx.Commit(ctx); e != nil {
		return nil, nil, safe(e)
	}
	return folders, items, nil
}
