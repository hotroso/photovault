// Package store manages the PostgreSQL metadata index and Redis token/cache store.
//
// Core principle (see ARCHITECTURE.md §5): FILES ON DISK are the source of truth.
// PostgreSQL is strictly a rebuildable index; if lost, it can be restored via reindex.
package store

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Photo represents an indexed backup photo or video record.
type Photo struct {
	ID           int64
	RelPath      string // path relative to DataDir, e.g. "me/Photos/IMG_0001.HEIC"
	OriginalName string
	Size         int64
	SHA256       string
	TakenAt      time.Time // from X-OC-Mtime if present, otherwise upload timestamp
	MIME         string
	UploadedAt   time.Time
	IsTrash      bool   // true if placed in trash (recyclebin/) due to deduplication
	DupOf        *int64 // ID of the original photo this record duplicates (nil for originals)
	LogicalPath  string // M2: path exposed to the app, e.g. "me/Photos/IMG_0001.jpg"

	// Display dimensions (EXIF-rotated) for gallery layout. 0 = unmeasured,
	// -1 = unmeasurable (video/HEIC/corrupt image). Only ListPage populates these fields.
	Width  int
	Height int
}

// Postgres wraps the pgx connection pool and metadata index operations.
type Postgres struct {
	pool *pgxpool.Pool
}

// NewPostgres opens a connection pool from dsn and ensures the schema exists.
// An empty dsn is valid for M0-M1 (returns a nil-safe store where all operations are no-ops).
func NewPostgres(ctx context.Context, dsn string) (*Postgres, error) {
	if dsn == "" {
		return &Postgres{}, nil
	}
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		return nil, fmt.Errorf("open postgres pool: %w", err)
	}
	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("ping postgres: %w", err)
	}
	pg := &Postgres{pool: pool}
	if err := pg.migrate(ctx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("migrate schema: %w", err)
	}
	return pg, nil
}

// enabled reports whether the store has an active database pool.
func (p *Postgres) enabled() bool { return p != nil && p.pool != nil }

// Close closes the underlying connection pool.
func (p *Postgres) Close() {
	if p.enabled() {
		p.pool.Close()
	}
}

func (p *Postgres) migrate(ctx context.Context) error {
	const schema = `
CREATE TABLE IF NOT EXISTS photos (
    id            BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    rel_path      TEXT NOT NULL UNIQUE,
    original_name TEXT NOT NULL,
    size          BIGINT NOT NULL,
    sha256        TEXT NOT NULL,
    taken_at      TIMESTAMPTZ NOT NULL,
    mime          TEXT NOT NULL,
    uploaded_at   TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX IF NOT EXISTS photos_taken_at_idx ON photos (taken_at DESC);
-- yyyymm + global dedup: trash flag, pointer to original, and a non-unique
-- sha256 index (originals and duplicates share the same hash).
ALTER TABLE photos ADD COLUMN IF NOT EXISTS is_trash BOOLEAN NOT NULL DEFAULT false;
ALTER TABLE photos ADD COLUMN IF NOT EXISTS dup_of BIGINT;
CREATE INDEX IF NOT EXISTS photos_sha256_idx ON photos (sha256);
-- M2: logical path exposed to the app (e.g. "me/Photos/x.jpg"), decoupled from
-- physical rel_path ("photos/<yyyymm>/x.jpg"). Used by PROPFIND to reconstruct
-- the uploaded folder tree. Indexed for directory prefix lookups.
ALTER TABLE photos ADD COLUMN IF NOT EXISTS logical_path TEXT;
CREATE INDEX IF NOT EXISTS photos_logical_path_idx ON photos (logical_path);
-- Gallery: image dimensions (measured lazily on view and cached) and a partial
-- index for keyset pagination (taken_at, id) over active (non-trash) photos.
ALTER TABLE photos ADD COLUMN IF NOT EXISTS width INT NOT NULL DEFAULT 0;
ALTER TABLE photos ADD COLUMN IF NOT EXISTS height INT NOT NULL DEFAULT 0;
CREATE INDEX IF NOT EXISTS photos_active_taken_idx ON photos (taken_at DESC, id DESC) WHERE is_trash = false;
`
	_, err := p.pool.Exec(ctx, schema)
	return err
}

// UpsertPhoto inserts or updates a photo record keyed by rel_path.
func (p *Postgres) UpsertPhoto(ctx context.Context, ph Photo) error {
	_, err := p.UpsertPhotoID(ctx, ph)
	return err
}

