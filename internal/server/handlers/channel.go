package handlers

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/lingyuins/octopus/internal/helper"
	"github.com/lingyuins/octopus/internal/model"
	"github.com/lingyuins/octopus/internal/op"
	ch "github.com/lingyuins/octopus/internal/op/channel"
	grp "github.com/lingyuins/octopus/internal/op/group"
	"github.com/lingyuins/octopus/internal/op/relaylog"
	st "github.com/lingyuins/octopus/internal/op/stats"
	"github.com/lingyuins/octopus/internal/server/auth"
	"github.com/lingyuins/octopus/internal/server/middleware"
	"github.com/lingyuins/octopus/internal/server/resp"
	"github.com/lingyuins/octopus/internal/server/router"
	"github.com/lingyuins/octopus/internal/store"
	"github.com/lingyuins/octopus/internal/task"
	"github.com/lingyuins/octopus/internal/transformer/outbound"
	"github.com/lingyuins/octopus/internal/utils/log"
)

func init() {
	router.NewGroupRouter("/api/v1/channel").
		Use(middleware.Auth()).
		Use(middleware.RequirePermission(auth.PermChannelsRead)).
		Use(middleware.RequireJSON()).
		AddRoute(
			router.NewRoute("/list", http.MethodGet).
				Handle(listChannel),
		).
		AddRoute(
			router.NewRoute("/create", http.MethodPost).
				Use(middleware.RequirePermission(auth.PermChannelsWrite)).
				Handle(createChannel),
		).
		AddRoute(
			router.NewRoute("/update", http.MethodPost).
				Use(middleware.RequirePermission(auth.PermChannelsWrite)).
				Handle(updateChannel),
		).
		AddRoute(
			router.NewRoute("/enable", http.MethodPost).
				Use(middleware.RequirePermission(auth.PermChannelsWrite)).
				Handle(enableChannel),
		).
		AddRoute(
			router.NewRoute("/batch-group", http.MethodPost).
				Use(middleware.RequirePermission(auth.PermChannelsWrite)).
				Handle(batchGroupChannel),
		).
		AddRoute(
			router.NewRoute("/delete/:id", http.MethodDelete).
				Use(middleware.RequirePermission(auth.PermChannelsWrite)).
				Handle(deleteChannel),
		).
		AddRoute(
			router.NewRoute("/fetch-model", http.MethodPost).
				Use(middleware.RequirePermission(auth.PermChannelsWrite)).
				Handle(fetchModel),
		).
		AddRoute(
			router.NewRoute("/fetch-models-per-key", http.MethodPost).
				Use(middleware.RequirePermission(auth.PermChannelsWrite)).
				Handle(fetchModelsPerKey),
		).
		AddRoute(
			router.NewRoute("/test", http.MethodPost).
				Use(middleware.RequirePermission(auth.PermChannelsWrite)).
				Handle(testChannel),
		).
		AddRoute(
			router.NewRoute("/check-keys/:id", http.MethodPost).
				Use(middleware.RequirePermission(auth.PermChannelsWrite)).
				Handle(checkChannelKeys),
		).
		AddRoute(
			router.NewRoute("/test-model", http.MethodPost).
				Use(middleware.RequirePermission(auth.PermChannelsWrite)).
				Handle(testChannelModel),
		).
		AddRoute(
			router.NewRoute("/test-model-sync", http.MethodPost).
				Use(middleware.RequirePermission(auth.PermChannelsWrite)).
				Handle(testChannelModelSync),
		).
		AddRoute(
			router.NewRoute("/tools-probe", http.MethodPost).
				Use(middleware.RequirePermission(auth.PermChannelsWrite)).
				Handle(testChannelToolsProbe),
		).
		AddRoute(
			router.NewRoute("/:id/probe", http.MethodPost).
				Use(middleware.RequirePermission(auth.PermChannelsWrite)).
				Handle(probeChannel),
		).
		AddRoute(
			router.NewRoute("/:id/probe/apply", http.MethodPost).
				Use(middleware.RequirePermission(auth.PermChannelsWrite)).
				Handle(applyChannelProbe),
		).
		AddRoute(
			router.NewRoute("/:id/probe/history", http.MethodGet).
				Handle(listChannelProbeHistory),
		).
		AddRoute(
			router.NewRoute("/:id/capabilities", http.MethodGet).
				Handle(listChannelCapabilities),
		).
		AddRoute(
			router.NewRoute("/:id/connection-diagnostics", http.MethodGet).
				Handle(getChannelConnectionDiagnostics),
		).
		AddRoute(router.NewRoute("/:id/connection-preview", http.MethodGet).Use(middleware.RequirePermission(auth.PermChannelsWrite)).Handle(previewChannelConnection)).
		AddRoute(
			router.NewRoute("/group/list", http.MethodGet).
				Handle(listChannelGroup),
		).
		AddRoute(
			router.NewRoute("/group/create", http.MethodPost).
				Use(middleware.RequirePermission(auth.PermChannelsWrite)).
				Handle(createChannelGroup),
		).
		AddRoute(
			router.NewRoute("/group/update", http.MethodPost).
				Use(middleware.RequirePermission(auth.PermChannelsWrite)).
				Handle(updateChannelGroup),
		).
		AddRoute(
			router.NewRoute("/group/delete/:id", http.MethodDelete).
				Use(middleware.RequirePermission(auth.PermChannelsWrite)).
				Handle(deleteChannelGroup),
		)
	router.NewGroupRouter("/api/v1/channel").
		Use(middleware.Auth()).
		Use(middleware.RequirePermission(auth.PermChannelsRead)).
		AddRoute(
			router.NewRoute("/sync", http.MethodPost).
				Use(middleware.RequirePermission(auth.PermChannelsWrite)).
				Handle(syncChannel),
		).
		AddRoute(
			router.NewRoute("/last-sync-time", http.MethodGet).
				Handle(getLastSyncTime),
		)
}

