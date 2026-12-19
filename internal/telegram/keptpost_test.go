package telegram_test

import (
	"encoding/base64"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/hoiung/groupwarden/internal/client"
	"github.com/hoiung/groupwarden/internal/ledger"
	"github.com/hoiung/groupwarden/internal/modtest"
	"github.com/hoiung/groupwarden/internal/store"
	"github.com/hoiung/groupwarden/internal/telegram"
	"github.com/hoiung/groupwarden/internal/telegram/telegramtest"
)

// postText delivers a post no rule matches from the kit spammer in chat,
// with text and a display name.
func (h *harness) postText(id string, chat client.JID, text string) {
	h.t.Helper()
	m := h.k.Msg(id, chat, modtest.Spammer, text)
	m.SenderAlt, m.PushName = modtest.SpammerPhone, "Promo Pat"
	h.k.Deliver(m)
}

// kept maps each post an admin's ban kept a copy of (by message ID) to its
// report and evidence copy.
func (h *harness) kept() map[string]struct {
	r  store.Report
	ev store.Evidence
} {
	h.t.Helper()
	out := map[string]struct {
		r  store.Report
		ev store.Evidence
	}{}
	reps, err := h.k.Store.ReportsOfKinds(h.k.Ctx, []string{ledger.KindAdminBanPost}, time.Time{})
	if err != nil {
		h.t.Fatal(err)
	}
	for _, r := range reps {
		ev, ok, err := h.k.Store.Evidence(h.k.Ctx, r.EvidenceID)
		if err != nil || !ok {
			h.t.Fatalf("report %d: evidence %v %v", r.ID, ok, err)
		}
		if _, dup := out[ev.MsgID]; dup {
			h.t.Fatalf("post %s kept twice", ev.MsgID)
		}
		out[ev.MsgID] = struct {
			r  store.Report
			ev store.Evidence
		}{r, ev}
	}
	return out
}

