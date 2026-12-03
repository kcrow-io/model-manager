# 运维操作

所有命令从项目目录执行。以下是待在目标环境执行的操作步骤，不是已执行验收结果。安装与镜像构建见 [README](<../README.md>)。

## 1. 命名空间、来源凭据与存储

```sh
kubectl create namespace models
```

三类 CR、Secret、ConfigMap 与数据集 PVC 都必须同命名空间。来源 Secret 的 **key 为 `token`，内容为 JSON `{"token":"…"}`**，不是裸 token；模板见 [Secret 样例](<../config/samples/source-secret.yaml>)。HF 和 ModelScope 分别使用各自凭据，不得混用。真实凭据不要提交 Git、写进命令参数、报告或工单；例如从权限受限的本地 JSON 文件创建：

```sh
kubectl -n models create secret generic source-auth --from-file=token=/secure/hf-auth.json
kubectl -n models create secret generic modelscope-auth --from-file=token=/secure/ms-auth.json
```

公开仓库无需认证时可在创建 Artifact 前移除 `credentialsSecretRef`。引用本身属于不可变 source，不能创建后换引用；可以原地轮转同名 Secret 内容。凭据仅挂载来源解析/下载容器，不进入扫描、服务引擎或测试容器。

编辑 [HF 样例](<../config/samples/artifact-huggingface.yaml>) / [ModelScope 样例](<../config/samples/artifact-modelscope.yaml>) 的 `storageClassName`、容量与访问模式，再创建所需的一种制品：

```sh
kubectl -n models apply -f config/samples/artifact-huggingface.yaml
kubectl -n models get ma example-hf -w
kubectl -n models get ma example-hf -o yaml
```

下载客户端只访问来源的 HTTPS API，不执行模型代码；有远端 SHA256 / Git blob 摘要的文件支持 Range 断点续传并在完成后重算摘要，没有摘要时重新完整下载。ModelScope 递归清单达到服务端 3000 项上限时改为逐目录枚举；若单个目录仍达到上限则拒绝发布，不把可能截断的仓库标记为完整。

来源 revision 首次成功解析为完整 commit 后持久化，分支以后移动不改变此制品。source、modelPath、StorageClass、accessModes 不可变；换版本新建 Artifact。失败自动重试有界，手动改变 `retryNonce` 可重新尝试失败对象，但不会重新解析已固定 commit：

```sh
kubectl -n models patch ma example-hf --type=merge \
  -p '{"spec":{"retryNonce":"retry-2"}}'
# 只允许增大，要求 CSI/StorageClass 支持扩容，不会重新下载 Ready 制品。
kubectl -n models patch ma example-hf --type=merge \
  -p '{"spec":{"storage":{"size":"40Gi"}}}'
kubectl -n models get ma example-hf -o jsonpath='{.status.storage}'
```

存储需覆盖完整仓库、下载 cache、staging、metadata 和持续增长的测试结果；不是只按最终权重大小预留。RWX 示例不是存储能力承诺。RWO 限制跨节点挂载，RWOP 限制多 Pod，即使在线引擎只读模型，测试也需要在同一制品 PVC 写报告。只读访问模式不适合准备流程和报告写入。共享/拓扑能力以实际 CSI 为准。

**挂载冲突不自动复制、迁移 PVC，不停在线服务来腾盘。** 查看 Test conditions、Job/Pod Events 与 PVC；等待受从 Test 创建时间计算的总超时约束。隔离测试仍需 GPU、内存、调度与存储容量，单副本服务并不意味着测试不额外占资源。

## 2. 直接运行、暂停与显式刷新

把 [部署样例](<../config/samples/deploy.yaml>) 的 `runtime.image` 换成兼容 **vLLM v0.32.0** 的真实 digest，按硬件修改资源和调度，然后：

```sh
kubectl -n models apply -f config/samples/deploy.yaml
kubectl -n models get md example -w
kubectl -n models get md example -o jsonpath='{.status.conditions}'
kubectl -n models get md example -o jsonpath='{.status.service}{"\n"}{.status.endpoints}{"\n"}'
```