func listChannel(c *gin.Context) {
	channels, err := ch.List(c.Request.Context())
	if err != nil {
		resp.InternalError(c)
		return
	}
	role := c.GetString("user_role")
	canViewRawKeys := auth.HasPermission(role, auth.PermChannelsWrite)
	if isViewerRole(role) {
		redactChannelBaseURLsForViewer(channels)
	}
	for i, channel := range channels {
		if !canViewRawKeys {
			channels[i].Keys = maskChannelKeys(channel.Keys)
			channels[i].ConnectionConfig = maskConnectionConfig(channel.ConnectionConfig)
		}
		normalizeChannelListSlices(&channels[i])
		stats := st.ChannelGet(channel.ID)
		channels[i].Stats = &stats
	}
	resp.Success(c, channels)
}

func createChannel(c *gin.Context) {
	var req channelRequestPayload
	if err := c.ShouldBindJSON(&req); err != nil {
		resp.Error(c, http.StatusBadRequest, resp.ErrInvalidJSON)
		return
	}
	channel := req.toChannel()
	if err := channel.ConnectionConfig.Validate(); err != nil {
		resp.Error(c, http.StatusBadRequest, err.Error())
		return
	}
	if err := ch.Create(&channel, c.Request.Context()); err != nil {
		if status, msg, ok := classifyChannelMutationError(err); ok {
			resp.Error(c, status, msg)
			return
		}
		resp.InternalError(c)
		return
	}
	stats := st.ChannelGet(channel.ID)
	channel.Stats = &stats
	go func(channel *model.Channel) {
		defer func() {
			if r := recover(); r != nil {
				log.Warnf("post-create channel async task panic recovered: channel_id=%d panic=%v", channel.ID, r)
			}
		}()
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
		defer cancel()
		modelStr := channel.Model + "," + channel.CustomModel
		modelArray := strings.Split(modelStr, ",")
		helper.LLMPriceAddToDB(modelArray, ctx)
		helper.ChannelBaseUrlDelayUpdate(channel, ctx)
		helper.ChannelAutoGroup(channel, ctx)
	}(&channel)
	resp.Success(c, channel)
}

func updateChannel(c *gin.Context) {
	var req model.ChannelUpdateRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		resp.Error(c, http.StatusBadRequest, resp.ErrInvalidJSON)
		return
	}
	if err := req.ConnectionConfig.Validate(); err != nil {
		resp.Error(c, http.StatusBadRequest, err.Error())
		return
	}
	channel, err := ch.Update(&req, c.Request.Context())
	if err != nil {
		if strings.HasPrefix(err.Error(), "connection_config_conflict:") {
			resp.Error(c, http.StatusConflict, err.Error())
			return
		}
		if status, msg, ok := classifyChannelMutationError(err); ok {
			resp.Error(c, status, msg)
			return
		}
		// 未分类错误统一 500：必须把原始错误打进日志，否则排查只能靠猜（issue: 填充支持模型 500 无日志可查）
		log.Errorf("update channel %d failed: %v", req.ID, err)
		resp.InternalError(c)
		return
	}
	stats := st.ChannelGet(channel.ID)
	channel.Stats = &stats
	go func(channel *model.Channel) {
		defer func() {
			if r := recover(); r != nil {
				log.Warnf("post-update channel async task panic recovered: channel_id=%d panic=%v", channel.ID, r)
			}
		}()
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
		defer cancel()
		modelStr := channel.Model + "," + channel.CustomModel
		modelArray := strings.Split(modelStr, ",")
		helper.LLMPriceAddToDB(modelArray, ctx)
		helper.ChannelBaseUrlDelayUpdate(channel, ctx)
		helper.ChannelAutoGroup(channel, ctx)
	}(channel)
	resp.Success(c, channel)
}

func previewChannelConnection(c *gin.Context) {
	id, err := strconv.Atoi(c.Param("id"))
	if err != nil {
		resp.Error(c, 400, "invalid channel id")
		return
	}
	channel, err := ch.Get(id, c.Request.Context())
	if err != nil {
		resp.Error(c, 404, "channel not found")
		return
	}
	type groupView struct {
		Name           string `json:"name"`
		OutboundFormat string `json:"outbound_format"`
		EndpointType   string `json:"endpoint_type"`
	}
	groups := []groupView{}
	preview := channel.PreviewConnectionMigration()
	for _, group := range grp.GetCache().GetAll() {
		for _, item := range group.Items {
			if item.ChannelID == id {
				if !model.IsConversationEndpointType(group.EndpointType) && group.EndpointType != model.EndpointTypeEmbeddings {
					preview.Automatic = false
					preview.Reason = "media_scope_requires_review"
				}
				groups = append(groups, groupView{group.Name, group.OutboundFormat, group.EndpointType})
				break
			}
		}
	}
	resp.Success(c, struct {
		model.ConnectionMigrationPreview
		Groups []groupView `json:"groups"`
	}{preview, groups})
}

