package transfer

import (
	"context"
	"encoding/hex"
	"errors"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/rmx-lt/rmx-server-app/internal/api"
	"github.com/rmx-lt/rmx-server-app/internal/chunk"
	"github.com/rmx-lt/rmx-server-app/internal/db"
)

// All SQL of the transfer domain, which owns the tables paths and firmware_images. Each function
// runs on q: the pool, or a transaction from db.InTx.

// StorePath stores the path file doc under path id id (replacing an earlier
// one). The bytes are kept as they are: they are what the mower downloads, so
// the size and the SHA-256 the server puts in path_start stay true.
// Until jobs exist this is the only way a path gets into the table.
func StorePath(ctx context.Context, q db.DBTX, id string, doc []byte) error {
	if int64(len(doc)) > MaxPathBytes {
		return ErrTooLarge
	}
	_, err := q.Exec(ctx,
		`INSERT INTO paths (id, doc) VALUES ($1, $2)
		 ON CONFLICT (id) DO UPDATE SET doc = EXCLUDED.doc, created_at = now()`, id, doc)
	return err
}

// getPath returns the stored file of path id; its hash is the one the table computed.
func getPath(ctx context.Context, q db.DBTX, id string) ([]byte, [32]byte, error) {
	var doc, sum []byte
	err := q.QueryRow(ctx, `SELECT doc, sha256 FROM paths WHERE id = $1`, id).Scan(&doc, &sum)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, [32]byte{}, ErrNotFound
	}
	var out [32]byte
	copy(out[:], sum)
	return doc, out, err
}

// ---- Firmware versions ----------------------------------------------------------

var errVersionExists = errors.New("version exists")

// firmwareChunk reads chunk index of a version, without the rest of the image.
func firmwareChunk(ctx context.Context, q db.DBTX, version string, index uint32) (Meta, []byte, error) {
	meta := Meta{Name: version + ".bin"}
	var sum, data []byte
	// An index past the end can be past an int4 too: LEAST keeps the offset in range.
	err := q.QueryRow(ctx,
		`SELECT size, sha256, substring(image FROM LEAST($2::bigint, size)::int + 1 FOR $3) FROM firmware_images WHERE version = $1`,
		version, int64(index)*chunk.Bytes, chunk.Bytes).Scan(&meta.Size, &sum, &data)
	if errors.Is(err, pgx.ErrNoRows) {
		return Meta{}, nil, ErrNotFound
	}
	if err != nil {
		return Meta{}, nil, err
	}
	copy(meta.Sum[:], sum)
	meta.Chunks = chunk.Count(meta.Size)
	if index >= meta.Chunks {
		return meta, nil, ErrBadIndex
	}
	return meta, data, nil
}

func listFirmware(ctx context.Context, q db.DBTX) ([]api.FirmwareVersion, error) {
	rows, err := q.Query(ctx,
		`SELECT version, size, sha256, notes, uploaded_at, uploaded_by FROM firmware_images ORDER BY uploaded_at DESC, version`)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (v api.FirmwareVersion, err error) {
		var sum []byte
		err = row.Scan(&v.Version, &v.Size, &sum, &v.Notes, &v.UploadedAt, &v.UploadedBy)
		v.SHA256 = hex.EncodeToString(sum)
		return v, err
	})
}

// insertFirmware stores a version and sets its time. It returns errVersionExists for a known one.
func insertFirmware(ctx context.Context, q db.DBTX, v *api.FirmwareVersion, image []byte, sum [32]byte) error {
	err := q.QueryRow(ctx,
		`INSERT INTO firmware_images (version, size, sha256, image, notes, uploaded_by)
		 VALUES ($1, $2, $3, $4, $5, $6) RETURNING uploaded_at`,
		v.Version, v.Size, sum[:], image, v.Notes, v.UploadedBy).Scan(&v.UploadedAt)
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == "23505" {
		return errVersionExists
	}
	return err
}

// pruneFirmware deletes every version that is neither one of the keep newest of
// its kind (builds of a developer, "dev-…", or releases) nor in used.
func pruneFirmware(ctx context.Context, q db.DBTX, keep int, used []string) error {
	_, err := q.Exec(ctx,
		`DELETE FROM firmware_images
		 WHERE version NOT IN (
		       SELECT version FROM (
		           SELECT version, row_number() OVER (PARTITION BY version LIKE 'dev-%' ORDER BY uploaded_at DESC, version) AS n FROM firmware_images
		       ) x WHERE n <= $1)
		   AND version <> ALL(COALESCE($2::text[], '{}'))`, keep, used)
	return err
}

// firmwareSize is the size of a version, or ErrNotFound.
func firmwareSize(ctx context.Context, q db.DBTX, version string) (size int64, err error) {
	err = q.QueryRow(ctx, `SELECT size FROM firmware_images WHERE version = $1`, version).Scan(&size)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, ErrNotFound
	}
	return size, err
}

func deleteFirmware(ctx context.Context, q db.DBTX, version string) (bool, error) {
	tag, err := q.Exec(ctx, `DELETE FROM firmware_images WHERE version = $1`, version)
	return tag.RowsAffected() > 0, err
}
