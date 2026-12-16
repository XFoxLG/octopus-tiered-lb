package relaylog

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"github.com/lingyuins/octopus/internal/utils/json"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/lingyuins/octopus/internal/conf"
	"github.com/lingyuins/octopus/internal/db"
	"github.com/lingyuins/octopus/internal/model"
	"github.com/lingyuins/octopus/internal/op/cacheusage"
	"github.com/lingyuins/octopus/internal/op/errorlog"
	"github.com/lingyuins/octopus/internal/op/setting"
	transmodel "github.com/lingyuins/octopus/internal/transformer/model"
	"github.com/lingyuins/octopus/internal/utils/log"
	"github.com/lingyuins/octopus/internal/utils/snowflake"
	"gorm.io/gorm"
)

const relayLogMaxSize = 200
const relayLogMaxSizeNoDB = 200 // 当不保存到数据库时，允许更大的缓存用于实时查询
const relayLogStreamTokenTTL = 5 * time.Minute

// DefaultRelayLogMemoryLogMaxDimidiateTimes 是仅内存模式下折半次数阈值默认值。
const DefaultRelayLogMemoryLogMaxDimidiateTimes = 15

// memoryLogDimidiateTimes 记录仅内存模式下日志折半发生的次数；
// 达到阈值后主动调用一次 runtime.GC，及时回收旧日志正文占用的堆内存。
// 计数更新复用 relayLogCacheLock，无需额外加锁。
var memoryLogDimidiateTimes int

// getMemoryLogMaxDimidiateTimes 读取折半 GC 阈值，-1=关闭。非法值回退默认值。
func getMemoryLogMaxDimidiateTimes() int {
	v, err := setting.GetInt(model.SettingKeyRelayLogMemoryLogMaxDimidiateTimes)
	if err != nil {
		return DefaultRelayLogMemoryLogMaxDimidiateTimes
	}
	if v == -1 {
		return -1
	}
	if v < 1 {
		return DefaultRelayLogMemoryLogMaxDimidiateTimes
	}
	return v
}

// halveMemoryLogCache 保留最新一半日志并重建底层数组。
// 必须用 make+copy 而不是 reslice，否则旧底层数组仍被引用，
// 被淘汰日志的 Request/ResponseContent 大字段无法释放。
// 调用方必须持有 relayLogCacheLock。返回是否发生了折半。
func halveMemoryLogCache(maxSize int) bool {
	keepSize := maxSize / 2
	if len(relayLogCache) <= keepSize {
		return false
	}
	droppedCount := len(relayLogCache) - keepSize
	for index := 0; index < droppedCount; index++ {
		relayLogPendingContentBytes -= relayLogCapturedPayloadBytes(&relayLogCache[index])
		releaseRelayLogCapturedPayloads(&relayLogCache[index])
	}
	if relayLogPendingContentBytes < 0 {
		relayLogPendingContentBytes = 0
	}
	newCache := make([]model.RelayLog, keepSize, maxSize)
	copy(newCache, relayLogCache[len(relayLogCache)-keepSize:])
	relayLogCache = newCache
	return true
}

// noteMemoryLogDimidiate 记录一次折半，达到阈值时返回 true（调用方在锁外 GC）。
func noteMemoryLogDimidiate() bool {
	maxTimes := getMemoryLogMaxDimidiateTimes()
	if maxTimes == -1 {
		return false
	}
	memoryLogDimidiateTimes++
	if memoryLogDimidiateTimes > maxTimes {
		memoryLogDimidiateTimes = 0
		return true
	}
	return false
}

var relayLogCache = make([]model.RelayLog, 0, relayLogMaxSize)
var relayLogCacheLock sync.Mutex
var relayLogPendingContentBytes int64

var relayLogDroppedRecords atomic.Int64
var relayLogDroppedNotifications atomic.Int64
var relayLogUnavailableContentBundles atomic.Int64
var relayLogContentHardCapDegrades atomic.Int64
var relayLogPersistenceFailures atomic.Int64
var relayLogLastPersistenceFailureAt atomic.Int64
var relayLogLastPersistenceError atomic.Value
var relayLogEnqueueSequence atomic.Uint64
var relayLogDiscardThroughSequence atomic.Uint64

func GetCacheAndLock() ([]model.RelayLog, *sync.Mutex) { return relayLogCache, &relayLogCacheLock }

// SnapshotCache returns a point-in-time copy of the in-memory relay log cache.
// Callers that need to inspect the cache while RelayLogAdd may append to it
// must use this helper instead of reading the slice header before acquiring
// the lock returned by GetCacheAndLock.
func SnapshotCache() []model.RelayLog {
	relayLogCacheLock.Lock()
	defer relayLogCacheLock.Unlock()
	if len(relayLogCache) == 0 {
		return nil
	}
	snapshot := make([]model.RelayLog, len(relayLogCache))
	for index := range relayLogCache {
		snapshot[index] = cloneRelayLog(relayLogCache[index])
	}
	return snapshot
}

func cloneRelayLogFlushBatch(cache []model.RelayLog) []model.RelayLog {
	batch := make([]model.RelayLog, len(cache))
	for index := range cache {
		batch[index] = cache[index]
		batch[index].Contents = slices.Clone(cache[index].Contents)
	}
	return batch
}

func releaseRelayLogFlushBatchPayloads(batch []model.RelayLog) {
	for index := range batch {
		batch[index].RequestContent = ""
		batch[index].ResponseContent = ""
		// Contents may share its backing array with relayLogCache. Drop only the
		// batch's slice reference and let cache truncation release the cached data.
		batch[index].Contents = nil
	}
}

func cloneRelayLog(relayLog model.RelayLog) model.RelayLog {
	clone := relayLog
	clone.NonChatUsage = cloneNonChatUsageSummary(relayLog.NonChatUsage)
	clone.Diagnostics = cloneRelayDiagnostics(relayLog.Diagnostics)
	clone.Attempts = slices.Clone(relayLog.Attempts)
	if relayLog.Contents != nil {
		clone.Contents = make([]model.RelayLogCapturedContent, len(relayLog.Contents))
		for index, content := range relayLog.Contents {
			clone.Contents[index] = content
			clone.Contents[index].Data = slices.Clone(content.Data)
		}
	}
	return clone
}

func cloneRelayDiagnostics(diagnostics *model.RelayDiagnostics) *model.RelayDiagnostics {
	if diagnostics == nil {
		return nil
	}
	clone := *diagnostics
	clone.NonChatUsage = cloneNonChatObservation(diagnostics.NonChatUsage)
	clone.OutboundMaxTokens = clonePointer(diagnostics.OutboundMaxTokens)
	clone.OutputTextPresent = clonePointer(diagnostics.OutputTextPresent)
	clone.RoutingConflicts = slices.Clone(diagnostics.RoutingConflicts)
	clone.Task = cloneRelayTaskDiagnostics(diagnostics.Task)
	clone.Probe = cloneChannelProbeEvidence(diagnostics.Probe)
	clone.Network = cloneRelayNetworkDiagnostics(diagnostics.Network)
	if diagnostics.Attempts != nil {
		clone.Attempts = make([]model.RelayAttemptDiagnostics, len(diagnostics.Attempts))
		for index, attempt := range diagnostics.Attempts {
			clone.Attempts[index] = cloneRelayAttemptDiagnostics(attempt)
		}
	}
	return &clone
}

func cloneRelayAttemptDiagnostics(attempt model.RelayAttemptDiagnostics) model.RelayAttemptDiagnostics {
	clone := attempt
	clone.Network = cloneRelayNetworkDiagnostics(attempt.Network)
	clone.UpstreamError = clonePointer(attempt.UpstreamError)
	clone.OutboundMaxTokens = clonePointer(attempt.OutboundMaxTokens)
	clone.OutputTextPresent = clonePointer(attempt.OutputTextPresent)
	clone.Stream = cloneRelayStreamDiagnostics(attempt.Stream)
	clone.Task = cloneRelayTaskDiagnostics(attempt.Task)
	return clone
}

func cloneRelayStreamDiagnostics(stream *model.RelayStreamDiagnostics) *model.RelayStreamDiagnostics {
	if stream == nil {
		return nil
	}
	clone := *stream
	return &clone
}

func cloneRelayTaskDiagnostics(task *model.RelayTaskDiagnostics) *model.RelayTaskDiagnostics {
	if task == nil {
		return nil
	}
	clone := *task
	return &clone
}

func cloneRelayNetworkDiagnostics(network *model.RelayNetworkDiagnostics) *model.RelayNetworkDiagnostics {
	if network == nil {
		return nil
	}
	clone := *network
	clone.ConnectionReused = clonePointer(network.ConnectionReused)
	return &clone
}

