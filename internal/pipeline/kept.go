package pipeline

import (
	"context"
	"database/sql"
	"encoding/json"
	"time"

	"github.com/hoiung/groupwarden/internal/client"
	"github.com/hoiung/groupwarden/internal/config"
	"github.com/hoiung/groupwarden/internal/ledger"
	"github.com/hoiung/groupwarden/internal/mask"
	"github.com/hoiung/groupwarden/internal/store"
)

// kept is a post as its seen row keeps it (store.Seen.Post): what the sender
// wrote and the attachment's description, never the attachment.
type kept struct {
	PushName string         `json:"push_name,omitempty"`
	Fields   []client.Field `json:"fields"`
	Media    *client.Media  `json:"media,omitempty"`
}

// attachmentNotKept is why a kept copy has no attachment file.
const attachmentNotKept = "the bot saves an attachment only for a post a rule matches"

// keepPost is m as its seen row keeps it. Marshalling strings, numbers and
// slices of them cannot fail.
func keepPost(m *client.Message) string {
	k := kept{PushName: m.PushName, Fields: m.Fields}
	if m.Media != nil {
		md := *m.Media
		md.Raw = nil
		k.Media = &md
	}
	if k.Fields == nil {
		k.Fields = []client.Field{}
	}
	b, _ := json.Marshal(k)
	return string(b)
}

// keepCopy writes an evidence copy of p, a post an admin's ban deletes or
// leaves (in), and a report that shows it in the admin chat, when its seen
// row kept the post (none for one decided before the bot kept posts, one it
// could not decrypt, or one `member forget` emptied), and once per post: a
// later ban that plans its delete again writes no second copy. The report
// names the member as its subject, so `member forget` takes the text off it.
//
// banEnforced is false for a ban only recorded (one from a report in a
// community in shadow mode). A kept post that cannot be read never fails the
// ban: its copy shows the read error in the admin chat, and the error is
// logged.
func (a *Admin) keepCopy(ctx context.Context, tx *sql.Tx, m client.Member, p store.Post, in ledger.Intent, actor string,
	paused store.Scope, banEnforced bool) error {
	if p.Kept == "" {
		return nil
	}
	if done, err := store.KeptCopyExists(ctx, tx, ledger.KeptPostKinds, p.Chat, p.MsgID); err != nil || done {
		return err
	}
	var k kept
	readErr := json.Unmarshal([]byte(p.Kept), &k)
	if readErr != nil {
		a.Log.Error("a kept post could not be read; its copy shows the error", "chat", mask.IDs(p.Chat), "msg", p.MsgID,
			"err", readErr)
		k = kept{}
	}
	msg := &client.Message{Chat: client.JID(p.Chat), Sender: client.JID(p.Sender), SenderAlt: client.JID(p.SenderAlt),
		PushName: k.PushName, ID: p.MsgID, TargetID: p.MsgID, Time: p.ServerTime, Fields: k.Fields, Media: k.Media}
	e, err := newEvidence(msg, in.Community, a.Config.Current().Config.Evidence.MaxAttachmentMB)
	if err != nil {
		return err
	}
	if readErr != nil {
		e.Fields = p.Kept // unreadable as fields: the admin chat shows why (telegram.MessageText)
	}
	e.Subject = m.Key()
	text := "Banned in the admin chat by " + actor + ": a post of theirs, as the bot kept it."
	if !banEnforced {
		text = "Recorded in the admin chat by " + actor + " (shadow mode: nobody is banned): a post of theirs, as the " +
			"bot kept it."
	}
	return insertKept(ctx, tx, e, store.Report{Kind: ledger.KindAdminBanPost, Community: in.Community, Subject: m.Key(),
		Text: text, Action: keptAction(in, paused, banEnforced)}, a.Store.Now())
}

// keepBannedPost writes a kept copy of ev, a post by member, banned in
// community, that the bot deletes as it arrives (bannedPost), and a report
// that shows it in the admin chat, as an admin's ban shows the posts it
// deletes (keepCopy); once per post, an edit of a post already kept included.
func (m *Moderator) keepBannedPost(ctx context.Context, tx *sql.Tx, ev *client.Message, member client.Member,
	community string, cur *config.Loaded) error {
	if done, err := store.KeptCopyExists(ctx, tx, ledger.KeptPostKinds, string(ev.Chat), ev.TargetID); err != nil || done {
		return err
	}
	e, err := newEvidence(ev, community, cur.Config.Evidence.MaxAttachmentMB)
	if err != nil {
		return err
	}
	e.Subject = member.Key()
	in := ledger.Intent{Enforce: true}
	return insertKept(ctx, tx, e, store.Report{Kind: ledger.KindBannedPost, Community: community,
		Subject: member.Key(), Text: "A banned member posted in " + CommunityLabel(cur.Config, community) +
			": the post as the bot kept it.", Action: keptAction(in, pausedScope(ctx, tx, m.Store), true) +
			" (its sender is banned)"}, m.Store.Now())
}

// insertKept writes e, a kept copy (its attachment described, never saved),
// and r, the report that shows it in the admin chat, inside tx.
func insertKept(ctx context.Context, tx *sql.Tx, e *store.Evidence, r store.Report, now time.Time) error {
	if e.MediaKind != "" {
		e.MediaState, e.MediaRaw, e.MediaError = store.MediaFailed, nil, attachmentNotKept
	}
	id, err := store.InsertEvidence(ctx, tx, *e, now)
	if err != nil {
		return err
	}
	r.EvidenceID = id
	_, err = store.InsertReport(ctx, tx, r, nil, now)
	return err
}

// keptAction is a kept copy's "Action:" line: what the ban did about the post.
func keptAction(in ledger.Intent, paused store.Scope, banEnforced bool) string {
	switch {
	case !banEnforced:
		return "none: the ban is only recorded (its report's community is in shadow mode), so the post stays"
	case !in.Enforce:
		return "none: the community is in shadow mode, so the post stays"
	case in.Refused != "":
		return "none: " + in.Refused + ", too old to delete"
	case paused == store.ScopeAll:
		return "deleted for everyone once the pause ends"
	}
	return "deleted for everyone"
}
