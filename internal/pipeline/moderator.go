package pipeline

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"log/slog"
	"slices"

	"github.com/hoiung/groupwarden/internal/alert"
	"github.com/hoiung/groupwarden/internal/client"
	"github.com/hoiung/groupwarden/internal/config"
	"github.com/hoiung/groupwarden/internal/ledger"
	"github.com/hoiung/groupwarden/internal/mask"
	"github.com/hoiung/groupwarden/internal/normalise"
	"github.com/hoiung/groupwarden/internal/rules"
	"github.com/hoiung/groupwarden/internal/store"
)

// Daily counters (the admin chat's daily summary reads them).
const (
	// CounterMissingParent counts announcement replies (and secret edits)
	// whose parent secret is not stored.
	CounterMissingParent = "missing_parent_secret"
	// CounterInboxUnreadable counts inbox items that could not be decoded.
	CounterInboxUnreadable = "inbox_unreadable"
	// CounterKeywordOnly prefixes "keyword_only|<community>|<word list>": a
	// post with a keyword from that list that no rule acted on.
	CounterKeywordOnly = "keyword_only|"
)

// Moderator is the Decider used by `run`. It turns each decision into a
// ledger plan written in the decision's transaction: nothing fires until the
// rows are committed.
type Moderator struct {
	Store     *store.Store
	Config    *config.Holder
	Directory *Directory
	Enforcer  *Enforcer
	Log       *slog.Logger
}

// EvaluateIn decides msg as a post in community (the one it was decided in,
// recorded on its evidence copy: the fire-time re-check must not depend on
// the bot still being in the group) against the config in use, and returns
// that config's hash. It reads the config once, so a reload in the middle
// never mixes two configs.
func (m *Moderator) EvaluateIn(msg *client.Message, community string) (rules.Decision, string) {
	cur := m.Config.Current()
	if _, configured := cur.Rules.ModeFor(community); !configured {
		return rules.Decision{}, cur.Hash
	}
	d, _, hash := m.evaluate(msg, community, cur)
	return d, hash
}

func (m *Moderator) evaluate(msg *client.Message, community string, cur *config.Loaded) (rules.Decision, string, string) {
	if community == "" {
		return rules.Decision{}, "", cur.Hash
	}
	d := cur.Rules.Decide(rules.Input{
		Community: community, Fields: msg.Fields, PushName: msg.PushName,
		SenderIsAdmin: m.Directory.IsAdmin(msg.Sender, msg.SenderAlt, community, cur.Rules),
		FromMetaAI:    msg.FromMetaAI,
	})
	return d, community, cur.Hash
}

// Decide records the outcome for one inbox item.
func (m *Moderator) Decide(ctx context.Context, tx *sql.Tx, item Item) error {
	switch ev := item.Event.(type) {
	case *client.Undecryptable:
		if ev.Reason == client.ReasonMissingParentSecret {
			return store.IncrCounter(ctx, tx, day(m.Store.Now()), CounterMissingParent)
		}
		m.Log.Warn("could not decrypt a message", "chat", mask.IDs(string(ev.Chat)), "reason", ev.Reason,
			"detail", mask.IDs(ev.Detail))
		// Stored with the decision (the store has one connection: nothing
		// may write outside this transaction until it ends).
		_, err := store.InsertReport(ctx, tx, store.Report{Kind: string(alert.DecryptError),
			Text: "Could not decrypt a message in " + mask.IDs(string(ev.Chat)) + ": " + mask.IDs(ev.Detail)}, nil,
			m.Store.Now())
		if err == nil {
			m.Enforcer.wake()
		}
		return err
	case *client.Message:
		return m.decideMessage(ctx, tx, ev, item)
	case *client.GroupChange:
		m.Log.Debug("group change", "group", mask.IDs(string(ev.Group)), "joined", len(ev.Joined), "left", len(ev.Left),
			"promoted", len(ev.Promoted), "demoted", len(ev.Demoted))
		return m.Enforcer.OnGroupChange(ctx, tx, ev, m.Store.Now())
	case *client.JoinedGroup:
		info := ev.Info
		info.JID = ev.Group
		m.Directory.Join(info)
		m.Log.Info("bot joined a group", "group", mask.IDs(string(ev.Group)), "reason", ev.Reason,
			"community", mask.IDs(m.Directory.Community(ev.Group, m.Config.Current().Rules)))
	}
	return nil
}