func cloneChannelProbeEvidence(probe *model.ChannelProbeEvidence) *model.ChannelProbeEvidence {
	if probe == nil {
		return nil
	}
	clone := *probe
	clone.Network = cloneRelayNetworkDiagnostics(probe.Network)
	clone.RequestStream = clonePointer(probe.RequestStream)
	clone.RequestBudgetMS = clonePointer(probe.RequestBudgetMS)
	clone.RequestStartToDispatchMS = clonePointer(probe.RequestStartToDispatchMS)
	clone.ResponseHeadersMS = clonePointer(probe.ResponseHeadersMS)
	clone.FirstBodyByteMS = clonePointer(probe.FirstBodyByteMS)
	clone.FirstEffectiveOutputMS = clonePointer(probe.FirstEffectiveOutputMS)
	clone.ResponseCompleteMS = clonePointer(probe.ResponseCompleteMS)
	clone.TerminalMS = clonePointer(probe.TerminalMS)
	if probe.FinishReasons != nil {
		clone.FinishReasons = make(map[string]string, len(probe.FinishReasons))
		for key, value := range probe.FinishReasons {
			clone.FinishReasons[key] = value
		}
	}
	clone.Task = cloneRelayTaskDiagnostics(probe.Task)
	return &clone
}

func cloneNonChatUsageSummary(usage *transmodel.NonChatUsageSummary) *transmodel.NonChatUsageSummary {
	if usage == nil {
		return nil
	}
	clone := *usage
	clone.NonChatCounters = cloneNonChatCounters(usage.NonChatCounters)
	clone.Counts = cloneNonChatCounts(usage.Counts)
	clone.FirstByteMS = clonePointer(usage.FirstByteMS)
	clone.ResponseMS = clonePointer(usage.ResponseMS)
	return &clone
}

func cloneNonChatObservation(observation *transmodel.NonChatObservation) *transmodel.NonChatObservation {
	if observation == nil {
		return nil
	}
	clone := *observation
	clone.Processing = cloneNonChatCounters(observation.Processing)
	clone.Billed = cloneNonChatCounters(observation.Billed)
	clone.Units.SearchUnits = clonePointer(observation.Units.SearchUnits)
	if observation.Sources != nil {
		clone.Sources = make([]transmodel.NonChatUsageSource, len(observation.Sources))
		for index, source := range observation.Sources {
			clone.Sources[index] = source
			clone.Sources[index].Value = clonePointer(source.Value)
		}
	}
	clone.Issues = slices.Clone(observation.Issues)
	clone.Summary = *cloneNonChatUsageSummary(&observation.Summary)
	return &clone
}

func cloneNonChatCounters(counters transmodel.NonChatCounters) transmodel.NonChatCounters {
	return transmodel.NonChatCounters{
		InputTokens:  clonePointer(counters.InputTokens),
		OutputTokens: clonePointer(counters.OutputTokens),
		TotalTokens:  clonePointer(counters.TotalTokens),
	}
}

func cloneNonChatCounts(counts transmodel.NonChatCounts) transmodel.NonChatCounts {
	return transmodel.NonChatCounts{
		EmbeddingInputItems: clonePointer(counts.EmbeddingInputItems),
		EmbeddingVectors:    clonePointer(counts.EmbeddingVectors),
		EmbeddingDimensions: clonePointer(counts.EmbeddingDimensions),
		RerankDocuments:     clonePointer(counts.RerankDocuments),
		RerankTopN:          clonePointer(counts.RerankTopN),
		RerankResults:       clonePointer(counts.RerankResults),
	}
}

func clonePointer[T any](value *T) *T {
	if value == nil {
		return nil
	}
	clone := *value
	return &clone
}

var relayLogFlushLock sync.Mutex

var flushCh = make(chan struct{}, 1)

// notifyCh 缓冲待广播给实时订阅者的日志。RelayLogAdd 在每条日志写入时把日志
// 非阻塞地推入该 channel，由单个常驻分发 goroutine（见 startNotifyWorker）
// 顺序广播给订阅者。这样避免了每条日志都启动一个短命 goroutine（高 QPS 下的
// goroutine 风暴），并保证订阅者按写入顺序收到日志。channel 满时丢弃最新日志，
// 与 notifySubscribers 对慢订阅者的丢弃语义一致。
var notifyCh = make(chan model.RelayLogListItem, 1024)

type unavailableRelayLogMetadataWrite struct {
	relayLog model.RelayLog
	reason   string
}

var unavailableMetadataCh = make(chan unavailableRelayLogMetadataWrite, 128)

func startNotifyWorker(ctx context.Context) {
	go func() {
		for {
			select {
			case relayLogItem := <-notifyCh:
				notifySubscribers(relayLogItem)
			case <-ctx.Done():
				return
			}
		}
	}()
}

func startUnavailableMetadataWorker(ctx context.Context) {
	go func() {
		for {
			select {
			case pendingWrite := <-unavailableMetadataCh:
				if relayLogWasDiscardedByMaintenance(pendingWrite.relayLog) {
					continue
				}
				writeMetadata := func(writeContext context.Context) error {
					relayLogFlushLock.Lock()
					defer relayLogFlushLock.Unlock()
					if relayLogWasDiscardedByMaintenance(pendingWrite.relayLog) {
						return nil
					}
					persistUnavailableRelayLogMetadata(writeContext, pendingWrite.relayLog, pendingWrite.reason)
					return nil
				}
				if db.IsLogSQLite() {
					db.EnqueueWrite(db.WriteJob{Name: "relay_log_unavailable_metadata", Fn: writeMetadata})
				} else {
					_ = writeMetadata(context.Background())
				}
			case <-ctx.Done():
				return
			}
		}
	}()
}

func relayLogWasDiscardedByMaintenance(relayLog model.RelayLog) bool {
	return relayLog.QueueSequence > 0 && relayLog.QueueSequence <= relayLogDiscardThroughSequence.Load()
}

func enqueueUnavailableRelayLogMetadata(relayLog model.RelayLog, reason string) {
	releaseRelayLogCapturedPayloads(&relayLog)
	select {
	case unavailableMetadataCh <- unavailableRelayLogMetadataWrite{
		relayLog: relayLog,
		reason:   reason,
	}:
	default:
		relayLogPersistenceFailures.Add(1)
		relayLogLastPersistenceFailureAt.Store(time.Now().Unix())
		relayLogLastPersistenceError.Store("unavailable metadata fallback queue is full")
	}
}

// RunMaintenance serializes restore/cleanup operations with normal flushes.
// A full restore discards pre-restore pending logs and invalidates queued
// metadata fallbacks so old content cannot reappear after the restore commits.
func RunMaintenance(discardPending bool, operation func() error) error {
	if operation == nil {
		return nil
	}
	finish := BeginMaintenance(discardPending)
	err := operation()
	finish(err == nil)
	return err
}

// BeginMaintenance acquires the shared log-family barrier. The returned
// finish function must be called exactly once with the transaction result.
func BeginMaintenance(discardPending bool) func(success bool) {
	relayLogFlushLock.Lock()
	discardThroughSequence := relayLogEnqueueSequence.Load()
	return func(success bool) {
		if discardPending && success {
			relayLogDiscardThroughSequence.Store(discardThroughSequence)
			relayLogCacheLock.Lock()
			retainedLogs := relayLogCache[:0]
			for relayLogIndex := range relayLogCache {
				relayLog := relayLogCache[relayLogIndex]
				isPreMaintenanceLog := relayLog.QueueSequence == 0 || relayLog.QueueSequence <= discardThroughSequence
				if isPreMaintenanceLog {
					relayLogPendingContentBytes -= relayLogCapturedPayloadBytes(&relayLog)
					releaseRelayLogCapturedPayloads(&relayLog)
					continue
				}
				retainedLogs = append(retainedLogs, relayLog)
			}
			relayLogCache = retainedLogs
			if relayLogPendingContentBytes < 0 {
				relayLogPendingContentBytes = 0
			}
			relayLogCacheLock.Unlock()
		}
		relayLogFlushLock.Unlock()
	}
}

func triggerFlush() {
	select {
	case flushCh <- struct{}{}:
	default:
	}
}

// Pending-queue drain policy: crossing the soft byte budget or filling the
// record queue first triggers a flush and waits (bounded) for the backlog to
// make room. Only a timed-out wait or a genuinely oversized bundle degrades
// content to metadata-only.
const (
	relayLogPendingContentDrainPollInterval = 100 * time.Millisecond
	relayLogPendingContentDrainRetrigger    = 2 * time.Second

	// relayLogQueueStayedFullDropReason replaces the old "queue policy" text
	// when a record has to be displaced after the bounded wait failed. The
	// cause is the database not draining, not an arbitrary policy choice.
	relayLogQueueStayedFullDropReason = "log queue stayed full after a bounded flush wait (database slow or failing)"
)

// relayLogPendingContentDrainTimeout is a var so tests can shrink it.
var relayLogPendingContentDrainTimeout = 30 * time.Second

// relayLogQueueNeedsDrain reports whether admitting this bundle would cross the
// soft budget or fill the record queue. A single bundle larger than the soft
// budget is exempt: draining cannot make it fit, so it goes straight to the
// flush queue instead of waiting for an impossible condition.
func relayLogQueueNeedsDrain(payloadBytes int64, maxSize int) bool {
	if payloadBytes > relayLogPendingContentMaxBytes {
		return false
	}
	relayLogCacheLock.Lock()
	defer relayLogCacheLock.Unlock()
	return relayLogPendingContentBytes+payloadBytes > relayLogPendingContentMaxBytes ||
		len(relayLogCache) >= maxSize
}

