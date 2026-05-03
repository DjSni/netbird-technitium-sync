# netbird-technitium-sync

Small Go application that reads NetBird peers from the NetBird API and automatically writes A/AAAA records to a Technitium zone.

## Behavior

- reads `GET /api/peers` from NetBird
- generates records from `name`, `dns_label`, optionally `hostname` and optionally `extra_dns_labels`
- writes records to Technitium in the zone `ZONE`, default `nb.lan`
- creates the zone automatically if `CREATE_ZONE=true`
- detects a Technitium cluster automatically via `/api/user/session/get`
- attaches newly created zones to the cluster catalog zone `cluster-catalog.<clusterDomain>` when cluster is active
- can also automatically attach existing zones to the cluster catalog zone
- marks all self-managed records with `managed-by=netbird-technitium-sync`
- only deletes outdated records that carry this marker
- supports multiple peers per label, e.g., round-robin for the same extra DNS label

## Important Cluster Notes

The app should point `TECHNITIUM_API` to the Technitium primary, not to a load balancer that might randomly hit a secondary.

When cluster is active and `CREATE_ZONE=true`, the app does:

1. Read session info
2. Check `clusterInitialized` and `clusterDomain`
3. Derive catalog zone as `cluster-catalog.<clusterDomain>`
4. Create zone with `catalog=<catalog-zone>`
5. Check zone options
6. If necessary, execute `/api/zones/options/set` with `catalog=<catalog-zone>`

If the zone already exists and `ATTACH_EXISTING_ZONE_TO_CLUSTER_CATALOG=true`, it will also be attached to the catalog if not already registered there.

## Configuration

| Variable | Default | Description |
|---|---:|---|
| `NETBIRD_API` | `https://api.netbird.io` | NetBird API URL |
| `NETBIRD_TOKEN` | - | NetBird Personal Access Token |
| `TECHNITIUM_API` | `http://technitium:5380` | Technitium API URL, ideally primary node |
| `TECHNITIUM_TOKEN` | - | Technitium API Token |
| `ZONE` | `nb.lan` | Technitium zone |
| `TTL` | `300` | TTL in seconds |
| `INTERVAL` | `5m` | Sync interval as Go duration |
| `RUN_ONCE` | `false` | Run once and exit |
| `ONLY_CONNECTED` | `false` | Only synchronize currently connected peers |
| `CREATE_ZONE` | `true` | Create zone automatically if not present |
| `CLUSTER_CATALOG_ZONE` | `auto` | `auto` = use `cluster-catalog.<clusterDomain>` when cluster is active; explicit catalog name possible; `none` disables catalog automation |
| `ATTACH_EXISTING_ZONE_TO_CLUSTER_CATALOG` | `true` | Automatically attach existing zone to catalog when cluster is active |
| `INCLUDE_PEER_NAME` | `true` | Use NetBird `name` and the left part of `dns_label` |
| `INCLUDE_HOSTNAME` | `false` | Additionally use NetBird `hostname` as record |
| `INCLUDE_EXTRA_DNS_LABELS` | `true` | Use NetBird `extra_dns_labels` |

## Start

```bash
cp .env.example .env
nano .env
docker compose up -d --build
```

One-time test run:

```bash
docker compose run --rm -e RUN_ONCE=true netbird-technitium-sync
```

DNS test:

```bash
dig @<technitium-primary-ip> server01.nb.lan
dig @<technitium-secondary-ip> server01.nb.lan
```

## Disable Catalog Automation

If you deliberately do not want to attach the zone to the cluster catalog:

```env
CLUSTER_CATALOG_ZONE=none
```

If you want to use a different catalog:

```env
CLUSTER_CATALOG_ZONE=my-catalog.example.local
```

## GitHub Action: Publish Docker Image to GHCR

The project includes a workflow under `.github/workflows/docker-publish.yml`.

It automatically builds the Docker image on push to `main` or `master`, on tags like `v1.0.0`, and manually via `workflow_dispatch`.

Published to GitHub Container Registry:

```text
ghcr.io/<owner>/<repo>:latest
ghcr.io/<owner>/<repo>:main
ghcr.io/<owner>/<repo>:sha-<commit>
ghcr.io/<owner>/<repo>:v1.0.0
```
```

Der Workflow nutzt nur den eingebauten `GITHUB_TOKEN`. Im Repository müssen unter **Settings → Actions → General → Workflow permissions** Schreibrechte erlaubt sein oder die gesetzten Workflow-Permissions `packages: write` müssen akzeptiert werden.

Pull-Beispiel:

```bash
docker pull ghcr.io/<owner>/<repo>:latest
```
