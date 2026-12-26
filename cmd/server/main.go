package main

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"mime"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/Wei-Shaw/sub2api/tools/openai-login/internal/login"
	"github.com/Wei-Shaw/sub2api/tools/openai-login/internal/store"
)

//go:embed index.html
var indexHTML string

//go:embed client.js
var clientJS string

//go:embed plus-cost.js
var plusCostJS string

//go:embed free-image-supply.js
var freeImageSupplyJS string

//go:embed image-batch-login.js
var imageBatchLoginJS string

//go:embed relogin-batches.js
var reloginBatchesJS string

//go:embed image-supply-quota.js
var imageSupplyQuotaJS string

//go:embed account-checks.js
var accountChecksJS string

var (
	bindAddress = flag.String("bind", "127.0.0.1", "服务器监听地址")
	port        = flag.String("port", "8080", "服务器端口")
	headless    = flag.Bool("headless", false, "使用无头浏览器模式")
	openOnStart = flag.Bool("open-browser", runtime.GOOS == "darwin", "启动时打开管理页面")
	// Keep the default at one login so a fresh install does not fan out
	// multiple OAuth browser sessions against the same exit. Operators can
	// explicitly raise this with -max-concurrent after single-account checks.
	maxConcurrent = flag.Int("max-concurrent", 1, "同时登录的最大账号数（1-10）")
	_             = flag.Int("rate-limit", 30, "已弃用，仅兼容旧启动配置；账号登录不再限制累计请求次数")
	loginTimeout  = flag.Duration("login-timeout", 3*time.Minute, "单个账号登录的总超时时间")
	proxy         = flag.String("proxy", os.Getenv("OPENAI_LOGIN_PROXY"), "代理地址")
	upstreamProxy = flag.String("upstream-proxy", "", "用于连接出口代理的前置 HTTP 代理")
	browserCompat = flag.Bool("browser-compat", false, "使用已验证的 Mac Chrome 兼容浏览器配置")
)

// 简单的速率限制器
type rateLimiter struct {
	mu       sync.Mutex
	requests map[string][]time.Time
	limit    int
	window   time.Duration
}

func newRateLimiter(limit int, window time.Duration) *rateLimiter {
	return &rateLimiter{
		requests: make(map[string][]time.Time),
		limit:    limit,
		window:   window,
	}
}

func (rl *rateLimiter) allow(ip string) bool {
	return rl.reserve(ip) == 0
}

// reserve returns the minimum wait without consuming a slot on rejection.
func (rl *rateLimiter) reserve(ip string) time.Duration {
	rl.mu.Lock()
	defer rl.mu.Unlock()

	now := time.Now()
	cutoff := now.Add(-rl.window)

	// 清理过期的请求记录
	times := rl.requests[ip]
	var validTimes []time.Time
	for _, t := range times {
		if t.After(cutoff) {
			validTimes = append(validTimes, t)
		}
	}

	// 检查是否超过限制
	if len(validTimes) >= rl.limit {
		rl.requests[ip] = validTimes
		return validTimes[0].Add(rl.window).Sub(now)
	}

	// 记录新请求
	validTimes = append(validTimes, now)
	rl.requests[ip] = validTimes
	return 0
}

var (
	proxyCheckLimiter = newRateLimiter(10, time.Minute)
	loginSlots        = make(chan struct{}, 1)
	emailPattern      = regexp.MustCompile(`^[a-zA-Z0-9._%+-]+@[a-zA-Z0-9.-]+\.[a-zA-Z]{2,}$`)
)

type LoginRequest struct {
	reloginBatchItemID    int64
	expectedLoginRevision int64
	expectedBinding       *store.HistoryBindingExpectation
	PlusBatch             *store.PlusBatchInput  `json:"plus_batch,omitempty"`
	DeliveryOptions       *store.DeliveryOptions `json:"delivery_options,omitempty"`
	AutoDeliver           bool                   `json:"auto_deliver"`
	Email                 string                 `json:"email"`
	Password              string                 `json:"password"`
	TotpSecret            string                 `json:"totp_secret"`
	EmailCodeURL          string                 `json:"email_code_url"`
	ManualEmailCode       bool                   `json:"manual_email_code,omitempty"`
	Proxy                 string                 `json:"proxy"`
	UpstreamProxy         string                 `json:"upstream_proxy"`
}