func relayLogQueueHasRoomFor(payloadBytes int64, maxSize int) bool {
	relayLogCacheLock.Lock()
	defer relayLogCacheLock.Unlock()
	return relayLogPendingContentBytes+payloadBytes <= relayLogPendingContentMaxBytes &&
		len(relayLogCache) < maxSize
}

// waitForRelayLogQueueDrain triggers flushes and polls until the queue can hold
// the incoming bundle or the bounded wait budget runs out.
func waitForRelayLogQueueDrain(payloadBytes int64, maxSize int) bool {
	deadline := time.Now().Add(relayLogPendingContentDrainTimeout)
	lastTrigger := time.Time{}
	for {
		if relayLogQueueHasRoomFor(payloadBytes, maxSize) {
			return true
		}
		if !time.Now().Before(deadline) {
			return false
		}
		if time.Since(lastTrigger) >= relayLogPendingContentDrainRetrigger {
			triggerFlush()
			lastTrigger = time.Now()
		}
		time.Sleep(relayLogPendingContentDrainPollInterval)
	}
}

// relayLogDrainTimeoutReason builds the truthful degradation reason, appending
// the last persistence error when the flush itself reported one.
func relayLogDrainTimeoutReason() string {
	reason := fmt.Sprintf("log persistence did not drain within %s (database slow or failing)", relayLogPendingContentDrainTimeout)
	if stored := relayLogLastPersistenceError.Load(); stored != nil {
		if text, _ := stored.(string); text != "" {
			reason += ": " + text
		}
	}
	return reason
}

// writeRelayLogHardCapErrorLog records the last-resort degradation event. The
// running total is embedded in the message so the event stays observable
// without a schema change.
func writeRelayLogHardCapErrorLog(relayLogID int64, payloadBytes int64) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	entry := model.ErrorLog{
		Source: "backend",
		Level:  "error",
		Message: fmt.Sprintf(
			"relay log content degraded: pending content crossed the hard safety cap (%d MiB); relay_log_id=%d payload_bytes=%d hard_cap_degrade_total=%d",
			relayLogPendingContentHardMaxBytes()>>20,
			relayLogID,
			payloadBytes,
			relayLogContentHardCapDegrades.Load(),
		),
		Version: conf.Version,
	}
	if err := errorlog.Add(ctx, entry); err != nil {
		log.Warnf("failed to record relay log hard-cap degradation: %v", err)
	}
}

func StartFlushWorker(ctx context.Context) {
	startNotifyWorker(ctx)
	startUnavailableMetadataWorker(ctx)
	go func() {
		for {
			select {
			case <-flushCh:
				if db.IsLogSQLite() {
					db.EnqueueWrite(db.WriteJob{Name: "relay_log_flush", Fn: func(_ context.Context) error {
						return relayLogFlushToDB(context.Background())
					}})
				} else {
					if err := relayLogFlushToDB(context.Background()); err != nil {
						log.Warnf("async relay log flush failed: %v", err)
					}
				}
			case <-ctx.Done():
				_ = relayLogFlushToDB(context.Background())
				return
			}
		}
	}()
}

var relayLogSubscribers = make(map[chan model.RelayLogListItem]struct{})
var relayLogSubscribersLock sync.RWMutex

var relayLogStreamTokens = make(map[string]time.Time)
var relayLogStreamTokensLock sync.RWMutex

func RelayLogStreamTokenCreate() (string, error) {
	bytes := make([]byte, 32)
	if _, err := rand.Read(bytes); err != nil {
		return "", err
	}
	token := hex.EncodeToString(bytes)
	createdAt := time.Now()

	relayLogStreamTokensLock.Lock()
	relayLogStreamTokens[token] = createdAt
	relayLogStreamTokensLock.Unlock()

	return token, nil
}

func RelayLogStreamTokenVerify(token string) bool {
	now := time.Now()

	relayLogStreamTokensLock.Lock()
	createdAt, ok := relayLogStreamTokens[token]
	if !ok {
		relayLogStreamTokensLock.Unlock()
		return false
	}
	if now.Sub(createdAt) > relayLogStreamTokenTTL {
		delete(relayLogStreamTokens, token)
		relayLogStreamTokensLock.Unlock()
		return false
	}
	relayLogStreamTokensLock.Unlock()
	return true
}

func RelayLogStreamTokenRevoke(token string) {
	relayLogStreamTokensLock.Lock()
	delete(relayLogStreamTokens, token)
	relayLogStreamTokensLock.Unlock()
}

// PurgeExpiredStreamTokens 清理过期的 SSE 流 token（5 分钟 TTL）。
// 虽然 Verify 会惰性删除过期条目，但长期未访问的 token 会驻留；
// 周期主动清理防止 map 在高频创建 + 低频访问场景下无界增长。
func PurgeExpiredStreamTokens() int {
	now := time.Now()
	relayLogStreamTokensLock.Lock()
	defer relayLogStreamTokensLock.Unlock()

	deleted := 0
	for token, createdAt := range relayLogStreamTokens {
		if now.Sub(createdAt) > relayLogStreamTokenTTL {
			delete(relayLogStreamTokens, token)
			deleted++
		}
	}
	return deleted
}

func RelayLogSubscribe() chan model.RelayLogListItem {
	ch := make(chan model.RelayLogListItem, 10)
	relayLogSubscribersLock.Lock()
	relayLogSubscribers[ch] = struct{}{}
	relayLogSubscribersLock.Unlock()
	return ch
}

func RelayLogUnsubscribe(ch chan model.RelayLogListItem) {
	relayLogSubscribersLock.Lock()
	if _, ok := relayLogSubscribers[ch]; ok {
		delete(relayLogSubscribers, ch)
		close(ch)
	}
	relayLogSubscribersLock.Unlock()
}

func notifySubscribers(relayLogItem model.RelayLogListItem) {
	relayLogSubscribersLock.RLock()
	defer relayLogSubscribersLock.RUnlock()

	for ch := range relayLogSubscribers {
		select {
		case ch <- relayLogItem:
		default:
		}
	}
}

func relayLogStreamTokenCleanup(now time.Time) {
	relayLogStreamTokensLock.Lock()
	for token, createdAt := range relayLogStreamTokens {
		if now.Sub(createdAt) > relayLogStreamTokenTTL {
			delete(relayLogStreamTokens, token)
		}
	}
	relayLogStreamTokensLock.Unlock()
}

func relayLogFlushToDB(ctx context.Context) error {
	relayLogFlushLock.Lock()
	defer relayLogFlushLock.Unlock()

	relayLogCacheLock.Lock()
	if len(relayLogCache) == 0 {
		relayLogCacheLock.Unlock()
		return nil
	}
	batch := cloneRelayLogFlushBatch(relayLogCache)
	// 记录 batch 中最后一条日志的 ID，用于安全截断
	lastFlushedID := batch[len(batch)-1].ID
	// 记录每条缓存日志的待持久化载荷大小，供成功截断时精确扣减。
	pendingBytesByCacheID := make(map[int64]int64, len(relayLogCache))
	for i := range relayLogCache {
		pendingBytesByCacheID[relayLogCache[i].ID] = relayLogCapturedPayloadBytes(&relayLogCache[i])
	}
	relayLogCacheLock.Unlock()

	// 独立日志库被关闭（CloseLogDB）时 GetLogDB 返回 nil；此时不应写入，
	// 保留缓存等待下次（重开后）刷盘。共用主库模式下永远非 nil。
	conn := db.GetLogDB()
	if conn == nil {
		return nil
	}

	// Parent rows, indexed attempts, and all four boundary references are one
	// transaction. A failed flush leaves the cache intact for a safe retry.
	if err := persistRelayLogBatch(ctx, conn, batch); err != nil {
		relayLogPersistenceFailures.Add(1)
		relayLogLastPersistenceFailureAt.Store(time.Now().Unix())
		relayLogLastPersistenceError.Store(err.Error())
		return err
	}
	for _, record := range batch {
		record.PersistenceState = model.RelayLogPersistenceReady
		if record.TraceID != "" {
			UpdateLiveRequest(record.TraceID, func(entry *LiveRequest) { entry.State = "recorded"; entry.LogID = strconv.FormatInt(record.ID, 10) })
		}
		select {
		case notifyCh <- record.ToListItem():
		default:
			relayLogDroppedNotifications.Add(1)
		}
	}

	// Contents 已在缓存锁内复制到 batch，可安全释放其持有的载荷。
	releaseRelayLogFlushBatchPayloads(batch)

	relayLogCacheLock.Lock()
	// 安全截断：只移除 ID <= lastFlushedID 的前缀部分
	cutIdx := 0
	for i, l := range relayLogCache {
		if l.ID == lastFlushedID {
			cutIdx = i + 1
			break
		}
		if l.ID > lastFlushedID {
			// 遇到比 batch 更新的日志，说明截断点已过
			break
		}
	}
	if cutIdx > 0 {
		// 显式清空被截断前缀的大字段，避免底层数组仍被引用时拖住内存。
		for i := 0; i < cutIdx; i++ {
			relayLogPendingContentBytes -= pendingBytesByCacheID[relayLogCache[i].ID]
			relayLogCache[i].RequestContent = ""
			relayLogCache[i].ResponseContent = ""
			releaseRelayLogCapturedPayloads(&relayLogCache[i])
		}
		if relayLogPendingContentBytes < 0 {
			relayLogPendingContentBytes = 0
		}
		relayLogCache = relayLogCache[cutIdx:]
	}
	if len(relayLogCache) == 0 {
		relayLogCache = make([]model.RelayLog, 0, relayLogMaxSize)
	}
	relayLogCacheLock.Unlock()

	return nil
}

