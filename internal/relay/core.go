package relay

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/my-search/my-ai-gateway/internal/masking"
	"github.com/my-search/my-ai-gateway/internal/models"
	"github.com/my-search/my-ai-gateway/internal/relay/logsvc"
)

// RelayCore is the candidate routing engine (Java CandidateRouter + RelayService).
type RelayCore struct {
	Store          DataStore
	RouteResolver  *RouteResolver
	LatencyTracker *LatencyTracker
	ContentMgr     *StreamContentManager
	MetricsFn      func(model, channel, result string, latencyMs int64)
	CircuitSkipFn  func(scope string)
	CircuitCheckFn func(ctx context.Context, candidate RoutingCandidate) (broken bool, scope string)
	CircuitTripFn  func(ctx context.Context, modelID, channelID, channelModelID int64, apiKeyID *int64, protocol string)
	// TriggerProbeFn mirrors CandidateRouter.triggerProbeForCandidates.
	TriggerProbeFn func(channelID int64)
	// LastUsedFn updates channel_model.last_used_at and api_keys.last_used_at.
	ChannelModelLastUsedFn func(ctx context.Context, channelModelID int64)
	GatewayKeyLastUsedFn   func(ctx context.Context, authHeader string)
	// RateLimitFn / usage estimation guards remain internal.
	LogWriter *logsvc.LogWriter

	// PreprocessDeps supplies prompt-injection / model-flag lookups.
	PreprocessDeps PreprocessDeps

	// MaskingEnabledFn reports whether data masking (脱敏) is on, read per
	// request from the system configuration (masking_enabled, default off).
	// While it is on, what goes upstream has its secrets and personal data
	// swapped for placeholders (internal/masking), and the vendor's answer
	// has them swapped back, streams included: the client and the logs see
	// the real thing, the upstream never does. Nil means off.
	MaskingEnabledFn func() bool

	// baseTransport is the connection-pool placeholder template: it is never
	// used for real requests, only cloned per dynamic timeout value
	// (ResponseHeaderTimeout depends on the per-model dynamic first-byte
	// timeout, so it cannot be a fixed field on a shared Transport).
	baseTransport *http.Transport
	// clientCache maps timeoutMs -> transport clone so connection pools are
	// reused while the dynamic timeout stays stable.
	clientMu         sync.Mutex
	clientCache      map[int64]*http.Client
	maxCachedClients int

	// StreamIdleTimeoutMs bounds the gap between two raw reads once the first
	// byte has arrived. Zero means "use StreamIdleTimeoutMs"; it is a field so
	// tests and future config can tighten it without waiting minutes.
	StreamIdleTimeoutMs int64
	// StreamNoProgressTimeoutMs bounds how long a stream may keep moving
	// without ever yielding content. Zero means "use StreamNoProgressTimeoutMs".
	// See the constant's comment for why the idle timeout alone is not enough.
	StreamNoProgressTimeoutMs int64

	mu               sync.Mutex
	streamUsage      map[string][3]int
	streamTranslate  *StreamTranslateStates
	firstByteArrival sync.Map // traceID -> int64 (unix millis)
}

// NewRelayCore creates the engine.
func NewRelayCore(store DataStore) *RelayCore {
	return &RelayCore{
		Store:           store,
		RouteResolver:   NewRouteResolver(store),
		LatencyTracker:  NewLatencyTrackerFixed(DefaultMinTimeoutMs, DefaultMaxTimeoutMs),
		ContentMgr:      NewStreamContentManager(),
		streamUsage:     map[string][3]int{},
		streamTranslate: NewStreamTranslateStates(),
		// Transport-level timeouts protect against stuck upstream connections
		// (Java applies CONNECT_TIMEOUT_MILLIS=5000 via Netty options and
		// per-request timeouts via Reactor timeout operators).
		// ResponseHeaderTimeout covers "TCP accepted but no response headers"
		// which is otherwise unprotected in the per-first-byte approach. It is
		// set per request via clientFor() to the model's dynamic timeout
		// (system-config min/max clamped avg*3), see LatencyTracker.GetTimeout.
		baseTransport: &http.Transport{
			MaxIdleConns:          100,
			MaxIdleConnsPerHost:   10,
			IdleConnTimeout:       30 * time.Second,
			TLSHandshakeTimeout:   10 * time.Second,
			ResponseHeaderTimeout: time.Duration(DefaultMaxTimeoutMs) * time.Millisecond,
			TLSClientConfig:       &tls.Config{MinVersion: tls.VersionTLS12},
		},
		clientCache:      map[int64]*http.Client{},
		maxCachedClients: 16,
	}
}

// maskingOn says data masking is on for this request: the system switch is
// read per call, so turning it on in settings takes effect at once.
func (c *RelayCore) maskingOn() bool {
	return c.MaskingEnabledFn != nil && c.MaskingEnabledFn()
}

// clientFor returns an http.Client whose ResponseHeaderTimeout equals the
// dynamic per-model first-byte timeout (LatencyTracker.GetTimeout: system
// config min/max clamped avg*3). Transports are cloned from baseTransport so
// each distinct timeout value keeps its own connection pool; the cache is
// bounded and old clients' idle connections are released when it overflows.
func (c *RelayCore) clientFor(timeoutMs int64) *http.Client {
	c.clientMu.Lock()
	defer c.clientMu.Unlock()
	if cli, ok := c.clientCache[timeoutMs]; ok {
		return cli
	}
	if len(c.clientCache) >= c.maxCachedClients {
		for k, cli := range c.clientCache {
			cli.CloseIdleConnections()
			delete(c.clientCache, k)
		}
	}
	tr := c.baseTransport.Clone()
	tr.ResponseHeaderTimeout = time.Duration(timeoutMs) * time.Millisecond
	cli := &http.Client{Transport: tr}
	c.clientCache[timeoutMs] = cli
	return cli
}

// ---------------------------------------------------------------------------
// Non-stream relay (Java CandidateRouter.executeRelay + tryCandidates)
// ---------------------------------------------------------------------------

// RelayResult is the non-stream outcome: body plus the HTTP status to return.
type RelayResult struct {
	Body         string
	StatusCode   int
	Interrupted  bool
	ClientFormat string
}