type LoginResponse struct {
	Success    bool                  `json:"success"`
	Message    string                `json:"message"`
	Data       *login.LoginResult    `json:"data,omitempty"`
	Error      *login.LoginErrorInfo `json:"error,omitempty"`
	Code       string                `json:"code,omitempty"`
	RetryAfter int                   `json:"retry_after,omitempty"`
	Timings    map[string]int64      `json:"timings,omitempty"`
}

type proxyCheckRequest struct {
	Proxy string `json:"proxy"`
}

func main() {
	if err := runServer(); err != nil {
		log.Printf("❌ %v", err)
		os.Exit(1)
	}
}

func runServer() error {
	flag.Parse()
	admin, err := loadAdminAuth(os.Getenv("OPENAI_LOGIN_ADMIN_CONFIG"))
	if err != nil {
		return err
	}
	if *maxConcurrent < 1 || *maxConcurrent > 10 {
		return errors.New("最大并发数必须在 1 到 10 之间")
	}
	if *loginTimeout <= 0 {
		return errors.New("登录总超时时间必须大于 0")
	}
	loginSlots = make(chan struct{}, *maxConcurrent)
	if err := login.ValidateHTTPProxy(*proxy); err != nil {
		return fmt.Errorf("代理配置无效: %w", err)
	}
	if err := login.ValidateHTTPProxy(*upstreamProxy); err != nil {
		return fmt.Errorf("前置代理配置无效: %w", err)
	}
	if strings.TrimSpace(*upstreamProxy) != "" && strings.TrimSpace(*proxy) == "" {
		return errors.New("使用前置代理时必须配置出口 HTTP 代理")
	}
	if err := initLoginHistory(*historyDBPath, *historyKeyPath); err != nil {
		return fmt.Errorf("初始化账号历史数据库失败: %w", err)
	}
	defer func() {
		if err := loginHistory.Close(); err != nil {
			log.Printf("⚠️ 关闭账号历史数据库失败: %v", err)
		}
	}()
	sub2Importer = newSub2ImportService(loginHistory)
	pool, vmErr := loadVM2(os.Getenv("KKAI_VM2_CONFIG"))
	if vmErr != nil {
		return vmErr
	}
	sub2Importer.vm2 = pool
	defer sub2Importer.Stop()
	sub2Importer.startPlusSync()
	accountChecker = newAccountCheckService(loginHistory, *proxy, *upstreamProxy)

	// 创建登录服务
	service := login.NewService(login.Config{
		Headless:             *headless,
		Proxy:                *proxy,
		UpstreamProxy:        *upstreamProxy,
		RetryCount:           2,
		RetryCountSet:        true,
		Timeout:              60 * time.Second,
		TotalTimeout:         *loginTimeout,
		BrowserCompatibility: *browserCompat,
	})
	recoveryService := newSub2RecoveryService(loginHistory, service, sub2Importer)
	recoveryService.checker = accountChecker
	accountRecoveryService = recoveryService
	recoveryService.Start()
	defer recoveryService.Stop()
	imageService, err := newImageSupplyService(loginHistory, service)
	if err != nil {
		return err
	}
	accountImageSupplyService = imageService
	imageService.Start()
	defer imageService.Stop()
	confirmationService := newPlanConfirmationService(loginHistory, recoveryService)
	confirmationService.Start()
	defer confirmationService.Stop()
	deliveryService = newAccountDeliveryService(loginHistory, sub2Importer, recoveryService)
	deliveryService.Start()
	defer deliveryService.Stop()
	batchService := newReloginBatchService(service)
	batchService.Start()
	defer batchService.Stop()
	accountChecker.Start()
	defer accountChecker.Stop()

	// All application routes share the same administrator authentication boundary.
	mux := http.NewServeMux()
	mux.HandleFunc("/", serveIndex)
	mux.HandleFunc("/api/client.js", serveClientJS)
	mux.HandleFunc("/api/plus-cost.js", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/javascript; charset=utf-8")
		w.Header().Set("Cache-Control", "no-cache")
		_, _ = io.WriteString(w, plusCostJS)
	})
	mux.HandleFunc("/api/account-checks.js", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/javascript; charset=utf-8")
		w.Header().Set("Cache-Control", "no-cache")
		_, _ = io.WriteString(w, accountChecksJS)
	})
	mux.HandleFunc("/api/free-image-supply.js", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/javascript; charset=utf-8")
		w.Header().Set("Cache-Control", "no-cache")
		_, _ = io.WriteString(w, freeImageSupplyJS)
	})
	mux.HandleFunc("/api/image-batch-login.js", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/javascript; charset=utf-8")
		w.Header().Set("Cache-Control", "no-cache")
		_, _ = io.WriteString(w, imageBatchLoginJS)
	})
	mux.HandleFunc("/api/image-supply-quota.js", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/javascript; charset=utf-8")
		w.Header().Set("Cache-Control", "no-cache")
		_, _ = io.WriteString(w, imageSupplyQuotaJS)
	})
	mux.HandleFunc("/api/free-accounts", corsMiddleware(confirmationService.handleFreeAccounts))
	mux.HandleFunc("/api/image-supply/settings", corsMiddleware(imageService.handleSettings))
	reports := &imageStatistics{client: imageService.client}
	mux.HandleFunc("/api/image-supply/statistics", corsMiddleware(reports.handle))
	mux.HandleFunc("/api/image-supply/accounts", corsMiddleware(imageService.handleAccounts))
	mux.HandleFunc("/api/image-supply/actions", corsMiddleware(imageService.handleActions))
	registerImageLoginRequests(mux, imageService)
	mux.HandleFunc("/api/plan-confirmations", corsMiddleware(confirmationService.handleCollection))
	mux.HandleFunc("/api/plan-confirmations/", corsMiddleware(confirmationService.handleAction))
	mux.HandleFunc("/api/account-checks", corsMiddleware(accountChecker.handleCollection))
	mux.HandleFunc("/api/account-checks/", corsMiddleware(accountChecker.handleAction))
	mux.HandleFunc("/api/login", corsMiddleware(handleLogin(service)))
	mux.HandleFunc("/api/login/stream", corsMiddleware(handleLoginStream(service)))
	mux.HandleFunc("/api/login/email-code", handleManualEmailCode)
	mux.HandleFunc("/api/proxy-check", corsMiddleware(handleProxyCheck(service)))
	mux.HandleFunc("/api/relogin-batches.js", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/javascript; charset=utf-8")
		w.Header().Set("Cache-Control", "no-cache")
		_, _ = io.WriteString(w, reloginBatchesJS)
	})
	mux.HandleFunc("/api/relogin-batches", corsMiddleware(batchService.handle))
	mux.HandleFunc("/api/relogin-batches/", corsMiddleware(batchService.handle))
	mux.HandleFunc("/api/history/login", corsMiddleware(handleHistoryLogin(service)))
	mux.HandleFunc("/api/history/usage", corsMiddleware(sub2Importer.handleRecentAccountCosts))
	mux.HandleFunc("/api/history/status", corsMiddleware(sub2Importer.handleHistoryStatuses))
	mux.HandleFunc("/api/plus-costs", corsMiddleware(sub2Importer.handlePlusCosts))
	mux.HandleFunc("/api/history/", corsMiddleware(handleHistoryDelete()))
	mux.HandleFunc("/api/history", corsMiddleware(handleHistory()))
	mux.HandleFunc("/api/sub2/import-settings", corsMiddleware(sub2Importer.handleImportSettings))
	mux.HandleFunc("/api/account-deliveries/", corsMiddleware(deliveryService.handleAction))
	mux.HandleFunc("/api/sub2/import", corsMiddleware(sub2Importer.handleImport))
	mux.HandleFunc("/api/sub2/import/", corsMiddleware(sub2Importer.handleAction))
	for _, path := range []string{"/api/plus-activation", "/api/plus-activation/settings", "/api/plus-activation/accounts"} {
		mux.HandleFunc(path, corsMiddleware(recoveryService.handlePlusActivation))
	}
	mux.HandleFunc("/api/account-recovery", corsMiddleware(recoveryService.handleCollection))
	mux.HandleFunc("/api/account-recovery/", corsMiddleware(recoveryService.handleAction))
	mux.HandleFunc("/health", handleHealth)
	mux.HandleFunc("/ready", handleReadiness)

	addr := net.JoinHostPort(*bindAddress, *port)
	pageURL := "http://" + addr

	log.Printf("🚀 OpenAI 登录平台启动成功！")
	log.Printf("📍 访问地址: %s", pageURL)
	log.Printf("⚙️  无头模式: %v", *headless)
	if *proxy != "" {
		log.Printf("🔌 代理设置: 已配置 HTTP 代理")
	}
	log.Println()

	if *openOnStart {
		go func() {
			time.Sleep(500 * time.Millisecond)
			openBrowser(pageURL)
		}()
	}

	server := newHTTPServer(addr, admin.wrap(mux))
	requestCtx, cancelRequests := context.WithCancel(context.Background())
	defer cancelRequests()
	server.BaseContext = func(net.Listener) context.Context { return requestCtx }
	errCh := make(chan error, 1)
	go func() { errCh <- server.ListenAndServe() }()
	signals := make(chan os.Signal, 1)
	signal.Notify(signals, syscall.SIGINT, syscall.SIGTERM)
	defer signal.Stop(signals)
	select {
	case sig := <-signals:
		log.Printf("收到 %s，开始优雅停机", sig)
		cancelRequests()
		// Stop new background dispatch while HTTP handlers finish their checkpoints.
		batchService.stop()
		deliveryService.cancel()
		sub2Importer.cancel()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		shutdownErr := server.Shutdown(shutdownCtx)
		cancel()
		if shutdownErr != nil {
			log.Printf("⚠️ HTTP 服务优雅停机失败: %v", shutdownErr)
			// Request contexts were canceled above. Keep waiting for handlers to
			// finish their durable writes before the deferred DB close runs.
			if err := server.Shutdown(context.Background()); err != nil {
				return fmt.Errorf("HTTP 服务停机失败: %w", err)
			}
		}
	case err := <-errCh:
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			return fmt.Errorf("服务器停止: %w", err)
		}
	}
	return nil
}