func RelayLogAdd(ctx context.Context, relayLog model.RelayLog) (logID int64, addErr error) {
	defer func() {
		UpdateLiveRequest(relayLog.TraceID, func(entry *LiveRequest) {
			entry.State = "unavailable"
			if addErr == nil {
				entry.State, entry.LogID = "recorded", fmt.Sprintf("%d", logID)
			}
		})
	}()
	enabled, err := setting.GetBool(model.SettingKeyRelayLogKeepEnabled)
	if err != nil {
		return 0, err
	}
	maxSize := relayLogMaxSize
	if !enabled {
		maxSize = relayLogMaxSizeNoDB
	}
	if relayLog.ID == 0 {
		relayLog.ID = snowflake.GenerateID()
	}
	if relayLog.QueueSequence == 0 {
		relayLog.QueueSequence = relayLogEnqueueSequence.Add(1)
	}
	if relayLog.PersistenceState == "" {
		relayLog.PersistenceState = model.RelayLogPersistencePending
	}

	logPersistenceActive := enabled && db.GetLogDB() != nil

	// Content must not be silently discarded just because the queue is
	// momentarily full or the byte budget is tight: flush first and wait
	// (bounded) for the backlog to drain before any degradation decision.
	drainTimedOut := false
	if logPersistenceActive {
		if payloadBytes := relayLogCapturedPayloadBytes(&relayLog); relayLogQueueNeedsDrain(payloadBytes, maxSize) {
			if !waitForRelayLogQueueDrain(payloadBytes, maxSize) {
				drainTimedOut = true
				log.Warnf("relay log queue did not drain within %s; content is degraded only if the soft budget is still exceeded", relayLogPendingContentDrainTimeout)
			}
		}
	}

	relayLogCacheLock.Lock()
	payloadBytes := prepareRelayLogContentForQueue(&relayLog, relayLogPendingContentBytes, !logPersistenceActive)
	degradedPayloadBytes := int64(0)
	hardCapDegraded := false
	if logPersistenceActive {
		switch {
		case relayLogBundleExceedsHardCap(payloadBytes, relayLogPendingContentBytes):
			// Last-resort memory guard: a stuck database plus a huge bundle
			// must not grow the heap without bound.
			hardCapDegraded = true
			degradedPayloadBytes = payloadBytes
			relayLogContentHardCapDegrades.Add(1)
			markRelayLogContentUnavailable(&relayLog, relayLogHardCapDegradeReason)
			payloadBytes = 0
		case drainTimedOut && relayLogBundleExceedsSoftBudget(payloadBytes, relayLogPendingContentBytes):
			// The bounded flush wait failed, so this is a persistence problem
			// (slow or failing database), not an arbitrary byte policy.
			markRelayLogContentUnavailable(&relayLog, relayLogDrainTimeoutReason())
			payloadBytes = 0
		}
	}
	var droppedRelayLog *model.RelayLog
	var droppedReason string
	needMemoryLogGC := false
	// Registered while the cache lock is held but executed after RelayLogAdd
	// returns (every early-return path unlocks first), so the error-log write
	// never runs on the hot-path lock.
	defer func() {
		if hardCapDegraded {
			writeRelayLogHardCapErrorLog(relayLog.ID, degradedPayloadBytes)
		}
	}()
	// GC 必须在锁外触发，避免阻塞日志热路径。
	defer func() {
		if needMemoryLogGC {
			runtime.GC()
		}
	}()

	// 应用队列丢弃策略，防止高 QPS 下内存无界增长（见 issue OOM 诊断报告）。
	if len(relayLogCache) >= maxSize {
		dropPolicy, _ := setting.GetString(model.SettingKeyRelayLogQueueDropPolicy)
		if dropPolicy == "" {
			dropPolicy = "oldest" // 默认丢弃最旧
		}
		if enabled {
			triggerFlush()
		}

		switch dropPolicy {
		case "disabled":
			// 阻塞触发刷盘（旧行为：满 200 触发异步 flush，本次直接返回）
			if enabled {
				relayLogCacheLock.Unlock()
				triggerFlush()
				releaseRelayLogCapturedPayloads(&relayLog)
				relayLogDroppedRecords.Add(1)
				enqueueUnavailableRelayLogMetadata(relayLog, relayLogQueueStayedFullDropReason)
				return relayLog.ID, nil
			}
			// 不保存到数据库时，保留最近一半并重建底层数组，
			// 否则旧数组仍引用被淘汰日志的大字段，内存无法回收。
			if halveMemoryLogCache(maxSize) {
				needMemoryLogGC = noteMemoryLogDimidiate()
			}
		case "oldest":
			// 丢弃最旧日志（推荐：保留最新的诊断数据）
			dropped := relayLogCache[0]
			droppedRelayLog = &dropped
			droppedReason = relayLogQueueStayedFullDropReason
			relayLogPendingContentBytes -= relayLogCapturedPayloadBytes(&relayLogCache[0])
			releaseRelayLogCapturedPayloads(&relayLogCache[0])
			relayLogCache = relayLogCache[1:]
			relayLogDroppedRecords.Add(1)
		case "newest":
			// 丢弃最新日志（保留历史序列完整性，但可能丢失最新错误）
			// 不追加新日志，直接返回
			relayLogCacheLock.Unlock()
			releaseRelayLogCapturedPayloads(&relayLog)
			relayLogDroppedRecords.Add(1)
			enqueueUnavailableRelayLogMetadata(relayLog, relayLogQueueStayedFullDropReason)
			return relayLog.ID, nil
		default:
			// 未知策略，回退到丢弃最旧
			dropped := relayLogCache[0]
			droppedRelayLog = &dropped
			droppedReason = relayLogQueueStayedFullDropReason
			relayLogPendingContentBytes -= relayLogCapturedPayloadBytes(&relayLogCache[0])
			releaseRelayLogCapturedPayloads(&relayLogCache[0])
			relayLogCache = relayLogCache[1:]
			relayLogDroppedRecords.Add(1)
		}
	}

	relayLogCache = append(relayLogCache, relayLog)
	relayLogPendingContentBytes += payloadBytes
	if relayLogPendingContentBytes < 0 {
		relayLogPendingContentBytes = 0
	}
	shouldFlush := enabled && len(relayLogCache) >= max(1, maxSize*3/4)
	relayLogCacheLock.Unlock()
	if shouldFlush {
		triggerFlush()
	}
	if enabled && droppedRelayLog != nil {
		enqueueUnavailableRelayLogMetadata(*droppedRelayLog, droppedReason)
	}

	// Notifications contain list metadata only; request bodies, response bodies,
	// and attachments never enter the live-stream fan-out queue.
	select {
	case notifyCh <- relayLog.ToListItem():
	default:
		relayLogDroppedNotifications.Add(1)
	}
	return relayLog.ID, nil
}

func RelayLogHealthSnapshot() model.RelayLogHealth {
	relayLogCacheLock.Lock()
	pendingRecords := len(relayLogCache)
	pendingContentBytes := relayLogPendingContentBytes
	oldestPendingAgeSeconds := int64(0)
	if pendingRecords > 0 && relayLogCache[0].Time > 0 {
		oldestPendingAgeSeconds = time.Now().Unix() - relayLogCache[0].Time
		if oldestPendingAgeSeconds < 0 {
			oldestPendingAgeSeconds = 0
		}
	}
	relayLogCacheLock.Unlock()

	lastPersistenceError := ""
	if storedError := relayLogLastPersistenceError.Load(); storedError != nil {
		lastPersistenceError, _ = storedError.(string)
	}
	usageContext, cancelUsage := context.WithTimeout(context.Background(), time.Second)
	logicalBytes, physicalBytes, physicalAvailable := relayLogContentStorageUsage(usageContext, db.GetLogDB())
	cancelUsage()
	contentBudgetBytes := int64(getRelayLogContentKeepSizeMB()) * 1024 * 1024
	return model.RelayLogHealth{
		PendingRecords:            pendingRecords,
		PendingContentBytes:       pendingContentBytes,
		OldestPendingAgeSeconds:   oldestPendingAgeSeconds,
		DroppedRecords:            relayLogDroppedRecords.Load(),
		DroppedNotifications:      relayLogDroppedNotifications.Load(),
		UnavailableContentBundles: relayLogUnavailableContentBundles.Load(),
		PersistenceFailures:       relayLogPersistenceFailures.Load(),
		LastPersistenceFailureAt:  relayLogLastPersistenceFailureAt.Load(),
		LastPersistenceError:      lastPersistenceError,
		ContentLogicalBytes:       logicalBytes,
		ContentPhysicalBytes:      physicalBytes,
		ContentPhysicalAvailable:  physicalAvailable,
		ContentBudgetBytes:        contentBudgetBytes,
	}
}

