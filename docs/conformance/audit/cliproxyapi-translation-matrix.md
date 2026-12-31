# 审计：CLIProxyAPI 转换矩阵与 thinking 映射（协议层三段式 v2.8.15）

- 源：`router-for-me/CLIProxyAPI` @ `5fc580b1`（v8.0.29，MIT），本地只读副本 `_diagnostics/routing-research/repos/CLIProxyAPI/`
- 审计范围：`sdk/translator`（对拍所用的官方 SDK 入口）、`internal/translator/*/init.go`（注册矩阵）、`internal/thinking/*`（thinking 归一化）
- 角色：我们的**次裁判**（纯函数、无网络、无认证；`conformance/oracle-cliproxyapi` 以独立 module 引用）

## 结论摘要

1. 矩阵是「注册制」：`Registry.requests[from][to]` / `Registry.responses[from][to]` 两张表，无注册时请求侧回退原报文（只归一 model 字段）；响应侧按对应的注册能力判定是否 unsupported。请求方向以 `HasRequestTransformer` 识别。到 2026-12-31，`deviations.json` 登记 5 条样本级 unsupported，分别对应 Claude→Claude 与 X→OpenAI Responses 请求转换能力边界；Chat Completions 上游→OpenAI Responses 客户端的非流与流式响应均由合成 fixture 实测可转换，具体字段差异另行登记。
2. 同协议对：OpenAI→OpenAI 与 Gemini→Gemini 有注册（Gemini 的用于归一化非法 role）；**Claude→Claude 没有**（其设计选择：同协议不再序列化）。
3. `X→OpenaiResponse` 仅 `Interactions→OpenaiResponse` 有请求侧转换器；`openai/openai/responses` 的请求转换方向为 OpenaiResponse→OpenAI chat。该注册项同时提供 Chat Completions 上游→OpenAI Responses 客户端的非流与流式响应转换器，响应能力查询按客户端格式、上游格式查注册表；`claude/openai/responses` 只有响应侧转换（请求侧 nil，配合别的路径使用）。
4. thinking 子系统明显比我们现有实现更「**集中**」：所有 provider 的 thinking 配置抽取/校验/钳制走同一条流水线（`ApplyThinking`），并引入 **模型名后缀** 语法与 **每模型能力表**（levels/min/max）。
5. 值得吸收的：thinking level↔budget 表（比我们 anthropic 出站的固定表更细）、每模型钳制、后缀语法（可选）、`includeThoughts` 的显式化。
6. 明确不吸收：把未知模型一律「当用户自定义模型、交给上游校验」（我们没有 per-model 能力表，贸然透传会把 400 留给用户）；对 Claude `system`/`tool_calls` 的表示取舍（差异见 deviations.json 对应条目）。

## 差距清单

### 1. thinking level↔budget 的标准表与阈值化换算 [fix-p2]

- 样本/出处：`internal/thinking/convert.go`
- 源行为：
  - `levelToBudgetMap`：`none→0`、`auto→-1`、`minimal→512`、`low→1024`、`medium→8192`、`high→24576`、`xhigh→32768`、`max→128000`；
  - `ConvertBudgetToLevel` 用阈值分段回映（1–512→minimal，513–1024→low，1025–8192→medium，8193–24576→high，>24576→xhigh）；
  - `MapToClaudeEffort`：`minimal→low`，`low/medium/high` 原样，`xhigh/max→max(不支持则high)`，`auto→high`。
