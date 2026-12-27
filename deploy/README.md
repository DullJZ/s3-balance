# S3 Balance 部署指南

本目录包含 S3 Balance 服务的各种部署方案，涵盖 Docker Compose、原生 Kubernetes 和 Helm。SQLite 部署为单实例，不提供高可用。

## 目录结构

```
deploy/
├── docker/                    # Docker 和 Docker Compose 部署
│   ├── docker-compose.yml     # Docker Compose 配置
│   ├── Dockerfile            # Docker 镜像构建文件
│   ├── start-monitoring.sh    # 一键启动脚本
│   └── config.docker.yaml    # Docker 环境配置
├── kubernetes/               # Kubernetes 原生部署
│   ├── namespace.yaml        # 命名空间
│   ├── configmap.yaml         # 配置映射
│   ├── pvc.yaml               # SQLite 数据卷声明
│   ├── deployment.yaml        # 单副本部署配置
│   ├── service.yaml           # 服务暴露
│   └── ingress.yaml           # 入口配置
├── helm/                     # HELM Chart 部署
│   └── s3-balance/           # HELM Chart 目录
└── monitoring/               # 监控系统配置
    ├── prometheus.yml        # Prometheus 配置
    ├── s3_balance_alerts.yml # 告警规则
    └── grafana/              # Grafana 配置和仪表板
```

## 🐳 Docker Compose 部署（推荐开发环境）

### 快速启动（含完整监控栈）
```bash
cd deploy/docker
./start-monitoring.sh
```

### 手动启动
```bash
cd deploy/docker
docker-compose up -d
```

### 访问地址
- S3 Balance API: http://localhost:8080
- Grafana 面板: http://localhost:3000 (admin/admin123)
- Prometheus: http://localhost:9090
- 存活检查: http://localhost:8080/health
- 就绪检查: http://localhost:8080/ready
- 监控指标: http://localhost:8080/metrics

### 配置文件
编辑 `config.docker.yaml` 来自定义：
- 存储桶配置
- 负载均衡策略
- 监控指标设置

## Kubernetes：单副本 SQLite

镜像必须包含独立的 `GET /health`（存活）和 `GET /ready`（就绪）端点。`/ready` 检查数据库连接；它不是所有后端 S3 存储桶的健康汇总。两种 Kubernetes 部署都不使用 `/metrics` 作为探针，因此关闭指标或给指标开启鉴权不会影响探针。

SQLite 使用 `/app/data/s3-balance.db`，持久卷挂载在 `/app/data`。Kubernetes 默认使用 5 GiB `ReadWriteOnce` PVC；需要默认 StorageClass，或先指定可用的 StorageClass。Deployment 固定为单副本并采用 `Recreate`，因此更新时会有短暂停机。不应为 SQLite 手动扩容、启用 HPA，或让多个 Deployment 共用同一 SQLite 文件。`ReadWriteOnce` 本身并不保证同一节点上只有一个写入者。

### 原生清单

从仓库根目录执行（`ingress.yaml` 按需应用）：

```bash
kubectl apply -f deploy/kubernetes/namespace.yaml
kubectl apply -f deploy/kubernetes/configmap.yaml
kubectl apply -f deploy/kubernetes/pvc.yaml
kubectl apply -f deploy/kubernetes/deployment.yaml
kubectl apply -f deploy/kubernetes/service.yaml
# kubectl apply -f deploy/kubernetes/ingress.yaml
```

**旧原生部署迁移：** 如果之前使用了 `emptyDir`，要在删除旧 Pod 或缩容前停止写入并分别备份现有 Pod 的 SQLite 数据。不同 Pod 的数据库不一定一致；确认权威副本后恢复到 PVC，不会自动复制或合并。若以前安装过独立 HPA，先执行 `kubectl delete hpa s3-balance-hpa -n s3-balance --ignore-not-found`；应用新清单不会移除旧 HPA。

### Helm 默认配置

```bash
helm upgrade --install s3-balance ./deploy/helm/s3-balance \
  --namespace s3-balance --create-namespace
```

`production-values.yaml` 仍使用单副本 SQLite；使用前替换镜像、域名、StorageClass 和存储桶等示例设置。不要把真实凭证提交到仓库。默认的 `ServiceMonitor` 和 `PrometheusRule` 需要 Prometheus Operator CRD；未安装这些 CRD 时，增加 `--set monitoring.serviceMonitor.enabled=false --set prometheusRule.enabled=false`。

Chart 会拒绝 SQLite 多副本、HPA、关闭持久化或不匹配的数据库配置。自定义 `config.configYaml` 时，`database.type` 必须为 `sqlite`，`database.dsn` 必须是 `/app/data` 下的普通文件路径。旧 Helm 版本升级前请先停写并备份 PVC。如果已启用 SQLite HPA，先停用它并恢复单副本，然后再升级；检查复用的 values 不会保留旧的多副本或 HPA 设置。

### 外部共享数据库：显式启用的验证配置

此配置仅提供外部共享数据库接线方式，并不表示外部数据库已通过生产验证。**MySQL 尚未验证；不要将 PostgreSQL 视为可用于生产。** 默认仍为单副本，不启用 HPA；只有独立验证数据库兼容性、应用多副本行为和模式迁移后，才考虑扩容或开启 HPA。

