# pr-review-agent

A Go executable for end-to-end pull request reviews.

The service reviews each pull request head, publishes findings inline, and updates one summary comment. It silently resolves fixed findings on later heads.

## Install

Install the latest release through the canonical go-makefile installer:

```bash
curl -fsSL https://raw.githubusercontent.com/agoodkind/go-makefile/main/install.sh | \
    bash -s -- --repo agoodkind/pr-review-agent --binary pr-review-agent
```

## Develop

Run the shared build, lint, and test pipeline:

```bash
make check
```

List every available target:

```bash
make help
```

## Operate

Use the [operations guide](docs/operations.md) for runtime configuration, image verification, health checks, and recovery.

To access service logs, ensure the Cloudflare tunnel is connected, then run `go run ./cmd/pragent-ops logs --since 1h`.
