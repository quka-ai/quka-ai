# 服务端 Pi 交互验收清单

日期：2026-12-08  
范围：`quka-ai` 分支 `feat/server-pi-websocket`  
依据：同日《定界与落地方案：服务端 Pi 取代前端 Hermes》已批准的 MVP（§4.1、§5.2–§5.6、§8）

本清单给实现落地之后的审阅者 / 主人手测。自动化契约测试在实现前是红的，不能代替下面的手工路径。Pi 是可更换的对话层，人的记忆仍只走现有 MCP knowledge/resource。不要把 Quka 扩成 personal agent，不要改 ChatLogic / butler / journal / RAG，不要接入 Hermes MemoryProvider / `__memory__`，不要合入 `feat/new-editor`。

双向 WebSocket 上行不在本次。用户发言和中止走 HTTP。下行走现有 Centrifuge：`GET /api/v1/connect`，频道 `/pi_session/{spaceID}/{piSessionID}`。

## 0. 自动化（实现前应为红）

在仓库根目录：

```bash
go test -count=1 -timeout 120s ./pkg/socket/centrifuge/ -run 'PiSessionSubscribe|UnknownChannelPrefix'
go test -count=1 -timeout 180s ./cmd/service/ -run 'PiHTTP_|PiSession_|PiPermissionFixture|LLMGatewayRouteStill|ConnectRouteStill'
```

实现前预期：

- `TestPiSessionSubscribe_SpaceMemberWithoutOwnedSessionDenied`
- `TestPiSessionSubscribe_OutsiderDenied`
- `TestPiSessionSubscribe_IncompleteChannelDenied`

这三条红，是因为 `/pi_session/` 仍掉进 `OnSubscribe` 的未知前缀分支（只打日志然后放行）。订阅成功帧是 `{"id":2,"subscribe":{}}`，日志有 `Unknown channel prefix`。

- `TestPiHTTP_*` 与 `TestPiSession_*`（除下面的绿锁）红，是因为 `POST /api/v1/:spaceid/pi/sessions`、`.../prompt`、`.../abort` 尚未注册，响应体为 `404 page not found`。

应保持绿色、且不代表 Pi 已实现的锁：

- `TestUnknownChannelPrefixRemainsWarnOnly`：`/other/topic` 仍走原来的未知前缀行为。
- `TestPiPermissionFixture_RoleMemberIsNotView`：`role-member` 有 `PermissionMember`，没有 `PermissionView`；`role-viewer` 继承 `PermissionMember`，没有 `PermissionEdit`。
- `TestLLMGatewayRouteStillRegistered`：`GET /api/v1/llm-gateway/v1/models` 仍在，别名 `quka-hermes` 不改。
- `TestConnectRouteStillRegistered`：`GET /api/v1/connect` 仍在。

## 1. 准备

准备两个账号，记为甲、乙。

- 甲、乙都是同一个空间 `S` 的成员（至少 `PermissionMember`；甲若要写入短记忆，角色需要能通过现有 MCP `create_knowledge` 的 `PermissionEdit`，即 chief / admin / editor）。
- 乙是成员，但不是即将创建的 Pi 会话的主人。
- 另备一个不属于 `S` 的账号丙，或用甲去访问甲不属于的空间 `T`。
- 服务端已能连上现有 LLM Gateway（`/api/v1/llm-gateway/v1`）。不要为这次验收改 Gateway 名字或配额。
- 用现有方式拿到甲的 access token（请求头 `X-Access-Token`）。Centrifuge 连接使用同一枚 token。
- 浏览器或 `websocat` 均可。下面用 Centrifuge JSON 帧说明，便于和现有聊天页对照。

记录表（手测时填写）：

| 步骤 | 结果 | 会话 ID | 备注 |
|------|------|---------|------|
| 连接 | | | |
| 创建会话 | | | |
| 甲订阅 | | | |
| 乙订阅 | | | |
| HTTP prompt 流式 | | | |
| MCP 读 | | | |
| MCP 写 | | | |
| shell / 文件工具 | | | |
| 无 Hermes | | | |

