# 模型智能路由（model-router）

<img src="docs/assets/logo.svg" alt="模型智能路由 Logo" width="96" height="96">

模型智能路由（`model-router`）是 OpenAI / Anthropic 兼容的**模型路由代理**——不转协议，只代理透传。

> 当前版本：`0.1.10`（会话级路由锁定、WS 事件携带会话标识、实例级会话粘性与上游缓存观测、实例连通性测试与状态即时改写、MiniMax 国内供应商预设、余额与配额查询与配额耗尽自动禁用、上游非 2xx 分类处置、全候选失败后的补漏与原样错误透传、失败请求体取证、流式无内容超时、空签名归一化、锁定实例超时豁免与无内容转交、缺 thinking 补位、响应头前总预算与 hdr/conn 诊断埋点、监控页运维取消请求）
> 需求：[docs/requirements.md](docs/requirements.md) ｜ 设计：[docs/design.md](docs/design.md) ｜ 测试：[docs/tests.md](docs/tests.md) ｜ 变更：[CHANGELOG.md](CHANGELOG.md)

> **关于文档中的标识**：本文出现的实例名（`Demo`、`Dm`）、模型名（`model-*`、`mdl-*`）与 IP 地址（`192.0.2.x`，RFC 5737 文档专用网段）均为脱敏后的中性占位值，不对应任何真实部署。原始实测记录里的真实标识已替换为中性名（模型名均不长于原值），**测量数值、耗时、token 数、结论与因果分析均未改动**。

## 能力范围（M1 ～ M4）

- 两个协议入口，互不转换：`POST /v1/chat/completions`（OpenAI）、`POST /v1/messages` 与 `POST /anthropic/v1/messages`（Anthropic，行为一致）。
- **服务访问认证**：`/v1/chat/completions` 仅 `Authorization: Bearer <auth_token>`；Anthropic 入口与两个模型列表入口接受 `x-api-key: <auth_token>` 或 `Authorization: Bearer <auth_token>`（双认证，任一匹配即通过）；失败 401（按入口协议错误体）。
- **实例化配置**：配置 `instances` 按协议分组为 `openai` / `anthropic` 两个有序数组；每个实例 = `base_url` + `api_key` + `timeout`，并声明自己的模型映射（OpenAI 用 `models` 数组，Anthropic 用 `roles` 对象）。
- **回退参数可配置**：顶层 `fallback` 对象可设置 `failure_threshold`（默认 3）、`degrade_duration`（默认 `5m`）、`first_token_timeout`（默认 `10s`，0=禁用）、`min_tokens_per_second`（默认 30，0=禁用吞吐判定）、`idle_timeout`（默认 `30s`，0=禁用流式空闲超时）。
- **供应商预设**：内置 12 个供应商（deepseek/openai/anthropic/zhipu/volcengine/moonshot/dashscope/siliconflow/groq/mistral/xai/minimax）。实例可用可选 `provider` 标记来源；`provider` 只影响「查询模型」的端点判定（通用 `models_override` 机制），不影响路由/转发。
- **实例展开路由**：
  - 精确匹配（R4a）：请求 `model` 等于某个声明的模型 → 转发该实例，**不改写**。
  - 角色匹配（R4c）：`model` 等于 `sonnet`/`opus`/`fable`/`haiku` 或以 `claude-<role>-` 开头 → 命中声明该角色的条目，改写顶层 `model` 为实例映射的模型；尾部 `[1m]` 后缀（如 `opus[1m]`）在判定前剥除，大小写不敏感。
  - 托底（R4d）：未命中精确/角色且存在 `"*"` 角色 → 命中第一个，改写顶层 `model`。
  - 回退（R5）：都未命中 → 转发展开后的首条目，不改写。
- **实例粒度回退降级（M4）**：每个协议下实例按配置顺序构成候选链；连接失败/超时自动在本次请求内回退到下一候选；连续失败 3 次转 `open`（默认 5 分钟后自动恢复），恢复完全由真实请求驱动。吞吐判定仅在「生成时长 >2s 且输出 >100 token」时进行，低于 `min_tokens_per_second` 记为失败（已发出的响应不回退、不打断）。
- **余额与配额查询（可选）**：实例可声明 `balance` 对象查询订阅额度或预付余额；判定为耗尽时实例状态变为「配额耗尽」（`exhausted`）并自动跳过，查到有额度即自动恢复（见「余额与配额查询」）。
- **实例级会话粘性（可选）**：实例可声明 `sticky: true`。网关按会话标识记住每个会话上次成功的实例，下一次请求若该实例仍可用（未锁定、非 `open`、非 `exhausted`）就把它提到候选首位；只影响首次尝试次序，不改变失败回退/补漏/熔断/锁定语义（见「会话粘性与上游缓存观测」）。
- **透传**：方法、路径、查询串、请求体（别名/角色命中时仅改顶层 `model`）与非认证请求头原样转发；响应原样回传，SSE 逐块 flush。
- **上游认证分离**：OpenAI 实例使用 `Authorization: Bearer <api_key>`，Anthropic 实例使用 `x-api-key: <api_key>`；客户端 token 永不外传。
- **请求日志**：每个请求打印 `req_model`（客户端原始模型）、`model`（实际转发模型）、`client`（客户端标识，十一级识别）、`ip`（来源 IP）与 `total`/`ttft`/`in`/`out`/`gen`（`gen` 满足吞吐门槛才显示数值，否则 `n/a`）。带会话标识的请求额外打印一行 `route session=... src=... sticky=... pin=... order=...`；成功行末尾附加上游缓存观测 `cache=read=<n> create=<n>`（无字段时 `cache=-`，只写日志，不进统计）。
- **模型列表（路径决定格式）**：`GET /v1/models` 固定返回 OpenAI 格式（含可选能力字段），`GET /anthropic/v1/models` 固定返回 Anthropic 官方 schema；不调上游。
- **Web 配置页 `/admin`**：可视化模式（回退参数输入框、OpenAI/Anthropic 双 tab、添加实例时先选供应商或自定义、实例卡片可拖动排序、测试连接、查询上游模型、勾选/手动填写）+ JSON 高级模式（含 `fallback` 与分组 `instances`；校验通过才可保存）。
- **实时请求监控（M9）**：管理页「实时监控」页面通过 WebSocket（`GET /api/ws`）接收 AI 请求的 `start`/`chunk`/`retry`/`end` 事件，以一张表格展示状态、方法/路径、请求模型→实例/上游、token、耗时、TTFT 与速率，**每行**在最右侧绘制自己的 trunk 时间轴（横轴从 0 到该请求结束，块间空隙即 TTFT/卡顿，重试切换点用竖线标注）。连接后先收到 snapshot（已结束 100 条 + 进行中 ≤200 条），因此切页/刷新不会空白；「清空」只移除已完成的行、保留进行中的请求与连接。
- **管理 API**：`GET/PUT /api/config`、`POST /api/reload`、`POST /api/config/validate`、`POST /api/probe/test`、`POST /api/probe/models`、`GET /api/providers`、`GET /api/stats`、`POST /api/stats/clear`、`POST /api/instances/lock`、`POST /api/instances/unlock`、`POST /api/instances/balance`、`POST /api/instances/test`、`GET /api/ws`（WebSocket）；HTTP Basic Auth 或会话 Cookie。
- **手动重载**：重读 `-config` 文件并原子切换，进程不重启；失败保留旧配置。
- **环境变量覆盖**：`listen`/`auth_token`/`admin_user`/`admin_password` 可用 `MODEL_ROUTER_*` 覆盖。
- 版本号单一来源，构建通过 `-ldflags` 注入；`-version` 输出构建版本。