func getChannelConnectionDiagnostics(c *gin.Context) {
	id, err := strconv.Atoi(c.Param("id"))
	if err != nil || id <= 0 {
		resp.Error(c, http.StatusBadRequest, "invalid channel id")
		return
	}
	channel, err := ch.Get(id, c.Request.Context())
	if err != nil {
		resp.Error(c, http.StatusNotFound, "channel not found")
		return
	}
	diagnostics := model.ChannelEndpointDiagnostics{
		Connectivity:   []model.ChannelEndpointConnectivity{},
		RecentRequests: []model.ChannelEndpointRequestObservation{},
	}
	if channel.ConnectionConfig == nil {
		resp.Success(c, diagnostics)
		return
	}
	observed, err := store.GetChannelDelay().GetEndpointConnectivity(c.Request.Context(), id)
	if err != nil {
		log.Errorf("read endpoint connectivity diagnostics (channel=%d): %v", id, err)
		resp.InternalError(c)
		return
	}
	modelName := strings.TrimSpace(strings.Split(channel.Model+","+channel.CustomModel, ",")[0])
	for _, endpoint := range channel.ConnectionConfig.Endpoints {
		targetURL := endpoint.URL
		if endpoint.EffectiveTransport() == model.EndpointTransportCatieTasks {
			targetURL = endpoint.TaskAPIURL
		} else {
			targetURL, err = endpoint.BuildURL(modelName, false)
			if err != nil {
				log.Warnf("skip invalid endpoint diagnostic identity (channel=%d endpoint=%s): %v", id, endpoint.ID, err)
				continue
			}
		}
		if observation, ok := observed[endpoint.ID]; ok &&
			observation.URLFingerprint == model.EndpointURLFingerprint(targetURL) {
			diagnostics.Connectivity = append(diagnostics.Connectivity, observation)
		}
	}
	diagnostics.RecentRequests, err = relaylog.RecentEndpointRequestObservations(c.Request.Context(), id, 20)
	if err != nil {
		log.Errorf("read recent endpoint request diagnostics (channel=%d): %v", id, err)
		resp.InternalError(c)
		return
	}
	resp.Success(c, diagnostics)
}

func enableChannel(c *gin.Context) {
	var request struct {
		ID      int  `json:"id"`
		Enabled bool `json:"enabled"`
	}
	if err := c.ShouldBindJSON(&request); err != nil {
		resp.Error(c, http.StatusBadRequest, resp.ErrInvalidJSON)
		return
	}
	if err := ch.Enabled(request.ID, request.Enabled, c.Request.Context()); err != nil {
		resp.InternalError(c)
		return
	}
	resp.Success(c, nil)
}

func batchGroupChannel(c *gin.Context) {
	var req model.ChannelBatchGroupRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		resp.Error(c, http.StatusBadRequest, resp.ErrInvalidJSON)
		return
	}
	if len(req.IDs) == 0 {
		resp.Error(c, http.StatusBadRequest, resp.ErrInvalidParam)
		return
	}
	result, err := ch.BatchUpdateGroup(req.IDs, req.GroupID, c.Request.Context())
	if err != nil {
		if status, msg, ok := classifyChannelMutationError(err); ok {
			resp.Error(c, status, msg)
			return
		}
		resp.InternalError(c)
		return
	}
	resp.Success(c, result)
}

func deleteChannel(c *gin.Context) {
	id := c.Param("id")
	idNum, err := strconv.Atoi(id)
	if err != nil {
		resp.Error(c, http.StatusBadRequest, resp.ErrInvalidParam)
		return
	}
	if err := ch.Delete(idNum, c.Request.Context()); err != nil {
		resp.InternalError(c)
		return
	}
	resp.Success(c, nil)
}
func fetchModel(c *gin.Context) {
	var payload channelRequestPayload
	if err := c.ShouldBindJSON(&payload); err != nil {
		resp.Error(c, http.StatusBadRequest, resp.ErrInvalidJSON)
		return
	}
	request := payload.toChannel()
	models, err := helper.FetchModels(c.Request.Context(), request)
	if err != nil {
		resp.Error(c, http.StatusBadGateway, err.Error())
		return
	}
	resp.Success(c, models)
}

// fetchModelsPerKey 逐个 key 拉取模型列表，返回每个 key 的模型列表和并集
// 用于诊断同一个 channel 内不同 key 是否拥有不同的模型访问权限
func fetchModelsPerKey(c *gin.Context) {
	var payload channelRequestPayload
	if err := c.ShouldBindJSON(&payload); err != nil {
		resp.Error(c, http.StatusBadRequest, resp.ErrInvalidJSON)
		return
	}
	// 用 toChannelWithKeyIDs：诊断端点需要 key.ID 把逐 key 结果回映射到具体 key
	// （见 helper.KeyModelResult.KeyID）。本端点只读、不落库，所以透传客户端
	// 提供的 key.ID 不会像创建/更新路径那样有“拿主键影响落库”的风险。
	request := payload.toChannelWithKeyIDs()
	result, err := helper.FetchModelsPerKey(c.Request.Context(), request)
	if err != nil {
		resp.Error(c, http.StatusBadGateway, err.Error())
		return
	}
	resp.Success(c, result)
}

