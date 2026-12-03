# 验证记录与边界

以下为 2026-12-02 的历史验证记录；其中 Python SDK helper 已在后续 Go 原生下载改造中删除，历史命令不再适用。没有安装集群资源，没有 GPU 或模拟引擎端到端验收。

## Go 原生下载与 busybox 改造（2026-12-03）

- `model-tool` 的 `resolve`、`download` 改为 Go HTTP 实现；不再依赖 Python SDK 或 Git 可执行文件。其余扫描、发布和测试能力仍由同一二进制的子命令承载。
- `make vet build`、`go test -mod=readonly -count=1 -coverprofile=artifacts/coverage.out ./...` 及 artifact / CLI race 检查通过；两个入口的 linux/arm64 静态交叉编译通过；生成 deepcopy、CRD、RBAC 后内容不变。
- 离线 HTTP 回归覆盖 HF / ModelScope 固定 commit、完整清单、摘要校验、Range 重试、恶意路径、缓存篡改和凭据隔离；不等于真实远端完整下载或私有仓库认证验收。
- 公开 ModelScope 仓库 `qwen/Qwen2.5-0.5B-Instruct` 的 `master` 已通过 Go `resolve` 实际解析为完整 commit；未下载该模型权重，HF 公网访问超时，不宣称远端双源完整验收。
- 两个 busybox 镜像已在本地 amd64 构建并验证入口、CA 证书和工具无 Python/Git 依赖；构建时通过 `GO_IMAGE` 指定本地可访问的 Go 1.26.0 镜像源。未推送镜像，未验收真实集群、GPU 或 arm64 容器运行。

## Helm chart、examples 与多架构构建（2026-12-03）

- `make generate manifests`、`make ci`、`make build-all`、`make chart-package` 均通过；amd64/arm64 两个静态二进制分别生成到 `bin/linux/<arch>/`。
- chart lint/template、CRD/RBAC 副本同步、命名空间与 SA/Binding 身份、空/非法 digest 拒绝、Kubernetes 1.35 拒绝均通过。打包包含三个完整 CRD，排除仅渲染用的测试 digest。
- 六个 examples 均通过生成 CRD 的 OpenAPI/default/CEL 校验；没有执行集群 apply、模型/GPU 或 Helm 真实 rollout。
- 镜像构建/加载/单架构推送/多架构推送参数通过 `make -n` 检查，默认 `ghcr.io/kcrow-io`；本轮未实际推送镜像或 chart。

## 历史实际执行结果

| 检查 | 结果 | 范围 |
| --- | --- | --- |
| `go version` | `go1.27.4 linux/amd64` | 工程声明 Go 1.26.0；不是 Go 1.26 实测 |
| `make generate manifests` | 通过 | controller-gen v0.23.0 生成 deepcopy、三类 CRD 和 RBAC |
| `go test ./... -count=1` | 全部通过 | API/schema/CEL、artifact、runtime、mtest、工具和 fake client 控制器回归 |
| `go vet ./...` | 通过 | Go 静态检查 |
| `make build` | 通过 | controller 与 `CGO_ENABLED=0` model-tool 编译 |
| `python3 -m unittest discover -s internal/artifact -p 'sdk_helper_test.py'` | 通过，3 tests | SDK helper 本地单元检查，不是完整远端下载 |
| `kubectl kustomize config/default` | 通过 | 8 个安装对象；未连接集群 |
| Python/PyYAML 安装与 samples 检查 | 通过 | 8 对象、角色绑定引用与全部 sample YAML 可解析；不把占位镜像当真实 digest |

源码副本没有 `.git`，因此不能提供 Git diff；本轮复读了修改段落，并通过最终统一测试。没有主动提交。

## 本轮补齐的契约

