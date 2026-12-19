package agentguide

// MCPCommentRules is CommentRules in tool terms.
const MCPCommentRules = `Use kata_comment with a stable idempotency_key for lasting findings;
keep live status in work.attention_msg. Correct your comments with kata_edit_comment.
Record an open PR's URL in work.pr_url with kata_set_metadata and attach it as
pr evidence on close. When replacing the URL, clear work.pr_state first or update
both in one patch. The tool with forge access records open (including drafts and
queued PRs), merged, or closed. An open, unmerged PR is unfinished: leave the
issue open, update both attention fields, and set the needs-review label.
`

// MCPClaimRules is ClaimRules in tool terms.
const MCPClaimRules = `Claim with kata_claim and ttl_seconds; renew before expiry using ttl_seconds,
without if_unowned.
`

// MCPContract is the compact bootstrap for clients that have tools and a file
// editor, but no shell. Richer guidance is fetched from kata_skills on demand.
const MCPContract = `Track changes through Kata MCP, not questions, explanations or no-change reviews.

Before writing, follow kata_skills {"name":"identity"} in this session.
Use kata_skills {"name":"workflow"} or {"name":"quickstart"} for examples.
Read the request actor and scope; verify the backend actor. In multi-project
scope use project#ref. Pass project only where allowed; do not guess scope.

If tools are absent, call their kata_load_* loader and refresh.
Search with kata_search; reuse open work or call kata_create with a stable
idempotency_key. Link related work or a parent. Reuse look-alikes; use force_new
for different work. Create only requested work.
Use priority, not p0-p4 or priority: labels.

` + MCPClaimRules + `Keep work.attention and work.attention_msg current. Set work.branch once.
Write only your work.* on open issues. On closed issues ignore work.*
except work.pr_url and work.pr_state. Do not take over sibling work.

` + MCPCommentRules + `

` + MCPCloseRules + `Never call kata_delete or kata_purge without explicit user authorization for
that exact action and issue. Use returned web_url values when linking issues.
`

// MCPCloseRules gives the completion rules in tool terms.
const MCPCloseRules = `Close verified work with kata_close: reason "done", a message of 40+ characters,
and typed evidence. An open child prevents parent closure. Before stopping, close
completed work or update both attention fields.
`
