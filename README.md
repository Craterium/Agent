# Craterium Agent

Runs Minecraft servers on a node for a [Craterium](https://github.com/Craterium/Craterium) panel.

- **Outbound only.** The agent dials the panel (`wss://<panel>/api/agent/v1/connect`) with the node token. A node needs no open inbound port.
- **The same runtime as the panel.** Servers run natively (Java on the node) or in Docker, through [`pkg/serverrt`](https://github.com/Craterium/Craterium/tree/main/pkg/serverrt). That is the same code the panel uses for its own local node.
- **Game traffic goes through the panel.** Players connect to the panel's proxy. For each player the agent opens its own stream to the panel and connects it to the server's port on the node. Each player has their own TCP connection, so a slow player never stalls the others. Every player's traffic does pass through the panel host twice, so the panel's bandwidth limits how many players it can carry.
- **Servers outlive the agent.** When the agent restarts (for an update), running servers keep running and are reconnected.

Not in this version: files, config editing, backups and schedules of remote servers. The panel shows those for its local node only.

## Install

Add a node in the panel (Nodes, Add node). The panel shows the node token once, together with the commands below.

**Binary with systemd** (Linux, amd64 or arm64):

```bash
curl -fsSL https://github.com/Craterium/Agent/releases/latest/download/install.sh -o install.sh
```

```bash
less install.sh
```

```bash
sudo sh install.sh --panel https://panel.example.com --token crtn_...
```

**Docker** (Docker servers only):

```bash
docker run -d --name craterium-agent --restart unless-stopped --network host \
  -v /var/run/docker.sock:/var/run/docker.sock \
  -v /var/lib/craterium-agent:/var/lib/craterium-agent \
  -e CRATERIUM_AGENT_PANEL_URL=https://panel.example.com \
  -e CRATERIUM_AGENT_TOKEN=crtn_... \
  ghcr.io/craterium/agent:latest
```

Host networking lets the agent reach the servers' ports on the host's loopback. The data folder must have the same path inside the container and on the host, because the server containers mount it by its host path.

## Configuration

`/etc/craterium-agent/config.toml` (or `-config`). Every key can also be set as `CRATERIUM_AGENT_<KEY>`.

| Key | Default | |
|---|---|---|
| `panel_url` | | The panel's URL. Must be https; http works only for a panel on the same machine. |
| `token` / `token_file` | | The node token (`crtn_…`). |
| `data_dir` | `/var/lib/craterium-agent` | Servers live in `servers/`, the agent's state in `run/`. |
| `keep_servers_running` | `true` | Servers stay up when the agent stops. |
| `docker_socket` | `DOCKER_HOST` or `/var/run/docker.sock` | |
| `docker_data_dir` | detected | `data_dir` as the Docker host sees it, if the agent runs in a container and cannot detect it. |
| `log.level`, `log.format` | `info`, `text` | |

## Security notes

- The node token lets anyone holding it act as this node towards the panel: they can see the commands sent to its servers and answer for them. Keep the config readable by the agent's user only (the installer makes it 0600). Rotate the token in the panel if it leaks.
- **Native servers run as the agent's own user.** A plugin can read the node token and, if that user is in the `docker` group, take over the host through the Docker socket. Prefer Docker servers, and do not add the agent user to `docker` on nodes that only run native servers.
- Access to the Docker socket is root on the node. That is how Docker works, not something specific to Craterium.

## Development

```bash
go build ./cmd/craterium-agent
```

To work against an unreleased panel checkout, use a `go.work` (it is git-ignored):

```bash
go work init . ../craterium
```

## License

AGPL-3.0-only, like the panel.