M5 及之后（跨平台 CI/Docker）见需求文档第 6 节。

## 快速开始

1. 准备配置（示例见 [config.example.json](config.example.json)）：

   ```json
   {
     "listen": "127.0.0.1:18080",
     "auth_token": "replace-with-your-client-token",
     "admin_user": "admin",
     "admin_password": "replace-with-your-admin-password",
     "fallback": {
       "failure_threshold": 3,
       "degrade_duration": "5m",
       "first_token_timeout": "10s",
       "min_tokens_per_second": 30,
       "idle_timeout": "30s"
     },
     "instances": {
       "openai": [
         {
           "base_url": "https://api.deepseek.com",
           "api_key": "sk-...",
           "provider": "deepseek",
           "timeout": "15s",
           "models": ["deepseek-chat", "deepseek-reasoner"],
           "model_capabilities": {
             "deepseek-chat": {"max_input_tokens": 1000000, "max_tokens": 128000, "image_input": true}
           }
         }
       ],
       "anthropic": [
         {
           "base_url": "https://api.deepseek.com/anthropic",
           "api_key": "sk-...",
           "provider": "deepseek",
           "timeout": "15s",
           "roles": {
             "sonnet": "model-medium",
             "opus": "model-large",
             "fable": "model-large",
             "haiku": "model-medium",
             "*": "deepseek-chat"
           }
         }
       ]
     }
   }
   ```

2. 启动代理：

   ```bash
   go run . -config config.json
   ```

   启动日志会打印监听地址、实例数量与每个实例的协议/地址/模型映射（不打印密钥）。配置了 `admin_password` 时，浏览器访问 `http://127.0.0.1:18080/admin`（HTTP Basic Auth，用户名/密码为 `admin_user`/`admin_password`）。

3. 调用 OpenAI 入口：

   ```bash
   curl -sS -X POST http://127.0.0.1:18080/v1/chat/completions \
     -H "Content-Type: application/json" \
     -H "Authorization: Bearer <auth_token>" \
     -d '{"model":"deepseek-chat","messages":[{"role":"user","content":"ping"}]}'
   ```

4. 调用 Anthropic 入口：

   ```bash
   curl -sS -X POST http://127.0.0.1:18080/v1/messages \
     -H "Content-Type: application/json" \
     -H "x-api-key: <auth_token>" \
     -H "anthropic-version: 2023-06-01" \
     -d '{"model":"sonnet","max_tokens":64,"messages":[{"role":"user","content":"ping"}]}'
   ```

   `model=sonnet` 命中角色映射，代理会改写为实例声明的实际模型（上例 `model-medium`）；也可直接发送 `claude-sonnet-4-5` 这类官方版本 ID（`claude-<role>-` 前缀）。Anthropic 入口也接受 `Authorization: Bearer <auth_token>`（双认证，Claude Code 等 SDK 只发 Bearer 时可用）。

## 配置说明

顶层字段：

| 字段 | 必填 | 默认值 | 说明 |
|---|---|---|---|
| `listen` | 否 | `127.0.0.1:8080` | 监听地址，形如 `host:port` |
| `auth_token` | 是 | — | 客户端访问本代理的 token；OpenAI 入口走 Bearer，Anthropic 入口走 `x-api-key` 或 Bearer（双认证） |
| `admin_user` | 否 | `admin` | 管理页/管理 API 的 Basic Auth 用户名 |
| `admin_password` | 否 | 空（管理面禁用） | 管理页/管理 API 的 Basic Auth 密码 |
| `fallback` | 否 | 见下 | 回退状态机参数 |
| `instances` | 是 | — | 分组对象 `{openai:[...], anthropic:[...]}`；两组顺序各自即优先级，总数 ≥1 |

`fallback` 字段（可视化页面顶部「回退参数」区块可直接编辑；JSON 模式同样可编辑）：

