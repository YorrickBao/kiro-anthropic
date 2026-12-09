# kiro-anthropic

[![CI](https://github.com/YorrickBao/kiro-anthropic/actions/workflows/ci.yml/badge.svg)](https://github.com/YorrickBao/kiro-anthropic/actions/workflows/ci.yml)
[![Release](https://img.shields.io/github/v/release/YorrickBao/kiro-anthropic?sort=semver)](https://github.com/YorrickBao/kiro-anthropic/releases)
[![Go](https://img.shields.io/badge/Go-1.26+-00ADD8?logo=go)](https://go.dev)
[![License: MIT](https://img.shields.io/github/license/YorrickBao/kiro-anthropic)](LICENSE)
[![Conventional Commits](https://img.shields.io/badge/Conventional%20Commits-1.0.0-yellow)](https://www.conventionalcommits.org/en/v1.0.0/)
[![Sponsor](https://img.shields.io/badge/sponsor-%E7%88%B1%E5%8F%91%E7%94%B5-ff69b4)](https://www.ifdian.net/item/db69bdce79e911f19e2f52540025c377)

把 **Kiro**（Amazon Q Developer / CodeWhisperer）账号代理成 **Anthropic Messages API** 的本地服务。任何兼容 Anthropic 协议的客户端（Claude Code、ZCode、各类 SDK 等）都能直接指向本服务，用上 Kiro 里的 Claude（以及 DeepSeek / GLM / MiniMax / Qwen 等）模型。

单个静态二进制，内置 `upgrade` 自更新。默认监听 `127.0.0.1:17890`。

> 非官方工具。请在遵守 Kiro / AWS 服务条款的前提下使用。

---

## 目录

- [功能特性](#功能特性)
- [前置条件](#前置条件)
- [快速开始](#快速开始)
- [与 Claude Code 集成](#与-claude-code-集成)
- [与 ZCode 集成](#与-zcode-集成)
- [命令](#命令)
  - [`serve` 参数](#serve-参数)
  - [管理页（`--admin-port`）](#管理页--admin-port)
  - [环境变量](#环境变量)
- [模型与能力](#模型与能力)
  - [effort（推理强度）](#effort推理强度)
  - [最大输出 tokens](#最大输出-tokens)
  - [提示缓存（按会话）](#提示缓存按会话)
  - [扩展思考（extended thinking / reasoning）](#扩展思考extended-thinking--reasoning)
  - [图片](#图片)
- [API 端点](#api-端点)
  - [`POST /v1/messages`](#post-v1messages)
  - [`POST /v1/responses`](#post-v1responses)
  - [`GET /v1/models`](#get-v1models)
  - [`GET /health`](#get-health)
- [服务器部署（EC2 等）](#服务器部署ec2-等)
- [升级](#升级)
- [代理说明](#代理说明)
- [区域说明](#区域说明)
- [限制](#限制)
- [工作原理](#工作原理)
- [与 kiro-cli 版本对齐](#与-kiro-cli-版本对齐)
- [构建](#构建)
- [目录结构](#目录结构)

---

## 功能特性

- **Anthropic Messages API** `POST /v1/messages`，支持**流式（SSE）**与**非流式**。
- **OpenAI Responses API** `POST /v1/responses`（无状态子集）：Codex CLI 等 Responses 客户端直接接入，支持流式 / 非流式、`function` 工具闭环、图片输入与 effort，详见 [API 端点](#post-v1responses)。
- **工具调用 / 函数调用**：完整的 `tools` → `tool_use` → `tool_result` 多轮闭环。
- **图片输入**：`png` / `jpeg` / `gif` / `webp`（已实测可正常识图）。支持 base64，也支持远程 `url`（下载后内联为 base64，带 SSRF 防护、15s 超时与 10MB 上限）；`tool_result` 里的图片在当前轮、模型支持识图时同样下发。
- **文档输入**：user 消息中的 `document` 块（base64，`application/pdf` / `text/plain` / `text/markdown` / `text/csv` 等）会转发给后端：`/v1/responses` 下映射为 `input_file` part（`filename` + data URL），`GenerateAssistantResponse` 下映射为 Kiro 的 `documents` 字段；`text` source 自动重编码为 base64；不支持的 media type 留 `[unsupported document omitted]` 提示。文档名由 `title` 清洗而来（去掉扩展名、其余非法字符换成 `-`），与 kiro-cli 相同。**能否读到内容取决于模型和类型**：不支持的模型，后端要么回 400（`Unsupported file type` / `document_model_not_supported`），要么收下却不交给模型（2026-12-08 实测：`grok-4.7` 能读 PDF；`kimi-k3` 报 400；`glm-5`、`deepseek-3.2` 看不到文件；纯文本 `txt` 连 `grok-4.7` 也读不到）。线形与 kiro-cli 引擎一致，这是后端侧行为。
- **提示缓存**：后端的前缀缓存按会话（`kiro:conversation_id`）划分：同一会话里之前发过的输入，后续请求按折扣计费，换一个会话 ID 就全价；只有部分模型有这个折扣（实测表见[提示缓存](#提示缓存按会话)）。所以多轮对话要带上会话（见下面的「会话亲和」），否则每个请求都是新会话。`POST /v1/responses` 下不需要断点，请求里的 `cache_control` 会被忽略；回退到 `GenerateAssistantResponse` 的账号才会把 `cache_control` 断点翻译成 `cachePoint`（`{"type":"default"}`）。
- **系统提示词**：`system` 注入为历史首组 user/assistant 消息下发（实测 Kiro runtime 至今仍拒绝顶层 `systemPrompt` 字段，400 "Improperly formed request"）。
- **推理 effort**：读取请求里的 `output_config.effort` / `reasoning_effort`，**未指定时默认顶格**，并按每个模型的档位自动 clamp。
- **扩展思考（extended thinking）**：模型的思考过程通过 Anthropic 原生的 `thinking` / `redacted_thinking` 内容块透传（流式下发 `thinking_delta` + `signature_delta`）。多轮对话时思考块连同 `signature` 回传给后端（`/v1/responses` 下封装为 reasoning 项的 `encrypted_content` 信封）；若后端判定签名失效（`THINKING_SIGNATURE_INVALID`），自动剥离推理内容并重试一次。请求侧 `thinking: {type:"disabled"}` 会关闭思考块并把 effort 降到最低档。
- **最大输出 tokens**：**Kiro 后端不强制执行 `max_tokens`**，实际输出长度由模型/effort 决定，`stop_reason` 基本不会是 `max_tokens`。`/v1/responses` 不转发该字段（kiro-cli 自己也不发）；回退通道仍按模型 schema clamp 后下发。
- **模型能力发现** `GET /v1/models`：返回 `max_input_tokens`、`max_tokens`、`capabilities.effort`（上下文窗口、effort 档位）。
- **账号池**：无主账号，所有请求按额度状态分层选号；同一会话在可用层内保持账号亲和，没有会话时 round-robin。账号来自管理页 IdC 登录；后台自动刷新令牌保活。池为空时 `/v1/messages` 返回 503。
- **会话亲和**：请求头里的会话 ID（Claude Code、ZCode、OpenCode、omp、Codex 都会自动发）在当前服务进程内映射为稳定的 Kiro 会话 ID（UUID），模型重建、重试和账号故障转移都复用该 ID；24 小时无活动后自动过期。没有会话的请求各自生成独立 UUID，服务重启不会保留映射。
- **令牌自动刷新**：池里每个账号快过期时都用 SSO-OIDC 自动续期并写回；刷新经 singleflight 去重，请求路径与后台保活不会对同一账号重复发起 `CreateToken`。
- **profileArn 自动解析**：企业/IdC 账号走 `ListAvailableProfiles`，免费/社交登录用内置固定 ARN；结果随账号存储。
- **出站代理**：所有到 AWS / Kiro 的请求都走代理，默认 `http://127.0.0.1:7890`，可覆盖或关闭。
- **可选本地鉴权**：`--api-key` 要求客户端携带 key。

---

## 前置条件

1. 至少一个企业 IdC 账号：在**管理页**用其 Start URL 登录即可纳入池。
2. 能访问 AWS / `*.kiro.dev`（国内一般需要代理，见下文）。
3. 仅自行构建时需要 **Go 1.26+**。

---

## 快速开始

```bash
# 启动（默认 :17890，出站默认走 http://127.0.0.1:7890）
# 账号 / 额度 / 模型都在管理页查看与管理
./kiro-anthropic serve

# 检查并升级到 GitHub 最新 release（见下文“升级”一节）
./kiro-anthropic upgrade --check
./kiro-anthropic upgrade            # 交互确认后替换当前二进制
```

调用（注意：本机若设了 `http_proxy`，`curl` 访问本地服务要加 `--noproxy '*'`）：

```bash
curl --noproxy '*' http://127.0.0.1:17890/v1/messages \
  -H 'content-type: application/json' \
  -d '{
    "model": "claude-opus-4.8",
    "max_tokens": 1024,
    "messages": [{"role": "user", "content": "用一句话介绍你自己"}]
  }'
```

---

## 与 Claude Code 集成

```bash
export ANTHROPIC_BASE_URL=http://127.0.0.1:17890
export ANTHROPIC_API_KEY=dummy                     # 服务默认开放，但 Claude Code 需要有个 key
export ANTHROPIC_MODEL=claude-opus-4.8             # 主模型
export ANTHROPIC_SMALL_FAST_MODEL=claude-haiku-4.5 # 后台/小任务模型
export no_proxy=127.0.0.1,localhost                # 关键：让本地请求绕开代理
export NO_PROXY=127.0.0.1,localhost
```

设置了 `--api-key` 时，把 `ANTHROPIC_API_KEY` 设成同一个值即可。

Claude Code 会自动发送 `x-claude-code-session-id`，OpenCode、ZCode、omp、Codex 也各有自己的会话头，服务按下面的顺序取第一个非空的：`x-claude-code-session-id` → `x-session-affinity` → `x-session-id`（ZCode 与 omp 的通用头同名，OpenCode 的 `X-Session-Id` 也是它）→ `x-opencode-session` → `x-opencode-session-id` → `session-id` → `thread-id` → `session_id`。`/v1/responses` 另外在没有会话头时取请求体的 `prompt_cache_key`。服务会先去除首尾空白；非空且不超过 1024 bytes 时，该值同时用于账号亲和与进程内 `conversationId` 复用。映射在 24 小时无活动后过期，服务重启后重新生成；没有可用会话时每个请求使用新的随机 UUID。本服务前面不要再放会往这些头里写「每请求唯一 ID」的网关：每个值都会在进程里占一个会话映射，一天后才回收，占满后新的会话会收到 503。

### auto mode classifier 提示（Claude Code ≥ 2.1.278）

auto mode 下 Claude Code 会请求 API 服务端执行安全检查（请求体携带 `safeguards` 字段，期待响应含 `safeguard_results`）。本服务的上游是 Kiro，无法执行 Anthropic 的服务端检查，字段会被忽略，于是 Claude Code 回退到本地 classifier，并在会话中提示一次 [auto mode classifier billing](https://code.claude.com/docs/en/auto-mode-classifier-billing)。这不影响任何功能，只是 classifier 请求按 token 计费——经本服务转发时消耗 Kiro 额度。

给 Claude Code 设 `CLAUDE_CODE_AUTO_MODE_SERVER=0`（shell 或 `~/.claude/settings.json` 的 `env` 键）即可不再请求服务端检查，提示随之消失：

```json
{
  "env": {
    "CLAUDE_CODE_AUTO_MODE_SERVER": "0"
  }
}
```

## 与 ZCode 集成

ZCode（2026-12-09 实测 4.2.0）通过「个人供应商」走 Anthropic Messages 协议接入。在 ZCode 的模型供应商设置里添加一个个人供应商，对应 `~/.zcode/v2/provider_config.json` 里的这几项：

| 配置项 | 字段 | 值 |
|---|---|---|
| API 类型 | `api.type` | `anthropic-messages`（Anthropic） |
| Base URL | `api.baseUrl` | `http://127.0.0.1:17890` |
| API Key | `access.apiKey` | 服务的 `--api-key`；服务没设 key 时随意填一个 |
| 模型 ID | `personalModelIds` | Kiro 的模型 ID，如 `gpt-6-luna`、`claude-sonnet-5` |

- ZCode 每个请求都带 `x-session-id`（同一会话内不变），会话亲和与[提示缓存](#提示缓存按会话)直接生效，无需额外配置。
- 模型的推理档位（`optionSpecs.reasoningLevel`）经请求的 `output_config.effort` 传给后端，未指定时按[默认顶格](#effort推理强度)处理。
- 思考内容以 `thinking` 块下发，下一轮 ZCode 原样回传；本服务取该轮最后一个带签名的思考块回传给后端，详见[扩展思考](#扩展思考extended-thinking--reasoning)。
- 已实测（`gpt-6-luna`）：连通性探测、多轮对话、思考块回传、工具调用闭环（按 ZCode 的请求形态回放）、工具结果里的图片（AI SDK 的 `tool_result` 图片形态）。

---

## 命令

| 命令 | 说明 |
|---|---|
| `serve` | 启动 Anthropic 兼容服务（默认端口 17890） |
| `upgrade` | 从 GitHub Release 下载并原地替换当前二进制 |
| `version` | 打印版本 |
| `help` | 帮助 |

### `serve` 参数

| 参数 | 默认值 | 说明 |
|---|---|---|
| `--host` | `127.0.0.1` | 监听地址。**绑非回环地址（如 `0.0.0.0`）时必须同时设 `--api-key`，否则拒绝启动**（避免账号池裸奔到公网） |
| `--port` | `17890` | 监听端口（被占用时自动 +1 重试） |
| `--admin-port` | `27890` | 管理页端口，**仅限本机访问**（被占用时自动 +1 重试） |
| `--proxy` | `http://127.0.0.1:7890` | 出站代理；优先级：本参数 > `http(s)_proxy` 环境变量 > 内置默认；`none` 表示直连 |
| `--accounts-file` | `~/.kiro-anthropic/accounts.json` | 账号池凭据的持久化存储路径 |
| `--api-key` | 空（开放） | 设置后客户端须用 `x-api-key` 或 `Authorization: Bearer` 携带。绑非回环 `--host` 时为**必填** |
| `--agent-mode` | `vibe` | Kiro agent 模式；账号开通 default-v2 路由实验时，`vibe` 自动发成 `default-v2`（与 kiro-cli 一致） |
| `--log` | `false` | 开启请求访问日志（输出到 stdout/当前窗口）；默认关闭 |
| `--log-file` | 空 | 把访问日志写到指定文件（隐含 `--log`）；特殊值 `stdout`/`stderr`/`none` |

访问日志为结构化单行（Go `slog`），字段含 `method` / `path` / `status` / `duration` / `bytes`（`/v1/messages` 另加 `model` / `mode`）。级别按结果分：`5xx → ERROR`、`4xx 或请求中途出错 → WARN`、其余 `INFO`；出错时附带 `error=<原因>`。

### 管理页（`--admin-port`）

`serve` 会在 API 端口之外，额外起一个**只监听 `127.0.0.1`** 的管理端口（默认 `27890`），以**账号卡片**的形式管理整个账号池，并支持自助登录企业账号：

```
http://127.0.0.1:27890/            # 管理页（HTML，每 15s 自动刷新）
http://127.0.0.1:27890/api/status.json     # 页面数据源（accounts 数组 + models）
http://127.0.0.1:27890/api/accounts.json   # 账号池列表（脱敏）
http://127.0.0.1:27890/health      # 健康检查
```

页面以**账号卡片（Card）**为核心，池里每个账号一张卡：

- **账号信息**：账号邮箱、备注、provider、authMethod、该账号的 region / profileArn、令牌过期状态与倒计时、打码后的 access token。邮箱在登录时经 `getUsageLimits` 解析。每张卡片可逐个删除对应账号。
- **额度信息**：卡片上展示该账号的订阅级别、剩余 / 已用 / 总额度（credits，带进度条）、重置日期、试用额度（若在生效期）、超额封顶 / 单价 / 状态；2.21.x 后端返回**加购包**与**赠送 credit 包**时一并展示（加购 used/limit、各赠送包余额与到期日）。额度来自控制面 `management.<region>.kiro.dev/getUsageLimits`，**每账号**缓存 60s。
- **模型信息**：卡片上的「模型」按钮，点击后弹出 popover 显示该账号可用模型的 ID（后端 `defaultModel` 命中者带「默认」徽标）、名称、最大输入 / 输出 tokens、倍率、effort 档位与缓存能力（含每请求断点上限 / 每断点最小 tokens，与 `/v1/models` 同源）。
- **手动排序**：每张卡片有 ↑/↓ 按钮，可手动调整账号在管理页的显示顺序；**仅影响展示**，不改变请求分发与轮询（见下节）。顺序持久化于 `accounts.json`，并随号池导出/导入迁移；排序后新登录/导入的账号排在末尾。
- **手动刷新令牌**：每张卡片有「刷新令牌」按钮，可单独强制刷新该账号的 SSO-OIDC 令牌；账号区标题处另有「刷新全部令牌」按钮，一次刷新池内全部账号。两者都走与自动保活相同的 singleflight 协调路径，刷新成功后立即拉取该账号最新额度。
- **添加账号（企业 IdC）**：填入 Identity Center 的 **Start URL** 与 **Region**（可加备注）即可发起登录，见下节。
- 页面全局信息：出站代理、是否需要 api-key。

数据源统一为 `/api/status.json`，返回一个 `accounts` 数组（每个元素含账号信息 + 该账号额度）与全局 `models`。

安全说明：

- 管理端口**强制绑定 `127.0.0.1`**，且每个请求都经两道校验——按真实 TCP 对端 IP 限定回环（不信任 `X-Forwarded-For`），并校验 `Host` 头必须是 `localhost` / 回环地址（防 DNS 重绑定与跨站请求）。
- access token 只以打码形式展示，不渲染完整值。账号池存储里的 `refreshToken` / `clientSecret` **不会**通过任何 API 返回。
- **端口自增**：`--port` 与 `--admin-port` 若被占用，会自动 +1 逐个重试直到找到空闲端口（上限 65535）。启动横幅会打印两个端口的**实际**监听地址——若发生自增，请以横幅为准。

#### 账号来源与凭据存储

账号通过管理页 IdC 登录加入；迁移实例时可用「导出号池」/「导入号池」搬运已登录的账号：

1. **管理页 IdC 登录**：填入 IdC 的 Start URL（形如 `https://your-org.awsapps.com/start`）与 Region，点「开始登录」；服务向 `oidc.<region>.amazonaws.com` 注册公共客户端，浏览器新窗口打开 AWS 授权页（**authorization_code + PKCE** 流程），批准后 AWS 回跳到 `/oauth/callback`，服务用授权码换取 `accessToken` / `refreshToken`，自动解析 `profileArn`，写入池。

**不支持导入本机 Kiro 的凭据**：SSO-OIDC 的 `refreshToken` 每次刷新都会轮换，从 Kiro 客户端复制出来的令牌链会与本服务互相挤掉——一方刷新，另一方手里的 `refreshToken` 即失效。要使用某个账号，请在本服务里单独登录：独立登录拥有自己的客户端注册与令牌链，不影响 Kiro 客户端。

- **去重**：新账号按身份去重（优先级 `profileArn` > `email` > `clientId + refreshToken`）；命中已有账号时**原地刷新**其凭据，不新增记录。
- **每账号自带 region / profileArn**：登录时确定并存进该账号自身记录，没有全局 region 覆盖。
- **存储位置**：默认 `~/.kiro-anthropic/accounts.json`（可用 `--accounts-file` 覆盖）。目录 `0700`、文件 `0600`、原子写。文件含长期凭据（`refreshToken` / `clientSecret`），请妥善保管。
- **自动续期（保活）**：`serve` 期间后台每 60s 扫描池，对已过期或距过期不足 5 分钟的账号，用其自带的 `clientId` / `clientSecret` / `refreshToken` 经 SSO-OIDC 自动刷新并写回；失败仅记日志、下轮重试。刷新经 singleflight 去重，与请求路径、管理页手动刷新共用同一协调，不会对同一账号并发发起多次 `CreateToken`。
- **回跳与远程部署**：回调地址取自管理页请求的 Host（受回环校验保证是本机）。若服务部署在远程主机，请通过 SSH 端口转发访问管理页，使浏览器的 `localhost` 与服务端回环一致：

  ```bash
  ssh -L 27890:localhost:27890 <server>
  # 然后在本地浏览器打开 http://localhost:27890
  ```

#### 账号池请求分发

`/v1/messages` **始终**从账号池动态选号，没有主账号概念（管理页的手动排序**不参与**选号，轮询/亲和始终基于账号创建时间序）：

- **池空返回 503**：账号池为空时直接返回 **503**，提示去管理页登录账号。
- **额度优先级**：优先选择已知剩余额度为正的账号（Base + 生效中的试用 + 赠送包 + 加购包，与 runtime 实际可扣口径一致），以及允许透支但 Usage 尚为 Unknown 的账号；没有 ready preferred 账号时才使用已知 Overage；全部 ready 账号不可用时才回退到最早结束冷却的账号。已确认耗尽且不可透支的账号会被跳过。
- **Usage 观测失败**：未开透支的账号需要先经 GetUsage 验证才会承接流量；查询失败时该账号本次请求跳过（不拖垮请求），只有池内再无任何可用账号时才如实返回 usage 错误，而不是误报“额度耗尽”。
- **会话亲和 / 轮询**：有效会话 ID（请求头，或 `/v1/responses` 的 `prompt_cache_key`）在当前最高可用层内使用 rendezvous hash，尽量稳定落到同一账号；没有有效会话时在该层 round-robin。优先级始终先于亲和性，因此高优先级账号恢复时可以接管请求。
- **发送前复核**：模型/profile 解析、令牌刷新等准备工作结束后，会在每次物理发送前重新验证 lease。账号失效或更高优先级账号变为 ready 时重新选号，且保持本次入站请求的同一个 `conversationId`。
- **流前故障转移**：某账号请求失败（鉴权失效、配额/限流、上游 5xx、网络错误）时，自动切换账号重试；请求本身的问题（如 400 参数错误）则立即返回。**注意**：故障转移只发生在流开始前——一旦 SSE 开始下发数据，中途的上游错误只能如实透传。
- **轻量冷却**：失败的账号会被短暂冷却（默认 60s）跳过；成功一次即清除冷却。后台还会定期复核已耗尽账号，以便额度恢复后重新参与选号。
- **Conversation ID 生命周期**：同一有效会话在进程内复用一个 UUID；24 小时无活动且没有在途请求后清理。没有可用会话时每个入站请求随机生成 UUID，但该请求内的所有重试与 failover 仍保持不变。映射不写磁盘，进程重启后重置；最多保留 65,536 个 session，满额且无过期项可清理时仅新的 session 请求返回可重试 503，已有映射不受影响。
- **保活与并发**：后台持续刷新所有账号令牌；不对同 session 请求额外串行化，也不做单账号并发限制。

### 环境变量

- `HTTPS_PROXY` / `HTTP_PROXY` / `https_proxy` / `http_proxy`：出站代理（被 `--proxy` 覆盖）。
- `KIRO_DEBUG=1`：把发往 Kiro 的完整请求体打到 stderr，便于排查（不含密钥）。
- `KIRO_DEBUG_STREAM=1`：把 Kiro 返回的每一帧事件（SSE `data` 行）打到 stderr，便于排查思考/工具流。

---

## 模型与能力

在**管理页**（账号卡片上的「模型」按钮）查看你账号实际可用的模型。示例（取决于账号/套餐）：

| 模型 | 上下文（输入） | 最大输出 | effort |
|---|---|---|---|
| `claude-opus-4.8` | 1M | 128K | low/medium/high/xhigh/max |
| `claude-sonnet-5` | 1M | 64K | low/medium/high/xhigh/max |
| `claude-opus-4.6` | 1M | 64K | low/medium/high/max |
| `claude-sonnet-4.5` | 200K | 64K | 不支持 |
| `claude-haiku-4.5` | 200K | 64K | 不支持 |
| `auto` | 1M | 64K | 不支持 |

> 还可能包含 `deepseek-3.2`、`glm-5`、`minimax-m2.x`、`qwen3-coder-next` 等。

**模型名映射**：可直接用上面的 ID；也接受常见 Anthropic 名称（含 `opus` / `sonnet` / `haiku` 关键字会自动映射到对应系列）。其他名字原样交给后端：账号的模型列表暂时取不到时也按原名发送，此时 `auto` 解析不出具体模型，返回可重试的 503。

### effort（推理强度）
- 来源：请求体的 `output_config.effort`（Anthropic 原生字段）优先，其次 `reasoning_effort`（OpenAI 风格别名）。
- 档位：`low` / `medium` / `high` / `xhigh` / `max`（具体可用档位随模型而定）。
- **默认**：请求未指定时按该模型的**最高档**下发；请求指定了就用请求值，并 clamp 到该模型的可用档位。
- 不支持 effort 的模型（如 `claude-sonnet-4.5`、`auto`）不会下发该字段。

### 最大输出 tokens
- **不强制执行**：实测 Kiro 后端忽略 `max_tokens` 上限——即便下发 `max_tokens=1024`，模型仍会按需输出到自然结束（`stop_reason=end_turn`）。因此不要依赖 `max_tokens` 截断输出，`stop_reason` 也基本不会是 `max_tokens`。
- `/v1/responses` 不转发该字段（kiro-cli 的请求里没有它）。回退到 `GenerateAssistantResponse` 的账号按模型 schema（`[min, max]`）clamp 后下发到 `additionalModelRequestFields`；不支持该字段的模型不下发。

### 提示缓存（按会话）

`POST /v1/responses` 没有缓存断点，缓存由后端自动完成，作用域是会话（请求元数据里的 `kiro:conversation_id`，本服务为每个会话映射一个稳定值）：

- **同一会话里，之前发过的输入在后续请求中按折扣计费**，只有新增的部分（新的用户消息和模型输出）按全价。
- **换一个会话 ID 就全价**，哪怕内容一字不差。后端自己的 `prompt_cache_key` 字段不起作用。
- **缓存的是「之前某次请求的完整输入」这个前缀**：在历史后面追加新一轮能命中；改写了之前的轮次（比如压缩上下文之后）则要重新付全价。
- **存活至少 5.5 分钟**（`kimi-k3` 实测），更久没测。

只有部分模型有折扣。后端只回报 `kiro:credits`，不回报缓存命中数，下表是同一会话连续请求实测扣的 credits（约 6K tokens 的首轮输入，2026-12-09，经出站代理）：

| 模型 | 第 1 轮 | 第 2 轮 | 第 3 轮 | 第 2 轮 ÷ 第 1 轮 |
|---|---|---|---|---|
| `gpt-6-luna` | 0.0180 | 0.0019 | 0.0019 | 11% |
| `gpt-5.6-luna` | 0.0588 | 0.0064 | 0.0064 | 11% |
| `gpt-5.6-sol` | 0.4306 | 0.0463 | 0.0464 | 11% |
| `gpt-5.6-terra` | 0.2155 | 0.0234 | 0.0234 | 11% |
| `grok-4.7` | 0.1788 | 0.0482 | 0.0488 | 27% |
| `kimi-k3` | 0.2548 | 0.0371 | 0.0352 | 15% |
| `minimax-m2.1` | 0.0272 | 0.0270 | — | 99% |
| `minimax-m2.5` | 0.0465 | 0.0458 | — | 99% |
| `deepseek-3.2` | 0.0513 | 0.0513 | — | 100% |
| `glm-5` | 0.1054 | 0.1054 | — | 100% |
| `qwen3-coder-next` | 0.0128 | 0.0128 | — | 100% |

前六个模型的第 2、3 轮是在历史后面追加新一轮；后五个只测了同会话原样重发，记在「第 2 轮」一列。每轮费用里含模型输出的全价，所以比例高于输入本身的折扣：首轮放大到约 40K tokens 时，`kimi-k3` 从 1.30 降到 0.139（11%）。Claude 系列没测，手头账号的目录里没有。

所以多轮对话必须带上会话（见[功能特性](#功能特性)里的「会话亲和」），否则每个请求都是新会话，每一轮都为全部历史付全价。回退到 `GenerateAssistantResponse` 的账号走另一套机制：本服务把请求里的 `cache_control` 断点翻译成 `cachePoint`（`{"type":"default"}`）。

### 扩展思考（extended thinking / reasoning）
- Kiro 后端流式下发思考内容：`/v1/responses` 先发若干 `response.reasoning_text.delta`，再在 reasoning 项完成时（`response.output_item.done`）带回含 `signature` 的 `encrypted_content` 信封；回退通道 `GenerateAssistantResponse` 则是 `reasoningContentEvent`（先 `text` 分片，末尾一帧 `signature`）。本服务将其翻译为 Anthropic 的思考内容块：
  - 流式：`content_block_start {type:"thinking"}` → 若干 `thinking_delta` → 一个 `signature_delta` → `content_block_stop`，然后才是正文 `text` 块。
  - 非流式：`content` 数组里包含 `{"type":"thinking","thinking":"...","signature":"..."}`。
  - 被后端加密的推理映射为 `redacted_thinking` 块（`data` 字段）。
  - 签名在正文之后才下发的模型（2026-12-09 实测 `gpt-6-luna`）：先是一个不带 `signature_delta` 的 `thinking` 块，正文（或 `tool_use`）之后再来一个 `thinking_delta` 为 `...` 并带 `signature_delta` 的 `thinking` 块。
- **默认开启**：只要模型产出思考内容就透传（思考块按后端下发的顺序出现）。请求带 `thinking: {"type":"disabled"}` 时不下发思考块，并把 effort 降到该模型最低档；`thinking: {"type":"enabled", "budget_tokens": N}` 按开启处理（`budget_tokens` 会被接收但不映射为 effort 档位，Kiro 用的是 effort 而非 token 预算）。
- **多轮回传**：客户端把上一轮的 `thinking` / `redacted_thinking` 块（含 `signature`）放进 `messages` 历史时，会原样回传给后端（`/v1/responses` 下为 reasoning 项，`GenerateAssistantResponse` 下为 `assistantResponseMessage.reasoningContent`），以保持思考链连续。若后端判定签名失效（`THINKING_SIGNATURE_INVALID`，常见于上下文压缩后），会自动剥离历史里的推理内容并重试一次（仅对流开始前的 400 校验错误生效）。
  - **每个 assistant 轮次只回传一个 reasoning 项**（`reasoningText` 或 `redactedContent` 二选一），取该轮**最后一个带签名的思考块**（`thinking` 与 `signature` 都非空）或 `redacted_thinking` 块，与 kiro-cli 的封存规则一致。签名在正文之后才下发的模型会把签名放在第二个思考块里，客户端把两块原样回传时签名因此不会丢。整轮都没有带签名的思考块时才回传第一个思考块（无签名）；其余思考块丢弃，其正文 `text` 与 `tool_use` 仍保留。

### 图片
- 支持 user 消息中的图片：`png` / `jpeg` / `gif` / `webp`。
- Anthropic 的 `{"type":"image","source":{"type":"base64","media_type":"image/png","data":"..."}}` 在 `/v1/responses` 下映射为 `input_image` part（data URL），在 `GenerateAssistantResponse` 下映射为 Kiro 的 `images:[{"format":"png","source":{"bytes":"..."}}]`。
- **远程 URL 图片**：`{"type":"image","source":{"type":"url","url":"https://..."}}` 会在翻译前被下载并内联成 base64（Kiro 只接受内联字节）。下载走与其他出站请求相同的代理，并有多重护栏：仅允许 `http`/`https`、拒绝解析到环回/内网/链路本地地址的主机（SSRF 防护）、单张 15s 超时、10MB 上限、按响应 `Content-Type` 校验为上述四种图片类型之一。任一护栏不通过时该图片被跳过（下游留 `[unsupported image omitted]` 提示），不会中断整个请求。
- **`tool_result` 里的图片**：Kiro 的工具结果只带文本，所以图片会从 `tool_result` 里取出来，作为紧随工具输出的一条 user 图片消息下发（`/v1/responses` 下为 `input_image` part，`GenerateAssistantResponse` 下挂在该条 user 消息的 `images` 上），工具输出里留 `[image attached]` 占位。两种写法都认：Anthropic 的 `{"type":"image","source":{...}}` 与 AI SDK（ZCode）的扁平写法 `{"type":"image","data":"...","media_type":"image/png"}`。**只在当前轮、且模型支持图片输入时**下发：模型只收文本（`supportedInputTypes` 不含 `IMAGE`，如 `deepseek-3.2`、`glm-5`）时留 `[image omitted]`，否则后端会整单拒绝（`Model does not support image modality`）；该轮进入历史后同样替换为占位。线形与 kiro-cli 3.9.0 一致（2026-12-09 抓包）：它的 `read_file` 读图也是 `function_call_output` 只带一段文字描述，图片作为紧随其后的 user `input_image` 消息；区别在于 kiro-cli 会在同一会话的历史里继续回放图片，本服务按既有策略在历史里替换为占位。

---

## API 端点

以下端点在 **API 端口**（`--port`，默认 17890）上。管理页端点（账号/额度/模型）在独立的**管理端口**上，见上文「管理页」一节。

### `POST /v1/messages`
Anthropic Messages API。支持 `stream: true`（SSE：`message_start` / `content_block_start` / `content_block_delta` / `content_block_stop` / `message_delta` / `message_stop`；`content_block_delta` 涵盖 `text_delta` / `thinking_delta` / `signature_delta` / `input_json_delta`）与非流式聚合响应。支持 `system`、`messages`、`tools`、`tool_result`、`image`、`thinking`、`output_config.effort` / `reasoning_effort`，以及历史消息中的 `thinking` / `redacted_thinking` 块回传。

### `POST /v1/responses`
OpenAI Responses API 的**无状态子集**，面向 Codex CLI 等 Responses 客户端，与 Anthropic 的 `/v1/messages` 共享 `/v1` 命名空间（wire 路径互不相交），且共用账号池、failover 与 Kiro 翻译层。支持 `instructions`、`input`（字符串或 item 数组；item 的 `type` 可省略，即 OpenAI EasyInputMessage 形式）、`function` 工具与 `function_call` / `function_call_output` 历史回放、`input_image`、`reasoning.effort`、`max_output_tokens`；流式事件为 `response.created` → `output_item.added` / `*.delta` → `response.completed`。服务端工具（`web_search`、`file_search`、`code_interpreter`、`computer_use`、托管 `mcp` 等）在流开始前返回 400；接到 `/v1/responses` 的误配流量会提示改为 `…/v1`。`store:false` 与全量回放的做法即适配；`previous_response_id` 不支持。

会话亲和与 `/v1/messages` 同一套规则：请求头里的会话 ID，或请求体的 `prompt_cache_key`（Codex 与 omp 的 `openai-responses` 都会发），让同一对话落在同一账号并复用同一个 Kiro 会话 ID，后续轮次才能命中后端按会话划分的提示缓存；两者都没有时每个请求各算一个新会话。发固定 `prompt_cache_key` 的客户端（比如所有对话共用系统提示词的哈希）会被并到同一个账号和同一个 Kiro 会话上，这类客户端应改用会话头。

Codex CLI（`~/.codex/config.toml`）：

```toml
[model_providers.kiro]
name = "kiro"
base_url = "http://127.0.0.1:17890/v1"
wire_api = "responses"
env_key = "KIRO_API_KEY"   # 服务端设了 --api-key 时必配，否则可省略

# 建议：Codex 只对 ChatGPT 官方后端拉取模型元数据，第三方 provider 用内置启发式
# 猜上下文窗口；显式声明可获得准确的压缩阈值估算（不声明也能用）
model_context_window = 200000
```

omp（`~/.omp/agent/models.yml`）：

```yaml
providers:
  kiro:
    baseUrl: http://127.0.0.1:17890/v1
    api: openai-responses
    auth: none            # 服务端设了 --api-key 时改为 apiKey: <key 或环境变量名>
    models:
      - id: claude-opus-4.8
        name: Claude Opus via Kiro
        contextWindow: 200000
```

其他 OpenAI SDK / 脚本：`OPENAI_BASE_URL=http://127.0.0.1:17890/v1` 即可（注意 `/v1/models` 返回的是 Anthropic 形状，OpenAI 形状的模型发现不可用，请手写模型列表）。

### `GET /v1/models`
返回账号可用模型，每项包含：`id`、`type`、`display_name`、`created_at`、`max_input_tokens`、`max_tokens`、`capabilities.effort`（`supported` 及 `low/medium/high/xhigh/max`）。用池里任一账号查询；**账号池为空时不报错，返回内置的 fallback 静态模型列表**。

### `GET /health`
健康检查。

---

## 服务器部署（EC2 等）

在公网服务器上常驻运行时，核心原则：**API 默认只绑回环，管理页永远只绑回环且无鉴权**——别把这两个端口直接暴露到公网。绑非回环地址（如 `--host 0.0.0.0`）时**必须设 `--api-key`**，否则服务拒绝启动。

完整指南（安全模型、SSH 隧道用法、`install.sh` 一键部署与 systemd、故障排查）见 **[服务器部署文档](docs/Server-Deployment.md)**。

---

## 升级

`upgrade` 子命令从 GitHub Releases 拉取匹配当前平台（`GOOS`/`GOARCH`）的归档，校验 `checksums.txt` 的 SHA-256，解出二进制后**原地替换**正在运行的可执行文件（Windows 上先把旧 exe 重命名为 `.old`，下次启动清理）。

```bash
./kiro-anthropic upgrade --check            # 只检查是否有新版，不下载不替换
./kiro-anthropic upgrade                    # 交互确认后替换
./kiro-anthropic upgrade -y                 # 跳过确认
./kiro-anthropic upgrade --version v0.2.0   # 安装指定 tag（可降级/回滚）
```

| 参数 | 默认值 | 说明 |
|---|---|---|
| `--proxy` | 同 `serve` | GitHub API / 下载的出站代理；国内访问 GitHub 一般需要 |
| `--check` | `false` | 仅检查，不下载不安装 |
| `-y`, `--yes` | `false` | 跳过确认提示 |
| `--version` | latest | 指定 release tag（如 `v0.2.0`） |
| `--allow-unverified` | `false` | 即使缺少 `checksums.txt` 或未列出该资产也继续安装（不推荐） |

说明：
- 出站代理语义与 `serve` 完全一致：`--proxy` > `http(s)_proxy` 环境变量 > 内置默认 `http://127.0.0.1:7890`。GitHub 访问不通时按需设置 `--proxy none` 或可用代理。
- 若可执行文件位于需要 root 的目录（如 `/usr/local/bin`），替换会失败，请用 `sudo` 重试或手动替换。
- 可选设置 `GITHUB_TOKEN` 环境变量以提高 API 限流额度（未鉴权时 GitHub 有 60 次/小时限制）。
- 版本比较走语义化版本（semver）。`dev` / 本地 `go build` 产物无法判定高低，会提示"开发版"并要求确认。

---

## 代理说明

- 只有**出站**（本工具 → AWS / Kiro）走代理；本地监听（客户端 → `:17890`）不经过代理。
- 优先级：`--proxy` > `http(s)_proxy` 环境变量 > 内置默认 `http://127.0.0.1:7890`。
- 直连：`--proxy none`。
- 因此本机若全局设了 `http_proxy`，用 `curl` / 客户端访问本地服务时记得设 `no_proxy=127.0.0.1,localhost` 或 `curl --noproxy '*'`，否则本地请求会被塞进代理。

---

## 区域说明

没有全局区域参数。**每个账号的 region 在登录时确定，随账号一起存储**，请求该账号时用它拼出 `oidc.<region>.amazonaws.com`（OIDC 令牌刷新）以及 `runtime.<region>.kiro.dev`（推理）/ `management.<region>.kiro.dev`（模型/profile/额度）。

- 管理页 IdC 登录：region 就是你在「添加账号」时填入的 Region。

因此不同账号可以位于不同区域，互不影响。

---

## 限制

- **网络搜索不支持**：Anthropic 的 `web_search` 是服务端工具，而 Kiro 的 web 搜索是客户端工具、runtime 无对应服务端接口，无法直接映射（客户端会报 “web search not supported”）。`/v1/responses` 对这类服务端工具（`web_search` / `file_search` / `code_interpreter` / `computer_use` / 托管 `mcp` 等）在流开始前返回 400 并提示移除；omp 的 web_search 为客户端本地工具，不受影响。
- **图片**：支持 base64 与远程 `url`（URL 会下载后内联，受 SSRF/超时/大小/类型护栏约束，不通过则跳过并留 `[unsupported image omitted]` 提示）；`tool_result` 里的图片只在当前轮、且模型支持图片输入时下发（见[图片](#图片)）。`/v1/responses` 端点 `function_call_output` 里的 `input_image` 不做同样处理，仍按原样 JSON 文本下发。
- **采样参数**：`temperature` / `top_p` / `top_k` 不透传（Opus 4.7+ 本身也不支持）。
- **usage 为估算**：返回的 `input_tokens` / `output_tokens` 是基于字符数的粗略估算（非精确计费值）。Kiro 后端只提供上下文占用百分比与 credit 计费，不提供真实 token 计数，故无法返回精确值。
- **stop_reason**：取自 Kiro 结束事件的权威值（`/v1/responses` 的 `response.completed` / `response.incomplete`；回退通道为 `metadataEvent.stopReason`），映射为 Anthropic 的 `end_turn` / `tool_use` / `max_tokens`。由于后端不强制 `max_tokens`，`max_tokens` 实际极少出现。
- **工具调用标记泄漏**：个别模型（实测 `deepseek-3.2`）偶尔把工具调用的**起始标记**（`<｜DSML｜function_calls`、`<function_calls>`）当普通文本混进正文尾部，而真正的工具调用仍以结构化事件正常返回。本服务会自动剥离正文末尾这类残留标记（含跨帧拆分的情况），工具调用不受影响。仅做尾部标记剥离，不解析泄漏的 XML、不合成工具调用，因此不会误伤正文里合法出现的这类文本。

---

## 工作原理

```
Anthropic 客户端 ──/v1/messages──────────────►  kiro-anthropic  ──POST /v1/responses (SSE)──►  runtime.<region>.kiro.dev
OpenAI 客户端   ──/v1/responses─────────►  (本地 :17890)      (与 kiro-cli 同一条通道, 走出站代理)
   (Claude Code / Codex / omp)
```

- 鉴权：所有请求都从**账号池**取账号；池由管理页 IdC 登录填充。每个账号自带 `region` / `profileArn`，后台自动用 SSO-OIDC `CreateToken` 刷新保活。池为空时 `/v1/messages` 返回 **503**（提示去管理页登录）。
- 会话：有效 `x-claude-code-session-id` 同时驱动账号 rendezvous affinity 和进程内 Kiro `conversationId` UUID 映射；一次入站请求的所有物理发送复用同一个 ID。
- 推理：`GetFeatureConfiguration` 里 `create_response_api` 已生效的账号走 `POST https://runtime.<region>.kiro.dev/v1/responses`（`CreateResponse`，与 kiro-cli 相同的请求，SSE 事件流），其余账号回退到 `KiroRuntimeService.GenerateAssistantResponse`（AWS 事件流）——与 kiro-cli 自己的分流规则一致，开关查询失败时也回退。结果再翻译回 Anthropic 的 SSE / JSON；`<region>` 取自被选中账号自身的记录。
- 模型与 profile：通过 `https://management.<region>.kiro.dev` 的 `ListAvailableModels` / `ListAvailableProfiles` / `GetUsageLimits` 获取。

---

## 与 kiro-cli 版本对齐

本项目的线协议（请求结构、事件流、模型/额度控制面）以官方 **kiro-cli** 为参照客户端。对齐记录：

| 日期 | kiro-cli 版本 | 说明 |
|---|---|---|
| 2026-09-01 | **2.20.1**（Homebrew cask `kiro-cli`） | 首次系统性对齐 |
| 2026-09-16 | **2.21.4**（`/Applications/Kiro CLI.app`） | UA 模板逐字未变（`KAS/` 空、无 `os/` 段），仅版本号对齐；2.21.4 新增的 `clientCacheConfig` / `InvokeMCP` / `x-amzn-kiro-profile-arn` / 社交刷新端点（`prod.<region>.auth.desktop.kiro.dev/refreshToken`）本版均未采用 |
| 2026-12-07 | **3.8.2**（Homebrew cask，引擎 KAS 0.66.145） | 首次用 mitmproxy 抓真实请求并全面切换：推理改走 `POST /v1/responses`（`CreateResponse`），按账号的 `GetFeatureConfiguration` 自动分流，未开通的账号回退 `GenerateAssistantResponse`；身份面按请求类别分三组逐字对齐（见下表）；请求体 `origin` 改为 `KIRO_CLI`；SSO-OIDC 改发 Rust SDK 的 UA 与请求头，`clientName` 改为 `Kiro CLI`；模型请求、控制面与 SSO-OIDC 一律 HTTP/1.1 |
| 2026-12-09 | **3.9.0**（Homebrew cask，引擎 KAS 0.66.153） | 仅版本号对齐：UA 模板与其余请求头逐字未变，只有 `KiroCLI/`、`KAS/`、`md/appVersion-` 三段随版本走（Node 22.23.4、`lang/rust/1.94.1` 未变）；同机重抓一次非交互式模型请求，`GetFeatureConfiguration`、控制面与 `POST /v1/responses` 的请求体形状、SSE 事件均不变。引擎在会话首个模型请求前重取开关的行为变化见下方「开关重取」。3.9.0 新增的企业推理网关响应 attestation（仅当企业用 `gatewayStatus` / `gatewayUrl` 把模型流量强制经自建网关转发时生效）与 `ListNotifications`（`in_app_notifications` 实验）本版均未采用 |

对齐方式：身份面以 **mitmproxy 抓真实请求**为准（kiro-cli 遵循 `HTTPS_PROXY`；让 Node 侧用 `NODE_EXTRA_CA_CERTS`、Rust 侧用 `SSL_CERT_FILE` 信任抓包 CA 即可解密），线协议从二进制提取：smithy 客户端模型用 `strings` 即可（Rust 编译保留了 wire 字段名）；引擎 JS 以 zstd 帧内嵌（扫描魔数 `28 b5 2f fd` 后 `zstd -dc`），`CreateResponse` 的请求体拼装与 SSE 事件转换（`buildCreateResponseRequest` / `toResponsesInputMessages` / `buildDocumentParts` 及流事件的 switch）都在其中。新旧两版对比时，旧版安装包可按版本号从 cask 的下载地址取回（`https://desktop-release.q.us-east-1.amazonaws.com/<版本>/kirocli-universal-darwin.zip`）；两份引擎 JS 解析成 AST 后按 `a(fn,"name")` 标签逐个比对函数体（短标识符归一化），字符串字面量的差集则用来发现新增的协议 token。核对以下要点；版本升级后建议重跑一遍：

### 客户端身份面清单（改动必须逐一核对，缺一不可）

客户端身份不是一个字符串，而是**一组必须互相自洽的表面**。本项目曾因只改了其中一个面、且用了未经发点验证的字符串而错了一版（详见下方教训）：

| 身份面 | 当前值（3.9.0，2026-12-09 抓包；SSO-OIDC 一行仍是 2026-12-07 的 3.8.2 抓包） | 代码位置 |
|---|---|---|
| 模型请求 `POST /v1/responses` 的 `User-Agent` | `KiroCLI/3.9.0 KAS/0.66.153 os/<平台> md/appVersion-3.9.0 app/AmazonQ-For-CLI acp-client/kiro-cli-non-interactive`。`<平台>` 为 `macos` / `linux` / `windows`；交互式启动是 `os/darwin` 和 `acp-client/kiro-cli` | `kiroheaders.go` `kiroUserAgent` |
| 模型请求其余头 | `Content-Type: application/json`、`x-amzn-kiro-origin: KIRO_CLI`、`x-amzn-codewhisperer-optout: true`、`x-amzn-kiro-profile: <profileArn>`、`Authorization`、`x-amzn-kiro-attempt: 1;max=3`、`x-amzn-kiro-fallback: 0;max=0`；HTTP/1.1 + `Connection: close`，无 `Accept-Encoding`，无任何 SDK 头 | `kiroheaders.go` `applyKiroModelHeaders` |
| 控制面与回退通道（JS SDK） | `User-Agent: aws-sdk-js/1.0.0 ua/2.1 os/<os>#<内核版本> lang/js md/nodejs#22.23.4 api/<service>#1.0.0 m/N,E <app>`、`x-amz-user-agent: aws-sdk-js/1.0.0 <app>`、`amz-sdk-invocation-id`、`amz-sdk-request: attempt=1; max=N`。控制面 `<service>` 为 `kirocontrolplanebearer`，回退通道为 `kiroruntime`（其 `<app>` 各段用 `-` 连接）。不带 `x-amzn-codewhisperer-optout` | `kiroheaders.go` `kiroSDKClient` / `applyKiroSDKHeaders` |
| 回退通道的 `x-amzn-kiro-agent-mode` | body 里的 `agentMode` 同时以该头发送（kiro-cli 的 SDK 绑定如此，2026-12-07 实测接受）。模型请求没有这个头 | `kiro.go` `sendGenerateAssistantResponse` |
| 协议版本 | 模型请求、控制面与 SSO-OIDC 走 HTTP/1.1（抓包所见）。回退通道 `GenerateAssistantResponse` 是有意的偏离：走 HTTP/2 并在静默 30s 后发 PING——该通道后端不发保活帧，HTTP/1.1 下长时间的静默会被中间代理/网关在响应中途重置（`/v1/responses` 自带 keep-alive 事件，无此问题）；kiro-cli v3 本身不使用这个操作 | `httpclient.go` `newHTTPClient` / `newLegacyHTTPClient` |
| SSO-OIDC（Rust SDK） | `User-Agent` 与 `x-amz-user-agent` 均为 `aws-sdk-rust/1.6.0 ua/2.1 api/ssooidc/1.100.0 os/<平台> lang/rust/1.94.1 m/E,N app/AmazonQ-For-CLI`；另有 `accept: */*`、`accept-encoding: gzip`、`amz-sdk-request: attempt=1; max=3`、`amz-sdk-invocation-id`。3.9.0 的二进制里 Rust SDK 依赖版本相同，`lang/rust/1.94.1` 也见于其 Rust 半发出的控制面请求 | `kiroheaders.go` `kiroOIDCUserAgent` / `applyKiroOIDCHeaders`，`login.go` `postOIDC` |
| `origin` | 请求体里一律 `KIRO_CLI` | `kiroheaders.go` `kiroOrigin` |
| IdC `RegisterClient` | `clientName: "Kiro CLI"`；scopes 为 kiro-cli 注册的三项（`completions` / `analysis` / `conversations`） | `login.go` |

与 kiro-cli 仍有意的差别：

- 请求头顺序，以及 `Host` / `Content-Length` / `Connection` 的大小写由 net/http 决定（Node、Rust 客户端各不相同）；JS SDK 那组请求的 `User-Agent` 首字母大写（Node 发小写），否则 net/http 会再补一个自己的默认 UA。
- `GetUsageLimits` 的 body 多带 `isEmailRequired: true`（kiro-cli 不发），管理页靠它按邮箱列出账号。
- `RegisterClient` 走的是管理页的 authorization_code + PKCE（回环回调），所以带 `grantTypes` / `redirectUris` / `issuerUrl`；kiro-cli 的 PKCE 注册体没能抓到（它的登录走托管 auth portal），上表的 `clientName` 与 scopes 取自 3.8.2 二进制的设备码注册，3.9.0 未重新核对。
- `kiro:agent_continuation_id` 按会话与当前 run 确定性推导（kiro-cli 为随机值），重试可复现。
- `tool_result` 的 `is_error` 在 `/v1/responses` 下表示为 `Error: ` 文本前缀（该接口的工具结果没有状态字段）。

### 教训（2026-09-01，v0.24.0 曾写错）

1. **二进制里提取到字符串 ≠ 确认了它的用途**。`kiro-cli/2.20.1` 这个字符串属于 MCP oauth 工具模块，不是后端请求的 UA 构造点；真正的模板是 `KiroCLI/… KAS/ md/appVersion-… app/AmazonQ-For-CLI`（2.x 的形态，3.8.2 起见上表）。**必须沿着调用点（邻近的模块路径字符串、header 构造函数）确认发点**，而不是取"第一个长得像的"。
2. **身份各面必须同一批改、一起验**。UA 改成 kiro-cli 而 SSO `clientName` 仍报 "Kiro IDE"，两个表面互相矛盾，比任何一个单独错误都更显眼。
3. **"实测能用"只证明没被拒，不证明伪装成立**。后端多半不会拒绝一个陌生的身份面——它只是悄悄给你另一套配置（见第 5 条）。对齐的目标是日志里不可分辨，这只能靠逐字比对发点，不能靠 200 响应。
4. 版本升级时的最小动作：用 mitmproxy 重抓一次真实请求，逐条 diff 上表各面的值 + UA 模板整体，再跑一次 README 记录的实测清单。
5. **后端确实按客户端身份下发实验**（2026-12-07 实测）。同一个 `GetFeatureConfiguration` 请求，只因为多带了一个 `User-Agent: Go-http-client/1.1`（net/http 没找到规范大小写的 UA 时会自己补一个），返回的配置就从 19 项缩成 4 项，`create_response_api` 整个消失。身份面对不对，看的不是请求有没有被拒，而是拿到的实验配置一不一样。

### 协议面核对清单

- **运行时（默认通道）**：`runtime.<region>.kiro.dev/v1/responses`（`CreateResponse`，JSON 请求 + SSE 响应，2026-12-07、2026-12-09 抓包，形状见 `create_response.go`）。body 成员 `model` / `input` / `tools` / `stream` / `origin` / `profileArn` / `metadata`（`kiro:agent_mode`、`kiro:mode_identifier`、`kiro:conversation_id`（`sess_` 前缀）、`kiro:root_conversation_id`、`kiro:agent_continuation_id`）/ `reasoning.effort`；事件 `response.output_text.delta`、`response.reasoning_text.delta`、`response.output_item.added|done`（`function_call` / `reasoning`）、`response.function_call_arguments.delta|done`、`response.completed|incomplete`、`error` / `response.failed`，以 `data: [DONE]` 收尾。
- **分流开关**：`KiroRuntimeService.GetFeatureConfiguration`，`configuration` 的键是 `sha256("kiro-feature-config-key-salt-3e9b1d7a" + 实验名)`；`create_response_api` 的值为 `create_response` 即走默认通道（引擎同时看 `create_response_api_auxiliary`，本服务不区分主/辅请求）。同一响应里 `vibe_to_default_v2_routing_enabled` 为 true 时，默认模式的请求标 `default-v2`（`kiro:agent_mode` / `kiro:mode_identifier`），否则用 `--agent-mode` 的值。
- **开关重取**（3.9.0 起）：开关尚未取到时，引擎会在会话的首个模型请求前无视失败退避再取一次 `GetFeatureConfiguration`，每个退避周期至多一次；本服务同样处理。
- **运行时（回退通道）**：`runtime.<region>.kiro.dev` + `X-Amz-Target: KiroRuntimeService.GenerateAssistantResponse`；请求成员 `conversationState` / `profileArn` / `additionalModelRequestFields` / `agentMode`，`userInputMessage` 成员 `content` / `modelId` / `origin` / `userInputMessageContext` / `images` / `documents` / `cachePoint`（2026-12-07 实测接受）。
- **控制面**：`management.<region>.kiro.dev` 的 AWS JSON 操作 `KiroControlPlaneBearerService.ListAvailableModels` / `GetUsageLimits` 与 `AmazonCodeWhispererService.ListAvailableProfiles`（2026-12-07 实测）。`ListAvailableModels` 响应含顶层 `defaultModel`，**真实线形为对象 `{"modelId":"auto"}`**，解析兼容裸字符串；并可能携带 `nextToken` 分页——本服务已实现跟随，上限 8 页。`GetUsageLimits` 的 CREDIT 条目带 `bonuses` / `addOnMetadata` 成员，宽松解析：形状意外时置空而不是让整个额度解码失败。
- **已知差异**：模型按**出口**个性化。模型目录因出口而异——同一账号经代理与直连拿到的列表可能不同（无 Claude → 有 Claude）；模型能否被后端接受也取决于出口——2026-12-09 实测同一账号的同一请求，`gpt-5.6-*` 直连返回 404 `Invalid model ID`，经出站代理则正常。排查"模型缺失"或"Invalid model ID"问题时先确认出口路径。

注意：模型列表按账号/出口实时变化，代码中不注入任何静态模型；`fallbackModels` 仅在账号池完全无法获取列表时兜底 `/v1/models`。

---

## 构建

```bash
# 本机构建
go build -o kiro-anthropic .

# 跨平台打包（产物 + 校验和输出到 dist/）
./build.sh
./build.sh --help          # 查看用法、平台矩阵、环境变量
VERSION=1.0.0 ./build.sh   # 打版本号进二进制
```

默认平台矩阵：`darwin/amd64`、`darwin/arm64`、`linux/amd64`、`linux/arm64`、`linux/386`、`windows/amd64`、`windows/arm64`。

---

## 目录结构

```
main.go          CLI 入口（cobra）、参数、代理解析、启动
httpclient.go    出站 HTTP 客户端（代理感知；默认 HTTP/1.1，回退通道 HTTP/2 + PING 保活）
kiroheaders.go   客户端身份：kiro-cli 3.9.0 的 UA 与请求头，按请求类别分三组
selector.go      额度分层选号、round-robin / session rendezvous affinity、lease 复核
conversation_registry.go  Claude Code session → conversation UUID 内存映射与 TTL 清理
eventstream.go   AWS vnd.amazon.eventstream 解码（基于 smithy-go），回退通道使用
kiro.go          Kiro 客户端：按账号分流、回退通道（GenerateAssistantResponse）、模型列表、账号额度（GetUsageLimits）
create_response.go  默认通道 CreateResponse（POST /v1/responses）：请求体、SSE 解码、错误分类、账号开关（GetFeatureConfiguration）
anthropic.go     Anthropic 类型、模型映射、请求翻译、SSE 组装
server.go        HTTP 服务与各端点、结构化访问日志（slog）
admin.go         管理页（仅本机）：路由、回环 + Host 校验、账号卡片/额度/模型聚合 JSON、登录/账号端点
admin.html       管理页前端（内嵌，go:embed）
login.go         企业 IdC 登录（authorization_code + PKCE）、账号令牌刷新
accounts.go      账号池凭据存储（JSON 持久化、原子写、脱敏视图）
refresher.go     后台定期刷新账号池令牌
listen.go        监听辅助：端口被占用时自动 +1 重试
upgrade.go       从 GitHub Release 自更新（minio/selfupdate + semver）
build.sh         跨平台构建脚本
install.sh       Linux/systemd 一键安装脚本（下载 release + 建服务）
```

---

## 😸 觉得好用？

那就赏我一杯咖啡吧 ☕

你的支持 = 我的多巴胺 = 更多奇怪的想法变成代码。

<table>
  <tr>
    <td align="center">
      <img src=".github/sponsor-qr.png" width="200" alt="爱发电打赏二维码" /><br/>
      <sub>微信 / 支付宝 扫码打赏</sub>
    </td>
    <td align="center" valign="middle">
      <a href="https://www.ifdian.net/item/db69bdce79e911f19e2f52540025c377"><strong>爱发电 打赏页 →</strong></a>
    </td>
  </tr>
</table>