- 当前行为（我们，v2.9.2 fix-p2 C-1 之前）：`internal/transformer/outbound/anthropic/messages.go:getThinkingBudget` 固定表（low=1024/medium=8192/high=32768/xhigh=65536/max=128000）；Gemini 出站有独立家族表（`outbound/gemini/budget.go`，含逐家族钳制）。
- 目标行为：把「effort↔budget」收敛为一张共享表（或以我们的家族表为准，把 anthropic/其他出站对齐），避免各出站各写一套导致同一请求跨出站换算不一致。
- 优先级：P2（无已知线上缺陷；统一化收益是长期一致性）。
- triage：**已修（C-1）**——v2.9.2 fix-p2：
  - 新增 `internal/transformer/thinking/levels.go`（单一表 + `NormalizeEffort`/`EffortToBudget`/`BudgetToEffort`），Anthropic 与 Gemini 出站改用它；取值对齐本审计记录的 `levelToBudgetMap`。
  - Anthropic 出站 high 32768→24576、xhigh 65536→32768；入站 budget→effort 阈值改为 512/1024/8192/24576，并删除死表 `defaultReasoningEffortMapping`（新增 `xhigh`/`max` 识别）。
  - Gemini 出站 medium 4096→8192；`xhigh`/`max` 原先在 3.x 上静默退化成「动态」，现落 high（Gemini 无更高档），2.5 系保留 `minimal→0` 家族语义。
  - 顺带修 Claude adaptive：`output_config.effort` 只接受 `max/xhigh/high/medium/low`，客户端发 `minimal` 会被上游 400；现按本审计 `MapToClaudeEffort` 口径映射 low。
  - 对拍样本 `scenario-thinking-effort-minimal`（run 38771078827 校准）：我方与 axonhub 逐字段一致（adaptive + effort=low），CLIProxyAPI 走 enabled+budget_tokens=512——**换算结论一致，只是表达风格不同**（登记 no-change）。

### 2. thinking budget 与 max_tokens 的联动钳制 [fix-p1]

- 样本/出处：`internal/thinking/validate.go`（校验/钳制）、`kimi_max_clamp_repro_test.go`；对照 new-api 的 `claude_budget_adjusted` / `claude_max_tokens_raised` 诊断（见 `newapi-claude-gemini.md`）
- 源行为：按目标模型能力（`ModelInfo.Thinking` 的 levels/min/max）校验并钳制 budget/level；不支持 thinking 的模型直接剥离配置；未知模型透传给上游校验。
- 修复前行为（我们，v2.9.1 之前）：anthropic 出站 `getThinkingBudget` 只做 effort→budget 映射，**不检查 `budget_tokens < max_tokens` 也不检查 `≥1024`**；用户传 `thinking.budget_tokens ≥ max_tokens` 时会把 400 直接透传。
- 目标行为：出站前置钳制——`budget` 下限 1024、`budget ≤ max_tokens-1`（必要时抬高 max_tokens），并留痕（对齐 new-api 的诊断码思路）。
- 优先级：P1（真实 400 类缺陷，且我们已有 `thinking.budget_tokens` 与 `max_tokens` 相关的历史反馈）。
- triage：**已修**——v2.9.1 fix-p1：`internal/transformer/outbound/anthropic/thinking_budget.go`（纯函数 `clampThinkingBudget`，口径对齐 new-api relaykit：max_tokens ≤1024 时抬到 `max(1280, budget+1)`，否则 budget 下限 1024 且 ≥max_tokens 时降到 `max_tokens-1`；调整时 `log.Warnf` 留痕）+ 单测（含 new-api 三条既有用例）+ 样本 `scenario-thinking-budget-vs-max-tokens`（anthropic→anthropic 三方对拍）。

### 3. 模型名后缀语法（请求级覆写 thinking） [fix-p2]

