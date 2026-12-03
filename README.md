# model-manager

## 项目介绍

model-manager 是 Kubernetes 原生的模型生命周期管理控制器，提供模型下载、静态扫描、单实例推理部署与独立测试能力。

项目仓库：[kcrow-io/model-manager](https://github.com/kcrow-io/model-manager)，Go module 为 `github.com/kcrow-io/model-manager`。命名空间级 API 为 `models.modelmanager.io/v1alpha1`：

- **ModelArtifact**：从 HuggingFace / ModelScope 解析固定 commit、下载、扫描并发布模型制品。
- **ModelDeploy**：基于模型制品管理 vLLM / vLLM-Omni 单实例推理服务，支持暂停、恢复与配置刷新。
- **ModelTest**：独立执行在线或隔离测试，输出检查结果、质量和性能报告；测试不是部署发布门禁。

## 快速入门

### 1. 准备环境

- Go 版本遵循 [go.mod](<go.mod>)，本地构建需要 Make、Bash 和 Docker；多架构发布另需 Docker Buildx。
- 准备 Kubernetes 1.29+ 集群（启用原生 sidecar）、Helm 3、安装 CRD/集群 RBAC 的权限和可用 CSI/StorageClass。
- 推理需要匹配的设备插件、资源容量及兼容引擎镜像；来源凭据和存储准备见 [运维说明](<docs/operations.md>)。

```sh
git clone https://github.com/kcrow-io/model-manager.git
cd model-manager
make build
make docker-build-amd64 TAG=dev  # docker build，仅本地构建，不推送
```

### 2. 发布镜像

默认镜像仓库为 `ghcr.io/kcrow-io`，需要对应包的写权限。登录后选择单架构或多架构发布：

```sh
# 单架构：docker build + docker push，标签为 v0.1.0-amd64
make docker-push GOARCH=amd64 TAG=v0.1.0

# 或多架构：docker buildx build --push，标签为 v0.1.0
# make docker-buildx TAG=v0.1.0
```

从实际推送结果获取 controller 和 model-tool 各自的 digest。以下占位值必须替换，不能直接安装；单架构镜像必须与运行节点架构匹配。认证、仓库覆盖与完整发布步骤见 [发布流程](<release-process.md>)。

### 3. Helm 安装

```sh
export CONTROLLER_DIGEST='sha256:REPLACE_WITH_REAL_CONTROLLER_DIGEST'
export TOOL_DIGEST='sha256:REPLACE_WITH_REAL_TOOL_DIGEST'

helm upgrade --install model-manager ./charts/model-manager \
  --namespace model-manager-system --create-namespace \
  --set-string image.digest="$CONTROLLER_DIGEST" \
  --set-string toolImage.digest="$TOOL_DIGEST" \
  --wait --timeout 5m
```

[Helm chart](<charts/model-manager/README.md>) 包含控制器、RBAC 和三类 CRD；默认空 digest 或非法 digest 会拒绝渲染。工具镜像必须固定为真实 digest，不接受仅 tag 的部署方式。升级前须单独审阅并通过 server-side apply 更新 CRD，Helm 不自动升级已有 CRD。

### 4. 创建模型、部署与测试

按 [场景示例](<examples/README.md>) 的依赖顺序，选择模型来源、推理引擎和测试模式，替换凭据、StorageClass、模型及引擎镜像后再应用；不要批量应用整个示例目录。

- Artifact Ready 仅表示下载、检查和扫描完成，不保证引擎可以加载。
- Deploy 的内部 Service/endpoint 存在不等于服务可用。
- Test 一对象一次执行，终态冻结，重跑需使用新名称；Succeeded 不代表质量或性能达标。
- 模型和数据集必须冻结；删除 Test 不清理已有报告，Artifact 使用 Delete 策略可能同时删除模型与报告。

## Kubernetes 兼容性

| 项目 | 兼容性说明 |
| --- | --- |
| 最低版本 | Kubernetes 1.29，隔离测试依赖原生 sidecar，需启用 `SidecarContainers` |
| 隔离测试 | 使用原生 sidecar（`initContainers[].restartPolicy: Always`），不提供旧版本兼容替代 |
| 存储与设备 | 需要可用 CSI/StorageClass；GPU 推理需要相应设备插件及兼容资源 |
| 引擎协议基线 | vLLM v0.32.0 / vLLM-Omni v0.32.0，不保证任意镜像兼容 |

版本矩阵是代码契约，不是 GPU 实测声明。真实集群安装、CSI 行为和 GPU 推理仍待验收，已执行检查与未验证范围见 [验证记录](<docs/verification.md>)。

## 开发路线

- [x] 三类 API、控制器与 model-tool 入口、CRD/RBAC 和本地检查。
- [x] HuggingFace / ModelScope 制品准备、安全扫描与原子发布。
- [x] vLLM / vLLM-Omni 单实例部署、镜像固定与运行快照。
- [x] 在线/隔离测试、报告归档、取消、超时与资源清理。
- [x] Helm chart、安装示例与 amd64/arm64 构建入口。
- [ ] 目标集群、真实来源完整下载、CSI 与 GPU/推理引擎实机验收。
- [ ] 后续按独立设计推进 ModelAccess、跨节点/多副本、分阶段发布和 S3/OCI 等扩展。

已完成项表示代码与本地检查交付，不代表生产环境验收。阶段定义及未来扩展边界见 [设计文档](<docs/design/README.md>)。

## 参考文档

- [Helm chart 与升级说明](<charts/model-manager/README.md>)
- [场景示例](<examples/README.md>)
- [运维说明](<docs/operations.md>)
- [设计文档](<docs/design/README.md>)
- [验证记录与边界](<docs/verification.md>)
- [发布流程](<release-process.md>)
- [贡献指南](<CONTRIBUTING.md>)
- [安全策略](<SECURITY.md>)

## 联系我们

问题反馈、功能建议和使用讨论请提交 [GitHub Issue](https://github.com/kcrow-io/model-manager/issues)。安全问题请遵循 [安全策略](<SECURITY.md>)，不要在公开 Issue 中披露凭据或漏洞利用细节。

## 贡献者

感谢所有参与开发、文档完善、测试和问题反馈的贡献者。完整名单见 [GitHub Contributors](https://github.com/kcrow-io/model-manager/graphs/contributors)。参与方式及检查要求见 [贡献指南](<CONTRIBUTING.md>)，欢迎提交 Issue 和 Pull Request。
