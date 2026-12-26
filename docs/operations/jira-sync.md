---
title: Jira sync
description: Import Jira Cloud or Data Center issues, send closes and reopens back to Jira, and publish a native Kata issue.
last_edited: 2026-12-24
---

# Jira sync

Each Kata project can sync with one Jira project alongside other providers.
The daemon imports visible issues
every five minutes by default. Jira controls status unless you enable two-way
sync. Publishing a new issue is always explicit.

## Connect the daemon

Give the daemon account Browse Projects permission and access to the issues
you want to mirror. Add Transition Issues for two-way status and Create Issues
for publishing. Workflow conditions and issue security still apply.

Set the installation URL in the daemon's `$KATA_HOME/config.toml`. Keep any
context path and omit `/rest/api/2`. Use HTTPS. Plain HTTP works only with a
loopback IP address such as `127.0.0.1`, not `localhost`.

```toml
[jira_sync]
base_url = "https://jira.example/jira"
user_env = "KATA_JIRA_USER"
token_env = "KATA_JIRA_TOKEN"
```

Set the named variables in the daemon service environment. Keep secrets out
of workspace files and command arguments.

| Installation | Base URL | User | Token |
| --- | --- | --- | --- |
| Cloud | `https://example.atlassian.net` | Account email | API token |
| Cloud service account with a scoped token | `https://api.atlassian.com/ex/jira/<cloudId>` | Account email for Basic, unset for Bearer | Service account token |
| Data Center | Installation root including any context path | Unset | Personal access token |
| Data Center or compatible Server with Basic enabled | Installation root | Username | Password |

Restart the daemon after changing its settings. One daemon connects to one
site. Kata asks Jira for the deployment type and browser URL. If Jira reports
a URL that breaks the rules above, such as an internal `http://` address, issue
links use your `base_url` instead. API requests stay on the configured site and
never follow redirects. If your proxy sends clients to a sign-in page, configure
direct REST access for the daemon.

## Import the project

Run these commands from the bound Kata workspace.

```sh
kata sync jira enable --jira-project ABC
kata sync jira once
kata sync jira status
```

The first enable resolves the Jira key or numeric project ID. Re-enable
preserves omitted settings. You can pause polling with `kata sync jira disable`
and resume with `kata sync jira enable`. The site and project stay fixed.

To limit the initial import, set `--since` on the first enable. It takes a UTC
date or whole-second RFC3339 timestamp. Later polls overlap the previous
cursor by two minutes to allow for search indexing. An issue that first
appears in search more than two minutes after its last update, for example
after slow indexing or newly granted access, is not imported until it changes
in Jira. To import it sooner, toggle `--title-prefix` and back to rescan the
project. Clear the cutoff with
`--since=`. Changing or clearing the cutoff, or changing the title prefix,
resets the cursor, and the next run rescans the project from the cutoff, if
any. Changing the interval, issue type, resolution or status settings keeps the
cursor.

```sh
kata sync jira enable --jira-project ABC --since 2026-01-01 --interval 10m --title-prefix=false
```

By default titles look like `[Jira ABC-12] Fix login`. With
`--title-prefix=false`, Kata keeps the summary and adds the `jira` label.
The body contains Jira's description as written and a browser link. Jira
account IDs or user keys appear with a `jira:` prefix. A key change preserves
the mapping because Kata tracks the numeric issue ID.

Jira comments are not synced in either direction. Kata does not send later
title, body, owner or priority edits to Jira. Jira controls the title, body and
owner whenever its update is newer than the Kata issue. That update replaces
local edits, including an agent's claim, and can
clear a local priority. Newer local edits stay until Jira changes the issue
again.

A run has 25 minutes. Each response is limited to 8 MiB and all issues read in
one run to 64 MiB. For a large initial import, choose a more recent cutoff. On
Data Center, a run fails without moving the cursor if an earlier issue leaves
the search results while Kata reads later pages. The next run starts the search again.

## Send closes and reopens to Jira

```sh
kata sync jira enable --status-sync two-way
kata sync jira enable --closed-status Done --open-status Ready
kata sync jira enable --resolution Fixed
```

Only the Jira Done category maps to closed. Choose target statuses by exact
name or ID. A close needs an available transition directly into Done. A reopen
needs one directly into an open category. Without a target, Kata selects the first
available Done transition for a close. For a reopen it prefers the New category,
then any open category. An issue already in the requested state stays there.

Some workflows ask for a resolution on close. Set `--resolution` to an exact
name or ID. Kata sends it with every close whose transition offers a resolution,
whatever the Kata close reason. With `--resolution Fixed`, an issue closed in
Kata as `wontfix` is also recorded as Fixed in Jira. If the transition does not
allow that value, the close is blocked.

Without `--resolution`, Kata sends one only when Jira requires it, has no default
and allows exactly one value. If several are allowed, the close is blocked and
Jira stays unchanged until you set `--resolution`.

Pass an empty value, such as `--resolution=`, `--closed-status=` or
`--open-status=`, to clear that setting.

With two-way sync, status changes made in Jira arrive through a separate sweep.
Each run checks at most 100 imported issues and sends at most 100 pending closes
and reopens. A project with 1,000 imported issues needs ten runs for a full
sweep, or about 50 minutes at the default interval.

A required field without a default blocks delivery unless it is the resolution
on close. A required resolution without a default blocks a reopen.
Check the pending count and last error in `kata sync jira status`. Fix
permissions, choose a reachable target or allowed resolution, or complete the
transition in Jira and run sync again. A retry reads the current state before
sending anything. Issues moved outside the bound project block delivery.

## Publish and recover an issue

```sh
kata sync jira enable --issue-type Task
kata sync jira publish abc4
```

The issue type defaults to Task when available. For a different workflow,
supply an exact type name or ID. Import works without a publish type.
Publishing sends the open native issue's title and body once. Jira receives
the original text, including any Markdown. Later edits follow the
[import rules](#import-the-project).

If Jira rejects the request, nothing was created. Fix the cause and publish
again:

| Error | What to do |
| --- | --- |
| `publication_write_permission_required` | Check the credentials and the Create Issues permission. |
| `publication_jira_create_invalid` | Check the issue type, required fields and length limits. |
| `publication_not_dispatched` | Jira may be rate limiting the daemon. Wait before publishing again. |

If the reply was lost, inspect Jira before retrying. A claim
may take up to 30 minutes to expire. When Kata saved the remote ID, repeat
the publish command to finish linking. Otherwise link the confirmed issue by
key or numeric ID.

```sh
kata sync jira publish abc4 --adopt ABC-57
```

Only after confirming that Jira created nothing, use the attempt ID from
status to clear the pending attempt.

```sh
kata sync jira publish abc4 --resolve-not-created --attempt <attempt-uid> --message "Checked Jira and found no new issue"
```