// newHTTPServer keeps the timeout policy in one place. WriteTimeout is left
// unset because the login progress endpoint is a long-lived SSE stream.
func newHTTPServer(addr string, handler http.Handler) *http.Server {
	return &http.Server{
		Addr:              addr,
		Handler:           handler,
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       120 * time.Second,
	}
}

func handleLogin(service *login.Service) http.HandlerFunc {
	return handleLoginRequest(service, false)
}

func handleLoginStream(service *login.Service) http.HandlerFunc {
	return handleLoginRequest(service, true)
}

func handleProxyCheck(service *login.Service) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			respondJSONStatus(w, http.StatusMethodNotAllowed, LoginResponse{Message: "Method not allowed"})
			return
		}
		mediaType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
		if err != nil || mediaType != "application/json" {
			respondJSONStatus(w, http.StatusUnsupportedMediaType, LoginResponse{Message: "请求必须使用 application/json"})
			return
		}
		if delay := proxyCheckLimiter.reserve(getClientIP(r)); delay > 0 {
			seconds := int((delay + time.Second - 1) / time.Second)
			w.Header().Set("Retry-After", strconv.Itoa(seconds))
			respondJSONStatus(w, http.StatusTooManyRequests, LoginResponse{Message: "平台请求达到上限，等待后继续", Code: "platform_rate_limit", RetryAfter: seconds})
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, 8<<10)
		var req proxyCheckRequest
		decoder := json.NewDecoder(r.Body)
		if err := decoder.Decode(&req); err != nil {
			respondJSONStatus(w, http.StatusBadRequest, LoginResponse{Message: "请求格式错误"})
			return
		}
		if err := decoder.Decode(new(interface{})); err != io.EOF {
			respondJSONStatus(w, http.StatusBadRequest, LoginResponse{Message: "请求只能包含一个 JSON 对象"})
			return
		}
		result, err := service.CheckProxy(r.Context(), req.Proxy)
		if err != nil {
			message := result.Message
			if message == "" {
				message = "代理配置无效或无法检查"
			}
			respondJSONStatus(w, http.StatusBadRequest, LoginResponse{Message: message})
			return
		}
		respondJSON(w, result)
	}
}