func testChannel(c *gin.Context) {
	var payload channelRequestPayload
	if err := c.ShouldBindJSON(&payload); err != nil {
		resp.Error(c, http.StatusBadRequest, resp.ErrInvalidJSON)
		return
	}
	request := payload.toChannel()
	summary, err := helper.TestChannel(c.Request.Context(), request)
	if err != nil {
		resp.Error(c, http.StatusBadRequest, err.Error())
		return
	}
	resp.Success(c, summary)
}

func syncChannel(c *gin.Context) {
	task.SyncModelsTask()
	resp.Success(c, nil)
}

// checkChannelKeys 针对已保存的渠道，按其当前的 base_urls × keys 组合做一次连通性
// 探测，返回与 /test 相同的汇总结构。前端据此判断"全部 key 是否都不可用"
// （summary.passed === false 即代表没有任何可用组合）。只读操作，不回写 key 状态。
func checkChannelKeys(c *gin.Context) {
	id := c.Param("id")
	idNum, err := strconv.Atoi(id)
	if err != nil {
		resp.Error(c, http.StatusBadRequest, resp.ErrInvalidParam)
		return
	}
	channel, err := ch.Get(idNum, c.Request.Context())
	if err != nil {
		resp.Error(c, http.StatusNotFound, err.Error())
		return
	}
	summary, err := helper.TestChannel(c.Request.Context(), *channel)
	if err != nil {
		resp.Error(c, http.StatusBadRequest, err.Error())
		return
	}
	resp.Success(c, summary)
}

// testChannelModel 针对已保存的渠道，用指定的模型名 + 端点类型发起一次真实的
// chat/embedding 探测请求（经 outbound adapter 转发，与分组测试同源）。异步执行，
// 返回进度 ID，前端通过 GET /api/v1/group/test/progress/:id 轮询结果。
func testChannelModel(c *gin.Context) {
	var req helper.ChannelModelTestRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		resp.Error(c, http.StatusBadRequest, resp.ErrInvalidJSON)
		return
	}

	channel, err := ch.Get(req.ChannelID, c.Request.Context())
	if err != nil {
		resp.Error(c, http.StatusNotFound, err.Error())
		return
	}

	// issue #98：部分上游渠道会因低字节请求扣额度/封禁，允许按渠道排除模型可用性测试。
	if channel.SkipModelTest {
		resp.Error(c, http.StatusBadRequest, "该渠道已设置跳过模型可用性测试（issue #98），可在渠道编辑中关闭该开关后重试")
		return
	}

	progress, err := helper.StartChannelModelTest(req, *channel)
	if err != nil {
		resp.Error(c, http.StatusBadRequest, err.Error())
		return
	}
	resp.Success(c, progress)
}

// testChannelModelSync 对单个渠道上的单个模型发起一次同步真实调用并阻塞返回。
// 与异步 /test-model（返回进度 ID，前端轮询）不同，本接口直接返回
// helper.ChannelModelSyncProbeResult。渠道来源二选一：
//   - channel_id：测已保存到 DB 的渠道（key 不经前端回传）；
//   - channel：测新建弹窗里未保存的临时渠道。
//
// 模型必须在渠道已选模型集合（model + custom_model）内；endpoint_type 为空默认 chat。
func testChannelModelSync(c *gin.Context) {
	var req struct {
		ChannelID    *int           `json:"channel_id,omitempty"`
		Channel      *model.Channel `json:"channel,omitempty"`
		Model        string         `json:"model" binding:"required"`
		KeyIndex     int            `json:"key_index,omitempty"`
		EndpointType string         `json:"endpoint_type,omitempty"`
		TimeoutMS    int64          `json:"timeout_ms,omitempty"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		resp.Error(c, http.StatusBadRequest, resp.ErrInvalidJSON)
		return
	}

	hasID := req.ChannelID != nil && *req.ChannelID > 0
	hasChannel := req.Channel != nil
	if (hasID && hasChannel) || (!hasID && !hasChannel) {
		resp.Error(c, http.StatusBadRequest, "exactly one of channel_id or channel is required")
		return
	}

	var channel *model.Channel
	if hasID {
		stored, err := ch.Get(*req.ChannelID, c.Request.Context())
		if err != nil {
			resp.Error(c, http.StatusNotFound, "channel not found")
			return
		}
		channel = stored
	} else {
		channel = req.Channel
	}

	if !helper.ChannelModelInSelectedModels(channel, req.Model) {
		resp.Error(c, http.StatusBadRequest, "model is not in channel's selected models")
		return
	}

	timeout := 30 * time.Second
	if req.TimeoutMS > 0 {
		timeout = time.Duration(req.TimeoutMS) * time.Millisecond
	}

	result, err := helper.TestChannelModelSync(c.Request.Context(), channel, req.Model, req.KeyIndex, req.EndpointType, timeout)
	if err != nil {
		resp.Error(c, http.StatusBadRequest, err.Error())
		return
	}
	resp.Success(c, result)
}

// testChannelToolsProbe 对已保存渠道上的单个模型发起一次 tools 能力探测并回填结论。
// tool_choice: ""=auto；"required"=手动判别。pending/unknown 等不判定状态只返回、不写列。
func testChannelToolsProbe(c *gin.Context) {
	var req struct {
		ChannelID  int    `json:"channel_id" binding:"required"`
		Model      string `json:"model" binding:"required"`
		ToolChoice string `json:"tool_choice,omitempty"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		resp.Error(c, http.StatusBadRequest, resp.ErrInvalidJSON)
		return
	}

	channel, err := ch.Get(req.ChannelID, c.Request.Context())
	if err != nil {
		resp.Error(c, http.StatusNotFound, "channel not found")
		return
	}

	toolChoice := strings.TrimSpace(req.ToolChoice)
	if toolChoice != "required" {
		toolChoice = ""
	}
	result, err := helper.TestToolsSupport(c.Request.Context(), channel, req.Model, toolChoice)
	if err != nil {
		resp.Error(c, http.StatusBadRequest, err.Error())
		return
	}
	var keyID *int
	for i := range channel.Keys {
		if channel.Keys[i].Enabled && strings.TrimSpace(channel.Keys[i].ChannelKey) != "" {
			id := channel.Keys[i].ID
			keyID = &id
			break
		}
	}
	if err := grp.ApplyToolsProbeResult(channel.ID, strings.TrimSpace(req.Model), result, keyID, time.Now().Unix()); err != nil {
		log.Warnf("tools probe backfill failed (channel=%d model=%s): %v", channel.ID, req.Model, err)
	}
	resp.Success(c, result)
}

