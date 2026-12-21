---
title: Connect Docbank
description: Connect a daemon to Docbank and prove it with one file round trip.
last_edited: 2026-12-21
---

# Connect Docbank

This page puts the [Issue attachments](attachments.md) guide in the order that
proves a connection: pick the daemon, set it up, probe it, move one synthetic
file through it, and read its version before citing it.

## Pick the daemon and the audience

Run `kata daemon locate --json` to see which daemon the CLI uses: `kind` is
`local` or `remote`, and `source` names what selected it (see
[Daemon discovery](../reference/daemon-discovery.md#output-contract)).

Setup does not follow that choice. It edits the current `KATA_HOME` and
restarts that home's daemons, so for a remote daemon run it on that daemon's
host. A shared project stores its files on the root hub, which exposes its
whole configured `folder` subtree (see
[Use attachments through project relays](attachments.md#use-attachments-through-project-relays)).

Every issue reader and metadata writer of that daemon can read the vault. Name
that audience and get approval before setup, and use separate vaults for
separate audiences.

## Set up

Use one of the two forms in
[Connect from the terminal](attachments.md#connect-from-the-terminal):

```sh
kata docbank setup --folder /example-folder
kata docbank setup --url https://docbank.example --key-file /path/to/docbank-key
```

Setup changes nothing and stops when a `KATA_DOCBANK_*` variable is set, when
`config.toml` already has a different `[docbank]` section, or when its key
check fails. Report the refusal instead of working around it.

## Probe

Run `kata doctor` and read the `daemon.docbank` check (see
[Findings and fixes](../operations/doctor.md#findings-and-fixes)). Only a
current daemon's OK reading "Docbank answered and accepted the daemon's API
key" proves the key.

With `local = true` or no Docbank configured, the check reports Info and
contacts nothing. A daemon older than the probe route reports OK ("Daemon
resolves its Docbank API key") without contacting Docbank, and a key that does
not resolve is a warning with no request. In those cases the round trip below
is the proof.

## Round trip one synthetic file

On a scratch issue, here `abc4`:

```sh
printf 'docbank round trip\n' > sample.txt
kata docbank attachments add abc4 sample.txt --reuse-existing
kata docbank attachments ls abc4 --json
kata docbank attachments get abc4 "$ATTACHMENT_ID" -o received.txt
cmp sample.txt received.txt
```

Set `ATTACHMENT_ID` to the ID that `ls` lists. The output path must not exist.
`--reuse-existing` needs daemon API 0.47.0; on an older daemon drop it, and a
retry after a lost response can then add a second reference.

For a file already in the vault, run
`kata docbank attachments link abc4 /example-folder/sample.txt` instead of
`add`. In a shared project the path must be inside the exposed folder. A local
`cmp` proves nothing then, so compare the `sha256` from `ls --json` with the
platform SHA-256 tool run on `received.txt`.

Stop on any denial, route error, missing content, or mismatched bytes. Do not
retry with broader access.

## Read the version before citing it

`ls --json` shows `docbank_version`, `size`, and `sha256`; text output omits
them. Legacy references have an empty `sha256`.

A close with `--evidence attachment:<full-id>` checks only that the reference
is on the issue and never contacts Docbank, so fetch and compare first.
`--docbank /path` pins whatever version is current at close time, which may
not be the one you read (see
[Cite a document when closing work](attachments.md#cite-a-document-when-closing-work)).
After the close, `kata show abc4` prints the frozen name and size, marked
`(changed)` or `(removed)` when the reference no longer matches.

## What removal leaves

`kata docbank attachments rm abc4 "$ATTACHMENT_ID"` clears only that issue's
reference:

- Docbank keeps the bytes under its own retention rules.
- Kata can no longer fetch them and returns `attachment_not_found`.
- The `issue.metadata_updated` event keeps the before and after values.
- A close that cited it keeps its frozen description, shown as `(removed)`.
- The daemon configuration is unchanged.

## If it fails

[Configure the daemon](attachments.md#configure-the-daemon) explains
`docbank_key_unavailable`, `docbank_not_configured`,
`docbank_hub_not_configured`, and `attachment_content_missing`.
[Use attachments through project relays](attachments.md#use-attachments-through-project-relays)
explains `attachment_origin_unavailable`.