// UpsertPhotoID behaves like UpsertPhoto and returns the record ID (0 if Postgres is disabled).
// The ID is returned to the app in the OC-FileId header after upload.
func (p *Postgres) UpsertPhotoID(ctx context.Context, ph Photo) (int64, error) {
	if !p.enabled() {
		return 0, nil
	}
	const q = `
INSERT INTO photos (rel_path, original_name, size, sha256, taken_at, mime, is_trash, dup_of, logical_path, uploaded_at)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, now())
ON CONFLICT (rel_path) DO UPDATE SET
    original_name = EXCLUDED.original_name,
    size          = EXCLUDED.size,
    sha256        = EXCLUDED.sha256,
    taken_at      = EXCLUDED.taken_at,
    mime          = EXCLUDED.mime,
    is_trash      = EXCLUDED.is_trash,
    dup_of        = EXCLUDED.dup_of,
    logical_path  = EXCLUDED.logical_path,
    uploaded_at   = now()
RETURNING id;
`
	var id int64
	err := p.pool.QueryRow(ctx, q, ph.RelPath, ph.OriginalName, ph.Size, ph.SHA256, ph.TakenAt, ph.MIME, ph.IsTrash, ph.DupOf, ph.LogicalPath).Scan(&id)
	return id, err
}

// GetByRelPath fetches a record by its physical relative path (used for deduplication and verification).
func (p *Postgres) GetByRelPath(ctx context.Context, relPath string) (*Photo, error) {
	if !p.enabled() {
		return nil, nil
	}
	const q = `
SELECT id, rel_path, original_name, size, sha256, taken_at, mime, is_trash, dup_of, COALESCE(logical_path,'') AS logical_path, uploaded_at
FROM photos WHERE rel_path = $1;
`
	var ph Photo
	err := p.pool.QueryRow(ctx, q, relPath).Scan(
		&ph.ID, &ph.RelPath, &ph.OriginalName, &ph.Size, &ph.SHA256, &ph.TakenAt, &ph.MIME, &ph.IsTrash, &ph.DupOf, &ph.LogicalPath, &ph.UploadedAt,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &ph, nil
}

// GetByLogicalPath fetches an active (non-trash) record by its app-facing logical path,
// e.g. "me/Photos/IMG_0001.jpg". Used by GET, DELETE, MOVE, and file-level PROPFIND.
func (p *Postgres) GetByLogicalPath(ctx context.Context, logicalPath string) (*Photo, error) {
	if !p.enabled() {
		return nil, nil
	}
	const q = `
SELECT id, rel_path, original_name, size, sha256, taken_at, mime, is_trash, dup_of, COALESCE(logical_path,'') AS logical_path, uploaded_at
FROM photos WHERE logical_path = $1 AND is_trash = false
ORDER BY uploaded_at DESC LIMIT 1;
`
	var ph Photo
	err := p.pool.QueryRow(ctx, q, logicalPath).Scan(
		&ph.ID, &ph.RelPath, &ph.OriginalName, &ph.Size, &ph.SHA256, &ph.TakenAt, &ph.MIME, &ph.IsTrash, &ph.DupOf, &ph.LogicalPath, &ph.UploadedAt,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &ph, nil
}

// ListByLogicalPrefix returns active (non-trash) photos whose logical_path starts with
// prefix (trailing "/" supplied by caller). Used by PROPFIND to list children of a logical
// directory. Returns at most limit records, newest first.
func (p *Postgres) ListByLogicalPrefix(ctx context.Context, prefix string, limit int) ([]Photo, error) {
	if !p.enabled() {
		return nil, nil
	}
	const q = `
SELECT id, rel_path, original_name, size, sha256, taken_at, mime, is_trash, dup_of, COALESCE(logical_path,'') AS logical_path, uploaded_at
FROM photos
WHERE is_trash = false AND logical_path LIKE $1
ORDER BY taken_at DESC
LIMIT $2;
`
	// Escape SQL LIKE wildcards in prefix to prevent unintended matches.
	esc := escapeLike(prefix)
	rows, err := p.pool.Query(ctx, q, esc+"%", limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []Photo
	for rows.Next() {
		var ph Photo
		if err := rows.Scan(&ph.ID, &ph.RelPath, &ph.OriginalName, &ph.Size, &ph.SHA256, &ph.TakenAt, &ph.MIME, &ph.IsTrash, &ph.DupOf, &ph.LogicalPath, &ph.UploadedAt); err != nil {
			return nil, err
		}
		out = append(out, ph)
	}
	return out, rows.Err()
}

// UpdateLogicalPath updates logical_path and original_name for a record identified by physical
// rel_path. Used by MOVE: the physical file stays put (yyyymm layout is independent of logical
// names), and only the logical mapping changes.
func (p *Postgres) UpdateLogicalPath(ctx context.Context, relPath, newLogicalPath, newOriginalName string) error {
	if !p.enabled() {
		return nil
	}
	_, err := p.pool.Exec(ctx,
		`UPDATE photos SET logical_path = $2, original_name = $3 WHERE rel_path = $1;`,
		relPath, newLogicalPath, newOriginalName,
	)
	return err
}

// escapeLike escapes SQL LIKE metacharacters (\, %, _) so prefixes match literally.
func escapeLike(s string) string {
	s = strings.ReplaceAll(s, `\`, `\\`)
	s = strings.ReplaceAll(s, `%`, `\%`)
	s = strings.ReplaceAll(s, `_`, `\_`)
	return s
}

// ListByDate returns active photos with taken_at in [from, to), newest first.
func (p *Postgres) ListByDate(ctx context.Context, from, to time.Time, limit int) ([]Photo, error) {
	if !p.enabled() {
		return nil, nil
	}
	const q = `
SELECT id, rel_path, original_name, size, sha256, taken_at, mime, is_trash, dup_of, COALESCE(logical_path,'') AS logical_path, uploaded_at
FROM photos
WHERE taken_at >= $1 AND taken_at < $2 AND is_trash = false
ORDER BY taken_at DESC
LIMIT $3;
`
	rows, err := p.pool.Query(ctx, q, from, to, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []Photo
	for rows.Next() {
		var ph Photo
		if err := rows.Scan(&ph.ID, &ph.RelPath, &ph.OriginalName, &ph.Size, &ph.SHA256, &ph.TakenAt, &ph.MIME, &ph.IsTrash, &ph.DupOf, &ph.LogicalPath, &ph.UploadedAt); err != nil {
			return nil, err
		}
		out = append(out, ph)
	}
	return out, rows.Err()
}

// ListAll returns all active (non-trash) photos, newest first.
func (p *Postgres) ListAll(ctx context.Context, limit int) ([]Photo, error) {
	if !p.enabled() {
		return nil, nil
	}
	const q = `
SELECT id, rel_path, original_name, size, sha256, taken_at, mime, is_trash, dup_of, COALESCE(logical_path,'') AS logical_path, uploaded_at
FROM photos WHERE is_trash = false ORDER BY taken_at DESC LIMIT $1;
`
	rows, err := p.pool.Query(ctx, q, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []Photo
	for rows.Next() {
		var ph Photo
		if err := rows.Scan(&ph.ID, &ph.RelPath, &ph.OriginalName, &ph.Size, &ph.SHA256, &ph.TakenAt, &ph.MIME, &ph.IsTrash, &ph.DupOf, &ph.LogicalPath, &ph.UploadedAt); err != nil {
			return nil, err
		}
		out = append(out, ph)
	}
	return out, rows.Err()
}

// GetBySHA256 returns the earliest uploaded record matching hash for global deduplication.
// Returns (nil, nil) if no match is found.
func (p *Postgres) GetBySHA256(ctx context.Context, hash string) (*Photo, error) {
	if !p.enabled() {
		return nil, nil
	}
	const q = `
SELECT id, rel_path, original_name, size, sha256, taken_at, mime, is_trash, dup_of, COALESCE(logical_path,'') AS logical_path, uploaded_at
FROM photos WHERE sha256 = $1 ORDER BY uploaded_at ASC LIMIT 1;
`
	var ph Photo
	err := p.pool.QueryRow(ctx, q, hash).Scan(
		&ph.ID, &ph.RelPath, &ph.OriginalName, &ph.Size, &ph.SHA256, &ph.TakenAt, &ph.MIME, &ph.IsTrash, &ph.DupOf, &ph.LogicalPath, &ph.UploadedAt,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &ph, nil
}

// ListTrash returns trashed records, newest first.
func (p *Postgres) ListTrash(ctx context.Context, limit int) ([]Photo, error) {
	if !p.enabled() {
		return nil, nil
	}
	const q = `
SELECT id, rel_path, original_name, size, sha256, taken_at, mime, is_trash, dup_of, COALESCE(logical_path,'') AS logical_path, uploaded_at
FROM photos WHERE is_trash = true ORDER BY taken_at DESC LIMIT $1;
`
	rows, err := p.pool.Query(ctx, q, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []Photo
	for rows.Next() {
		var ph Photo
		if err := rows.Scan(&ph.ID, &ph.RelPath, &ph.OriginalName, &ph.Size, &ph.SHA256, &ph.TakenAt, &ph.MIME, &ph.IsTrash, &ph.DupOf, &ph.LogicalPath, &ph.UploadedAt); err != nil {
			return nil, err
		}
		out = append(out, ph)
	}
	return out, rows.Err()
}

// GetByID fetches a record by ID (used on the trash view to resolve original filenames via dup_of).
func (p *Postgres) GetByID(ctx context.Context, id int64) (*Photo, error) {
	if !p.enabled() {
		return nil, nil
	}
	const q = `
SELECT id, rel_path, original_name, size, sha256, taken_at, mime, is_trash, dup_of, COALESCE(logical_path,'') AS logical_path, uploaded_at
FROM photos WHERE id = $1;
`
	var ph Photo
	err := p.pool.QueryRow(ctx, q, id).Scan(
		&ph.ID, &ph.RelPath, &ph.OriginalName, &ph.Size, &ph.SHA256, &ph.TakenAt, &ph.MIME, &ph.IsTrash, &ph.DupOf, &ph.LogicalPath, &ph.UploadedAt,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &ph, nil
}

// DeletePhotoByID permanently deletes a record by ID from the index.
func (p *Postgres) DeletePhotoByID(ctx context.Context, id int64) error {
	if !p.enabled() {
		return nil
	}
	_, err := p.pool.Exec(ctx, `DELETE FROM photos WHERE id = $1;`, id)
	return err
}

// DeletePhotoByRelPath deletes a record by rel_path.
func (p *Postgres) DeletePhotoByRelPath(ctx context.Context, rel string) error {
	if !p.enabled() {
		return nil
	}
	_, err := p.pool.Exec(ctx, `DELETE FROM photos WHERE rel_path = $1;`, rel)
	return err
}

// SetTrashState updates rel_path, is_trash, and dup_of when restoring or trashing a record.
// oldRelPath locates the row; newRelPath is its new physical path after moving on disk.
func (p *Postgres) SetTrashState(ctx context.Context, oldRelPath, newRelPath string, isTrash bool, dupOf *int64) error {
	if !p.enabled() {
		return nil
	}
	_, err := p.pool.Exec(ctx,
		`UPDATE photos SET rel_path = $2, is_trash = $3, dup_of = $4 WHERE rel_path = $1;`,
		oldRelPath, newRelPath, isTrash, dupOf,
	)
	return err
}

// DeleteNotIn deletes records whose rel_path is not in keep (used during reindex).
func (p *Postgres) DeleteNotIn(ctx context.Context, keep map[string]struct{}) (int64, error) {
	if !p.enabled() {
		return 0, nil
	}
	rows, err := p.pool.Query(ctx, `SELECT rel_path FROM photos;`)
	if err != nil {
		return 0, err
	}
	var toDelete []string
	for rows.Next() {
		var rp string
		if err := rows.Scan(&rp); err != nil {
			rows.Close()
			return 0, err
		}
		if _, ok := keep[rp]; !ok {
			toDelete = append(toDelete, rp)
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}

	var n int64
	for _, rp := range toDelete {
		ct, err := p.pool.Exec(ctx, `DELETE FROM photos WHERE rel_path = $1;`, rp)
		if err != nil {
			return n, err
		}
		n += ct.RowsAffected()
	}
	return n, nil
}

// PageCursor represents a keyset pagination cursor for fetching photos older than (taken_at, id).
type PageCursor struct {
	TakenAt time.Time
	ID      int64
}

// ListPage returns a page of active (non-trash) photos, newest first, using keyset pagination
// (no OFFSET) so deep pages remain fast. after=nil fetches the first page; non-nil from/to
// bounds restrict taken_at to [from, to).
func (p *Postgres) ListPage(ctx context.Context, after *PageCursor, from, to *time.Time, limit int) ([]Photo, error) {
	if !p.enabled() {
		return nil, nil
	}
	var afterTaken *time.Time
	var afterID int64
	if after != nil {
		afterTaken, afterID = &after.TakenAt, after.ID
	}
	const q = `
SELECT id, rel_path, original_name, size, sha256, taken_at, mime, is_trash, dup_of, COALESCE(logical_path,'') AS logical_path, uploaded_at, width, height
FROM photos
WHERE is_trash = false
  AND ($1::timestamptz IS NULL OR (taken_at, id) < ($1::timestamptz, $2::bigint))
  AND ($3::timestamptz IS NULL OR taken_at >= $3::timestamptz)
  AND ($4::timestamptz IS NULL OR taken_at < $4::timestamptz)
ORDER BY taken_at DESC, id DESC
LIMIT $5;
`
	rows, err := p.pool.Query(ctx, q, afterTaken, afterID, from, to, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []Photo
	for rows.Next() {
		var ph Photo
		if err := rows.Scan(&ph.ID, &ph.RelPath, &ph.OriginalName, &ph.Size, &ph.SHA256, &ph.TakenAt, &ph.MIME, &ph.IsTrash, &ph.DupOf, &ph.LogicalPath, &ph.UploadedAt, &ph.Width, &ph.Height); err != nil {
			return nil, err
		}
		out = append(out, ph)
	}
	return out, rows.Err()
}

// SearchMedia serves WebDAV SEARCH (the app's Media tab): active image/video records whose
// logical_path starts with prefix (including trailing "/") and taken_at falls in [from, to]
// (nil = unbounded), newest first.
func (p *Postgres) SearchMedia(ctx context.Context, prefix string, from, to *time.Time, limit int) ([]Photo, error) {
	if !p.enabled() {
		return nil, nil
	}
	const q = `
SELECT id, rel_path, original_name, size, sha256, taken_at, mime, is_trash, dup_of, COALESCE(logical_path,'') AS logical_path, uploaded_at, width, height
FROM photos
WHERE is_trash = false
  AND logical_path LIKE $1
  AND (mime LIKE 'image/%' OR mime LIKE 'video/%')
  AND ($2::timestamptz IS NULL OR taken_at >= $2::timestamptz)
  AND ($3::timestamptz IS NULL OR taken_at <= $3::timestamptz)
ORDER BY taken_at DESC, id DESC
LIMIT $4;
`
	rows, err := p.pool.Query(ctx, q, escapeLike(prefix)+"%", from, to, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []Photo
	for rows.Next() {
		var ph Photo
		if err := rows.Scan(&ph.ID, &ph.RelPath, &ph.OriginalName, &ph.Size, &ph.SHA256, &ph.TakenAt, &ph.MIME, &ph.IsTrash, &ph.DupOf, &ph.LogicalPath, &ph.UploadedAt, &ph.Width, &ph.Height); err != nil {
			return nil, err
		}
		out = append(out, ph)
	}
	return out, rows.Err()
}

// SetDimensionsIfUnknown stores dimensions for rel_path only when valid dimensions are not
// yet recorded (width <= 0). Used during thumbnail generation so exact header-measured
// dimensions are not overwritten; -1 marks an unthumbnailable file so background workers skip it.
func (p *Postgres) SetDimensionsIfUnknown(ctx context.Context, relPath string, width, height int) error {
	if !p.enabled() {
		return nil
	}
	_, err := p.pool.Exec(ctx,
		`UPDATE photos SET width = $2, height = $3 WHERE rel_path = $1 AND width <= 0;`,
		relPath, width, height)
	return err
}

// SetDimensions saves measured display dimensions for a photo (-1, -1 = unmeasurable).
func (p *Postgres) SetDimensions(ctx context.Context, id int64, width, height int) error {
	if !p.enabled() {
		return nil
	}
	_, err := p.pool.Exec(ctx, `UPDATE photos SET width = $2, height = $3 WHERE id = $1;`, id, width, height)
	return err
}

// CountByTrash counts records in trash (trash=true) or active photos (trash=false).
func (p *Postgres) CountByTrash(ctx context.Context, trash bool) (int64, error) {
	if !p.enabled() {
		return 0, nil
	}
	var n int64
	err := p.pool.QueryRow(ctx, `SELECT count(*) FROM photos WHERE is_trash = $1;`, trash).Scan(&n)
	return n, err
}

// Count returns the total number of indexed photos.
func (p *Postgres) Count(ctx context.Context) (int64, error) {
	if !p.enabled() {
		return 0, nil
	}
	var n int64
	err := p.pool.QueryRow(ctx, `SELECT count(*) FROM photos;`).Scan(&n)
	return n, err
}
