package store

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/hoiung/groupwarden/internal/alert"
)

func openTemp(t *testing.T, opts Options) (*Store, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "groupwarden.db")
	s, err := Open(context.Background(), path, opts)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s, path
}

func TestMigrationsFromEmpty(t *testing.T) {
	ctx := context.Background()
	s, path := openTemp(t, Options{})

	var version int
	if err := s.db.QueryRowContext(ctx, `SELECT version FROM schema_version`).Scan(&version); err != nil {
		t.Fatal(err)
	}
	if version != len(migrations) {
		t.Fatalf("schema version %d, want %d", version, len(migrations))
	}
	rows, err := s.db.QueryContext(ctx, `SELECT name FROM sqlite_master WHERE type = 'table' AND name NOT LIKE 'sqlite_%' ORDER BY name`)
	if err != nil {
		t.Fatal(err)
	}
	var tables []string
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			t.Fatal(err)
		}
		tables = append(tables, n)
	}
	_ = rows.Close()
	want := []string{"bans", "counters", "coverage", "enabled", "evidence", "inbox", "ledger", "outbox", "pause", "report_edits", "report_ledger",
		"reports", "schema_version", "seen", "status", "tg_messages", "tg_presses"}
	sort.Strings(want)
	if strings.Join(tables, ",") != strings.Join(want, ",") {
		t.Fatalf("tables = %v, want %v", tables, want)
	}
	var mode string
	if err := s.db.QueryRowContext(ctx, `PRAGMA journal_mode`).Scan(&mode); err != nil || mode != "wal" {
		t.Fatalf("journal_mode = %q (%v), want wal", mode, err)
	}

	// Re-opening applies nothing twice.
	_ = s.Close()
	s2, err := Open(ctx, path, Options{})
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	// A database from a newer binary is refused, never downgraded.
	if _, err := s2.db.ExecContext(ctx, `UPDATE schema_version SET version = ?`, len(migrations)+1); err != nil {
		t.Fatal(err)
	}
	_ = s2.Close()
	if _, err := Open(ctx, path, Options{}); err == nil || !strings.Contains(err.Error(), "schema version") {
		t.Fatalf("newer schema: err = %v, want refusal", err)
	}
}

