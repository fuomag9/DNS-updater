# Cloudflare DNS Updater

A lightweight dynamic DNS updater for Cloudflare. Monitors your public IP address and automatically updates DNS records when it changes.

## Features

- Automatic public IP detection with multiple fallback services
- Automatic zone ID resolution from domain name (no need to look up zone IDs)
- Multi-zone and multi-record support
- Automatic DNS record creation if records don't exist
- Configurable check interval
- Structured logging (text or JSON)
- HTTP health check endpoint
- Graceful shutdown on SIGINT/SIGTERM
- Retry with exponential backoff for API requests
- Rate limit handling

## Quick Start

### Docker Compose (recommended)

1. Copy the example files:
   ```sh
   cp config.example.yaml config.yaml
   cp .env.example .env
   ```

2. Edit `config.yaml` with your zone names (or IDs) and record names.

3. Set your API token in `.env`:
   ```
   CF_API_TOKEN=your_api_token_here
   ```

4. Run:
   ```sh
   docker compose up -d
   ```

### Standalone Binary

```sh
go build -o dns-updater .
CONFIG_PATH=./config.yaml CF_API_TOKEN=your_token ./dns-updater
```

## Configuration

See [`config.example.yaml`](config.example.yaml) for a full example.

```yaml
cloudflare:
  api_token: "${CF_API_TOKEN}"

settings:
  check_interval: 300    # seconds between IP checks
  health_port: 8080      # HTTP health check port (0 to disable)
  log_format: "text"     # "text" or "json"
  ip_services:
    - https://api.ipify.org
    - https://ifconfig.me/ip
    - https://icanhazip.com

zones:
  # Use "zone" (domain name) or "zone_id" (Cloudflare ID)
  - zone: "example.com"
    records:
      - name: "home.example.com"
        type: "A"
        proxied: false
        ttl: 300
```

### Environment Variables

| Variable | Description |
|---|---|
| `CF_API_TOKEN` | Cloudflare API token with DNS edit permissions (required) |
| `CONFIG_PATH` | Path to config file (default: `/config/config.yaml`) |

### Cloudflare API Token

Create a token at [Cloudflare API Tokens](https://dash.cloudflare.com/profile/api-tokens) with the following permissions:

- **Zone > DNS > Edit** for the zones you want to update

## Health Check

When enabled (default port `8080`), the `/healthz` endpoint returns:

- **200** — updater is running and has resolved an IP
  ```json
  {"status":"healthy","last_check":"2025-01-01T12:00:00Z","current_ip":"1.2.3.4"}
  ```
- **503** — no IP has been resolved yet
  ```json
  {"status":"unhealthy"}
  ```

## License

MIT
