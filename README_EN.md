# S3 Balance

S3 Balance is an S3-compatible load balancer written in Go. It automatically selects the best target bucket among multiple object storage backends and provides a complete S3 API. The project supports various backends (AWS S3, MinIO, OSS, etc.), pluggable balancing strategies, health checks and metrics collection, proxy/redirect transfer modes, simple authentication, and virtual host access.

## Key Features

- **Standard S3 API**: Bucket and object operations, multipart uploads, and pre-signed URLs are fully compatible with native S3.
- **Multi-bucket Scheduling**: Supports strategies like round-robin, least-space, weighted, and consistent hashing, with hot-swapping capabilities.
- **Health Monitoring**: Periodic health checks and capacity statistics, with Prometheus metrics exposed at `/metrics`.
- **Virtual Bucket Mapping**: Only virtual bucket names are exposed externally, while real buckets are transparently scheduled in the backend.
- **Proxy or Redirect Mode**: Choose between service-forwarded data or 302 redirects for direct client connections.
- **S3 Authentication**: When `s3api.auth_required` is enabled, [s3-validate](https://github.com/DullJZ/s3-validate) verifies SigV4 requests and optionally SigV2. SigV4 header signatures use a default five-minute clock-skew window; presigned requests expire according to `X-Amz-Expires`.

## Quick Start

### Docker Compose

#### S3 Balance Service Only

```yaml
services:
  s3-balance:
    image: dulljz/s3-balance:latest
    container_name: s3-balance
    ports:
      - "8080:8080"
    volumes:
      - ./config.yaml:/app/config/config.yaml
      - ./data:/app/data
    environment:
      - TZ=Asia/Shanghai
    restart: unless-stopped
```

#### With Prometheus & Grafana Monitoring

```bash
# Clone the repository
git clone https://github.com/DullJZ/s3-balance.git --depth=1
cd s3-balance/deploy/docker

# Modify the configuration
vim config.yaml

# Start the service
docker compose up -d
```

### Docker
```bash
# Pull the image
docker pull dulljz/s3-balance:latest
# Prepare configuration and data directories
mkdir -p ~/s3-balance/config ~/s3-balance/data
wget https://raw.githubusercontent.com/DullJZ/s3-balance/refs/heads/main/config/config.example.yaml -O ~/s3-balance/config/config.yaml
vim ~/s3-balance/config/config.yaml   # Configure backend buckets, database, and S3 API options
# Run the service
docker run -d --name s3-balance -p 8080:8080 -v ~/s3-balance/config:/app/config -v ~/s3-balance/data:/app/data dulljz/s3-balance:latest
```

### Local Build and Run

```bash
# Clone the repository
git clone https://github.com/DullJZ/s3-balance.git --depth=1
cd s3-balance

# Install dependencies
go mod tidy

# Prepare configuration
cp config/config.example.yaml config/config.yaml
vim config/config.yaml   # Configure backend buckets, database, and S3 API options

# Run the service
go run cmd/s3-balance/main.go -config config/config.yaml
# Or build the binary:
go build -o s3-balance cmd/s3-balance/main.go
./s3-balance -config config/config.yaml
```

## Configuration Highlights

- `server`: Listening address and timeout settings.
- `database`: GORM supports sqlite/mysql/postgres and stores object metadata, multipart sessions, etc.
- `buckets`: Lists real and virtual buckets. Entries with `virtual: true` are exposed externally, while real buckets are marked as `virtual: false`. Supports `path_style` and `max_size` settings.
- `balancer`: Strategy (`round-robin`|`least-space`|`weighted`), health check intervals, retry counts, and delays.
- `metrics`: Whether to enable Prometheus metrics, the path, and optional scrape token.
- `s3api`: Access/Secret Key, `proxy_mode` (true=proxy, false=redirect), `auth_required` (SigV4 only by default), `virtual_host` (host-style routing).

**Inbound legacy S3 SigV2 verification is off by default.** To support older clients, set both `s3api.auth_required: true` and `s3api.allow_sigv2: true`. SigV2 `Authorization` header signatures use `Date` or `x-amz-date`; presigned URLs use `Expires` as an absolute Unix timestamp in seconds. The gateway never retries failed SigV4 verification as SigV2. SigV2 verification does not validate the request body.

### Synchronous replication across backends (optional)

Add `replication` to a virtual bucket in `buckets`. The three destinations below must also be configured as distinct, enabled physical buckets, preferably in separate failure domains. Other virtual buckets retain normal balancing.

```yaml
buckets:
  - name: user-bucket-1
    enabled: true
    virtual: true
    replication:
      primary: my-bucket-1
      backups: [my-bucket-2, my-bucket-3]
```

- **Writes:** PUT, overwrites, copies into the bucket and multipart uploads require all destinations. The gateway publishes a new mapping in a database transaction only after every destination succeeds. A failed write leaves the previous object visible. Multipart sessions pin their original destinations. Retry failed parts; start a new upload if finalization fails after backend completion begins.
- **Reads:** Existing objects are not backfilled. A subsequent overwrite applies the new policy. Replicated GET/HEAD always use the proxy, even with `proxy_mode: false`. Before streaming starts, network failures, 404, 429 and 5xx can switch reads to the next configured copy. Clients must retry interrupted streams. Listings show one logical object. Removing a policy does not remove existing copies or allow single-target overwrites of replicated objects.
- **Deletion:** The last logical reference releases all replicas. The database tracks unpublished writes and retired copies, and failed cleanup is retried every minute. This is a mirror, not versioned backup or automatic repair of externally deleted copies.
- **Migration:** Back up the metadata database and run `database.auto_migrate: true` with a single writer to create `replicas` and `upload_sessions.replica_data`. Startup recovery requires exclusive access; do not run multiple gateway writers. Preserve the mapping database and do not repurpose referenced backend names, endpoints or `.s3-balance/replicas/` keys.
- **Resources:** Three copies cost roughly three times the storage and upload traffic. Overwrites need room for both generations. Reserve temporary disk for one payload per concurrent request. PUT, CopyObject and individual parts are limited to 5 GiB each; use multipart for larger files. Allow enough time for all destinations in server and proxy timeouts.

## API & Testing

- The service listens at `http://localhost:8080` by default. `GET /health` checks liveness; `GET /ready` checks database connectivity with a two-second deadline and returns `503` on failure. Both probes are unauthenticated and independent of metrics. Reserve `health` and `ready` as path-style bucket names; object keys on virtual bucket hosts are unaffected.
- `GET /metrics` exposes metrics (if `metrics.token` is set, send `Authorization: Bearer <token>`).
- Compatibility can be verified using AWS CLI, s3cmd, MinIO Client, or `python3 test_virtual_bucket_s3.py`. Modify the endpoint and credentials in the script before running.

## Project Structure

```
cmd/s3-balance/      # Service entrypoint
internal/api/        # S3 routing, object/multipart handling
internal/bucket/     # Bucket client & health monitoring
internal/balancer/   # Strategy implementations & metrics
internal/middleware/ # Middleware for SigV4, virtual hosts, etc.
internal/storage/    # GORM models and services
pkg/presigner/       # Pre-signed URL utilities
config/              # Example configurations and deployment manifests
deploy/              # Docker/Kubernetes/Helm manifests
```