// RelayNonStream runs the non-stream routing loop.
func (c *RelayCore) RelayNonStream(ctx context.Context, req *InternalRequest, authHeader, headersJSON, rawBody string) RelayResult {
	traceID := genTraceID()
	startTime := time.Now()
	clientFormat := req.ClientAPIFormat

	gwKeyID, _ := validateGatewayKey(ctx, c.Store, authHeader)
	c.LogTraceStart(ctx, traceID, req.Model, gwKeyID, headersJSON, rawBody, ClientProtocol(req))
	if gwKeyID == 0 {
		if c.LogWriter != nil {
			c.LogWriter.WriteFail(ctx, traceID, req.Model, 0, "auth", "无效或缺失的 API Key", 0, nil, 0)
		}
		return RelayResult{Body: BuildErrorBody(clientFormat, "无效或缺失的 API Key", "authentication_error", 401), StatusCode: 401}
	}

	// Java RelayService.relayNonStream applies the preprocessor chain here.
	ApplyPromptInjections(ctx, c.PreprocessDeps, req)
	PreprocessMediaInvalidation(ctx, c.PreprocessDeps, req)
	ApplyReasoningEffortOverride(ctx, c.PreprocessDeps, req)

	routingCtx := c.RouteResolver.ResolveModelRouting(ctx, req.Model)
	candidates := c.RouteResolver.BuildCandidates(ctx, req)
	c.triggerProbeForCandidates(candidates)
	if routingCtx.ModelID == 0 || len(candidates) == 0 {
		if c.LogWriter != nil {
			c.LogWriter.WriteFail(ctx, traceID, req.Model, gwKeyID, "error", "没有可用的路由候选", 0, nil, 0)
		}
		return RelayResult{Body: BuildErrorBody(clientFormat,
			"没有可用的路由候选（关联的渠道/API Key/模型均不可用）", "api_error", 503), StatusCode: 503}
	}

	// Java applies a 600s ceiling over the whole candidate loop.
	deadline := startTime.Add(MaxTotalTimeoutMs * time.Millisecond)
	if d, ok := ctx.Deadline(); !ok || d.After(deadline) {
		var cancel context.CancelFunc
		ctx, cancel = context.WithDeadline(ctx, deadline)
		defer cancel()
	}

	// 候选顺序已由 BuildCandidates 按入口模型策略 + 小组策略排定（小组在队列中
	// 保持连续），这里按序尝试即可；失败/跳过即前进到下一条，等价于原先「每次
	// 从剩余候选中挑选」的语义，且不会打散小组。
	retryIndex := 0
	var lastErr error
	interrupted := false
	remaining := append([]RoutingCandidate(nil), candidates...)

	for len(remaining) > 0 {
		// Stop before dispatching another candidate once the parent context is
		// done: every further attempt would fail instantly with the same error,
		// turning one interrupted request into a trace that reads as "all
		// candidates failed". A cancellation is reported as an interruption; the
		// global 600s ceiling stays a plain timeout.
		if err := ctx.Err(); err != nil {
			lastErr = err
			interrupted = isCanceledError(err)
			break
		}

		candidate := remaining[0]

		if scope := c.circuitBreakScope(ctx, candidate); scope != "" {
			slog.Info("已熔断跳过", "channel", candidate.ChannelName, "model", candidate.ModelName,
				"key", candidate.APIKeyName, "scope", scope, "retryIndex", retryIndex)
			if c.CircuitSkipFn != nil {
				c.CircuitSkipFn(scope)
			}
			c.logPhase(ctx, traceID, gwKeyID, candidate, req, PhaseSkip,
				scope+"跳过 "+candidateLabel(candidate), retryIndex, nil, nil)
			remaining = removeCandidate(remaining, candidate)
			retryIndex++
			continue
		}

		if unsupported := UnsupportedMediaTypes(req, candidate.Input); len(unsupported) > 0 {
			c.logPhase(ctx, traceID, gwKeyID, candidate, req, PhaseSkip,
				"当前模型不支持请求中含有的这些类型："+strings.Join(unsupported, "、")+" 因此跳过 "+candidateLabel(candidate), retryIndex, nil, nil)
			remaining = removeCandidate(remaining, candidate)
			retryIndex++
			continue
		}

		if tooLarge, estimated := ExceedsContextLimit(req, candidate.ContextLength); tooLarge {
			c.logPhase(ctx, traceID, gwKeyID, candidate, req, PhaseSkip,
				fmt.Sprintf("请求上下文约 %d tokens，超出模型上下文 %d（含 %d 容差）因此跳过 %s",
					estimated, candidate.ContextLength, ContextToleranceTokens, candidateLabel(candidate)),
				retryIndex, nil, nil)
			remaining = removeCandidate(remaining, candidate)
			retryIndex++
			continue
		}

		slog.Info("路由决策", "channel", candidate.ChannelName, "model", candidate.ModelName,
			"key", candidate.APIKeyName, "retryIndex", retryIndex)

		effort := resolveEffectiveEffort(req, candidate)
		c.logPhase(ctx, traceID, gwKeyID, candidate, req, PhaseStart,
			"路由到 "+candidateLabel(candidate), retryIndex, effort, nil)

		provider := c.resolveProvider(candidate, req.ClientAPIFormat)
		maxAttempts := routingCtx.MaxAttempts

		body, firstByteMs, err := c.invokeCandidateWithRetries(ctx, traceID, gwKeyID, req, candidate, provider,
			retryIndex, maxAttempts, authHeader, false)
		if err != nil {
			var nre *NonRetryableProviderError
			if errors.As(err, &nre) {
				slog.Warn("候选返回请求级错误，不触发熔断，直接重路由", "channel", candidate.ChannelName,
					"status", nre.HTTPStatus)
				c.logPhase(ctx, traceID, gwKeyID, candidate, req, PhaseSkip,
					"请求级错误跳过 "+candidateLabel(candidate)+" 原因: "+err.Error(), retryIndex, nil, nil)
				remaining = removeCandidate(remaining, candidate)
				lastErr = err
				retryIndex++
				continue
			}
			// Cancellation is not a candidate fault: break out immediately and
			// report an interruption instead of tripping the breaker, logging a
			// "retries exhausted" skip, and cascading to the remaining members.
			if isCanceledError(err) {
				slog.Info("请求上下文已取消，终止候选循环", "channel", candidate.ChannelName,
					"retryIndex", retryIndex, "remaining", len(remaining))
				lastErr = err
				interrupted = true
				break
			}
			// The global 600s ceiling (or a caller deadline) expiring mid-attempt
			// is likewise not this candidate's fault: the attempt was killed by
			// our own budget, not by a slow or broken upstream. Stop the loop and
			// report a plain timeout instead of tripping the breaker.
			if isParentBudgetError(ctx, err) {
				slog.Info("请求总预算已耗尽，终止候选循环", "channel", candidate.ChannelName,
					"retryIndex", retryIndex, "remaining", len(remaining))
				lastErr = err
				break
			}
			slog.Warn("候选失败（重试耗尽）", "channel", candidate.ChannelName, "error", err)
			c.handleFailure(ctx, req, candidate)
			remaining = removeCandidate(remaining, candidate)
			lastErr = err
			skipReason := "重试耗尽跳过 "
			if isEmptyContentError(err) {
				skipReason = "空 200 跳过 "
			}
			c.logPhase(ctx, traceID, gwKeyID, candidate, req, PhaseSkip,
				skipReason+candidateLabel(candidate)+" 原因: "+err.Error(), retryIndex, nil, nil)
			retryIndex++
			continue
		}

		elapsed := time.Since(startTime).Milliseconds()
		c.markLastUsed(ctx, candidate, authHeader)
		c.recordLatency(candidate, firstByteMs, elapsed)
		if c.MetricsFn != nil {
			c.MetricsFn(req.Model, candidate.ChannelName, "success", elapsed)
		}

		transformed := TransformResponse(body, provider, clientFormat, req.Model)
		pt, ct, tt := extractUsageFromResponse(body)
		if c.LogWriter != nil {
			c.LogWriter.WriteSuccess(ctx, traceID, candidate.APIKeyName, req.Model,
				candidate.ModelName, candidate.ChannelName, gwKeyID,
				"请求成功", elapsed, firstByteMs, retryIndex, pt, ct, tt, candidate.RouteSource)
		}
		return RelayResult{Body: transformed, StatusCode: 200, ClientFormat: clientFormat}
	}

	elapsed := time.Since(startTime).Milliseconds()
	if interrupted {
		if c.LogWriter != nil {
			c.LogWriter.WriteInterrupted(ctx, traceID, req.Model, gwKeyID, InterruptedMessage, elapsed, retryIndex)
		}
		if c.MetricsFn != nil {
			c.MetricsFn(req.Model, "", "interrupted", elapsed)
		}
		// The caller is gone, so nobody reads this body; returning it keeps the
		// HTTP layer's status honest instead of dressing the cancel up as a 503.
		return RelayResult{
			Body:         BuildErrorBody(clientFormat, InterruptedMessage, "api_error", StatusClientClosedRequest),
			StatusCode:   StatusClientClosedRequest,
			Interrupted:  true,
			ClientFormat: clientFormat,
		}
	}

	failMsg := buildFailMessage(lastErr)
	if isEmptyContentError(lastErr) {
		failMsg = EmptyUpstreamContentMessage
	}
	if c.LogWriter != nil {
		c.LogWriter.WriteFail(ctx, traceID, req.Model, gwKeyID, "error", failMsg, elapsed, nil, retryIndex)
	}
	if c.MetricsFn != nil {
		c.MetricsFn(req.Model, "", "fail", elapsed)
	}
	return RelayResult{Body: BuildErrorBody(clientFormat, failMsg, "api_error", 503), StatusCode: 503, ClientFormat: clientFormat}
}

