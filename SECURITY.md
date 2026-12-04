# Security policy

## Report a vulnerability

Open [GitHub Security Advisories](https://github.com/itsaam/hatch/security/advisories) and select **Report a vulnerability** to contact the maintainers privately. Keep security details out of public issues and pull requests.

Include the affected release, image tag or commit, the deployment mode, the access needed to reproduce the problem, and the impact. Test on an instance you control or have permission to test. Remove credentials and private data from logs and examples.

## What to report

Hatch hosts temporary environments for GitHub pull requests. The main security boundaries are the GitHub App and API, the build environment, the preview runtime, and the secrets Hatch stores or passes to workloads.

Examples of reportable issues include:

- A user or repository without permission can start, alter, or remove a preview.
- A preview or build can access the host, another repository's resources, or credentials outside its intended scope.
- Secrets or administrative data are exposed to unauthorized users, including through logs or API responses.
- The CLI or its installer performs unintended actions on the user's machine.

Preview URLs can be public, and services within one preview can communicate with each other. Use the [Docker Compose](deploy/docker-compose.md) or [Kubernetes](deploy/kubernetes/README.md) guide for the isolation and configuration requirements of your deployment.
