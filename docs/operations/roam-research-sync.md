---
title: Roam Research sync
description: Link a Kata issue to a Roam Research block and send close and reopen changes through Desktop or its local MCP server.
last_edited: 2027-01-01
---

# Roam Research sync

Only closes and reopens made in Kata reach Roam. This includes changes
received through federation. Close a linked issue for any reason and the
daemon changes the block's leading `{{[[TODO]]}}` to `{{[[DONE]]}}`.
Reopen the issue to reverse the change. The shorter `{{TODO}}` and
`{{DONE}}` forms keep their spelling too.

Status changes from imports or other sync providers do not reach Roam.
If the block and issue disagree, tick or untick the block by hand.

Sync is outbound only. Kata reads individual blocks to verify writes. It never
scans the graph, creates a block, imports content, or changes an issue because
someone ticked a block in Roam. Both the CLI and daemon need a build with
Roam Research sync. Use the standalone daemon. Embedded hosts running
`kata.Run` cannot configure this integration.

## Configure the daemon

Use the daemon that owns the project. For a federated project this is the
hub. Running Desktop on a spoke alone cannot give the hub access to the graph.
Each project can sync with Roam alongside other providers. A daemon can target one Roam graph.

1. Open the graph in Roam Desktop. For an encrypted graph, unlock it.
2. Choose one of the configurations below in `<KATA_HOME>/config.toml`.
   Set the environment variable named by `token_env` in the daemon's service
   environment. The selected listener must allow block reads and updates.
3. Restart the daemon. If the daemon must stay active without connected
   clients, set `autostart_idle_timeout = "0"` at the top level.

### Desktop on the same host

The Local API transport does not support offline graphs.
Set `KATA_ROAM_RESEARCH_TOKEN` to the Desktop Local API
token. These are the default transport, endpoint and token
environment variable. Only `graph` is required. If Desktop uses a different
port, specify it here. Kata does not read Desktop's local configuration file.
The Local API client requests version `1.1.5`. If Desktop reports a version
mismatch, install compatible Kata and Desktop releases before retrying.

```toml
[roam_research_sync]
graph = "notes"
transport = "local"
endpoint = "http://127.0.0.1:3333"
token_env = "KATA_ROAM_RESEARCH_TOKEN"
```

### Desktop in a container

Roam's official local MCP server uses stdio. Run it behind a bridge that
provides MCP Streamable HTTP and requires a bearer token. Publish the bridge
only on the host's loopback interface. Set `EXAMPLE_MCP_TOKEN` in the daemon's
environment to the bridge's own token. Keep the Desktop Local API token
with the Roam server. Kata calls `datalog_query` to read the raw block string
and `update_block` to write it.

```toml
[roam_research_sync]
graph = "notes"
transport = "mcp"
endpoint = "http://127.0.0.1:4000/mcp"
token_env = "EXAMPLE_MCP_TOKEN"
```

Both transports require HTTP on a literal loopback address. The daemon
rejects redirects. It checks the binding against its configured graph,
transport and endpoint before sending credentials, including after a restore.

## Link an existing block

```sh
kata sync roam-research enable --graph notes --status-sync outbound
kata sync roam-research link abc4 ab12cDEF9
kata sync roam-research status
kata sync roam-research once
```

Pass the block UID without the surrounding `((` and `))`. You can link a
block while Desktop is closed. Linking queues no initial update. Repeating
the same link keeps any pending change. Across all projects, a block can
link to only one issue.

To change the block or move the issue, unlink it first. The
`roam-research:` prefix is reserved for block links. If an old import
used this prefix and the project has no Roam binding, enable sync for
the graph named after the prefix. Enabling sync links those imported
issues, so closing one changes its block until you unlink it. Then run
`kata sync roam-research unlink <issue-ref>`.

Deleting an issue keeps its block link. To reuse the block, restore the
issue, unlink it, then delete it again.

The daemon checks pending changes every minute by default. Use
`enable --interval 2m` to change the interval, or `once` to try now.
Optional `--graph`, `--transport` and `--endpoint` values must match the
daemon configuration. The project's graph cannot change on re-enable.

## Check and recover pending changes

`status` shows the number of pending changes and the latest error. If
Desktop is unavailable, the graph is locked, or the token lacks permission,
the daemon stops the current run and keeps the latest change for each block.
It checks for due projects at least every 30 seconds while idle. The next automatic attempt is
due one configured interval after the last attempt began. The delay stays
fixed across repeated failures. If a block read returns a server error, the
next run continues after that block. A rejected request such as an oversized
block lets the daemon continue with the others in the same run.
Open and unlock the graph or fix the daemon's token, then run `once`.

A missing block or a block without a leading marker stays pending with a
warning. So does a block whose request Roam rejects, for example because its
text is too large. Restore the block or marker, or remove the link. Kata never inserts
a marker or chooses another block. If the marker already matches, the daemon
acknowledges the change without writing.

Roam has no conditional update for the block string. A concurrent edit
between the read and write can be overwritten. Kata preserves all text
after the marker from its initial read and checks the whole string again
after writing. An uncertain update, including a lost response or mismatched
readback, can delay retries and link changes for up to 30 minutes.

```sh
kata sync roam-research unlink abc4
kata sync roam-research disable
```

Unlink removes the mapping and discards its pending change. It leaves the
Roam block intact. Retry after any active run finishes. Disable pauses
delivery and keeps the links and pending changes, including subsequent
close and reopen events. Run `enable` again to resume.