func (m *Moderator) decideMessage(ctx context.Context, tx *sql.Tx, ev *client.Message, item Item) error {
	cur := m.Config.Current()
	d, community, hash := m.evaluate(ev, m.Directory.Community(ev.Chat, cur.Rules), cur)
	if community == "" {
		m.Log.Debug("message in a group that is not moderated", "chat", mask.IDs(string(ev.Chat)))
		return nil
	}
	if d.Action == rules.ActionNone {
		m.Log.Debug("message", "chat", mask.IDs(string(ev.Chat)), "lists", d.Lists, "config", "v"+hash)
		// A keyword no rule acted on goes into the daily summary only.
		for _, list := range d.Lists {
			if err := store.IncrCounter(ctx, tx, day(m.Store.Now()), CounterKeywordOnly+community+"|"+list); err != nil {
				return err
			}
		}
		return m.bannedPost(ctx, tx, ev, item, community, cur, true)
	}
	m.Log.Info("decision", "action", string(d.Action), "rule", d.Rule, "would_have_acted", d.WouldHaveActed,
		"exempt", string(d.Exempt), "community", mask.IDs(community), "chat", mask.IDs(string(ev.Chat)),
		"sender", mask.IDs(string(ev.Sender)), "edit", ev.IsEdit, "comment", ev.IsComment,
		"report_only", item.ReportOnly, "config", "v"+hash)
	// A pause covering removals and bans holds an enforced ban too: the ban is
	// applied once the pause ends if the post still counts (deletes continue
	// unless every action is paused).
	var paused store.Scope
	if d.Action == rules.DeleteRemoveBan && !item.ReportOnly {
		paused = pausedScope(ctx, tx, m.Store)
	}
	p, err := m.messagePlan(ev, item, d, community, cur, paused)
	if err != nil {
		return err
	}
	w, err := ledger.Write(ctx, tx, p, m.Store.Now())
	if err != nil {
		return err
	}
	if w.LinksMoved > 0 {
		// Their entry's row was purged since: it now links this ban's row.
		m.Log.Info("ban list entry kept; its link moved to this ban's row", "trigger", p.Trigger,
			"target", mask.IDs(p.Target.Key()), "links_moved", w.LinksMoved)
	}
	if w.Queued > 0 || len(w.ReportIDs) > 0 {
		m.Enforcer.wake()
	}
	if d.Action == rules.DeleteRemoveBan {
		return nil // the rule's own plan deletes it (or it is too old to)
	}
	// A log rule or a watch-only match reported it; the post of a banned
	// member is still deleted. A watch-only match showed the post with its
	// copy; a log rule's report is only counted in the daily summary, so the
	// post is kept and shown as one no rule matched.
	return m.bannedPost(ctx, tx, ev, item, community, cur, logOnly(p))
}

// logOnly reports whether p's reports are all a log rule's, which the admin
// chat never shows on their own (they are counted in the daily summary).
func logOnly(p ledger.Plan) bool {
	return !slices.ContainsFunc(p.Reports, func(r store.Report) bool { return r.Kind != ledger.KindLog })
}

