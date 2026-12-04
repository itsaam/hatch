<div align="center">

<img src="assets/logo.png" alt="Hatch" width="96" />

# Hatch

Self-hosted previews for GitHub pull requests. Run the app, database, and supporting services together in a temporary environment.

[Website](https://hatchpr.dev) · [Documentation](https://hatchpr.dev/docs/) · [GitHub App](https://github.com/apps/hatchpr) · [Demo repository](https://github.com/itsaam/hatch-demo-node)

</div>

## Request your first preview

1. Install the GitHub App on a repository allowed by your Hatch instance.
2. Add a root `Dockerfile` and `.hatch.yml`. Replace `3000` with your app's listening port.

   ```yaml
   version: 1
   services:
     web:
       build: .
       port: 3000
       expose: true
   ```

3. Open a PR and comment `@hatchpr preview` on its own. Hatch posts the preview link on the PR.

The command builds the current PR head. To build an earlier commit from that PR, comment `@hatchpr preview <full-commit-sha>`. To build automatically, set `previews.trigger: auto` explicitly. Closing the PR removes the preview and its temporary data.

The [Node and PostgreSQL demo](https://github.com/itsaam/hatch-demo-node) shows a multi-service configuration. The [CLI](cli/README.md) can generate a starting configuration for your repository.

## How previews work

In a K3s deployment with GitHub Container Registry, Hatch queues preview requests in PostgreSQL, builds images with remote BuildKit, and starts the app and its services in an isolated namespace. Hatch posts the preview link in the PR and cleans up the environment when the PR closes.

![K3s preview lifecycle from GitHub pull request through a separate BuildKit server, the image registry, and preview cleanup](assets/k3s-preview-lifecycle.png)

## Deploy Hatch

- [Kubernetes and Argo CD](deploy/kubernetes/README.md) for a remote builder, registry and isolated preview namespaces.
- [Docker Compose](deploy/docker-compose.md) for a Docker host behind Traefik. See [socket hardening](security/README.md) for the optional Docker API filter.

## License

Hatch's source is available under the [PolyForm Noncommercial License 1.0.0](LICENSE). Personal projects and other noncommercial use are free under that license. Use outside the purposes permitted by PolyForm, such as ordinary business use, requires a separate commercial license. Contact [the maintainer](https://github.com/itsaam) to arrange one.

See [NOTICE](NOTICE) for separately licensed and third-party material. Versions already released remain available under their original licenses.

[Report an issue](https://github.com/itsaam/hatch/issues)
