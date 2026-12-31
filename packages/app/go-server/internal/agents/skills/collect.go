package skills

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"strings"
	"time"

	"github.com/google/uuid"
	"nocobase.local/server/internal/agents/host"
	"nocobase.local/server/internal/database"
)

// CollectGarbage removes unreferenced uploads and files after grace. The
// shipped offer's files are retained even while it is waiting for approval.
func CollectGarbage(ctx context.Context, h *host.Host, grace time.Duration) (int, error) {
	s := service{h: h}
	return mutate(ctx, s, func(tx *sql.Tx) (int, error) {
		named := map[string]bool{}
		manifests, err := tx.QueryContext(ctx, `SELECT "manifest" FROM "ag_skill_versions" UNION ALL SELECT "latest_manifest" FROM "ag_shipped_skills" WHERE "latest_manifest" IS NOT NULL`)
		if err != nil {
			return 0, err
		}
		for manifests.Next() {
			var raw []byte
			if err = manifests.Scan(&raw); err != nil {
				manifests.Close()
				return 0, err
			}
			entries, err := decodeManifest(raw)
			if err != nil {
				manifests.Close()
				return 0, err
			}
			for _, entry := range entries {
				named[entry.BlobHash] = true
			}
		}
		if err = errors.Join(manifests.Err(), manifests.Close()); err != nil {
			return 0, err
		}
		cutoff := time.Now().UTC().Add(-grace)
		rows, err := tx.QueryContext(ctx, `SELECT "hash" FROM "ag_skill_blobs" WHERE "last_used_at"<?`, database.UTCDateTime(cutoff.Format(timeLayout)))
		if err != nil {
			return 0, err
		}
		var remove []string
		for rows.Next() {
			var hash string
			if err = rows.Scan(&hash); err != nil {
				rows.Close()
				return 0, err
			}
			if !named[hash] && blobHash.MatchString(hash) {
				remove = append(remove, hash)
			}
		}
		if err = errors.Join(rows.Err(), rows.Close()); err != nil {
			return 0, err
		}
		root, err := os.OpenRoot(s.blobDirectory())
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return 0, err
		}
		if root != nil {
			defer root.Close()
		}
		for _, hash := range remove {
			if root != nil {
				if err = root.Remove(hash); err != nil && !errors.Is(err, os.ErrNotExist) {
					return 0, err
				}
			}
			if _, err = tx.ExecContext(ctx, `DELETE FROM "ag_skill_blobs" WHERE "hash"=?`, hash); err != nil {
				return 0, err
			}
		}
		if root != nil {
			// A process can stop between the atomic write and committing the metadata.
			// Sweep those files too, without treating arbitrary directory entries as blobs.
			dir, err := root.Open(".")
			if err != nil {
				return 0, err
			}
			files, err := dir.ReadDir(-1)
			if err = errors.Join(err, dir.Close()); err != nil {
				return 0, err
			}
			for _, file := range files {
				name := file.Name()
				stem, isTemporary := strings.CutSuffix(name, ".tmp")
				isTemporary = isTemporary && len(stem) == 36 && uuid.Validate(stem) == nil
				if file.IsDir() || (!blobHash.MatchString(name) && !isTemporary) || named[name] {
					continue
				}
				stat, err := file.Info()
				if err != nil {
					return 0, err
				}
				if !stat.ModTime().Before(cutoff) {
					continue
				}
				var exists bool
				if !isTemporary {
					if err = tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM "ag_skill_blobs" WHERE "hash"=?`, name).Scan(&exists); err != nil {
						return 0, err
					}
				}
				if !exists {
					if err = root.Remove(name); err != nil && !errors.Is(err, os.ErrNotExist) {
						return 0, err
					}
				}
			}
		}
		return len(remove), nil
	})
}