// bannedPost deletes a post when its sender is banned in community and it is
// in enforce mode, unless a rule's own plan already deletes it: a post sent
// after the ban and before the sweep removes them, or after they rejoined and
// before their removal, whether or not a log rule or a watch-only rule matched
// it. A ban a pause holds does not count until it is applied: the pause may
// be the breaker's, held because a rule may be misfiring, and the ban may
// still fail. The removal is the sweep's or the join's. With keep (no report
// showed the post in the admin chat), a delete newly planned also keeps a copy
// of the post and shows it there (keepBannedPost); the ledger row and a log
// line record the delete.
func (m *Moderator) bannedPost(ctx context.Context, tx *sql.Tx, ev *client.Message, item Item, community string,
	cur *config.Loaded, keep bool) error {
	if item.ReportOnly || ev.TargetID == "" || !enforced(cur.Rules, community) {
		return nil
	}
	// By every address the bot knows: a post sent without the number of
	// someone banned by number is theirs too.
	member, err := Identify(ctx, m.Directory, m.Store, tx, client.MemberOf(ev.Sender, ev.SenderAlt))
	if err != nil || member.Key() == "" {
		return err
	}
	ban, banned, err := store.FindBan(ctx, tx, member.IDs(), community)
	if err != nil || !banned {
		return err
	}
	if m.Directory.IsAdmin(member.LID, member.Phone, community, cur.Rules) {
		m.Log.Info("post by a banned member who is a current admin; not deleted", "community", mask.IDs(community),
			"chat", mask.IDs(string(ev.Chat)), "sender", mask.IDs(member.Key()))
		return nil
	}
	// The delete names the member as the ban does: a ban still keyed by the
	// phone number (its LID not found yet) is matched here through the post's
	// other address, so the executor's check before sending finds it by the
	// row's own target, whatever else the bot has recorded by then.
	target := member
	if ban.LID == "" {
		target = client.MemberOf(client.JID(ban.Member))
	}
	at := item.TargetTime
	if at.IsZero() {
		at = ev.Time
	}
	p := ledger.Plan{Trigger: store.BannedPostTrigger + ev.ID, Target: target, ConfigHash: cur.Hash,
		Reason: "a post by a banned member", Intents: []ledger.Intent{{Action: store.ActRevoke, Chat: ev.Chat,
			Community: community, Enforce: true, Address: ev.Sender, MsgID: ev.TargetID, MsgTime: at}}}
	w, err := ledger.Write(ctx, tx, p, m.Store.Now())
	if err != nil {
		return err
	}
	attrs := []any{"community", mask.IDs(community), "chat", mask.IDs(string(ev.Chat)), "sender", mask.IDs(member.Key())}
	if w.Queued == 0 {
		// An edit of a post whose delete is already planned or sent.
		m.Log.Debug("post by a banned member; its delete is already planned", attrs...)
		return nil
	}
	m.Log.Info("post by a banned member; delete planned", attrs...)
	if keep {
		if err := m.keepBannedPost(ctx, tx, ev, member, community, cur); err != nil {
			return err
		}
	}
	m.Enforcer.wake()
	return nil
}