// RelayLogAttemptsAdd remains for compatibility with tests and legacy helper
// paths. Normal relay logging persists parent, attempts, blobs, and references
// atomically through RelayLogAdd + relayLogFlushToDB and must not call this
// helper separately.
func RelayLogAttemptsAdd(ctx context.Context, relayLogID int64, attempts []model.ChannelAttempt, logTime int64) error {
	if len(attempts) == 0 {
		return nil
	}
	enabled, err := setting.GetBool(model.SettingKeyRelayLogKeepEnabled)
	if err != nil {
		return err
	}
	if !enabled {
		return nil
	}
	rows := make([]model.RelayLogAttempt, 0, len(attempts))
	usedAttemptNumbers := make(map[int]struct{}, len(attempts))
	for _, attempt := range attempts {
		if attempt.AttemptNum > 0 {
			usedAttemptNumbers[attempt.AttemptNum] = struct{}{}
		}
	}
	nextFallbackAttemptNumber := 1
	for _, a := range attempts {
		if a.ChannelID == 0 {
			continue // 跳过无渠道归属的占位尝试
		}
		attemptNumber := a.AttemptNum
		if attemptNumber <= 0 {
			for {
				if _, alreadyUsed := usedAttemptNumbers[nextFallbackAttemptNumber]; !alreadyUsed {
					attemptNumber = nextFallbackAttemptNumber
					usedAttemptNumbers[attemptNumber] = struct{}{}
					nextFallbackAttemptNumber++
					break
				}
				nextFallbackAttemptNumber++
			}
		}
		rows = append(rows, model.RelayLogAttempt{
			RelayLogID:       relayLogID,
			AttemptNum:       attemptNumber,
			ChannelID:        a.ChannelID,
			ChannelKeyID:     a.ChannelKeyID,
			ChannelName:      a.ChannelName,
			ModelName:        a.ModelName,
			AdapterType:      a.AdapterType,
			Status:           string(a.Status),
			HTTPStatus:       a.HTTPStatus,
			RequestPrepared:  a.RequestPrepared,
			SendStarted:      a.SendStarted,
			RequestBytes:     a.RequestBytes,
			RequestComplete:  a.RequestComplete,
			ResponseReceived: a.ResponseReceived,
			ResponseBytes:    a.ResponseBytes,
			ResponseComplete: a.ResponseComplete,
			Duration:         a.Duration,
			Sticky:           a.Sticky,
			Msg:              a.Msg,
			Time:             logTime,
		})
	}
	if len(rows) == 0 {
		return nil
	}
	for i := range rows {
		escapeRelayLogRowText(&rows[i])
	}

	conn := db.GetLogDB()
	if conn == nil {
		return nil
	}
	return conn.WithContext(ctx).Create(&rows).Error
}

func RelayLogSaveDBTask(ctx context.Context) error {
	log.Debugf("relay log save db task started")
	startTime := time.Now()
	defer func() {
		log.Debugf("relay log save db task finished, save time: %s", time.Since(startTime))
	}()
	now := time.Now()
	defer relayLogStreamTokenCleanup(now)
	enabled, err := setting.GetBool(model.SettingKeyRelayLogKeepEnabled)
	if err != nil {
		return err
	}

	if enabled {
		if err := relayLogFlushToDB(ctx); err != nil {
			return err
		}
		if err := relayLogCleanup(ctx); err != nil {
			return err
		}
		return maintainRelayLogContent(ctx, db.GetLogDB())
	}

	// 日志关闭：清空数据库中所有历史日志以释放磁盘空间
	if err := relayLogCleanupAll(ctx); err != nil {
		log.Warnf("failed to cleanup all logs from DB: %v", err)
	}

	relayLogCacheLock.Lock()
	needMemoryLogGC := halveMemoryLogCache(relayLogMaxSizeNoDB) && noteMemoryLogDimidiate()
	relayLogCacheLock.Unlock()
	// GC 在锁外触发，避免阻塞定时任务。
	if needMemoryLogGC {
		runtime.GC()
	}

	return nil
}

// ApplyKeepEnabledChange 在「保留历史日志」开关变更后调整独立日志库连接：
//   - 关闭日志：先清空日志表释放空间，再断开独立日志库连接（释放文件句柄/连接池）；
//   - 开启日志：重连独立日志库。
//
// 仅在「独立日志库」模式下有实际效果；共用主库时 db.CloseLogDB/ReopenLogDB 均为
// 空操作，绝不会触碰主库连接。关闭日志后 RelayLogAdd 不再触发 DB 写入，因此断连安全。
func ApplyKeepEnabledChange(ctx context.Context, enabled bool) error {
	if !db.IsLogDBSeparate() {
		return nil
	}
	if enabled {
		return db.ReopenLogDB()
	}
	// 关闭：先清空（此时连接仍在），再断开。
	if err := relayLogCleanupAll(ctx); err != nil {
		log.Warnf("failed to clear logs before closing log DB: %v", err)
	}
	return db.CloseLogDB()
}

func relayLogCleanup(ctx context.Context) error {
	relayLogFlushLock.Lock()
	defer relayLogFlushLock.Unlock()
	conn := db.GetLogDB()
	if conn == nil {
		// 独立日志库已断开（如日志已关闭），无需清理。
		return nil
	}

	// Priority: keep count > keep period (days)
	keepCount, err := setting.GetInt(model.SettingKeyRelayLogKeepCount)
	if err != nil {
		return err
	}

	if keepCount > 0 {
		// Count-based cleanup with batch deletion (50% when over threshold)
		// Avoids high-frequency small deletes under heavy load
		var total int64
		if err := conn.Model(&model.RelayLog{}).Count(&total).Error; err != nil {
			return err
		}
		if total <= int64(keepCount) {
			return nil // Under threshold, no cleanup needed
		}
		// Delete 50% of current records to create buffer before next cleanup.
		// 先取出待删区间的边界 id（按 id 升序第 deleteCount 个），再以
		// `id < threshold` 做范围删除——走主键范围扫描，避免 `id IN (子查询)`
		// 在大表上重复扫描子查询结果集，显著加快清理速度。
		deleteCount := total / 2
		var thresholdID int64
		if err := conn.WithContext(ctx).Model(&model.RelayLog{}).
			Order("id ASC").
			Offset(int(deleteCount)).
			Limit(1).
			Pluck("id", &thresholdID).Error; err != nil {
			return err
		}
		if thresholdID == 0 {
			return nil
		}
		return conn.WithContext(ctx).Transaction(func(transaction *gorm.DB) error {
			if err := transaction.Where("relay_log_id < ?", thresholdID).Delete(&model.RelayLogContentRef{}).Error; err != nil {
				return err
			}
			if err := transaction.Where("relay_log_id < ?", thresholdID).Delete(&model.RelayLogAttempt{}).Error; err != nil {
				return err
			}
			if err := transaction.Where("id < ?", thresholdID).Delete(&model.RelayLog{}).Error; err != nil {
				return err
			}
			return deleteUnreferencedRelayLogContentBlobs(transaction)
		})
	}

	// Fallback to days-based cleanup
	keepPeriod, err := setting.GetInt(model.SettingKeyRelayLogKeepPeriod)
	if err != nil {
		return err
	}

	if keepPeriod <= 0 {
		return nil
	}

	cutoffTime := time.Now().Add(-time.Duration(keepPeriod) * 24 * time.Hour).Unix()
	return conn.WithContext(ctx).Transaction(func(transaction *gorm.DB) error {
		expiredLogIDs := transaction.Model(&model.RelayLog{}).Select("id").Where("time < ?", cutoffTime)
		if err := transaction.Where("relay_log_id IN (?)", expiredLogIDs).Delete(&model.RelayLogContentRef{}).Error; err != nil {
			return err
		}
		if err := transaction.Where("time < ?", cutoffTime).Delete(&model.RelayLogAttempt{}).Error; err != nil {
			return err
		}
		if err := transaction.Where("time < ?", cutoffTime).Delete(&model.RelayLog{}).Error; err != nil {
			return err
		}
		return deleteUnreferencedRelayLogContentBlobs(transaction)
	})
}

// relayLogCleanupAll 删除数据库中所有日志记录，用于日志关闭时释放磁盘空间。
//
// 使用 db.FastClearTable（TRUNCATE / DROP+重建）而非逐行 DELETE：百万级日志在
// SQLite + WAL + 单连接下逐行删可能耗时数十分钟，整表清空近乎瞬时。
//
// relay_log_attempts 与 relay_logs 无外键级联，必须显式清空，否则关闭日志后
// 残留的 attempts 孤儿行会在重新开启日志后被 analytics 的 INNER JOIN 排除，
// 造成"渠道×模型/利用率查不到历史数据"的假象。
func relayLogCleanupAll(ctx context.Context) error {
	relayLogFlushLock.Lock()
	defer relayLogFlushLock.Unlock()
	conn := db.GetLogDB()
	if conn == nil {
		// 独立日志库已断开（日志关闭场景）：无需清理。
		return nil
	}
	if err := clearAllRelayLogContentTables(ctx, conn); err != nil {
		return err
	}
	if err := db.FastClearTable(conn.WithContext(ctx), &model.RelayLogAttempt{}, "relay_log_attempts"); err != nil {
		return err
	}
	return db.FastClearTable(conn.WithContext(ctx), &model.RelayLog{}, "relay_logs")
}

