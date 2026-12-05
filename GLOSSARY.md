# GLOSSARY

本文件记录项目领域词汇。架构词汇（module / interface / implementation / depth / deep / shallow / seam / adapter / leverage / locality）见 `codebase-design` skill，不在此重复。

## source mutation

源（source）的 config 行与 credential 生命周期的唯一变更入口。interface 为 `upsertSource(req sourceRequest) error` 与 `deleteSource(id string) (modelsRemoved int, err error)`；控制台源表单、model create（带 `base_url` 时）与源删除都经过它，读路径不经过。凭证名规则：`api_key` → 已有源的 `KeyName()` → 源 id。