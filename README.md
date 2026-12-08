# Qoder-2API-Go

> Qoder2API 的 Go 语言实现（v2）—— 将 Qoder AI 服务桥接为高可用的 OpenAI 兼容 API。

基于 [fengyinxia/qoder2api](https://github.com/fengyinxia/qoder2api) 协议思路构建，v2 架构全面重构为**双区动态模型目录、正交三维号池、统一错误分类换号重试、可配置思考等级守卫**与 **SQLite WAL + `config.json` 持久化**，支持单二进制纯 Go（`CGO_ENABLED=0`）跨平台零外部运行依赖部署。

## 核心特性

- **OpenAI API 兼容**：支持 `POST /v1/chat/completions`、`GET /v1/models`、`GET /v1/credits`（默认开启，可热关闭，需 Bearer API Key 鉴权）与 `GET /health`；支持流式 SSE（`stream_options.include_usage: true`）、多模态图片输入（请求体上限 **48 MiB**）及 Tool Calls。
- **单实例双区共存与严格路由**：同时管理国内版（`cn`，`qoder.com.cn`）与国际版（`global`，`qoder.sh`）账号。唯一区域前缀为 **`gl/`**：无前缀固定走国区，`gl/` 前缀固定走国际区，**绝不暗中跨区回退**。
- **小写规范模型 ID 与不区分大小写匹配**：`/v1/models`、响应 `model`、日志、统计、粘性与冷却键一律使用小写规范 ID（如 `qwen4-max`、`gl/xxx`），请求侧不区分大小写匹配。
- **零静态表动态双区目录**：移除所有硬编码静态模型表，按区域独立缓存上游 `model/list`；后台每 **10 分钟**自动刷新，`GET /v1/models` 与模型未命中触发 **60 秒防抖** + `singleflight` 并发合并；拉取采用独立后台 `context`（不受单请求取消打断），失败保留上次有效缓存，且**不计入账号请求数**。
- **正交三维号池状态机**：每个账号由 `ManualDisabled`（手动禁用，探测永不自动复活）、`AutoDisabled`（`quota` / `credential` 自动禁用）与 `(account_id, model)` 模型级冷却共同判定可用性。
- **三种调度策略 + 并发溢出优先**：
  - `reset_first`（默认，临近重置优先：仅将 `UserRemaining > 0 && NextResetAtMs > now` 的账号按最早 CST 重置日入桶，避免只剩加油包的账号被误判为临期）、`balanced`（均衡分摊）、`credits_first`（高余额优先）。
  - **分层会话粘性**：按请求头（`x-session-affinity` / `session_id` / `x-client-request-id` / `x-session-id` / `x-opencode-session`）→ 请求体（`prompt_cache_key` / `metadata.conversation_id` / `conversation_id`）→ 首条 `user` 文本与 API Key 派生哈希提取（**不含 `system`/`developer`/`tools`**），按 `(sessionKey, model)` 保持滑动 TTL 粘性（默认 180 分钟）。
  - **并发溢出优先**：粘性命中的账号满载且同区存在空闲号时，临时溢出至空闲号且**不覆盖原绑定**；同区全满时再排队。
- **统一错误分类与无感换号重试**：
  - `401/403`（单次强刷仍失败）→ 账号级 `AutoDisabled="credential"` 并换号；
  - 额度耗尽 → 首次记 60s 短冷却，连续 2 次置 `AutoDisabled="quota"` 并换号；
  - `10605` 并发拒载 / `429` 限流 → `(account, model)` 模型级短冷却并换号；
  - `5xx` / 网络超时 / `400` 校验错误 → 不罚号（流中断若可识别仍计入冷却防再粘坏号）；
  - 目标区域全池无可用号 → 返回 **`503 service_unavailable`**（`code: "pool_exhausted"`）。
- **可配置思考等级守卫（`reasoning_effort`）**：支持 `strict`、`snap_up`（默认）、`snap_down` 三种不匹配处理策略，以及不支持关闭思考时的 `none` 自动降级开关（`reasoning_none_fallback`，默认开启）；关闭守卫开关时保持纯透传。
- **真实用量统计、实事求是展示与每日签到**：支持 `stream` usage 帧 credits 被动扣减 + 错峰周期探测校准（默认 60 分钟，替代高频轮询）；前端「最大输出」在上游未返回时显示 `—`；支持每账号独立定时每日自动签到与 `QODER_RUNTIME_INFO` 设备指纹。
- **现代存储与自动迁移**：配置存于 `data/config.json`（管理密码 bcrypt 哈希存储），账号/冷却/密钥/日志/统计存于 `data/qoder2api.db`（纯 Go `modernc.org/sqlite`，WAL 模式）。首次启动若检测到旧版 `data.json`，自动无损迁移并重命名为 `data.json.bak`。

## 快速开始

### 方式一：源码构建运行

需要 **Go 1.26+**（纯 Go 构建，无需 CGO）：

```bash
go build -o qoder2api .
./qoder2api
```

> 默认监听 `0.0.0.0:10081`，数据目录默认为 `./data`。收到 `SIGINT`（Ctrl+C）或 `SIGTERM` 时会按「排干 HTTP 连接 → 停止后台调度器 → 刷干号池与日志异步队列 → 关闭数据库」顺序优雅退出。

### 方式二：Docker 部署

```bash
# 使用 docker-compose（推荐）
docker-compose up -d

# 或手动构建与运行
docker build --build-arg VERSION=$(git describe --tags --always --dirty 2>/dev/null || echo dev) -t qoder2api .
docker run -d -p 10081:10081 \
  -v qoder2api-data:/app/data \
  -e QODER_DATA_DIR=/app/data \
  qoder2api
```

> 若从旧版迁移，将原 `data.json` 置于挂载卷 `/app/data/data.json`（或保留 `QODER_DATA_PATH=/app/data/data.json`），v2 首次启动会自动完成迁移并备份为 `data.json.bak`。

### 方式三：下载预编译二进制

前往 [Releases](https://github.com/EchoPing07/Qoder-2API-Go/releases) 下载对应平台（Linux / macOS / Windows，amd64 / arm64）的可执行文件直接运行。

### 方式四：macOS 后台服务（launchd）

仓库自带 `scripts/service.sh`（LF 行尾），将服务注册为登录自启的 `launchd` 任务（`~/Library/LaunchAgents`）：

```bash
scripts/service.sh install    # 写入 plist；二进制不存在时自动从源码构建
scripts/service.sh start      # 启动并轮询 /health
scripts/service.sh status     # 查看状态与健康检查
scripts/service.sh restart    # 重载 plist 并重启
scripts/service.sh stop       # 停止服务（下次登录仍会自启）
scripts/service.sh off        # 停止并禁用登录自启；on 恢复
scripts/service.sh logs       # 跟随 stderr 日志（主程序日志输出）
scripts/service.sh logs --out # 跟随 stdout 日志
scripts/service.sh update     # 重新编译二进制并重启
```

脚本可用环境变量：

| 变量名 | 默认值 | 说明 |
| --- | --- | --- |
| `QODER_BIN` | `~/.local/bin/qoder2api` | 安装的二进制路径 |
| `QODER_DATA_DIR` | `~/.local/share/qoder2api` | 运行数据目录（`config.json`、`qoder2api.db` 与日志） |
| `QODER_LABEL` | `com.qoder2api.service` | `launchd` 服务标识 |

> 仅支持 macOS（依赖 `launchctl` / `codesign`）；默认路径避开 `~/Documents` 等受 macOS TCC 保护的目录。`service.sh` 优先从 `config.json` 读取监听端口（若尚未迁移则回退读取旧版 `data.json`，默认 `10081`），不要在 plist 中硬编码 `QODER_PORT`，以便面板改端口后 `restart` 即生效。

## 配置

### 环境变量

环境变量优先级高于 `data/config.json`。被环境变量接管的配置项会在管理面板中自动锁定，无法被面板修改覆盖。

| 变量名 | 默认值 / 范围 | 说明 |
| --- | --- | --- |
| `QODER_DATA_DIR` | `data`（Docker `/app/data`） | 数据目录（存放 `config.json` 与 `qoder2api.db`） |
| `QODER_DATA_PATH` | 空 | 旧版兼容变量：若指向 `.json` 文件，自动取其所在目录为数据目录并作为迁移源 |
| `QODER_HOST` | `0.0.0.0` | 监听地址 |
| `QODER_PORT` | `10081`（1–65535） | 监听端口 |
| `QODER_ADMIN_PASSWORD` | 首次默认 `password` | 管理面板明文密码（启动时比对/哈希为 bcrypt，并锁定面板修改密码） |
| `QODER_CORS_ORIGINS` | 空（沿用面板设置） | 允许跨域访问 `/v1/*` 与 `/health` 的 Origin（`*` 或逗号分隔 `http(s)://host[:port]`） |
| `QODER_CHAT_TIMEOUT_SECONDS` | `120`（1–3600） | 等待上游开始响应的最大秒数 |
| `QODER_IDLE_TIMEOUT_SECONDS` | `300`（1–3600） | 流式响应无数据的最大空闲秒数 |
| `QODER_MAX_CONCURRENCY` | `1`（1–32） | 单账号同时发往上游的最大并发请求数（超出时触发同区空闲号溢出或排队） |
| `QODER_POOL_STRATEGY` | `reset_first` | 调度策略：`reset_first` / `balanced` / `credits_first` |
| `QODER_POOL_SESSION_TTL_MINUTES` | `180`（5–1440） | 会话粘性滑动过期时间（分钟） |
| `QODER_POOL_MAX_RETRY` | `2`（0–5） | 可重试失败时的最大换号重试次数 |
| `QODER_POOL_COOL_MAX_MINUTES` | `360`（5–2880） | 模型级冷却时长截断上限（分钟） |
| `QODER_PROBE_INTERVAL_MINUTES` | `60`（10–1440） | 后台错峰探测账号额度的周期（分钟） |
| `QODER_DEFAULT_CHECKIN_TIME` | `10:15`（`HH:MM`） | 全局默认每日自动签到时间（服务器本地时间） |
| `QODER_REASONING_GUARD_ENABLED` | `true` | 是否启用 `reasoning_effort` 校验与档位吸附 |
| `QODER_REASONING_MISMATCH_MODE` | `snap_up` | 档位不匹配策略：`strict` / `snap_up` / `snap_down` |
| `QODER_REASONING_NONE_FALLBACK` | `true` | 模型不支持关闭思考时，收到 `none` 是否自动吸附到最低支持档位 |
| `QODER_CREDITS_ENDPOINT_ENABLED` | `true` | 是否启用 `GET /v1/credits` 账户余额查询接口（返回所有当前可用账号的总剩余积分） |
| `QODER_LOG_RETENTION_DAYS` | `90`（1–3650） | 请求日志保留天数 |
| `QODER_LOG_MAX_ENTRIES` | `2000`（100–50000） | 请求日志最大条数 |
| `QODER_SIGNATURE_SECRET` | 内置值 | COSY 请求签名密钥覆盖 |
| `QODER_RUNTIME_INFO` | 空 | 签到用桌面设备指纹 helper 路径（标准输出 `{"machineToken","machineType","machineCode"}`） |

### 存储文件布局（`data/`）

```text
data/
├── config.json         # 全局服务配置、bcrypt 密码哈希、号池策略、思考守卫与日志保留策略
├── qoder2api.db        # SQLite（WAL 模式）：accounts / pool_cools / api_keys / request_logs / stats_summary
└── data.json.bak       # 旧版 data.json 迁移成功后的自动备份
```

## 使用指南

### 1. 登录管理面板与添加账号

启动后访问 `http://localhost:10081/admin`，使用默认密码 `password` 登录后，**请第一时间在「设置」页修改密码**。

在「账号」页添加 Qoder PAT 并选择所属区域：
- **国内版（`cn`）**：`gateway.qoder.com.cn` / `openapi.qoder.com.cn`
- **国际版（`global`）**：`api1.qoder.sh` / `openapi.qoder.sh`（自动换取并刷新 OpenAPI `jt-` 令牌）

在「密钥」页创建客户端使用的 API Key（支持自定义或自动生成）。

### 2. Web 管理后台导航

| 页面 | 路径 | 说明 |
| --- | --- | --- |
| **主页** | `/admin` | 服务概览、按账号/模型用量与趋势图、双区快捷模型列表（含倍率微标与一键复制 ID） |
| **模型** | `/admin/models` | 分区筛选与搜索、完整模型参数（倍率、上下文档位、真实最大输出、`thinking_config` 支持档位）与手动刷新 |
| **账号** | `/admin/accounts` | 账号正交状态、周期/加购/组织额度明细、模型级冷却一键清除、手动检测/签到、号池策略与会话清空 |
| **密钥** | `/admin/keys` | API Key 增删查、调用统计与客户端接入示例 |
| **日志** | `/admin/logs` | 元信息请求日志（按模型/区域/账号/密钥/状态多维筛选与分页，不记录对话正文） |
| **设置** | `/admin/settings` | 主机端口、超时与并发、CORS、思考等级处理策略、全局签到时间、日志保留与管理密码 |

> 旧书签路径 `/admin/stats` 与 `/admin/token` 会自动 308 永久重定向至 `/admin` 与 `/admin/accounts`。

### 3. 调用 OpenAI 兼容接口

**获取可用模型列表（需 Bearer API Key）**：

```bash
curl http://localhost:10081/v1/models \
  -H "Authorization: Bearer sk-xxxxxxxxxxxxxxxx"
```

仅返回当前**已配置账号所在区域**的模型列表，ID 统一为小写；国际版模型带 `gl/` 前缀，国内版无前缀。

**发起聊天补全（国内区 / 国际区）**：

```bash
# 国区模型（不加前缀；大小写不敏感，如 Qwen4-Max 与 qwen4-max 等价）
curl http://localhost:10081/v1/chat/completions \
  -H "Authorization: Bearer sk-xxxxxxxxxxxxxxxx" \
  -H "Content-Type: application/json" \
  -d '{
    "model": "qwen4-max",
    "messages": [{"role": "user", "content": "你好"}],
    "stream": true
  }'

# 国际区模型（必须携带 gl/ 前缀；请求体最大支持 48 MiB）
curl http://localhost:10081/v1/chat/completions \
  -H "Authorization: Bearer sk-xxxxxxxxxxxxxxxx" \
  -H "Content-Type: application/json" \
  -d '{
    "model": "gl/qwen4-max",
    "messages": [{"role": "user", "content": "Hello"}],
    "reasoning_effort": "high"
  }'
```

### 4. 思考等级与参数规则

- **请求参数**：`max_tokens` / `max_completion_tokens`、`temperature`、`top_p`、`stop`、`seed`、`response_format`、`logit_bias`、`presence_penalty`、`frequency_penalty`、`tool_choice` 原样透传；`n` 仅支持 `1`；客户端未传 `max_tokens` 时底层按协议默认补发 `32000`（不在面板误标为模型最大输出）。
- **思考输入归一化**：优先读取 `reasoning_effort`，其次 `reasoning.effort`；若两者均未传且 `enable_thinking: false`，视作 `"none"`。别名映射：`minimal` → `low`，`off` / `disabled` → `none`。标准梯度为 `low < medium < high < xhigh < max`。
- **守卫模式（默认开启）**：
  - `snap_up`（默认）：不匹配时向上吸附至最近的合法档位（超上限则取最高支持档）。
  - `snap_down`：不匹配时向下吸附至最近的合法档位（低于下限则取最低支持档）。
  - `strict`：模型目录不声明该档位时直接返回 `400 invalid_request_error`。
  - 模型不支持关闭思考时收到 `"none"`：`reasoning_none_fallback=true`（默认）自动吸附至该模型最低支持档位；`false` 则返回 `400`。
  - 关闭 `reasoning_guard_enabled` 时原样透传客户端档位。

### 5. 每日签到

在「账号」页可单独开启每账号**自动签到**并设置 `HH:MM` 时间（留空沿用全局 `default_checkin_time`，默认 `10:15`），后台按账号 ID 亚分钟抖动触发，同日已签/成功/无活动不重复执行，失败 30 分钟后重试。未安装 Qoder 桌面端（如 Linux/Docker）时不发送桌面设备头仍可正常领取通用每日积分，亦可配置 `QODER_RUNTIME_INFO` 提供真实设备指纹。

## API 端点参考

### 数据面与健康检查

| 端点 | 方法 | 鉴权 | 说明 |
| --- | --- | --- | --- |
| `/v1/chat/completions` | `POST` | Bearer API Key | OpenAI 兼容聊天补全（48 MiB 请求体上限，支持流式 SSE） |
| `/v1/models` | `GET` | Bearer API Key | 动态双区模型列表（按已配置账号区域输出小写规范 ID） |
| `/v1/credits` | `GET` | Bearer API Key | 账户余额查询（默认开启，汇总所有当前可用账号的剩余 Credits；`data.total_usage` / `data.total_credits` / `data.total_remaining` 均返回总可用积分） |
| `/health` | `GET` | 免鉴权 | 轻量存活探针，返回 `{"status":"ok"}` |

### 管理 API（`/admin/api/*`）

除 `auth/status`、`login`、`logout` 外，其余接口均需有效管理会话 Cookie（`admin_session`）。

| 端点 | 方法 | 说明 |
| --- | --- | --- |
| `/admin/api/auth/status` | `GET` | 查询当前管理会话是否已登录 |
| `/admin/api/login` | `POST` | 管理密码登录（带按 IP 指数退避限流，锁定返回 `429`） |
| `/admin/api/logout` | `POST` | 登出并清除会话 |
| `/admin/api/password` | `POST` | 修改管理密码（设 `QODER_ADMIN_PASSWORD` 时锁定） |
| `/admin/api/accounts` | `GET` / `POST` / `DELETE` | 账号与号池汇总查询、新增账号（触发异步探测与首号目录预热）、删除账号（`?id=`） |
| `/admin/api/accounts/note` | `POST` | 修改账号备注（不重建会话） |
| `/admin/api/accounts/toggle` | `POST` | 手动启用/禁用账号（`{"id","disabled"}`；手动启用同时清除自动禁用状态） |
| `/admin/api/accounts/probe` | `POST` | 手动探测单号（`{"id"}`）或全池额度（带 30s 单号防连点） |
| `/admin/api/accounts/clear-cool` | `POST` | 清除指定账号某模型的冷却（`{"id","model"}`） |
| `/admin/api/accounts/checkin` | `POST` | 立即执行单账号每日签到 |
| `/admin/api/accounts/checkin-setting` | `POST` | 修改账号自动签到开关与签到时间 |
| `/admin/api/pool/settings` | `POST` | 更新号池策略、粘性 TTL、换号重试上限、冷却截断上限、探测间隔 |
| `/admin/api/pool/reset-sessions` | `POST` | 一键清空当前全部会话粘性绑定 |
| `/admin/api/models` | `GET` | 按 `cn` / `global` 分组获取详细模型元数据与区域缓存状态 |
| `/admin/api/models/refresh` | `POST` | 手动强制刷新已配置区域的模型目录（5s 防连点） |
| `/admin/api/keys` | `GET` / `POST` / `DELETE` | API 密钥列表、创建（重复返回 `409`）、删除（`?id=`） |
| `/admin/api/logs` | `GET` | 分页查询请求日志（支持 `model`、`region`、`account_id`、`key_id`、`status`、`page`、`page_size`） |
| `/admin/api/stats` | `GET` | 用量统计汇总与分时趋势（支持 `?account_id=<id\|all>&range=<all\|24h\|7d\|30d>`） |
| `/admin/api/config` | `GET` / `PUT` | 读取与更新全局配置及思考等级处理规则 |

## 安全设计

- **HTTP 与流超时**：HTTP 服务设置请求头与连接空闲超时以抵御慢速连接攻击；流式转发受 `chat_timeout_seconds`（首包头超时）与 `idle_timeout_seconds`（流空闲超时）保护。
- **请求体上限**：`/v1/chat/completions` 上限 `48 MiB`；`/admin/api/*` 上限 `64 KiB`。
- **登录与鉴权**：管理密码使用 `bcrypt` 存储，API Key 使用 `crypto/subtle` 恒定时间比对；登录按客户端 IP 触发指数退避限流（1s 起步，30s 封顶）；Cookie 设置 `HttpOnly` + `SameSite=Lax`，在 HTTPS（含反代 `X-Forwarded-Proto: https`）下自动启用 `Secure`。
- **CORS 隔离**：仅对 `/v1/*` 与 `/health` 应用可配置的 CORS 策略，管理面板与 `/admin/api/*` 强制同源。

## 项目结构

```text
Qoder-2API-Go/
├── main.go                       # 程序入口：依赖装配、路由挂载与优雅关闭
├── internal/
│   ├── config/                   # 全局配置（config.json + QODER_* 环境变量覆盖 + bcrypt）
│   ├── store/                    # SQLite WAL 存储（accounts / pool_cools / api_keys / request_logs / stats_summary）与 data.json 自动迁移
│   ├── apikey/                   # Bearer API Key 鉴权与异步用量统计
│   ├── upstream/                 # Qoder 网关协议（COSY 加密签名、双区路由、动态目录、错误分类、思考守卫、消息转换、签到与设备指纹）
│   ├── pool/                     # 双区号池管理器、正交状态机、粘性/并发溢出路由、探测与签到调度
│   ├── proxy/                    # /v1/chat/completions、/v1/models、/health 与 CORS 中间件
│   ├── scheduler/                # 统一后台调度器（10m 目录刷新、错峰额度探测、每日签到、日志清理）
│   ├── admin/                    # /admin/api/* HTTP 管理接口与会话限流
│   └── web/                      # 嵌入式多页 Alpine.js 管理面板（主页 / 模型 / 账号 / 密钥 / 日志 / 设置）
├── scripts/service.sh            # macOS launchd 服务管理脚本（LF）
├── Dockerfile                    # 多阶段纯 Go 容器构建（golang:1.26-alpine + alpine:3.20）
├── docker-compose.yaml           # Docker Compose 部署模板
└── .github/workflows/            # GitHub Actions 测试、跨平台二进制与镜像发布
```

## 技术栈

- **语言**：Go 1.26+（`CGO_ENABLED=0` 纯 Go 编译）
- **核心依赖**：`modernc.org/sqlite`（纯 Go SQLite）、`golang.org/x/crypto`（bcrypt）、`github.com/google/uuid`
- **HTTP 与并发**：标准库 `net/http` 方法模式路由、`singleflight` 风格并发去重、单向锁序保障与优雅排干退出
- **前端**：嵌入式原生 HTML + Alpine.js（无构建步骤、零外部 CDN 依赖）

## 开发与验证

```bash
git clone https://github.com/EchoPing07/Qoder-2API-Go.git
cd Qoder-2API-Go

# 运行测试与静态检查
go vet ./...
go test -race ./...

# 本地构建
go build -o qoder2api .

# 跨平台纯 Go 构建示例
CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -o qoder2api-linux-arm64 .
```

## 许可证

本项目基于 [MIT License](./LICENSE) 开源。

## 免责声明

本项目仅供学习和研究目的使用。

1. **本项目不隶属于 Qoder 或其关联公司**，Qoder 是其各自所有者的商标。本项目不对任何官方服务提供保证或支持。
2. **仅供学习交流使用**，不得用于任何商业用途或非法用途。使用者应遵守所在地区的法律法规。
3. **本项目不对任何因使用或滥用本项目而导致的直接或间接损失负责**，包括但不限于数据丢失、服务中断、账号封禁等情况。
4. **使用者需自行承担使用本项目的所有风险**，项目维护者不对本项目的正确性、完整性、可靠性或适用性作任何明示或暗示的保证。
5. **请勿将本项目用于绕付费、绕限制、大规模爬取或其他可能损害服务提供方利益的行为**。请尊重服务提供方的条款和条件。
6. 如果本项目的任何内容侵犯了您的权益，请及时联系项目维护者，我们将积极配合处理。

使用本项目即表示您已阅读并同意以上免责声明。如果您不同意，请立即停止使用并删除本项目。