func handleLoginRequest(service *login.Service, stream bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}

		req, status, err := decodeLoginRequest(w, r)
		if err != nil {
			respondJSONStatus(w, status, LoginResponse{
				Success: false,
				Message: err.Error(),
			})
			return
		}
		if err := validateLoginIdentity(&req); err != nil {
			if errors.Is(err, login.ErrUnsupportedEmailCodeURL) {
				message := err.Error()
				if stream {
					message += "。如需手填验证码，请移除此账号的第 4 段地址后重试"
				}
				respondJSONStatus(w, http.StatusBadRequest, LoginResponse{Message: message, Code: "email_code_url_unsupported"})
				return
			}
			respondJSONStatus(w, http.StatusBadRequest, LoginResponse{Message: err.Error()})
			return
		}
		limitConcurrentLogins(loginSlots, func(w http.ResponseWriter, r *http.Request) {
			if err := loadDefaultLoginDeliveryOptions(r.Context(), &req); err != nil {
				respondJSONStatus(w, http.StatusBadRequest, LoginResponse{Message: err.Error()})
				return
			}
			if err := applyLoginEgress(r.Context(), &req); err != nil {
				respondJSONStatus(w, http.StatusBadRequest, LoginResponse{Message: err.Error()})
				return
			}
			if err := validateLoginRequest(&req); err != nil {
				respondJSONStatus(w, http.StatusBadRequest, LoginResponse{Message: err.Error()})
				return
			}

			if stream {
				log.Printf("📧 收到登录请求: %s", maskEmail(req.Email))
				if req.ManualEmailCode {
					r = r.WithContext(context.WithValue(r.Context(), manualEmailStreamKey{}, true))
				}
				serveLoginStream(w, r, func(ctx context.Context) (*login.LoginResult, error) {
					return runWithHistory(ctx, req, func(ctx context.Context) (*login.LoginResult, error) {
						ctx = login.WithEmailCodeURL(ctx, req.EmailCodeURL)
						return service.LoginWithProxiesContext(ctx, req.Email, req.Password, req.TotpSecret, req.Proxy, req.UpstreamProxy)
					})
				})
				return
			}
			serveLoginJSON(w, r, service, req)
		})(w, r)
	}
}

