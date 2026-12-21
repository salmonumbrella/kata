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
For a project shared through a spoke or relay, setup, the doctor probe, and the
audience approval apply to the root hub's host and vault. Setup on a spoke
covers only standalone projects, and `docbank_hub_not_configured` from the
round trip means the hub has none.

Every issue reader and metadata writer of that daemon can read the vault. Name
that audience and get approval before setup, and use separate vaults for
separate audiences.

## Set up

Use one of the two forms in
[Connect from the terminal](attachments.md#connect-from-the-terminal):

```sh
kata docbank setup --folder /example-folder
kata docbank setup --url https://docbank.example --folder /example-folder --key-file /path/to/docbank-key
```

The local form needs `docbank` on `PATH` and the same `DOCBANK_HOME` as the
daemon. Setup asks once (y/N); without a terminal it needs `--yes`, given only
after approval.

Setup changes nothing and stops when a `KATA_DOCBANK_*` variable is set, when
`config.toml` already has a different `[docbank]` section, or when its key
check fails. A failed key check leaves Kata's config unchanged, but the local
form may already have started Docbank. Report the refusal instead of working around it.

## Probe

Run `kata doctor` as the daemon's owner and read the `daemon.docbank` check
(a non-owner remote user gets Info: "did not provide Docbank health details;
its attachment key state is unknown"; see
[Findings and fixes](../operations/doctor.md#findings-and-fixes)). Only a
current daemon's OK reading "Docbank answered and accepted the daemon's API
key" proves the key.

With `local = true` or no Docbank configured, the check reports Info and
contacts nothing. A daemon older than the probe route reports OK ("Daemon
resolves its Docbank API key") without contacting Docbank, and a key that does
not resolve is a warning with no request. In those cases the round trip below
is the proof.

## Round trip one synthetic file

Run these from the workspace, so the bare ref and the daemon stay the ones the
steps above used, with the two files in a scratch directory. The scratch issue,
here `abc4`, comes from `kata create "docbank round trip"`:

```sh
SCRATCH="$(mktemp -d)"
printf 'docbank round trip\n' > "$SCRATCH/sample.txt"
kata docbank attachments add abc4 "$SCRATCH/sample.txt" --reuse-existing --json
kata docbank attachments get abc4 "$ATTACHMENT_ID" -o "$SCRATCH/received.txt"
cmp "$SCRATCH/sample.txt" "$SCRATCH/received.txt"
kata docbank attachments ls abc4 --json
kata docbank attachments rm abc4 "$ATTACHMENT_ID"
```

Set `ATTACHMENT_ID` to `results[0].attachment_id` from the `add --json`
output. The output path must not exist. Read the `ls --json` output before the
`rm` (see the next section); the `rm` ends the round trip.
`--reuse-existing` needs daemon API 0.47.0; on an older daemon drop it, and a
retry after a lost response can then add a second reference.

For a file already in the vault, run
`kata docbank attachments link abc4 /example-folder/sample.txt` instead of
`add`, where the linked file is a harmless fixture placed in the vault for this
check. A local
`cmp` proves nothing then, so compare the `sha256` from `ls --json` with the
platform SHA-256 tool run on `$SCRATCH/received.txt`.

Stop on any denial, route error, missing content, or mismatched bytes. Do not
retry with broader access.

## Read the version before citing it

`ls --json` shows `docbank_version` and `sha256`. Legacy references omit
`sha256`. Open the fetched `$SCRATCH/received.txt` and confirm its contents are what you
mean to cite: a matching hash shows only that the download equals the recorded
version.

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
- Kata can no longer fetch them: `get` reports "attachment not found".
- The `issue.metadata_updated` event keeps the before and after values.
- A close that cited it keeps its frozen description, shown as `(removed)`.
- The daemon configuration is unchanged.

## If it fails

[Configure the daemon](attachments.md#configure-the-daemon) explains
`docbank_key_unavailable`, `docbank_not_configured`,
`docbank_hub_not_configured`, and `attachment_content_missing`.
[Use attachments through project relays](attachments.md#use-attachments-through-project-relays)
explains `attachment_origin_unavailable`.