// invokeCandidateWithRetries mirrors CandidateRouter.invokeCandidateWithRetries.
// It returns the (already provider-formatted) body and the first-byte latency.
func (c *RelayCore) invokeCandidateWithRetries(ctx context.Context, traceID string, gwKeyID int64,
	req *InternalRequest, candidate RoutingCandidate, provider string,
	retryIndex, maxAttempts int, authHeader string, stream bool) (string, *int64, error) {

	var lastErr error
	for attempt := 1; attempt <= maxAttempts; attempt++ {
		attemptStart := time.Now()
		timeoutMs := c.LatencyTracker.GetTimeout(candidate.ChannelID, candidate.ChannelModelID)
		if timeoutMs < NonStreamMinTimeoutMs {
			timeoutMs = NonStreamMinTimeoutMs
		}
		c.firstByteArrival.Delete(traceID)

		attemptCtx, cancel := context.WithTimeout(ctx, time.Duration(timeoutMs)*time.Millisecond)
		body, status, fbMs, err := c.callProvider(ctx, attemptCtx, req, candidate, provider, traceID, timeoutMs)
		cancel()

		if err == nil && strings.TrimSpace(body) == "" {
			slog.Warn("候选返回空 200，判为候选故障且不重试", "channel", candidate.ChannelName, "model", candidate.ModelName,
				"attempt", attempt, "maxAttempts", maxAttempts)
			return "", nil, &EmptyContentError{}
		}
		if err == nil {
			return body, fbMs, nil
		}

		_ = status
		attemptDuration := time.Since(attemptStart).Milliseconds()

		// A canceled parent context is not an upstream fault: the candidate never
		// got a chance to answer. Retrying is pointless (every attempt would fail
		// instantly), and recording the configured timeout as a first-byte sample
		// would poison the adaptive timeout with fake 30-60s latencies.
		if isCanceledError(err) {
			slog.Info("请求上下文已取消，中止候选重试", "channel", candidate.ChannelName,
				"model", candidate.ModelName, "attempt", attempt, "elapsedMs", attemptDuration)
			return "", nil, err
		}

		// The parent budget (global 600s ceiling / caller deadline) expiring
		// mid-attempt is not an upstream fault either: retrying is pointless and
		// recording the configured timeout would poison the adaptive timeout.
		if isParentBudgetError(ctx, err) {
			slog.Info("请求总预算已耗尽，中止候选重试", "channel", candidate.ChannelName,
				"model", candidate.ModelName, "attempt", attempt, "elapsedMs", attemptDuration)
			return "", nil, err
		}

		// A request-level fault (400/413/422) is not a latency signal: the model
		// answered promptly and correctly rejected the request, so recording the
		// configured timeout as a first-byte sample would poison the adaptive
		// timeout with fake 30-60s latencies. This mirrors the streaming path,
		// where the same check precedes RecordTimeout.
		var nre *NonRetryableProviderError
		if errors.As(err, &nre) {
			return "", nil, err
		}

		// An empty 200 is a candidate fault (trips the breaker) but not a timeout:
		// one attempt only, and no fake latency sample in the adaptive timeout.
		if isEmptyContentError(err) {
			return "", nil, err
		}

		c.LatencyTracker.RecordTimeout(candidate.ChannelID, candidate.ChannelModelID, timeoutMs)
		slog.Warn("候选尝试失败", "attempt", attempt, "maxAttempts", maxAttempts,
			"channel", candidate.ChannelName, "key", candidate.APIKeyName,
			"model", candidate.ModelName, "elapsedMs", attemptDuration, "error", err)

		if attempt < maxAttempts {
			c.logPhase(ctx, traceID, gwKeyID, candidate, req, PhaseRetry,
				fmt.Sprintf("第 %d 次失败: %s，准备第 %d 次重试", attempt, err.Error(), attempt+1),
				retryIndex, nil, &attemptDuration)
			lastErr = err
			continue
		}
		return "", nil, err
	}
	if lastErr != nil {
		return "", nil, lastErr
	}
	return "", nil, errors.New("max attempts reached")
}

// callProvider performs one upstream non-stream call, returning body, status and
// the first-byte latency in ms (measured when the first body byte arrives).
func (c *RelayCore) callProvider(ctx context.Context, attemptCtx context.Context,
	req *InternalRequest, candidate RoutingCandidate, provider, traceID string, timeoutMs int64) (string, int, *int64, error) {

	upstreamBody := BuildProviderRequest(ReqForCandidate(req, candidate), provider)
	if c.maskingOn() {
		// 脱敏开启：发往上游的请求体中，机密与个人信息换成占位符。
		upstreamBody = masking.MaskBody(upstreamBody)
	}
	endpoint := buildProviderURL(candidate, provider, req.EndpointPath)
	headers := buildProviderHeaders(candidate, provider)

	started := time.Now()
	httpReq, err := http.NewRequestWithContext(attemptCtx, http.MethodPost, endpoint, bytes.NewReader([]byte(upstreamBody)))
	if err != nil {
		return "", 0, nil, err
	}
	for k, v := range headers {
		httpReq.Header.Set(k, v)
	}

	resp, err := c.clientFor(timeoutMs).Do(httpReq)
	if err != nil {
		return "", 0, nil, err
	}
	defer resp.Body.Close()

	var firstByte *int64
	buf := make([]byte, 0, 4096)
	readBuf := make([]byte, 4096)
	for {
		n, readErr := resp.Body.Read(readBuf)
		if n > 0 {
			if firstByte == nil {
				fb := time.Since(started).Milliseconds()
				firstByte = &fb
			}
			buf = append(buf, readBuf[:n]...)
		}
		if readErr != nil {
			if readErr == io.EOF {
				break
			}
			return "", resp.StatusCode, firstByte, readErr
		}
	}

	if isRequestFaultStatus(resp.StatusCode) {
		return "", resp.StatusCode, firstByte, NewNonRetryableError(resp.StatusCode, c.restoreUpstream(string(buf)))
	}
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		return c.restoreUpstream(string(buf)), resp.StatusCode, firstByte, nil
	}
	return "", resp.StatusCode, firstByte,
		fmt.Errorf("Provider error: %d body: %s", resp.StatusCode, c.restoreUpstream(string(buf)))
}

// restoreUpstream puts the masked values back in an upstream response body.
// Unconditional by design (magpie's rule): a value masked while the switch
// was on must come back even if it was turned off mid-flight, and Restore
// is the text unchanged whenever nothing was ever stored.
func (c *RelayCore) restoreUpstream(body string) string {
	return masking.RestoreBody(body)
}

// ---------------------------------------------------------------------------
// Stream relay (Java CandidateRouter.executeStreamRelay + tryStreamCandidates)
// ---------------------------------------------------------------------------

// StreamSink receives translated client events.
type StreamSink struct {
	OnEvent func(event, data string)
	OnDone  func()
	OnError func(err error)
}