默认直接运行 `suspend: false`。端口/探针/模型路径/servedModelName 由管理器生成；不提供任意 command、Pod template 或用户探针。`extraArgs` 不得覆盖管理器保留参数及其别名；GPU 资源名不限定厂商。切换 `runtime.engine: vllm-omni` 时必须同时选择兼容 **vLLM-Omni v0.32.0** 镜像及其支持能力，不能仅改字符串就假定所有模型可运行。

固定执行器协议矩阵：vLLM 支持文本 Chat/Completion、Embedding、Rerank、ASR；Omni 支持文本 Chat、图像生成和 TTS。矩阵仅覆盖单一声明输入/输出组合，流式仅文本接口；联合模态或未知协议组合明确拒绝。详见 [协议实现](<../internal/mtest/protocol.go>)。默认离线、`trustRemoteCode: false`；显式开启远端代码有代码执行风险，离线和只读不是对恶意镜像的强隔离。

```sh
# 暂停服务；保留 Service 和运行配置供隔离测试，不删除 Artifact。
kubectl -n models patch md example --type=merge -p '{"spec":{"suspend":true}}'
# 确认原服务 Pod 已消失后再安排有资源冲突的隔离测试。
kubectl -n models get pods
kubectl -n models apply -f config/samples/test-isolated.yaml
# 恢复服务（不自动重新解析未改变的镜像和配置）。
kubectl -n models patch md example --type=merge -p '{"spec":{"suspend":false}}'
# 同一 tag 或可变 ConfigMap 需要显式刷新，nonce 必须与上次不同。
kubectl -n models patch md example --type=merge \
  -p '{"spec":{"runtime":{"refreshNonce":"refresh-2"}}}'
```

可变 ConfigMap 按 `runtime.configFiles` 的 `configMapRef.name/key/mountPath` 引用，执行使用控制器不可变快照，不直接挂载来源。仅修改 ConfigMap 内容不触发部署；显式刷新或运行配置修改时重新取值。更新先停旧实例、等待退出，再启新实例；Deployment/StatefulSet 均允许停机，不自动回滚，不读取测试结果决定流量。

## 3. 在线/隔离测试、取消与重跑

```sh
# 在线性能测试共享业务资源，非独占；需最新部署可用。
kubectl -n models apply -f config/samples/test-online.yaml
kubectl -n models get mt -w
kubectl -n models get mt example-online -o yaml
# 取消只修改 annotation，不修改不可变 spec；接受后不可恢复。
kubectl -n models annotate mt example-online models.modelmanager.io/cancel=true --overwrite
```

在线测试定向 Pod UID，不经可能切换后端的 Service；目标/配置变化终止为 TargetChanged，不停止在线服务。隔离测试是一个 Job Pod，原生 sidecar 引擎与执行器共存，执行器结束后 Kubernetes 终止 sidecar。两种模式均在实际执行授权前取最新部署配置，Running 快照/授权持久化后冻结；不是创建 Test 时就固定版本。已 Running 隔离测试可在 Deploy 删除后继续，在线目标消失则失败。

Test spec 不可修改，终态不可重跑；重新执行需复制样例并换 `metadata.name`。不要用原名称重新 apply 试图重跑。总超时包括排队、镜像拉取、挂载和启动等待，重启控制器不重置 deadline。Startup 在线没有充分启动证据时标为 NotObserved，不会为了测试重启服务。

质量测试使用同命名空间已有 PVC，只读挂载到 `/dataset`，例如：

```yaml
spec:
  deployRef: {name: example}
  mode: Isolated
  checks: [Quality]
  dataset:
    pvcRef: {name: existing-evaluation-data}
    path: datasets/evaluation.jsonl
```