// messagePlan turns a message decision into its ledger plan. An enforced
// match deletes the message (by the original's ID for an edit), removes the
// sender from every group the ban covers and bans them. A watch-only match,
// or a message too old to act on, records the same rows in shadow. An exempt
// sender or a log rule is reported only. paused is the scope of the pause in
// force ("" none): it holds the ban, and its actions wait for [Resume].
func (m *Moderator) messagePlan(ev *client.Message, item Item, d rules.Decision, community string, cur *config.Loaded,
	paused store.Scope) (ledger.Plan, error) {
	member := m.Directory.Complete(client.MemberOf(ev.Sender, ev.SenderAlt))
	evidence, err := m.evidence(ev, community, cur)
	if err != nil {
		return ledger.Plan{}, err
	}
	p := ledger.Plan{Trigger: ev.ID, Target: member, Rule: d.Rule, ConfigHash: cur.Hash, Evidence: evidence}
	where := CommunityLabel(cur.Config, community)
	targetTime := item.TargetTime
	if targetTime.IsZero() {
		targetTime = ev.Time
	}
	act := d.Action == rules.DeleteRemoveBan || d.WouldHaveActed
	enforce := d.Action == rules.DeleteRemoveBan && !item.ReportOnly
	if act && member.Key() == "" {
		// WhatsApp gave the sender an address that is neither a LID nor a
		// phone number: the post is still deleted (that needs only the chat,
		// the author's address and the message), but the ban list cannot
		// hold the sender, so nobody is removed or banned and the admins are
		// told to do it by hand.
		addr := mask.IDs(string(ev.Sender))
		m.Log.Warn("rule matched a sender the bot cannot remove or ban", "rule", d.Rule, "enforce", enforce,
			"chat", mask.IDs(string(ev.Chat)), "sender", addr)
		p.Reason = "the sender has no address the bot can remove or ban"
		rep := store.Report{Kind: ledger.KindUnaddressable, Priority: true, Community: community,
			Text: fmt.Sprintf("Rule %s matched a post in %s, but the sender's address (%s) is not one the bot can "+
				"remove or ban: reported only. Delete it by hand if it is spam.", d.Rule, where, addr)}
		if enforce {
			p.Intents = []ledger.Intent{{Action: store.ActRevoke, Chat: ev.Chat, Community: community, Enforce: true,
				Address: ev.Sender, MsgID: ev.TargetID, MsgTime: targetTime}}
			deleted, action := "the post is deleted", "deleted for everyone; the sender cannot be removed or banned"
			if paused == store.ScopeAll {
				deleted = "the post is deleted once the pause ends"
				action = "none yet: delete once the pause ends; the sender cannot be removed or banned"
			}
			rep.Text = fmt.Sprintf("Spam in %s matched rule %s: %s, but the sender's address (%s) is not one the bot "+
				"can remove or ban. Remove them by hand.", where, d.Rule, deleted, addr)
			rep.Action = action
		}
		p.Reports = []store.Report{rep}
		return withShowAttachment(p), nil
	}
	if act {
		banIn := d.BanIn
		if len(banIn) == 0 { // a watch-only match: the ban it would have made
			banIn = cur.Rules.BanTargets(community)
		}
		p.Intents = []ledger.Intent{{Action: store.ActRevoke, Chat: ev.Chat, Community: community, Enforce: enforce,
			Address: ev.Sender, MsgID: ev.TargetID, MsgTime: targetTime}}
		removals, spared := m.Enforcer.Removals(member, banIn, ev.Chat, cur.Rules)
		if slices.Contains(spared, community) {
			// An admin's post is never actioned where they are an admin (an
			// enforced match was already turned into an exempt report by the
			// rules). An admin only in another community is removed and
			// banned here; the sweep reports them there.
			p.Intents = nil
			p.Reports = []store.Report{{Kind: ledger.KindExempt, Community: community,
				Text: fmt.Sprintf("Rule %s matched a post in %s by an admin: reported only.", d.Rule, where)}}
			return withShowAttachment(p), nil
		}
		for _, r := range removals {
			r.Enforce = r.Enforce && enforce
			r.MsgTime = targetTime
			p.Intents = append(p.Intents, r)
		}
		p.Ban, p.BanEnforce, p.BanCommunity = BanScopes(cur.Rules, community), enforce, community
		p.BanHeld = enforce && paused != ""
	}
	switch {
	case enforce:
		p.Reason = "spam post (rule " + d.Rule + ")"
		buttons := []string{ledger.ButtonUndo}
		// The pause may be one that lifts by itself (Telegram accepting the bot
		// again) or one an admin lifts with [Resume], so the text says only
		// that the action waits for it to end.
		text := fmt.Sprintf("Spam in %s matched rule %s: the post is deleted and the sender removed and banned.", where, d.Rule)
		action := ""
		switch paused {
		case store.ScopeRemoveBan:
			text = fmt.Sprintf("Spam in %s matched rule %s: the post is deleted. Removals and bans are paused, so the "+
				"sender is removed and banned once the pause ends, if the config then still acts on this post.", where, d.Rule)
			action = "deleted for everyone; removal and ban once the pause ends"
		case store.ScopeAll:
			text = fmt.Sprintf("Spam in %s matched rule %s. Every action is paused, so the post is deleted and the "+
				"sender removed and banned once the pause ends, if the config then still acts on this post.", where, d.Rule)
			action = "none yet: delete, removal and ban once the pause ends"
		}
		p.Reports = []store.Report{{Kind: ledger.KindAction, Community: community, Buttons: buttons, Text: text, Action: action}}
	case act && item.ReportOnly:
		p.Reason = "too old to act on (older than act_on_replay_max_age)"
		p.Reports = []store.Report{{Kind: ledger.KindWouldHaveActed, Community: community,
			Text: fmt.Sprintf("Spam in %s matched rule %s, but the message is older than act_on_replay_max_age: reported only.", where, d.Rule)}}
	case act:
		p.Reason = "watch-only rule (rule " + d.Rule + ")"
		p.Reports = []store.Report{{Kind: ledger.KindWouldHaveActed, Community: community, Buttons: []string{ledger.ButtonBan},
			Text: fmt.Sprintf("Would have acted in %s: rule %s matched but is watch-only.", where, d.Rule)}}
	case d.Exempt != "":
		p.Reports = []store.Report{{Kind: ledger.KindExempt, Community: community,
			Text: fmt.Sprintf("Rule %s matched a post in %s by %s: reported only.", d.Rule, where, exemptWho(d.Exempt))}}
	default:
		p.Reports = []store.Report{{Kind: ledger.KindLog, Community: community,
			Text: fmt.Sprintf("Rule %s matched a post in %s (report only).", d.Rule, where)}}
	}
	return withShowAttachment(p), nil
}

