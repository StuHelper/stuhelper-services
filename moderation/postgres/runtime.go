package postgres

import (
	"context"

	moderation "github.com/StuHelper/stuhelper-services/moderation"
	"github.com/StuHelper/stuhelper-services/moderation/postgres/internal/db"
)

// CheckRuntime rejects migration identities and privileges crossing module schemas.
func (r *Repository) CheckRuntime(ctx context.Context) error {
	if r == nil || r.Pool == nil {
		return moderation.ErrUnavailable
	}
	unsafe, err := db.New(r.Pool).CheckRuntimeUnsafe(ctx)
	if err != nil || unsafe {
		return moderation.ErrUnavailable
	}
	return nil
}