| 字段 | 默认 | 校验 |
|---|---|---|
| `failure_threshold` | 3 | 整数 ≥1 |
| `degrade_duration` | `5m` | Duration 字符串 >0 |
| `first_token_timeout` | `10s` | Duration ≥0；0 = 禁用首 token 超时（留空=缺省 10s） |
| `min_tokens_per_second` | 30 | 浮点 ≥0；0 = 禁用吞吐判定（留空=缺省 30）；仅当生成时长 >2s 且输出 >100 token 时判定 |
| `idle_timeout` | `30s` | Duration ≥0；0 = 禁用流式空闲超时（留空=缺省 30s） |

`instances.openai[]` 字段：

| 字段 | 必填 | 说明 |
|---|---|---|
| `base_url` | 是 | 绝对 http(s) URL；去尾部 `/` |
| `api_key` | 是 | 上游密钥，使用 `Authorization: Bearer` |
| `provider` | 否 | 内置供应商 id（见下节）；非空必须是已知 id，否则启动失败；空=自定义 |
| `timeout` | 否 | 连接/等待响应头超时，默认 `15s` |
| `models` | 是 | 模型列表；去空去重、保留顺序；不得出现 `roles` |
| `balance` | 否 | 余额/配额查询对象（见「余额与配额查询」）；缺省表示该实例不参与余额检查。`kind`（必填，`minimax_plan` 或 `deepseek`）、`url`（可选，覆盖默认端点）、`interval`（可选，默认 `5m`，`0` = 关闭周期轮询只保留手动刷新）；未知 `kind` 或未知子字段启动报错 |
| `sticky` | 否 | 会话粘连开关，默认 `false`。为 `true` 时，同一会话上次成功的实例会在下一次请求中被提到候选首位（仅影响首次尝试次序，见「会话粘性与上游缓存观测」） |

`instances.anthropic[]` 字段：

| 字段 | 必填 | 说明 |
|---|---|---|
| `base_url` | 是 | 绝对 http(s) URL；去尾部 `/` |
| `api_key` | 是 | 上游密钥，使用 `x-api-key` |
| `provider` | 否 | 同上 |
| `timeout` | 否 | 同上 |
| `roles` | 是 | 角色→实际模型映射，键 ∈ `sonnet`/`opus`/`fable`/`haiku`/`*`，值非空；不得出现 `models` |
| `balance` | 否 | 同上 |
| `sticky` | 否 | 会话粘连开关，同上 |

实例内不再有 `protocol` 字段（由所在分组决定）；出现即解析失败。旧 `instances` 数组形态会报错并提示迁移为分组结构；旧字段 `backends` / `matches` 等同样已废弃。

### 余额与配额查询

实例可声明 `balance` 对象来查询订阅额度或预付余额，并据此自动禁用 / 恢复节点。`kind` 必须**显式声明**，不按 provider 自动推断——按量计费的 Key 不适用订阅额度接口。

| kind | 默认端点 | 余额列展示 | 耗尽判定 |
|---|---|---|---|
| `minimax_plan` | `https://api.minimax.cn/v1/api/openplatform/coding_plan/remains` | `5h 90% · 7d 97%` | 5 小时窗口或 7 天窗口的剩余百分比任一 ≤ 0 |
| `deepseek` | `https://api.deepseek.com/user/balance` | `51.01 CNY` | `is_available` 为假，或 `total_balance` ≤ 0 |

两种 kind 的完整示例（`url` 可选，缺省即上表端点；`interval` 缺省 `5m`，`0` = 关闭周期轮询、只保留手动刷新）：

```json
{
  "instances": {
    "openai": [
      {
        "name": "MiniMax-MPlan",
        "base_url": "https://api.minimax.cn/v1",
        "api_key": "replace-with-your-minimax-subscription-key",
        "provider": "minimax",
        "timeout": "15s",
        "models": ["model-beta"],
        "balance": {
          "kind": "minimax_plan",
          "interval": "5m"
        }
      },
      {
        "name": "DeepSeek",
        "base_url": "https://api.deepseek.com",
        "api_key": "sk-...",
        "provider": "deepseek",
        "timeout": "15s",
        "models": ["deepseek-chat"],
        "balance": {
          "kind": "deepseek",
          "url": "https://api.deepseek.com/user/balance",
          "interval": "5m"
        }
      }
    ]
  }
}
```

- 认证统一 `Authorization: Bearer <实例 api_key>`，查询超时固定 10s；查询失败（网络错误 / 非 2xx / 非法 JSON）**不改变**实例状态，只记录原因并保留上一次成功的余额值。
- 判定为耗尽后实例状态变为「配额耗尽」（`exhausted`），路由自动跳过该实例（也不参与熔断「全 open 逐个重试」的兜底）；全部候选都耗尽时客户端收到 502 `all instance quotas exhausted`。查到有额度即自动恢复为「正常」（`closed`），不影响熔断状态。
- 服务启动后立即查一次，之后按 `interval` 周期轮询；也可随时 `POST /api/instances/balance`（`{"protocol":"openai","name":"<实例名>"}`，`name` 可省略表示该协议下全部实例）手动刷新。
- 管理页实例表的「状态」列之前有「余额」列，显示 `5h 90% · 7d 97%` 或 `51.01 CNY`；点击余额单元格即可刷新余额并就地更新状态文本。
- 余额不写入 `stats.json`，重启后由启动首查重建。

### 实例连通性测试

