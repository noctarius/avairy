# avairy

**Orchestrate a fleet of AI coding agents — across families and across machines — collaborating on one shared project, with a human in the loop.**

avairy runs many AI coding agents at once and lets them work together: messaging each other,
claiming work from a shared task board, editing a synced workspace, and handing off through a
durable log. The agents can be the **same family or a mix** — Claude Code, Codex, Copilot, Grok —
and they can run **on your machine or on remote machines and VMs**. A single operator (you) watches
the whole fleet, steers any agent at any moment, and approves the risky stuff.

The channels between machines are **secure by default**: avairy can stand up its own certificate
authority and use **mutual TLS** so every node and operator proves its identity — no secrets to copy
around, no plaintext on the wire.

> avairy never touches your model credentials. Each agent CLI uses its own login (`claude`, `codex`,
> `copilot`, `grok`); avairy just drives them and routes their messages.

<p align="center">
  <img src="assets/webui-overview.png" width="900"
       alt="The avairy browser operator console: fleet status, tasks, durable notes, the live conversation, approvals, and conflicts in one screen.">
</p>
<p align="center"><sub>The browser operator console as it exists now: fleet, tasks, durable notes, live conversation, approvals, and conflicts in one view.</sub></p>

---

## Why avairy

A single agent is stuck on one machine, one OS, one context window. Real work spills past that:

- A bug only reproduces **on Linux**, but your agent is on a Mac (or vice-versa).
- A feature spans a **backend, an iOS app, and a service** — different repos, different machines.
- You want a **second model's opinion**, or to split a big change across **several agents in parallel**.
- The thing you need is **where the hardware/network/license is** — a GPU box, an ARM machine, a
  staging database behind a VPN.

The usual workaround is *you* ferrying context between machines and chat windows. avairy removes the
ferrying: it puts an agent **on each machine that matters**, gives them a shared bus, a shared
workspace, and a shared memory, and keeps you in command of all of it from one console.

## Highlights

- **Mix and match agents.** Claude Code and Codex on native adapters; Copilot and Grok through a
  generic ACP engine. Run one, or a dozen, same family or mixed.
- **Local or remote.** Each node dials *out* to core (NAT/firewall-friendly) and serves the agent a
  **localhost-only** MCP endpoint — the agent never sees the network.
- **One shared workspace.** A canonical file-sync hub keeps every node's working copy in step, with
  cross-OS normalization (line endings, mode bits) and conflicts surfaced for reconciliation.
- **Coordinate, don't stampede.** Address one agent, the whole **team** (exactly one claims the
  request), or a **facilitator** that triages and assigns the best-suited agent.
- **Human in the loop.** Destructive commands, git pushes, installs (and optionally file edits) gate
  for your approval; safe actions run freely. Commits to the canonical repo are signed by you.
- **Secure by default.** Self-managed CA + mutual TLS between machines; identity baked into client
  certificates. Bearer tokens are the simpler *fallback*, not the default.
- **Cost-aware.** Per-agent and fleet spend in view, budget caps that interrupt runaways, and idle
  agents that sleep and respawn on demand.
