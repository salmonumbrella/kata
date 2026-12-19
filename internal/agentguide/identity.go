package agentguide

// IdentityGuide is shared by CLI quickstart and the MCP guide catalog.
const IdentityGuide = `# Verify setup and effective identity

Before claiming or writing, check the executable and version (command -v kata;
kata version) and the intended Kata home (KATA_HOME or the default home).
Use the same workspace, daemon selection and credentials as the planned write.
Run kata daemon locate --json and compare the selected endpoint with the intended
one. Locate does not start a daemon; an unavailable remote does not fall back
to a local one. Run kata daemon diagnose --json when unavailable. For the
default local home, start the intended daemon with kata daemon start, or allow a
normal authenticated read to auto-start it. For a stopped registered local
profile, use kata daemon recover (and --expect-project-uid when known). For an
unavailable remote, work with the operator to restore its connection. Do not
initialize a replacement; reconnect and verify the selected endpoint again.

Reachability is not authentication. Run an authenticated read such as
kata projects show <project> --json, then kata whoami --json in the same
context. Compare actor and destination with the intended values. In identity
mode require the expected actor with source=daemon: the identity token overrides
--as and KATA_AUTHOR. client_actor and client_source explain any difference.
Whoami falls back to the client actor on errors or when no token actor is
returned. Accept that actor only after the authenticated read succeeds AND
positive evidence or operator confirmation establishes non-identity mode.
A successful read or locate alone does not establish the mode.

Establish the actual write target using the same workspace, endpoint, --project
and qualified ref as the operation. Inspect the target issue and project and
compare immutable project and issue identities when available. Explicit
--project overrides the workspace binding; a qualified ref overrides the binding
for that ref. A project list, project show, or .kata.toml alone cannot prove a
different command's target. For create in an unbound workspace, account for
Git-derived alias resolution; do not assume that applies to bare issue refs.
Prefer explicit selectors and safe reads. The general resolver can repair
.kata.toml after a rename, so implicit resolution is not always read-only.
Stop and ask the operator if the target cannot be established safely.

A local workspace uses one local store. Direct remote access uses the remote
store. A federated spoke keeps its own replica and uses a separate hub transport
credential. CLI credentials belong to the CLI process; MCP sidecar credentials
to the sidecar process. For daemon-mounted MCP, the client sends the mount
bearer (an identity token in identity mode); the daemon handles backend access.
The spoke daemon owns its hub transport credential. Check the
actor at each relevant endpoint. On a push-enabled spoke, inspect
kata status <ref> --json for timed_claim_actor on an existing issue when
reported; its absence does not establish the hub actor.

For MCP, connection instructions describe scope and a startup/request actor,
which can differ from the effective backend actor. In that same session call
kata_load_system, refresh tools, then call kata_system. Compare instance_uid,
auth_kind and authenticated_actor with the intended backend and actor.
kata_status on an existing issue is another backend-backed check. If no
authenticated actor is reported, require a successful backend read AND positive
evidence or operator confirmation of non-identity mode before using the startup
actor; otherwise stop. A separate CLI invocation does not prove an MCP session's
identity.

On an error, mismatch, failed authentication, offline endpoint or uncertainty,
stop before claiming. Check credential selection and launcher with the operator
without exposing secrets, reconnect and repeat these checks.
See MCP guides setup and workflow, and:
https://katatracker.com/docs/reference/daemon-discovery/
https://katatracker.com/docs/reference/configuration/
https://katatracker.com/docs/reference/mcp/
https://katatracker.com/docs/operations/federation/
`