- 样本/出处：`internal/thinking/suffix.go`（`model(value)`，如 `claude-sonnet-4-5(16384)`、`gpt-5.2(high)`、`...(...none/auto/-1)`）；new-api 另有 `-high` 链与 `@thinking:on` 修饰符（见其审计）
- 源行为：后缀优先于请求体配置；解析优先级 special(none/auto/-1) → level → numeric budget（`apply.go` 的 `ParseSuffix` 调用序列）。
- 当前行为（我们，C-2 之前）：无后缀语法；thinking 只由请求体字段与分组配置决定。
- 目标行为：（可选）支持 `model(effort|budget)` 覆写，便于用户不改客户端配置做 A/B。
- 优先级：P2（体验增强，非缺陷；两个参考实现都做了，说明有真实需求）。
- triage：**已修（C-2）**——v2.9.2 fix-p2：
  - 新增 `internal/transformer/thinking/suffix.go`（`ParseModelSuffix`：取最后一个括号组，识别 level → special(none/auto/-1) → numeric budget；未识别一律不改写，避免误伤 `foo(experimental)` 这类合法模型名）+ 表驱动单测。
  - 接线在 `internal/relay/request_thinking_suffix.go`，于 `relay.Handler` 解析请求体之后、分组匹配之前：后缀转成请求级推理覆盖（level→ReasoningEffort，numeric/0/-1→ReasoningBudget）并置 `ReasoningExplicit`，**模型名剥离后再进路由与上报上游**。
  - 与源行为的差异（no-change）：源的解析优先级是 special→level→numeric；我们的实现顺序是 level→special→numeric，但三类值域互不相交（level 全是字母，special 是 none/auto/-1，numeric 是纯数字），解析结果逐值一致。
  - 覆写语义：后缀优先于请求体里的 reasoning 字段，且不会被分组默认档位覆盖（与源「后缀优先」一致）。

### 4. per-model thinking 能力表 [暂不做]

- 样本/出处：`internal/registry`（`ModelInfo.Thinking{Levels, Min, Max}`）与 `detectModelCapability`（budget-only / level-only / hybrid）
- 源行为：注册表里逐模型声明能力；未知模型 = 用户自定义 → 不校验、直接透传。
- 当前行为（我们）：无 per-model 能力表；Gemini 家族按模型名前缀分类（`classifyGeminiFamily`），anthropic/其他靠请求透传。
- triage：**不做（本轮）**——这实质是「渠道×模型能力学习」的一部分，已立项在路由会话/后续阶段；协议层不重复造表，等能力表落地后把钳制挂上去。

### 5. 对拍矩阵缺口（登记簿已记录） [no-change]

- 当前 CLIProxyAPI `unsupported` 样本级条目共 5 条：`baseline-anthropic-to-anthropic`、`baseline-anthropic-to-responses`、`baseline-chat-to-responses`、`baseline-responses-to-responses`、`scenario-thinking-budget-vs-max-tokens`。
- 这些条目覆盖两类能力边界：Claude→Claude 请求转换未注册；样本矩阵中的 X→OpenAI Responses 请求转换未注册。`unsupported` 只记录裁判能力，不表示 Octopus 失败。
- `response-chat-to-responses-tool-nonstream` 与 `response-chat-to-responses-tool-stream` 均在精确 head `e0cdec35124325ec2b247ffe3a2a4a4c9d9c68db` 上由 CI 实测返回可解析的转换结果。run 53032451281 的 artifact digest 为 `a9ec422a7c3ff3cac3ac48fa0d908b7cfa6ea832df762ef2997d3fb77a67b6c0`；非流样本记录 8 项 CLIProxyAPI 差异，流式样本记录 15 项 AxonHub 和 32 项 CLIProxyAPI 差异，已按路径登记为 `diff`。

## triage 汇总

| # | 主题 | 优先级 | 结论 |
| --- | --- | --- | --- |
| 1 | level↔budget 表统一 | P2 | **已修**（v2.9.2 fix-p2 C-1） |
| 2 | budget 与 max_tokens 联动钳制 | P1 | **已修**（v2.9.1 fix-p1） |
| 3 | 模型名后缀语法 | P2 | **已修**（v2.9.2 fix-p2 C-2） |
| 4 | per-model 能力表 | — | 不做（归渠道能力学习立项） |
| 5 | 矩阵缺口 | — | no-change（登记为 unsupported） |