- 管理页实例表在「状态」之后、「锁定」之前有「测试」列（闪电按钮）；点击后立即跳到实时监控页，向该实例直连发一个最小流式请求：`max_tokens` 32，单条 user 消息带约 10K token（40,000+ 字符）的固定填充上下文和 `reply with OK` 指令，用于复现大请求体慢路径。填充为常量拼接、不含随机数，同一实例连续两次测试的请求体逐字节相同。
- 这条测试记录的方法列就是 `POST`，客户端列显示 `TEST` 徽标，路径列是与真实请求完全一致的入站路径（Anthropic 恒 `/anthropic/v1/messages`、OpenAI 恒 `/v1/chat/completions`），与实例 `base_url` 无关。
- 测试不经过候选链：不改写模型、不降级、不补漏、不重试；整体超时取该实例 `timeout`（默认 15s，覆盖建连到读完流），锁定实例也不豁免。成功要求 2xx 且流正常结束（`message_stop` / `[DONE]`，或干净 EOF 且至少一个事件）。
- 结论直接写回熔断：锁定实例只测不改；未锁定且成功 → 立即恢复正常并清除 `exhausted`；未锁定且失败 → 立即 `open`（`reason=test_failed`，单实例协议沿用「永不 open」）。
- 测试**计入** `/api/stats`：`requests.total` 加一，按结果计入 `success` 或 `failed`，失败写入 `recentErrors`，实例行的 `requests`/`success`/`failed`、入/出 token、平均 TTFT 与平均 t/s 一并更新（上游返回 usage 时 token 会如实累计）。也可直接调用 `POST /api/instances/test`（`{"protocol":"openai","name":"<实例名>"}`）。

### 会话粘性与上游缓存观测

上游 prompt cache 由各服务商独立维护：同一会话一旦在多个上游之间漂移，缓存会全部 miss（实测同上游第二轮 `input 181 / cache_read 8448`，跨上游 `input 9453 / cache_read 128`）。因此网关提供**弱粘性**：只改同优先级候选的首次尝试次序，不引入负载均衡，也不改变任何失败回退语义。

- 会话标识两级来源：① 请求头 `x-deepseek-harness-session-id`（dsh 每次调用都发）；② 请求体 `metadata.user_id` 内嵌 JSON 的 `session_id`（Claude Code 使用）。两者都没有时请求不参与粘性。日志只打印标识的 8 位哈希与来源：`src=header|metadata`。
- 实例属性 `sticky: true` 才参与粘性，缺省 `false`；可视化配置页有「会话粘连（sticky）」勾选框，保存时原样保留。
- 网关在进程内存中记住每个会话（按协议隔离）上次**成功**的实例：TTL 30 分钟、上限 2048 条，超出按最久未更新淘汰；只在成功时写入，失败候选不改记忆。重启或热重载后记忆清零。
- 选路口径：记忆中的实例 `sticky=true` 且当前未被锁定、非 `open`、非 `exhausted`、且在本次候选链中 → 提到首轮候选首位，其余候选保持原相对顺序；任一条件不满足 → **完全按原链序**。
  - 锁定优先于粘性：存在锁定实例时锁定实例恒排第一。
  - 不切回：会话从 A 漂到 B 并成功后，即使 A 恢复也继续优先 B（缓存连续性优先于配置顺序）。
  - 跨到 `sticky=false` 的实例后不据此提升：免费/优先实例恢复后自动回归配置顺序。
  - 粘性只影响首次尝试次序；失败换下一个、§24.21 补漏、熔断计数、锁定转交、非 2xx 分类与超时判定全部不变。
- **会话级路由锁定（§24.35）**：请求头 `x-model-router-pin: <实例名>` 把当前请求钉在指定实例上；实例名为空/纯空白/不存在返回 400 `invalid pinned instance`，实例熔断或配额耗尽返回 503 `pinned instance unavailable: <实例名> (<原因>)`，不切换、不补漏、不等待恢复。全局实例锁定优先于该头。pin 请求照常更新粘性记忆与熔断计数；`x-model-router-pin` 与 `x-deepseek-harness-session-id` 均不会转发上游。
- 每个带会话标识的请求打印一行：`route session=<8位hex> src=<header|metadata> sticky=<hit:实例名|miss|off> pin=<none|实例名> order=<实例1,实例2,...>`。`order` 是本次首轮实际尝试顺序（不含补漏轮）。
- 成功日志行追加缓存观测：`cache=read=<n> create=<n>`。Anthropic 取 `cache_read_input_tokens` / `cache_creation_input_tokens`（`message_start.message.usage` 或 `message_delta.usage`）；OpenAI 兼容取 `prompt_cache_hit_tokens` / `prompt_cache_miss_tokens`（hit→read、miss→create）。缺字段打 `cache=-`，只出现一项时另一项打 `0`。这些数字**只写日志**，不进 `/api/stats`、不进 WS 事件、不改变入/出 token 口径。

```json
{
  "instances": {
    "anthropic": [
      {
        "name": "MiniMax",
        "base_url": "https://api.minimax.cn/anthropic",
        "api_key": "sk-...",
        "sticky": true,
        "roles": { "sonnet": "model-beta-1" }
      },
      {
        "name": "DeepSeek",
        "base_url": "https://api.deepseek.com/anthropic",
        "api_key": "sk-...",
        "roles": { "sonnet": "deepseek-chat" }
      }
    ]
  }
}
```

已知限制：记忆不落盘、不跨副本共享；上下文压缩后的第一次请求本身不会命中缓存；真的漂到另一个上游时那一次请求的缓存仍然会丢。

### 供应商预设

`GET /api/providers` 返回内置 12 个供应商（纯数据，可后续增改）：

| id | name | OpenAI base_url | Anthropic base_url |
|---|---|---|---|
| deepseek | DeepSeek | https://api.deepseek.com | https://api.deepseek.com/anthropic |
| openai | OpenAI | https://api.openai.com/v1 | — |
| anthropic | Anthropic | — | https://api.anthropic.com |
| zhipu | 智谱 GLM | https://open.bigmodel.cn/api/paas/v4 | https://open.bigmodel.cn/api/anthropic |
| volcengine | 火山方舟(豆包) | https://ark.cn-beijing.volces.com/api/v3 | https://ark.cn-beijing.volces.com/api/anthropic |
| moonshot | 月之暗面 Kimi | https://api.moonshot.cn/v1 | https://api.moonshot.cn/anthropic |
| dashscope | 通义千问 | https://dashscope.aliyuncs.com/compatible-mode/v1 | — |
| siliconflow | 硅基流动 | https://api.siliconflow.cn/v1 | — |
| groq | Groq | https://api.groq.com/openai/v1 | — |
| mistral | Mistral | https://api.mistral.ai/v1 | — |
| xai | xAI Grok | https://api.x.ai/v1 | — |
| minimax | MiniMax | https://api.minimax.cn/v1 | https://api.minimax.cn/anthropic |