// withShowAttachment gives the post's own report [Show attachment] when its
// attachment is being saved: whatever the report's kind, the attachment is
// posted under it and taken down after report.attachment_show_hours, and the
// button posts it again while the evidence copy is kept. A log rule's report
// is only counted in the daily summary, so it has no message to carry it.
func withShowAttachment(p ledger.Plan) ledger.Plan {
	if p.Evidence == nil || p.Evidence.MediaState != store.MediaPending {
		return p
	}
	for i := range p.Reports {
		if ledger.ShowsAttachment(p.Reports[i].Kind) {
			p.Reports[i].Buttons = append(p.Reports[i].Buttons, ledger.ButtonShowAttachment)
		}
	}
	return p
}

func exemptWho(e rules.Exemption) string {
	if e == rules.ExemptMetaAI {
		return "Meta AI"
	}
	return "an admin"
}

// evidence builds the evidence copy: every field as sent with its matching
// view, the normalised text, and the attachment's description (downloaded
// later, never delaying the delete; recorded by type, name and size only when
// it declares a size over evidence.max_attachment_mb). A declared size is the
// sender's claim, so a smaller or missing one only means the download is
// tried, and the download itself stops at the limit (action.MediaFetcher).
func (m *Moderator) evidence(ev *client.Message, community string, cur *config.Loaded) (*store.Evidence, error) {
	return newEvidence(ev, community, cur.Config.Evidence.MaxAttachmentMB)
}

// newEvidence is Moderator.evidence for a post of community, with
// evidence.max_attachment_mb maxMB.
func newEvidence(ev *client.Message, community string, maxMB int) (*store.Evidence, error) {
	fields, err := json.Marshal(ev.Fields)
	if err != nil {
		return nil, fmt.Errorf("evidence fields: %w", err)
	}
	norm := make([]string, len(ev.Fields))
	for i, f := range ev.Fields {
		norm[i] = normalise.Base(f.Text)
	}
	normJSON, err := json.Marshal(norm)
	if err != nil {
		return nil, fmt.Errorf("evidence text: %w", err)
	}
	e := &store.Evidence{Chat: string(ev.Chat), Community: community, Sender: string(ev.Sender), SenderAlt: string(ev.SenderAlt),
		PushName: ev.PushName, MsgID: ev.ID, TargetID: ev.TargetID, MsgTime: ev.Time, Fields: string(fields),
		Normalised: string(normJSON)}
	if md := ev.Media; md != nil {
		e.MediaKind, e.MediaMime, e.MediaName, e.MediaSize = md.Kind, md.MimeType, md.FileName, md.Size
		limit := uint64(maxMB) << 20 // #nosec G115 -- the schema bounds it to 1..50
		if md.Size > limit {
			e.MediaState = store.MediaTooLarge
		} else {
			e.MediaState, e.MediaRaw = store.MediaPending, md.Raw
		}
	}
	return e, nil
}
