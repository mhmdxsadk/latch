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

Without `--config`, `latch` uses the file its systemd service starts with. To
keep the config elsewhere, override `ExecStart` in a unit drop-in and every
command follows it. If there is no such unit, it uses `/etc/latch/config.yaml`.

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

Run these commands as root, or use an approval front end such as
[Keeper](#approve-from-your-phone):

```sh
sudo latch pending       # inspect waiting requests
sudo latch approve 42
sudo latch deny 42
sudo latch requests      # recent outcomes
```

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

## Approve from your phone

Latch itself only has the command line above. Anything else that shows requests
and takes your answer is a separate program on the admin socket.

[Keeper](https://github.com/mhmdxsadk/keeper) is one such program. It sends
each request to a private Telegram chat with Approve and Deny buttons, and can
carry your chat with the agent too. It is not required, and Latch does not
depend on it.

To write your own, use the public [`api`](api) package: the request types and a
client for the admin socket. The admin socket is root-only and speaks JSON over
HTTP (`GET /v1/requests`, `POST /v1/requests/{id}/approve` and `/deny`); the
package documentation lists every endpoint, the `via` values that record where
a decision came from, and the error codes. The `/v1` prefix changes only with
an incompatible change.

## License

[Apache-2.0](LICENSE).
