# GLOSSARY

本文件记录项目领域词汇。架构词汇（module / interface / implementation / depth / deep / shallow / seam / adapter / leverage / locality）见 `codebase-design` skill，不在此重复。

## source mutation

源（source）的 config 行与 credential 生命周期的唯一变更入口。interface 为 `upsertSource(req sourceRequest) error` 与 `deleteSource(id string) (modelsRemoved int, err error)`；控制台源表单、model create（带 `base_url` 时）与源删除都经过它，读路径不经过。凭证名规则：`api_key` → 已有源的 `KeyName()` → 源 id。
## policy projection

config.Policy 到运行时值的唯一投影：`policy.Project(p) Projection` 同时给出路由用的 `router.Weights` / `pool.BreakerPolicy` 与控制台展示用的生效配置（`WeightsConfig` / `PenaltiesConfig` / `BreakerConfig`）；`policy.ProjectPolicy` 给出 `router.Policy`。语义与 router/pool 构造时一致：零值窗口修复为默认，权重项零值=关闭，breaker 全字段零值修复。服务（`routingConfig` / `buildPolicies`）与控制台（`GET /admin/api/policy`、`/policies`）都经过它。
