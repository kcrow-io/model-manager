# 按场景运行三类 CR

从项目根目录执行命令。先按 [安装说明](<../README.md>) 安装 CRD、RBAC 和 controller；这里不是安装包，也不是已完成的集群/GPU 验收。目录按场景拆分，**不要对整个 examples 执行 apply（含递归 apply）**，只选择当前步骤的单个文件。

| 场景 | 文件 | 使用条件 |
| --- | --- | --- |
| HuggingFace 制品 | [Artifact](<artifact-huggingface/artifact.yaml>) | HF 来源和同命名空间凭据 |
| ModelScope 制品 | [Artifact](<artifact-modelscope/artifact.yaml>) | ModelScope 来源和独立凭据 |
| vLLM 文本服务 | [Deploy](<deploy-vllm/deploy.yaml>) | 已 Ready 的 Artifact、真实引擎镜像 |
| vLLM-Omni 服务 | [Deploy](<deploy-vllm-omni/deploy.yaml>) | 单独核实的模型/镜像/能力组合 |
| 在线检查与性能 | [Test](<test-online/test.yaml>) | 最新部署可用，会共享业务资源 |
| 隔离启动与最小请求 | [Test](<test-isolated/test.yaml>) | 另起引擎，需要 GPU 与存储容量 |

## 1. 准备 namespace、secret、存储

```sh
kubectl create namespace models
kubectl get storageclass
kubectl get nodes -o custom-columns=NAME:.metadata.name,ALLOCATABLE:.status.allocatable
```

三类 CR、来源 Secret、配置 ConfigMap 和数据集 PVC 必须位于同一 namespace；本文所有 CR 均通过 `-n models` 创建。

来源认证从权限受限的本地 JSON 文件创建，**Secret key 是 `token`，文件内容是 JSON `{"token":"…"}`，不是裸 token**。不要把真实 token 放进 YAML、命令参数、Git 或报告；HF/ModelScope 使用各自的凭据，按所选来源执行一条：

```sh
kubectl -n models create secret generic source-auth --from-file=token=/secure/hf-auth.json
kubectl -n models create secret generic modelscope-auth --from-file=token=/secure/ms-auth.json
```

公开仓库无需认证时，在创建 Artifact **之前**移除 `source.credentialsSecretRef`。引用属于不可变 source，之后不能换引用，但可轮转同名 Secret 的内容。此目录不提供包含凭据的 Secret 清单。

编辑所选 Artifact 的 `storageClassName`、`size` 和 `accessModes`，不要原样使用占位符。20Gi/RWX 只是示例，不是容量或 CSI 能力保证。容量需覆盖完整仓库、cache、staging、metadata 和测试报告。下载与报告写入要求可写存储；RWO 可能限制跨节点挂载，RWOP 限制多 Pod。在线引擎只读挂载模型，不意味着在线测试无需同盘写报告。挂载冲突不会自动复制/迁移 PVC，也不会自动停在线服务腾盘。

## 2. 选择来源，等待 Artifact Ready

二选一；两个来源的示例仓库不表示已经验证其与引擎/GPU 的兼容性。ModelScope 仓库名使用该来源的 `qwen` 大小写。新模型/版本请先修改名称、repository、revision 和 modelPath。

```sh
# 路线 A：HuggingFace
kubectl -n models apply -f examples/artifact-huggingface/artifact.yaml
kubectl -n models wait --for=jsonpath='{.status.phase}'=Ready ma/example-hf --timeout=30m
kubectl -n models get ma example-hf -o yaml

# 路线 B：ModelScope（只在选择该来源时运行）
kubectl -n models apply -f examples/artifact-modelscope/artifact.yaml
kubectl -n models wait --for=jsonpath='{.status.phase}'=Ready ma/example-ms --timeout=30m
kubectl -n models get ma example-ms -o yaml
```

超时/Failed 时查看 conditions、attempt 的 Job、Pod Events 与 PVC，**不要继续部署**。Ready 证明制品已准备/扫描，不证明模型能启动或任务可用；facts 的 Unknown 不得解释为支持。核对 `status.resolvedSource.commit`、`content`、`scan` 与 `storage.pvcRef`。首次解析后的 commit 固定，分支移动不会更新该制品；source/modelPath/StorageClass/accessModes 不可变，换来源或版本应创建新 Artifact。

