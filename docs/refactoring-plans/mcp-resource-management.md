# MCP Resource 获取与创建能力

## 背景与问题

现有 MCP 注册了 `create_knowledge`、`get_knowledge`、`search_knowledges`，客户端尚不能发现或创建用于归类知识的业务 resource。本文的 resource 指 QukaAI 业务资源，不是 MCP 协议的 resources/read 能力。

本次复用 `ListSpaceResources` 返回当前空间资源，并补充虚拟的默认 `knowledge`。MCP 请求已绑定用户与空间，但认证目前只检查空间成员关系，未执行 REST 路由中的 RBAC 权限与 resource 限流。

## 目标与接口方案

新增以下工具，复用 `ResourceLogic`：

| 工具 | 输入 | 输出与范围 |
| --- | --- | --- |
| `list_resources` | 无 | `{list: Resource[]}`，当前认证空间内可用的资源，包含默认 `knowledge`，便于后续调用 `create_knowledge` |
| `create_resource` | 可选 `id`、`title`、`description`、`cycle`；必填 `tag` | 返回创建成功的资源信息，创建者与空间均取自认证上下文 |

列表只返回当前认证空间中可用的资源，供当前空间的知识写入使用。参数不接受任意 `user_id` 或 `space_id`。

创建规则：

- 未提供 ID 时使用现有 `utils.GenUniqIDStr` 生成；未提供标题时沿用业务层的 ID 回退逻辑。
- `cycle` 单位为天，默认 0 表示不过期；拒绝负数与超出数据库 int 范围的值。
- 按数据库约束校验 ID 最多 32 字符、标题和标签最多 255 字符，拒绝空白标签。
- 保留 `knowledge` 保留字及同空间重复 ID 的既有业务校验。
- 成功响应提供实际写入的 ID、空间、标题、描述、标签、周期与创建者；如包含创建时间，应取实际持久化值，避免自行推测时间。

## 实施步骤

1. 在 `pkg/mcp/tools/resource.go` 定义输入输出、handler 与注册函数。
2. handler 校验认证上下文，执行参数校验，调用现有业务逻辑。
3. 当前空间列表及创建操作复用 REST resource 路由的 `PermissionView` 检查；创建操作通过 `core.UseLimiter` 沿用 `resource:<space_id>` 键和 `resource` 操作配置。
4. 在 `registry.go` 注册两个工具，描述默认 `knowledge`、空间边界与知识写入的调用方式。
5. 新增工具单元测试与 MCP SDK 协议测试，补充调用示例及状态记录。

## 关键考虑点

- REST 当前的 resource 创建路由使用 `PermissionView`，本次保持一致；是否调整为编辑权限属于单独的权限策略变更。
- 不直接复用 Gin 中间件：MCP handler 使用标准 context，通过小范围辅助函数执行权限和限流校验。
- 新增错误统一使用 `pkg/errors` 与 `pkg/i18n` 错误码，认证缺失、非法参数、权限不足、限流及存储失败均作为 MCP 工具错误返回。
- 空列表输出 `[]`；默认 `knowledge` 由空间列表业务逻辑生成，不写入数据库。
- 不新增数据库字段或迁移；已有知识工具的接口保持兼容。
- 工作区已有 `go.sum` 和 `go-dependency-checksum-fix.md` 修改，实施时保留这些变更。

## 验证方案

- 校验两个工具的 tools/list 注册、输入 schema 与 tools/call 结构化响应。
- 验证认证缺失、用户与空间取自上下文、跨用户与跨空间隔离。
- 验证空间列表包含默认资源及同空间其他成员创建的资源，不返回其他空间的资源。
- 验证自动 ID、标题回退、可选字段、重复 ID、保留字、空白标签、字段长度及周期边界。
- 验证 RBAC 拒绝、限流拒绝、存储错误传播以及创建结果中的实际 ID。
- 运行 `gofmt`、`go test ./pkg/mcp/...` 及对应范围的 `go vet`；涉及业务层修改时补跑受影响测试。核心新增逻辑覆盖率目标超过 80%。

## 时间线与状态

| 阶段 | 状态 |
| --- | --- |
| 需求与现有实现分析 | 已完成，2026-11-03 |
| 方案文档 | 已完成，等待用户 review 与确认 |
| 工具实现与注册 | 待确认后实施 |
| 测试与使用示例 | 待实施 |

## 需要确认的问题

已根据用户 review 收敛范围（2026-11-03）：只新增 `list_resources` 和 `create_resource`，不新增 `list_user_resources`。列表范围限定为当前认证空间。其余实施方案等待确认。

## 相关文件

- `pkg/mcp/tools/registry.go`
- `pkg/mcp/tools/resource.go`（新增）
- `pkg/mcp/tools/resource_test.go`（新增）
- `pkg/mcp/auth/token.go`
- `app/logic/v1/resource.go`
- `app/store/sqlstore/resource.go`
- `app/store/sqlstore/resource.sql`
- `pkg/types/resource.go`
- `cmd/service/handler/resource.go`
- `cmd/service/router.go`
- `cmd/service/middleware/middleware.go`
- `app/core/plugins.go`
