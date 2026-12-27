#!/bin/bash

# S3 Balance 快速部署脚本
# 支持 Docker、Docker Compose、Kubernetes、HELM 四种部署方式

set -e

# 所有部署路径相对于仓库根目录，与调用位置无关。
cd "$(dirname "${BASH_SOURCE[0]}")/.."

# 显示帮助信息
show_help() {
    echo "S3 Balance 快速部署脚本"
    echo ""
    echo "用法: ./start.sh [选项]"
    echo ""
    echo "选项:"
    echo "  -m, --mode MODE     部署模式: docker|compose|kubernetes|helm"
    echo "  -e, --env ENV       环境: dev|test|prod (默认: dev)"
    echo "  -b, --build         构建镜像（Docker 或 Compose 模式）"
    echo "  -p, --port PORT     服务端口 (默认: 8080)"
    echo "  -h, --help          显示帮助信息"
    echo ""
    echo "示例:"
    echo "  ./start.sh -m compose -e prod"
    echo "  ./start.sh -m kubernetes"
    echo "  ./start.sh -m helm -e test"
}

# 默认参数
MODE="compose"
ENV="dev"
BUILD=false
PORT="8080"

# 解析命令行参数
while [[ $# -gt 0 ]]; do
    case $1 in
        -m|--mode)
            MODE="$2"
            shift 2
            ;;
        -e|--env)
            ENV="$2"
            shift 2
            ;;
        -b|--build)
            BUILD=true
            shift
            ;;
        -p|--port)
            PORT="$2"
            shift 2
            ;;
        -h|--help)
            show_help
            exit 0
            ;;
        *)
            echo "未知选项: $1"
            show_help
            exit 1
            ;;
    esac
done

# 输出配置信息
echo "🚀 S3 Balance 快速部署开始..."
echo "📋 配置信息："
echo "  部署模式: $MODE"
echo "  环境: $ENV"
echo "  构建镜像: $BUILD"
echo "  服务端口: $PORT"
echo ""

# 检查必要工具
check_requirements() {
    local tool=$1
    local tool_name=$2
    if ! command -v $tool &> /dev/null; then
        echo "❌ $tool_name 未安装"
        return 1
    fi
    echo "✅ $tool_name 已安装"
}

# Docker 模式部署
deploy_docker() {
    echo "📦 Docker 单容器部署..."
    
    check_requirements docker "Docker" || exit 1
    
    if [ "$BUILD" = true ]; then
        echo "🔨 构建 Docker 镜像..."
        docker build -t s3-balance:$MODE-$ENV -f deploy/docker/Dockerfile .
    fi
    
    echo "🚀 启动容器..."
    docker run -d \
        --name s3-balance-$ENV \
        -p $PORT:8080 \
        -v $(pwd)/deploy/docker/config.docker.yaml:/app/config/config.yaml \
        -v s3-balance-data:/app/data \
        -e TZ=Asia/Shanghai \
        --restart unless-stopped \
        s3-balance:$MODE-$ENV
    
    echo "✅ Docker 容器已启动"
}

# Docker Compose 模式部署
deploy_compose() {
    echo "🐳 Docker Compose 部署..."
    
    check_requirements docker "Docker" || exit 1
    check_requirements docker-compose "Docker Compose" || exit 1
    
    if [ "$BUILD" = true ]; then
        echo "🔨 构建 Docker 镜像..."
        docker build -t s3-balance:$MODE-$ENV -f deploy/docker/Dockerfile .
    fi
    
    echo "🚀 启动服务栈..."
    cd deploy/docker
    
    # 修改 docker-compose.yml 中的端口
    if [ "$PORT" != "8080" ]; then
        sed -i.bak "s/8080:8080/$PORT:8080/" docker-compose.yml
    fi
    
    docker-compose up -d
    
    # 恢复配置文件
    if [ "$PORT" != "8080" ]; then
        mv docker-compose.yml.bak docker-compose.yml
    fi
    
    cd ../..
    echo "✅ Docker Compose 服务已启动"
}

