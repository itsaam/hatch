# Deploy Hatch with Docker Compose

Prepare a Linux server with Docker and Traefik. Dokploy is one way to run
Traefik. The external Docker network `dokploy-network` must exist. The Compose
labels use Traefik's `websecure` entrypoint and a `letsencrypt` certificate
resolver. Point the site, API and wildcard preview hostnames to the server's
ingress.

```bash
git clone https://github.com/itsaam/hatch /opt/hatch
cd /opt/hatch
cp .env.example .env
```

Set the PostgreSQL credentials, `HATCH_DOMAIN`, `ALLOWED_ORIGIN` and
`HATCH_ALLOWED_OWNERS` in `.env`. Configure `GITHUB_WEBHOOK_SECRET`,
`HATCH_ADMIN_TOKEN` and a stable `HATCH_SECRET_KEY`. Set `GITHUB_APP_ID` and
store the app's private key at `/etc/hatch/secrets/github-app.pem` with
restricted permissions. Point the app webhook to the API's
`/api/github/webhook` route and subscribe to `pull_request` and
`issue_comment`. Grant the app Contents and Pull requests read access and Issues read and write
access for PR comments.

Set `HATCH_TRUSTED_PROXY_CIDRS` to the networks of proxies that sanitize or
append `X-Forwarded-For`. Leave preview networks out of this list. If you
leave the setting empty, visitors through the same proxy share its rate
limit.

Hatch bounds webhook body reads separately from the rest of the API. To
limit that capacity to GitHub, set `HATCH_GITHUB_WEBHOOK_CIDRS` to the
comma-separated `hooks` ranges from [GitHub's Meta API](https://api.github.com/meta).
Verify that the trusted proxy chain reports the original GitHub client IP and
keep the ranges current. After enabling the filter, check a real delivery in
the GitHub App settings. Under overload Hatch returns HTTP 503, and failed
deliveries can be redelivered from those settings.

## Builds and resource limits

Use a dedicated BuildKit machine with fixed CPU, memory and disk capacity for
Dockerfile previews. Configure its mTLS endpoint, client certificates and
server name in `HATCH_BUILDKIT_*`. Mount credentials under `/app/secrets`.
Hatch imports builds into the local Docker Engine as images with a 1 GiB
archive limit. The Dockerfile build output stays off external registries.
If BuildKit needs authenticated base images, set `HATCH_REGISTRY_CONFIG` to
a Docker `config.json` with pull access to those bases. Services that use
prebuilt images can run without a builder.

Set `HATCH_TRUST_LOCAL_DOCKER_BUILDS=true` only for trusted repositories on a
dedicated development host. This opts into the Docker daemon's local builder
and allows cached local images for services whose registry pull fails.

When using build secrets, enable `HATCH_BUILDKIT_SESSION` and set
`HATCH_BUILD_SECRETS_BY_REPO` to a JSON object keyed by lowercase
repository name. For example, `{"owner/repo":"npm_token=NPM_TOKEN"}`
allows only that repository to use the secret from the API's `NPM_TOKEN`
environment variable. Replace the former unscoped `HATCH_BUILD_SECRETS`
setting with this mapping.

The Docker runtime supports one coordinator per host and up to four preview
stacks at a time. Each stack supports up to eight services and four builds, with
4 GiB of memory and 4 CPUs across the application services. Each service
requires at least 0.01 CPUs. Each application
container gets 256 PIDs and a 1 GiB writable layer. Docker's generated network
files are read-only inside application containers. Image-declared volumes use
tmpfs of up to 256 MiB each and reset when the container stops. Logs are
rotated by Docker, and stopped failed stacks are eligible for the preview TTL.
Hatch retains built images under preview-owned local tags and removes those
tags when previews are replaced or removed.

Use a Docker Engine with working CPU, memory, swap and PID controllers. Choose a
storage driver that enforces writable-layer quotas, such as btrfs, ZFS, or
overlay2 on XFS mounted with project quotas. Keep Docker's image store on a
separate bounded disk or partition. [Docker storage quota support](https://docs.docker.com/reference/cli/docker/container/run/#set-storage-driver-options-per-container---storage-opt)

Access to `/var/run/docker.sock` lets the API administer the Docker host.
The [socket hardening guide](../security/README.md) documents the Compose
override, API proxy and container creation filter.

Preview application containers stay on their own Docker network. Hatch starts
a small HTTP relay that joins that network and the Traefik network. The relay
uses the locally available Hatch API image identified by
`HATCH_DOCKER_RELAY_IMAGE`. The supplied Compose file builds that image as
`hatch-api:local` by default. For a custom deployment, point the setting at the
local Hatch API image built from the same release as the coordinator. Hatch
checks that the relay can connect to the application before marking a preview
as running. Preview images must leave Traefik routing labels to Hatch.

Once the configuration is ready, run `docker compose up -d --build`. Check
`/readyz`, request a preview with `@hatchpr preview`, and close the test PR to
verify cleanup.

## Upgrade existing Docker previews

New Docker previews get hostnames beginning with `pv-`. Each hostname and
Docker resource name includes a hash of the full repository name. Existing
previews with repository and PR labels remain accessible at their current URLs
until they are closed or rebuilt. Rebuild them once after upgrading to move
them to the new names and put their application containers behind the relay.

Hatch requires repository and PR ownership labels for log access and container
cleanup. Check older containers without those labels, legacy `hatch-net-`
networks, and legacy `hatch-pr-` or `hatch-preview-` image tags in Docker. Remove
them after confirming they are unused.
