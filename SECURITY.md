# Security

本项目尚未声明稳定版本的安全支持窗口；部署前请评估当前代码与目标环境，并固定实际推送的镜像 digest。

## 报告漏洞

请优先使用项目 GitHub 仓库的 **Security → Report a vulnerability** 私密报告入口（需仓库管理员启用）。如果入口未启用，先通过不含漏洞细节的 Issue 请求维护者提供私密沟通方式；不要公开利用方法、真实模型凭据、kubeconfig 或报告中的敏感数据。

报告请包含影响版本/commit、影响范围、最小复现和建议缓解方式，使用脱敏数据。项目暂不承诺响应或修复时限。

## 部署边界

- 控制器拥有跨命名空间的管理权限，先审阅生成的 [RBAC](<config/rbac/role.yaml>)。
- 工具镜像必须固定 digest；来源 token 只提供给 resolve/download，不传入引擎。
- 模型、数据集与报告 PVC 的写入权限由集群管理员隔离；Ready 后禁止外部修改模型文件。
- 下载/扫描不执行仓库代码；显式开启引擎的 `trustRemoteCode` 仍有代码执行风险。
- Helm 卸载不应删除 CRD、模型或报告 PVC。清理策略与权限边界见 [运维说明](<docs/operations.md>)。