// RelayStream runs the streaming routing loop.
func (c *RelayCore) RelayStream(ctx context.Context, req *InternalRequest, authHeader, headersJSON, rawBody string,
	internalClient bool, sink StreamSink) {

	traceID := genTraceID()
	startTime := time.Now()
	clientFormat := req.ClientAPIFormat

	gwKeyID, _ := validateGatewayKey(ctx, c.Store, authHeader)
	c.LogTraceStart(ctx, traceID, req.Model, gwKeyID, headersJSON, rawBody, ClientProtocol(req))
	if gwKeyID == 0 {
		if c.LogWriter != nil {
			c.LogWriter.WriteFail(ctx, traceID, req.Model, 0, "auth", "无效或缺失的 API Key", 0, nil, 0)
		}
		if sink.OnError != nil {
			sink.OnError(errors.New("无效或缺失的 API Key"))
		}
		return
	}

	ApplyPromptInjections(ctx, c.PreprocessDeps, req)
	PreprocessMediaInvalidation(ctx, c.PreprocessDeps, req)
	ApplyReasoningEffortOverride(ctx, c.PreprocessDeps, req)

	routingCtx := c.RouteResolver.ResolveModelRouting(ctx, req.Model)
	candidates := c.RouteResolver.BuildCandidates(ctx, req)
	c.triggerProbeForCandidates(candidates)
	if routingCtx.ModelID == 0 || len(candidates) == 0 {
		if c.LogWriter != nil {
			c.LogWriter.WriteFail(ctx, traceID, req.Model, gwKeyID, "error", "没有可用的路由候选", 0, nil, 0)
		}
		if sink.OnError != nil {
			sink.OnError(errors.New("没有可用的路由候选"))
		}
		return
	}

	// Same 600s ceiling over the whole candidate loop as RelayNonStream. Without
	// it a stream that keeps the idle timer alive with heartbeats would run
	// forever: the server sets IdleTimeout 0 for SSE and the candidate loop has
	// no other bound, so isParentBudgetError() below would never fire.
	deadline := startTime.Add(MaxTotalTimeoutMs * time.Millisecond)
	if d, ok := ctx.Deadline(); !ok || d.After(deadline) {
		var cancel context.CancelFunc
		ctx, cancel = context.WithDeadline(ctx, deadline)
		defer cancel()
	}

	// 候选顺序已由 BuildCandidates 排定（小组保持连续），按序尝试即可。
	retryIndex := 0
	var lastErr error
	interrupted := false
	remaining := append([]RoutingCandidate(nil), candidates...)
	currentReq := req
	finalLogged := false

	for len(remaining) > 0 {
		// Same guard as the non-stream loop: once the parent context is done,
		// dispatching more members only manufactures identical instant failures.
		if err := ctx.Err(); err != nil {
			lastErr = err
			interrupted = isCanceledError(err)
			break
		}

		candidate := remaining[0]

		if scope := c.circuitBreakScope(ctx, candidate); scope != "" {
			slog.Info("已熔断跳过", "channel", candidate.ChannelName, "model", candidate.ModelName,
				"key", candidate.APIKeyName, "scope", scope, "retryIndex", retryIndex)
			if c.CircuitSkipFn != nil {
				c.CircuitSkipFn(scope)
			}
			c.logPhase(ctx, traceID, gwKeyID, candidate, currentReq, PhaseSkip,
				scope+"跳过 "+candidateLabel(candidate), retryIndex, nil, nil)
			remaining = removeCandidate(remaining, candidate)
			retryIndex++
			continue
		}

		if unsupported := UnsupportedMediaTypes(currentReq, candidate.Input); len(unsupported) > 0 {
			c.logPhase(ctx, traceID, gwKeyID, candidate, currentReq, PhaseSkip,
				"当前模型不支持请求中含有的这些类型："+strings.Join(unsupported, "、")+" 因此跳过 "+candidateLabel(candidate), retryIndex, nil, nil)
			remaining = removeCandidate(remaining, candidate)
			retryIndex++
			continue
		}

		if tooLarge, estimated := ExceedsContextLimit(currentReq, candidate.ContextLength); tooLarge {
			c.logPhase(ctx, traceID, gwKeyID, candidate, currentReq, PhaseSkip,
				fmt.Sprintf("请求上下文约 %d tokens，超出模型上下文 %d（含 %d 容差）因此跳过 %s",
					estimated, candidate.ContextLength, ContextToleranceTokens, candidateLabel(candidate)),
				retryIndex, nil, nil)
			remaining = removeCandidate(remaining, candidate)
			retryIndex++
			continue
		}

		slog.Info("流式路由决策", "channel", candidate.ChannelName, "model", candidate.ModelName,
			"key", candidate.APIKeyName, "retryIndex", retryIndex)

		effort := resolveEffectiveEffort(currentReq, candidate)
		c.logPhase(ctx, traceID, gwKeyID, candidate, currentReq, PhaseStart,
			"流式路由到 "+candidateLabel(candidate), retryIndex, effort, nil)

		provider := c.resolveProvider(candidate, req.ClientAPIFormat)
		if internalClient && sink.OnEvent != nil {
			sink.OnEvent("", BuildRoutingProgressJSON("trying", candidate.ChannelType,
				candidate.ChannelName, candidate.APIKeyName, candidate.ModelName, retryIndex, ""))
		}

		// The translator state lives for the whole trace across candidates.
		state := c.streamTranslate.GetOrCreate(traceID, provider, clientFormat)
		acc := &streamAccumulator{}
		firstByte := c.streamCandidateLoop(ctx, traceID, gwKeyID, currentReq, candidate, provider,
			routingCtx.MaxAttempts, authHeader, internalClient, clientFormat, state, acc, sink, startTime)

		if firstByte.err == nil {
			elapsed := time.Since(startTime).Milliseconds()
			c.markLastUsed(ctx, candidate, authHeader)
			c.recordLatency(candidate, firstByte.firstByteMs, elapsed)

			pt, ct, tt := acc.promptTokens, acc.completionTokens, acc.totalTokens
			resultMsg := "流式请求成功"
			if pt == 0 && ct == 0 && tt == 0 {
				if content := acc.content.String(); content != "" {
					ct = max(1, len([]rune(content))/2)
					tt = ct
					resultMsg = "流式请求成功（用量为估算值）"
				}
			}
			if c.LogWriter != nil {
				c.LogWriter.WriteSuccess(ctx, traceID, candidate.APIKeyName, currentReq.Model,
					candidate.ModelName, candidate.ChannelName, gwKeyID,
					resultMsg, elapsed, firstByte.firstByteMs, retryIndex, pt, ct, tt, candidate.RouteSource)
			}
			if c.MetricsFn != nil {
				c.MetricsFn(currentReq.Model, candidate.ChannelName, "success", elapsed)
			}
			c.ContentMgr.Clear(traceID)
			c.streamTranslate.Clear(traceID)
			finalLogged = true
			if sink.OnDone != nil {
				sink.OnDone()
			}
			return
		}

		// Failure of this candidate: splice accumulated content into the request.
		accumulated := c.ContentMgr.GetAndClear(traceID)
		if accumulated != "" {
			currentReq = BuildRequestWithContext(req, accumulated)
		}

		var nre *NonRetryableProviderError
		if errors.As(firstByte.err, &nre) {
			slog.Warn("流式候选返回请求级错误，不触发熔断，直接重路由", "channel", candidate.ChannelName,
				"status", nre.HTTPStatus)
			c.logPhase(ctx, traceID, gwKeyID, candidate, req, PhaseSkip,
				"请求级错误跳过 "+candidateLabel(candidate)+" 原因: "+firstByte.err.Error(), retryIndex, nil, nil)
			remaining = removeCandidate(remaining, candidate)
			lastErr = firstByte.err
			retryIndex++
			if internalClient && sink.OnEvent != nil {
				sink.OnEvent("", BuildRoutingProgressJSON("switching", candidate.ChannelType,
					candidate.ChannelName, candidate.APIKeyName, candidate.ModelName, retryIndex, firstByte.err.Error()))
			}
			continue
		}

		// Cancellation is not a candidate fault (see the non-stream loop).
		if isCanceledError(firstByte.err) {
			slog.Info("请求上下文已取消，终止流式候选循环", "channel", candidate.ChannelName,
				"retryIndex", retryIndex, "remaining", len(remaining))
			lastErr = firstByte.err
			interrupted = true
			break
		}
		// The parent budget expiring mid-attempt is not this candidate's fault
		// either (see the non-stream loop).
		if isParentBudgetError(ctx, firstByte.err) {
			slog.Info("请求总预算已耗尽，终止流式候选循环", "channel", candidate.ChannelName,
				"retryIndex", retryIndex, "remaining", len(remaining))
			lastErr = firstByte.err
			break
		}

		slog.Warn("流式候选失败（重试耗尽）", "channel", candidate.ChannelName, "error", firstByte.err)
		c.handleFailure(ctx, currentReq, candidate)
		remaining = removeCandidate(remaining, candidate)
		lastErr = firstByte.err
		skipReason := "重试耗尽跳过 "
		if isEmptyContentError(firstByte.err) {
			skipReason = "空 200 跳过 "
		}
		c.logPhase(ctx, traceID, gwKeyID, candidate, req, PhaseSkip,
			skipReason+candidateLabel(candidate)+" 原因: "+firstByte.err.Error(), retryIndex, nil, nil)
		retryIndex++
		if internalClient && sink.OnEvent != nil {
			sink.OnEvent("", BuildRoutingProgressJSON("switching", candidate.ChannelType,
				candidate.ChannelName, candidate.APIKeyName, candidate.ModelName, retryIndex, firstByte.err.Error()))
		}
	}

	c.ContentMgr.Clear(traceID)
	c.streamTranslate.Clear(traceID)
	elapsed := time.Since(startTime).Milliseconds()

	if interrupted {
		if c.LogWriter != nil {
			c.LogWriter.WriteInterrupted(ctx, traceID, req.Model, gwKeyID, InterruptedMessage, elapsed, retryIndex)
		}
		if c.MetricsFn != nil {
			c.MetricsFn(req.Model, "", "interrupted", elapsed)
		}
		// The stream is already dead on the client side; the sink's error event
		// goes nowhere, so it is only attempted for non-interrupted failures.
		return
	}

	failMsg := buildFailMessage(lastErr)
	if isEmptyContentError(lastErr) {
		failMsg = EmptyUpstreamContentMessage
	}
	if c.LogWriter != nil {
		c.LogWriter.WriteFail(ctx, traceID, req.Model, gwKeyID, "error", failMsg,
			elapsed, nil, retryIndex)
	}
	if c.MetricsFn != nil {
		c.MetricsFn(req.Model, "", "fail", elapsed)
	}
	if !finalLogged && sink.OnError != nil {
		sink.OnError(errors.New(failMsg))
	}
}

