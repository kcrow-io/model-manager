# Release process

发布前执行 [贡献检查](<CONTRIBUTING.md>)，审阅 CRD/RBAC 变更，并在目标集群验证模型下载、引擎和测试流程。尚未执行的实机验收必须在发布说明中列出。

## 1. 构建与推送镜像

默认仓库为 `ghcr.io/kcrow-io/model-manager` 和 `ghcr.io/kcrow-io/model-manager-tool`。`GHCR_USERNAME` 使用拥有对应包写权限的 GitHub 用户名，不要使用组织名登录；凭据通过标准输入提供，不写入版本库。

```sh
printf '%s' "$GHCR_TOKEN" | docker login ghcr.io -u "$GHCR_USERNAME" --password-stdin
make build-all
# 以下命令明确执行推送；TAG 换成准备发布的版本。
make docker-buildx TAG=v0.1.0
# 如需分架构独立 tag，而非一个多架构 manifest：
make docker-push-all TAG=v0.1.0
```

`docker-buildx` 推送 linux/amd64、linux/arm64 的统一 `TAG`；`docker-push-all` 推送 `TAG-amd64`、`TAG-arm64`。不要把架构独立 digest 当成另一个架构的镜像。可覆盖 `REGISTRY`、`CONTROLLER_IMAGE`、`TOOL_IMAGE`、`PLATFORMS`、`ARCHS`、`GO_IMAGE`、`GOPROXY`。

从 `docker push` / Buildx 输出或 `docker buildx imagetools inspect <image>:<tag>` 记录真实 digest。不要使用示例占位 digest 安装。GitHub 的 [镜像工作流](<.github/workflows/image.yml>) 同样支持 `v*` tag 或手动触发；不要同时手动和自动覆盖同一版本 tag。

## 2. 打包与部署 chart

编辑 [Chart.yaml](<charts/model-manager/Chart.yaml>) 中的 chart `version` 和 `appVersion`，然后：

```sh
make generate manifests
make ci
make chart-package
```

产物保存在 `artifacts/`；打包不上传 chart。使用 [chart 安装说明](<charts/model-manager/README.md>) 指定刚推送的 controller/tool digest。Helm 不负责升级 `crds/` 中已有 CRD，升级前备份 CR/报告，审阅后执行 server-side apply，再升级 Helm release。

## 3. 发布记录

由维护者自行提交、创建/推送版本 tag 和发布说明，记录镜像 digest、chart 版本、兼容 Kubernetes/引擎版本、迁移要求及实际验证。助手不会自动提交或推送 Git。
