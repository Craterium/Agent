<p align="center">
  <img src="docs/readme/banner.png" alt="craterium agent" width="1280">
</p>

<p align="center">
  Runs Minecraft servers on more machines for a <a href="https://github.com/Craterium/Craterium">Craterium</a> panel.<br>
  One binary, outbound connection only, no open ports on the node.
</p>

<p align="center">
  <a href="#install">Install</a> ·
  <a href="#configuration">Configuration</a> ·
  <a href="#security-notes">Security</a> ·
  <a href="https://github.com/Craterium/Craterium">Panel</a>
</p>

The panel host is a node out of the box. Install the agent on any other machine and its servers show up in the same panel, with the same console, files, backups, players and schedules as the panel's own.

```mermaid
flowchart LR
  P([Players]) -- "survival.example.net" --> PX
  subgraph host["Panel host"]
    PX[Built-in proxy] --- UI[Craterium panel]
  end
  subgraph node["Node"]
    A[craterium-agent] --> S1[Survival]
    A --> S2[Creative]
  end
  A -- "outbound wss, one stream per player" --> UI
```

## How it works

- **Outbound only.** The agent dials the panel (`wss://<panel>/api/agent/v1/connect`) with the node token. A node needs no open inbound port, so it can sit behind NAT or a home router.
- **The same runtime as the panel.** Servers run natively (Java on the node) or in Docker, through [`pkg/serverrt`](https://github.com/Craterium/Craterium/tree/main/pkg/serverrt), the code the panel uses for its own local node.
- **Players connect through the panel.** Players join on the panel's proxy. For each player the agent opens its own stream to the panel and connects it to the server's port on the node, so a slow player never stalls the others. Every player's traffic passes through the panel host, so the panel's bandwidth limits how many players it can carry.
- **Servers outlive the agent.** When the agent restarts (for an update), running servers keep running and are reconnected.
- **Backups stay on the node.** The panel decides when to back up, restore and delete (schedules, retention, pausing saves). The agent writes the archives to `<data_dir>/backups/<server id>`, readable by the agent's user only. With S3 set up in the panel it uploads them from the node; the panel sends the S3 settings with each job and the agent never stores them. A restore that a crash interrupted is rolled back when the agent starts.
- **Single files from a backup.** The panel can browse a backup on the node, preview files, and restore chosen files or folders without unpacking the whole archive. Backups uploaded in the panel are sent to the node too, with or without S3.

Not in this version: game traffic straight to the node (players always connect through the panel's proxy).

### Versions

Keep the agent at the version the panel's release notes name. **Agent 0.4.0** goes with **panel 0.6.0** and adds receiving uploaded backups without S3, progress for backups and restores, and browsing backups to restore single files. An older agent keeps working with a newer panel; the panel asks you to update the agent only for the features it lacks.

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

The installer downloads the release archive and `checksums.txt`, refuses to install if the sha256 does not match, and, if [cosign](https://docs.sigstore.dev/cosign/system_config/installation/) is installed, also checks that `checksums.txt` was signed by this repository's release workflow. It then installs `/usr/local/bin/craterium-agent`, creates the system user `craterium-agent` (no login shell, home is the data folder), the data folder `/var/lib/craterium-agent` (0750), the config `/etc/craterium-agent/config.toml` and the systemd unit `craterium-agent.service` (enabled and started). It never prints the token.

| Option | |
|---|---|
| `--panel URL`, `--token TOKEN` | Required on the first install. Later runs keep the config and replace only what you pass. |
| `--token-file FILE` | Read the token from a file instead, so it stays out of `ps` and your shell history. |
| `--version VERSION` | A specific release, e.g. `1.2.0` (default: the latest). |
| `--data-dir DIR` | Another data folder (the installer allows it in the unit's sandbox). |
| `--no-start` | Install and enable the service, but do not start or restart it. |
| `--uninstall` | Stop and remove the service and the binary. Keeps the config, the data folder and the user, and prints how to remove them. |

To upgrade, run the installer again. Running servers keep running while the agent restarts.

To run Docker servers as well, the agent's user needs the Docker socket. The installer does not do this for you (see [Security notes](#security-notes)):

```bash
sudo usermod -aG docker craterium-agent && sudo systemctl restart craterium-agent
```

The service runs in a systemd sandbox that native servers inherit: the file system is read-only except the data folder, `/tmp` and `/var/tmp`, and `/home` is hidden. Change it with `sudo systemctl edit craterium-agent`, not in the unit file (an upgrade replaces that).

**Windows and macOS:** the [releases](https://github.com/Craterium/Agent/releases) have archives with the binary (Windows amd64, macOS arm64), but no installer or service. Run `craterium-agent -config <file>` yourself. These builds are less tested than Linux.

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

The image has no Java, so it runs Docker servers only. It runs as root, because it needs the Docker socket (which is root on the node anyway). It is signed with cosign and carries an SBOM and provenance; the release notes show how to verify it.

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

- The node token lets anyone holding it act as this node towards the panel: they can see the commands sent to its servers and answer for them. Keep the config readable by the agent's user only (the installer makes it 0640, owned by `root:craterium-agent`: the agent can read it but not change it, and nobody else can read it). Rotate the token in the panel if it leaks.
- **Native servers run as the agent's own user.** A plugin can read the node token and, if that user is in the `docker` group, take over the host through the Docker socket. Prefer Docker servers, and do not add the agent user to `docker` on nodes that only run native servers.
- Access to the Docker socket is root on the node. That is how Docker works, not something specific to Craterium.

## Development

```bash
go build ./cmd/craterium-agent
```

`make help` lists the targets: `make check` runs what CI runs (vet for every release target, tests, third-party notices, shellcheck), `make notices` regenerates `THIRD_PARTY_NOTICES.txt` after a dependency changes (CI fails if it is stale or a license is not allowed with AGPL-3.0), `make docker` builds the image.

To work against an unreleased panel checkout, use a `go.work` (it is git-ignored):

```bash
go work init . ../craterium
```

<details>
<summary><b>Releasing</b></summary>

Push a tag on main:

```bash
git tag -a v1.2.0 -m v1.2.0
git push origin v1.2.0
```

`.github/workflows/release.yml` runs CI first, then:

- GoReleaser builds the archives (Linux amd64 and arm64 with `install.sh` and the systemd unit, Windows amd64, macOS arm64), `checksums.txt` and its keyless cosign signature, and creates the GitHub Release with `install.sh` as an asset of its own. The panel's install command downloads `releases/latest/download/install.sh`, so the newest release that is not a pre-release must have it.
- The image `ghcr.io/craterium/agent` is built for linux/amd64 and linux/arm64, pushed as `1.2.0`, `1.2`, `1` and `latest` (pre-releases such as `v1.3.0-rc.1` get only their own tag; `v0.x` gets no major tag), signed with cosign, with SBOM and provenance, and scanned with Trivy (report only).

`install.sh` checks the signature for the identity `https://github.com/Craterium/Agent/.github/workflows/release.yml@refs/tags/<tag>`: keep the signing in `release.yml`. Test a release locally without publishing with `make snapshot` (needs GoReleaser).

The README banner comes from the panel repository: `python3 docs/readme/banner.py agent <path to this repo>/docs/readme`.

</details>

## License

AGPL-3.0-only, like the panel.