其中 DeepSeek 声明了通用 `models_override`：`anthropic → {base_url: https://api.deepseek.com, auth: bearer}`。这样 DeepSeek 的 Anthropic 实例（其入口未实现 `/v1/models`）在「查询模型」时改从 OpenAI 入口拉取；其他供应商以后若遇到同类问题，只需在预设数据中补一条 override，无需改逻辑。MiniMax 两个协议都能直接列出模型（实测 `api.minimax.cn/anthropic/v1/models` 与 `api.minimax.cn/v1/models` 均返回 200），因此没有 `models_override`。

## 路由规则

运行时按 `instances` 分组展开：`instances.openai` 的每个实例按 `models` 展开，`instances.anthropic` 的每个实例按 `roles` 键值展开（组内顺序即候选优先级，角色展开顺序固定为 sonnet、opus、fable、haiku、`*`）。

| 场景 | 行为 |
|---|---|
| `/v1/chat/completions` | 只使用 openai 实例展开的条目 |
| `/v1/messages`、`/anthropic/v1/messages` | 只使用 anthropic 实例展开的条目（同一 handler；后者仅本地多 `/anthropic` 前缀） |
| 该协议没有实例 | 502（按入口协议错误体） |
| 请求 `model` 精确命中条目的模型（R4a） | 转发该条目，**不改写** |
| 请求 `model` 命中具体角色（R4c） | 转发并改写顶层 `model` 为该条目实际模型 |
| 未命中精确/角色且有 `*`（R4d） | 转发第一个 `*` 条目并改写 |
| 无 model / 非字符串 / null / 非法 JSON / 未命中（R5） | 转发首条目，**不改写** |
| 请求体超过 10 MiB | 413，不转发 |

判定顺序：对展开后的条目逐条检查 R4a → R4c；全部未命中后再扫描 `*`（R4d）；仍无则 R5。显式模型优先于角色，具体角色优先于托底。

## 回退降级（实例粒度，M4）

- 先按路由规则确定**基础实例**，再从基础实例开始按该协议实例顺序构建**候选链**（每个候选给出上游模型与是否需要改写）：
  - OpenAI：实例含请求 `model` → 原样；不含 → 改用该实例 `models[0]` 并改写。
  - Anthropic：实例含角色 R → 用 `roles[R]` 并改写；不含但有 `*` → 用 `roles["*"]` 并改写；两者皆无 → 跳过。
  - R5（无 model/非字符串/null/非法 JSON/未命中）：以首个实例为基础，候选链覆盖该协议实例；Anthropic 只取声明 `*` 的实例；**正文不改写**。
- 每个实例维护显式熔断状态（`closed` / `open` / `exhausted`）与回退截止时间（参数来自顶层 `fallback`，默认 3 次 / 5 分钟 / 30 token/s）：
  1. 跳过处于 `open` 的实例；配额耗尽（`exhausted`）的实例同样跳过，且不参与第 5 条的全 open 兜底；
  2. 连接失败 / 超时（实例 `timeout`，默认 15s），或上游返回非 2xx（响应头尚未提交时）→ 本次请求立即尝试下一候选（临时回退）；非 2xx 的错误体前 512 字节进入日志与 `recentErrors[].upstreamBody`；
  3. 连续失败 ≥ `failure_threshold` 次 → 转 `open` 并记录降级开始时间；已 `open` 的实例再次失败 → 回退截止时间重置为「当前时间 + `degrade_duration`」，不做指数退避；
  4. 每次请求按候选链顺序选择**第一个 `closed` 实例**；回退截止时间到期后实例自动回到 `closed`（空闲时也按时间恢复，无需任何额外动作）；
  5. 候选链上全部实例都 `open` → 新请求从**链上第一个**实例开始，按链序逐个向后重试，第一个成功即返回；成功的实例恢复 `closed`，后续请求继续由它承接；
  6. 首轮全部失败 → 先补试链上因 `open` 被跳过的候选（重试原因 `fallback_retry`），仍未成功则用**客户端原始模型名**、原样请求体对尚未尝试过的实例按配置顺序再跑一遍；每个实例在一次请求中最多真实调用一次；
  7. 两段保底仍全部失败 → 若拿到过真实非 2xx 上游响应，客户端收到**该状态码与原始响应体**；只有全部候选都停在连接失败/超时才返回 502 `upstream request failed`。
- 实例回退状态按协议维护、只存内存；统计页实例行按「openai → anthropic、组内配置优先级」排序。
- 锁定 / 解锁（`POST /api/instances/lock`、`POST /api/instances/unlock`）：锁定后熔断策略暂停，该协议全部请求发往被锁定实例；锁定状态不落盘，重启或 reload 后恢复。
- 回退状态与锁定仅在进程内存；重启或 reload（重建 handler）后清零。
- 吞吐（M4.4 修订）：耗时按「首数据块→末数据块」的**纯生成时长**计算（建连/TTFT 不计入）。仅当「生成时长 >2s」且「输出 >100 token」且「能拿到 usage」时才计算 token/s，低于 `min_tokens_per_second` 记为失败（仅影响后续请求，已发出的响应不回退、不打断）。不满足样本门槛 → 跳过并视为健康。`min_tokens_per_second=0` 禁用该判定。
- 空闲超时（M4.1）：流式响应 committed 后，连续 `idle_timeout`（默认 30s）无新数据块 → 终止上游读取并记实例失败：
  - Anthropic：先补 `content_block_stop`（若在块内），再补 `message_delta`（`stop_reason=pause_turn`）与 `message_stop`，客户端 SDK 可自动续接。
  - OpenAI：直接中断客户端连接（流截断，不补 `[DONE]`）。
  - 首字节等待仍由实例 `timeout` 控制；`idle_timeout=0` 禁用空闲判定。