# Kubernetes 模式部署
deploy_kubernetes() {
    echo "☸️ Kubernetes 部署..."
    
    check_requirements kubectl "kubectl" || exit 1

    echo "应用单副本 SQLite 配置；旧部署请先按 deploy/README.md 迁移。"
    kubectl apply -f deploy/kubernetes/namespace.yaml
    kubectl apply -f deploy/kubernetes/configmap.yaml
    kubectl apply -f deploy/kubernetes/pvc.yaml
    if [ "$ENV" = "dev" ]; then
        kubectl apply -f deploy/kubernetes/deployment.yaml
    else
        # 根据环境替换镜像标签，不修改仓库中的部署文件。
        sed 's/image: s3-balance:latest/image: s3-balance:'"$ENV"'/' deploy/kubernetes/deployment.yaml \
            | kubectl apply -f -
    fi
    kubectl apply -f deploy/kubernetes/service.yaml
    kubectl apply -f deploy/kubernetes/ingress.yaml

    echo "✅ Kubernetes 部署完成"
}

# HELM 模式部署
deploy_helm() {
    echo "🔧 HELM Chart 部署..."
    
    check_requirements helm "HELM" || exit 1

    local chart="./deploy/helm/s3-balance"
    local -a values_args=()
    if [ "$ENV" = "prod" ]; then
        values_args=(-f "$chart/production-values.yaml")
    fi

    helm upgrade --install "s3-balance-$ENV" "$chart" ${values_args[@]+"${values_args[@]}"} \
        --namespace "s3-balance-$ENV" \
        --create-namespace \
        --wait

    echo "✅ HELM Chart 部署完成"
}

# 通用后处理
post_deploy() {
    echo ""
    echo "⏳ 等待服务启动..."
    sleep 10
    
    case $MODE in
        docker)
            echo ""
            echo "✅ Docker 部署完成！"
            echo "🔗 访问地址："
            echo "  📊 指标端点: http://localhost:$PORT/metrics"
            echo ""
            echo "📝 Docker 命令："
            echo "  docker logs -f s3-balance-$ENV    # 查看日志"
            echo "  docker stop s3-balance-$ENV      # 停止服务"
            echo "  docker rm s3-balance-$ENV         # 删除容器"
            ;;
        
        compose)
            echo ""
            echo "✅ Docker Compose 部署完成！"
            echo "🔗 访问地址："
            echo "  📊 Grafana 面板: http://localhost:3000 (admin/admin123)"
            echo "  🔥 Prometheus: http://localhost:9090"
            echo "  📈 指标端点: http://localhost:$PORT/metrics"
            echo ""
            echo "📝 Compose 命令："
            echo "  cd deploy/docker && docker-compose logs -f    # 查看日志"
            echo "  cd deploy/docker && docker-compose down     # 停止服务"
            ;;
        
        kubernetes)
            echo ""
            echo "✅ Kubernetes 部署完成！"
            echo "🔗 检查状态："
            echo "  kubectl get pods -n s3-balance"
            echo "  kubectl get svc -n s3-balance"
            echo "  kubectl get ingress -n s3-balance"
            echo ""
            echo "📋 常用命令："
            echo "  kubectl logs -f deployment/s3-balance-deployment -n s3-balance"
            echo "  kubectl get pvc s3-balance-data -n s3-balance"
            ;;
        
        helm)
            echo ""
            echo "✅ HELM Chart 部署完成！"
            echo "🔗 检查状态："
            echo "  helm status s3-balance-$ENV -n s3-balance-$ENV"
            echo "  kubectl get pods -n s3-balance-$ENV"
            echo "  kubectl get svc -n s3-balance-$ENV"
            echo ""
            echo "🔧 HELM 命令："
            echo "  helm uninstall s3-balance-$ENV -n s3-balance-$ENV"
            echo "  helm list -A"
            ;;
    esac
    
    echo ""
    echo "📊 监控指标查询："
    echo "  - 存储桶健康: s3_balance_bucket_healthy"
    echo "  - QPS: rate(s3_balance_s3_operations_total[1m])"
    echo "  - 延迟: histogram_quantile(0.95, s3_balance_s3_operation_duration_seconds_bucket)"
    echo ""
    echo "🎉 部署完成！享受 S3 Balance 服务！"
}

# 主执行逻辑
main() {
    echo "🚀 开始部署 S3 Balance..."
    
    # 根据模式执行部署
    case $MODE in
        docker)
            deploy_docker
            ;;
        compose)
            deploy_compose
            ;;
        kubernetes)
            deploy_kubernetes
            ;;
        helm)
            deploy_helm
            ;;
        *)
            echo "❌ 未知部署模式: $MODE"
            show_help
            exit 1
            ;;
    esac
    
    post_deploy
}

# 执行主函数
main