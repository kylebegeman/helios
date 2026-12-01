package state

import (
	"context"
	"crypto/sha256"
	"time"
)

// GitHook is one app's webhook: pushes to Branch of Repo deploy the app.
type GitHook struct {
	App          string    `json:"app"`
	Repo         string    `json:"repo"`
	Branch       string    `json:"branch"`
	Registration string    `json:"registration,omitempty"`
	CreatedAt    time.Time `json:"created_at"`
	LastCommit   string    `json:"last_commit,omitempty"`
	LastResult   string    `json:"last_result,omitempty"`
	LastAt       time.Time `json:"last_at,omitempty"`
}

func (s *Store) migrateGitHooks(ctx context.Context, q migrationDB) error {
	_, err := q.ExecContext(ctx, `
CREATE TABLE IF NOT EXISTS git_hooks (
  app         TEXT PRIMARY KEY,
  repo        TEXT NOT NULL,
  branch      TEXT NOT NULL,
  created_at  INTEGER NOT NULL,
  last_commit TEXT NOT NULL DEFAULT '',
  last_result TEXT NOT NULL DEFAULT '',
  last_at     INTEGER NOT NULL DEFAULT 0
);`)
	return err
}

// The registration is the fingerprint of a fresh, high-entropy webhook key.
// Older writers can update git_hooks. Invalidate the previous enrollment and
// its claims even if that writer reused the same repo, branch and timestamp.
const webhookReplaySchema = `
CREATE TABLE IF NOT EXISTS git_hook_registrations (
  app TEXT PRIMARY KEY REFERENCES git_hooks(app) ON DELETE CASCADE,
  id TEXT NOT NULL UNIQUE
);
-- An enrollment without its receipt table has unknown history. Pause it
-- before creating the table, just as for an enrollment from an older build.
DELETE FROM git_hook_registrations
WHERE NOT EXISTS (SELECT 1 FROM sqlite_schema WHERE type='table' AND name='git_hook_deliveries');
CREATE TABLE IF NOT EXISTS git_hook_deliveries (
  registration TEXT NOT NULL REFERENCES git_hook_registrations(id) ON DELETE CASCADE,
  digest BLOB NOT NULL,
  PRIMARY KEY (registration, digest)
) WITHOUT ROWID;
CREATE TRIGGER IF NOT EXISTS git_hook_replaced
AFTER UPDATE OF repo, branch, created_at ON git_hooks
BEGIN
  DELETE FROM git_hook_registrations WHERE app = OLD.app;
END;`

// Writable schema-v1 journals gain the replay tables together. The usual
// open needs only a read, including when another receiver is claiming work.
func (s *Store) ensureWebhookReplay(ctx context.Context) error {
	var complete bool
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) = 3 FROM sqlite_schema WHERE
		(type='table' AND name IN ('git_hook_registrations','git_hook_deliveries'))
		OR (type='trigger' AND name='git_hook_replaced')`).Scan(&complete); err != nil || complete {
		return err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, webhookReplaySchema); err != nil {
		return err
	}
	return tx.Commit()
}

// SaveGitHook records an app's webhook, replacing an earlier one.
func (s *Store) SaveGitHook(ctx context.Context, h GitHook) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	// A retry with the same registration must not fire the replacement trigger
	// and erase its claims. The unique registration insert below rejects reuse.
	_, err = tx.ExecContext(ctx, `INSERT INTO git_hooks (app, repo, branch, created_at) VALUES (?, ?, ?, ?)
		ON CONFLICT(app) DO UPDATE SET repo = excluded.repo, branch = excluded.branch, created_at = excluded.created_at, last_commit = '', last_result = '', last_at = 0
		WHERE NOT EXISTS (SELECT 1 FROM git_hook_registrations WHERE id = ?)`,
		h.App, h.Repo, h.Branch, unix(h.CreatedAt), h.Registration)
	if err != nil {
		return err
	}
	if h.Registration != "" {
		if _, err := tx.ExecContext(ctx, `INSERT INTO git_hook_registrations (app,id) VALUES (?,?)`, h.App, h.Registration); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// ClaimGitHookDelivery consumes a verified body once for the life of this
// registration. The foreign key rejects a registration replaced during HTTP
// verification. The unique key arbitrates even independent receivers.
func (s *Store) ClaimGitHookDelivery(ctx context.Context, registration string, digest [sha256.Size]byte) (bool, error) {
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return false, err
	}
	defer conn.Close()
	// The journal normally syncs on checkpoint. Sync this WAL commit before
	// returning permission to deploy, including across an abrupt host restart.
	if _, err := conn.ExecContext(ctx, "PRAGMA synchronous=FULL"); err != nil {
		return false, err
	}
	defer conn.ExecContext(context.WithoutCancel(ctx), "PRAGMA synchronous=NORMAL")
	res, err := conn.ExecContext(ctx, `INSERT INTO git_hook_deliveries (registration,digest) VALUES (?,?)
		ON CONFLICT(registration,digest) DO NOTHING`, registration, digest[:])
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

// GitHookDeliveryClaimed checks a full queue for an earlier claim without
// consuming a new delivery.
func (s *Store) GitHookDeliveryClaimed(ctx context.Context, registration string, digest [sha256.Size]byte) (bool, error) {
	var exists bool
	err := s.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM git_hook_deliveries WHERE registration=? AND digest=?)`, registration, digest[:]).Scan(&exists)
	return exists, err
}

