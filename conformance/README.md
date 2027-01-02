# 协议层三方对拍（conformance）

本目录是 **Octopus 协议层三段式（v2.8.15 起）** 的对拍基建，使用同一份请求或响应样本
分别穿过三个独立实现。请求样本比较各自产出的上游请求体，响应样本比较客户端响应 JSON 或按顺序排列的 SSE 事件与 data（三方差分）。

| 角色 | 实现 | 形态 | 许可 |
| --- | --- | --- | --- |
| 被测方（ours） | 本仓库 `internal/transformer`（入站解析 + 出站序列化） | 测试内直接调用 | AGPL-3.0 |
| 主裁判 | [looplj/axonhub](https://github.com/looplj/axonhub) `llm` 模块 | 独立 Go module，测试期库依赖 | Apache-2.0 |
| 次裁判 | [router-for-me/CLIProxyAPI](https://github.com/router-for-me/CLIProxyAPI) `sdk/translator` | 独立 Go module，官方 SDK 入口 | MIT |

两位裁判都是**纯转换库**：不联网、不需要凭据（只使用占位 base URL 与 key），
因此可以在 CI 里离线对拍。

## 目录结构

```
conformance/
  README.md                 本文件
  deviations.json           偏差登记簿（未登记差异 = CI 红）
  samples/*.json            黄金样本（request 与限定的 response 方向）
  oracle-axonhub/           主裁判 CLI（stdin/stdout JSON）
  oracle-cliproxyapi/       次裁判 CLI（stdin/stdout JSON）
internal/conformance/       harness（纯 *_test.go + 一个占位 doc.go）
docs/conformance/audit/     四源经验审计笔记（new-api / higress / CLIProxyAPI / sub2api）
```

## 样本词汇表

- 入站：`openai_chat` / `openai_responses` / `anthropic`（本期），`gemini`（保留）
- 出站：`chat` / `responses` / `anthropic` / `gemini`
- 一期矩阵：入站 {openai_chat, openai_responses, anthropic} × 出站 {chat,
  responses, anthropic, gemini}，每格至少一个 baseline 样本；场景样本覆盖
  8 类真实缺陷（工具结果图片、尾随 reasoning、多 assistant 分隔、system/developer
  角色、多轮 reasoning、文本形式工具调用、thinking signature 线形状，以及并行工具配对的正常、孤儿 `function_call_output` 和悬空 `function_call` 场景）。

样本字段：`id`（= 文件名）、`class`、`side`（request/response）、`inbound`、
`outbound`、`model`、`stream`、`source`（出处：issue / test / baseline / synthetic）、
`request`（客户端请求体）。`side=response` 的样本标注 `phase: 2`，非流式响应体放在
`upstream_response`，流式响应按顺序放在 `upstream_stream`，每帧可附带可选 `event` 名，`data` 可为 JSON 值或字符串（用于 `[DONE]`）。当前执行 OpenAI Chat 上游 → OpenAI Chat、Anthropic Messages 与 OpenAI Responses 客户端，以及 Anthropic Messages 上游 → OpenAI Responses 客户端的合成非流和 SSE 响应样本。Anthropic Messages → OpenAI Responses 新增普通文本非流及 SSE 样本，覆盖分块 assistant text、end_turn 终态与 usage。Chat → Chat 并行工具样本覆盖两个工具调用交错参数、`tool_calls` 终止帧、usage 帧和 `[DONE]`。 Chat → Chat 非流 multi-choice 样本覆盖两个 choice 的 index、正文、各自 finish_reason 与响应级 usage。 Chat → Anthropic non-stream 基线覆盖 assistant text、stop 终态和 usage。 Chat → Anthropic non-stream tool 样本覆盖单个 `tool_calls`、`tool_use` 终态和 usage。Chat → Anthropic non-stream multi-tool 样本覆盖两个有序 `tool_calls`、各自独立的 `tool_use` 输入、`tool_use` 终态和 usage。Chat → Anthropic non-stream length 样本覆盖 `finish_reason=length`、部分正文、usage 与 `stop_reason=max_tokens`。Chat → Anthropic thinking/tool 样本覆盖 thinking、文本和一个工具块；新增多工具流样本覆盖两个交错参数分片工具调用、终态和独立 usage 尾帧。转换器会将首个工具调用之后的内容缓冲到终态，在首个工具块位置按工具 index 升序输出并保留完整参数，避免交错参数落到错误工具。Chat → Anthropic cached-usage 样本按 Chat `include_usage` 契约使用 `choices: []` 的终帧 usage，紧接 `[DONE]`，核对 `prompt_tokens_details.cached_tokens` 到 `cache_read_input_tokens` / `input_tokens` 的拆分。 Chat → Anthropic cached-usage 非流样本以同一 usage 结构核对非流响应中的 `cache_read_input_tokens` / `input_tokens` 拆分。Chat → Anthropic SSE refusal 样本覆盖 `delta.refusal` 与 `content_filter` 终态，Octopus 输出 refusal 文本与 `stop_reason=refusal`；两份 oracle 的合成结果省略 refusal 文本并输出 `end_turn`，差异路径按 CI artifact 登记。Chat → Anthropic 非流 refusal 样本覆盖 `message.refusal`、`content_filter` 终态与 usage；Octopus 和两份 oracle 的输出差异以该样本 exact-head CI artifact 实测为准。上游没有 category/explanation，因此不补造 `stop_details`。Chat → Responses 非流文本样本覆盖普通 assistant text、completed 终态和响应级 usage。Chat → Responses 非流 length 样本覆盖 `finish_reason=length`、部分正文、usage 与 Responses `incomplete/max_tokens` 终态。Chat → Responses SSE 普通文本样本覆盖分块 `delta.content`、`finish_reason=stop`、独立 usage tail 与 `[DONE]`。 Chat → Responses SSE length 样本覆盖 `finish_reason=length`、部分正文、独立 usage tail、`response.incomplete/max_tokens` 与 `[DONE]`。Chat → Responses SSE refusal/filter 样本覆盖 `delta.refusal` 与 `finish_reason=content_filter`，并核对 Responses refusal delta 与 `response.incomplete` / `incomplete_details.reason=content_filter` 终态并存。Chat → Responses 非流 refusal/filter 样本覆盖 `message.refusal` 与 `finish_reason=content_filter`，并核对 Responses refusal output item、`incomplete/content_filter` 终态及 usage。Chat → Responses 非流 multi-choice 样本使用合法 Responses request，并以合成 Chat 回包检查两个上游 choice 的输出顺序、各自正文、共同 stop 终态和响应级 usage；request 不含 `n` 字段。Chat→Anthropic SSE length 样本覆盖部分正文、`finish_reason=length`、独立 usage 尾帧、`stop_reason=max_tokens` 与 `[DONE]`。其余未列举的 phase-2 响应样本仍保持登记状态。

## 运行方式

CI：`conformance-oracle` job 先构建两个 oracle 二进制，再运行

```
go test -count=1 -v ./internal/conformance/...
```

环境变量：

- `CONFORMANCE_ORACLE_AXONHUB`：主裁判二进制路径（缺省则跳过该裁判）
- `CONFORMANCE_ORACLE_CLIPROXYAPI`：次裁判二进制路径（缺省则跳过）
- `CONFORMANCE_REPORT`：完整对照报告输出路径（CI 作为 artifact 上传）

常规 `build-and-test` job 也会运行本测试，但**不提供 oracle**：此时只复现我方
当前行为并写日志，不会因未登记差异失败。

> Windows 本机提示：该测试会拉起含 tiktoken 词表的转换链，历史上曾在 Windows
> 触发杀软误报（详见 AGENTS.md）。本机只做 `go build` / `go vet`，执行一律在
> Linux CI。

## 差异判定与登记簿

- 双方都成功：非流式响应对规范化 JSON（键排序、数字按值比较）做深度 diff。流式响应按顺序比较 SSE 事件名与规范化 data JSON，并保留终止帧差异。路径使用 JSON Pointer 风格；请求方向还比较 `METHOD path` 端点。任何差异都需要在 `deviations.json` 登记为 `outcome=diff` 并列出精确 `diff_paths`，否则 CI 红。
- 一方失败：按 `ours_error_oracle_ok` / `ours_ok_oracle_error` / `both_error` 登记（错误文案不比较）。
- oracle 缺该方向转换器：登记 `outcome=unsupported`。截至 2026-12-31，CLIProxyAPI 在 `deviations.json` 中有 5 个样本级 unsupported 条目：Claude→Claude 请求转换缺失（`baseline-anthropic-to-anthropic`、`scenario-thinking-budget-vs-max-tokens`），以及 X→OpenAI Responses 请求转换缺失（`baseline-anthropic-to-responses`、`baseline-chat-to-responses`、`baseline-responses-to-responses`）。Chat Completions 上游→OpenAI Responses 客户端的非流与流式响应转换均由合成 CI fixture 实测为可执行；差异逐样本登记在 `deviations.json`，其中工具流样本有 AxonHub 15 项/CLIProxyAPI 32 项，普通文本流样本有 AxonHub 25 项/CLIProxyAPI 44 项。这些 unsupported 条目表示裁判能力边界，不表示 Octopus 失败。
- `outcome=pending` 已不再是有效值。未登记差异或未知 outcome 会使 CI 失败。若当前已无差异，旧 `outcome=diff` 条目会标记为 `stale` 并写入测试日志，单独不会使 CI 失败；仍有差异时，登记的 `diff_paths` 与 `endpoint_diff` 必须和当前观测精确一致，多登记的旧差异与漏登记的新差异都会使 CI 失败。

校准流程：CI 跑红 → 下载 artifact `conformance-report.json` → 用其中
`diff[].path|kind` 生成登记条目 → 重推分支 → 绿。

## 与路由会话（01a13ac8）的协作边界

本目录（`conformance/`、`internal/conformance/`、`docs/conformance/`）为**纯新增
目录**，与路由/调度改动零冲突。第二阶段「逐条修复」开始触碰 `internal/transformer`
与 `internal/relay` 时遵循：

1. `internal/relay/relay.go` 主干归路由会话，协议修复一律「独立文件 + 单点接线」
   （v2.8.13 `usage_estimate.go` 模式）；
2. 每个 PR 前 rebase `ci/master`，小步合并；
3. i18n 文案只追加不重排；
4. 协议层只依赖既有 `Inbound`/`Outbound` 接口；路由侧若需改 relay 主干签名，
   先在对拍会话同步。

## 许可与出处

- CLIProxyAPI（MIT）：以 Go module 依赖方式引入（`github.com/router-for-me/CLIProxyAPI/v8 v8.0.29`，`sdk/translator` + `sdk/translator/builtin` 官方 SDK 入口），保留其版权与许可声明。
- AxonHub（Apache-2.0）：以 Go module 依赖方式引入（`github.com/looplj/axonhub/llm v0.0.0-20261014175143-1c695ac32a9a`，`llm/transformer/...`），保留 NOTICE/版权声明。
- 两个 oracle 均为**测试期依赖**，不进入生产构建。