## 模型列表

**路径决定格式，与认证头无关**（§22.3）：

```bash
# OpenAI 格式（Bearer 或 x-api-key 均可）
curl -sS http://127.0.0.1:18080/v1/models -H "Authorization: Bearer <auth_token>"
curl -sS http://127.0.0.1:18080/v1/models -H "x-api-key: <auth_token>"

# Anthropic 官方格式（x-api-key 或 Bearer 均可）
curl -sS http://127.0.0.1:18080/anthropic/v1/models -H "x-api-key: <auth_token>"
curl -sS http://127.0.0.1:18080/anthropic/v1/models -H "Authorization: Bearer <auth_token>"
```

### OpenAI 入口 `/v1/models`

- 收集 openai 实例的 `models` 值，按实例顺序、出现顺序去重；同名模型只出现一次。
- 基础四字段：`id`、`object:"model"`、`created`、`owned_by:"model-router"`。
- 配置了 `model_capabilities` 的模型追加（同时输出两套别名，值相同）：

| 字段 | 来源 | 未声明时 |
|---|---|---|
| `context_window` / `max_input_tokens` | `max_input_tokens` | 省略 |
| `max_output_tokens` / `max_tokens` | `max_tokens` | 省略 |
| `input_modalities` | `image_input`/`pdf_input` | 省略（至少一个 `true` 才输出） |

- 能力取**第一个声明该模型的实例**；该实例未声明能力时继续向后找。全部未声明 → 只输出基础四字段。
- `input_modalities` 恒含 `"text"`；`image_input=true` 追加 `"image"`，`pdf_input=true` 追加 `"pdf"`。例：`image_input=true,pdf_input=false` → `["text","image"]`；两者都 false 或未声明 → 省略。
- 查询参数一律忽略。

### Anthropic 入口 `/anthropic/v1/models`

- 按官方 schema 返回 `data`/`first_id`/`last_id`/`has_more`；模型 id 为官方名（`claude-sonnet-5` / `claude-opus-5` / `claude-fable-5` / `claude-haiku-4-5`，可用 `role_names` 覆盖），含 `type`/`display_name`/`created_at`/`line`/`lifecycle`/`max_input_tokens`/`max_tokens`/`capabilities`/`deprecated_at`/`retires_at`。
- 查询参数：`limit`（1–1000）、`before_id`/`after_id`、`lifecycle`（`active`/`deprecated`/`retired`）；非法参数 400（Anthropic 格式）。

两入口均仅 GET；其他方法 405 + `Allow: GET`，错误体按路径协议。

## 管理页与管理 API

设置非空 `admin_password` 后启用；否则 `/admin*`、`/api/*` 一律 404。管理面优先使用登录后下发的 `mr_session` 会话 Cookie；旧版 `Authorization: Basic` 与 `/api/ws` 的 `?user=&password=` 仍保留给脚本/自动化。未登录访问管理页会 302 到 `/admin/login`，API 未授权返回 401。

管理页是四个独立路由页面（刷新后停留在当前页）：

- **统计首页 `/admin/`**：运行与连接、请求统计、实例统计、近期错误四块指标；实例表按协议与优先级排序，「状态」列之前有「余额」列（点击可刷新），「状态」与「锁定」之间有「测试」列（闪电按钮，点击后跳到实时监控页观察客户端列带 `TEST` 徽标的诊断请求），`open` 显示降级开始时间，`exhausted` 显示「配额耗尽」，`locked` 显示「已锁定」，其余显示「正常」，每行带锁定/解锁按钮。数据来自 `GET /api/stats` 与全局 WS，缩写数值悬停显示精确值。
- **实时监控 `/admin/monitor`**：登录后自动建立全局 WebSocket，无需单独的认证栏或连接/断开按钮。快照包含最近 100 条已结束请求与最多 200 条进行中请求（带逐块明细），因此切页/刷新不空白；进行中的行会继续接收 chunk/end 事件。主体是**一张表格**：`#`、状态、方法/路径、客户端、请求模型/实例·上游、入、出、块、耗时、TTFT、t/s、时间轴；实例连通性测试的记录在客户端列显示 `TEST` 徽标（方法列只有 `POST`，路径为与真实请求一致的入站路径），并按普通请求计入统计。每行独立时间轴，等待首包（琥珀）/ trunk（蓝）/ 含内容块（绿）三色、重试虚线、进行中当前游标，所有行共享按最长耗时动态更新的量程，刻度与图例在表头。「清空」只移除已完成行并同时清空后端最近 100 条环形缓冲，列表最多保留最近 500 条已完成请求。无 WS 客户端时仍累计统计并维护快照，只是不广播逐 trunk 事件；现有日志格式不变。
- **可视化配置 `/admin/config`**：OpenAI / Anthropic 双 tab；「添加实例」先弹出供应商选择框（内置供应商 + 自定义），选内置会按当前协议自动填 `base_url` 并记录 `provider`，自定义则手动填写；每张实例卡片可「测试连接」「查询模型」（带上 `provider`，自动走 models_override）、勾选/手填模型；保存 → `PUT /api/config`。页面底部的统计持久化说明见「统计持久化与卷」。
- **JSON 高级 `/admin/json`**：编辑完整配置；「校验」→ `POST /api/config/validate`，通过后才启用「保存」；编辑框随视口高度自适应。

