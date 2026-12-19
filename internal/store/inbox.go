package store

import (
	"context"
	"database/sql"
	"fmt"
	"time"
)

// InboxRow is one persisted, undecided event.
type InboxRow struct {
	ID         int64
	Key        string
	Kind       string
	Payload    []byte
	ReceivedAt time.Time
}

// Seen identifies a decided delivery: IDs and times, and for a post its text.
type Seen struct {
	Chat       string
	MsgID      string
	ServerTime time.Time
	// Sender is who wrote a post of its own, as the group addressed them (a
	// LID or a phone JID: the address a delete of the post must name), and
	// SenderAlt their other address when WhatsApp gave it: "" for anything
	// else (an edit, a membership change), so only posts are ever deleted by
	// them (PostsBy).
	Sender, SenderAlt string
	// Post is the post as the bot read it (the pipeline's JSON: display name,
	// fields, attachment description, never the attachment), kept as long as
	// the row, so a ban from the admin chat keeps and shows the posts it
	// deletes; "" for what is not a post. With EditOf set (an edit), Post
	// replaces the kept text of the post EditOf names, and this row keeps none;
	// only when the post's sender, by either address, is EditBy or EditByAlt
	// (who sent the edit: another member's poll vote or added option is
	// not their post).
	Post, EditOf, EditBy, EditByAlt string
}

// InboxPut stores an event unless the same delivery is already queued or was
// already decided. It reports false for such a duplicate.
func (s *Store) InboxPut(ctx context.Context, key, kind string, payload []byte) (bool, error) {
	var inserted bool
	err := s.Write(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `
INSERT INTO inbox (dedupe_key, kind, payload, received_at)
SELECT ?, ?, ?, ? WHERE NOT EXISTS (SELECT 1 FROM seen WHERE dedupe_key = ?)
ON CONFLICT (dedupe_key) DO NOTHING`, key, kind, payload, s.now().UnixMilli(), key)
		if err != nil {
			return fmt.Errorf("inbox insert: %w", err)
		}
		n, err := res.RowsAffected()
		inserted = n == 1
		return err
	})
	return inserted, err
}

// InboxOldest returns up to limit undecided rows, oldest first.
func (s *Store) InboxOldest(ctx context.Context, limit int) ([]InboxRow, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id, dedupe_key, kind, payload, received_at FROM inbox ORDER BY id LIMIT ?`, limit)
	if err != nil {
		return nil, fmt.Errorf("read inbox: %w", err)
	}
	defer rows.Close()
	var out []InboxRow
	for rows.Next() {
		var r InboxRow
		var at int64
		if err := rows.Scan(&r.ID, &r.Key, &r.Kind, &r.Payload, &at); err != nil {
			return nil, fmt.Errorf("read inbox: %w", err)
		}
		r.ReceivedAt = time.UnixMilli(at)
		out = append(out, r)
	}
	return out, rows.Err()
}

// InboxLen counts undecided rows.
func (s *Store) InboxLen(ctx context.Context) (int, error) {
	var n int
	err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM inbox`).Scan(&n)
	return n, err
}

// InboxLast is the ID of the newest undecided row (0 when none is).
func (s *Store) InboxLast(ctx context.Context) (int64, error) {
	var id int64
	err := s.db.QueryRowContext(ctx, `SELECT COALESCE(MAX(id), 0) FROM inbox`).Scan(&id)
	return id, err
}

// InboxUndecidedThrough reports whether any row up to and including id is
// still undecided.
func (s *Store) InboxUndecidedThrough(ctx context.Context, id int64) (bool, error) {
	var found bool
	err := s.db.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM inbox WHERE id <= ?)`, id).Scan(&found)
	return found, err
}

// Decide records a decision for row in one transaction: record writes the
// decision, the inbox row is deleted, and the delivery is marked seen so a
// redelivery is ignored. The member's text survives only in seen.post, for a
// ban's kept copy, until PurgeSeen drops the row.
func (s *Store) Decide(ctx context.Context, row InboxRow, seen Seen, record func(tx *sql.Tx) error) error {
	return s.Write(ctx, func(tx *sql.Tx) error {
		if err := record(tx); err != nil {
			return err
		}
		res, err := tx.ExecContext(ctx, `DELETE FROM inbox WHERE id = ?`, row.ID)
		if err != nil {
			return fmt.Errorf("inbox delete: %w", err)
		}
		if n, err := res.RowsAffected(); err != nil || n != 1 {
			return fmt.Errorf("inbox row %d was not deleted (affected %d): %v", row.ID, n, err)
		}
		post := seen.Post
		if seen.EditOf != "" {
			post = ""
		}
		_, err = tx.ExecContext(ctx, `