1. 参考 [`helm/external-db-config.example.yaml`](helm/external-db-config.example.yaml)，在仓库外私下准备完整的 `config.yaml`，填写同一个共享数据库的 DSN 和应用所需凭证。示例禁用 `auto_migrate`，需要事先准备并验证数据库模式；不要让多个副本并发执行应用自动迁移。
2. 在 Helm 发布的命名空间中创建名为 `s3-balance-external-config` 的 Secret，确保键名为 `config.yaml`：

   ```bash
   kubectl create namespace s3-balance-external
   kubectl -n s3-balance-external create secret generic s3-balance-external-config \
     --from-file=config.yaml=/secure/path/config.yaml
   ```

3. 用独立发布名显式选用外部配置：

   ```bash
   helm upgrade --install s3-balance-external ./deploy/helm/s3-balance \
     --namespace s3-balance-external \
     -f deploy/helm/s3-balance/external-db-values.yaml
   ```

Chart 将 Secret 只读挂载为 `/app/config/config.yaml`；外部配置不生成应用 ConfigMap 或 SQLite PVC。Chart 无法在离线渲染时验证 Secret 内容、数据库连接或数据库兼容性。更新 DSN 后应重启应用。不要把现有 SQLite 发布直接切换为外部配置：切换会移除 Chart 管理的 PVC，而数据库内容不会自动迁移。

### 离线渲染检查

```bash
chart=./deploy/helm/s3-balance
helm lint "$chart"
helm template sqlite "$chart"
helm template prod "$chart" -f "$chart/production-values.yaml"
helm template external "$chart" -f "$chart/external-db-values.yaml"
# 以下应失败：
helm template invalid "$chart" --set replicaCount=2
helm template invalid "$chart" --set autoscaling.enabled=true
helm template invalid "$chart" --set persistence.enabled=false
helm template invalid "$chart" --set database.mode=external --set persistence.enabled=false
```

## 🔧 监控集成

按需启用以下监控组件：

### Prometheus 指标
- S3 Balance 业务指标
- 系统资源指标
- 自定义应用指标

### Grafana 仪表板
- 服务概览面板
- 性能分析面板
- 容量监控面板
- 错误率跟踪面板

### 告警规则
- 存储桶健康状态告警
- 高错误率告警
- 高延迟告警
- 容量使用率告警

## 🚨 部署要求

### 系统要求
- Docker & Docker Compose（开发环境）
- Kubernetes 1.19+（生产环境）
- HELM 3.0+（企业环境）

### 资源要求
- CPU: 0.5-2 core
- Memory: 512MB-2GB
- Storage: 1GB-100GB（根据使用情况）
- Network: 内网访问存储桶

### 网络要求
- 访问后端 S3 存储桶
- Prometheus Pushgateway（可选）
- 外部监控系统（可选）

## 📋 环境变量

### S3 Balance
- 配置路径通过 `-config` 参数设置；镜像默认使用 `/app/config/config.yaml`。
- `TZ`: 时区设置

### Prometheus
- `STORAGE_TSDB_RETENTION_TIME`: 数据保留时间
- `WEB_ENABLE_LIFECYCLE`: 启用生命周期管理

### Grafana
- `GF_SECURITY_ADMIN_USER`: 管理员用户名
- `GF_SECURITY_ADMIN_PASSWORD`: 管理员密码
- `GF_USERS_ALLOW_SIGN_UP`: 是否允许注册

## 🎯 最佳实践

### 生产环境建议
1. **资源限制**: 设置合理的CPU/内存限制
2. **健康检查**: 配置完整的探针检查
3. **持久化**: 重要数据使用持久化存储
4. **备份**: 定期备份配置和数据库
5. **监控**: 集成现有监控系统

### 安全建议
1. **镜像安全**: 使用官方基础镜像
2. **访问控制**: 配置RBAC权限
3. **网络隔离**: 使用网络策略
4. **敏感信息**: 使用Secret管理凭证

## 🔧 故障排除

### 常见问题

**Pod 启动失败**
```bash
kubectl describe pod <pod-name>
kubectl logs <pod-name>
```

**配置错误**
```bash
kubectl get configmap s3-balance-config -n s3-balance -o yaml
```

**服务无法访问**
```bash
kubectl get service s3-balance-service -n s3-balance
kubectl get ingress s3-balance-ingress -n s3-balance
```

### 性能调优
- 调整负载均衡策略
- 优化数据库连接池
- 配置合理的缓存策略
- 监控资源使用情况

## 🔗 集成外部系统

### 已有 Prometheus
在外部 Prometheus 配置中添加：
```yaml
scrape_configs:
  - job_name: 's3-balance'
    static_configs:
      - targets: ['s3-balance-service.s3-balance.svc.cluster.local:8080']
```

### 现有监控系统
- 通过 exporters 暴露指标
- 使用统一的日志格式
- 集成告警通知渠道

## 📖 参考文献

- [Docker Compose 文档](https://docs.docker.com/compose/)
- [Kubernetes 官方文档](https://kubernetes.io/docs/)
- [HELM 官方文档](https://helm.sh/docs/)
- [Prometheus 最佳实践](https://prometheus.io/docs/practices/)
- [Grafana 文档](https://grafana.com/docs/)