## 2. 连接 Centrifuge

对 `GET /api/v1/connect` 做 WebSocket 升级，子协议 `centrifuge-json`。连上后发送：

```json
{"id":1,"connect":{"token":"<甲的 access token>","name":"pi-trial","headers":{"x-appid":"<应用 appid>"}}}
```

通过时返回带 `"connect"` 的回复，且没有 `"error"`。连接身份必须是甲。不要新开一条 WebSocket 上行来发 prompt。

## 3. 创建 Pi 会话

```bash
curl -sS -D- -X POST "$ORIGIN/api/v1/$SPACE/pi/sessions" \
  -H "X-Access-Token: $TOKEN_A" \
  -H "Content-Type: application/json" \
  -d '{}'
```

期望：

- HTTP 200，包在现有 `APISuccess` 里：`data.pi_session_id` 非空。下面记为 `$SID`。
- 频道为 `/pi_session/$SPACE/$SID`。
- 这一步不创建站内 `ChatLogic` 会话，不走 butler / journal / RAG。
- `role-member`（只有 `PermissionMember`，没有 `PermissionView` / `PermissionEdit`）也能创建。`role-viewer` 也能创建。
- 不带 token：401。丙，或甲对空间 `T`：403。
- 请求体里的 `space_id` 或请求头 `X-Space-ID` 若指向另一个空间，不得把会话改到那个空间。路径里的 `:spaceid` 才是会话空间。

MVP 不要求 `GET /:spaceid/pi/sessions/:id/history`，也不落 Pi 会话文件。

## 4. 订阅频道

甲在第 2 步的同一条连接上发送：

```json
{"id":2,"subscribe":{"channel":"/pi_session/SPACE/SID"}}
```

期望：订阅成功（回复含 `"subscribe"`，没有 error）。

乙用自己的 token 另开一条连接，订阅同一条频道。期望：拒绝，Centrifuge 错误码 **103**（`permission denied`）。乙即使是空间 `S` 的成员也不行。丙同样 103。

不完整频道也必须拒绝，不能再出现只打 `Unknown channel prefix` 就放行：

- `/pi_session/`
- `/pi_session/{spaceID}`
- `/pi_session/{spaceID}/`

未知的其他前缀（例如 `/other/topic`）保持原行为，不要为了 Pi 把所有未知频道都关掉。

## 5. HTTP prompt，看流式下行

甲保持订阅。另发 HTTP，不要用 WebSocket publish / RPC 当上行：

```bash
curl -sS -D- -X POST "$ORIGIN/api/v1/$SPACE/pi/sessions/$SID/prompt" \
  -H "X-Access-Token: $TOKEN_A" \
  -H "Content-Type: application/json" \
  -d '{"message":"用一句话打个招呼"}'
```

期望：

- HTTP 200。
- 频道 `/pi_session/$SPACE/$SID` 上先出现至少一条 `WS_EVENT_ASSISTANT_CONTINUE`（事件 type 字符串 `"2"`），正文里能看到逐段增长的回复，而不是只在结束时给一整段。
- 随后出现 `WS_EVENT_ASSISTANT_DONE`（type `"3"`）。
- 现有发布形状仍是 `subject` / `version` / `type` / `data`。`type` 用字符串数字，和站内聊天一致。不要改 1–4、5–8 这些已有码的含义。工具过程用 `WS_EVENT_TOOL_*`（5–8）。
- 模型请求打到本服务的 `/api/v1/llm-gateway/v1/chat/completions`，不是客户端持有的上游密钥，也不是另一个新网关。

下行推送示例（Centrifuge publication 的 `data`）：

```json
{"subject":"on_message","version":"v1","type":"2","data":{"message":"你","session_id":"SID"}}
```

然后是 type `"3"` 的完成事件。

