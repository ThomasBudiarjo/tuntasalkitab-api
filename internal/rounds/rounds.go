// Package rounds is shared verbatim by the website and Android API.
package rounds

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"
)

var (
	ErrInvalid  = errors.New("invalid round")
	ErrConflict = errors.New("round changed or unavailable")
	Jakarta     = time.FixedZone("WIB", 7*60*60)
)

type Day struct {
	Day         int    `json:"day"`
	CompletedAt string `json:"completedAt"`
}
type Archive struct {
	ID         int64  `json:"id"`
	Name       string `json:"name"`
	ArchivedAt int64  `json:"archivedAt"`
	Days       []Day  `json:"days"`
}
type History struct {
	Version   int64     `json:"version"`
	Name      string    `json:"name"`
	Completed int       `json:"completed"`
	Finished  int       `json:"finished"`
	Archives  []Archive `json:"archives"`
}

// Web checks use Go timestamps (including older monotonic suffixes); API checks use UTC SQL timestamps.
func CompletionTime(raw string) time.Time {
	raw, _, _ = strings.Cut(raw, " m=")
	for _, layout := range []string{time.RFC3339Nano, "2006-01-02 15:04:05 -0700 MST", "2006-01-02 15:04:05"} {
		if t, err := time.Parse(layout, raw); err == nil {
			return t.In(Jakarta)
		}
	}
	return time.Time{}
}

func Load(ctx context.Context, db *sql.DB, uid int64) (History, error) {
	h := History{Archives: []Archive{}}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return h, err
	}
	defer tx.Rollback()
	var first string
	err = tx.QueryRowContext(ctx, `SELECT COALESCE(r.version,0),COALESCE(r.name,''),count(p.id),COALESCE(min(CAST(p.completed_at AS TEXT)),'')
 FROM users u LEFT JOIN reading_rounds r ON r.user_id=u.id
 LEFT JOIN reading_progress p ON p.user_id=u.id AND p.completed=1 WHERE u.id=? GROUP BY u.id`, uid).Scan(&h.Version, &h.Name, &h.Completed, &first)
	if err != nil {
		return h, err
	}
	if h.Name == "" {
		started := CompletionTime(first)
		if started.IsZero() {
			started = time.Now().In(Jakarta)
		}
		h.Name = started.Format("Bacaan 2006")
	}
	if h.Completed == 365 {
		h.Finished++
	}
	rows, err := tx.QueryContext(ctx, `SELECT a.id,a.name,a.archived_at,d.day_of_year,COALESCE(CAST(d.completed_at AS TEXT),'')
 FROM reading_archives a JOIN archived_days d ON d.archive_id=a.id
 WHERE a.user_id=? ORDER BY a.id DESC,d.day_of_year`, uid)
	if err != nil {
		return h, err
	}
	defer rows.Close()
	for rows.Next() {
		var a Archive
		var d Day
		if err := rows.Scan(&a.ID, &a.Name, &a.ArchivedAt, &d.Day, &d.CompletedAt); err != nil {
			return h, err
		}
		if len(h.Archives) == 0 || h.Archives[len(h.Archives)-1].ID != a.ID {
			h.Archives = append(h.Archives, a)
		}
		current := &h.Archives[len(h.Archives)-1]
		current.Days = append(current.Days, d)
		if len(current.Days) == 365 {
			h.Finished++
		}
	}
	return h, rows.Err()
}

// Switch moves the selected archive back into progress, never cloning it.
// Retain explicit unchecked rows so older clients can clear their local checks.
func Switch(ctx context.Context, db *sql.DB, uid, version int64, name string, restoreID int64) error {
	name = strings.TrimSpace(name)
	if name == "" || utf8.RuneCountInString(name) > 80 || version < 0 || restoreID < 0 {
		return ErrInvalid
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var current, started int64
	err = tx.QueryRowContext(ctx, `SELECT COALESCE(r.version,0),COALESCE(r.started_at,0) FROM users u LEFT JOIN reading_rounds r ON r.user_id=u.id WHERE u.id=?`, uid).Scan(&current, &started)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrConflict
	}
	if err != nil {
		return err
	}
	if current != version {
		return ErrConflict
	}
	now := time.Now().In(Jakarta)
	next := fmt.Sprintf("Bacaan %d", now.Year())
	stamp := max(now.UnixMilli(), current+1)
	nextStart := stamp
	if restoreID != 0 {
		err = tx.QueryRowContext(ctx, `SELECT name,started_at FROM reading_archives WHERE user_id=? AND id=?`, uid, restoreID).Scan(&next, &nextStart)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrConflict
		}
		if err != nil {
			return err
		}
	}
	var id int64
	err = tx.QueryRowContext(ctx, `INSERT INTO reading_archives(user_id,name,archived_at,started_at)
 SELECT ?,?,?,? WHERE EXISTS(SELECT 1 FROM reading_progress WHERE user_id=? AND completed=1) RETURNING id`, uid, name, stamp, started, uid).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		if restoreID == 0 {
			return ErrConflict
		}
	} else if err != nil {
		return err
	} else {
		if _, err = tx.ExecContext(ctx, `INSERT INTO archived_days SELECT ?,day_of_year,completed_at FROM reading_progress WHERE user_id=? AND completed=1`, id, uid); err != nil {
			return err
		}
	}
	if _, err = tx.ExecContext(ctx, `UPDATE reading_progress SET completed=0,completed_at=NULL WHERE user_id=?`, uid); err != nil {
		return err
	}
	if restoreID != 0 {
		if _, err = tx.ExecContext(ctx, `INSERT INTO reading_progress(user_id,day_of_year,completed,completed_at)
 SELECT ?,day_of_year,1,completed_at FROM archived_days WHERE archive_id=?
 ON CONFLICT(user_id,day_of_year) DO UPDATE SET completed=1,completed_at=excluded.completed_at`, uid, restoreID); err != nil {
			return err
		}
		if _, err = tx.ExecContext(ctx, `DELETE FROM archived_days WHERE archive_id=?`, restoreID); err != nil {
			return err
		}
		if _, err = tx.ExecContext(ctx, `DELETE FROM reading_archives WHERE id=? AND user_id=?`, restoreID, uid); err != nil {
			return err
		}
	}
	if _, err = tx.ExecContext(ctx, `INSERT INTO reading_rounds(user_id,name,version,started_at) VALUES(?,?,?,?) ON CONFLICT(user_id) DO UPDATE SET name=excluded.name,version=excluded.version,started_at=excluded.started_at`, uid, next, stamp, nextStart); err != nil {
		return err
	}
	return tx.Commit()
}