// probeChannel 手动触发一次渠道能力探测（协议层 + 能力层），同步阻塞返回。
//
// 只在前端点击时执行：没有后台定时任务，也没有自动重试。多数公益站禁止测活、
// 部分还有测活关键词拦截，所以默认遵守渠道的 skip_model_test 开关，
// 必须由调用方显式传 allow_skip_model_test 才越过。
func probeChannel(c *gin.Context) {
	channelID, err := strconv.Atoi(c.Param("id"))
	if err != nil || channelID <= 0 {
		resp.Error(c, http.StatusBadRequest, "invalid channel id")
		return
	}
	var req model.ChannelProbeRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		resp.Error(c, http.StatusBadRequest, resp.ErrInvalidJSON)
		return
	}
	channel, err := ch.Get(channelID, c.Request.Context())
	if err != nil {
		resp.Error(c, http.StatusNotFound, "channel not found")
		return
	}

	run, err := helper.RunChannelCapabilityProbe(c.Request.Context(), channel, req)
	if err != nil {
		if errors.Is(err, helper.ErrModelTestSkipped()) {
			// 用 409 而不是 400：这是"需要你确认后重试"的语义，
			// 前端据此弹出"该渠道标记了禁止测活，是否仍然探测？"。
			resp.Error(c, http.StatusConflict, err.Error())
			return
		}
		resp.Error(c, http.StatusBadRequest, err.Error())
		return
	}
	if err := ch.SaveProbeRun(c.Request.Context(), run); err != nil {
		// 落库失败不影响本次结果展示：探测是只读行为，不能因为历史写不进去
		// 就把用户等到的结果丢掉。
		log.Warnf("failed to persist channel probe run (channel=%d): %v", channelID, err)
	}
	resp.Success(c, run)
}

// applyChannelProbe 把某次探测的结论应用到渠道配置（严格只加不减）。
func applyChannelProbe(c *gin.Context) {
	channelID, err := strconv.Atoi(c.Param("id"))
	if err != nil || channelID <= 0 {
		resp.Error(c, http.StatusBadRequest, "invalid channel id")
		return
	}
	var req model.ChannelProbeApplyRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		resp.Error(c, http.StatusBadRequest, resp.ErrInvalidJSON)
		return
	}
	channel, err := ch.Get(channelID, c.Request.Context())
	if err != nil {
		resp.Error(c, http.StatusNotFound, "channel not found")
		return
	}
	run, err := ch.GetProbeRun(c.Request.Context(), req.RunID)
	if err != nil {
		resp.Error(c, http.StatusNotFound, "probe run not found")
		return
	}
	if run.ChannelID != channelID {
		resp.Error(c, http.StatusBadRequest, "probe run does not belong to this channel")
		return
	}

	applyResult, err := helper.ApplyChannelProbeRun(c.Request.Context(), channel, run)
	if err != nil {
		resp.Error(c, http.StatusBadRequest, err.Error())
		return
	}
	added, err := ch.ApplyProbeProtocols(c.Request.Context(), channelID, applyResult.AddedProtocols)
	if err != nil {
		resp.Error(c, http.StatusInternalServerError, err.Error())
		return
	}
	applyResult.AddedProtocols = added

	// 能力结论落库：只写明确结论（pass / unsupported），Unknown 一律跳过。
	// Scope is the exact channel UID/endpoint/protocol/model/key combination
	// observed by this run; separate scopes never overwrite each other.
	verdicts := helper.CapabilityVerdicts(run)
	for _, verdict := range verdicts {
		record := model.ChannelModelCapability{
			ChannelID:                channelID,
			ChannelUID:               channel.ChannelUID,
			EndpointID:               verdict.EndpointID,
			Protocol:                 verdict.Protocol,
			ModelName:                run.ModelName,
			Capability:               verdict.Capability,
			Supported:                verdict.Supported,
			Source:                   "probe",
			ProbeKeyID:               verdict.KeyID,
			ConfigurationFingerprint: verdict.ConfigurationFingerprint,
			ProbedAt:                 time.Now(),
		}
		if err := ch.UpsertCapability(c.Request.Context(), record); err != nil {
			log.Warnf("failed to persist capability %s (channel=%d endpoint=%s protocol=%s model=%s key=%d): %v",
				verdict.Capability, channelID, verdict.EndpointID, verdict.Protocol, run.ModelName, verdict.KeyID, err)
		}
	}
	if err := ch.MarkProbeRunApplied(c.Request.Context(), run.ID); err != nil {
		log.Warnf("failed to mark probe run %d applied: %v", run.ID, err)
	}
	resp.Success(c, applyResult)
}

