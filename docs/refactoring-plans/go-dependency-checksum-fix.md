# Go 依赖校验错误排查与修复计划

## 问题描述和背景

2026-11-03 检查发现，`go list -mod=readonly -m all` 和 `go build -mod=readonly ./cmd/` 均因 checksum mismatch 失败。

根因是 `go.sum:516` 中 `golang.org/x/net v0.0.0-20220722155237-a158d28d115b/go.mod` 的校验值末尾多了一个 `_`。该字符由提交 `e346f2c`（fix build）引入。

官方 `https://sum.golang.org/lookup/golang.org/x/net@v0.0.0-20220722155237-a158d28d115b` 返回的正确校验值为：

```text
h1:XRhObCWvk6IyKnWLug+ECip1KBveYUHfp+8e9klMJ9c=
```

## 改造目标和步骤

1. 用户确认后，仅删除该条校验值末尾多余的 `_`。
2. 重新运行依赖解析和主程序构建，确认恢复。

## 详细实施方案

- 对 `go.sum` 做单行、单字符修正，保持依赖版本不变。
- 运行 `go list -mod=readonly -m all`。
- 运行 `go build -mod=readonly -o /tmp/quka-dependency-check ./cmd/`。
- 检查 Git 差异，确认没有额外模块变更。

## 关键考虑点

- 本机 Go 为 1.25.1，满足 `go.mod` 和 `go.work` 要求的 Go 1.25.0；AGENTS.md 中 Go 1.23.1 的介绍已落后于模块声明。
- 对主模块、E2E 模块、商业模块及工作区的四个 sum 文件进行格式检查，仅发现上述一条格式错误。
- 本机还有被 Git 忽略的 `go.work`、`cmd/inject_saas.go` 和商业模块目录；其构建依赖工作区配置。
- 不需要通过升级依赖、清理整个模块缓存或关闭校验解决此错误。
- 临时副本验证只替换了错误校验值，未修改项目原有依赖文件。

## 时间线和状态追踪

| 阶段 | 状态 |
| --- | --- |
| 复现并定位错误 | 已完成，2026-11-03 |
| 官方校验值及 Git 历史核对 | 已完成 |
| 临时副本依赖解析 | 已通过，主模块解析出 345 个模块条目 |
| 临时副本主程序构建（关闭工作区，使用已跟踪源码） | 已通过 |
| 临时副本主程序构建（包含本机商业模块及注入文件） | 已通过 |
| 用户 review 和确认 | 待确认 |
| 修改项目 go.sum 并复验 | 待开始 |

## 需要确认的问题

- 是否按此最小方案修正 `go.sum` 的单个字符？

## 相关文件列表

- `go.sum:516`
- `go.mod`
- `go.work`（本机文件，Git 忽略）
- `cmd/inject_saas.go`（本机文件，Git 忽略）
- `pkg/plugins/commercial/go.mod`（本机商业模块）