- 制品失败重试先等待旧 Pod 退出，避免同一模型 PVC 出现两个准备 writer；保留 terminating Pod 的屏障。见 [制品协调](<../internal/controller/modelartifact_controller.go>) 与 [保护回归](<../internal/controller/modelartifact_protection_test.go>)。
- 配置挂载拒绝 Python 启动代码/字节码和动态链接器覆盖；不开放任意 command。见 [运行构建](<../internal/runtime/pod.go>) 与 [运行回归](<../internal/runtime/pod_test.go>)。
- 普通 `.index.json` 不冒充权重索引；明确权重索引及 `weight_map` 仍检查缺失、空值和分片。扫描输入/输出模态、embedding 维度 Unknown 原因与证据传递一致，`hidden_size` 不假报最终 embedding 维度。见 [扫描器](<../internal/artifact/scan.go>)、[文件回归](<../internal/artifact/artifact_test.go>) 与 [事实传递回归](<../internal/controller/modelartifact_result_test.go>)。
- 测试授权前拒绝正在删除的最新部署；授权持久化绑定具体 Pod UID，重启不向替代 Pod 扩权。见 [测试协调](<../internal/controller/modeltest_controller.go>) 与 [授权回归](<../internal/controller/modeltest_authorization_test.go>)。
- 测试结构化摘要先持久化，再清理执行资源；状态写失败不先删除 Job。清理使用实时 APIReader，确认 Pod/Job 及依赖资源消失，未完成则重排且不修改终态。见 [边界回归](<../internal/controller/modeltest_review_test.go>) 与 [清理回归](<../internal/controller/modeltest_cleanup_test.go>)。
- 流式 Content-Type 按标准媒体类型解析，拒绝缺失/null choice index；音频 fixture 与 JSONL 数据集复用受限 regular-file 读取，拒绝符号链接、越界、目录和超大文件。见 [执行器回归](<../internal/mtest/mtest_test.go>) 与 [工具桥接](<../cmd/model-tool/mtest.go>)。

## P0–P5 完成范围

| 阶段 | 现有交付与本地证据 | 保留验收项 |
| --- | --- | --- |
| P0 | Go module、三类 API/status/CEL、生成代码/CRD/RBAC、入口与构建文件；[schema 检查](<../api/v1alpha1/schema_test.go>)通过 | 工程采用 K8s 1.36；目标集群版本、原生 sidecar 与真实 admission 未验证 |
| P1 | PVC/Job/commit/重试、SDK helper、安全扫描、清单、原子发布、扩容与引用保护实现及单元/协调检查 | HF/ModelScope 完整仓库、认证、续传、限流、磁盘和 CSI 实测 |
| P2 | 两种引擎构建、保留参数、离线/digest/快照、停机更新、暂停和内部 Service；运行与协调检查通过 | 真实镜像参数兼容、模型加载、调度和探针 |
| P3 | 显式协议矩阵、固定样例、静态响应解析、质量/性能指标、报告与有界日志；不启动模拟服务器 | 真实引擎接口与模型任务组合，非独占性能解释 |
| P4 | 在线/隔离 Job、latest/授权/冻结、取消/超时/清理与重启逻辑；fake client 回归通过 | 真实 informer/GC 延迟、leader election、sidecar 退出、设备释放与挂载冲突 |
| P5 | [安装说明](<../README.md>)、[操作说明](<operations.md>)、样例、工具镜像构建和本记录 | Docker build/push、真实 digest、目标环境安装及升级演练 |

第 11 节实施清单中的外部环境确认与实机验收不因本地测试通过而自动完成。首次授权前候选 Pod 消失时仍受原始总 deadline 约束，不承诺立即判定 JobLost。

## 明确未验证

- **真实 Kubernetes 集群**：未安装 CRD/RBAC/controller，未运行 API admission、leader election、原生 sidecar 生命周期、Job/GPU 释放或故障恢复演练。
- **GPU/推理**：未启动真实 vLLM/Omni、未加载模型，没有真实质量/性能结论。固定协议基线为 v0.32.0，不保证任意镜像兼容。
- **存储**：未实测 CSI 扩容、RWX/RWO/RWOP 并发挂载、跨节点拓扑、报告备份与底层 PV 回收。模型和数据集冻结仍是运维约束。
- **镜像发布**：未执行 Docker build/push，没有可交付镜像 digest；安装前必须用实际推送结果替换 `REPLACE_*`。
- **SDK/来源**：本轮没有进行完整远端下载或认证测试，不将历史局部核对写成完整 SDK 链路已验。

复跑命令：

```sh
make generate manifests
go test ./... -count=1
go vet ./...
make build
kubectl kustomize config/default
```