type streamResult struct {
	err         error
	firstByteMs *int64
}

type streamAccumulator struct {
	content          strings.Builder
	promptTokens     int
	completionTokens int
	totalTokens      int
}

// streamIdleMs resolves the effective per-read idle timeout.
func (c *RelayCore) streamIdleMs() time.Duration {
	if c.StreamIdleTimeoutMs > 0 {
		return time.Duration(c.StreamIdleTimeoutMs) * time.Millisecond
	}
	return StreamIdleTimeoutMs * time.Millisecond
}

// streamNoProgressMs resolves the effective no-content-progress timeout.
func (c *RelayCore) streamNoProgressMs() time.Duration {
	if c.StreamNoProgressTimeoutMs > 0 {
		return time.Duration(c.StreamNoProgressTimeoutMs) * time.Millisecond
	}
	return StreamNoProgressTimeoutMs * time.Millisecond
}

// streamCandidateLoop runs one candidate's attempts, converting and forwarding
// events to the client through the sink.
func (c *RelayCore) streamCandidateLoop(ctx context.Context, traceID string, gwKeyID int64,
	req *InternalRequest, candidate RoutingCandidate, provider string,
	maxAttempts int, authHeader string, internalClient bool, clientFormat string,
	state StreamTranslateState, acc *streamAccumulator, sink StreamSink, startTime time.Time) streamResult {

	var lastErr error
	var firstByteMs *int64

	for attempt := 1; attempt <= maxAttempts; attempt++ {
		attemptStart := time.Now()
		timeoutMs := c.LatencyTracker.GetTimeout(candidate.ChannelID, candidate.ChannelModelID)
		c.firstByteArrival.Delete(traceID)
		currentReq := req

		err, fb := c.callProviderStream(ctx, req, candidate, provider, timeoutMs, internalClient,
			clientFormat, state, acc, sink, traceID, startTime)
		if fb != nil {
			firstByteMs = fb
		}
		if err == nil {
			return streamResult{firstByteMs: firstByteMs}
		}
		lastErr = err

		var nre *NonRetryableProviderError
		if errors.As(err, &nre) {
			return streamResult{err: err, firstByteMs: firstByteMs}
		}
		// An empty 200 is a candidate fault (trips the breaker), never retried
		// for the same candidate and never recorded as a timeout sample.
		if isEmptyContentError(err) {
			return streamResult{err: err, firstByteMs: firstByteMs}
		}
		attemptDuration := time.Since(attemptStart).Milliseconds()

		// A canceled parent context is not an upstream fault: stop retrying
		// (each attempt would fail instantly) and keep the adaptive timeout
		// window free of fake samples.
		if isCanceledError(err) {
			slog.Info("请求上下文已取消，中止流式候选重试", "channel", candidate.ChannelName,
				"model", candidate.ModelName, "attempt", attempt, "elapsedMs", attemptDuration)
			return streamResult{err: err, firstByteMs: firstByteMs}
		}

		// The parent budget expiring mid-attempt is not an upstream fault (see
		// the non-stream retry loop).
		if isParentBudgetError(ctx, err) {
			slog.Info("请求总预算已耗尽，中止流式候选重试", "channel", candidate.ChannelName,
				"model", candidate.ModelName, "attempt", attempt, "elapsedMs", attemptDuration)
			return streamResult{err: err, firstByteMs: firstByteMs}
		}

		c.LatencyTracker.RecordTimeout(candidate.ChannelID, candidate.ChannelModelID, timeoutMs)
		if attempt < maxAttempts {
			retryReq := currentReq
			if content := acc.content.String(); content != "" {
				retryReq = BuildRequestWithContext(req, content)
			}
			c.logPhase(ctx, traceID, gwKeyID, candidate, retryReq, PhaseRetry,
				fmt.Sprintf("第 %d 次失败: %s，准备第 %d 次重试", attempt, err.Error(), attempt+1),
				0, nil, &attemptDuration)
			if internalClient && sink.OnEvent != nil {
				sink.OnEvent("", BuildRoutingProgressJSON("retrying", candidate.ChannelType,
					candidate.ChannelName, candidate.APIKeyName, candidate.ModelName, 0,
					fmt.Sprintf("第%d次失败，第%d次重试", attempt, attempt+1)))
			}
		}
	}
	return streamResult{err: lastErr, firstByteMs: firstByteMs}
}

