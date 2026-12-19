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

Before any write, including record-only creation, use the planned workspace,
selectors and credentials. Check the executable (command -v kata), kata version,
and intended home (KATA_HOME or default). Run kata daemon locate --json and
compare its endpoint with the intended endpoint. Locate does not start a daemon;
an unavailable remote does not fall back to local. If unavailable, run
kata daemon diagnose --json. Before starting a local daemon or making any read
that might auto-start it, have the operator establish the configured backend,
expected existing store/instance and project. Stop if missing or uncertain;
only explicitly approved first-time setup may initialize a store. For a stopped
registered local profile use kata daemon recover, optionally with
--expect-project-uid. Restore an unavailable remote with its operator. Do not
assume a database filename or initialize a replacement. Recheck the endpoint.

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

` + identityTopology

// MCPIdentityGuide is usable by a client without a shell in its own session.
const MCPIdentityGuide = `# Verify setup and effective identity through MCP

Before any write, including record-only creation, use the same MCP session and
connection as the intended operation. Call kata_load_system and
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

` + identityTopology