// RecordGitHook notes what the last delivery did.
func (s *Store) RecordGitHook(ctx context.Context, hook GitHook, commit, result string, at time.Time) error {
	_, err := s.db.ExecContext(ctx, `UPDATE git_hooks SET last_commit = ?, last_result = ?, last_at = ? WHERE app = ? AND repo = ? AND branch = ? AND created_at = ?
		AND EXISTS (SELECT 1 FROM git_hook_registrations WHERE app = ? AND id = ?)`, commit, result, unix(at), hook.App, hook.Repo, hook.Branch, unix(hook.CreatedAt), hook.App, hook.Registration)
	return err
}

// RemoveGitHook forgets an app's webhook. ErrNotFound when it had none.
func (s *Store) RemoveGitHook(ctx context.Context, app string) error {
	res, err := s.db.ExecContext(ctx, `DELETE FROM git_hooks WHERE app = ?`, app)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// GitHooks lists every webhook.
func (s *Store) GitHooks(ctx context.Context) ([]GitHook, error) {
	query := `SELECT h.app, repo, branch, created_at, last_commit, last_result, last_at, COALESCE(r.id,'')
		FROM git_hooks h LEFT JOIN git_hook_registrations r ON r.app=h.app ORDER BY h.app`
	if s.readOnly {
		// Historical snapshots stay read-only and have no registration table.
		var registered bool
		if err := s.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM sqlite_schema WHERE type='table' AND name='git_hook_registrations')`).Scan(&registered); err != nil {
			return nil, err
		}
		if !registered {
			query = `SELECT app, repo, branch, created_at, last_commit, last_result, last_at, '' FROM git_hooks ORDER BY app`
		}
	}
	rows, err := s.db.QueryContext(ctx, query)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []GitHook
	for rows.Next() {
		var h GitHook
		var created, last int64
		if err := rows.Scan(&h.App, &h.Repo, &h.Branch, &created, &h.LastCommit, &h.LastResult, &last, &h.Registration); err != nil {
			return nil, err
		}
		h.CreatedAt, h.LastAt = fromUnix(created), fromUnix(last)
		out = append(out, h)
	}
	return out, rows.Err()
}

// GitHookFor returns an app's webhook, or nil.
func (s *Store) GitHookFor(ctx context.Context, app string) (*GitHook, error) {
	hooks, err := s.GitHooks(ctx)
	if err != nil {
		return nil, err
	}
	for _, h := range hooks {
		if h.App == app {
			return &h, nil
		}
	}
	return nil, nil
}