// callProviderStream performs one upstream streaming call and forwards translated
// events. A per-first-event timeout is applied (Java's firstTimeout); after the
// first event the stream is no longer time-limited.
func (c *RelayCore) callProviderStream(ctx context.Context, req *InternalRequest, candidate RoutingCandidate,
	provider string, timeoutMs int64, internalClient bool, clientFormat string,
	state StreamTranslateState, acc *streamAccumulator, sink StreamSink, traceID string,
	startTime time.Time) (error, *int64) {

	upstreamBody := BuildProviderRequest(ReqForCandidate(req, candidate), provider)
	if c.maskingOn() {
		// 脱敏开启：流式请求同样在发往上游前脱敏。
		upstreamBody = masking.MaskBody(upstreamBody)
	}
	endpoint := buildProviderURL(candidate, provider, req.EndpointPath)
	headers := buildProviderHeaders(candidate, provider)

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader([]byte(upstreamBody)))
	if err != nil {
		return err, nil
	}
	for k, v := range headers {
		httpReq.Header.Set(k, v)
	}

	resp, err := c.clientFor(timeoutMs).Do(httpReq)
	if err != nil {
		return err, nil
	}
	defer resp.Body.Close()

	if isRequestFaultStatus(resp.StatusCode) {
		body, _ := io.ReadAll(resp.Body)
		return NewNonRetryableError(resp.StatusCode, c.restoreUpstream(string(body))), nil
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		body, _ := io.ReadAll(resp.Body)
		return fmt.Errorf("Provider stream error: %d body: %s", resp.StatusCode, c.restoreUpstream(string(body))), nil
	}

	if internalClient && sink.OnEvent != nil {
		sink.OnEvent("", BuildGatewayMetaJSON(candidate.ChannelType, candidate.ChannelName,
			candidate.APIKeyName, candidate.ModelName))
	}

	var firstByte *int64
	// SSE 帧在确认流内确实有正文之前先缓冲：一条只有心跳 / 空 delta / 角色帧 /
	// [DONE] 的 200 流不会把任何帧发给调用方，而是判为候选故障继续路由。
	// 首个含正文的帧到达时按原顺序放行此前缓冲的全部帧，之后直通转发——正文
	// 之后的帧（finish_reason / usage 等）必须立刻按序处理，否则终结帧会抢在
	// 它们之前发出，跨协议翻译会重复输出 message_delta/message_stop。
	var payloadSeen bool
	var pending []SseEvent
	emit := func(ev SseEvent) {
		if payloadSeen {
			c.processSseEvent(ev, provider, clientFormat, req.Model, state, acc, sink, traceID)
			return
		}
		if ev.Data != "[DONE]" && sseHasPayload(ev.Data, provider) {
			payloadSeen = true
			for _, p := range pending {
				c.processSseEvent(p, provider, clientFormat, req.Model, state, acc, sink, traceID)
			}
			pending = nil
			c.processSseEvent(ev, provider, clientFormat, req.Model, state, acc, sink, traceID)
			return
		}
		pending = append(pending, ev)
	}
	// flushPending 兜底：正文确认后 pending 本应为空，仅在异常路径下清空。
	flushPending := func() {
		for _, p := range pending {
			c.processSseEvent(p, provider, clientFormat, req.Model, state, acc, sink, traceID)
		}
		pending = nil
	}
	// 脱敏还原器：开关开启，或此前脱敏过（值库非空，响应仍可能带回占位符）
	// 时挂上；从未用过脱敏时为 nil，零开销。
	var restorer *streamRestorer
	if c.maskingOn() || masking.Active() {
		restorer = newStreamRestorer(provider)
	}
	reader := resp.Body
	buf := make([]byte, 0, 4096)
	readBuf := make([]byte, 4096)
	// First-byte timeout: waits timeoutMs for the first SSE event.
	// After the first event, it is reset to the idle timeout per chunk
	// to detect semi-dead connections while allowing long-running streams.
	idleMs := c.streamIdleMs()
	timeout := time.NewTimer(time.Duration(timeoutMs) * time.Millisecond)
	defer timeout.Stop()

	// No-progress timer: started together with the first-byte wait and only
	// reset by events that actually carry content. A stalled stream that keeps
	// resetting the idle timer with heartbeats still trips this one.
	noProgressMs := c.streamNoProgressMs()
	noProgress := time.NewTimer(noProgressMs)
	defer noProgress.Stop()

	for {
		type readResult struct {
			n   int
			err error
		}
		resCh := make(chan readResult, 1)
		go func() {
			n, err := reader.Read(readBuf)
			resCh <- readResult{n, err}
		}()

		select {
		case rr := <-resCh:
			n, readErr := rr.n, rr.err

			if n > 0 {
				if firstByte == nil {
					fb := time.Since(startTime).Milliseconds()
					firstByte = &fb
					c.LatencyTracker.Record(candidate.ChannelID, candidate.ChannelModelID, fb)
					// Switch from first-byte timeout to per-chunk idle timeout.
					resetTimer(timeout, idleMs)
				} else {
					// Reset idle timeout on every chunk.
					resetTimer(timeout, idleMs)
				}
				buf = append(buf, readBuf[:n]...)
				for {
					idx := bytes.Index(buf, []byte("\n\n"))
					if idx < 0 {
						break
					}
					block := string(buf[:idx])
					buf = buf[idx+2:]
					// 脱敏还原在 restorer 内完成：占位符会被模型按 token 拆进
					// 多个 SSE 事件，需要扣住相关事件等补齐后统一还原。刻意
					// 不查开关——开关中途关闭也要把已脱敏的值还原回来。
					if c.dispatchSseBlock(block, provider, clientFormat, req.Model, state, acc, sink, traceID, restorer, emit) {
						// Real content reached the caller: the stream is making
						// progress, so restart the no-progress deadline.
						resetTimer(noProgress, noProgressMs)
					}
				}
			}
			if readErr != nil {
				if readErr == io.EOF {
					// 先放行脱敏还原器扣住的事件（计入正文判定），再按序发出缓冲帧。
					for _, ev := range restorer.flush() {
						emit(ev)
					}
					// 流尾残留的未完整 SSE 块也按同样规则处理。
					if trimmed := strings.TrimSpace(string(buf)); trimmed != "" {
						for _, ev := range ParseSseEventBlock(trimmed) {
							emit(ev)
						}
						buf = buf[:0]
					}
					if !payloadSeen {
						// 整条流没有任何正文帧（只有心跳 / 空 delta / 角色帧 /
						// [DONE]）：判为候选故障，不向调用方输出任何帧。
						return &EmptyContentError{}, firstByte
					}
					// Flush translator terminator (Java translateStreamEnd).
					if clientFormat != provider {
						if flushed := TranslateStreamEnd(state, provider, req.Model); len(flushed) > 0 {
							for _, payload := range flushed {
								addTranslated(sink, payload)
							}
						}
					}
					flushPending()
					return nil, firstByte
				}
				return readErr, firstByte
			}

		case <-timeout.C:
			if firstByte == nil {
				return newFirstByteTimeout(timeoutMs), firstByte
			}
			return newStreamIdleTimeout(idleMs), firstByte

		case <-noProgress.C:
			// Data has been flowing (the idle timer keeps getting reset) but
			// nothing the caller can use has arrived for the whole window.
			if firstByte == nil {
				return newFirstByteTimeout(timeoutMs), firstByte
			}
			return newStreamNoProgressTimeout(noProgressMs), firstByte

		case <-ctx.Done():
			return ctx.Err(), firstByte
		}
	}
}

// dispatchSseBlock parses one raw SSE block and forwards each event.
// It reports whether the block carried anything beyond an inert heartbeat.
// Pure liveness frames (SSE comments, empty deltas) return false so they cannot
// keep the no-progress deadline alive; see isInertHeartbeat for the (one-sided)
// classification. Events a masking restorer holds back count the same way:
// they will be forwarded once the pending placeholder resolves, so a stall
// during the hold still trips the no-progress deadline.
func (c *RelayCore) dispatchSseBlock(block, provider, clientFormat, originalModel string,
	state StreamTranslateState, acc *streamAccumulator, sink StreamSink, traceID string,
	restorer *streamRestorer, emit func(SseEvent)) bool {

	progress := false
	for _, ev := range ParseSseEventBlock(block) {
		for _, e := range feedStreamEvent(restorer, ev) {
			if e.Data != "[DONE]" && !isInertHeartbeat(e.Data) {
				progress = true
			}
			emit(e)
		}
	}
	return progress
}