// listChannelProbeHistory 返回某渠道最近的探测历史（不含逐行结果）。
func listChannelProbeHistory(c *gin.Context) {
	channelID, err := strconv.Atoi(c.Param("id"))
	if err != nil || channelID <= 0 {
		resp.Error(c, http.StatusBadRequest, "invalid channel id")
		return
	}
	limit, _ := strconv.Atoi(c.Query("limit"))
	runs, err := ch.ListProbeRuns(c.Request.Context(), channelID, limit)
	if err != nil {
		resp.Error(c, http.StatusInternalServerError, err.Error())
		return
	}
	resp.Success(c, runs)
}

// listChannelCapabilities 返回某渠道的能力结论（可按 model 过滤）。
func listChannelCapabilities(c *gin.Context) {
	channelID, err := strconv.Atoi(c.Param("id"))
	if err != nil || channelID <= 0 {
		resp.Error(c, http.StatusBadRequest, "invalid channel id")
		return
	}
	rawIncludeStale := strings.TrimSpace(c.Query("include_stale"))
	includeStale := strings.EqualFold(rawIncludeStale, "true") || rawIncludeStale == "1"
	capabilities, err := ch.ListCapabilities(
		c.Request.Context(), channelID, strings.TrimSpace(c.Query("model")), includeStale,
	)
	if err != nil {
		resp.Error(c, http.StatusInternalServerError, err.Error())
		return
	}
	resp.Success(c, capabilities)
}

type channelRequestPayload struct {
	ID                     int                        `json:"id"`
	Name                   string                     `json:"name"`
	GroupID                int                        `json:"group_id"`
	Type                   outbound.OutboundType      `json:"type"`
	Enabled                bool                       `json:"enabled"`
	BaseUrls               []model.BaseUrl            `json:"base_urls"`
	Keys                   []channelKeyRequestPayload `json:"keys"`
	Model                  string                     `json:"model"`
	CustomModel            string                     `json:"custom_model"`
	ProxyMode              model.ProxyUsageMode       `json:"proxy_mode"`
	ProxyConfigID          *int                       `json:"proxy_config_id"`
	Proxy                  bool                       `json:"proxy"`
	AutoSync               bool                       `json:"auto_sync"`
	AutoSyncKeyModels      bool                       `json:"auto_sync_key_models"`
	AutoGroup              model.AutoGroupType        `json:"auto_group"`
	SkipModelTest          bool                       `json:"skip_model_test"`
	Disposable             bool                       `json:"disposable"`
	ExpireAt               *time.Time                 `json:"expire_at,omitempty"`
	KeySelectionStrategy   string                     `json:"key_selection_strategy"`
	CustomHeader           []model.CustomHeader       `json:"custom_header"`
	ParamOverride          *string                    `json:"param_override"`
	OutboundFormatOverride *string                    `json:"outbound_format_override"`
	UpstreamProtocols      []string                   `json:"upstream_protocols"`
	ConnectionConfig       *model.ConnectionConfig    `json:"connection_config,omitempty"`
	// 三个超时用指针：nil = 字段缺省（旧客户端/未配置）= 跟随分组（-1），
	// 显式 0 才表示"关闭该看门狗"。若用值类型，缺省会退化成 0，
	// 等于把所有存量渠道的看门狗静默关掉。
	FirstTokenTimeOut       *int                               `json:"first_token_time_out"`
	AttemptTimeOut          *int                               `json:"attempt_time_out"`
	StreamIdleTimeout       *int                               `json:"stream_idle_timeout"`
	ReasoningBufferStrategy string                             `json:"reasoning_buffer_strategy"`
	ChannelProxy            *string                            `json:"channel_proxy"`
	RequestRewrite          *model.RequestRewriteConfig        `json:"request_rewrite"`
	MatchRegex              *string                            `json:"match_regex"`
	Stats                   *model.StatsChannel                `json:"stats"`
	MaxConcurrency          int                                `json:"max_concurrency"`
	RPMLimit                int                                `json:"rpm_limit"`
	RetryableStatusCodes    string                             `json:"retryable_status_codes"`
	RetryableKeywords       string                             `json:"retryable_keywords"`
	NonRetryableStatusCodes string                             `json:"non_retryable_status_codes"`
	ErrorMessageTemplate    string                             `json:"error_message_template"`
	ErrorPresentationMode   model.ChannelErrorPresentationMode `json:"error_presentation_mode"`

	AnthropicAutoCachingEnabled bool `json:"anthropic_auto_caching_enabled"`
}