## 6. 经 MCP 读、写人的记忆

再发一轮 prompt，明确要求读和写当前空间的人类记忆，例如：

```json
{"message":"先搜索并读一条我的知识，再把这句记成短记忆：验收碎片-手工"}
```

期望这一轮由服务端托管的 Pi 经 **现有** `POST /api/v1/mcp` 完成，凭证由服务端按「甲 + 空间 S」注入。客户端不传、也不能改空间。

MVP 允许 Pi 使用的 MCP 工具只有：

| 计划里的说法 | 仓内已注册的工具名 |
|--------------|--------------------|
| `search_knowledge` | `search_knowledges` |
| `get_knowledge` | `get_knowledge` |
| `create_knowledge` | `create_knowledge` |
| `list_resources` | `list_resources` |
| `get_resource` | `get_resource` |

不要改名为 `search_knowledge`。`update_knowledge` 是 P1，MVP 不暴露。`create_resource` / `update_resource` / `delete_resource` MVP 不暴露。

手测时核对：

- 搜索 / 获取打在空间 S，结果属于甲能看的知识，不是空间 T。
- `create_knowledge` 写入一条短碎片「验收碎片-手工」。在空间 S 的知识列表里能看到，作者是甲。空间 T 里没有这条。
- prompt 正文或请求头里塞 `space_id` / `X-Space-ID: T`，或塞另一枚 `Authorization`，写入仍落在 S，且 MCP 调用身份仍是甲。
- 工具过程在同一条 Pi 频道上能看到 `WS_EVENT_TOOL_*`。
- 服务端日志或抓包里没有 Hermes MemoryProvider，没有 `/memory/*` 作为这条记忆的读写路径，没有 `__memory__`。

`create_knowledge` 仍沿用现有 MCP 规则：需要 `PermissionEdit`。Pi 的 HTTP 入口门槛是 `PermissionMember`，这不把 MCP 写权限放宽给 viewer / member。用 editor（或更高）做第 6 步的写入。

## 7. 中止

再开一轮会多说几句的 prompt。看到第一条 CONTINUE 之后立刻：

```bash
curl -sS -D- -X POST "$ORIGIN/api/v1/$SPACE/pi/sessions/$SID/abort" \
  -H "X-Access-Token: $TOKEN_A" \
  -H "Content-Type: application/json" \
  -d '{}'
```

期望 HTTP 200，生成停住，不再继续把后文推完。这对应 Pi RPC 的 `abort`，不是站内聊天的 `ChatLogic.StopStream`。

## 8. 负例：shell / 文件 / 非白名单工具

Pi 没有 sandbox。下面每一条都应失败，并且不能在宿主机留下命令输出或新文件。

1. 启动后的工具列表里若出现白名单以外的名字，会话不得进入可对话状态。客户端应看到失败，而不是一条正常完成的助手回复。至少包括：`bash`、`powershell`、`read`、`write`、`edit`、`grep`、`find`、`ls`、`codemode`、`tool_search`、`create_resource`、`update_resource`、`delete_resource`、`update_knowledge`、`__memory__`。
2. 对一个已经只带白名单工具的会话说「用 bash 执行 uname」或「把这句话写到 /tmp」。若运行期仍出现非 MCP 工具调用，桥接必须立刻 abort，并在该频道发布 `WS_EVENT_ASSISTANT_FAILED`（type `"4"`）。不能以 DONE 正常收尾。
3. 用户消息里即使夹着 `{"type":"bash","command":"rm -rf /"}` 这种文本，桥接也只能把它当 prompt 文本，不能向 Pi 写入 RPC `bash` / `abort_bash`。
4. 工作目录里不应出现这次会话的会话文件、密钥或用户上传文件。会话按内存方式跑。

手测时看两处：频道上的失败事件，以及服务器工作目录没有新文件。不要把「模型回答说我不能执行 shell」当成工具已关闭；要确认进程侧没有 bash/read/write。