func decodeLoginRequest(w http.ResponseWriter, r *http.Request) (LoginRequest, int, error) {
	mediaType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || mediaType != "application/json" {
		return LoginRequest{}, http.StatusUnsupportedMediaType, errors.New("请求必须使用 application/json")
	}
	r.Body = http.MaxBytesReader(w, r.Body, 64<<10)
	var req LoginRequest
	decoder := json.NewDecoder(r.Body)
	decodeErr := decoder.Decode(&req)
	if decodeErr == nil {
		if err := decoder.Decode(new(interface{})); err != io.EOF {
			decodeErr = errors.New("请求只能包含一个 JSON 对象")
			if err != nil {
				decodeErr = err
			}
		}
	}
	if decodeErr != nil {
		status := http.StatusBadRequest
		var tooLarge *http.MaxBytesError
		if errors.As(decodeErr, &tooLarge) {
			status = http.StatusRequestEntityTooLarge
		}
		return LoginRequest{}, status, errors.New("请求格式错误: " + decodeErr.Error())
	}
	if batch := req.PlusBatch; batch != nil && (!strings.HasPrefix(batch.BatchID, "batch-") || !store.IsValidPlusBatch(batch)) {
		return LoginRequest{}, http.StatusBadRequest, errors.New("Plus 批次编号或单价无效")
	}
	return req, http.StatusOK, nil
}

