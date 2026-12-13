# SST3 Solo Workflow

## 5-Stage Solo Workflow Model

**Your Role**: Orchestrate research/review via subagent swarms; implement directly. See `../dotfiles/SST3/workflow/WORKFLOW.md` for full 5-stage workflow.

**Default: PLANNING MODE** — execute only when user says "work on #X" / "implement this". No file changes, no commits in planning mode. When unclear, ask.

**Required reading**:
1. `../dotfiles/SST3/standards/STANDARDS.md` (every session)
2. `../dotfiles/SST3/standards/ANTI-PATTERNS.md` (every session — the documented failure modes you must not repeat)
3. `{repository-name}/CLAUDE.md` (every session - replace with repo root)

**Critical behavioural rules** (full detail in STANDARDS.md + ANTI-PATTERNS.md):
- **GREP BEFORE WRITING/CODING**: before creating ANY new file, rule, memory, helper, hook, harness, function, class, component, workflow, process, design, or piece of logic — grep relevant directories with multiple synonyms. Update existing in place if found. New files only after grep confirms nothing exists. (AP #10)
- **Subagents** (AP #14): Use subagents for big, independent pieces of work and brief each one precisely; do work you can finish in a handful of tool calls yourself. A second pass from a different angle than the first stays. The main agent checks every finding against source before acting, and records how each claim was proved.
- **AP #9 Single-Source Edits**: every edit to a multi-research artefact must integrate ALL relevant sources in the same pass. Never apply one in isolation.
- **AP #11 Stopping vs Applying**: when an audit surfaces a documented violation, RUN the full process (false-positive sweep then apply). Don't stop to ask permission for fixes the standards already mandate. Don't apply without the sweep.
- **AP #12 No Observability**: every component needs structured logs, metrics, and audit trails AT WRITE TIME. Not after the first incident.
- **AP #13 "Proceed" ≠ "Bypass Process"**: when the user says okay / proceed / yes / go ahead, that means **proceed using the full standard process** — not skip the sweeps, gates, Ralph reviews, or guardrails. User authorisation never bypasses workflow.
- **AP #17 Keep Going Until Done** (STANDARDS.md "Keep Going Until Done"): do NOT stop mid-work to ask permission, wait for user confirmation, or "check in". Phase checkpoints post a comment to the Issue and CONTINUE. Stop ONLY for: (a) the context floor (**Handover at** below), (b) an irreversible destructive action needing user consent (force-push, `rm -rf`, `DROP TABLE`, branch deletion, overwrites of uncommitted work), (c) genuinely stuck after investigation, (d) task complete.
- **AP #16 Monitor, Don't Fire-and-Forget** (STANDARDS.md "Monitor, Don't Fire-and-Forget"): every script / command / subprocess / test / deployment / commit / push you launch must be verified end-to-end; "Started" is not "done". A `run_in_background` command notifies you when it exits: read its output then. Use Monitor only to wait for a condition while it runs.
- **AP #18 Sample Invocation Validates Workflow** (`../dotfiles/SST3/standards/stage-4/ap18-workflow-tier.md`): for a change to a multi-step pipeline, orchestration, CLI wiring or cross-module argument passing, run the real entry point on a small real input (the repo's recipe: `../dotfiles/SST3/reference/ap18-workflow-tier-reference.md`) BEFORE closing.
- **Rendered pages are pictured and read** (canonical: STANDARDS.md "Three-Tier Testing Framework" Run procedure step 3): a change a person sees rendered is not done until every touched page is pictured at each declared viewport, a moving page also by its film sheets and reduced-motion still (`shoot.py --film`), and each picture Read; the `sst3-page-review` hook enforces it.
- **Test only what the change touches** (operator rule 2026-11-15; canonical: STANDARDS.md "Which tests get built, and which get run"): at every gate run and wait on only the tests that cover the files the change touches. Before a test run or push of over 5 minutes, say what will run, how long, and how much of it covers the change.
- **Other live sessions** (operator rule 2026-12-13; canonical: STANDARDS.md "Other live sessions"): when your work touches another live session's work, or you add or update a general tool or harness it can use, tell that session (`SendMessage`) the same turn, and answer what it sends.
- **Per-Stage Feedback Capture** (canonical: STANDARDS.md §Per-Stage Feedback Capture). Write `dotfiles/SST3-metrics/leader-feedback/feedback-<repo>-<issue>.md` `## Stage N` block at each `/Leader` stage close. For a NEW file, copy the write-time template `dotfiles/SST3/templates/leader-feedback-template.md`; never hand-roll the structure.

**STOP if**: No GitHub Issue exists. Create Issue using `../dotfiles/SST3/templates/issue-template.md`.

### Solo Workflow Overview

**Context**: read the injected `SST3 CONTEXT GAUGE` line
**Content Budget**: `/Leader` stages load per-stage subsets via `load-stage-rules.sh`
**Handover at**: ~50% remaining — on long/multi-phase work the agent writes the handover and stops with `Needs you: /compact`, then continues after the compact; never operate below 50% remaining (near-completion exemption: ~2-3 turns from done at ~51% → finish; STANDARDS.md "Keep Going Until Done").
**Issue Header**: `## Solo Assignment (SST3 Automated)`
**Branch**: `solo/issue-{number}-{description}` (commit per file, no PR)
**Merge**: Direct merge to main after Ralph Review passes (BEFORE user review - protects work)

### Execution Guardrails (Built-in)

Pre-start read (CLAUDE.md + STANDARDS.md + Issue) → phase checkpoints (post and continue; handover per **Handover at** above) → post-compact re-read → verification loop until clean → user-review-checklist.md.

### Branch Safety (CRITICAL — DO NOT VIOLATE)

**Worktree-per-agent is the canonical Stage-4 isolation model (dotfiles#488 Fix-A).** A git clone has exactly one working dir, one HEAD, one index — so a second concurrent agent's `git checkout -b` moves the first agent's HEAD and muddles its implementation. Before any code edit, a Stage-4 implementing agent MUST **work in a worktree**: call the `EnterWorktree` tool (named `solo/issue-{N}-{desc}`) to get an isolated worktree on its own solo branch, instead of a bare `git checkout -b solo/...` in the shared clone. This instruction lives HERE (CLAUDE.md / memory) because the `EnterWorktree` tool only activates when "worktree" is explicitly directed by the user **or in CLAUDE.md / memory** — a slash-command-only instruction would leave the tool inert. `.claude/commands/Leader.md` Stage-4 step 2.5 and `.claude/commands/SST3-solo.md` "Before Starting Work" reference this anchor. **Worktree dep setup (dotfiles#516 AC 4.2):** immediately after EnterWorktree, run `bash "$HOME/DevProjects/dotfiles/scripts/setup-worktree-deps.sh"` to symlink `.venv` / `node_modules` from the parent clone (a uv repo gets its own `.venv`) and copy a gitignored `.env` (else first-commit hooks fail), and use paths inside the worktree for all file ops (absolute for Edit/Write) — canonical-clone absolute paths silently no-op when CWD is in the worktree.

- **NEVER switch branches** (`git checkout main`, `git checkout -b`, `git switch`), since a switch moves the HEAD your work sits on — this remains the in-worktree invariant: it is correct *inside* an isolated worktree (commit + push to that worktree's solo branch only).
- **Always commit and push to the CURRENT worktree's solo branch** — it gets merged later via the recursion-safe remote fast-forward procedure (NEVER a shared-tree `git checkout main`, which moves the HEAD of every agent sharing that clone — see Leader.md Gate 2 / AC 1.3).
- If you need something from main, **ask the user** — do NOT switch yourself.
- The only branch creation is the `EnterWorktree` solo branch at the START of work; `ExitWorktree action:keep` until the push is confirmed landed, then `action:remove`.
- **Runtime backstop (dotfiles#490)**: a Claude Code PreToolUse hook — canonical `claude/hooks/sst3-branch-guard.sh`, installed user-scope by `scripts/install.sh`, wired in `claude/settings.json` `hooks.PreToolUse` — deterministically intercepts a Bash branch *switch-to-existing / non-`solo/*` create* **before it executes**, so this rule is enforced, not prose-only (STANDARDS.md:30 "not honor system"). It blocks (exit 2, overrides `permissions.allow`) in a repository under `~/DevProjects` or a worktree of one and allows a throwaway one elsewhere; reversible: remove the `hooks` block or set `disableAllHooks`. Tests: `claude/hooks/tests/test_branch_guard.sh`.

### Command Interface

- `/start` — list repos, prompt selection, load CLAUDE.md, WAIT for task.
- `/SST3-solo` — load STANDARDS.md + repo CLAUDE.md, prompt for task, execute with guardrails.
- `/handover` — pre-compact: write a structured AI-to-AI handover to `~/handover/handover_<slug>_<date>.md` + point `~/handover/current-task-<repo>.txt` at it, so post-compact resume loses no context (detail: `../dotfiles/.claude/commands/handover.md`).

Handover template: `../dotfiles/SST3/templates/chat-handover.md` (post checkpoint to Issue FIRST).

## External Research References

**Location**: `docs/research/` in project root
**Check BEFORE external research**: Existing research references
**Capture AFTER research**: If 3+ external resources found, create/update research reference
See: `../dotfiles/SST3/reference/research-reference-guide.md` for complete guide

## Quality Standards

**See STANDARDS.md** — Never Assume (read source before concluding), Fix Everything (no scope/language excuses, no priority deferrals), Critical Thinking (challenge with evidence). Only valid skip reasons: a confirmed false positive (document why), or a RARE EDGE CASE recorded per the Ralph rule below.

**Voice Content Protection** — when editing operator-voice prose (CV, LinkedIn, cover letters, blogs): wrap in `<!-- iamhoi --> ... <!-- iamhoiend -->`. Canonical rules in `../dotfiles/SST3/standards/STANDARDS.md` "Voice Content Protection" + AP #15. Single source of truth for banned words: `../dotfiles/SST3/scripts/voice_rules.py`. (#406 F3.8 dedup.)

## Ralph Review Loop (required)

**Subagents are PLANNING ONLY** - they review, they do NOT write code. The one exception: the Ralph escalation fix agent (`ralph-fixer`). Roles: `../dotfiles/SST3/workflow/WORKFLOW.md` (top).

**Flow**: Implement → Verification Loop → preflight script → Sonnet → Opus → Verification Loop → **Merge to main** → User Review

| Step | Model | Purpose | Invocation |
|------|-------|---------|------------|
| Preflight | script | Mechanical checks: reviewed tree and SHA, net-new doc-lint / doc-link findings, `#<issue>` on every commit, no temp file or debug statement | `bash $SST3/ralph-preflight.sh <worktree> <sha> <issue>` (`$SST3`: Leader.md "SST3 script path") — exit 0 before Sonnet is dispatched |
| Sonnet | `sonnet` (required) | Surface and logic checks | `Agent(model=sonnet, subagent_type=ralph-review, run_in_background=false, prompt="Review per SST3/ralph/sonnet-review.md...")` |
| Opus | `opus` (required) | Deep analysis | `Agent(model=opus, subagent_type=ralph-review, run_in_background=false, prompt="Review per SST3/ralph/opus-review.md...")` |

**On FAIL any tier**: follow `../dotfiles/SST3/standards/stage-4/ralph-review.md` (what fails a tier, the fix cycles, the one fix agent, STOP, GAPs and RARE EDGE CASEs). Signal the counter: `--restart` at each fix cycle, `--escalate` when the fix agent is dispatched; unsignalled, the count stays 0.
**On PASS of both tiers**: Verification Loop (Gate 1), then merge to main (protects work), then user review

**Checklists**: `../dotfiles/SST3/ralph/`

## Quick Reference

### 5-Stage Workflow (ORDER-DEPENDENT — no skipping, no reordering)
```
Stage 1: Research — subagent swarm → main agent writes /tmp (findings + gaps + plan)
Stage 2: Issue Creation — main agent from /tmp, illustrations, phase checkpoints, quality mantras verbatim
Stage 3: Triple-Check — subagents verify scope vs audit = 100%, chat history, dead code
Stage 4: Implementation — main agent implements, Verification Loop, Ralph Review, merge, user-review-checklist
Stage 5: Post-Implementation Review — subagent swarm: wiring, goal alignment, quality scan, regression tests + completeness gate (Layer A + Layer B: `../dotfiles/SST3/standards/stage-5/post-implementation-review-procedure.md` step 7a)
```

### Solo Execution Checklist (Stage 4)
```
## Working on Issue #X
Read CLAUDE.md, STANDARDS.md, Issue
Enter isolated worktree: call EnterWorktree tool named solo/issue-{X}-{description}
Execute phase 1, commit per file, push, post checkpoint
Execute phase 2, commit per file, push, post checkpoint
...
Run verification loop until clean (overengineering, reuse, duplication, fallbacks, wiring, regression, quality, pages pictured and read)
Run Ralph Review (preflight script → Sonnet → Opus), then the verification loop again
Merge to main (BEFORE user review - protects work, check for conflicts first)
Post user-review-checklist.md (from TEMPLATE, ALL sections mandatory)
User reviews and approves
Post closing-summary comment (sentinel <!-- sst3-closing-summary --> on its own line; C18 gate — the final comment closing agents forget)
Cleanup branch, close Issue
```

### Emergency Procedures
- **Context overflow**: Create handover immediately
- **Stuck**: Re-read Issue, identify blocker, post to Issue
- **User compact**: Read the handover file in full (if `~/handover/current-task-<repo>.txt` present) + re-read the active `/Leader` stage section line-by-line + CLAUDE.md, STANDARDS.md, Issue last comment — a pre-compact read does not count; post-compact memory is diluted.

### MCP Configuration (Global)
- **Location**: `~/.claude.json` (user scope)
- **Verify**: Run `claude mcp list` or `/mcp` inside Claude Code
- **Wrapper-lane (Issue #445; #447 Phase 6+8 expansion)**: Stateless, request-scoped bash wrappers — no daemon, no SQLite, no persistent graph. Invoked via scripts in `dotfiles/SST3/scripts/`, family-prefixed plus cross-cutting. Family-prefixed: Phase A (code): `sst3-code-{status,update,search,callers,callers-transitive,callees,subclasses,impact,large,review,config,coverage,orphans,entry-points,untested-py,secrets,cross-lang,shell,recent-changes,at-ref}.sh`. Phase A-security: `sst3-sec-{subprocess,deserialize,secret-touchpoints,input-sources}.sh`. Phase A-dep: `sst3-dep-{list,usage,blast-radius,cve}.sh`. Phase B (doc): `sst3-doc-{lint,links,yaml,frontmatter,toc}.sh`. Phase C (sync): `sst3-sync-{related-code,tool-eviction,doc-to-code}.sh`. Cross-cutting: `sst3-check.sh` (Phase D Layer-2 orchestrator, also exposes the `/sync-check` skill) + `sst3-self-test.sh` (wrapper-lane regression gate) + `sst3-bash-utils.sh` (shared self-bootstrap helper) + `sst3-test-vacuity.sh` (pre-Ralph vacuous-assertion + allowlist-overreach GATE, #567). Inner engines: `ast-grep` + `ripgrep` + `git` + `coverage.py` + `jq` + `markdownlint-cli2` + `lychee` + `yamllint` + `shellcheck` + `python3` + `pip-audit` + `cargo audit` + `npm audit`. See `../dotfiles/docs/guides/code-query-playbook.md` for the operational guide. **Workflow wiring (#484 W6.1/W6.3)**: the CODE lane is `graph_applicable`-gated (code-SEED); the DOC lane (`sst3-doc-*`) is diff-triggered on `*.md`/frontmatter regardless of `graph_applicable` (the doc checks in `ralph-preflight.sh` + WORKFLOW.md Stage 1); the SYNC lane (`sst3-sync-*`) is diff-triggered on `docs/research/*` frontmatter changes (Ralph sonnet sync-lane checkbox). **SEC lane (`sst3-sec-*`) + DEP lane (`sst3-dep-*`) — WIRED, shape-gated (#507)**: `sst3-check.sh --sec/--dep --strict` (exit 2 = could not look, never clean); which shapes run, skip clean or skip as could-not-look, and where each lane fires: STANDARDS.md "Security & Dependency Audit Gate"; AP #27.
- **Guide**: `../dotfiles/docs/guides/mcp-configuration.md`
- **Tool Selection**: See `../dotfiles/SST3/reference/tool-selection-guide.md`

### MCP Tools
- **Checkboxes**: `mcp__github-checkbox__update_issue_checkbox(issue_number, checkbox_text, evidence)`
- **Frontend**: Chrome DevTools MCP — guide `../dotfiles/docs/guides/chrome-devtools-mcp.md`, screenshots → `../screenshots/`; a page review takes its pictures with `/design-fidelity shoot` (saved files, then Read: the `sst3-page-review` hook counts those, not an inline MCP screenshot)
- **Frontend fallback (no MCP)**: `playwright` Python lib — guide `../dotfiles/docs/guides/playwright-fallback.md`. Use when chrome-devtools MCP tools don't surface this session (it is on in every launch folder; when they are missing, the guide gives the fix: a `/mcp` reconnect or a restart) or it is switched off around a secret paste; or for cheap re-runnable AP #18 regression scripts; page-review pictures: `/design-fidelity shoot`
- **GitHub Issues**: issue_write, add_issue_comment, search_issues, get_file_contents, create_pull_request

### Google Drive Sync Conflicts
Edit fails with "File has been unexpectedly modified" → copy to `C:/temp/`, edit copy, copy back. See `../dotfiles/docs/guides/google-drive-sync.md`.

### Append vs Extend (authoring guidance for the project-specific section below)

> About to add a paragraph to `## Project-Specific Notes` (below the boundary) or to any other CLAUDE.md section? **First check whether an existing `docs/<area>.md` is the right home** — extend the destination and leave a one-line pointer here. Appending to CLAUDE.md is the **last resort**, not the default. (Rationale: every CLAUDE.md line costs tokens on every future session; one consumer's CLAUDE.md was trimmed 58k→28k after WHY-prose accumulation — the repo is named in dotfiles#565, not here, because this line sits ABOVE the boundary marker and is published verbatim to the public consumers. Full rule: `../dotfiles/SST3/standards/STANDARDS.md` "Append vs Extend Rule".)

---
<!-- ============================================================== -->
<!-- ⚠️ DO NOT MODIFY OR DELETE ANYTHING ABOVE THIS LINE ⚠️ -->
<!-- ============================================================== -->
<!-- All content ABOVE is SST3 standard managed by dotfiles issues -->
<!-- Modifications require dotfiles repository SST3 issue approval -->
<!-- Project-specific configuration begins BELOW this boundary -->
<!-- ============================================================== -->

# Project-Specific Configuration

## Project Overview

groupwarden is a self-hosted anti-spam moderator for WhatsApp Communities. It runs as a linked device on a dedicated number, reads every group it is in, and applies the deployer's combination rules (keywords plus link and other signals). A matched post is deleted, its sender removed and banned from every moderated group, and the admins are told in a private Telegram group. There are no warning tiers.

## Technology Stack

- Language: Go (version in `go.mod`)
- WhatsApp client: `go.mau.fi/whatsmeow`, pinned to one pseudo-version and only ever behind `internal/client`
- Storage: SQLite through `modernc.org/sqlite` (pure Go, no cgo)
- Config: YAML (`go.yaml.in/yaml/v3`, unknown keys rejected)

## Repository Structure
```
groupwarden/
├── cmd/groupwarden/        # the CLI (`groupwarden help` lists every command)
├── internal/
│   ├── client/             # Adapter interface + types; whatsmeow/ is the only whatsmeow importer
│   ├── app/                # supervisor, Build (the bot's wiring), health rule, heartbeat, admin controls
│   ├── pipeline/           # inbox worker, group directory, moderator, admin actions
│   ├── rules/ normalise/   # rule compilation and matching
│   ├── ledger/ action/     # decision transactions, outbox executor
│   ├── reconcile/          # coverage sweep, auto-join, banned members present
│   ├── telegram/ alert/    # the admin chat
│   ├── config/ configsync/ # config parsing, reload, the config sync
│   ├── store/ backup/      # groupwarden.db; nightly encrypted backup and restore
│   └── corpus/ mask/       # labelled samples; masking IDs in logs
├── deploy/                 # systemd units, install.sh (+ its tests), Dockerfile
├── docs/                   # architecture, config, deploy, runbook, research
├── schema/ examples/       # config JSON Schema; example config
├── tests/corpus/           # public synthetic corpus
├── .claude/skills/         # the spam-intake skill
├── scripts/                # vendored SST3 scripts (managed by propagation, never hand-edit)
└── .github/workflows/      # ci.yml + vendored scan workflows
```

Package detail: `docs/architecture.md`.

## Development Setup
```bash
git clone https://github.com/hoiung/groupwarden.git
cd groupwarden
go build ./...
pre-commit install --hook-type pre-commit --hook-type pre-push --hook-type commit-msg
```

## Project Standards

### Code Quality
- Formatter: `gofmt`
- Linters: `go vet`, `staticcheck`, `gosec`, `govulncheck` (all run in `.github/workflows/ci.yml`)

### Testing
```bash
go test -race ./...
go test -race -run 'TestName' ./internal/...
```

### Git Workflow
- Branch naming: `solo/issue-[number]-description`
- Commit format: `type: description (#issue)`

## Project-Specific Notes

- **Public repo.** Fixtures are synthetic only: phone numbers in the +44 7700 900xxx range and IDs with the `99999000000` prefix, each listed exactly in `.secret-pii-allowlist`. Never commit a real number, JID, community name, deployment host or the deployer's private config repo name.
- **Secret scanner.** A word like `token`, `secret` or `password` directly followed by `=` or `:` is flagged; build token-shaped test strings at run time. Device JIDs (`user:N@server`) read as email addresses; build them in code.
- **whatsmeow.** Upgrade only by changing the pin in `go.mod` deliberately; nothing outside `internal/client/whatsmeow` imports it.
- **Exit codes.** Config errors exit 1; fatal WhatsApp states (logged out, banned, outdated client) exit 78 so systemd does not restart into them.
