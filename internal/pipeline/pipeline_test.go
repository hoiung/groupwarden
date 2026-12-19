package pipeline

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hoiung/groupwarden/internal/client"
	"github.com/hoiung/groupwarden/internal/config/configtest"
	"github.com/hoiung/groupwarden/internal/store"
)

var t0 = time.Date(2026, 10, 6, 12, 0, 0, 0, time.UTC)

type recorder struct {
	mu    sync.Mutex
	items []Item
	fail  error
}

func (r *recorder) Decide(ctx context.Context, tx *sql.Tx, item Item) error {
	if err := store.IncrCounter(ctx, tx, "2026-10-06", "decided"); err != nil {
		return err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.fail != nil {
		return r.fail
	}
	r.items = append(r.items, item)
	return nil
}

func (r *recorder) got() []Item {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]Item(nil), r.items...)
}

func open(t *testing.T, path string, now time.Time) *store.Store {
	t.Helper()
	s, err := store.Open(context.Background(), path, store.Options{Now: func() time.Time { return now }})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func worker(s *store.Store, d Decider) *Worker {
	return &Worker{Store: s, Inbox: NewInbox(s), Decider: d, Config: configtest.Static(""),
		Log: slog.New(slog.NewTextHandler(io.Discard, nil))}
}

func msg(id, text string, sent time.Time) *client.Message {
	return &client.Message{Chat: "99999000000111@g.us", Sender: "99999000000444@lid", ID: id, TargetID: id, Time: sent,
		Fields: []client.Field{{Name: "body", Text: text, Match: text}}}
}

func TestDuplicateDeliveryDeduped(t *testing.T) {
	ctx := context.Background()
	s := open(t, filepath.Join(t.TempDir(), "g.db"), t0)
	rec := &recorder{}
	w := worker(s, rec)
	var logged bytes.Buffer
	w.Inbox.Log = slog.New(slog.NewJSONHandler(&logged, &slog.HandlerOptions{Level: slog.LevelDebug}))
	m := msg("ID1", "hello", t0)
	for i := 0; i < 3; i++ {
		if err := w.Inbox.Persist(m); err != nil {
			t.Fatal(err)
		}
	}
	if n, _ := s.InboxLen(ctx); n != 1 {
		t.Fatalf("inbox holds %d rows after 3 deliveries, want 1", n)
	}
	if err := w.Drain(ctx); err != nil {
		t.Fatal(err)
	}
	// A redelivery after the decision is ignored too.
	if err := w.Inbox.Persist(m); err != nil {
		t.Fatal(err)
	}
	if err := w.Drain(ctx); err != nil {
		t.Fatal(err)
	}
	if got := rec.got(); len(got) != 1 || got[0].Event.(*client.Message).ID != "ID1" {
		t.Fatalf("decided %d times, want once: %+v", len(got), got)
	}
	// A different message is not a duplicate.
	if err := w.Inbox.Persist(msg("ID2", "hello", t0)); err != nil {
		t.Fatal(err)
	}
	if n, _ := s.InboxLen(ctx); n != 1 {
		t.Fatalf("second message not queued: %d rows", n)
	}
	// Each dropped repeat (two while queued, one after the decision) is logged.
	if n := strings.Count(logged.String(), `"msg":"dropped a delivery already queued or decided"`); n != 3 {
		t.Fatalf("%d drop lines, want 3: %s", n, logged.String())
	}
}

func TestInboxRowGoneAfterDecision(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "g.db")
	s := open(t, path, t0)
	rec := &recorder{fail: errors.New("decision failed")}
	w := worker(s, rec)
	const memberText = "MEMBER-TEXT-7f3a9c"
	if err := w.Inbox.Persist(msg("ID1", "buy now "+memberText, t0)); err != nil {
		t.Fatal(err)
	}
	// A decision that fails leaves the row queued and records nothing.
	if err := w.Drain(ctx); err == nil {
		t.Fatal("drain hid the decision failure")
	}
	if n, _ := s.InboxLen(ctx); n != 1 {
		t.Fatalf("failed decision removed the row (%d rows)", n)
	}
	if n, _ := s.Counter(ctx, "2026-10-06", "decided"); n != 0 {
		t.Fatalf("failed decision still wrote its record (%d)", n)
	}
	// A decision that succeeds removes the row in the same transaction.
	rec.fail = nil
	if err := w.Drain(ctx); err != nil {
		t.Fatal(err)
	}
	if n, _ := s.InboxLen(ctx); n != 0 {
		t.Fatalf("inbox holds %d rows after the decision", n)
	}
	if n, _ := s.Counter(ctx, "2026-10-06", "decided"); n != 1 {
		t.Fatalf("decision record count %d, want 1", n)
	}
	// The post's seen row keeps its text, for a ban's kept copy, until the
	// row is purged; then no copy of the member's text survives on disk.
	posts, err := s.SeenBy(ctx, []string{"99999000000444@lid"})
	if err != nil {
		t.Fatal(err)
	}
	if len(posts) != 1 || !strings.Contains(posts[0].Kept, memberText) {
		t.Fatalf("seen rows %+v, want the post with its text kept", posts)
	}
	if _, err := s.PurgeSeen(ctx, t0.Add(time.Millisecond)); err != nil {
		t.Fatal(err)
	}
	if err := s.Checkpoint(ctx); err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{path, path + "-wal"} {
		b, err := os.ReadFile(f)
		if err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}
		if bytes.Contains(b, []byte(memberText)) {
			t.Fatalf("%s still contains the decided message's text", filepath.Base(f))
		}
	}
}