type channelKeyRequestPayload struct {
	ID               int     `json:"id"`
	ChannelID        int     `json:"channel_id"`
	Enabled          bool    `json:"enabled"`
	ChannelKey       string  `json:"channel_key"`
	StatusCode       int     `json:"status_code"`
	LastUseTimeStamp int64   `json:"last_use_time_stamp"`
	TotalCost        float64 `json:"total_cost"`
	Priority         int     `json:"priority"`
	Remark           string  `json:"remark"`
	SupportedModels  string  `json:"supported_models,omitempty"`
}

func (p channelRequestPayload) toChannel() model.Channel {
	keys := make([]model.ChannelKey, 0, len(p.Keys))
	for _, key := range p.Keys {
		// 空 key 也允许保留（issue #157：支持无 key 渠道）
		// 注意：有意**不**透传 key.ID / ChannelID / StatusCode 等运行时与主键字段
		//（锁在 TestChannelPayloadToModelDropsReadonlyAndRuntimeFields）——不能拿请求
		// 体里的主键去影响落库。需要 key.ID 的只读诊断端点走
		// toChannelWithKeyIDs()。
		keys = append(keys, model.ChannelKey{
			Enabled:         key.Enabled,
			ChannelKey:      key.ChannelKey,
			Priority:        key.Priority,
			Remark:          key.Remark,
			SupportedModels: key.SupportedModels,
		})
	}

	// 兼容旧前端：proxy + channel_proxy；新前端直接传 proxy_mode/proxy_config_id
	//（issue #195）。proxy_mode 为空时，Create 内 normalizeChannelProxyFields 会从
	// 旧字段推导 ProxyMode。
	var channelProxy *string
	if p.ChannelProxy != nil {
		trimmed := strings.TrimSpace(*p.ChannelProxy)
		if trimmed != "" {
			channelProxy = &trimmed
		}
	}

	channel := model.Channel{
		Name:                    p.Name,
		GroupID:                 p.GroupID,
		Type:                    p.Type,
		Enabled:                 p.Enabled,
		BaseUrls:                p.BaseUrls,
		Keys:                    keys,
		Model:                   p.Model,
		CustomModel:             p.CustomModel,
		ProxyMode:               p.ProxyMode,
		ProxyConfigID:           p.ProxyConfigID,
		Proxy:                   p.Proxy,
		AutoSync:                p.AutoSync,
		AutoSyncKeyModels:       p.AutoSyncKeyModels,
		SkipModelTest:           p.SkipModelTest,
		Disposable:              p.Disposable,
		ExpireAt:                p.ExpireAt,
		KeySelectionStrategy:    p.KeySelectionStrategy,
		AutoGroup:               p.AutoGroup,
		CustomHeader:            p.CustomHeader,
		ParamOverride:           p.ParamOverride,
		OutboundFormatOverride:  derefString(p.OutboundFormatOverride),
		UpstreamProtocols:       p.UpstreamProtocols,
		ConnectionConfig:        p.ConnectionConfig,
		ReasoningBufferStrategy: p.ReasoningBufferStrategy,
		ChannelProxy:            channelProxy,
		RequestRewrite:          p.RequestRewrite,
		MatchRegex:              p.MatchRegex,
		MaxConcurrency:          p.MaxConcurrency,
		RPMLimit:                p.RPMLimit,
		RetryableStatusCodes:    p.RetryableStatusCodes,
		RetryableKeywords:       p.RetryableKeywords,
		NonRetryableStatusCodes: p.NonRetryableStatusCodes,
		ErrorMessageTemplate:    p.ErrorMessageTemplate,
		ErrorPresentationMode:   p.ErrorPresentationMode,
	}
	channel.AnthropicAutoCachingEnabled = p.AnthropicAutoCachingEnabled
	// 超时三项缺省 = 0（跟随分组）。显式传 -1 表示关闭看门狗，
	// 不能被缺省值混淆，所以用指针判空后回填。
	channel.FirstTokenTimeOut = defaultFollowGroup(p.FirstTokenTimeOut)
	channel.AttemptTimeOut = defaultFollowGroup(p.AttemptTimeOut)
	channel.StreamIdleTimeout = defaultFollowGroup(p.StreamIdleTimeout)
	return channel
}

// defaultFollowGroup 把可空超时字段解引用成渠道语义值：nil = 0（跟随分组）。
func defaultFollowGroup(value *int) int {
	if value == nil {
		return 0
	}
	return *value
}

// derefString 空指针安全解引用，nil 返回空串。
func derefString(value *string) string {
	if value == nil {
		return ""
	}
	return *value
}

// toChannelWithKeyIDs 与 toChannel() 相同，但额外保留每个 key 的 ID。
//
// 为什么需要单独一个变体：toChannel() 有意丢弃请求体里的 key.ID（防止拿客户端
// 提供的主键影响落库，锁在 TestChannelPayloadToModelDropsReadonlyAndRuntimeFields）。
// 但只读诊断端点 POST /channel/fetch-models-per-key 不落库，它需要 key.ID 才能
// 把逐 key 抓取结果回映射到具体 key（helper.KeyModelResult.KeyID）；否则前端
// 收到的 key_id 恒为 0，无法按 key 精确匹配。
//
// toChannel() 逐个遍历 p.Keys 且不丢弃任何条目（空 key 也保留，issue #157），
// 因此返回的 Keys 与 p.Keys 严格按索引对齐，可以直接按位置回填 ID。
func (p channelRequestPayload) toChannelWithKeyIDs() model.Channel {
	ch := p.toChannel()
	for i := range ch.Keys {
		if i < len(p.Keys) {
			ch.Keys[i].ID = p.Keys[i].ID
		}
	}
	return ch
}

