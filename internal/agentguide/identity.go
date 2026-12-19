package agentguide

const identityTopology = `A local workspace uses one local store; direct remote access uses the remote
store; a federated spoke retains its own replica and hub transport credential.
CLI credentials belong to the CLI process, sidecar credentials to the MCP
sidecar, and the mounted MCP client sends its bearer to the daemon. The spoke
daemon owns its hub credential. Check each relevant endpoint's actor. On a
push-enabled spoke inspect timed_claim_actor in status for an existing issue
when reported; absence does not establish the hub actor.

On mismatch, failed authentication, unavailable endpoint or uncertainty, stop
before any write. Check credential selection and launcher with the operator
without exposing secrets, reconnect and repeat the checks.
See https://katatracker.com/docs/reference/daemon-discovery/,
https://katatracker.com/docs/reference/configuration/,
https://katatracker.com/docs/reference/mcp/ and
https://katatracker.com/docs/operations/federation/.
`

// IdentityGuide is the CLI recipe used by quickstart.
const IdentityGuide = `# Verify setup and effective identity

For ordinary attributed writes, including record-only creation, use the planned
workspace, selectors and credentials. For authorized bootstrap token
administration or federation enrollment, skip to the appropriate path below.

## Ordinary CLI issue work

Check the executable (command -v kata in a POSIX shell, or Get-Command kata in
PowerShell), kata version, and intended home (KATA_HOME or default). Before any
probe or start, establish the configured backend, expected existing store/instance
and project, and whether activation is authorized. Proceed without an operator
when these facts are already known; otherwise ask the operator. Stop if missing
or uncertain. In particular, locate and diagnose can activate a managed socket.
Only explicitly approved first-time setup may initialize a store. For approved
fresh setup, follow https://katatracker.com/docs/get-started/quickstart/ to install
and run kata init in the intended workspace. Establish the new project target
and identity with the checks below before creating an issue.

Once activation is authorized, run kata daemon locate --json and compare its
endpoint with the intended endpoint. An unavailable remote does not fall back to
local. If unavailable, run kata daemon diagnose --json. For a stopped registered
local profile use kata daemon recover, optionally with --expect-project-uid;
recovery checks the existing storage and identity before starting. Restore an
unavailable remote with its operator. Do not assume a database filename or
initialize a replacement. Recheck the endpoint.

Establish the actual write target using the same workspace, endpoint, --project
and qualified ref. Inspect the issue/project and compare immutable identities
when available. Explicit --project overrides the workspace binding; a qualified
ref overrides the binding for that ref. A list, project show or .kata.toml
alone cannot prove another command's target. For create in an unbound workspace,
account for Git-derived alias resolution; do not assume it for bare issue refs.
Prefer explicit safe reads: implicit resolution can repair .kata.toml after a
rename. Stop if the target cannot be established safely.

Perform an authenticated target read such as kata projects show <project> --json,
then kata whoami --json in the same context. Reachability or a successful read
alone does not establish auth mode. In identity mode require the expected actor
with source=daemon: the identity token overrides --as and KATA_AUTHOR;
client_actor and client_source explain differences. Whoami falls back to a
client estimate on error or absent token actor. Accept it only after a successful
authenticated read AND positive evidence or operator confirmation of
non-identity mode. A read does not establish write permission.
For a spoke, inspect kata status <ref> --json when possible.

## CLI bootstrap token administration

For explicitly authorized token administration in identity mode, first verify
the intended endpoint and have the operator confirm the selected bootstrap
credential and administrative operation, then use kata tokens list as an
authenticated administrative read. Bootstrap has no actor and cannot make
attributed issue writes; do not treat a whoami client fallback as its identity.
Follow https://katatracker.com/docs/operations/remote-daemon/#identity-tokens. Protect
issued credentials. Switch to the intended identity token, reconnect and repeat
the ordinary preflight before any issue write.

## CLI bootstrap federation enrollment

For an explicitly authorized identity-mode enrollment, verify with the operator
the intended hub endpoint and instance, hub project, account actor and spoke
instance. Follow the identity-mode kata federation enroll instructions at
https://katatracker.com/docs/operations/remote-daemon/#identity-tokens. The hub
bootstrap credential and issued spoke transport credential are separate; deliver
the latter securely to the intended spoke and verify both endpoints and the
reported hub actor before issue writes. Stop on mismatch or uncertainty; never
expose credentials.

` + identityTopology

// MCPIdentityGuide is usable by a client without a shell in its own session.
const MCPIdentityGuide = `# Verify setup and effective identity through MCP

For ordinary attributed writes, including record-only creation, use the same MCP
session and connection as the intended operation. For authorized bootstrap token
administration, skip to the separate bootstrap path below.

## Ordinary MCP issue work

Call kata_load_system and
kata_load_projects and/or kata_load_issue_discovery, then refresh the tool list.
Call kata_system and compare instance_uid, auth_kind and authenticated_actor
with the intended backend and actor. Connection instructions describe scope and
a startup/request actor; they do not prove the backend actor. A separate CLI
session cannot prove this session's identity.

Inspect the intended in-scope target with kata_project_show and/or kata_show,
using the actual project and qualified ref intended for the write. Compare
immutable project and issue identities where available. Ask the operator for
facts unavailable through MCP; stop if the actual target cannot be established.
A successful backend read does not establish authentication mode or write
permission. If authenticated_actor is absent, use the startup actor only after
a successful backend read AND positive evidence or operator confirmation of
non-identity mode. In identity mode the token actor overrides request labels.
For kata_status, load kata_load_coordination and refresh if needed. Use it on
an existing issue for another backend-backed check and the hub
timed_claim_actor when reported.

## MCP bootstrap token administration

For explicitly authorized bootstrap token administration, use a sidecar started
with --all and --enable-token-admin. Call kata_load_system and kata_load_tokens,
then refresh the tool list. Verify the backend instance with kata_system, confirm
auth_kind=bootstrap and the intended operation with the operator, then use
kata_tokens to list redacted token records. The identity-mode daemon mount
rejects bootstrap credentials; it cannot administer
tokens. Follow https://katatracker.com/docs/reference/mcp/#events-tokens-and-federation
and protect issued credentials. Bootstrap cannot make attributed issue writes.
Reconnect with the intended identity token and repeat the ordinary preflight
before writing issues. Stop if authorization or backend is uncertain.

` + identityTopology