| 路径 | 方法 | 行为 |
|---|---|---|
| `/admin` | GET | 302 → `/admin/` |
| `/admin/`、`/admin/monitor`、`/admin/config`、`/admin/json` | GET | 四个独立页面（统计首页 / 实时监控 / 可视化配置 / JSON 高级，原生 HTML+JS，无外部 CDN）；未登录 302 到 `/admin/login` |
| `/admin/login` | GET | 独立登录页 |
| `/api/login`、`/api/logout` | POST | Cookie 会话登录/登出（`mr_session`；记住我 30 天，否则会话 cookie + 服务端 12 小时） |
| `/favicon.ico`、`/logo.svg` | GET | 匿名可访问的品牌资源（多尺寸图标 `image/x-icon`、矢量 Logo `image/svg+xml`，均为 `Cache-Control: public, max-age=86400`）；登录页与四个管理页左上角都用 `/logo.svg` |
| `/api/config` | GET | 返回当前**生效**配置（含真实 key） |
| `/api/config` | PUT | 校验后原子写回 `-config` 文件，**不生效** |
| `/api/config/validate` | POST | 对请求体做全量校验（dry-run），返回 `{ok}`；不写回 |
| `/api/reload` | POST | 重读文件并原子切换生效；失败保持旧配置 |
| `/api/probe/test` | POST | 按协议探测上游：openai `GET {base_url}/v1/models`；anthropic `POST {base_url}/v1/messages` 最小请求。返回 `{ok, latency_ms, message}`（2xx 或认证通过的 4xx 视为可达；401/403/404 视为失败） |
| `/api/probe/models` | POST | `GET {base_url}/v1/models`（openai Bearer / anthropic x-api-key + version）；`provider` 命中 models_override 时改用 override 的 base_url/auth。返回 `{models:[...]}`；上游未实现该端点（404）时返回友好错误，引导手动输入 |
| `/api/providers` | GET | 返回内置供应商清单（id/name/base_urls/models_override） |
| `/api/stats` | GET | 返回统计快照（与 WS `stats` 帧的 `data` 同构，含累计值、分位数、实例与近期错误）；`instances[]` 每项含 `protocol`、`priority`、`state`（`closed`/`open`/`exhausted`/`locked`/`-`）、`locked`、`degradedSince`（毫秒时间戳，0 表示未降级）、`reason`、`current`（恒为 false，兼容保留），并保留兼容字段 `degraded`；声明了 `balance` 的实例另带 `balance` 字段（余额/配额快照） |
| `/api/instances/lock` | POST | `{"protocol":"openai","name":"DeepSeek"}`：锁定该实例；该协议其余实例显示为 `-`，熔断计数暂停，全部请求发往被锁定实例；重复锁定幂等返回 200 |
| `/api/instances/unlock` | POST | `{"protocol":"openai"}`：解除锁定，该协议全部实例状态清零、重新计数，之后按候选链第一个 `closed` 实例选路 |
| `/api/instances/balance` | POST | `{"protocol":"openai","name":"DeepSeek"}`：同步查询余额/配额并返回 `{"instances":[{name,protocol,kind,state,balance}]}`；`name` 可省略（该协议下全部声明了 balance 的实例）；协议非法 400，实例不存在或未声明 balance 404 |
| `/api/instances/test` | POST | `{"protocol":"openai","name":"DeepSeek"}`：直连该实例发带约 10K 上下文的流式探测并同步写回熔断，返回 `{name,protocol,ok,status,durationMs,state,balance?,error}`；测试不经过候选链，超时取实例 `timeout`（锁定实例也不豁免）；计入 `/api/stats` 并按结果计成功/失败；协议非法 400，实例不存在 404 |
| `/api/stats/clear` | POST | 清零累计统计与近期错误并立即落盘；不影响 100 条请求快照 |
| `/api/monitor/clear` | POST | 清空后端最近 100 条请求快照；不影响累计统计 |
| `/api/ws` | GET（WebSocket） | 快照 + 统计 + 实时监控事件流（`start`/`chunk`/`retry`/`end`）；认证同管理面，另接受 `?user=&password=` 回退。旧 `/api/monitor` 已删除（404） |

probe 请求体：`{protocol, base_url, api_key, provider?, timeout?}`。`provider` 仅 `probe/models` 使用（通用 override）；`probe/test` 按协议选择端点（openai `GET /v1/models`；anthropic `POST /v1/messages` 最小请求），忽略 `provider`。probe 不修改配置、不缓存。

保存与重载分离：先「保存」写文件，再「重载」生效。重载不会改变监听地址（`listen` 变更需重启进程）。环境变量只影响生效值；若在页面上保存，会把当前生效值写回文件。

## 环境变量覆盖

| 字段 | 环境变量 |
|---|---|
| `listen` | `MODEL_ROUTER_LISTEN` |
| `auth_token` | `MODEL_ROUTER_AUTH_TOKEN` |
| `admin_user` | `MODEL_ROUTER_ADMIN_USER` |
| `admin_password` | `MODEL_ROUTER_ADMIN_PASSWORD` |

非空才覆盖；覆盖发生在默认值与校验之前；`instances` 不支持环境变量。

## 错误体

OpenAI 入口：`{"error":{"message":"...","type":"...","code":"..."}}`。
Anthropic 入口：`{"type":"error","error":{"type":"...","message":"..."}}`。

| 场景 | HTTP | OpenAI | Anthropic |
|---|---|---|---|
| 缺 / 错客户端 token | 401 | `invalid_request_error` + `missing_api_key` / `invalid_api_key` | `authentication_error` |
| 未知路径 | 404 | `invalid_request_error` + `not_found` | — |
| 模型列表入口非 GET | 405 | `invalid_request_error` + `method_not_allowed` | `invalid_request_error` |
| 该协议无实例 | 502 | `server_error` + `upstream_error` | `api_error` |
| 上游连接失败 / 超时 | 502 | `server_error` + `upstream_error` | `api_error` |
| 请求体超限 | 413 | `invalid_request_error` + `request_too_large` | `request_too_large` |

## 构建

当前平台一键构建（产物输出到 `dist/`）：