- **Tune agents at runtime.** Change any agent's model or reasoning effort from the console —
  applied instantly where the family allows (Codex, and Claude's model), or on the next idle
  boundary as a resume-in-place respawn (Claude's effort, Copilot/Grok). A bad `--effort` is caught
  at spawn.
- **Operator surfaces that matter.** Terminal UI, remote TUI, and browser console all stream the
  same journal, render markdown, show tool activity, surface conflicts/approvals, and let you
  react, interrupt, or inject guidance without losing the thread.
- **Durable and auditable.** Every message, tool call, decision, and handoff is appended to an
  event-sourced journal you can replay.

## How it works

```
        operator (you)                         core  —  your machine
   ┌───────────────────────┐          ┌─────────────────────────────────────────────┐
   │  TUI  ·  browser UI   │◀──mTLS──▶│  message bus · capability task board        │
   │  (local or remote)    │  /token  │  blackboard · file-sync hub · journal       │
   └───────────────────────┘          │  facilitator · human-in-the-loop gating     │
                                      └───────▲────────────────────────▲────────────┘
                                        mTLS  │                 mTLS   │
                              ┌───────────────┴────────┐  ┌────────────┴────────────┐
                              │ node  ·  linux-box     │  │ node  ·  macos-box      │
                              │  MCP proxy (localhost) │  │  MCP proxy (localhost)  │
                              │  agent: Claude Code    │  │  agent: Codex           │
                              │  workspace ⇄ hub sync  │  │  workspace ⇄ hub sync   │
                              └────────────────────────┘  └─────────────────────────┘
```

**Core** runs the bus, the task board, the blackboard (shared memory), the file-sync hub, the
event journal, the facilitator, and the gating broker. **Nodes** are a single cross-platform daemon:
each enrolls with core, syncs a workspace directory both ways, and serves one agent a private MCP
endpoint on localhost. **You** attach a console — locally, from another machine, or in a browser.

See **[DESIGN.md](DESIGN.md)** for the full architecture and **[ADAPTERS.md](ADAPTERS.md)** for how
each agent family is driven.

## Install

**Linux, macOS, or FreeBSD** — one line picks the right build for your OS/arch, verifies its
checksum, and installs the single `avairy` binary (`core`, `node`, `tui`, and `version` are the
main entry points):

```sh
curl -fsSL https://raw.githubusercontent.com/noctarius/avairy/main/install.sh | sh
```

Pin a version by passing the tag. Additionally, you can pick the install dir with an env var:

```sh
curl -fsSL https://raw.githubusercontent.com/noctarius/avairy/main/install.sh \
    | sh -s -- v0.1.0

curl -fsSL https://raw.githubusercontent.com/noctarius/avairy/main/install.sh \
    | AVAIRY_INSTALL_DIR="$HOME/.local/bin" sh -s -- v1.0.0-rc1
```

**Windows** (native `avairy.exe`) — the PowerShell counterpart picks the right build, verifies its
checksum, installs `avairy.exe`, and adds it to your user `PATH`:

```powershell
irm https://raw.githubusercontent.com/noctarius/avairy/main/install.ps1 | iex
```

Pin a version (the `| iex` form can't take arguments, so build a scriptblock); `-InstallDir` and the
`AVAIRY_VERSION`/`AVAIRY_INSTALL_DIR` env vars work too:

```powershell
& ([scriptblock]::Create((irm https://raw.githubusercontent.com/noctarius/avairy/main/install.ps1))) -Version v1.0.0
```

> On Windows, avairy is most useful as a **node** (`avairy node join`) or remote **console**
> (`avairy tui connect`); for running core, WSL2 (use the `sh` line above) is often smoother. A
> *live* agent needs its CLI (`claude`, `codex`, …) installed and logged in on that machine.

**To verify by hand** (any OS): grab the archive for your platform from the
[releases page](https://github.com/noctarius/avairy/releases), check it against `SHA256SUMS`, and put
`avairy` on your `PATH`. It reports its build with `avairy version`. Prefer to build from source? Read on.

## Quick start

These use the installed `avairy` binary (see [Install](#install)). For *live* agents you also need
the relevant CLI installed and logged in: `claude`, `codex`, `copilot` (`copilot login`), and/or
`grok` (xAI auth) — avairy uses each CLI's own auth. (Hacking on avairy instead of installing a
release? See [Build from source](#build-from-source).)

### Try it with zero credits

The fastest way to see the loop — two mock agents, no API calls, no logins:

```sh
avairy core run --demo
```

A TUI opens with `alice` and `bob`. Type to talk to them, watch the conversation, tasks, and
handovers. Without `--demo`, core starts **no agents** — you bring them with `--live` or a node.

### One real agent

```sh
# alice = real Claude Code (default, cheapest model)
avairy core run --live
# alice = real Codex
avairy core run --live --family codex
# pick the model
avairy core run --live --model sonnet
```

A non-interactive one-shot — send a message, print the journal, exit (handy for scripts/CI):

```sh
avairy core run --live \
   --send "create a task titled ping that requires os=linux"
```

Everything that happens is appended to the project's journal under `.avairy/projects/<id>/`.

### Workspaces and projects

Core runs in a **workspace**: one folder holding avairy's state (`.avairy/`) plus a subfolder per
project — much like git worktrees. Each project has its own journal, task board, notes and synced
files; its dir is the canonical working tree (and git repo) that agents work on.

```sh
mkdir ~/avairy && cd ~/avairy
avairy project create api --clone git@example.com:acme/api.git   # → ~/avairy/api
avairy project create web --init                                 # → ~/avairy/web (empty repo)
avairy project create lib --path ~/git/lib                       # a repo that lives elsewhere
avairy core run --project api
```

`avairy project list | create | set | archive | unarchive | delete` talks to the core running in
the workspace (or a remote one via `--core`/`--join`), and edits the workspace directly when none
runs. Core opens `--project <id>`, else the project it opened last, else the only one. For now core
runs **every active project** side by side; the one it opened is the *primary* — the attached TUI
shows it first and local agents (`--live`/`--demo`) work in it. In the TUI, `/project` lists the
running projects and `/project <id>` switches to one; the web console has a project picker in its
header; `avairy tui connect --project <id>` attaches straight to one. Every console also shows
pending approvals from all projects, tagged with the project, and badges agents that also work in
other projects (`+web,docs`). Project lifecycle and node attach/detach/enroll events are recorded in
a core-wide journal under `.avairy/core/`. A node's agent works in the projects named by `--project`
(repeatable; one session each) — see [`avairy node join`](#avairy-node-join-the-agent-daemon--one-per-agent).

**Server-only / node-owned repos.** `avairy project create api --owner laptop` keeps no project dir
on core — only the synced hub (contents in a compressed, content-addressed blob store) and the
journals. The owner node (`avairy node join --project api --own-repos …`) holds the repo: its first
sync seeds the hub, and `git_history`, `request_commit`/`/commit` (signed with the owner's key) and
mirror bundles run there. While the owner is offline, sync and messaging continue; git is
unavailable. Hand a project to another node with `avairy project set api --owner <node>`.

`--workspace <dir>` still works: it opens the project living in that dir, registering it on first
use. An existing pre-projects `.avairy/` is adopted automatically on first start — when core ran
inside a git repo, that repo becomes a single-project workspace.


**Bringing history along.** When you register a dir that a core ran in before (`project create <id>
--path <dir>`, or the "+" tab), its old history in `<dir>/.avairy` — a single-project core's journal,
board snapshot and hub, or the matching project of an older workspace there — is **copied** into the
new project (the original stays untouched; the search index is rebuilt). Pass `--no-import` (or untick
the box in the dialog) to start empty. That old core's CA and join files aren't carried over: its
nodes join the new core again.
## Across machines (secure by default)

**Clearing history.** After a long session you can drop a project's journal — the consoles'
transcript, search and the history on disk — while keeping its tasks, notes, pending approvals, files
and the agents' own sessions: `avairy project history <id>` shows its size, `avairy project history
clear <id> [--keep 2000 | 7d | 12h] [--export backup.tar.gz]` clears it (the web console has the same in
⚙ → History). Sequence numbers continue, consoles reload onto the trimmed history, and who cleared it
is recorded. It needs `projects.manage` and can't be undone. For automatic pruning see
`--journal-retain` / `--journal-retain-mb`.

The recommended path uses a **self-managed CA and mutual TLS** — every node authenticates with a
client certificate, so there's no shared secret to leak and the channel is encrypted end to end.

**1. On your machine, start core** with its own CA and a project to share:

```sh
avairy core run --advertise <your-ip> --tls-auto --workspace ./project
```

`--advertise <your-ip>` is the host remote nodes dial; setting it binds core on `0.0.0.0:7700` and
serves the control channel, the operator API, **and the MCP bus (at `/mcp`)** over HTTPS — all on
that **one** port, so it's the only port remote nodes need to reach. (Use `--advertise-port` to pick
a port other than 7700; omit `--advertise` entirely for a local-only core.) `--tls-auto` creates and
persists a CA under `.avairy/`. `--workspace ./project` opens that dir as a project (see
[Workspaces and projects](#workspaces-and-projects)): it seeds the canonical workspace and keeps it
synced both ways, so every node gets a working copy and node edits flow back to your directory. (Use
`avairy core serve …` for the same thing headless, with no TUI.)

**2. Invite a node** — one bundled string carrying the core URL, the CA to trust, and a client
certificate (no token):

```sh
avairy core add-node --id linux-box --advertise <your-ip> > linux-box.join
```

**3. On the remote machine, join** with that single string and let the daemon run the agent:

```sh
avairy node join --join-file linux-box.join \
            --workspace ./repo --family claude
```

The node enrolls over mTLS (its identity is the certificate, not a shared token), syncs `./repo`
to/from the hub, and spawns the agent against a localhost-only MCP proxy. Because certificate auth
is **stateless**, the node transparently **re-enrolls if core restarts** — no operator action.

<details>
<summary><b>Simpler alternative: a temporary enrollment token</b></summary>

For a throwaway/one-session node, start core with `--allow-token-join`: it mints an **enrollment
token** (shown in the TUI / printed when headless, written to `.avairy/join`). The token a node
first joins with is **bound to that node**, so a restarted daemon rejoins with the same
`--token`/`--id`. (Without `--allow-token-join`, the only way in is a minted cert — secure by default.)

```sh
avairy core run --advertise <your-ip> --allow-token-join --workspace ./project

avairy node join --core http://<your-ip>:7700 \
            --token <enroll-token> \
            --id linux-box \
            --workspace ./repo \
            --family claude
```

(The MCP bus rides `/mcp` on `--core`, so there's nothing else to point the node at.)

Prefer mTLS for anything beyond a trusted LAN — a token is a bearer credential; a certificate is an
identity (and persists; a token node is treated as ephemeral).
</details>

Omit `--family` on the node to run **proxy-only** and launch the agent yourself against
`http://127.0.0.1:7800/mcp`.

### Walkthrough: a two-node fleet, end to end

A Claude agent on a Linux box and a Codex agent on a Mac, working one project over mTLS — then your
first question. Assume your machine is reachable at `192.0.2.10`.

**1. Start core** (your machine) with its own CA and the project to share:

```sh
avairy core run --advertise 192.0.2.10 --tls-auto --web --workspace ./project
```

The operator TUI opens. Core has written its CA to `.avairy/` and is serving control, operator API,
and the MCP bus over HTTPS on the one `:7700` port (bound `0.0.0.0`). `--web` also serves the
**browser console** —
core prints its URL (and the TUI's control line shows it), so you can drive the fleet from a browser
instead of, or alongside, the TUI.

**2. Invite each node** (a second terminal on the core machine):

```sh
avairy core add-node --id linux-box --advertise 192.0.2.10 > linux-box.join
avairy core add-node --id macos-box --advertise 192.0.2.10 > macos-box.join
```

Each `.join` is one line of text — the core URL, the CA to trust, and that node's certificate.
Copy them to the machines however you like (`scp`, paste, a secrets manager).

**3. Bring up the nodes.** On the **Linux** machine:

```sh
avairy node join --join-file linux-box.join --workspace ./repo --family claude
```

On the **Mac**:

```sh
avairy node join --join-file macos-box.join --workspace ./repo --family codex
```

Each node authenticates by certificate, pulls a working copy of `./project` into its `./repo`, and
spawns its agent. Within a couple of seconds both appear in the operator console's fleet line as
`linux-box` and `macos-box`.

**4. Ask the first question** — from the TUI or the browser console (the URL from step 1), let the
facilitator route it to whoever fits:

```
@facilitator the integration tests fail only on Linux — reproduce and report the failing case
```

The facilitator picks `linux-box` (it has `os=linux`) and assigns it; you'll see
`⇢ facilitator routed to linux-box` and the agent gets to work. Prefer to pick yourself? Address an
agent directly (`@linux-box …`), put it to the whole team so exactly one claims it (`@team …`), or
broadcast to everyone (`@all …`).

> No mTLS yet? Start core with `--allow-token-join` and swap step 2 for the enrollment-token flow in
> the collapsible section above — same walkthrough, a temporary token instead of a per-node cert.

## Security

avairy is built so that **the more secure option is the default, and the recommended path**. The
channels between machines support, in order of preference:

1. **Mutual TLS (recommended, default).** With `--tls-auto`, core runs its own CA and every
   participant authenticates with a client certificate. A node's identity is its node id, in the
   certificate's URI SAN (`avairy:<id>`); an **operator** certificate carries a *distinct* SAN, so a
   node can never pose as an operator. Cert auth is stateless, enabling transparent re-enrollment.
   Invite a node with `avairy core add-node`, a browser with `avairy core invite` (a one-time link
   that installs its certificate), or a remote TUI with `avairy core add-operator`. Operator
   certificates are recorded and revocable (`avairy core operators revoke`).
2. **TLS + a temporary token** — opt-in via `core run --allow-token-join`. Token enrollment is **off
   by default**; when enabled it's a deliberate, temporary path (per-node bound, auto-rotating), and
   a token-joined node is treated as ephemeral. The token is a bearer secret — prefer a cert.
3. **Bring-your-own certificate.** `--tls-cert` / `--tls-key` to serve the control channel with your
   own PEM cert (point nodes at the CA to trust with `--ca`).
4. **Plaintext / `--insecure`** — development only, on localhost. `--insecure` skips verification and
   exposes the channel to MITM; never use it off your own machine.

Other guarantees regardless of transport:

- **No credential handling.** Agent CLIs use their own logins; avairy stores none.
- **Human-gated risk.** Destructive commands, git mutations, and installs (and optionally edits)
  block on your approval and **fail closed** if unanswered.
- **Signed, operator-authored commits.** Agents *request* commits; you sign them.
- **Join bundles** package the URL + CA + credential into one string so the public CA always travels
  with the credential — never paste a token next to an untrusted endpoint.

## Coordinating the fleet

From the console you address the fleet by *intent*, so a question doesn't make every agent answer at
once:

| Address        | Behavior                                                                                                                                       |
|----------------|------------------------------------------------------------------------------------------------------------------------------------------------|
| `@<id>`        | One specific agent — wakes it and expects it to act.                                                                                           |
| `@all`         | Everyone answers (a true broadcast).                                                                                                           |
| `@team`        | Everyone sees it, but exactly **one** claims it and answers; the rest stand down.                                                              |
| `@facilitator` | A coordinator triages the request and **auto-assigns** the best-suited agent (or opens a `@team` claim), so you don't have to know who's free. |

Agents have the same vocabulary over MCP (`send_message`, `claim_response`, …), and a directed
message that matches no one is **rejected** so the sender knows — no silent drops.

<p align="center">
  <img src="assets/team-coordination-with-claim-mechanism.png" width="760"
       alt="A team request being claimed by one agent while the other agents stand down instead of duplicate-working the same thread.">
</p>
<p align="center"><sub>`@team` in action: one agent claims the request, everyone else sees the ownership decision and stands down.</sub></p>

<p align="center">
  <img src="assets/direct-agent-communication.png" width="760"
       alt="One agent sending a direct message to another agent to request a final cross-host confirmation and receiving the follow-up result in the shared conversation.">
</p>
<p align="center"><sub>Direct agent-to-agent handoff: one peer asks another for the final cross-host confirmation and the conversation stays visible to the operator.</sub></p>

**Approvals.** Gated actions appear on the **Approvals** tab: allow once, allow that kind from that
agent for the session, or deny. **Budgets.** `-budget` / `-agent-budget` (USD) warn you and interrupt
an agent (or the whole fleet) when spend crosses a cap. **Idle sleep.** `-idle-sleep` parks an idle
agent (freeing its subprocess) and respawns it on the next directed message.

When an agent gets stuck — repeating or circling the same actions, or reporting itself blocked — the
facilitator steps in, built for unattended runs. A cheap detector spots the incident; a one-shot call to
the core's model (Haiku by default) gets a brief of what the agent actually did and got back, the
messages it received, what core knows (its task, approvals it waits on, conflicts) and what was already
tried, and answers with one decision: a **specific hint** grounded in that output, a **handoff** to a
better-placed agent, **unblock** (telling it what external thing it waits on so it stops retrying),
**wait**, or **escalate** to you. Core enforces the policy: one decision per incident at a time, backing
off 5 → 15 → 60 minutes, never the same message twice, at most one interrupting message per incident,
and an escalation (`⚑ facilitator needs you`) once two attempts haven't helped. Every decision shows in
the consoles. Without a model (`-demo`), a rule-based brain does the same from the observed output.

<p align="center">
  <img src="assets/facilitator-interception.png" width="760"
       alt="The facilitator detecting a loop, interrupting the pattern, and sending back a fresh-look analysis with a different next step.">
</p>
<p align="center"><sub>The facilitator catching a loop and feeding back a clean-context `fresh_look` instead of letting blind retries continue.</sub></p>

## Use cases

- **Cross-OS / multi-platform development.** Keep an agent *on* each OS — macOS and Linux (and more)
  — working the same codebase. No more ferrying context between a Mac and a Linux VM for
  platform-specific code.
- **Reproduce and bisect OS-specific bugs.** The agent on the failing OS reproduces locally, and uses
  its on-node **read-only git mirror + scratch worktrees** to build and bisect past commits *on that
  machine* — without commit rights to the canonical repo.
- **Distributed applications.** Each agent owns a slice — backend, mobile app, a microservice — on
  its own machine/repo, coordinating over the bus and handing off through the journal.
- **Heterogeneous model ensembles.** Run Claude, Codex, and Grok on the same problem for diverse
  takes; ask any agent for a clean-context **`fresh_look`** second opinion; let the facilitator route
  by capability.
- **Environment- and hardware-bound work.** Put the agent where the resource is — a GPU box, an ARM
  machine, a license-locked toolchain, or a host with VPN access to a staging database.
- **Supervised parallel fan-out.** Several agents claim tasks from a capability-gated board and work
  in parallel while you watch spend, approve risky steps, and keep an auditable trail of every move.

<p align="center">
  <img src="assets/agent-handover.png" width="760"
       alt="A Linux agent delegating a macOS-specific reproduction to the macOS agent — a detailed handoff request with the exact repro command, followed by the Linux agent recording the ask and continuing its own work.">
</p>
<p align="center"><sub>Agent-to-agent handover: the Linux agent hands a macOS-specific reproduction to the macOS agent with the exact command, and keeps working — the whole delegation stays in the operator's view.</sub></p>

<p align="center">
  <img src="assets/cross-os-reconfirm.png" width="760"
       alt="Cross-OS reconfirmation: one agent asks the agent on the other OS to re-run a platform-specific check and report the ok/silent/fault result back into the shared conversation.">
</p>
<p align="center"><sub>Reproducing an OS-specific bug across hosts: the agent on the affected OS re-runs the check locally and reports back, so the platform-specific finding is confirmed where it actually happens.</sub></p>

## The operator console

One console, three ways to run it — all over the same operator API, all streaming the live journal:

- **Local TUI** — opens with `avairy core run`. Tabs for Conversation, Handovers, Tasks,
  Notes, Approvals, and Conflicts; a fleet line with per-agent status and spend; a command line with
  `@`-addressing, `/commit`, `/consult … /end` for disposable consult agents, and `/model @agent …`
  to change an agent's model or reasoning effort. The conversation renders markdown, tool activity,
  inline diffs, a live "…is working" indicator, and quick operator reactions (👍 / 👎 / ❌).

  <p align="center">
    <img src="assets/tui.png" width="820"
         alt="The avairy terminal console: header with control URL and enroll token, a fleet line, the conversation with rendered markdown, and the tab bar.">
  </p>
  <p align="center"><sub>The same console in the terminal — control/enroll details up top, fleet line, conversation, and tabs.</sub></p>

  <p align="center">
    <img src="assets/tui-notes.png" width="820"
         alt="The TUI Notes tab showing long-lived shared notes and findings that survive restarts and can be read by every agent.">
  </p>
  <p align="center"><sub>The TUI Notes tab: durable shared memory for findings, decisions, and follow-ups.</sub></p>

  <p align="center">
    <img src="assets/tui-reactions.png" width="820"
         alt="The TUI conversation with quick operator reactions on agent messages and rendered markdown in the transcript.">
  </p>
  <p align="center"><sub>The TUI conversation view: rendered markdown, tool traces, and operator reactions on recent agent messages.</sub></p>

- **Remote TUI** (`avairy tui connect`) — the same interface attached over the network:

  ```sh
  # URL + CA + credential in one bundle
  avairy tui connect --join-file .avairy/operator-join
  ```

- **Browser** — a chat-first console mirroring the TUI, served at `/operator/ui` when core is started
  with **`--web`** (off by default). Core prints the ready-to-open URL; you get the conversation,
  fleet, tasks, notes, approvals, and conflicts, all over the same operator API and live journal
  stream as the TUI. The browser adds a richer diff modal for edits, strong markdown rendering
  for long technical updates, and a per-agent **⚙** control to change model / reasoning effort on
  the fly (with a model picker populated from what that family exposes).

  <p align="center">
    <img src="assets/webui-cross-agent-cooperation.png" width="820"
         alt="The browser console mid-conversation while two agents coordinate across hosts and report results in the shared transcript.">
  </p>
  <p align="center"><sub>The browser console during cross-agent coordination — the operator sees the whole handoff, not just the final answer.</sub></p>

  <p align="center">
    <img src="assets/webui-diff-viewer.png" width="820"
         alt="The browser console's inline diff viewer showing a file edit with syntax-highlighted additions and removals.">
  </p>
  <p align="center"><sub>The browser diff viewer for file edits and approvals.</sub></p>

  <p align="center">
    <img src="assets/webui-markdown-rendering.png" width="820"
         alt="The browser console rendering a long technical agent update with lists, inline code, and emphasized conclusions.">
  </p>
  <p align="center"><sub>Long-form technical updates stay readable: markdown, inline code, and structured summaries render directly in the transcript.</sub></p>

**Operator auth** is the operator token by default, or — preferred — an **mTLS operator
certificate**, which needs core running with `--tls-auto`:

- **A browser: `avairy core invite --name <who>`** prints a one-time link. Opening it offers core's
  CA (so the browser trusts core) and a personal certificate (`.p12` plus the password to import it
  with), and switches to the console once the browser presents the certificate. From then on the
  console opens with no token in the URL. The link works until its certificate is first used, or
  until it expires (`--expires`, default 24h); send it to someone else to give them access.
- **A remote TUI (or a browser, by hand): `avairy core add-operator`** mints one identity and writes
  both a password-protected `operator.p12` and a join bundle for `avairy tui connect --join-file`.
- **`avairy core operators`** lists users, issued certificates (with when each was last seen) and
  invite links; **`avairy core operators revoke <name|serial|invite-id>`** locks them out.
  Certificates are valid for a year.

**Users, roles and permissions.** A user is the name on their certificate; the operator token acts as
`owner` and may do everything. Each user has a default role, optionally overridden per project:

| Role       | May                                                                                                   |
|------------|-------------------------------------------------------------------------------------------------------|
| `none`     | nothing — the project is hidden                                                                       |
| `viewer`   | `view`: watch the stream, state, history and search                                                   |
| `operator` | also `message`, `interrupt`, `approve`, `resolve`, `consult`, `agents.configure` (model, compact, clear), `commit` |
| `admin`    | also `projects.manage` (edit, archive, delete, export), `projects.attach`, and — workspace-wide — `projects.create`, `enroll`, `operators.manage` |

```sh
avairy core invite --name alice --role none --grant api=operator --grant web=viewer
avairy core operators role alice viewer          # default role
avairy core operators grant alice api admin      # one project (ungrant to drop it)
```

Every route checks its permission; consoles hide what you can't use and only list projects you can
see (approvals from other projects included). In the web console, admins manage it all without the
CLI: the **⚙ on the active project tab** edits the project, attaches/detaches nodes (greyed out with
the reason when a node can't be attached), exports, archives, and unarchives/deletes archived
projects; the **operators** button manages users' roles, invite links and certificates. Deep links:
`…/operator/ui#settings`, `…/operator/ui#operators`. Actions are attributed: messages, approvals, conflict
rulings, commits, consults and project changes record who did them, and other operators' messages
show their name. A new invite's user defaults to `operator`; whoever creates a project becomes its
admin. Certificates issued before roles existed keep full access until you set a role.

## Concepts

- **Bus** — the message router. Agents and the operator exchange addressed messages; everything is
  journaled.
- **Task board** — `post_task` / `claim_task`, with claims gated by node **capabilities** (e.g.
  `requires: os=linux`), so only a fitting agent can take a task.
- **Blackboard** — durable shared memory: `note(key, text)` / `read_notes(prefix?)` for context,
  decisions, and findings that survive restarts and feed `fresh_look`.
- **File-sync hub** — the canonical workspace on core. Nodes sync diffs both ways; conflicts route to
  the responsible agent, or to the operator's **Conflicts** tab when there's no clear owner.
- **Consults** — disposable clean-slate agents you can open from the console (`/consult …`) for a
  second opinion without disturbing an in-flight worker's persistent session.
- **Reconfigure** — change a running agent's model or reasoning effort from the console. It's applied
  live where the family's protocol allows (Codex per-turn overrides, Claude's `set_model`), otherwise
  deferred to the next idle boundary as a respawn that resumes context — never mid-turn.
- **Facilitator** — watches for stuck or looping agents and, per incident, decides one grounded step
  (hint, handoff, unblock, wait, escalate) under a backoff/no-repeat policy; on `@facilitator`, triages
  and assigns (a request for an agent that isn't connected goes back to its sender).
- **Gating** — the human-in-the-loop policy: safe actions run free, risky ones block for approval
  (Claude via its PreToolUse hook, Codex via app-server approvals, Copilot/Grok via ACP).
- **Journal** — an append-only, event-sourced log per project, under `.avairy/projects/<id>/`. The board, blackboard,
  and console history all rebuild from it; it replays on restart.

## Command reference

One binary, `avairy`, with subcommand groups. Flags are `--double-dash`. `avairy <cmd> --help`
prints the full set; `avairy version` prints the build.

### `avairy core run` / `avairy core serve` (core; `run` attaches the TUI, `serve` is headless)

| Flag                       | Default  | What it does                                                                                                                            |
|----------------------------|----------|-----------------------------------------------------------------------------------------------------------------------------------------|
| `--demo`                   | off      | Spawn mock agents `alice`+`bob` (zero credits) to try the loop.                                                                         |
| `--live`                   | off      | Run `alice` as a real agent on the bus.                                                                                                 |
| `--family`                 | `claude` | Live agent family: `claude` \| `codex` \| `copilot` \| `grok`.                                                                          |
| `--model`                  | `haiku`  | Model for the live agent (kept cheap by default).                                                                                       |
| `--send <msg>`             | —        | One-shot: send to a local `alice`, print the journal, exit.                                                                             |
| `--advertise <host>`       | —        | Host/IP remote nodes dial; setting it serves control + operator API + MCP bus (`/mcp`) on one port, bound `0.0.0.0`. Omit ⇒ local-only. |
| `--advertise-port <port>`  | `7700`   | Port to bind (`0.0.0.0`) and advertise.                                                                                                 |
| `--journal-retain <dur>` / `--journal-retain-mb <n>` | 0 (keep all) | Drop sealed journal history past this age / size per project (only history the board snapshot covers). Archive first with `avairy project export`. |
| `--project <id>`           | last/only | Project to open (see `avairy project`).                                                                                                 |
| `--workspace <dir>`        | —        | Project dir to open; registered as a new project (named after the dir) on first use. Seeded/synced into the canonical hub.              |
| `--tls-auto`               | off      | **Recommended:** self-manage a CA and serve control + bus over TLS (enables mTLS).                                                      |
| `--allow-token-join`       | off      | Allow temporary token-based node enrollment (default: mTLS cert joins only).                                                            |
| `--tls-cert` / `--tls-key` | —        | Serve the control channel with your own PEM cert/key instead.                                                                           |
| `--gate-edits`             | off      | Also require operator approval for file edits (not just risky commands).                                                                |
| `--operator-token <tok>`   | random   | Bearer token for the remote operator API / web console.                                                                                 |
| `--web`                    | off      | Serve the browser operator console at `/operator/ui`.                                                                                   |
| `--budget <usd>`           | 0 (off)  | Fleet spend cap: cross it and every agent is interrupted (you're warned).                                                               |
| `--agent-budget <usd>`     | 0 (off)  | Per-agent spend cap: cross it and that agent is interrupted.                                                                            |
| `--idle-sleep <dur>`       | 0 (off)  | Park an idle core agent (e.g. `10m`); the next directed message respawns it.                                                            |

**`avairy core add-node --id <node> --advertise <host>`** issues an mTLS client-cert join (prints
it). **`avairy core add-operator --advertise <host>`** mints an operator identity → a browser `.p12`
plus a join for `tui connect` (`--out-join`). (Both take `--advertise-port` to override the default
`7700`.) **`avairy core invite --name <who>`** prints a one-time link that installs an operator
certificate in a browser; **`avairy core operators [list | revoke <name|serial|invite-id>]`**
manages issued certificates and invites. Both talk to the core running in this workspace.
`avairy hook …` is the internal PreToolUse shim (not run by hand).

### `avairy node join` (the agent daemon — one per agent)

| Flag                                  | Default          | What it does                                                                          |
|---------------------------------------|------------------|---------------------------------------------------------------------------------------|
| `--join <str>` / `--join-file <path>` | —                | **Recommended:** one bundled string — core URL + CA + token/cert.                     |
| `--core <url>`                        | —                | Core control API URL (if not using a join)                                            |
| `--token <tok>`                       | —                | Enrollment token (or a client cert via a join bundle).                                |
| `--id <name>`                         | —                | Node id — also the agent's bus identity.                                              |
| `--os <name>`                         | host OS          | OS capability this node advertises.                                                   |
| `--workspace <dir>`                   | —                | Local dir synced to/from the canonical workspace; with `--project`, the node's workspace root (project `<id>` syncs into `<dir>/<id>`). |
| `--project <id>`                      | core's primary   | Project the agent works in; repeat for several (one session each, one proxy port: `/p/<id>/mcp`). The operator can attach/detach more at runtime (`avairy project attach`). |
| `--own-repos`                         | off              | Let core run git (history, signed commits, bundles) here for projects this node owns. |
| `--allow-project <id>`                | any              | Projects the operator may attach this node to (repeatable).                          |
| `--max-active <n>`                    | 0 (no cap)       | Run at most n of the node's agents at once; more wakes wait for a slot. Needs `--idle-sleep`. With `--project`, sessions start asleep and spawn on their first message. |
| `--proxy <addr>`                      | `127.0.0.1:7800` | Local MCP proxy listen address the agent connects to.                                 |
| `--interval <dur>`                    | `2s`             | Sync/heartbeat cadence.                                                               |
| `--family <fam>`                      | —                | Spawn & drive the agent here (`claude`/`codex`/`copilot`/`grok`); empty = proxy-only. |
| `--model` / `--role`                  | —                | Tune the spawned agent.                                                               |
| `--effort <level>`                    | —                | Reasoning effort for the spawned agent (family-specific, e.g. claude `low`…`max`).    |
| `--auto-compact <tokens>`             | 0 (family dflt)  | Auto-compact the agent's context past N tokens so long sessions don't blow the window (codex).       |
| `--gate-edits`                        | off              | Gate the spawned agent's file edits.                                                  |
| `--idle-sleep <dur>`                  | 0 (off)          | Park the idle agent; the next directed message respawns it (resuming its session).    |
| `--ca <file>` / `--insecure`          | —                | Trust a PEM CA for an https core / skip verification (dev only).                      |

### `avairy tui connect` (remote operator console)

| Flag                                  | What it does                                                                     |
|---------------------------------------|----------------------------------------------------------------------------------|
| `--join <str>` / `--join-file <path>` | Attach with one bundle (core's `.avairy/operator-join`, or `core add-operator`). |
| `--core <url>`                        | Core control API URL (if not using a join).                                      |
| `--token <tok>`                       | Operator API token.                                                              |
| `--ca <file>` / `--insecure`          | Trust a PEM CA for an https core / skip verification (dev only).                 |

### `avairy project` (manage the workspace's projects)

Run in the workspace root. Uses the core running there, else edits the workspace directly; the
`tui connect` flags above target a remote core instead.

| Command                                                   | What it does                                                                            |
|-----------------------------------------------------------|-----------------------------------------------------------------------------------------|
| `list`                                                    | List projects with state and dir.                                                       |
| `create <id> [--init \| --clone <url> \| --path <dir> \| --owner <node>]` | Register a project: new empty repo, a clone, an external dir, adopt `./<id>`, or no dir on core (the repo is on node `<node>`). |
| `set <id> [--name …] [--description …]`                   | Edit display name / description.                                                        |
| `archive <id>` / `unarchive <id>`                         | Make a project read-only and back (the open one can't be archived).                     |
| `attach <id> <node>` / `detach <id> <node>`               | Add/remove a project for a node's agent (needs `--advertise`; the node joined with `--project`). |
| `export <id> [file]`                                      | Save the project as a `.tar.gz`: its state (journal, board, notes, hub) plus a git bundle of its repo. |
| `delete <id> [--purge-dir [--force]] [--yes]`             | Delete an archived project's state; its dir is kept unless `--purge-dir` (never external; refused with uncommitted/unpushed work unless `--force`). |

## Project status

avairy works end to end: four agent families verified live on the bus (Claude Code and Codex on
native adapters, Copilot and Grok via a generic ACP engine), single-machine and distributed paths,
fsnotify-driven cross-OS file sync, agent- and operator-reconciled conflicts, the blackboard +
`fresh_look`, the facilitator with loop detection, human-in-the-loop gating across all families, git
(history, gated signed commits, on-node read-only mirror + scratch worktrees), TLS + self-managed CA
+ mTLS on both the control channel and the MCP bus, journal state-resume, team/facilitator
coordination, runtime model/effort reconfigure (live or idle-respawn per family), and a remote
operator console (standalone TUI and browser).

See **[STATUS.md](STATUS.md)** for the detailed picture and remaining work.

## Build from source

Most people should install a release (see [Install](#install)). To build it yourself — or to hack on
avairy — you need **Go 1.26+**:

```sh
go build ./...   # produces ./avairy
go test ./...
```

This produces one binary, **`avairy`**, with subcommands: `core` (run core + the operator TUI),
`node` (the agent daemon), `tui` (the remote console), and `core add-node`/`add-operator` (invite
participants). To run straight from a checkout without installing, substitute `go run ./cmd/avairy`
for `avairy` in any command above — e.g. `go run ./cmd/avairy core run --demo`. See
**[BUILD.md](BUILD.md)** for cross-compiling and packaging.

## Further reading

- **[ARCHITECTURE.md](ARCHITECTURE.md)** — how avairy is built: subsystems, data flows, and the map of the code.
- **[DESIGN.md](DESIGN.md)** — the original design intent and the reasoning behind it.
- **[ADAPTERS.md](ADAPTERS.md)** — how each agent family is driven and gated.
- **[BUILD.md](BUILD.md)** — building and packaging the binaries.
- **[STATUS.md](STATUS.md)** — what's built and what's next.

## License

avairy is released under the [MIT License](LICENSE).