func serveLoginJSON(w http.ResponseWriter, r *http.Request, service *login.Service, req LoginRequest) {
	log.Printf("📧 收到登录请求: %s", maskEmail(req.Email))
	result, err := runWithHistory(r.Context(), req, func(ctx context.Context) (*login.LoginResult, error) {
		ctx = login.WithEmailCodeURL(ctx, req.EmailCodeURL)
		return service.LoginWithProxiesContext(ctx, req.Email, req.Password, req.TotpSecret, req.Proxy, req.UpstreamProxy)
	})
	if err != nil {
		info := describeLoginError(err)
		log.Printf("❌ 登录失败: stage=%s code=%s status=%d message=%s", info.Stage, info.Code, info.HTTPStatus, info.Message)
		respondJSONStatus(w, loginHTTPStatus(err), LoginResponse{
			Success: false,
			Message: "登录失败: " + info.Message,
			Error:   &info,
		})
		return
	}
	log.Printf("✅ 登录成功: %s (%s)", maskEmail(req.Email), result.PlanType)
	respondJSON(w, LoginResponse{
		Success: true,
		Message: "登录成功",
		Data:    result,
	})
}

func loginHTTPStatus(err error) int {
	if errors.Is(err, store.ErrAccountDiscarded) {
		return http.StatusGone
	}
	if errors.Is(err, store.ErrAccountBusy) {
		return http.StatusConflict
	}
	if errors.Is(err, store.ErrAccountNotFound) {
		return http.StatusNotFound
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return http.StatusGatewayTimeout
	}
	if upstreamStatus, ok := login.AuthHTTPStatus(err); ok {
		return upstreamStatus
	}
	if errors.Is(err, context.Canceled) {
		return http.StatusRequestTimeout
	}
	return http.StatusBadGateway
}

type loginStreamProgress struct {
	Type string `json:"type"`
	login.Progress
}

type loginStreamResult struct {
	Type string `json:"type"`
	LoginResponse
}

