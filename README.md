<img src="assets/keeper-avatar.png" alt="Keeper avatar" width="140">

# Latch

Latch gives AI agents a limited API for monitoring and managing Linux servers
over [MCP](https://modelcontextprotocol.io). It enforces access rules and
approvals. It contains no LLM.

Agents can inspect resources and request named actions. They cannot run
arbitrary commands, even with your approval. Latch is pre-release software.

## Install

Latch runs as a native binary under systemd on Linux:

```sh
curl -fsSL https://raw.githubusercontent.com/mhmdxsadk/latch/main/scripts/install.sh | sudo sh -s -- --agent-user <agent-user>
```

The installer verifies the download, installs the binaries and writes example
configs. It does not start the service. Pass `--version X.Y.Z` to pin a release,
or run it again to upgrade without replacing your config.

Edit `/etc/latch/config.yaml` to exclude sensitive resources and choose which
ones always need approval. See [the example config](config/example.yaml) for
all options.

```sh
sudo nano /etc/latch/config.yaml
sudo latch validate --config /etc/latch/config.yaml
sudo systemctl enable --now latch
sudo latch doctor
```

Without `--config`, `latch` and `latch-telegram` use the file their systemd
service starts with. To keep the config elsewhere, override `ExecStart` in a
unit drop-in and every command follows it. If there is no such unit, they use
`/etc/latch/config.yaml` and `/etc/latch/telegram.yaml`.

## Connect an agent

The agent runs as a normal Linux user in `socket_group`, which defaults to
`latch-agents`. It connects through `/run/latch/latch.sock`. Latch checks
group membership with kernel-verified peer credentials and refuses root's group.

[Docker Agent](https://docs.docker.com/ai/docker-agent/features/remote-mcp/)
can connect directly:

```yaml
toolsets:
  - type: mcp
    remote:
      url: "unix:///run/latch/latch.sock"
      transport_type: "streamable"
```

## Access and approvals

- Resources are visible by default. Exclude containers, units, files and
  network addresses in the config. Excluded resources behave as if they do
  not exist. Review exclusions when adding containers.
- Reads run without approval. Restarts run automatically, up to 5 per resource
  per hour. Further restarts and all other changes need approval.
- List containers or units under `docker.approve` or `systemd.approve` to
  require approval for every change, including restarts.
- Latch always requires approval for critical services such as Docker, SSH,
  networking, firewalls and Latch itself. Non-service units also need approval.
- Containers use exact names, and units use full names. IDs and aliases cannot
  bypass exclusions. Invalid or disallowed requests fail closed.
- Every tool call goes to a structured audit log.

### Root and secrets

Latch runs as root to read host files, use Docker and manage systemd. The agent
must not run as root or have access to Docker's socket. Docker access lets it
become root and bypass Latch.

File tools block credentials, private keys, `.env` files, Latch's state and
config, agent home directories, and excluded containers' mounted and compose
paths. The [example config](config/example.yaml) lists the built-in blocks and
explains how to add your own.

Text that looks like a secret is replaced with `[hidden]`. This is best effort;
exclusions are the main protection. Docker settings never include environment
variables or command lines.

Network tools can reach the host and LAN. They block excluded containers and
their published ports, `network.exclude` entries and cloud metadata addresses.
Latch checks resolved addresses and redirects to prevent bypasses.

## Tools

| Area | Read tools |
| --- | --- |
| Host | `host_load`, `host_memory`, `host_disk`, `host_ports` |
| Docker | `docker_list`, `docker_status`, `docker_settings`, `docker_usage`, `docker_events`, `docker_logs` |
| systemd | `systemd_list`, `systemd_unit_status`, `systemd_failed`, `systemd_logs` |
| Files | `file_read`, `file_list`, `file_find`, `file_grep`, `file_backups` |
| Network | `net_ping`, `net_dns`, `net_tcp`, `net_traceroute`, `net_http_get` |
| Requests | `request_status`, `request_list` |

Changes use `docker_restart`, `docker_stop`, `docker_start`,
`docker_remove`, `docker_compose_up`, `docker_compose_project_up`, `systemd_restart`,
`systemd_stop`, `systemd_start`, `file_edit`, `file_create`, `file_restore`,
`file_move`, `file_delete`, `dir_create` and `http_request`.

`docker_compose_up` updates one service of a running project.
`docker_compose_project_up` starts every service of a project from a folder with
a compose file. The folder name becomes the project name. The owner approves
the folder and the compose file's content, and the request fails if the file
changes before the decision. It refuses a project that has excluded containers
or whose name or folder belongs to another project.

`file_move` renames a file or folder on one filesystem. Nothing is copied or
replaced, so a folder keeps its owner, permissions and contents. It refuses a
symlink, a mount point and a folder that holds a path Latch keeps out of
reach.

`file_delete` deletes one text file of at most 1 MiB, after keeping a backup, or
one empty folder. It never deletes a folder's contents, a symlink or a mount
point.

`limits` bounds log output. File reads and searches have bounds too, and Latch
refuses binary files. `net_http_get` sends a plain GET without agent-supplied
headers or cookies. `http_request` supports POST, PUT, PATCH and DELETE, requires
approval and does not follow redirects.

## Review a change

Use Telegram's Approve and Deny buttons, or run these commands as root:

```sh
sudo latch pending       # inspect waiting requests
sudo latch approve 42
sudo latch deny 42
sudo latch requests      # recent outcomes
```

If a request is too long for Telegram, it has no Approve button. Review it
with `latch pending` and approve it from the CLI.

Approval runs exactly the displayed request, once. The agent cannot approve
its own requests. Only root can use the separate admin socket at
`/run/latch/admin.sock`.

Requests expire after an hour and live in memory, so restarting Latch forgets
them. IDs keep counting across restarts.

### File changes and recovery

File edits apply only changed lines. An unchanged line showing `[hidden]`
keeps its real value. Files with secrets spanning multiple lines cannot be
edited. Latch preserves ownership, permissions and line endings.

Latch backs up a file before changing it and keeps the newest three backups per
path. List them with `sudo latch backups /etc/nginx/nginx.conf`.

For a file change with a restart, Latch checks the container's health for up
to 2 minutes, or waits 30 seconds for a unit or a container without a health
check. It returns the result and recent logs. Compose file changes use
`docker compose up` to apply them.

If the service does not come up, Latch files an undo request. Approve it to
restore now, deny it to keep the change, or leave it to restore automatically
after 10 minutes. An undo does nothing if the file has changed again. Undo
requests also live in memory and are lost if Latch restarts.

## Telegram

`latch-telegram` is a separate program installed alongside Latch. It sends
approval requests to a private chat with your bot. Approving or denying edits
the same message with the outcome.

To set it up:

1. Create a bot with [@BotFather](https://t.me/BotFather). Create a root-only
   token file with `sudo install -m 600 /dev/null /etc/latch/telegram-token`,
   then put the token in it.
2. Copy `/etc/latch/telegram.example.yaml` to `/etc/latch/telegram.yaml`.
   Set `token_file` to the token path. For a secrets manager's env file, also
   set `token_key` to the variable name. Set `owner_id: 0`.
3. Validate and start the bridge:

   ```sh
   sudo latch-telegram validate
   sudo systemctl enable --now latch-telegram
   ```

4. Send any message to your bot. Until it has an owner, the bot replies with a
   one-time code and a Copy command button. Run the command on the server, for
   example `sudo latch-telegram pair ABCD-EFGH`. It names the account that got
   the code and asks you to confirm. It writes `owner_id`, and the running
   bridge picks it up within a few seconds without a restart.
5. Check the setup with `sudo latch-telegram doctor`.

A code works for 10 minutes and only for the account that received it, so
someone else messaging the bot first cannot pair. To pair a different account,
set `owner_id: 0` and restart the bridge.

Only the paired account gets replies, and only in a private chat. Enable
Telegram two-step verification because this account can approve server changes.
The bridge runs as root to reach the admin socket and manage the agent.
Keep its token in a root-only file outside the agent's reach.

### Chat with Keeper

Keeper is the example name for the agent in the chat. Configure `agent` to talk
to it in the same chat, or remove that section for approvals only. Each turn
runs as the agent's Linux account. The
[Telegram example](config/telegram.example.yaml) covers the settings and the
Latch change-tool permissions needed with Docker Agent's restricted mode.

A thread is meant to solve one issue and then be settled. `/settle`
closes the current one and clears the chat, and your next message starts a
new thread. Telegram only deletes messages from the last 48 hours, so Latch
clears the chat by itself 46 hours after its oldest message. If you have been
quiet for two hours by then, it settles the thread too; if not, the thread
goes on with an empty chat. A thread you have sent nothing to for 72 hours
counts as settled as well, and your next message starts a new one. Settled threads stay in `/threads`, listed after the open
ones, and tapping one opens it again. Latch keeps up to 10 threads,
open and settled, each with its own Docker Agent database in the agent's home
(`~/.cagent/latch-sessions`) and a transcript in the bridge's state folder.
Past 10, Latch deletes the one you used least recently, with its database and
transcript.

Answers stream with a Stop button. When the agent requests a change, the
approval message replaces its answer. Latch writes that request from the
action itself. After your decision, the agent can check the result.

- `/threads` lists open and settled threads. Tapping one clears the
  chat, shows its messages again and continues it.
- `/settle` closes the current thread, clears the chat and starts fresh.
  Pending approval requests remain.
- `/stop` stops the current turn.
- `/login` signs the model provider in. It exists when `agent.login` is set.
- `/help` lists commands.

`/settle`, the automatic clearing and reopening a thread share one status note.
Latch edits it each time instead of sending another, because Telegram cannot
delete messages older than 48 hours and a new note per thread would pile up. If
you clear the chat history by hand, the next command sends a fresh note.

Enable `agent.images` for photos and JPEG or PNG files only if the model
supports images. Albums arrive as one turn. Images go to the model provider
and remain in the thread database until Latch deletes the thread;
text redaction does not apply to them.

Telegram bot chats are not end-to-end encrypted. Logs, files and images you
send pass through Telegram's servers.

### Automatic review

Asking you about every change is slow, and a tap you approve without reading
protects nothing. With `agent.review` set, a reviewer model checks each change
the agent asks for, and the ones it judges safe run without a tap. The
others show the usual message with Approve and Deny, plus a line saying why
you are asked ("Asking you: it changes the firewall."). Without `agent.review`,
every change asks you, as before.

The reviewer is a second Docker Agent run with no tools
([example](config/reviewer.example.yaml)), under the agent's account and with
the agent's own arguments, so it signs in the same way. For each change it sees
your last six messages in the thread and the exact change, and answers
`SAFE` or `ASK`. It says `SAFE` only when your messages ask for the change,
the change does no more than that, and it is easy to undo. It never sees the
agent's own reasoning.

What decides, in order:

1. **Always asks you, without a reviewer:** web requests (`http_request`),
   `file_delete`, `docker_remove`, files and folders in system locations
   (`/etc`, `/usr`, `/boot`, `/root`, Latch's own state, cron) or named
   `.ssh`, `sudoers` or like a key file, and the `ssh` and Latch services. A model reading text the agent wrote is the weak
   spot, so these never depend on its answer.
2. **The reviewer:** `SAFE` runs the change. `ASK` asks you.
3. **Everything else asks you:** a reviewer that fails, times out, answers
   with anything but one clear line, or a change too large for the reviewer to
   read in full. The review can never approve more than the answer `SAFE`.

A change the review approved shows "approved automatically" in its message,
the agent is told how it ended like after your own tap, and the request
records `decided_via: auto`. The reviewer's reason goes to the
`latch-telegram` log (`journalctl -u latch-telegram`), and so does the cause
when a review fails, times out or gives an answer that cannot be read. Blocked paths,
excluded containers, backups and the audit log work as before; the review only
replaces your tap.

The review is a model, not a guarantee: text inside a change, such as a file
diff, can try to talk it into `SAFE`. That is why the floor above exists.
Every review sends your last messages and the change
(including file diffs) to the same model provider as the agent, and costs one
extra model call per change.

### Sign in to the model

With `agent.login: chatgpt`, `/login` signs the agent in to a ChatGPT account.
Use it for the first sign-in and again when it expires. A turn that fails
because the sign-in is gone tells you to send `/login`.

1. Send `/login` and tap Sign in with ChatGPT. Set Telegram to open links in
   your own browser first (on iPhone, Settings, Data and Storage, Open Links
   In; on Android, Settings, Chat Settings, In-App Browser). Telegram's
   built-in browser cannot finish the sign-in, and the sign-in request lives
   in the browser that opens the link, so moving to another browser from
   there loses it.
2. Approve the sign-in. The browser then shows an error page, because OpenAI
   only allows the redirect `http://localhost:1455/...`, which is your own
   device. Tap the address bar and copy the full address.
3. Paste it into the chat. Latch deletes your message at once, because the
   address holds a one-time code. It exchanges the code, writes
   `chatgpt-auth.json` in the agent's Docker Agent config directory as the
   agent's account, and runs `docker-agent doctor` to check the result.

The link works for 10 minutes. Docker Agent refreshes the login itself after
that. Latch never sends the tokens to the model or the chat. The pasted
address passes through Telegram's servers before Latch deletes it. Its code
works once, and only with a secret that Latch holds in memory, so the address
is useless to anyone else.

## License

[Apache-2.0](LICENSE).
