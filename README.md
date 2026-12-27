# EG8021V5 Log & Metrics API

Lightweight Go REST API and Prometheus exporter (standard library only, zero third-party dependencies) for **Huawei EG8021V5** ONT/GPON routers.

## Highlights

- **Zero dependencies** — built with the Go standard library only (single static binary)
- **Auto-logout** — every request runs `get token → login → fetch → defer logout` (`context.WithoutCancel`)
- **Session safety** — serialized with `sync.Mutex` so concurrent requests never collide on the router's limited web session slots
- **Bearer Token auth** — router password is sent per request via `Authorization: Bearer <password>` (not required on server startup)
- **Prometheus ready** — `GET /metrics` fetches WLAN stats, Optical info, and Device uptime in a single login/logout session with a `20s` in-memory cache

## Endpoints

| Method | Path | Auth | Description |
|---|---|---|---|
| `GET` | `/health` | No | Health check |
| `GET` | `/api/v1/user-log` | Bearer | User Log (`/html/ssmp/userlog/logview.asp`) |
| `GET` | `/api/v1/debug-log` | Bearer | Debug Log (`/html/ssmp/debuglog/debuglogview.asp`) |
| `GET` | `/api/v1/ap-log` | Bearer | AP Log (`/html/ssmp/aplog/aplogview.asp`) |
| `GET` | `/api/v1/wlan-stats` | Bearer | WLAN Wireless Statistics (`/html/amp/wlaninfo/wlaninfo.asp`) |
| `GET` | `/api/v1/optical-info` | Bearer | Optical Information (`/html/amp/opticinfo/opticinfo.asp`) |
| `GET` | `/api/v1/device-info` | Bearer | Device Information (`/html/ssmp/deviceinfo/deviceinfo.asp`) |
| `GET` | `/metrics` | Bearer | Prometheus exposition metrics (cached `20s`) |

### Query Parameters (Log Endpoints)

- `format=raw` — return raw plain text instead of JSON
- `level=Error` — filter lines containing `[Error]` (case-insensitive)
- `type=Alarm-Log` — filter lines containing `[Alarm-Log]` (case-insensitive)
- `limit=50` — return only the last `N` matching lines

## Configuration

| Env Var | Default | Description |
|---|---|---|
| `ROUTER_URL` | `http://192.168.18.1` | Router base URL |
| `ROUTER_USER` | `Epadmin` | Router web UI username |
| `ROUTER_PASS` | *(optional)* | Optional fallback password if not passed via header |
| `PORT` | `8080` | API server listen port |

## Authentication

All `/api/v1/*` and `/metrics` endpoints require the router password as a Bearer token:

```http
Authorization: Bearer <router-password>
```

Missing or malformed headers return `401 Unauthorized`.

## Run

### Local
```bash
go run .
```

### Live Reload (`air`)
Configured via [.air.toml](.air.toml) with graceful shutdown (`send_interrupt = true`):
```bash
air
```

### Build Binary
```bash
go build -o eg8021v5-api .
./eg8021v5-api
```

## Examples

```bash
# Health check
curl http://localhost:8080/health

# User log (filtered & raw)
curl -H "Authorization: Bearer <router-password>" 'http://localhost:8080/api/v1/user-log?limit=10'
curl -H "Authorization: Bearer <router-password>" 'http://localhost:8080/api/v1/user-log?level=Error&type=Alarm-Log'
curl -H "Authorization: Bearer <router-password>" 'http://localhost:8080/api/v1/user-log?format=raw'

# Debug log & AP log
curl -H "Authorization: Bearer <router-password>" 'http://localhost:8080/api/v1/debug-log?limit=50'
curl -H "Authorization: Bearer <router-password>" http://localhost:8080/api/v1/ap-log

# WLAN stats, Optical info & Device info
curl -H "Authorization: Bearer <router-password>" http://localhost:8080/api/v1/wlan-stats
curl -H "Authorization: Bearer <router-password>" http://localhost:8080/api/v1/optical-info
curl -H "Authorization: Bearer <router-password>" http://localhost:8080/api/v1/device-info

# Prometheus metrics
curl -H "Authorization: Bearer <router-password>" http://localhost:8080/metrics
```

## Prometheus Metrics

| Metric | Type | Labels | Description |
|---|---|---|---|
| `eg8021v5_up` | `gauge` | — | `1` if scraping the router succeeded, `0` otherwise |
| `eg8021v5_device_uptime_seconds` | `gauge` | — | Device uptime in seconds |
| `eg8021v5_wlan_enabled` | `gauge` | `domain`, `interface`, `ssid` | `1` if WLAN interface is enabled, `0` otherwise |
| `eg8021v5_wlan_bytes_sent_total` | `counter` | `domain`, `interface`, `ssid` | Total bytes sent |
| `eg8021v5_wlan_packets_sent_total` | `counter` | `domain`, `interface`, `ssid` | Total packets sent |
| `eg8021v5_wlan_bytes_received_total` | `counter` | `domain`, `interface`, `ssid` | Total bytes received |
| `eg8021v5_wlan_packets_received_total` | `counter` | `domain`, `interface`, `ssid` | Total packets received |
| `eg8021v5_optic_tx_power_dbm` | `gauge` | — | Optical TX power (dBm) |
| `eg8021v5_optic_rx_power_dbm` | `gauge` | — | Optical RX power (dBm) |
| `eg8021v5_optic_temperature_c` | `gauge` | — | Optical transceiver temperature (°C) |
| `eg8021v5_optic_voltage_mv` | `gauge` | — | Optical transceiver supply voltage (mV) |
| `eg8021v5_optic_bias_current_ma` | `gauge` | — | Optical laser bias current (mA) |
| `eg8021v5_optic_los_status` | `gauge` | — | Loss of Signal status (`0` = ok) |

### Example `prometheus.yml`

```yaml
scrape_configs:
  - job_name: 'eg8021v5'
    scrape_interval: 30s
    metrics_path: /metrics
    authorization:
      type: Bearer
      credentials: '<router-password>'
    static_configs:
      - targets: ['localhost:8080']
```

## Postman Collection

Import [EG8021V5.postman_collection.json](EG8021V5.postman_collection.json) into Postman and set the collection variables:
- `base_url`: `http://localhost:8080`
- `router_pass`: `<router-password>`

## Security Note

The EG8021V5 web UI communicates over plain HTTP (port 80) without HTTPS. Only run this API on trusted local networks or behind TLS.