func TestInboxRedrainedAfterRestart(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "g.db")
	s1, err := store.Open(ctx, path, store.Options{Now: func() time.Time { return t0 }})
	if err != nil {
		t.Fatal(err)
	}
	in := NewInbox(s1)
	for _, id := range []string{"A", "B", "C"} {
		if err := in.Persist(msg(id, "x", t0)); err != nil {
			t.Fatal(err)
		}
	}
	_ = s1.Close() // the process dies before the worker ran

	s2 := open(t, path, t0)
	rec := &recorder{}
	ctx2, cancel := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() { done <- worker(s2, rec).Run(ctx2) }()
	deadline := time.Now().Add(5 * time.Second)
	for len(rec.got()) < 3 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	got := rec.got()
	if len(got) != 3 {
		t.Fatalf("redrained %d rows, want 3", len(got))
	}
	for i, id := range []string{"A", "B", "C"} {
		if m := got[i].Event.(*client.Message); m.ID != id {
			t.Fatalf("row %d = %s, want %s (oldest first)", i, m.ID, id)
		}
	}
}

func TestReplayOlderThanWindowReportOnly(t *testing.T) {
	ctx := context.Background()
	s := open(t, filepath.Join(t.TempDir(), "g.db"), t0)
	rec := &recorder{}
	w := worker(s, rec)

	// An original message, already decided, sent 47h30m ago.
	if err := w.Inbox.Persist(msg("ORIG", "clean", t0.Add(-47*time.Hour-30*time.Minute))); err != nil {
		t.Fatal(err)
	}
	edit := func(id, target string, at time.Time) *client.Message {
		m := msg(id, "spam", at)
		m.TargetID, m.IsEdit = target, true
		return m
	}
	cases := []struct {
		ev   *client.Message
		want bool
	}{
		{msg("OLD", "x", t0.Add(-48*time.Hour)), true},
		{msg("YOUNG", "x", t0.Add(-46*time.Hour)), false},
		{msg("EDGE", "x", t0.Add(-47*time.Hour)), false},
		// An edit is aged by its original's server time, not its own.
		{edit("E1", "ORIG", t0.Add(-1*time.Hour)), true},
		// An edit whose original is unknown is aged as if sent 15 minutes earlier.
		{edit("E2", "UNKNOWN", t0.Add(-46*time.Hour-50*time.Minute)), true},
		{edit("E3", "UNKNOWN2", t0.Add(-46*time.Hour)), false},
	}
	for _, c := range cases {
		if err := w.Inbox.Persist(c.ev); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Drain(ctx); err != nil {
		t.Fatal(err)
	}
	got := rec.got()
	if len(got) != len(cases)+1 {
		t.Fatalf("decided %d items", len(got))
	}
	for i, c := range cases {
		item := got[i+1]
		if item.Event.(*client.Message).ID != c.ev.ID || item.ReportOnly != c.want {
			t.Errorf("%s: ReportOnly = %v, want %v", c.ev.ID, item.ReportOnly, c.want)
		}
	}
}

// TestWorkerWaitsForGroupList: the worker decides nothing until the group
// directory has loaded once (a message matched against an empty directory
// would count as unmoderated and be dropped); the rows wait in the inbox and
// are decided as soon as it loads.
func TestWorkerWaitsForGroupList(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	s := open(t, filepath.Join(t.TempDir(), "g.db"), t0)
	rec := &recorder{}
	w := worker(s, rec)
	d := &Directory{}
	w.Ready = d.Loaded()
	if err := w.Inbox.Persist(msg("ID1", "hello", t0)); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- w.Run(ctx) }()
	time.Sleep(100 * time.Millisecond)
	if n, _ := s.InboxLen(ctx); n != 1 || len(rec.got()) != 0 || d.IsLoaded() {
		t.Fatalf("decided before the group list loaded: inbox %d, decided %d", n, len(rec.got()))
	}
	load(t, d, nil)
	deadline := time.Now().Add(10 * time.Second)
	for len(rec.got()) != 1 {
		if time.Now().After(deadline) {
			t.Fatal("not decided after the group list loaded")
		}
		time.Sleep(2 * time.Millisecond)
	}
	if !d.IsLoaded() {
		t.Fatal("IsLoaded false after Update")
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	// A worker stopped while it waits returns at once.
	w2 := worker(s, rec)
	w2.Ready = (&Directory{}).Loaded()
	ctx2, cancel2 := context.WithCancel(context.Background())
	cancel2()
	if err := w2.Run(ctx2); err != nil {
		t.Fatal(err)
	}
}

// TestSeenPurgedWhileWaiting: a seen row holds its post's text, so its purge
// does not wait for the group list: a bot restarted while the list cannot load
// (WhatsApp unreachable, a temporary ban) still drops a post decided over
// seenRetention ago, text and all.
func TestSeenPurgedWhileWaiting(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "g.db")
	s := open(t, path, t0)
	if err := worker(s, &recorder{}).Inbox.Persist(msg("ID1", "buy now", t0)); err != nil {
		t.Fatal(err)
	}
	if err := worker(s, &recorder{}).Drain(ctx); err != nil {
		t.Fatal(err)
	}
	sender := []string{"99999000000444@lid"}
	if posts, err := s.SeenBy(ctx, sender); err != nil || len(posts) != 1 || posts[0].Kept == "" {
		t.Fatalf("seen rows %+v (%v), want the post with its text", posts, err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	later := open(t, path, t0.Add(seenRetention+time.Hour))
	w := worker(later, &recorder{})
	w.Ready = (&Directory{}).Loaded() // never loads
	runCtx, cancel := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() { done <- w.Run(runCtx) }()
	deadline := time.Now().Add(10 * time.Second)
	for {
		posts, err := later.SeenBy(ctx, sender)
		if err != nil {
			t.Fatal(err)
		}
		if len(posts) == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("seen row %+v kept past seenRetention while the group list did not load", posts)
		}
		time.Sleep(2 * time.Millisecond)
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

// failOn fails the decision of message bad every time, and of message flaky
// the first flakyFails times; everything else is recorded.
type failOn struct {
	recorder
	bad, flaky string
	flakyFails int
}

func (f *failOn) Decide(ctx context.Context, tx *sql.Tx, item Item) error {
	if m, ok := item.Event.(*client.Message); ok {
		switch {
		case m.ID == f.bad:
			return errors.New("this decision always fails")
		case m.ID == f.flaky && f.flakyFails > 0:
			f.flakyFails--
			return errors.New("this decision fails for now")
		}
	}
	return f.recorder.Decide(ctx, tx, item)
}

// TestStuckRowSetAside: a row whose decision always fails is set aside after
// maxDecideTries failures in a row, with a priority report, so the rows behind
// it are decided; a redelivery of it is ignored. A row that fails fewer times
// than that is decided normally and reported nowhere.
func TestStuckRowSetAside(t *testing.T) {
	ctx := context.Background()
	s := open(t, filepath.Join(t.TempDir(), "g.db"), t0)
	dec := &failOn{bad: "BAD", flaky: "FLAKY", flakyFails: maxDecideTries - 1}
	w := worker(s, dec)
	var logs bytes.Buffer
	w.Log = slog.New(slog.NewTextHandler(&logs, nil))
	woken := 0
	w.Wake = func() { woken++ }
	for _, id := range []string{"FLAKY", "BAD", "GOOD"} {
		if err := w.Inbox.Persist(msg(id, "hello", t0)); err != nil {
			t.Fatal(err)
		}
	}
	for try := 1; try < maxDecideTries; try++ {
		if err := w.Drain(ctx); err == nil {
			t.Fatalf("drain %d hid FLAKY's failure", try)
		}
	}
	// FLAKY succeeds on its next try; BAD then fails on this drain and the
	// next ones until its last allowed try.
	for try := 1; try < maxDecideTries; try++ {
		if err := w.Drain(ctx); err == nil {
			t.Fatalf("BAD's failure %d was hidden", try)
		}
		if n, _ := s.InboxLen(ctx); n != 2 {
			t.Fatalf("after BAD's failure %d the inbox holds %d rows, want BAD and GOOD", try, n)
		}
	}
	if err := w.Drain(ctx); err != nil {
		t.Fatalf("drain after BAD's last try: %v", err)
	}
	var decided []string
	for _, it := range dec.got() {
		decided = append(decided, it.Event.(*client.Message).ID)
	}
	if len(decided) != 2 || decided[0] != "FLAKY" || decided[1] != "GOOD" {
		t.Fatalf("decided %v, want FLAKY then GOOD", decided)
	}
	if n, _ := s.InboxLen(ctx); n != 0 {
		t.Fatalf("inbox holds %d rows, want 0", n)
	}
	reps, err := s.UnsentReports(ctx, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(reps) != 1 || reps[0].Kind != "undecided" || !reps[0].Priority || woken != 1 {
		t.Fatalf("reports %+v (woken %d), want one priority undecided report", reps, woken)
	}
	if strings.Contains(reps[0].Text, "99999000000111") {
		t.Fatalf("report names the group unmasked: %q", reps[0].Text)
	}
	if n := strings.Count(logs.String(), `msg="setting aside an inbox item whose decision keeps failing"`); n != 1 {
		t.Fatalf("%d set-aside log lines, want 1:\n%s", n, logs.String())
	}
	// Its seen record keeps its time, so a later edit of it is aged by it.
	if at, ok, err := s.SeenTime(ctx, "99999000000111@g.us", "BAD"); err != nil || !ok || !at.Equal(t0) {
		t.Fatalf("seen time of the set-aside message = %v, %v, %v; want %v", at, ok, err, t0)
	}
	// A redelivery of the set-aside message is ignored.
	if err := w.Inbox.Persist(msg("BAD", "hello", t0)); err != nil {
		t.Fatal(err)
	}
	if n, _ := s.InboxLen(ctx); n != 0 {
		t.Fatalf("the set-aside message came back (%d rows)", n)
	}
}