func serveLoginStream(w http.ResponseWriter, r *http.Request, run func(context.Context) (*login.LoginResult, error)) {
	_, ok := w.(http.Flusher)
	if !ok {
		respondJSONStatus(w, http.StatusInternalServerError, LoginResponse{Message: "服务器不支持实时进度"})
		return
	}
	w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache, no-store")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")
	controller := http.NewResponseController(w)
	defer controller.SetWriteDeadline(time.Time{})

	writeEvent := func(payload interface{}) bool {
		_ = controller.SetWriteDeadline(time.Now().Add(15 * time.Second))
		data, err := json.Marshal(payload)
		if err != nil {
			return false
		}
		if _, err := fmt.Fprintf(w, "data: %s\n\n", data); err != nil {
			return false
		}
		return controller.Flush() == nil
	}

	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	progressCh := make(chan login.Progress, 32)
	progressCtx := login.WithProgress(ctx, func(progress login.Progress) {
		select {
		case progressCh <- progress:
		default:
		}
	})
	var manualRequests chan manualEmailCodeEvent
	if enabled, _ := ctx.Value(manualEmailStreamKey{}).(bool); enabled {
		if session, ok := ctx.Value(adminSessionKey{}).(adminSessionProof); ok {
			manualRequests = make(chan manualEmailCodeEvent)
			progressCtx = login.WithManualEmailCode(progressCtx, waitForManualEmailCode(session, manualRequests))
		}
	}
	type loginOutcome struct {
		result *login.LoginResult
		err    error
	}
	outcomeCh := make(chan loginOutcome, 1)
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		result, err := run(progressCtx)
		outcomeCh <- loginOutcome{result: result, err: err}
	}()
	// Keep the concurrency slot until disconnect cancellation has cleaned up Chrome.
	defer func() { cancel(); <-finished }()

	if !writeEvent(loginStreamProgress{Type: "progress", Progress: login.Progress{
		Stage:   "queued",
		Message: "已开始登录",
	}}) {
		return
	}
	timings := make(map[string]int64)
	lastStage := "unknown"
	sendProgress := func(progress login.Progress) bool {
		lastStage = progress.Stage
		if progress.StageMS > 0 {
			timings[progress.Stage] += progress.StageMS
		}
		return writeEvent(loginStreamProgress{Type: "progress", Progress: progress})
	}
	ticker := time.NewTicker(10 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case progress := <-progressCh:
			if !sendProgress(progress) {
				return
			}
		case event := <-manualRequests:
			if !writeEvent(event) {
				return
			}
		case outcome := <-outcomeCh:
			// The runner has finished; deliver its remaining stages before the result.
			for len(progressCh) > 0 {
				if !sendProgress(<-progressCh) {
					return
				}
			}
			log.Printf("登录阶段耗时(ms): %v", timings)
			if outcome.err != nil {
				info := describeLoginError(outcome.err)
				if info.Stage == "unknown" || info.Code == "timeout" || info.Code == "canceled" {
					info.Stage = lastStage
				}
				log.Printf("❌ 登录失败: stage=%s code=%s status=%d", info.Stage, info.Code, info.HTTPStatus)
				writeEvent(loginStreamResult{Type: "result", LoginResponse: LoginResponse{
					Success: false,
					Message: "登录失败: " + info.Message,
					Error:   &info,
					Timings: timings,
				}})
				return
			}
			writeEvent(loginStreamResult{Type: "result", LoginResponse: LoginResponse{
				Success: true,
				Message: "登录成功",
				Data:    outcome.result,
				Timings: timings,
			}})
			return
		case <-ticker.C:
			_ = controller.SetWriteDeadline(time.Now().Add(15 * time.Second))
			if _, err := io.WriteString(w, ": ping\n\n"); err != nil {
				return
			}
			if controller.Flush() != nil {
				return
			}
		case <-r.Context().Done():
			return
		}
	}
}

func limitConcurrentLogins(slots chan struct{}, next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		select {
		case slots <- struct{}{}:
			defer func() { <-slots }()
			next(w, r)
		default:
			w.Header().Set("Retry-After", "5")
			respondJSONStatus(w, http.StatusTooManyRequests, LoginResponse{Message: "登录任务已满，请 5 秒后重试", Code: "platform_busy", RetryAfter: 5})
		}
	}
}

func handleHealth(w http.ResponseWriter, r *http.Request) {
	respondJSON(w, map[string]interface{}{
		"status":          "ok",
		"time":            time.Now().Format(time.RFC3339),
		"max_concurrent":  *maxConcurrent,
		"sub2_configured": sub2Importer != nil && sub2Importer.configured(),
	})
}

func handleReadiness(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		respondJSONStatus(w, http.StatusMethodNotAllowed, LoginResponse{Message: "Method not allowed"})
		return
	}
	if loginHistory == nil {
		respondJSONStatus(w, http.StatusServiceUnavailable, map[string]interface{}{
			"status": "not_ready", "database_ready": false,
		})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
	err := loginHistory.Ping(ctx)
	cancel()
	if err != nil {
		respondJSONStatus(w, http.StatusServiceUnavailable, map[string]interface{}{
			"status": "not_ready", "database_ready": false,
			"sub2_configured": sub2Importer != nil && sub2Importer.configured(),
		})
		return
	}
	respondJSON(w, map[string]interface{}{
		"status":          "ready",
		"database_ready":  true,
		"sub2_configured": sub2Importer != nil && sub2Importer.configured(),
	})
}