INSERT INTO seen (dedupe_key, chat, msg_id, server_time, decided_at, sender, sender_alt, post) VALUES (?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT (dedupe_key) DO NOTHING`, row.Key, seen.Chat, seen.MsgID, seen.ServerTime.UnixMilli(), s.now().UnixMilli(),
			seen.Sender, seen.SenderAlt, post)
		if err != nil {
			return fmt.Errorf("seen insert: %w", err)
		}
		if seen.EditOf != "" && seen.Post != "" {
			// Only a post of its own keeps text (its sender is set), so a
			// post `member forget` emptied stays empty; and only its sender's
			// edit replaces it.
			if _, err := tx.ExecContext(ctx, `UPDATE seen SET post = ?1 WHERE chat = ?2 AND msg_id = ?3 AND sender != ''
	AND ((?4 != '' AND ?4 IN (sender, sender_alt)) OR (?5 != '' AND ?5 IN (sender, sender_alt)))`,
				seen.Post, seen.Chat, seen.EditOf, seen.EditBy, seen.EditByAlt); err != nil {
				return fmt.Errorf("seen edit: %w", err)
			}
		}
		return nil
	})
}

// SeenTime returns the server time of an already-decided message, so an edit
// can be aged by its original.
func (s *Store) SeenTime(ctx context.Context, chat, msgID string) (time.Time, bool, error) {
	var at int64
	err := s.db.QueryRowContext(ctx, `SELECT server_time FROM seen WHERE chat = ? AND msg_id = ?`, chat, msgID).Scan(&at)
	if err == sql.ErrNoRows {
		return time.Time{}, false, nil
	}
	if err != nil {
		return time.Time{}, false, fmt.Errorf("read seen: %w", err)
	}
	return time.UnixMilli(at), true, nil
}

// Post is a post the bot decided, as its seen row keeps it.
type Post struct {
	Chat       string
	MsgID      string
	Sender     string
	SenderAlt  string
	ServerTime time.Time
	Kept       string // Seen.Post ("": none kept)
}

// PostsBy lists, inside q (a transaction), the posts written by any of
// senders (matched on either address the post's row keeps) in any of chats
// that no enforced delete is queued for, was sent for or was given up on
// (whichever address that delete's row names), oldest first. A delete
// WhatsApp refused (the executor gave up after maxAttempts errors, or
// WhatsApp said the bot is not an admin there) or one too old to send is
// never tried again; one the executor dropped before WhatsApp refused it (an
// unban got there first, the member was an admin then, the rules no longer
// match), even after an error or a rate limit, is planned again.
// Post.Sender is the address the group knew the author by. Rows with no
// sender (written before store migration 12, or not a post of their own) are
// never listed.
func PostsBy(ctx context.Context, q queryer, senders, chats []string) ([]Post, error) {
	rows, err := q.QueryContext(ctx, `SELECT s.chat, s.msg_id, s.sender, s.sender_alt, s.server_time, s.post FROM seen s
WHERE s.rowid IN (`+seenOf+`)
	AND s.chat IN (SELECT value FROM json_each(?2))
	AND s.msg_id != '' AND NOT EXISTS (SELECT 1 FROM ledger l WHERE l.action = 'revoke' AND l.chat = s.chat
		AND l.msg_id = s.msg_id AND l.mode = 'enforce' AND (l.status IN ('intended', 'requested')
			OR (l.status = 'failed' AND (instr(l.reason, ?3) = 1 OR instr(l.reason, ?4) = 1 OR instr(l.reason, ?5) = 1))))
ORDER BY s.server_time, s.chat, s.msg_id`, jsonList(nonEmpty(senders)), jsonList(chats), ReasonTooOld, ReasonNotAdmin,
		ReasonGaveUp)
	return scanPosts(rows, err)
}

// SeenBy lists every post of senders the seen table keeps (matched on either
// address), oldest first, for `member show`.
func (s *Store) SeenBy(ctx context.Context, senders []string) ([]Post, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT chat, msg_id, sender, sender_alt, server_time, post FROM seen
WHERE rowid IN (`+seenOf+`)
ORDER BY server_time, chat, msg_id`, jsonList(nonEmpty(senders)))
	return scanPosts(rows, err)
}

// seenOf selects the seen rows of posts written by any of the JSON list ?1,
// matched on either address the row keeps: two lookups, so the one by sender
// uses its index (one OR would read the whole table for both); the one by
// sender_alt reads the table, which holds only seenRetention's posts.
const seenOf = `SELECT rowid FROM seen WHERE sender IN (SELECT value FROM json_each(?1)) AND sender != ''
	UNION SELECT rowid FROM seen WHERE sender_alt IN (SELECT value FROM json_each(?1)) AND sender != ''`

// scanPosts reads the rows of a seen query that selects chat, msg_id, sender,
// sender_alt, server_time and post.
func scanPosts(rows *sql.Rows, err error) ([]Post, error) {
	if err != nil {
		return nil, fmt.Errorf("read seen: %w", err)
	}
	defer rows.Close()
	var out []Post
	for rows.Next() {
		var p Post
		var at int64
		if err := rows.Scan(&p.Chat, &p.MsgID, &p.Sender, &p.SenderAlt, &at, &p.Kept); err != nil {
			return nil, fmt.Errorf("read seen: %w", err)
		}
		p.ServerTime = time.UnixMilli(at)
		out = append(out, p)
	}
	return out, rows.Err()
}

// PurgeSeen drops dedupe records decided before cutoff.
func (s *Store) PurgeSeen(ctx context.Context, cutoff time.Time) (int64, error) {
	var n int64
	err := s.Write(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `DELETE FROM seen WHERE decided_at < ?`, cutoff.UnixMilli())
		if err != nil {
			return err
		}
		n, err = res.RowsAffected()
		return err
	})
	return n, err
}