把该片段放入新的完整 ModelTest。JSONL 行示例：`{"schemaVersion":"mtest/v1","input":"Say hello","reference":"hello"}`；ASR 使用相对 `audioPath` 和 `reference`。字段以 [数据集实现](<../internal/mtest/metrics.go#L89-L96>) 为准；工具不负责下载/上传数据集。测试期间禁止外部写入，摘要只记录观察内容，不保证存储原子快照。质量指标没有阈值，低分/低吞吐本身不导致失败；请求和结构验证失败必须检查逐项结果。在线性能受业务/其他测试干扰，不是独占容量认证。

### model-tool 内置冒烟数据集

model-tool 二进制通过 `go:embed` 内置简单数据集，构建工具镜像时一并包含，无需下载数据或挂载 PVC：

| `datasetPath` | 内容 |
| --- | --- |
| `text-generation.jsonl` | 三条简单文本问答，带参考答案 |
| `asr.jsonl` | 一条 `hello world` 转写样例，复用内置 eSpeak WAV |

直接运行 `model-tool mtest --request request.json` 时，在原有完整请求中设置：

```json
{
  "checks": ["Quality"],
  "datasetRoot": "builtin",
  "datasetPath": "text-generation.jsonl"
}
```

ASR 使用 `asr.jsonl` 并声明对应任务/协议。以上是请求片段，身份、引擎、端点和任务等字段仍须填写。这些数据仅用于冒烟检查，不是模型质量评测基准；报告包含样例及音频摘要。MinimalRequest / Performance 沿用各协议的内置固定输入。Kubernetes ModelTest 的 Quality 仍显式引用 PVC 数据集，不改变已有 API 或自动替换用户数据。

## 4. 冻结、报告与删除

制品 PVC 目录：`staging/`、冻结的 `artifact/`、`metadata/`、`tests/<test-uid>/`。模型摘要只覆盖 artifact；服务只读挂载模型入口，测试报告写入器只获得自身测试子目录。受控初始化步骤创建该目录。**禁止外部修改 Ready 模型目录；不周期巡检，不每次启动全量重算权重摘要。** 数据集也需在执行期间冻结。

从 Test status 的 `artifacts` 和 `toolResult` 检查报告路径、摘要、complete/truncated/reason；摘要 status 不是完整报告。详细报告和限量日志保存在原制品 PVC，不新建结果 PVC。日志/归档尽力而为，取消、超时、磁盘失败可能不完整；不能把缺报告解释为完整通过。按实际存储运维方式只读备份报告，禁止临时管理 Pod 修改 artifact。

| 操作 | 数据效果 |
| --- | --- |
| 删除 ModelTest | 清理测试执行资源，**默认不清理已有报告**；先记下 UID 和路径 |
| 删除 ModelDeploy | 清理服务/工作负载/不再使用快照，不删除 Artifact，不级联删除 Test |
| 删除 Artifact，Retain（默认） | 使用中阻止清理；无引用后保留无 ownerReference 的 PVC 与身份标签，人工备份/管理 |
| 删除 Artifact，Delete | 无部署引用/活动测试后删除 PVC，**同盘模型与报告一起删除**；PV 是否释放由回收策略决定 |

```sh
# 危险：确认备份与消费者清空后才能执行；不是常规卸载步骤。
kubectl -n models patch ma example-hf --type=merge -p '{"spec":{"deletionPolicy":"Delete"}}'
kubectl -n models delete ma example-hf
```

不要手工移除 finalizer 来绕过引用保护。Retain 不代表永久不可删除；删除 Namespace、管理员直接删 PVC、底层存储回收仍可造成数据丢失。控制器升级前备份 CR/报告，构建并推送新控制器和工具镜像、更新真实 digest、server-side 重应用安装清单；先检查 CRD/CEL 兼容性。现有 Ready 制品不会因工具升级重写，已开始测试使用已固定工具/运行快照；需要新逻辑结果应创建新 Test。未完成执行与授权兼容性需在目标环境升级演练，不承诺跨任意版本无缝接管。