## 3. 选择引擎，替换真实镜像与 GPU 配置，再部署

先在实际仓库获取并核验引擎镜像的 digest，填入 `runtime.image`，格式为 `registry/repository@sha256:<实际64位十六进制摘要>`。不要编造全零/重复字符 digest，也不要把示例占位符当发布镜像。默认 ghcr 发布的 **controller/tool** 镜像在安装配置中管理，无需在这些 CR 内重复配置；此处 `runtime.image` 仅指推理引擎。

- [vLLM Deploy](<deploy-vllm/deploy.yaml>)：协议基线为 **vLLM v0.32.0**。默认引用 `example-hf`；选 ModelScope 时先将 `artifactRef.name` 改为 `example-ms`。
- [Omni Deploy](<deploy-vllm-omni/deploy.yaml>)：协议基线为 **vLLM-Omni v0.32.0**。必须先复制一种 Artifact 模板，换成你已核实被该镜像支持的模型与新名称，并按第 2 步等待它 Ready，再替换 `replace-with-ready-omni-artifact`。不要只把 `engine` 改为 Omni 或直接沿用上述文本模型就宣称兼容。此清单的 TextGeneration/OpenAIChat 是显式声明模板，不是支持结论；按实际模型能力修改声明。
- 两者都要按实际设备插件修改 GPU 资源名/数量（`nvidia.com/gpu: 1` 仅示例）、CPU/内存、tensor 并行数和必要的 `scheduling`。隔离测试也需要对应资源。不要盲目增加 `extraArgs` 或开启 `trustRemoteCode`；保留参数不可覆盖，远端代码存在执行风险。
- 固定执行器仅接受显式协议矩阵，参见 [协议实现](<../internal/mtest/protocol.go#L26-L38>) 与 [运维说明](<../docs/operations.md>)；未知/联合模态组合被拒绝，不能由扫描结果猜测引擎支持。

只运行所选的一组命令：

```sh
# vLLM 路线
kubectl -n models apply -f examples/deploy-vllm/deploy.yaml
kubectl -n models wait --for=jsonpath='{.status.available}'=true md/example-vllm --timeout=20m
kubectl -n models get md example-vllm -o yaml

# Omni 路线：先完成独立模型、镜像、资源与能力的核对/替换
kubectl -n models apply -f examples/deploy-vllm-omni/deploy.yaml
kubectl -n models wait --for=jsonpath='{.status.available}'=true md/example-omni --timeout=20m
kubectl -n models get md example-omni -o yaml
```

核对 observedGeneration、conditions、resolvedRuntime、service/endpoints；配置变更时不要把旧的 Available 状态当新配置已就绪。服务可用不等于测试通过，控制器不会按 Test 结果决定流量或自动回滚。

## 4. 再创建 Online 或 Isolated Test

以下 Test 默认引用 `example-vllm`，任务为 TextGeneration；Omni 路线需在创建前改 `deployRef.name` 为 `example-omni`，并确保 tasks/checks/performance 与所声明能力匹配（流式仅文本接口）。

```sh
# Online：先确认最新 Deploy 可用；对业务有负载影响。
kubectl -n models apply -f examples/test-online/test.yaml
kubectl -n models get mt example-online-1 -w
# 观察到终态后 Ctrl-C，再读取逐项结果与报告索引。
kubectl -n models get mt example-online-1 -o yaml
```

Online 定向具体 Pod UID；目标或配置变化可导致 TargetChanged，不会为了测试重启业务。性能是非独占观测，不是独占容量认证。

```sh
# Isolated：额外起一个引擎，可与在线服务争用 GPU/挂载。
# 如果资源不足，可先暂停本例服务，确认其 Pod 已退出再创建 Test。
kubectl -n models patch md example-vllm --type=merge -p '{"spec":{"suspend":true}}'
kubectl -n models get pods
kubectl -n models apply -f examples/test-isolated/test.yaml
kubectl -n models get mt example-isolated-1 -w
kubectl -n models get mt example-isolated-1 -o yaml
# 测试到达终态且 Job/Pod 已退出、设备释放后，再恢复服务。
kubectl -n models patch md example-vllm --type=merge -p '{"spec":{"suspend":false}}'
```

Omni 路线的暂停/恢复命令也应换成 `example-omni`。暂停保留 Service 和配置，不删除 Artifact。Isolated 要求集群支持原生 sidecar；它不复用在线 Pod。总超时包含排队/拉镜像/挂载/启动；终态可能为 Succeeded/Failed/Cancelled/TimedOut，不应只等待成功而忽略失败。

检查 `status.results` 的 outcome、reason、unobserved 以及 `artifacts`/`toolResult` 的 complete/truncated。完整报告位于制品 PVC 的 `tests/<test-uid>/`，不是独立结果 PVC。缺报告、Skipped、NotObserved 都不能当作通过；测试冻结实际执行时的快照，而非创建时的配置。

### 可选：质量数据集 PVC

不另建上传工具。准备同 namespace、已填充且测试期间禁止外部写入的 PVC；以自己的存储运维方式写入 `datasets/evaluation.jsonl`，行格式例如：

```json
{"schemaVersion":"mtest/v1","input":"Say hello","reference":"hello"}
```

复制 [隔离 Test](<test-isolated/test.yaml>)，换全新的 `metadata.name`，将 `checks` 改为 `[Quality]`，并在 spec 添加：

```yaml
dataset:
  pvcRef:
    name: existing-evaluation-data
  path: datasets/evaluation.jsonl
```

数据集只读挂载到 `/dataset`，工具不负责下载/上传，摘要不是原子存储快照；同样要验证挂载拓扑。质量指标没有自动阈值，低分本身不导致失败；请求/结构失败仍需查看逐项结果。

## 5. 重试、取消和清理

```sh
# Artifact 失败后修复网络/凭据内容/存储问题，再换一个 nonce 重试。
kubectl -n models patch ma example-hf --type=merge -p '{"spec":{"retryNonce":"retry-2"}}'
# 取消 Test：接受后不可恢复，不是暂停。
kubectl -n models annotate mt example-online-1 models.modelmanager.io/cancel=true --overwrite
```

Test spec 不可变、终态不重跑；重测需复制对应文件并换**新名称**后创建，不能原名称重新 apply。Ready 制品目录禁止外部修改；不要手工删 finalizer 绕过保护。

清理前记录 Test UID、报告路径及 Artifact PVC 名称并完成备份。只删除实际创建的对象；取消尚在运行的 Test 后等待其执行 Pod 退出，再按 Test → Deploy → Artifact 顺序处理：

```sh
kubectl -n models delete mt example-online-1 example-isolated-1
kubectl -n models delete md example-vllm
kubectl -n models delete ma example-hf
```

ModelScope/Omni 分支改成对应名称。删除 Test 默认保留报告；删除 Deploy 不删除 Artifact，也不级联 Test。此处 Artifact 默认 `Retain`，无引用后留下 PVC 供人工备份管理。**不要用删除 namespace 作为常规清理**，否则保留的 PVC 也会被删。只有已备份且确认无消费者时才考虑 deletionPolicy=Delete：会同时删除模型和同盘报告，底层 PV 仍受回收策略影响。完整边界见 [运维说明](<../docs/operations.md#4-冻结报告与删除>)。

## 本地与目标集群验证

现有 [schema 测试](<../api/v1alpha1/schema_test.go>) 验证生成 CRD、默认值和 CEL 转换约束：

```sh
go test -mod=readonly ./api/v1alpha1 -count=1
```

YAML 解析/静态 OpenAPI 验证不证明镜像存在、GPU 兼容或集群可运行，也不替代 CEL/admission。替换占位符后，在已安装本项目 CRD 的目标集群，逐个对将要使用的文件执行服务端 dry-run，例如：

```sh
kubectl -n models apply --dry-run=server -f examples/artifact-huggingface/artifact.yaml
kubectl -n models apply --dry-run=server -f examples/deploy-vllm/deploy.yaml
kubectl -n models create --dry-run=server -f examples/test-online/test.yaml
```

dry-run 通过也不会运行 controller、检查远端下载/镜像/GPU 或产生质量结果；真实验收仍须遵循上面的 Ready → Deploy → Test 顺序。