// loadExcludedGroupSet 读取被屏蔽分组的设置（JSON 字符串数组），返回以分组
// 名称为键的集合。配置缺失或解析失败时返回空集合（即不屏蔽任何分组）。
//
// 设计说明：本系统中分组的 Name 即客户端请求时使用的“模型名”，日志的
// request_model_name 正是这个值（见 internal/relay/metrics.go 与
// op/group.GroupGetEnabledMapByEndpoint 的解析逻辑）。因此按分组名屏蔽日志
// 只需匹配 request_model_name，无需把分组解析为渠道集合，也不会因渠道被多个
// 分组共享而误伤其它分组的日志。
func loadExcludedGroupSet() map[string]struct{} {
	raw, err := setting.GetString(model.SettingKeyLogExcludedGroups)
	if err != nil || raw == "" {
		return nil
	}
	var names []string
	if err := json.Unmarshal([]byte(raw), &names); err != nil {
		return nil
	}
	if len(names) == 0 {
		return nil
	}
	set := make(map[string]struct{}, len(names))
	for _, name := range names {
		if name == "" {
			continue
		}
		set[name] = struct{}{}
	}
	if len(set) == 0 {
		return nil
	}
	return set
}

// RelayLogStreamExcluded 判断某条实时日志是否应在 SSE 流中被屏蔽。
// 供 streamLog 处理器在广播前过滤被屏蔽分组的日志。
func RelayLogStreamExcluded(requestModelName string) bool {
	excluded := loadExcludedGroupSet()
	if excluded == nil {
		return false
	}
	_, ok := excluded[requestModelName]
	return ok
}

// LogFilter 日志列表筛选参数
type LogFilter struct {
	StartTime *int
	EndTime   *int
	Model     string // 模糊匹配 request_model_name 或 actual_model_name
	// Models 指定一个或多个模型名做精确匹配（不区分大小写），命中
	// request_model_name 或 actual_model_name 任一即通过。与 Model 模糊
	// 匹配可共存，两者为 OR 关系（issue #117）。
	Models       []string
	ChannelID    *int
	APIKeyID     *int
	EndpointType string
	HasError     *bool // nil=全部, false=仅成功, true=仅失败
	// IncludeAttempts 控制 channel_id / HasError 过滤是否"穿透"到单次尝试维度。
	// 为 true 时，"在渠道A 失败→重试到B 成功"的请求也会被 ChannelID=A 命中，
	// HasError=true 也会命中整体成功但含失败尝试的请求（issue #67）。
	IncludeAttempts bool
	// IsTest 控制"测试日志"过滤：nil=全部, true=仅测试, false=仅非测试（issue #82）。
	IsTest *bool
	// HasImage 控制"含图"过滤：nil=全部, true=仅含图（image_count>0）, false=仅无图（v2.8.14）。
	HasImage *bool
}

// logHasFailedAttempt 报告该日志是否存在任意一次失败的渠道尝试。
func logHasFailedAttempt(l model.RelayLog) bool {
	for _, a := range l.Attempts {
		if a.Status == model.AttemptFailed {
			return true
		}
	}
	return false
}

// logMatchesAttemptChannel 报告该日志是否在指定渠道上有过尝试（任意状态）。
// 成败维度由调用方经 HasError 单独判定，避免 ChannelID 与 HasError 语义耦合。
func logMatchesAttemptChannel(l model.RelayLog, channelID int) bool {
	for _, a := range l.Attempts {
		if a.ChannelID == channelID {
			return true
		}
	}
	return false
}

