# S3 Balance

中文 | [English](./README_EN.md)

S3 Balance 是一个用 Go 编写的 S3 兼容负载均衡器，可在多套对象存储之间自动选择目标桶，对客户端提供统一的 S3 入口。项目支持多种后端（AWS S3、MinIO、OSS 等）、可插拔负载策略、健康检查与统计采集、代理/重定向两种传输模式，以及 SigV4 认证和虚拟主机访问。

## 关键特性

- **S3 兼容 API**：支持常用桶与对象操作、分片上传和 SigV4 预签名请求，不是 AWS S3 全量 API 的替代。
- **多桶调度**：支持轮询、剩余空间、加权和一致性哈希等策略，可热切换。
- **健康监控**：周期性探活与容量统计，Prometheus 指标暴露在 `/metrics`。
- **虚拟桶映射**：对外只暴露虚拟桶名称，真实桶在后端透明调度。
- **代理或重定向模式**：可选择由服务转发数据，或返回302重定向让客户端直连。
- **S3 签名认证**：启用 `s3api.auth_required` 后，由 [s3-validate](https://github.com/DullJZ/s3-validate) 校验 SigV4 请求，也可按需启用 SigV2。SigV4 Header 签名默认允许 5 分钟时间偏差，预签名请求按 `X-Amz-Expires` 到期。

## 快速开始

### Docker Compose

#### 仅S3 Balance服务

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
#### 含Prometheus & Grafana监控

```bash
# 克隆仓库
git clone https://github.com/DullJZ/s3-balance.git --depth=1
cd s3-balance/deploy/docker

# 修改配置
vim config.yaml

# 启动服务
docker compose up -d
```

### Docker
```bash
# 拉取镜像
docker pull dulljz/s3-balance:latest
# 准备配置与数据目录
mkdir -p ~/s3-balance/config ~/s3-balance/data
wget https://raw.githubusercontent.com/DullJZ/s3-balance/refs/heads/main/config/config.example.yaml -O ~/s3-balance/config/config.yaml
vim ~/s3-balance/config/config.yaml   # 设置后端桶、数据库、S3 API 选项
# 运行
docker run -d --name s3-balance -p 8080:8080 -v ~/s3-balance/config:/app/config -v ~/s3-balance/data:/app/data dulljz/s3-balance:latest
```

### 本地编译运行

```bash
# 克隆仓库
git clone https://github.com/DullJZ/s3-balance.git --depth=1
cd s3-balance

# 安装依赖
go mod tidy

# 准备配置
cp config/config.example.yaml config/config.yaml
vim config/config.yaml   # 设置后端桶、数据库、S3 API 选项

# 运行
go run cmd/s3-balance/main.go -config config/config.yaml
# 或构建：
go build -o s3-balance cmd/s3-balance/main.go
./s3-balance -config config/config.yaml

```

## 配置要点

- `server`：监听地址与超时时间。
- `database`：GORM 支持 sqlite/mysql/postgres，并存储对象元数据、分片会话等。
- `buckets`：列出真实与虚拟桶。`virtual: true` 的条目会对外暴露，真实桶为 `virtual: false`。可设置 `path_style` 与 `max_size`。
- `balancer`：策略 (`round-robin`|`least-space`|`weighted`)、健康检查周期、重试次数与延迟。
- `metrics`：是否启用 Prometheus 指标、路径与可选抓取 Token。
- `s3api`：Access/Secret Key、`proxy_mode`（true=服务代理，false=重定向）、`auth_required`（默认仅校验 SigV4）、`virtual_host`（Host-style 路由）。

**旧版 S3 SigV2 入站验签默认关闭。** 如需兼容旧客户端，请同时设置 `s3api.auth_required: true` 和 `s3api.allow_sigv2: true`。SigV2 的 `Authorization` 请求头签名使用 `Date` 或 `x-amz-date`；预签名 URL 的 `Expires` 是以秒为单位的绝对 Unix 时间戳。SigV4 验签失败后不会回退到 SigV2。SigV2 验签不校验请求体。

### 多数据源同步主备（可选）

在 `buckets` 中为虚拟桶添加 `replication`。下面只展示虚拟桶条目，三个目标需要另行配置为已启用、名称不同的真实桶，建议使用独立故障域。未配置该字段的虚拟桶继续按原策略调度。

```yaml
buckets:
  - name: user-bucket-1
    enabled: true
    virtual: true
    replication:
      primary: my-bucket-1
      backups: [my-bucket-2, my-bucket-3]
```

- **写入**：新建、覆盖、复制到该桶及分片上传都写入指定的全部目标。所有目标确认后才以数据库事务切换映射；任何一个目标写入失败，客户端收到失败，旧版本仍可读。分片会话固定创建时的目标，失败的分片可以重传；如完成阶段已开始提交后失败，请重新发起上传。
- **读取**：已有文件不自动迁移，只有覆盖后才采用新策略。已复制对象的 GET/HEAD 始终由网关代理，即使 `proxy_mode: false` 也按主桶、备桶顺序读取。网络故障、404、429 或 5xx 可在响应开始前切换；传输中断需客户端重试。列表只显示一份逻辑对象。移除策略不会移除已有副本，也不能直接以单源写入覆盖已复制对象。
- **清理**：最后一个逻辑引用删除后回收全部副本。未发布的写入和待回收对象由数据库跟踪，清理失败每分钟重试。同步镜像不保留历史版本，不能防误删，不会自动重建被外部删除的副本。
- **升级与成本**：备份数据库后在单写实例上运行 `database.auto_migrate: true`，创建 `replicas` 表和 `upload_sessions.replica_data` 列。启动恢复要求独占写入，不支持多个网关同时写同一数据库。不要修改或复用仍被引用的真实桶名称、端点和 `.s3-balance/replicas/` 物理键。务必备份映射数据库。
- **资源**：三份副本约占三倍存储和上传流量，覆盖时需要新旧两份容量。普通 PUT、CopyObject 和每个分片最多 5 GiB，逐请求暂存一份内容。更大的文件使用分片上传。请按并发量预留临时磁盘，并根据最慢目标和总耗时调整服务及代理超时。

## API & 测试

- 默认监听 `http://localhost:8080`。服务域名上的 `GET /health` 检查进程存活，`GET /ready` 在两秒内检查数据库连接（失败返回 `503`）；无需认证，也不依赖指标配置。路径风格访问时不要将 `health` 或 `ready` 用作桶名；虚拟主机风格的同名对象不受影响。
- `GET /metrics` 暴露指标（配置 `metrics.token` 后需携带 `Authorization: Bearer <token>`）。
- 可使用 AWS CLI、s3cmd、MinIO Client 或 `python3 scripts/test_virtual_bucket_s3.py` 验证兼容性；脚本运行前需修改 endpoint 与凭据。
- 推荐使用 SigV4、路径风格和 `s3api.proxy_mode: true`。重定向模式要求客户端能跟随下载重定向并访问后端。
- 流式上传支持 `STREAMING-UNSIGNED-PAYLOAD-TRAILER`、`STREAMING-AWS4-HMAC-SHA256-PAYLOAD` 与 `STREAMING-AWS4-HMAC-SHA256-PAYLOAD-TRAILER`；请求仍按 `auth_required` 配置进行 SigV4 校验，签名分块会逐块校验 `chunk-signature` 链及 trailer 签名。网关先将解码数据写入临时文件并验证校验和（单请求最多 5 GiB），未知或畸形的 `aws-chunked` 变体不会被当成普通对象写入。运行环境应为临时目录预留磁盘空间。
- WinSCP 和 Cyberduck 使用的 ListObjects V1 支持分页与 URL 编码。虚拟桶的版本控制探测返回未启用，对象锁探测返回未配置；不提供版本控制或对象锁功能。
- 分片上传列表按发起上传的虚拟桶过滤。升级已有数据库时，请确保执行数据库迁移（示例配置启用了 `database.auto_migrate`）；无法确认归属的历史会话不在列表中显示。

### 客户端兼容性测试

下表只列出已验证的操作，不代表完整兼容。客户端与 SDK 实测来自此前的 Linux 测试轮次（主要在 InstaBox，后端使用 Silo）；最新的桌面兼容性修复在 InstaBox 重跑了 Go 全量测试和桌面协议回放，未重新跑完整的真实客户端矩阵。

| 实测客户端 / SDK | 覆盖操作 |
| --- | --- |
| AWS CLI v1 / v2 | 上传下载；v2 默认设置下完成 19 MiB 文件往返和递归删除 |
| boto3 | 上传下载、Range、对象元数据、ListObjectsV2 跨页、显式 `DeleteObjects` 批删 |
| MinIO Client（mc） | HTTP 签名分块上传、19 MiB 分片上传、HTTPS 上传下载、列表与删除 |
| minio-go | HTTP 签名 trailer 上传，覆盖 CRC32、CRC32C、CRC64NVME |
| s3cmd / s5cmd | 上传下载和删除；s3cmd 另验证了列表 |
| rclone | 单次上传、19 MiB 分片上传、下载、列表与删除 |
| restic | HTTP 和 HTTPS 下初始化仓库、备份、恢复，恢复文件与原文件一致 |
| AList v3.70.0 / OpenList v4.2.10 | S3 驱动挂载、列表、上传下载与删除 |

| 桌面客户端（源码协议回放，未运行客户端本体） | 覆盖操作 |
| --- | --- |
| WinSCP 6.7.2 | 虚拟主机风格探测、ListObjects V1 跨页、特殊文件名、上传下载、断点下载、复制后删除式重命名、分片上传 |
| Cyberduck 9.7.0 | 路径风格列表、V1 URL 编码、上传下载、断点下载、桶级子资源探测、删除、发现已有分片并继续上传 |

桌面用例见 [`internal/api/desktop_client_compat_test.go`](internal/api/desktop_client_compat_test.go)。常规回放随 `go test ./...` 执行；分片和续传回放需要额外配置独立的 S3 测试后端。

## 项目结构

```
cmd/s3-balance/      # 服务入口
internal/api/        # S3 路由、对象/分片处理
internal/bucket/     # 桶客户端 & 健康监控
internal/balancer/   # 策略实现与指标
internal/middleware/ # SigV4、虚拟主机等中间件
internal/storage/    # GORM 模型与服务
pkg/presigner/       # 预签名 URL 工具
config/              # 示例配置与部署清单
deploy/              # Docker/Kubernetes/Helm 清单
```
