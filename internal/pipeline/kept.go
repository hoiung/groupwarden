package pipeline

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"

	"github.com/hoiung/groupwarden/internal/client"
	"github.com/hoiung/groupwarden/internal/ledger"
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
func (a *Admin) keepCopy(ctx context.Context, tx *sql.Tx, m client.Member, p store.Post, in ledger.Intent, actor string,
	paused store.Scope) error {
	if p.Kept == "" {
		return nil
	}
	if done, err := store.KeptCopyExists(ctx, tx, ledger.KindAdminBanPost, p.Chat, p.MsgID); err != nil || done {
		return err
	}
	var k kept
	if err := json.Unmarshal([]byte(p.Kept), &k); err != nil {
		return fmt.Errorf("read the kept post %s: %w", p.MsgID, err)
	}
	msg := &client.Message{Chat: client.JID(p.Chat), Sender: client.JID(p.Sender), SenderAlt: client.JID(p.SenderAlt),
		PushName: k.PushName, ID: p.MsgID, TargetID: p.MsgID, Time: p.ServerTime, Fields: k.Fields, Media: k.Media}
	e, err := newEvidence(msg, in.Community, a.Config.Current().Config.Evidence.MaxAttachmentMB)
	if err != nil {
		return err
	}
	e.Subject = m.Key()
	if e.MediaKind != "" {
		e.MediaState, e.MediaRaw, e.MediaError = store.MediaFailed, nil, attachmentNotKept
	}
	now := a.Store.Now()
	id, err := store.InsertEvidence(ctx, tx, *e, now)
	if err != nil {
		return err
	}
	_, err = store.InsertReport(ctx, tx, store.Report{Kind: ledger.KindAdminBanPost, Community: in.Community,
		Subject: m.Key(), EvidenceID: id, Text: "Banned in the admin chat by " + actor + ": a post of theirs, as the bot kept it.",
		Action: keptAction(in, paused)}, nil, now)
	return err
}

// keptAction is a kept copy's "Action:" line: what the ban did about the post.
func keptAction(in ledger.Intent, paused store.Scope) string {
	switch {
	case !in.Enforce:
		return "none: the community is in shadow mode, so the post stays"
	case in.Refused != "":
		return "none: " + in.Refused + ", too old to delete"
	case paused == store.ScopeAll:
		return "deleted for everyone once the pause ends"
	}
	return "deleted for everyone"
}