```bash
bash build.sh
./dist/model-router-0.1.1-windows-amd64.exe -version
# 输出：0.1.1
```

本地全平台构建（windows/linux/darwin × amd64/arm64，共 6 个产物）：

```bash
bash build-all.sh
# 输出汇总：dist/model-router-0.1.1-<os>-<arch>[.exe]
```

- 纯 Go，`CGO_ENABLED=0`。版本号唯一来源 `internal/version/version.txt`，构建脚本通过 `-ldflags -X` 注入。
- 产物命名 `model-router-<version>-<os>-<arch>[.exe]`；`build.sh` 可用 `GOOS`/`GOARCH` 覆盖平台。
- GitHub Actions（`.github/workflows/build.yml`）在 push / PR / tag `v*` 上运行 6 组合构建并上传产物；tag 时创建 GitHub Release，并在 ubuntu runner 上用 buildx 构建 `linux/amd64,linux/arm64` 镜像推送 `wuzm219/model-router:<version>` 与 `:latest`。

## Docker 部署

多阶段构建：`golang:1.27-alpine` 编译静态二进制，运行阶段使用 `gcr.io/distroless/static-debian12:nonroot`（非 root，无 shell）。

```bash
# 本地构建并运行（需要挂载配置文件）
docker build -t wuzm219/model-router:0.1.1 .
docker run -d --name model-router -p 18080:18080 \
  -e MODEL_ROUTER_LISTEN=0.0.0.0:18080 \
  -v "$PWD/.docker:/home/nonroot/config:rw" \
  wuzm219/model-router:0.1.1

curl -sS http://127.0.0.1:18080/v1/models -H "Authorization: Bearer <auth_token>"
```

或使用 docker compose：

```bash
docker compose up -d --build
docker compose logs -f model-router
```

- 镜像内入口固定为 `/model-router -config /home/nonroot/config/config.json`，配置文件由挂载目录 `./.docker` 提供（主机 `.docker/config.json`）；配置含真实密钥，请勿提交。
- 容器默认 `MODEL_ROUTER_LISTEN=0.0.0.0:18080`；也可用 `MODEL_ROUTER_AUTH_TOKEN` 等环境变量覆盖顶层配置（§8.9）。
- 镜像仓库名：`wuzm219/model-router`（Docker Hub）。CI tag 构建推 `wuzm219/model-router:<version>` 与 `:latest`。
- 多架构构建：`docker buildx build --platform linux/amd64,linux/arm64 -t wuzm219/model-router:<version> .`（Dockerfile 使用 `TARGETARCH`/`TARGETOS` build args）。
- 镜像不包含健康检查；生产环境请置于 TLS 反向代理之后。

### 统计持久化与卷

- `stats.json` 与 `config.json` 同目录（`filepath.Dir(configPath)`），只保存累计统计与最近 20 条错误，不保存 100 条请求快照、分位数窗口、QPS 与运行时长。写入为同目录临时文件 + `rename` 原子替换，距上次落盘 ≥5 秒且有变化才写；`SIGINT`/`SIGTERM` 退出时补写一次。文件损坏或 schema 未知时会改名为 `stats.json.bad` 并零值启动，不会阻止服务启动。
- 镜像声明 `VOLUME ["/home/nonroot/config"]`：不使用显式挂载时，配置与统计保存在匿名卷里；`docker rm` 会连同匿名卷删除，需要跨容器重建保留时请用 bind mount 或具名卷。
- `docker-compose.yml` 继续挂载 `./.docker`，配置与统计一起持久化；`docker-compose.named.yml` 使用具名卷 `model-router-config`，首次启动会从镜像复制占位 `config.json`。
- distroless 以 uid/gid 65532（`nonroot`）运行。Linux 宿主使用 bind mount 时，若 `./.docker` 由 root 创建，容器无法写 `stats.json`。正确做法是把目录所有者改为容器用户：`sudo chown -R 65532:65532 ./.docker`（或在部署系统里声明 `fsGroup`/对应属主）；不要使用 `chmod 777`。Docker Desktop（Windows/macOS）的 bind mount 通常已可写。
- 具名卷首次创建会继承镜像内 `/home/nonroot/config` 的 65532 权限；已有配置可用 `docker cp ./config.json <container>:/home/nonroot/config/config.json` 放入卷中（distroless 无 shell）。

## 目录结构

```
.
├── main.go                    # 入口：参数解析、启动/优雅停止
├── internal/
│   ├── config/                # 配置解析/校验/原子保存、instances、环境变量覆盖
│   ├── providers/             # 内置供应商预设（纯数据）与 models_override 解析
│   ├── proxy/                 # 双协议入口、认证、实例路由、/v1/models、管理 API、原子重载
│   ├── version/               # 版本号唯一来源 + ldflags 注入
│   └── web/                   # 内嵌管理页（go:embed，无外部 CDN）
├── config.example.json        # instances 配置样例
├── build.sh                   # 当前平台一键构建（dist/）
├── build-all.sh               # 本地全平台构建（6 个 dist/ 产物）
├── Dockerfile                 # multi-stage、distroless nonroot 镜像
├── docker-compose.yml         # 部署示例（端口/配置挂载/环境变量）
├── .dockerignore
├── .github/workflows/build.yml # CI：6 组合构建 + tag release + 多架构镜像
├── README.md
├── CHANGELOG.md
└── docs/
    ├── requirements.md        # 需求规格（产品经理维护）
    ├── design.md              # 设计与决策（Claude Code 维护）
    └── tests.md               # 测试用例（Claude Code 维护）
```

## 版本规则

- 开发版本从 `0.0.1` 起递增 patch 位；构建版本带 `-rc` 后缀（未封版）。
- 封版后正式版本去掉 `-rc`；正式发布才定为 `1.0.0`。
- 版本升级由用户决定，详见 [AGENTS.local.md](AGENTS.local.md)。