func listChannelGroup(c *gin.Context) {
	groups, err := op.ChannelGroupList(c.Request.Context())
	if err != nil {
		resp.InternalError(c)
		return
	}
	resp.Success(c, groups)
}

func createChannelGroup(c *gin.Context) {
	var req struct {
		Name string `json:"name" binding:"required"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		resp.Error(c, http.StatusBadRequest, resp.ErrInvalidJSON)
		return
	}

	group, err := op.ChannelGroupCreate(req.Name, c.Request.Context())
	if err != nil {
		if status, msg, ok := classifyChannelMutationError(err); ok {
			resp.Error(c, status, msg)
			return
		}
		resp.InternalError(c)
		return
	}
	resp.Success(c, group)
}

func updateChannelGroup(c *gin.Context) {
	var req struct {
		ID   int    `json:"id" binding:"required"`
		Name string `json:"name" binding:"required"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		resp.Error(c, http.StatusBadRequest, resp.ErrInvalidJSON)
		return
	}

	group, err := op.ChannelGroupUpdate(req.ID, req.Name, c.Request.Context())
	if err != nil {
		if status, msg, ok := classifyChannelMutationError(err); ok {
			resp.Error(c, status, msg)
			return
		}
		resp.InternalError(c)
		return
	}
	resp.Success(c, group)
}

func deleteChannelGroup(c *gin.Context) {
	id, err := strconv.Atoi(c.Param("id"))
	if err != nil {
		resp.Error(c, http.StatusBadRequest, resp.ErrInvalidParam)
		return
	}

	if err := op.ChannelGroupDelete(id, c.Request.Context()); err != nil {
		if status, msg, ok := classifyChannelMutationError(err); ok {
			resp.Error(c, status, msg)
			return
		}
		resp.InternalError(c)
		return
	}
	resp.Success(c, nil)
}

func getLastSyncTime(c *gin.Context) {
	time := task.GetLastSyncModelsTime()
	resp.Success(c, time)
}

func classifyChannelMutationError(err error) (int, string, bool) {
	if err == nil {
		return 0, "", false
	}

	msg := strings.ToLower(err.Error())

	switch {
	case strings.Contains(msg, "channel not found"):
		return http.StatusNotFound, "channel not found", true
	case strings.Contains(msg, "channel group not found"):
		return http.StatusNotFound, "channel group not found", true
	case strings.Contains(msg, "channel group name is required"):
		return http.StatusBadRequest, "channel group name is required", true
	case strings.Contains(msg, "default channel group not found"):
		return http.StatusServiceUnavailable, "default channel group not found", true
	case strings.Contains(msg, "default channel group cannot be deleted"):
		return http.StatusBadRequest, "default channel group cannot be deleted", true
	case strings.Contains(msg, "request rewrite profile is required when enabled"),
		strings.Contains(msg, "unsupported request rewrite profile"),
		strings.Contains(msg, "unsupported tool role strategy"),
		strings.Contains(msg, "unsupported system message strategy"),
		strings.Contains(msg, "request rewrite profile") && strings.Contains(msg, "is not supported for channel type"):
		return http.StatusBadRequest, err.Error(), true
	case strings.Contains(msg, "unsupported channel error presentation mode"):
		return http.StatusBadRequest, err.Error(), true
	case strings.Contains(msg, "request_rewrite") &&
		(strings.Contains(msg, "no such column") ||
			strings.Contains(msg, "has no column named") ||
			strings.Contains(msg, "unknown column")):
		return http.StatusServiceUnavailable, "database schema is outdated", true
	case strings.Contains(msg, "unique constraint failed: channels.name"),
		strings.Contains(msg, "duplicate entry") && strings.Contains(msg, "channels.name"):
		return http.StatusConflict, "channel name already exists", true
	case strings.Contains(msg, "unique constraint failed: channel_groups.name"),
		strings.Contains(msg, "duplicate entry") && strings.Contains(msg, "channel_groups.name"):
		return http.StatusConflict, "channel group name already exists", true
	default:
		return 0, "", false
	}
}

func maskChannelKeys(keys []model.ChannelKey) []model.ChannelKey {
	if len(keys) == 0 {
		return nil
	}

	masked := make([]model.ChannelKey, len(keys))
	for i, key := range keys {
		key.ChannelKey = maskChannelKeyValue(key.ChannelKey)
		masked[i] = key
	}
	return masked
}

func maskChannelKeyValue(raw string) string {
	return maskSecretValue(raw)
}

func maskSecretValue(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	if len(trimmed) <= 8 {
		return strings.Repeat("*", len(trimmed))
	}
	return trimmed[:4] + strings.Repeat("*", len(trimmed)-8) + trimmed[len(trimmed)-4:]
}

func normalizeChannelListSlices(channel *model.Channel) {
	if channel == nil {
		return
	}
	if channel.BaseUrls == nil {
		channel.BaseUrls = make([]model.BaseUrl, 0)
	}
	if channel.Keys == nil {
		channel.Keys = make([]model.ChannelKey, 0)
	}
	if channel.CustomHeader == nil {
		channel.CustomHeader = make([]model.CustomHeader, 0)
	}
}