// TestBanKeepsPosts (#15): a ban from the admin chat keeps a copy of each post
// it deletes or leaves, from the post's seen row, and shows it in the admin
// chat as a report of its own; a later ban writes no second copy.
func TestBanKeepsPosts(t *testing.T) {
	t.Run("number-ban-keeps-and-shows", func(t *testing.T) {
		h := newHarness(t, "")
		h.postText("P1", modtest.G1, "KEPT-TEXT-ONE join my group")
		h.postText("P2", modtest.G2, "KEPT-TEXT-TWO join my group")
		h.command(telegramtest.ChatID, adminUser, "/ban "+spammerNumber, 0)
		kept := h.kept()
		if len(kept) != 2 {
			t.Fatalf("kept %v, want P1 and P2", kept)
		}
		for id, text := range map[string]string{"P1": "KEPT-TEXT-ONE", "P2": "KEPT-TEXT-TWO"} {
			k := kept[id]
			if k.r.Action != "deleted for everyone" || !contains(k.r.Text, "Banned in the admin chat by", "(Ann)") ||
				k.r.Subject == "" || k.ev.PushName != "Promo Pat" || k.ev.Rule != "" ||
				!strings.Contains(telegram.MessageText(&k.ev), text) {
				t.Fatalf("%s: report %+v, evidence %+v", id, k.r, k.ev)
			}
		}
		h.drain()
		var shown int
		for _, r := range h.srv.Requests("sendMessage") {
			if contains(r.Params["text"], "KEPT-TEXT-", "Action: deleted for everyone", "Promo Pat") {
				shown++
			}
		}
		if shown != 2 {
			t.Fatalf("%d posts shown in the admin chat, want 2", shown)
		}
		got, err := h.k.Store.ReportsOfKinds(h.k.Ctx, []string{ledger.KindAdminBanPost}, time.Time{})
		if err != nil || len(got) != 2 {
			t.Fatalf("ReportsOfKinds %+v %v, want the 2 kept posts", got, err)
		}
	})
	t.Run("edit-keeps-edited-text", func(t *testing.T) {
		h := newHarness(t, "")
		h.postText("P1", modtest.G1, "ORIGINAL-TEXT")
		e := h.k.Msg("E1", modtest.G1, modtest.Spammer, "EDITED-TEXT")
		e.SenderAlt, e.TargetID, e.IsEdit = modtest.SpammerPhone, "P1", true
		h.k.Deliver(e)
		h.command(telegramtest.ChatID, adminUser, "/ban "+spammerNumber, 0)
		kept := h.kept()
		ev := kept["P1"].ev
		if len(kept) != 1 || telegram.MessageText(&ev) != "EDITED-TEXT" {
			t.Fatalf("kept %+v, want P1 as edited", kept)
		}
	})
	t.Run("reported-post-not-copied-again", func(t *testing.T) {
		h := newHarness(t, "")
		r := watchOnly(t, h)
		h.postText("P2", modtest.G2, "KEPT-TEXT-OTHER")
		h.command(telegramtest.ChatID, adminUser, "/ban", h.head(r.ID))
		kept := h.kept()
		if _, ok := kept["W1"]; ok || len(kept) != 1 || kept["P2"].r.Action != "deleted for everyone" {
			t.Fatalf("kept %+v, want only P2 (W1 has its own report)", kept)
		}
	})
	t.Run("too-old-and-shadow-left", func(t *testing.T) {
		cfg := strings.Replace(modtest.Config, "    name: set b\n", "    name: set b\n    mode: shadow\n", 1)
		if cfg == modtest.Config {
			t.Fatal("the kit config has no community named set b")
		}
		h := newHarnessKit(t, modtest.NewConfig(t, cfg))
		h.postText("OLD", modtest.G1, "KEPT-TEXT-OLD")
		h.k.Clock.Advance(47*time.Hour + time.Minute) // past act_on_replay_max_age, within the seen table's 72 hours
		h.postText("P3", modtest.GB, "KEPT-TEXT-SHADOW")
		h.command(telegramtest.ChatID, adminUser, "/ban "+spammerNumber, 0)
		kept := h.kept()
		if !strings.HasPrefix(kept["OLD"].r.Action, "none: the message is older than act_on_replay_max_age") ||
			!strings.HasSuffix(kept["OLD"].r.Action, "too old to delete") ||
			kept["P3"].r.Action != "none: the community is in shadow mode, so the post stays" {
			t.Fatalf("kept %+v", kept)
		}
	})
	t.Run("nothing-kept-no-copy", func(t *testing.T) {
		h := newHarness(t, "")
		h.k.Deliver(&client.Undecryptable{Chat: modtest.G1, Sender: modtest.Spammer, SenderAlt: modtest.SpammerPhone,
			ID: "UC1", Time: h.k.Clock.Now(), Reason: client.ReasonDecryptError, Detail: "synthetic"})
		h.postText("P1", modtest.G2, "KEPT-TEXT-BEFORE")
		// A row written before the bot kept posts has none.
		if _, err := h.db().ExecContext(h.k.Ctx, `UPDATE seen SET post = '' WHERE msg_id = 'P1'`); err != nil {
			t.Fatal(err)
		}
		h.command(telegramtest.ChatID, adminUser, "/ban "+spammerNumber, 0)
		h.k.Fire()
		if len(h.kept()) != 0 || !h.revoked(modtest.G1, "UC1") || !h.revoked(modtest.G2, "P1") {
			t.Fatalf("kept %+v, calls %v, want both deleted and no copy", h.kept(), h.k.Fake.Calls())
		}
	})
	t.Run("planned-again-no-second-copy", func(t *testing.T) {
		h := newHarness(t, "")
		h.postText("P1", modtest.G1, "KEPT-TEXT-ONCE")
		h.command(telegramtest.ChatID, adminUser, "/ban "+spammerNumber, 0)
		// The delete dropped before it went out (as the executor drops one an
		// unban beat), so the next ban plans it again.
		for _, q := range []string{`DELETE FROM outbox`,
			`DELETE FROM report_ledger WHERE ledger_id IN (SELECT id FROM ledger WHERE action = 'revoke')`,
			`DELETE FROM ledger WHERE action = 'revoke'`} {
			if _, err := h.db().ExecContext(h.k.Ctx, q); err != nil {
				t.Fatal(err)
			}
		}
		h.command(telegramtest.ChatID, adminUser, "/ban "+spammerNumber, 0)
		if !strings.Contains(h.lastReply(), "1 being deleted") || len(h.kept()) != 1 {
			t.Fatalf("reply %q, kept %+v, want the delete planned again and one copy", h.lastReply(), h.kept())
		}
	})
	// An attachment is described with why it is not kept (#15 Opus F1).
	t.Run("attachment-described-not-kept", func(t *testing.T) {
		h := newHarness(t, "")
		m := h.k.Msg("P1", modtest.G1, modtest.Spammer, "KEPT-TEXT-CAPTION")
		m.SenderAlt, m.Fields[0].Name = modtest.SpammerPhone, "caption"
		m.Media = &client.Media{Kind: "image", MimeType: "image/jpeg", Size: 3 << 20, Raw: []byte("media")}
		h.k.Deliver(m)
		h.command(telegramtest.ChatID, adminUser, "/ban "+spammerNumber, 0)
		h.drain()
		var shown bool
		for _, r := range h.srv.Requests("sendMessage") {
			if contains(r.Params["text"], "KEPT-TEXT-CAPTION",
				"Attachment: image (3.0 MB), not available: the bot saves an attachment only for a post a rule matches") {
				shown = true
			}
		}
		if !shown {
			t.Fatalf("no kept post shows its attachment's reason: %+v", h.srv.Requests("sendMessage"))
		}
	})
	// A ban from a report in a community in shadow mode is only recorded: its
	// kept posts say so, also those in a community in enforce mode.
	t.Run("recorded-only-ban", func(t *testing.T) {
		cfg := strings.Replace(modtest.Config, "    name: community a\n", "    name: community a\n    mode: shadow\n", 1)
		if cfg == modtest.Config {
			t.Fatal("the kit config has no community named community a")
		}
		h := newHarnessKit(t, modtest.NewConfig(t, cfg))
		r := watchOnly(t, h)
		h.postText("PB", modtest.GB, "KEPT-TEXT-ENFORCED-COMMUNITY")
		h.press(adminUser, "ban", r.ID)
		k := h.kept()["PB"]
		if k.r.Action != "none: the ban is only recorded (its report's community is in shadow mode), so the post stays" ||
			!strings.HasPrefix(k.r.Text, "Recorded in the admin chat by") {
			t.Fatalf("kept PB %+v", k.r)
		}
	})
	t.Run("paused-deleted-once-the-pause-ends", func(t *testing.T) {
		h := newHarness(t, "")
		h.postText("P1", modtest.G1, "KEPT-TEXT-PAUSED")
		h.command(telegramtest.ChatID, adminUser, "/pause", 0)
		h.command(telegramtest.ChatID, adminUser, "/ban "+spammerNumber, 0)
		if got := h.kept()["P1"].r.Action; got != "deleted for everyone once the pause ends" {
			t.Fatalf("action %q", got)
		}
	})
	// An unreadable kept post never fails the ban: its copy shows why.
	t.Run("unreadable-kept-post-still-bans", func(t *testing.T) {
		h := newHarness(t, "")
		h.postText("P1", modtest.G1, "KEPT-TEXT-CORRUPT")
		if _, err := h.db().ExecContext(h.k.Ctx, `UPDATE seen SET post = '{not json' WHERE msg_id = 'P1'`); err != nil {
			t.Fatal(err)
		}
		h.command(telegramtest.ChatID, adminUser, "/ban "+spammerNumber, 0)
		h.k.Fire()
		ev := h.kept()["P1"].ev
		if !h.revoked(modtest.G1, "P1") || !strings.Contains(telegram.MessageText(&ev), "could not be read") {
			t.Fatalf("reply %q, calls %v, copy %q", h.lastReply(), h.k.Fake.Calls(), telegram.MessageText(&ev))
		}
	})
	// Another member's edit of the post (a poll vote, an added option) and
	// an edit with nothing readable keep the text before them.
	t.Run("edit-by-another-or-empty-keeps-text", func(t *testing.T) {
		h := newHarness(t, "")
		h.postText("P1", modtest.G1, "KEPT-TEXT-ORIGINAL")
		other := h.k.Msg("E1", modtest.G1, modtest.Member, "OTHER-MEMBER-TEXT")
		other.TargetID, other.IsEdit = "P1", true
		h.k.Deliver(other)
		empty := h.k.Msg("E2", modtest.G1, modtest.Spammer, "")
		empty.SenderAlt, empty.TargetID, empty.IsEdit, empty.Fields = modtest.SpammerPhone, "P1", true, nil
		h.k.Deliver(empty)
		h.command(telegramtest.ChatID, adminUser, "/ban "+spammerNumber, 0)
		ev := h.kept()["P1"].ev
		if got := telegram.MessageText(&ev); got != "KEPT-TEXT-ORIGINAL" {
			t.Fatalf("kept text %q, want the original", got)
		}
	})
	// A post the banned member sends after the ban is deleted as it arrives
	// and kept and shown the same way (AC 2.4); once per post, and not for a
	// post a watch-only rule already showed with its own copy.
	t.Run("banned-member-post-kept-on-arrival", func(t *testing.T) {
		h := newHarness(t, "")
		h.postText("P1", modtest.G1, "KEPT-TEXT-BEFORE-BAN")
		h.command(telegramtest.ChatID, adminUser, "/ban "+spammerNumber, 0)
		h.postText("P2", modtest.G2, "ARRIVAL-TEXT-AFTER-BAN")
		edit := h.k.Msg("E2", modtest.G2, modtest.Spammer, "ARRIVAL-TEXT-EDITED")
		edit.SenderAlt, edit.TargetID, edit.IsEdit = modtest.SpammerPhone, "P2", true
		h.k.Deliver(edit)
		w := h.k.Msg("W2", modtest.G1, modtest.Spammer, "crypto: inbox me") // a watch-only match: its own report
		w.SenderAlt = modtest.SpammerPhone
		h.k.Deliver(w)
		h.k.Fire()
		if !h.revoked(modtest.G2, "P2") || !h.revoked(modtest.G1, "W2") {
			t.Fatalf("calls %v, want P2 and W2 deleted", h.k.Fake.Calls())
		}
		reps, err := h.k.Store.ReportsOfKinds(h.k.Ctx, []string{ledger.KindBannedPost}, time.Time{})
		if err != nil || len(reps) != 1 {
			t.Fatalf("banned-post reports %+v %v, want one, for P2", reps, err)
		}
		ev, ok, err := h.k.Store.Evidence(h.k.Ctx, reps[0].EvidenceID)
		if err != nil || !ok || ev.MsgID != "P2" || telegram.MessageText(&ev) != "ARRIVAL-TEXT-AFTER-BAN" ||
			reps[0].Action != "deleted for everyone (its sender is banned)" ||
			!strings.HasPrefix(reps[0].Text, "A banned member posted in") || reps[0].Subject == "" {
			t.Fatalf("report %+v, copy %+v (%v %v)", reps[0], ev, ok, err)
		}
		h.drain()
		var shown bool
		for _, r := range h.srv.Requests("sendMessage") {
			if contains(r.Params["text"], "ARRIVAL-TEXT-AFTER-BAN", "Action: deleted for everyone (its sender is banned)") {
				shown = true
			}
		}
		if !shown {
			t.Fatal("the post deleted on arrival was not shown in the admin chat")
		}
	})
	// A log rule's match is only counted in the daily summary, so a banned
	// member's post it matched is kept and shown as one no rule matched.
	t.Run("log-rule-match-kept-on-arrival", func(t *testing.T) {
		cfg := strings.Replace(modtest.Config, "rules:\n  list:\n", "rules:\n  list:\n    - name: note\n      action: log\n"+
			"      when:\n        words: notes\n", 1)
		cfg = strings.Replace(cfg, "word_lists:\n", "word_lists:\n  notes: [\"logword\"]\n", 1)
		if !strings.Contains(cfg, "name: note") || !strings.Contains(cfg, "notes: [") {
			t.Fatal("the kit config's rules or word lists moved")
		}
		h := newHarnessKit(t, modtest.NewConfig(t, cfg))
		h.command(telegramtest.ChatID, adminUser, "/ban "+spammerNumber, 0)
		h.postText("L1", modtest.G1, "LOGWORD-TEXT logword")
		h.k.Fire()
		reps, err := h.k.Store.ReportsOfKinds(h.k.Ctx, []string{ledger.KindBannedPost}, time.Time{})
		if err != nil || len(reps) != 1 || len(h.k.Reports(ledger.KindLog)) != 1 || !h.revoked(modtest.G1, "L1") {
			t.Fatalf("banned-post reports %+v (%v), log reports %d, calls %v", reps, err, len(h.k.Reports(ledger.KindLog)),
				h.k.Fake.Calls())
		}
	})
	t.Run("paused-arrival-deleted-once-the-pause-ends", func(t *testing.T) {
		h := newHarness(t, "")
		h.command(telegramtest.ChatID, adminUser, "/ban "+spammerNumber, 0)
		h.command(telegramtest.ChatID, adminUser, "/pause", 0)
		h.postText("P2", modtest.G1, "ARRIVAL-TEXT-PAUSED")
		reps, err := h.k.Store.ReportsOfKinds(h.k.Ctx, []string{ledger.KindBannedPost}, time.Time{})
		if err != nil || len(reps) != 1 || reps[0].Action != "deleted for everyone once the pause ends (its sender is banned)" {
			t.Fatalf("banned-post reports %+v (%v)", reps, err)
		}
	})
	// One copy per post: a delete WhatsApp refused, then an edit of the post
	// (its delete planned again), and a later ban of the person, keep the one
	// copy.
	t.Run("refused-then-edited-one-copy", func(t *testing.T) {
		h := newHarness(t, "")
		h.command(telegramtest.ChatID, adminUser, "/ban "+spammerNumber, 0)
		h.k.Fake.FailNext("Revoke", client.ErrNotAdmin)
		h.postText("P4", modtest.G1, "ARRIVAL-TEXT-REFUSED")
		h.k.Fire()
		e := h.k.Msg("E4", modtest.G1, modtest.Spammer, "ARRIVAL-TEXT-REFUSED-EDITED")
		e.SenderAlt, e.TargetID, e.IsEdit = modtest.SpammerPhone, "P4", true
		h.k.Deliver(e)
		h.k.Fire()
		h.command(telegramtest.ChatID, adminUser, "/ban "+spammerNumber, 0)
		reps, err := h.k.Store.ReportsOfKinds(h.k.Ctx, ledger.KeptPostKinds, time.Time{})
		if err != nil || len(reps) != 1 {
			t.Fatalf("kept-post reports %+v (%v), want one for P4", reps, err)
		}
	})
	t.Run("forget-strips-the-copy", func(t *testing.T) {
		h := newHarness(t, "")
		h.postText("P1", modtest.G1, "KEPT-TEXT-FORGET")
		h.command(telegramtest.ChatID, adminUser, "/ban "+spammerNumber, 0)
		h.drain()
		if _, err := h.k.Store.ForgetMember(h.k.Ctx, modtest.SpammerM.IDs()); err != nil {
			t.Fatal(err)
		}
		h.drain()
		if len(h.kept()) != 0 {
			t.Fatalf("kept %+v after member forget", h.kept())
		}
		var post string
		if err := h.db().QueryRowContext(h.k.Ctx, `SELECT post FROM seen WHERE msg_id = 'P1'`).Scan(&post); err != nil ||
			post != "" {
			t.Fatalf("seen post %q (%v), want it emptied", post, err)
		}
		var stripped bool
		for _, r := range h.srv.Requests("editMessageText") {
			if strings.Contains(r.Params["text"], "(message text removed)") {
				stripped = true
			}
		}
		if !stripped {
			t.Fatal("the admin chat's copy of the post was not stripped")
		}
	})
}

// TestKeptPostJSON: the seen row keeps the post as read, never the attachment.
func TestKeptPostJSON(t *testing.T) {
	h := newHarness(t, "")
	m := h.k.Msg("P1", modtest.G1, modtest.Spammer, "caption text")
	m.Media = &client.Media{Kind: "image", MimeType: "image/jpeg", Size: 2048, Raw: []byte("SECRET-MEDIA-KEY")}
	h.k.Deliver(m)
	var post string
	if err := h.db().QueryRowContext(h.k.Ctx, `SELECT post FROM seen WHERE msg_id = 'P1'`).Scan(&post); err != nil {
		t.Fatal(err)
	}
	var k struct {
		Fields []client.Field `json:"fields"`
		Media  *client.Media  `json:"media"`
	}
	if err := json.Unmarshal([]byte(post), &k); err != nil || len(k.Fields) != 1 || k.Media == nil ||
		k.Media.Kind != "image" || k.Media.Raw != nil ||
		strings.Contains(post, base64.StdEncoding.EncodeToString([]byte("SECRET-MEDIA-KEY"))) {
		t.Fatalf("post %s (%v), want the caption and the image's description without its key", post, err)
	}
}