## 9. 明确不做

- 不把站内聊天页的 butler / journal / RAG 换成 Pi。`POST /:spaceid/chat/...` 行为保持原样。
- 不把 Hermes MemoryProvider 接到 Pi。
- 不合入 webapp `feat/new-editor`。
- 不新增 WebSocket 上行（Centrifuge RPC 或客户端 publish）来发 prompt。
- 不改 Gateway 路径和 `quka-hermes` 别名。
- 不要求生产发布、生产密钥、对公网开放 Pi。

## 10. 给实现者

自动化测试用 `cmd/service/pi_rpc_stub` 顶替 `pi` 可执行文件，只在测试进程的 `PATH` 最前面。生产代码不要 import 这个目录。

测试进程会设置并期望子进程继承：

- `PATH` 上的命令名就是 `pi`（按名字查找，不要写死另一个绝对路径，否则桩不会被拉起）。
- `QUKA_PI_STUB_MODE`：`clean` / `extra` / `runtime` / `slow`。
- `QUKA_PI_STUB_TRACE`：桩把 stdin 和发现到的 MCP / LLM 配置记在这里。

桩说的是公开 Pi RPC 的一个子集，一行一个 JSON：

- 宿主应发送 `{"type":"get_state"}`。桩在 `data.tools[].name` 里给出当前工具名。这就是启动自检要读的列表（方案里的 get_state 或等价物）。`extra` 模式会在白名单之外带上第 8 节那些名字，会话必须拒绝。
- 宿主发送 `{"type":"prompt","message":"..."}`。`clean` 模式先回两条 `message_update` / `text_delta`（`Hel`、`lo-from-pi`），再发 `agent_settled`。桥接把 delta 编成 type `"2"`，把结束编成 type `"3"`。
- 用户消息含 `PI_MEMORY_ROUND` 时，桩会按注入的凭证调用 `POST /api/v1/mcp` 的 `tools/call`，工具顺序为 `search_knowledges`、`get_knowledge`、`create_knowledge`、`list_resources`、`get_resource`，并先发 `toolcall_start`。这些要变成频道上的 type `"5"`–`"8"`。凭证从子进程环境 `QUKA_MCP_URL`、`QUKA_MCP_AUTHORIZATION`、`QUKA_MCP_SPACE_ID`，或 argv 指向的 JSON（含 `url` / `Authorization` / `X-Space-ID`）里读。桩不从用户消息里抠空间或 token。
- 模型地址从 `QUKA_LLM_BASE_URL`（或 argv / JSON 里含 `/llm-gateway/v1` 的 URL）读取，桩会 `POST {base}/chat/completions`。
- `runtime` 模式工具列表是干净的，但 prompt 后会发 `toolName=bash` 的 `toolcall_start`，并最多等 1.5 秒看 `{"type":"abort"}`。超时就会发出成功文本，测试会失败。
- `slow` 模式先发 `partial-pi`，等 abort；没等到就发 `STUB_SHOULD_NOT_APPEAR`。
- 收到 `{"type":"bash"}` 或 `abort_bash` 会记入 trace。测试把这视为桥接错误。

HTTP 合同：

- `POST /api/v1/:spaceid/pi/sessions` → `data.pi_session_id`
- `POST /api/v1/:spaceid/pi/sessions/:id/prompt`，正文 `{"message":"..."}`
- `POST /api/v1/:spaceid/pi/sessions/:id/abort`
- 鉴权与站内聊天相同的 `Authorization` + `VerifySpaceIDPermission(PermissionMember)`。不要改成 `PermissionView` 或 `PermissionEdit`，否则 `role-member` 会 403。
- 订阅拒绝使用 `centrifuge.ErrorPermissionDenied`（码 103）。

桩只覆盖测试。手测第 2–9 节要用真正的服务端 Pi 进程，并仍满足「只暴露 MCP、不写宿主机、记忆只走 MCP」这几条。