// RelayLogList 查询日志列表，支持可选的筛选条件
// 返回轻量条目，不包含 request_content 和 response_content 大字段
func RelayLogList(ctx context.Context, filter LogFilter, page, pageSize int) ([]model.RelayLogListItem, error) {
	enabled, err := setting.GetBool(model.SettingKeyRelayLogKeepEnabled)
	if err != nil {
		return nil, err
	}
	hasFilter := filter.StartTime != nil || filter.EndTime != nil ||
		filter.Model != "" || len(filter.Models) > 0 || filter.ChannelID != nil ||
		filter.APIKeyID != nil || filter.EndpointType != "" || filter.HasError != nil ||
		filter.IsTest != nil || filter.HasImage != nil
	// modelsLower 预计算 Models 的 小写集合，供缓存路径与 DB 路径共用。
	modelsLower := make(map[string]struct{}, len(filter.Models))
	for _, m := range filter.Models {
		if m = strings.TrimSpace(m); m != "" {
			modelsLower[strings.ToLower(m)] = struct{}{}
		}
	}
	excludedGroups := loadExcludedGroupSet()

	matchesFilter := func(log model.RelayLog) bool {
		if filter.StartTime != nil && log.Time < int64(*filter.StartTime) {
			return false
		}
		if filter.EndTime != nil && log.Time > int64(*filter.EndTime) {
			return false
		}
		if excludedGroups != nil {
			if _, ok := excludedGroups[log.RequestModelName]; ok {
				return false
			}
		}
		// 模型过滤：Model（模糊）与 Models（精确，不区分大小写）为 OR 关系。
		// 二者均设置时命中任一即通过；均未设置时跳过。issue #117。
		if filter.Model != "" || len(modelsLower) > 0 {
			ok := false
			if filter.Model != "" {
				modelLower := strings.ToLower(filter.Model)
				if strings.Contains(strings.ToLower(log.RequestModelName), modelLower) ||
					strings.Contains(strings.ToLower(log.ActualModelName), modelLower) {
					ok = true
				}
			}
			if !ok && len(modelsLower) > 0 {
				if _, hit := modelsLower[strings.ToLower(log.RequestModelName)]; hit {
					ok = true
				} else if _, hit := modelsLower[strings.ToLower(log.ActualModelName)]; hit {
					ok = true
				}
			}
			if !ok {
				return false
			}
		}
		if filter.ChannelID != nil {
			if log.ChannelId == *filter.ChannelID {
				// 顶层渠道命中，直接通过
			} else if filter.IncludeAttempts && logMatchesAttemptChannel(log, *filter.ChannelID) {
				// 该请求在某次尝试中用到了目标渠道，命中（成败由 HasError 单独判定）
			} else {
				return false
			}
		}
		if filter.APIKeyID != nil && log.RequestAPIKeyID != *filter.APIKeyID {
			return false
		}
		if filter.EndpointType != "" && log.EndpointType != filter.EndpointType {
			return false
		}
		if filter.HasError != nil {
			if *filter.HasError {
				// 只看"失败"：整体失败 或（开启穿透时）任一次尝试失败
				if log.Error == "" && !(filter.IncludeAttempts && logHasFailedAttempt(log)) {
					return false
				}
			} else {
				// 只看"成功"：整体成功 且（开启穿透时）不含失败尝试
				if log.Error != "" {
					return false
				}
				if filter.IncludeAttempts && logHasFailedAttempt(log) {
					return false
				}
			}
		}
		if filter.IsTest != nil && log.IsTest != *filter.IsTest {
			return false
		}
		if filter.HasImage != nil && (log.ImageCount > 0) != *filter.HasImage {
			return false
		}
		return true
	}

	// 锁内只做一次预分配的整体拷贝（单次 memmove，无分支、无扩容），尽量缩短
	// 与热路径 RelayLogAdd 争用同一把 Mutex 的时间；时间过滤移到锁外执行。
	relayLogCacheLock.Lock()
	snapshot := make([]model.RelayLog, len(relayLogCache))
	copy(snapshot, relayLogCache)
	relayLogCacheLock.Unlock()

	// 在锁外按条件过滤（保持原始顺序：旧 -> 新）
	var cachedLogs []model.RelayLog
	if hasFilter || excludedGroups != nil {
		cachedLogs = make([]model.RelayLog, 0, len(snapshot))
		for _, log := range snapshot {
			if !matchesFilter(log) {
				continue
			}
			cachedLogs = append(cachedLogs, log)
		}
	} else {
		cachedLogs = snapshot
	}

	// 排序键统一为 (time DESC, id DESC)：Time 是请求开始时间，ID 是入队时才
	// 生成的雪花 ID——晚入队的兜底/挂起日志（Time 很旧但 ID 最大）曾因此卡在
	// 列表顶部。缓存此前依赖入队序，同样受影响，这里统一按时间排序。
	slices.SortFunc(cachedLogs, func(a, b model.RelayLog) int {
		return cmp.Or(cmp.Compare(b.Time, a.Time), cmp.Compare(b.ID, a.ID))
	})

	cacheCount := len(cachedLogs)
	offset := (page - 1) * pageSize
	cacheIDs := make([]int64, 0, cacheCount)
	for _, log := range cachedLogs {
		cacheIDs = append(cacheIDs, log.ID)
	}

	var result []model.RelayLogListItem

	// 缓存已按 (time, id) 降序，直接按偏移切片分页。
	if offset < cacheCount {
		cacheTake := min(pageSize, cacheCount-offset)
		for index := offset; index < offset+cacheTake; index++ {
			result = append(result, cachedLogs[index].ToListItem())
		}
	}

	// 如果启用了日志保存，缓存不够时从数据库补充。
	// conn 可能为 nil（独立日志库已被 CloseLogDB 断开），此时只返回缓存结果。
	conn := db.GetLogDB()
	if enabled && conn != nil {
		remaining := pageSize - len(result)
		if remaining > 0 {
			dbOffset := 0
			if offset > cacheCount {
				dbOffset = offset - cacheCount
			}

			query := conn.WithContext(ctx).
				Select("id", "time", "request_model_name", "request_api_key_id", "request_api_key_name",
					"client_ip", "reported_client_ip", "reported_client_ip_source",
					"endpoint_type", "channel_id", "channel_name", "actual_model_name",
					"input_tokens", "output_tokens", "input_tokens_est", "output_tokens_est",
					"non_chat_usage", "unattributed_token", "billed_token",
					"usage_reported_requests", "usage_partial_requests", "usage_billed_requests", "usage_invalid_requests",
					"embedding_input_items", "embedding_input_observed", "embedding_vectors", "embedding_vectors_observed",
					"rerank_documents", "rerank_documents_observed", "rerank_results", "rerank_results_observed",
					"image_count", "upstream_model",
					"semantic_cache_hit", "cache_read_tokens",
					"reasoning_effort", "reasoning_tokens", "reasoning_chars", "usage_state",
					"ftut", "use_time",
					"cost", "billing_window", "http_status", "generation_outcome", "upstream_outcome",
					"persistence_state", "client_delivery_state", "termination_cause", "provider_termination_reason",
					"client_write_bytes", "client_write_complete", "content_state",
					"error", "attempts", "total_attempts", "is_test", "diagnostics")
			if filter.StartTime != nil {
				query = query.Where("time >= ?", *filter.StartTime)
			}
			if filter.EndTime != nil {
				query = query.Where("time <= ?", *filter.EndTime)
			}
			if len(excludedGroups) > 0 {
				names := make([]string, 0, len(excludedGroups))
				for name := range excludedGroups {
					names = append(names, name)
				}
				query = query.Where("request_model_name NOT IN ?", names)
			}
			if filter.Model != "" || len(modelsLower) > 0 {
				// Model（模糊）与 Models（精确，不区分大小写）为 OR 关系（issue #117）。
				// 用 LOWER() 比较，兼容 SQLite/MySQL/Postgres。
				// GORM 不会自动给 OR 组加括号，这里用 Raw 子句包裹以免与其它 WHERE
				// 条件（AND）发生优先级错误。
				var conds []string
				var args []any
				if filter.Model != "" {
					modelPattern := "%" + strings.ToLower(filter.Model) + "%"
					conds = append(conds, "LOWER(request_model_name) LIKE ?", "LOWER(actual_model_name) LIKE ?")
					args = append(args, modelPattern, modelPattern)
				}
				if len(modelsLower) > 0 {
					names := make([]string, 0, len(modelsLower))
					for n := range modelsLower {
						names = append(names, n)
					}
					conds = append(conds, "LOWER(request_model_name) IN ?", "LOWER(actual_model_name) IN ?")
					args = append(args, names, names)
				}
				clause := strings.Join(conds, " OR ")
				query = query.Where("("+clause+")", args...)
			}
			if filter.ChannelID != nil {
				if filter.IncludeAttempts {
					// 顶层渠道 或 该请求在目标渠道上有过任意尝试（成败由 HasError 单独判定）
					query = query.Where(
						"channel_id = ? OR EXISTS (SELECT 1 FROM relay_log_attempts WHERE relay_log_id = relay_logs.id AND channel_id = ?)",
						*filter.ChannelID, *filter.ChannelID,
					)
				} else {
					query = query.Where("channel_id = ?", *filter.ChannelID)
				}
			}
			if filter.APIKeyID != nil {
				query = query.Where("request_api_key_id = ?", *filter.APIKeyID)
			}
			if filter.EndpointType != "" {
				query = query.Where("endpoint_type = ?", filter.EndpointType)
			}
			if filter.HasError != nil {
				if *filter.HasError {
					if filter.IncludeAttempts {
						// 整体失败 或 含任意失败尝试
						query = query.Where("error != '' OR EXISTS (SELECT 1 FROM relay_log_attempts WHERE relay_log_id = relay_logs.id AND status = ?)", string(model.AttemptFailed))
					} else {
						query = query.Where("error != ''")
					}
				} else {
					if filter.IncludeAttempts {
						// 整体成功 且 不含任何失败尝试
						query = query.Where("(error = '' OR error IS NULL) AND NOT EXISTS (SELECT 1 FROM relay_log_attempts WHERE relay_log_id = relay_logs.id AND status = ?)", string(model.AttemptFailed))
					} else {
						query = query.Where("error = '' OR error IS NULL")
					}
				}
			}

			if filter.IsTest != nil {
				if *filter.IsTest {
					query = query.Where("is_test = true")
				} else {
					query = query.Where("is_test = false OR is_test IS NULL")
				}
			}
			if filter.HasImage != nil {
				if *filter.HasImage {
					query = query.Where("image_count > 0")
				} else {
					query = query.Where("image_count = 0 OR image_count IS NULL")
				}
			}
			// 缓存里的日志通常也已经落库。DB 只补缓存之外的行，避免跨页时
			// 把缓存已返回的记录再带回一遍，导致前端去重后每页新增不足。
			if len(cacheIDs) > 0 {
				query = query.Where("id NOT IN ?", cacheIDs)
			}

			var dbLogs []model.RelayLogListItem
			// 与缓存路径统一按 (time, id) 降序：同秒日志再按 ID 定序，保证
			// 展示顺序 = 时间顺序，不再受入队/落库时机差异影响。
			if err := query.Order("time DESC").Order("id DESC").Offset(dbOffset).Limit(remaining).Find(&dbLogs).Error; err != nil {
				return nil, err
			}
			// semantic_cache_hit / cache_read_tokens 已在写入时落库，直接返回，
			// 无需读取并重新解析 response_content 大字段。
			result = append(result, dbLogs...)
		}
	}

	// 合并防御：缓存/DB 两路边界交错时（晚入队日志半新半旧），整体再稳定
	// 排序一次，保证任一消费方拿到的页内顺序都严格按 (time, id) 降序。
	slices.SortStableFunc(result, func(a, b model.RelayLogListItem) int {
		return cmp.Or(cmp.Compare(b.Time, a.Time), cmp.Compare(b.ID, a.ID))
	})

	return result, nil
}

// RecentEndpointRequestObservations returns bounded network evidence from
// already-recorded real relay attempts. It never reads request/response blobs.
func RecentEndpointRequestObservations(ctx context.Context, channelID, limit int) ([]model.ChannelEndpointRequestObservation, error) {
	if channelID <= 0 {
		return nil, fmt.Errorf("channel ID must be positive")
	}
	if limit <= 0 {
		return nil, fmt.Errorf("endpoint observation limit must be positive")
	}
	if limit > 100 {
		limit = 100
	}
	logPage, err := RelayLogList(ctx, LogFilter{
		ChannelID:       &channelID,
		IncludeAttempts: true,
	}, 1, 100)
	if err != nil {
		return nil, fmt.Errorf("list recent relay attempts for channel %d: %w", channelID, err)
	}

	result := make([]model.ChannelEndpointRequestObservation, 0, limit)
	for _, entry := range logPage {
		if entry.Diagnostics == nil {
			continue
		}
		attemptStatuses := make(map[int]model.ChannelAttempt, len(entry.Attempts))
		for _, attempt := range entry.Attempts {
			if attempt.ChannelID == channelID {
				attemptStatuses[attempt.AttemptNum] = attempt
			}
		}
		for _, attempt := range entry.Diagnostics.Attempts {
			if attempt.ChannelID != channelID || attempt.EndpointID == "" || attempt.Network == nil {
				continue
			}
			observation := model.ChannelEndpointRequestObservation{
				EndpointID:     attempt.EndpointID,
				Protocol:       attempt.Protocol,
				Model:          attempt.Model,
				Attempt:        attempt.Attempt,
				StartedAt:      attempt.StartedAt,
				EndedAt:        attempt.EndedAt,
				TerminalSource: attempt.TerminalSource,
				Network:        attempt.Network,
			}
			if observation.StartedAt == 0 {
				observation.StartedAt = attempt.Network.PreparationAt
			}
			if recorded, ok := attemptStatuses[attempt.Attempt]; ok {
				observation.HTTPStatus = recorded.HTTPStatus
				observation.Status = string(recorded.Status)
			}
			if attempt.UpstreamError != nil {
				observation.ErrorCode = attempt.UpstreamError.Code
				if observation.ErrorCode == "" {
					observation.ErrorCode = attempt.UpstreamError.Category
				}
			}
			result = append(result, observation)
		}
	}

	slices.SortStableFunc(result, func(a, b model.ChannelEndpointRequestObservation) int {
		return cmp.Compare(b.StartedAt, a.StartedAt)
	})
	if len(result) > limit {
		result = result[:limit]
	}
	return result, nil
}

