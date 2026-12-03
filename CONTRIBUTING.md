# Contributing

先通过 Issue 说明问题、复现步骤和预期行为；API、存储布局或执行授权的变更先讨论设计。只提交与任务相关的修改，不在日志、样例或测试夹具中放入真实凭据。

## 环境与检查

- Go 版本遵循 [go.mod](<go.mod>)，需要 Make、Bash；部署验证需要 Helm 3。
- 单架构容器构建使用 `docker build`，多架构发布需要 Docker Buildx；模型/集群实测另需 Kubernetes 1.29+（须启用 SidecarContainers 原生 sidecar）、CSI、设备插件和兼容引擎。

```sh
make help
make fmt
make generate manifests
make ci
make race
```

`make manifests` 同步 [chart](<charts/model-manager/Chart.yaml>) 的 CRD/RBAC 副本。CI 检查生成结果和版本库一致；不要手动编辑生成清单。更新 API 后须同时更新 [examples](<examples/README.md>) 和相关测试。

## 提交和 PR

提交信息使用英文，每行不超过 70 个字符：

```text
Short imperative summary

- Explain the relevant change

```

PR 说明行为变化、执行过的验证和未验证边界。Go 单元测试不代表真实模型下载、GPU 推理或集群验收；涉及权限、路径和身份校验的修改须增加失败路径回归。

发布流程见 [release-process](<release-process.md>)；漏洞请遵循 [SECURITY](<SECURITY.md>)，不要在公开 Issue 中披露 token、kubeconfig 或未修复漏洞的利用细节。