// TestMigrate12To13: a database at schema version 12 (the release before the
// other-address indexes) opened by this binary reads version 13, has every
// index migration 13 adds and keeps its rows.
func TestMigrate12To13(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "groupwarden.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range append(append([]string{`CREATE TABLE schema_version (version INTEGER NOT NULL)`}, migrations[:12]...),
		`INSERT INTO schema_version (version) VALUES (12)`,
		`INSERT INTO seen (dedupe_key, chat, msg_id, server_time, decided_at, sender, sender_alt)
VALUES ('msg|P1', '99999000000111@g.us', 'P1', 1, 1, '99999000000444@lid', '')`) {
		if _, err := db.ExecContext(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	s, err := Open(ctx, path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	var version, posts int
	if err := s.db.QueryRowContext(ctx, `SELECT version FROM schema_version`).Scan(&version); err != nil ||
		version != len(migrations) {
		t.Fatalf("schema version %d (%v), want %d", version, err, len(migrations))
	}
	for _, index := range []string{"seen_sender_alt", "evidence_sender", "evidence_sender_alt", "ledger_address", "bans_ledger"} {
		var n int
		if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM sqlite_master WHERE type = 'index' AND name = ?`, index).
			Scan(&n); err != nil || n != 1 {
			t.Errorf("index %s: %d (%v), want it created", index, n, err)
		}
	}
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM seen`).Scan(&posts); err != nil || posts != 1 {
		t.Fatalf("%d posts (%v), want the one written at version 12 kept", posts, err)
	}
}

// TestMigrate13To14: a version-13 database opened by this binary gains the
// seen rows' kept post, ” on the rows written before, which stay.
func TestMigrate13To14(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "groupwarden.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range append(append([]string{`CREATE TABLE schema_version (version INTEGER NOT NULL)`}, migrations[:13]...),
		`INSERT INTO schema_version (version) VALUES (13)`,
		`INSERT INTO seen (dedupe_key, chat, msg_id, server_time, decided_at, sender, sender_alt)
VALUES ('msg|P1', '99999000000111@g.us', 'P1', 1, 1, '99999000000444@lid', '')`) {
		if _, err := db.ExecContext(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	s, err := Open(ctx, path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	var version int
	if err := s.db.QueryRowContext(ctx, `SELECT version FROM schema_version`).Scan(&version); err != nil || version != 14 {
		t.Fatalf("schema version %d (%v), want 14", version, err)
	}
	got, err := s.SeenBy(ctx, []string{"99999000000444@lid"})
	if err != nil || len(got) != 1 || got[0].MsgID != "P1" || got[0].Kept != "" {
		t.Fatalf("posts %+v (%v), want the one written at version 13, with no post kept", got, err)
	}
}

// TestConcurrentOpenMigratesOnce: processes opening the same new database at
// once (healthcheck beside a starting run) all succeed and the schema is
// applied exactly once.
func TestConcurrentOpenMigratesOnce(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "groupwarden.db")
	const openers = 8
	start := make(chan struct{})
	errs := make(chan error, openers)
	stores := make(chan *Store, openers)
	for i := 0; i < openers; i++ {
		go func() {
			<-start
			s, err := Open(ctx, path, Options{})
			errs <- err
			stores <- s
		}()
	}
	close(start)
	for i := 0; i < openers; i++ {
		if err := <-errs; err != nil {
			t.Errorf("concurrent open: %v", err)
		}
		if s := <-stores; s != nil {
			t.Cleanup(func() { _ = s.Close() })
		}
	}
	if t.Failed() {
		return
	}
	s, err := Open(ctx, path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	var rows, version int
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*), MAX(version) FROM schema_version`).Scan(&rows, &version); err != nil {
		t.Fatal(err)
	}
	if rows != 1 || version != len(migrations) {
		t.Fatalf("schema_version rows=%d version=%d, want 1 row at %d", rows, version, len(migrations))
	}
}

const mountTable = `22 1 8:48 / / rw,relatime - ext4 /dev/sdd rw,discard
626 22 0:88 / /mnt/c rw,noatime - 9p C:\134 rw,aname=drvfs;path=C:\;uid=1000
627 22 0:89 / /mnt/d rw,noatime - drvfs D:\134 rw
628 22 0:90 / /mnt/e rw,noatime - virtiofs drvfs rw,aname=drvfs;path=E:\
629 22 8:64 / /mnt/backup rw,relatime - ext4 /dev/sde rw
630 22 0:91 / /mnt/c\040drive rw,relatime - ext4 /dev/sdf rw
`

func TestRefusesWindowsFilesystem(t *testing.T) {
	refused := []string{"/mnt/c/groupwarden/data", "/mnt/c", "/mnt/d/x", "/mnt/e/data"}
	for _, p := range refused {
		err := checkFS(p, strings.NewReader(mountTable))
		if err == nil || !strings.Contains(err.Error(), "Windows-mounted") {
			t.Errorf("%s: err = %v, want refusal", p, err)
		}
	}
	// The verdict comes from the mount's type, not the path: a Linux disk
	// mounted under /mnt (even one whose name starts like a drive) is fine.
	allowed := []string{"/var/lib/groupwarden", "/mnt/backup/groupwarden", "/mnt/c drive/data", "/mnt/cx"}
	for _, p := range allowed {
		if err := checkFS(p, strings.NewReader(mountTable)); err != nil {
			t.Errorf("%s: %v, want allowed", p, err)
		}
	}
	// The real table on this machine accepts the test's temp dir.
	if err := CheckLinuxFS(t.TempDir()); err != nil {
		t.Errorf("temp dir refused: %v", err)
	}
}

func TestWriteFailurePausesActions(t *testing.T) {
	ctx := context.Background()
	var calls atomic.Int32
	s, _ := openTemp(t, Options{OnWriteFailure: func(error) { calls.Add(1) }})

	if paused, why := s.PausedFor(ctx, ScopeAll); paused {
		t.Fatalf("fresh store paused: %s", why)
	}
	// Make every write fail the way a full or read-only disk does.
	if _, err := s.db.ExecContext(ctx, `PRAGMA query_only = 1`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.InboxPut(ctx, "msg|x|1", "message", []byte("{}")); err == nil {
		t.Fatal("write on a read-only database succeeded")
	}
	if _, err := s.InboxPut(ctx, "msg|x|2", "message", []byte("{}")); err == nil {
		t.Fatal("second write succeeded")
	}
	if n := calls.Load(); n != 1 {
		t.Fatalf("OnWriteFailure called %d times, want once", n)
	}
	for _, scope := range []Scope{ScopeAll, ScopeRemoveBan} {
		paused, why := s.PausedFor(ctx, scope)
		if !paused || !strings.HasPrefix(why, SourceStorage+":") {
			t.Fatalf("scope %s after write failure: paused=%v why=%q, want storage pause", scope, paused, why)
		}
	}
	// A non-storage error (a bad statement) does not pause anything.
	s.ClearStorageFailure()
	if _, err := s.db.ExecContext(ctx, `PRAGMA query_only = 0`); err != nil {
		t.Fatal(err)
	}
	_ = s.Write(ctx, func(tx *sql.Tx) error { _, err := tx.ExecContext(ctx, `SELECT nope FROM nowhere`); return err })
	if paused, why := s.PausedFor(ctx, ScopeAll); paused {
		t.Fatalf("logic error paused the store: %s", why)
	}
}

// TestStatusTimeRoundTrip: a time written with StatusTime reads back to the
// millisecond through the store; an absent, unreadable or zero value reads as
// the zero time.
func TestStatusTimeRoundTrip(t *testing.T) {
	ctx := context.Background()
	s, _ := openTemp(t, Options{})
	at := time.Date(2026, 10, 7, 9, 30, 15, 123_456_789, time.UTC)
	if err := s.SetStatus(ctx, map[string]string{StatusLastEvent: StatusTime(at), StatusSyncLastRun: "soon",
		StatusBackupLastRun: "0"}); err != nil {
		t.Fatal(err)
	}
	st, err := s.Status(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := st[StatusLastEvent].Time(), at.Truncate(time.Millisecond); !got.Equal(want) {
		t.Fatalf("read back %v, want %v", got, want)
	}
	for _, key := range []string{StatusSyncLastRun, StatusBackupLastRun, StatusBreakerReset} {
		if got := st[key].Time(); !got.IsZero() {
			t.Fatalf("%s (%q) read as %v, want the zero time", key, st[key].Value, got)
		}
	}
}

// TestPriorityKindStoredPriority: a report of an alert kind in the priority
// set (AC 4.1) is stored as priority even when its writer did not say so; a
// routine kind stays routine, and a writer's own priority is kept.
func TestPriorityKindStoredPriority(t *testing.T) {
	ctx := context.Background()
	s, _ := openTemp(t, Options{})
	cases := []struct {
		r    Report
		want bool
	}{
		{Report{Kind: string(alert.CoverageLost), Text: "lost"}, true},
		{Report{Kind: string(alert.SyncFailed), Text: "sync"}, true},
		{Report{Kind: string(alert.Coverage), Text: "found"}, false},
		{Report{Kind: "admin_spared", Priority: true, Text: "spared"}, true},
	}
	for _, c := range cases {
		id, err := s.AddReport(ctx, c.r, nil)
		if err != nil {
			t.Fatal(err)
		}
		got, ok, err := s.Report(ctx, id)
		if err != nil || !ok {
			t.Fatalf("read report %d: ok=%v err=%v", id, ok, err)
		}
		if got.Priority != c.want {
			t.Fatalf("%s report stored with priority %v, want %v", c.r.Kind, got.Priority, c.want)
		}
	}
}

func TestPauseScopes(t *testing.T) {
	ctx := context.Background()
	s, _ := openTemp(t, Options{})
	if err := s.SetPause(ctx, Pause{Source: SourceExtraCompanion, Scope: ScopeRemoveBan, Reason: "1 other linked device", Since: time.Now()}); err != nil {
		t.Fatal(err)
	}
	if paused, _ := s.PausedFor(ctx, ScopeAll); paused {
		t.Fatal("a remove/ban pause stopped deletes")
	}
	if paused, _ := s.PausedFor(ctx, ScopeRemoveBan); !paused {
		t.Fatal("a remove/ban pause did not stop removals")
	}
	if err := s.ClearPause(ctx, SourceExtraCompanion); err != nil {
		t.Fatal(err)
	}
	if paused, why := s.PausedFor(ctx, ScopeRemoveBan); paused {
		t.Fatalf("still paused after clear: %s", why)
	}
	// Pause state that cannot be read counts as paused.
	_ = s.Close()
	if paused, why := s.PausedFor(ctx, ScopeAll); !paused || !strings.Contains(why, "unreadable") {
		t.Fatalf("closed store: paused=%v why=%q", paused, why)
	}
}

func TestSeenPurge(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 10, 6, 12, 0, 0, 0, time.UTC)
	clock := now
	s, _ := openTemp(t, Options{Now: func() time.Time { return clock }})
	for _, id := range []string{"OLD", "NEW"} {
		if _, err := s.InboxPut(ctx, "msg|g|"+id, "message", []byte("{}")); err != nil {
			t.Fatal(err)
		}
		rows, err := s.InboxOldest(ctx, 1)
		if err != nil || len(rows) != 1 {
			t.Fatal(rows, err)
		}
		if err := s.Decide(ctx, rows[0], Seen{Chat: "g", MsgID: id, ServerTime: clock}, func(*sql.Tx) error { return nil }); err != nil {
			t.Fatal(err)
		}
		clock = clock.Add(48 * time.Hour)
	}
	n, err := s.PurgeSeen(ctx, now.Add(24*time.Hour))
	if err != nil || n != 1 {
		t.Fatalf("purged %d (%v), want 1", n, err)
	}
	if _, found, _ := s.SeenTime(ctx, "g", "OLD"); found {
		t.Fatal("old dedupe record survived the purge")
	}
	if at, found, _ := s.SeenTime(ctx, "g", "NEW"); !found || !at.Equal(now.Add(48*time.Hour)) {
		t.Fatalf("new record: %v %v", at, found)
	}
	// Within its retention a decided delivery is still deduped.
	if ok, _ := s.InboxPut(ctx, "msg|g|NEW", "message", []byte("{}")); ok {
		t.Fatal("a delivery decided within the retention was queued again")
	}
}

// TestInboxDecidedThrough: the newest undecided row marks a point in the
// inbox; it counts as decided through that point once every row up to it is
// decided, whatever arrived after it. Row IDs are never reused, so a row
// queued after the inbox emptied lies past every earlier mark.
func TestInboxDecidedThrough(t *testing.T) {
	ctx := context.Background()
	s, _ := openTemp(t, Options{})
	check := func(what string, mark int64, want bool) {
		t.Helper()
		got, err := s.InboxUndecidedThrough(ctx, mark)
		if err != nil || got != want {
			t.Fatalf("%s: undecided through %d = %v (%v), want %v", what, mark, got, err, want)
		}
	}
	put := func(key string) {
		t.Helper()
		if _, err := s.InboxPut(ctx, key, "message", []byte("{}")); err != nil {
			t.Fatal(err)
		}
	}
	decideOldest := func() {
		t.Helper()
		rows, err := s.InboxOldest(ctx, 1)
		if err != nil || len(rows) != 1 {
			t.Fatal(rows, err)
		}
		if err := s.Decide(ctx, rows[0], Seen{Chat: "g", MsgID: rows[0].Key}, func(*sql.Tx) error { return nil }); err != nil {
			t.Fatal(err)
		}
	}
	if last, err := s.InboxLast(ctx); err != nil || last != 0 {
		t.Fatalf("empty inbox: last %d (%v), want 0", last, err)
	}
	check("an empty inbox", 0, false)
	put("msg|g|1")
	put("msg|g|2")
	mark, err := s.InboxLast(ctx)
	if err != nil || mark == 0 {
		t.Fatalf("last %d (%v)", mark, err)
	}
	put("msg|g|3") // after the mark
	check("nothing decided", mark, true)
	decideOldest()
	check("one of the two decided", mark, true)
	decideOldest()
	check("both decided, a later row waiting", mark, false)
	decideOldest()
	put("msg|g|4") // the inbox emptied first
	check("a row queued after the inbox emptied", mark, false)
	if last, _ := s.InboxLast(ctx); last <= mark {
		t.Fatalf("row ID %d reused at or below the mark %d", last, mark)
	}
}

// TestOpenMakesTheDatabaseOwnerOnly: groupwarden.db is owner-only whatever
// umask the caller has (a store command run by hand gets 022), and so is a
// database an older run left 0644 with a -wal that still holds pages (an
// unclean stop).
func TestOpenMakesTheDatabaseOwnerOnly(t *testing.T) {
	old := syscall.Umask(0o022)
	t.Cleanup(func() { syscall.Umask(old) })
	path := filepath.Join(t.TempDir(), "groupwarden.db")
	left := filepath.Join(t.TempDir(), "groupwarden.db")
	s, err := Open(context.Background(), path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	// The first Open alone (what a store command run by hand does) already
	// leaves the database and the side files SQLite makes for it owner-only.
	for _, f := range []string{path, path + "-wal", path + "-shm"} {
		st, err := os.Stat(f)
		if err != nil {
			t.Fatal(err)
		}
		if mode := st.Mode().Perm(); mode != 0o600 {
			t.Errorf("%s after the first Open: mode %o, want 600", f, mode)
		}
	}
	// Copied while s is open, before its WAL is checkpointed: the database
	// and every side file OwnerOnly names.
	for _, suffix := range []string{"", "-wal", "-shm"} {
		b, err := os.ReadFile(path + suffix)
		if err != nil {
			t.Fatal(err)
		}
		if len(b) == 0 {
			t.Fatalf("%s%s is empty: the test needs a WAL that still holds pages", path, suffix)
		}
		if err := os.WriteFile(left+suffix, b, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{path, left} {
		s, err := Open(context.Background(), p, Options{})
		if err != nil {
			t.Fatal(err)
		}
		for _, f := range []string{p, p + "-wal", p + "-shm"} {
			st, err := os.Stat(f)
			if os.IsNotExist(err) && f != p && p == path {
				continue
			}
			if err != nil {
				t.Fatal(err)
			}
			if mode := st.Mode().Perm(); mode != 0o600 {
				t.Errorf("%s: mode %o, want 600", f, mode)
			}
		}
		if err := s.Close(); err != nil {
			t.Fatal(err)
		}
	}
}