// SetCacheForTest replaces the in-memory relay log cache for testing.
// Returns a cleanup function that restores the previous cache.
func SetCacheForTest(logs []model.RelayLog) func() {
	relayLogCacheLock.Lock()
	old := relayLogCache
	oldPendingContentBytes := relayLogPendingContentBytes
	relayLogCache = make([]model.RelayLog, len(logs))
	copy(relayLogCache, logs)
	relayLogPendingContentBytes = 0
	for index := range relayLogCache {
		relayLogPendingContentBytes += relayLogCapturedPayloadBytes(&relayLogCache[index])
	}
	relayLogCacheLock.Unlock()
	return func() {
		relayLogCacheLock.Lock()
		relayLogCache = old
		relayLogPendingContentBytes = oldPendingContentBytes
		relayLogCacheLock.Unlock()
	}
}

func RelayLogCacheReadTokens(responseContent string) int {
	usage, ok := cacheusage.ParseProviderPromptCacheUsageSignals(responseContent)
	if !ok || usage.CachedTokens <= 0 {
		return 0
	}
	return int(usage.CachedTokens)
}

func RelayLogClear(ctx context.Context) error {
	relayLogFlushLock.Lock()
	defer relayLogFlushLock.Unlock()
	discardThroughSequence := relayLogEnqueueSequence.Load()
	relayLogDiscardThroughSequence.Store(discardThroughSequence)
	relayLogCacheLock.Lock()
	retainedLogs := relayLogCache[:0]
	for index := range relayLogCache {
		relayLog := relayLogCache[index]
		if relayLog.QueueSequence > discardThroughSequence {
			retainedLogs = append(retainedLogs, relayLog)
			continue
		}
		relayLogPendingContentBytes -= relayLogCapturedPayloadBytes(&relayLog)
		releaseRelayLogCapturedPayloads(&relayLog)
	}
	relayLogCache = retainedLogs
	if relayLogPendingContentBytes < 0 {
		relayLogPendingContentBytes = 0
	}
	relayLogCacheLock.Unlock()
	conn := db.GetLogDB()
	if conn == nil {
		// 独立日志库已断开（后台日志关闭中）：内存缓存已清，无需触碰数据库。
		return nil
	}
	// 整表清空走 FastClearTable，避免百万级逐行 DELETE 卡住数十分钟。
	// 同步清空 relay_log_attempts，避免残留孤儿行（其 relay_log_id 指向已删
	// 的 relay_logs）被 analytics 的 INNER JOIN 排除，造成统计莫名消失。
	if err := clearAllRelayLogContentTables(ctx, conn); err != nil {
		return err
	}
	if err := db.FastClearTable(conn.WithContext(ctx), &model.RelayLogAttempt{}, "relay_log_attempts"); err != nil {
		return err
	}
	return db.FastClearTable(conn.WithContext(ctx), &model.RelayLog{}, "relay_logs")
}

// RelayLogClearContents 清空所有历史日志的 request_content / response_content
// 大字段，保留全部元数据（token、cost、渠道、时间、attempts 等）。用于在关闭
// 「记录请求/响应内容」开关后立即释放存量磁盘占用，而不必等待 retention 逐行删除。
//
// 同时清空内存缓存中的大字段（在途未刷盘的日志），保证开关生效后缓存里也不残留。
// relay_log_attempts 不受影响——它不含大字段。
func RelayLogClearContents(ctx context.Context) error {
	relayLogFlushLock.Lock()
	defer relayLogFlushLock.Unlock()
	clearThroughSequence := relayLogEnqueueSequence.Load()
	// 清空内存缓存中在途日志的大字段。
	relayLogCacheLock.Lock()
	for i := range relayLogCache {
		if relayLogCache[i].QueueSequence > clearThroughSequence {
			continue
		}
		payloadBytes := relayLogCapturedPayloadBytes(&relayLogCache[i])
		relayLogCache[i].RequestContent = ""
		relayLogCache[i].ResponseContent = ""
		relayLogCache[i].ContentState = model.RelayLogContentStateExpired
		relayLogPendingContentBytes -= payloadBytes
		releaseRelayLogCapturedPayloads(&relayLogCache[i])
	}
	if relayLogPendingContentBytes < 0 {
		relayLogPendingContentBytes = 0
	}
	relayLogCacheLock.Unlock()

	conn := db.GetLogDB()
	if conn == nil {
		// 独立日志库已断开：内存缓存已清，无需触碰数据库。
		return nil
	}
	return conn.WithContext(ctx).Transaction(func(transaction *gorm.DB) error {
		if err := transaction.Where("1 = 1").Delete(&model.RelayLogContentRef{}).Error; err != nil {
			return err
		}
		if err := transaction.Where("1 = 1").Delete(&model.RelayLogContentBlob{}).Error; err != nil {
			return err
		}
		return transaction.Model(&model.RelayLog{}).
			Where("1 = 1").
			Updates(map[string]any{
				"request_content":           "",
				"response_content":          "",
				"content_state":             model.RelayLogContentStateExpired,
				"content_unavailable_error": "",
			}).Error
	})
}

// RelayLogGetByID 根据ID获取完整日志详情（包含 request_content 和 response_content）
func RelayLogGetByID(ctx context.Context, id int64) (*model.RelayLog, error) {
	return relayLogGetByID(ctx, id, false)
}

// RelayLogPreviewByID loads bounded client previews and metadata for other
// boundaries. The existing full detail API remains available to API consumers.
func RelayLogPreviewByID(ctx context.Context, id int64) (*model.RelayLog, error) {
	return relayLogGetByID(ctx, id, true)
}

func relayLogGetByID(ctx context.Context, id int64, preview bool) (*model.RelayLog, error) {
	// 在缓存中查找的闭包：日志库关闭或 DB 未命中时回落到内存缓存。
	lookupCache := func() (*model.RelayLog, error) {
		relayLogCacheLock.Lock()
		defer relayLogCacheLock.Unlock()
		for i := range relayLogCache {
			if relayLogCache[i].ID == id {
				cached := relayLogCache[i]
				// Hydration must not mutate the cache's shared slice.
				cached.Contents = append([]model.RelayLogCapturedContent(nil), cached.Contents...)
				if preview {
					prepareCachedRelayLogPreview(&cached)
					return &cached, nil
				}
				hydrateCachedRelayLogContents(&cached)
				if usage, ok := cacheusage.ParseProviderPromptCacheUsageSignals(cached.ResponseContent); ok {
					cached.SemanticCacheHit = usage.SemanticCacheHit
					if !usage.SemanticCacheHit {
						cached.CacheReadTokens = int(usage.CachedTokens)
					}
				}
				return &cached, nil
			}
		}
		return nil, nil
	}

	if cached, err := lookupCache(); err != nil || cached != nil {
		return cached, err
	}
	conn := db.GetLogDB()
	if conn == nil {
		return nil, nil
	}

	var relayLog model.RelayLog
	query := conn.WithContext(ctx).Where("id = ?", id)
	if preview {
		query = query.Omit("request_content", "response_content")
	}
	if err := query.First(&relayLog).Error; err != nil {
		if !errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, err
		}
		return lookupCache()
	}
	if preview {
		// SUBSTR is supported by all three database backends. Limit characters
		// at the database boundary, then cap UTF-8 bytes before returning JSON.
		var legacy struct{ RequestContent, ResponseContent string }
		if err := conn.WithContext(ctx).Model(&model.RelayLog{}).Where("id = ?", id).
			Select("SUBSTR(request_content, 1, ?) AS request_content, SUBSTR(response_content, 1, ?) AS response_content", RelayLogPreviewBytes+1, RelayLogPreviewBytes+1).
			Scan(&legacy).Error; err != nil {
			return nil, err
		}
		relayLog.RequestContent, relayLog.RequestContentTruncated = limitPreviewText(legacy.RequestContent)
		relayLog.ResponseContent, relayLog.ResponseContentTruncated = limitPreviewText(legacy.ResponseContent)
		if err := hydrateRelayLogPreview(ctx, conn, &relayLog); err != nil {
			return nil, err
		}
		return &relayLog, nil
	}
	if usage, ok := cacheusage.ParseProviderPromptCacheUsageSignals(relayLog.ResponseContent); ok {
		relayLog.SemanticCacheHit = usage.SemanticCacheHit
		if !usage.SemanticCacheHit {
			relayLog.CacheReadTokens = int(usage.CachedTokens)
		}
	}
	if err := hydrateRelayLogContents(ctx, conn, &relayLog); err != nil {
		return nil, err
	}
	return &relayLog, nil
}