// processSseEvent forwards one parsed SSE event: text and usage accumulation,
// then passthrough or translation to the sink. It reports whether the event
// carried anything beyond an inert heartbeat.
func (c *RelayCore) processSseEvent(ev SseEvent, provider, clientFormat, originalModel string,
	state StreamTranslateState, acc *streamAccumulator, sink StreamSink, traceID string) bool {

	if ev.Data == "[DONE]" {
		if provider != clientFormat {
			if flushed := TranslateStreamEnd(state, provider, originalModel); len(flushed) > 0 {
				for _, payload := range flushed {
					addTranslated(sink, payload)
				}
			}
		}
		return false
	}
	// Accumulate raw text content for reroute context splicing.
	if text := ExtractTextContentFromRawData(ev.Data, provider); text != "" {
		c.ContentMgr.Append(traceID, text)
		acc.content.WriteString(text)
	}
	if pt, ct, tt, ok := ExtractUsageFromSseData(ev.Data); ok {
		acc.promptTokens, acc.completionTokens, acc.totalTokens = pt, ct, tt
	}
	if isInertHeartbeat(ev.Data) {
		return false
	}
	if provider == clientFormat {
		payload := ReplaceModelInJSON(ev.Data, originalModel)
		if sink.OnEvent != nil {
			sink.OnEvent(ev.Event, payload)
		}
		return true
	}
	translated := TranslateStreamEvent(state, provider, ev.Event, ev.Data, originalModel)
	for _, payload := range translated {
		addTranslated(sink, payload)
	}
	return true
}

// addTranslated splits translated payloads on newlines and forwards them.
func addTranslated(sink StreamSink, payload string) {
	var events []SseEvent
	events = AddSseEventSplit(events, "", payload)
	for _, ev := range events {
		if sink.OnEvent != nil {
			sink.OnEvent(ev.Event, ev.Data)
		}
	}
}

// ---------------------------------------------------------------------------
// Shared helpers
// ---------------------------------------------------------------------------

// ReqForCandidate returns a copy of req with the channel model name and the
// relation's default reasoning effort applied (Java buildProviderRequestBody).
func ReqForCandidate(req *InternalRequest, candidate RoutingCandidate) *InternalRequest {
	cp := *req
	cp.Model = candidate.ModelName
	if cp.ReasoningEffort == nil || *cp.ReasoningEffort == "" {
		cp.ReasoningEffort = candidate.ReasoningEffort
	}
	return &cp
}

func resolveEffectiveEffort(req *InternalRequest, candidate RoutingCandidate) *string {
	if req.ReasoningEffort != nil && *req.ReasoningEffort != "" {
		return req.ReasoningEffort
	}
	return candidate.ReasoningEffort
}

func candidateLabel(c RoutingCandidate) string {
	return c.ChannelName + "/" + c.APIKeyName + "/" + c.ModelName
}

func (c *RelayCore) resolveProvider(candidate RoutingCandidate, defaultProvider string) string {
	// An explicit channel type wins (including "responses", which is a valid
	// upstream protocol).
	if p := strings.TrimSpace(candidate.ChannelType); p != "" {
		return p
	}
	// Untyped channel: inherit the client protocol, but never send a Responses
	// request to an untyped channel — fall back to OpenAI-compatible chat.
	if defaultProvider == ProtoResponses {
		return ProtoOpenAI
	}
	return defaultProvider
}

// circuitBreakScope mirrors CandidateRouter.circuitBreakScope, returning the
// scope description or "" when healthy.
func (c *RelayCore) circuitBreakScope(ctx context.Context, candidate RoutingCandidate) string {
	if c.CircuitCheckFn == nil {
		return ""
	}
	broken, scope := c.CircuitCheckFn(ctx, candidate)
	if !broken {
		return ""
	}
	return scope
}

// handleFailure mirrors CandidateRouter.handleFailure.
func (c *RelayCore) handleFailure(ctx context.Context, req *InternalRequest, candidate RoutingCandidate) {
	if c.CircuitTripFn == nil {
		return
	}
	modelID := c.RouteResolver.ResolveModelID(ctx, req.Model)
	if modelID == 0 {
		return
	}
	apiKeyID := candidate.APIKeyID
	c.CircuitTripFn(ctx, modelID, candidate.ChannelID, candidate.ChannelModelID, &apiKeyID, ClientProtocol(req))
}

// triggerProbeForCandidates mirrors CandidateRouter.triggerProbeForCandidates.
func (c *RelayCore) triggerProbeForCandidates(candidates []RoutingCandidate) {
	if c.TriggerProbeFn == nil {
		return
	}
	seen := map[int64]bool{}
	for _, cand := range candidates {
		if cand.ChannelID == 0 || seen[cand.ChannelID] {
			continue
		}
		seen[cand.ChannelID] = true
		c.TriggerProbeFn(cand.ChannelID)
	}
}

// markLastUsed updates channel_model / api_key last_used_at like RelayLogger and
// ModelService do on every successful candidate.
func (c *RelayCore) markLastUsed(ctx context.Context, candidate RoutingCandidate, authHeader string) {
	if c.ChannelModelLastUsedFn != nil {
		c.ChannelModelLastUsedFn(ctx, candidate.ChannelModelID)
	}
	if c.GatewayKeyLastUsedFn != nil {
		c.GatewayKeyLastUsedFn(ctx, authHeader)
	}
}

func (c *RelayCore) recordLatency(candidate RoutingCandidate, firstByteMs *int64, elapsed int64) {
	if firstByteMs != nil {
		c.LatencyTracker.Record(candidate.ChannelID, candidate.ChannelModelID, *firstByteMs)
		return
	}
	c.LatencyTracker.Record(candidate.ChannelID, candidate.ChannelModelID, elapsed)
}

// logPhase writes one candidate-phase log row (Java RelayLogger.logPhase).
// The candidate's own RouteSource is carried through so sticky hits and sticky
// fallbacks are labelled in the request log.
func (c *RelayCore) logPhase(ctx context.Context, traceID string, gwKeyID int64, candidate RoutingCandidate,
	req *InternalRequest, phase, message string, retryIndex int, effort *string, attemptMs *int64) {
	if c.LogWriter == nil {
		return
	}
	effortStr := ""
	if effort != nil {
		effortStr = *effort
	}
	c.LogWriter.WriteCandidatePhase(ctx, traceID, candidate.APIKeyName, req.Model,
		candidate.ModelName, candidate.ChannelName, gwKeyID,
		phase, StatusPending, message, retryIndex, attemptMs, effortStr, candidate.RouteSource)
}

// markStickyFallback relabels the next candidate to be attempted when a
// sticky-pinned member has just been given up on: the takeover member is within
// the same group, so it is marked as the sticky fallback.
//
// 粘性命中的成员排在组内首位；一旦它因为失败/熔断/跳过而让出位置，组内后面的成员
// 就是「粘性回退」的实际承接者。链式场景（回退成员也失败）会继续向后传递标记，
// 直到走出该小组；换到另一条关联（直连或其他小组）时不标记，避免把无关候选
// 说成粘性回退。命中成员自己的其余候选仍带 sticky 标记，不会被误标为回退。
func markStickyFallback(failed, next RoutingCandidate) RoutingCandidate {
	if failed.GroupID == 0 {
		return next
	}
	if failed.RouteSource != models.RouteSourceSticky && failed.RouteSource != models.RouteSourceStickyFallback {
		return next
	}
	if next.GroupID != failed.GroupID || next.RouteSource != "" {
		return next
	}
	next.RouteSource = models.RouteSourceStickyFallback
	return next
}

// LogTraceStart writes the "start" row carrying the raw request. protocol is
// the inbound-protocol slug derived from req (relay.ClientProtocol), recorded
// so the log UI can label which API the client used.
func (c *RelayCore) LogTraceStart(ctx context.Context, traceID, modelName string, gwKeyID int64, headersJSON, rawBody, protocol string) {
	if c.LogWriter == nil {
		return
	}
	c.LogWriter.WriteStart(ctx, traceID, modelName, gwKeyID, headersJSON, rawBody,
		extractReasoningEffortFromBody(rawBody), protocol)
}