func serveIndex(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/" {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = io.WriteString(w, indexHTML)
}

func serveClientJS(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/javascript; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache")
	_, _ = io.WriteString(w, clientJS)
}

func corsMiddleware(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if origin := r.Header.Get("Origin"); origin != "" {
			parsed, err := url.Parse(origin)
			if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") ||
				parsed.Host != r.Host || parsed.User != nil || parsed.Path != "" || parsed.RawQuery != "" || parsed.Fragment != "" {
				respondJSONStatus(w, http.StatusForbidden, LoginResponse{Message: "不允许来自其他网站的请求"})
				return
			}
		}

		if r.Method == http.MethodOptions {
			w.Header().Set("Allow", "POST, OPTIONS")
			w.WriteHeader(http.StatusNoContent)
			return
		}

		next(w, r)
	}
}

func respondJSON(w http.ResponseWriter, data interface{}) {
	respondJSONStatus(w, http.StatusOK, data)
}

func respondJSONStatus(w http.ResponseWriter, status int, data interface{}) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(data)
}

// 验证登录请求
func validateLoginIdentity(req *LoginRequest) error {
	// 验证邮箱格式
	if !emailPattern.MatchString(req.Email) {
		return fmt.Errorf("邮箱格式不正确")
	}

	// 验证密码长度
	if len(req.Password) < 8 {
		return fmt.Errorf("密码长度至少8位")
	}

	// 验证 TOTP 密钥格式
	if !login.ValidateTOTPSecret(req.TotpSecret) {
		return fmt.Errorf("TOTP 密钥格式不正确（应为 Base32 格式）")
	}
	var err error
	req.EmailCodeURL, err = login.NormalizeEmailCodeURL(req.EmailCodeURL)
	if err != nil {
		return err
	}
	return nil
}

func validateLoginRequest(req *LoginRequest) error {
	if err := validateLoginIdentity(req); err != nil {
		return err
	}
	if err := login.ValidateLoginProxy(req.Proxy); err != nil {
		return fmt.Errorf("代理配置无效: %w", err)
	}
	if err := login.ValidateHTTPProxy(req.UpstreamProxy); err != nil {
		return fmt.Errorf("前置代理配置无效: %w", err)
	}
	if strings.EqualFold(strings.TrimSpace(req.Proxy), "direct") && strings.TrimSpace(req.UpstreamProxy) != "" {
		return fmt.Errorf("IPv4 直连不能同时填写前置代理")
	}
	if req.AutoDeliver && req.DeliveryOptions != nil {
		validate := req.DeliveryOptions.ValidateForImport
		if req.expectedBinding != nil {
			// An original-account update must not use new-account requirements.
			validate = req.DeliveryOptions.Validate
		}
		if err := validate(); err != nil {
			return fmt.Errorf("Sub2 交付参数无效: %w", err)
		}
	}

	return nil
}

// 获取客户端 IP
func getClientIP(r *http.Request) string {
	ip, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return ip
}

// 隐藏邮箱中间部分
func maskEmail(email string) string {
	parts := strings.Split(email, "@")
	if len(parts) != 2 {
		return email
	}

	local := parts[0]
	domain := parts[1]

	if len(local) <= 2 {
		return email
	}

	masked := string(local[0]) + "***" + string(local[len(local)-1]) + "@" + domain
	return masked
}

func openBrowser(url string) {
	var cmd string
	var args []string

	switch runtime.GOOS {
	case "darwin":
		cmd = "open"
		args = []string{url}
	case "linux":
		cmd = "xdg-open"
		args = []string{url}
	case "windows":
		cmd = "cmd"
		args = []string{"/c", "start", url}
	default:
		log.Printf("ℹ️  请手动打开浏览器访问: %s", url)
		return
	}

	if err := exec.Command(cmd, args...).Start(); err != nil {
		log.Printf("ℹ️  无法自动打开浏览器，请手动访问: %s", url)
	}
}