// extractUsageFromResponse parses token usage from a non-stream response body,
// supporting both OpenAI and Anthropic field names (Java
// CandidateRouter.extractUsageFromProviderResponse).
func extractUsageFromResponse(body string) (promptTokens, completionTokens, totalTokens int) {
	var resp struct {
		Usage map[string]any `json:"usage"`
	}
	if err := json.Unmarshal([]byte(body), &resp); err != nil || resp.Usage == nil {
		return 0, 0, 0
	}
	usage := resp.Usage
	pt, hasPT := usage["prompt_tokens"]
	if hasPT {
		promptTokens = intVal(pt)
	} else {
		promptTokens = intVal(usage["input_tokens"])
	}
	ct, hasCT := usage["completion_tokens"]
	if hasCT {
		completionTokens = intVal(ct)
	} else {
		completionTokens = intVal(usage["output_tokens"])
	}
	if tt, hasTT := usage["total_tokens"]; hasTT {
		totalTokens = intVal(tt)
	} else {
		totalTokens = promptTokens + completionTokens
	}
	return promptTokens, completionTokens, totalTokens
}

// extractReasoningEffortFromBody is defined in extract_usage.go.

func validateGatewayKey(ctx context.Context, store DataStore, authHeader string) (int64, string) {
	key := strings.TrimSpace(authHeader)
	if strings.HasPrefix(key, "Bearer ") {
		key = strings.TrimSpace(key[7:])
	}
	if key == "" {
		return 0, ""
	}
	row, err := store.QueryOne(ctx,
		"SELECT id, key_name FROM api_keys WHERE key_value = ? AND enabled = 1", key)
	if err == nil {
		return row.I64("id", 0), row.Str("key_name")
	}
	return 0, ""
}

// removeCandidate drops the candidate at the head of the queue. The routing
// loops always consume candidates[0], so removing by position is exact and
// cheaper than a pointer scan (and immune to duplicate equal-valued entries).
//
// It also labels the candidate that moves to the head: when the removed head was
// a sticky-pinned member of a group, the group member taking over is marked as
// the sticky fallback, so the request log shows why the pinned member did not
// serve.
func removeCandidate(candidates []RoutingCandidate, failed RoutingCandidate) []RoutingCandidate {
	if len(candidates) == 0 {
		return candidates
	}
	out := append(candidates[:0], candidates[1:]...)
	if len(out) > 0 {
		out[0] = markStickyFallback(failed, out[0])
	}
	return out
}

func buildFailMessage(err error) string {
	if err == nil {
		return "所有候选均失败"
	}
	// Structured timeout detection via TimeoutError / context deadline / net.OpError
	if isTimeoutError(err) {
		return "请求超时"
	}
	msg := err.Error()
	if strings.TrimSpace(msg) == "" {
		return "所有候选均失败"
	}
	if strings.HasPrefix(msg, "Provider error:") || strings.HasPrefix(msg, "Provider stream error:") {
		// Extract upstream body after "body: "
		var body string
		var bodyIdx int
		if bodyIdx = strings.Index(msg, "body: "); bodyIdx > 0 {
			body = msg[bodyIdx+6:]
		} else {
			return msg
		}
		var parsed map[string]any
		if json.Unmarshal([]byte(body), &parsed) == nil {
			if errNode, ok := parsed["error"]; ok {
				switch e := errNode.(type) {
				case map[string]any:
					message := strVal(e["message"])
					if message != "" {
						if t := strVal(e["type"]); t != "" && t != "null" {
							return "[" + t + "] " + message
						}
						return message
					}
				case string:
					return e
				}
			}
		}
		statusPart := strings.TrimSpace(msg[:bodyIdx])
		statusPart = strings.TrimPrefix(statusPart, "Provider error:")
		statusPart = strings.TrimPrefix(statusPart, "Provider stream error:")
		return strings.TrimSpace(statusPart) + " " + body
	}
	return msg
}

func buildProviderURL(candidate RoutingCandidate, provider, endpointPath string) string {
	baseURL := strings.TrimRight(strings.TrimSpace(candidate.BaseURL), "/")
	if baseURL == "" {
		if provider == ProtoAnthropic {
			baseURL = "https://api.anthropic.com/v1"
		} else {
			baseURL = "https://api.openai.com/v1"
		}
	}
	if provider == ProtoAzure {
		return baseURL
	}
	// Non-chat endpoints (e.g. /embeddings) override the protocol default.
	if endpointPath != "" {
		return baseURL + endpointPath
	}
	if provider == ProtoAnthropic {
		return baseURL + "/messages"
	}
	if provider == ProtoResponses {
		return baseURL + "/responses"
	}
	return baseURL + "/chat/completions"
}

func buildProviderHeaders(candidate RoutingCandidate, provider string) map[string]string {
	h := map[string]string{"Content-Type": "application/json"}
	ak := strings.TrimSpace(candidate.APIKey)
	switch provider {
	case ProtoAzure:
		h["api-key"] = ak
	case ProtoAnthropic:
		h["x-api-key"] = ak
		h["anthropic-version"] = "2023-06-01"
	default:
		h["Authorization"] = "Bearer " + ak
	}
	if candidate.CustomHeaders != "" {
		var ch map[string]string
		if json.Unmarshal([]byte(candidate.CustomHeaders), &ch) == nil {
			for k, v := range ch {
				h[k] = v
			}
		}
	}
	return h
}

// FormatSSE renders one SSE frame.
func FormatSSE(event, data string) []byte {
	var buf bytes.Buffer
	if event != "" {
		buf.WriteString("event: ")
		buf.WriteString(event)
		buf.WriteByte('\n')
	}
	if data == "[DONE]" {
		buf.WriteString("data: [DONE]\n\n")
		return buf.Bytes()
	}
	for _, line := range strings.Split(data, "\n") {
		buf.WriteString("data: ")
		buf.WriteString(line)
		buf.WriteByte('\n')
	}
	buf.WriteByte('\n')
	return buf.Bytes()
}

// BuildErrorJSON is kept for callers that need the raw envelope.
func BuildErrorJSON(clientFormat, msg string) string {
	return BuildErrorBody(clientFormat, msg, "api_error", 503)
}

// ErrorMapOpenAI renders the OpenAI error envelope as a map (for gin.JSON).
func ErrorMapOpenAI(msg, errType string, code int) map[string]any {
	return map[string]any{
		"error": map[string]any{"message": msg, "type": errType, "code": code},
	}
}

// BuildGatewayMetaJSON constructs a _gateway_meta payload.
func BuildGatewayMetaJSON(chType, channel, apiKeyName, channelModel string) string {
	return mustJSONString(map[string]any{
		"_gateway_meta": true, "channel_type": chType, "channel": channel,
		"api_key_name": apiKeyName, "channel_model": channelModel,
	})
}

// BuildRoutingProgressJSON constructs a _routing_progress payload.
func BuildRoutingProgressJSON(phase, chType, channel, apiKeyName, channelModel string, retryIndex int, message string) string {
	node := map[string]any{
		"_routing_progress": true, "phase": phase, "channel_type": chType,
		"channel": channel, "api_key_name": apiKeyName, "channel_model": channelModel,
		"retry_index": retryIndex,
	}
	if message != "" {
		node["message"] = message
	}
	return mustJSONString(node)
}

func max(a, b int) int {
	if a > b {
		return a
	}
	return b
}

var _ = context.Background
var _ = fmt.Sprintf

// resetTimer safely stops a *time.Timer and resets it to the given duration.
// After the caller has already drained (or never triggered) the timer's channel
// the standard t.Reset(d) is safe.  This wrapper exists to make the intent
// explicit and to guard the rare path where the channel needs draining.
func resetTimer(t *time.Timer, d time.Duration) {
	if !t.Stop() {
		select {
		case <-t.C:
		default:
		}
	}
	t.Reset(d)
}
