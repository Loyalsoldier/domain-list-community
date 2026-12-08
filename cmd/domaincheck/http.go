package main

// 导入 HTTP 请求处理所需的包
import (
	"bytes"         // 用于去除响应体首尾空白
	"context"       // 用于请求的取消与超时
	"encoding/json" // 用于解码 JSON 响应
	"errors"        // 用于定义和判断错误
	"fmt"           // 用于格式化错误信息
	"io"            // 用于读取响应体
	"net/http"      // HTTP 客户端
	"net/url"       // 用于解析 URL
	"strconv"       // 用于解析 Retry-After 中的秒数
	"strings"       // 用于字符串处理
	"sync"          // 提供互斥锁
	"time"          // 用于计时与限速
)

// HTTP 请求相关常量
const (
	// 普通 JSON 的 Accept 头
	acceptJSON = "application/json"
	// RDAP 查询的 Accept 头，优先 RDAP JSON，兼容普通 JSON
	acceptRDAP = "application/rdap+json, application/json"
	// DNS-over-HTTPS JSON 接口的 Accept 头
	acceptDNS = "application/dns-json"
	// 请求使用的 User-Agent，标识本审计工具
	userAgent = "domain-list-community-domain-audit/1.0 (+https://github.com/v2fly/domain-list-community)"
	// 允许读取的 JSON 响应体最大字节数（2 MiB）
	maxJSONBytes = 2 * 1024 * 1024
	// 单个请求的最大尝试次数
	maxAttempts = 3
	// 单个请求允许跟随的最大重定向次数
	maxRedirects = 10
	// maxRetryWait is the longest server backoff a worker waits out. Workers share one queue, so
	// waiting stalls every registry; a longer backoff fails that host's requests immediately
	// instead of holding all workers until the audit deadline.
	// maxRetryWait 是工作协程愿意等待的最长服务器退避时间。所有工作协程共享一个任务队列，
	// 等待会拖慢所有注册局的检查；更长的退避会让该主机的请求立即失败，
	// 而不是占住所有工作协程直到审计截止时间。
	maxRetryWait = 30 * time.Minute
	// maxRetryAfter bounds Retry-After values before conversion to time.Duration.
	// maxRetryAfter 在转换为 time.Duration 之前限制 Retry-After 的取值上限，防止溢出。
	maxRetryAfter = 24 * time.Hour
)

// 预定义的哨兵错误，便于使用 errors.Is 判断
var (
	// 重定向不符合策略（非 HTTPS、过多次数或 Location 无效）
	errRedirectPolicy = errors.New("redirect refused")
	// 响应体为空
	errEmptyBody = errors.New("empty response body")
	// 服务器要求的退避时间超过允许上限
	errBackoffTooLong = errors.New("server backoff exceeds the retry limit")
)

// hostLimiter 是针对单个主机的请求限速器
type hostLimiter struct {
	// 保护 next 字段的互斥锁
	mu sync.Mutex
	// 下一次允许发起请求的时间
	next time.Time
}

// wait 阻塞直到允许向该主机发起下一个请求，并预约下一个时间槽
func (limiter *hostLimiter) wait(ctx context.Context, interval time.Duration) error {
	// 循环直到获得请求许可
	for {
		// 上下文已取消或超时则立即返回
		if err := ctx.Err(); err != nil {
			// 返回上下文错误
			return err
		}
		// 加锁以读取和修改 next
		limiter.mu.Lock()
		// 计算距离允许请求时间还剩多久
		delay := time.Until(limiter.next)
		// 已到达允许时间
		if delay <= 0 {
			// 预约下一个请求时间为当前时间加上间隔
			limiter.next = time.Now().Add(interval)
			// 解锁
			limiter.mu.Unlock()
			// 允许请求
			return nil
		}
		// 尚需等待，先解锁以免阻塞其他协程
		limiter.mu.Unlock()
		// Pacing never exceeds interval; only a server-requested backoff can be longer.
		// 正常限速等待不会超过 interval，只有服务器要求的退避才可能更长。
		if delay > max(maxRetryWait, interval) {
			// 退避时间过长，直接返回错误而不等待
			return fmt.Errorf("backing off for another %s: %w", delay.Round(time.Second), errBackoffTooLong)
		}
		// 等待 delay 时长（可被上下文中断）
		if err := pause(ctx, delay); err != nil {
			// 上下文被取消则返回错误
			return err
		}
		// 等待结束后重新循环检查（其他协程可能已占用该时间槽）
	}
}

// deferUntil 将该主机下次允许请求的时间推迟到 until（仅在更晚时生效）
func (limiter *hostLimiter) deferUntil(until time.Time) {
	// 加锁
	limiter.mu.Lock()
	// 函数返回时解锁
	defer limiter.mu.Unlock()
	// 只有新的时间更晚时才更新，避免缩短已有的退避
	if until.After(limiter.next) {
		// 更新下次允许请求的时间
		limiter.next = until
	}
}

// limiterFor 获取（或创建）指定主机的限速器
func (checker *checker) limiterFor(host string) *hostLimiter {
	// 原子地加载已存在的限速器，若不存在则存入新的
	value, _ := checker.limiters.LoadOrStore(host, &hostLimiter{})
	// 类型断言后返回
	return value.(*hostLimiter)
}

// pause 等待指定时长，若上下文先被取消则提前返回错误
func pause(ctx context.Context, delay time.Duration) error {
	// 创建定时器
	timer := time.NewTimer(delay)
	// 返回时停止定时器以释放资源
	defer timer.Stop()
	// 等待上下文取消或定时器触发，二者先到者生效
	select {
	// 上下文被取消
	case <-ctx.Done():
		// 返回上下文错误
		return ctx.Err()
	// 定时器到期
	case <-timer.C:
		// 正常返回
		return nil
	}
}

// retryDelay returns the Retry-After delay, capped at maxRetryAfter, or an exponential backoff.
// retryDelay 返回 Retry-After 指定的延迟（上限为 maxRetryAfter），否则返回指数退避时间。
func retryDelay(value string, attempt int) time.Duration {
	// HTTP/1 header parsing strips optional whitespace, but HTTP/2 field values arrive as sent.
	// HTTP/1 头解析会去掉可选空白，但 HTTP/2 字段值按原样到达，因此需要手动去除空格和制表符。
	value = strings.Trim(value, " \t")
	// delay-seconds is 1*DIGIT with no upper bound (RFC 9110, section 10.2.3).
	// delay-seconds 由一个或多个数字组成且没有上限（RFC 9110 第 10.2.3 节）。
	if value != "" && strings.Trim(value, "0123456789") == "" {
		// 将数字字符串解析为 int64 秒数
		seconds, err := strconv.ParseInt(value, 10, 64)
		// Digits can only fail to parse by exceeding int64. Saturate those and clamp before
		// multiplying so that huge values cannot overflow.
		// 纯数字只可能因超出 int64 而解析失败。对这类值以及超过上限的值直接取上限，
		// 在相乘之前截断，以避免巨大数值导致溢出。
		if err != nil || seconds > int64(maxRetryAfter/time.Second) {
			// 返回上限
			return maxRetryAfter
		}
		// 将秒数转换为 Duration 返回
		return time.Duration(seconds) * time.Second
	}
	// 尝试按 HTTP 日期格式解析，且日期在未来
	if date, err := http.ParseTime(value); err == nil && time.Until(date) > 0 {
		// 返回距该日期的时长，不超过上限
		return min(time.Until(date), maxRetryAfter)
	}
	// 没有有效的 Retry-After，使用指数退避：1s、2s、4s……
	return time.Duration(1<<attempt) * time.Second
}

// newRequest builds every hop from scratch so cookies or sensitive headers cannot leak across hosts.
// newRequest 为每一跳从头构建请求，防止 Cookie 或敏感请求头在不同主机之间泄露。
func newRequest(ctx context.Context, endpoint, accept string) (*http.Request, error) {
	// 创建绑定上下文的 GET 请求
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	// 创建失败（如 URL 非法）
	if err != nil {
		// 返回错误
		return nil, err
	}
	// 设置 Accept 头
	request.Header.Set("Accept", accept)
	// 设置 User-Agent 头
	request.Header.Set("User-Agent", userAgent)
	// 返回请求
	return request, nil
}

// get 发送 GET 请求并手动跟随重定向，每一跳都遵守对应主机的限速并只允许 HTTPS 重定向
func (checker *checker) get(ctx context.Context, endpoint, accept string) (*http.Response, error) {
	// 构建初始请求
	request, err := newRequest(ctx, endpoint, accept)
	// 构建失败
	if err != nil {
		// 返回错误
		return nil, err
	}
	// 复制一份客户端，避免修改共享客户端的配置
	client := *checker.client
	// 禁用自动重定向，直接返回 3xx 响应以便手动处理
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	// 逐跳处理，hop 从 1 开始计数
	for hop := 1; ; hop++ {
		// Start each network timeout only after this hop's pacing delay has elapsed.
		// 先等待本跳主机的限速延迟结束，再开始网络请求（及其超时计时）。
		if err := checker.limiterFor(request.URL.Host).wait(ctx, checker.interval); err != nil {
			// 若是退避时间过长导致的错误
			if errors.Is(err, errBackoffTooLong) {
				// 在错误信息前加上主机名
				return nil, fmt.Errorf("%s %w", request.URL.Host, err)
			}
			// 其他错误（如上下文取消）直接返回
			return nil, err
		}
		// 发送请求
		response, err := client.Do(request)
		// 请求失败
		if err != nil {
			// 返回错误
			return nil, err
		}
		// 确保响应关联了请求，便于后续获取实际响应的主机
		if response.Request == nil {
			// 补上请求
			response.Request = request
		}
		// 根据状态码判断是否为重定向
		switch response.StatusCode {
		// 301、302、303、307、308 均为重定向状态码
		case http.StatusMovedPermanently, http.StatusFound, http.StatusSeeOther, http.StatusTemporaryRedirect, http.StatusPermanentRedirect:
			// 没有 Location 头则无法跟随，直接返回该响应
			if response.Header.Get("Location") == "" {
				// 返回响应
				return response, nil
			}
		// 非重定向状态码
		default:
			// 直接返回响应
			return response, nil
		}
		// 解析 Location 头得到重定向目标（相对地址会基于当前请求解析）
		location, err := response.Location()
		// 关闭当前重定向响应的响应体
		_ = response.Body.Close()
		// 校验重定向是否符合策略
		switch {
		// Location 解析失败
		case err != nil:
			// 返回重定向策略错误
			return nil, fmt.Errorf("%w: %v", errRedirectPolicy, err)
		// 只允许重定向到 HTTPS
		case location.Scheme != "https":
			// 拒绝不安全的重定向（输出时隐藏密码等敏感信息）
			return nil, fmt.Errorf("%w: insecure redirect to %s", errRedirectPolicy, location.Redacted())
		// 达到最大重定向次数
		case hop >= maxRedirects:
			// 返回错误
			return nil, fmt.Errorf("%w: stopped after %d redirects", errRedirectPolicy, maxRedirects)
		}
		// 为重定向目标构建新的请求
		if request, err = newRequest(ctx, location.String(), accept); err != nil {
			// 构建失败则返回错误
			return nil, err
		}
	}
}

// failedHost returns the host of the redirect hop whose request failed, or fallback.
// failedHost 返回请求失败的那一跳的主机名；无法确定时返回 fallback。
func failedHost(err error, fallback string) string {
	// 用于接收 *url.Error 类型的错误
	var urlErr *url.Error
	// 如果错误链中包含 *url.Error
	if errors.As(err, &urlErr) {
		// 解析其中的 URL，成功且主机非空则返回该主机
		if failed, parseErr := url.Parse(urlErr.URL); parseErr == nil && failed.Host != "" {
			// 返回失败的主机
			return failed.Host
		}
	}
	// 返回备用主机
	return fallback
}

// getJSON decodes a complete, bounded 200 or 404 response. An empty body returns errEmptyBody.
// getJSON 解码完整且大小受限的 200 或 404 响应；响应体为空时返回 errEmptyBody。
func (checker *checker) getJSON(ctx context.Context, endpoint, accept string, target any) (int, error) {
	// 解析请求地址，用于获取主机名
	parsed, err := url.Parse(endpoint)
	// 解析失败
	if err != nil {
		// 返回错误
		return 0, err
	}
	// 最多尝试 maxAttempts 次
	for attempt := 0; attempt < maxAttempts; attempt++ {
		// 发送请求（含重定向处理）
		response, requestErr := checker.get(ctx, endpoint, accept)
		// 请求出错
		if requestErr != nil {
			// 还有剩余次数、上下文未取消，且错误不是重定向策略错误或退避过长错误时才重试
			if attempt < maxAttempts-1 && ctx.Err() == nil && !errors.Is(requestErr, errRedirectPolicy) && !errors.Is(requestErr, errBackoffTooLong) {
				// 对失败的主机施加指数退避
				checker.limiterFor(failedHost(requestErr, parsed.Host)).deferUntil(time.Now().Add(retryDelay("", attempt)))
				// 进行下一次尝试
				continue
			}
			// 不可重试，返回错误
			return 0, requestErr
		}
		// 获取响应状态码
		status := response.StatusCode
		// 429（请求过多）或 5xx（服务器错误）需要退避重试
		if status == http.StatusTooManyRequests || status >= 500 {
			// 关闭响应体
			_ = response.Body.Close()
			// 根据 Retry-After 头或指数退避计算延迟
			delay := retryDelay(response.Header.Get("Retry-After"), attempt)
			// Defer only the host that answered. A shared redirect entry may lead to other,
			// healthy targets; each hop still waits for its own host's limiter.
			// 只推迟实际给出响应的主机。共享的重定向入口可能指向其他健康的目标；
			// 每一跳仍会等待各自主机的限速器。
			checker.limiterFor(response.Request.URL.Host).deferUntil(time.Now().Add(delay))
			// 退避时间超过允许上限
			if delay > maxRetryWait {
				// 不再重试，返回退避过长错误
				return status, fmt.Errorf("HTTP %d with Retry-After %s: %w", status, delay.Round(time.Second), errBackoffTooLong)
			}
			// 还有剩余次数
			if attempt < maxAttempts-1 {
				// 进行下一次尝试
				continue
			}
			// 次数用尽，返回错误
			return status, fmt.Errorf("HTTP %d after %d attempts", status, maxAttempts)
		}
		// 只接受 200 和 404，其他状态码视为错误
		if status != http.StatusOK && status != http.StatusNotFound {
			// 关闭响应体
			_ = response.Body.Close()
			// 返回错误
			return status, fmt.Errorf("HTTP %d", status)
		}
		// 最多读取 maxJSONBytes+1 字节，多读 1 字节用于判断是否超限
		body, readErr := io.ReadAll(io.LimitReader(response.Body, maxJSONBytes+1))
		// 关闭响应体并记录错误
		closeErr := response.Body.Close()
		// 读取出错
		if readErr != nil {
			// 返回读取错误
			return status, fmt.Errorf("read JSON response: %w", readErr)
		}
		// 关闭出错
		if closeErr != nil {
			// 返回关闭错误
			return status, fmt.Errorf("close JSON response: %w", closeErr)
		}
		// 响应体超过大小上限
		if len(body) > maxJSONBytes {
			// 返回错误
			return status, fmt.Errorf("JSON response exceeds %d bytes", maxJSONBytes)
		}
		// 去除空白后为空，视为空响应体
		if len(bytes.TrimSpace(body)) == 0 {
			// 返回空响应体错误
			return status, errEmptyBody
		}
		// 将 JSON 解码到目标对象，并返回状态码与解码错误
		return status, json.Unmarshal(body, target)
	}
	// 理论上不会执行到这里；作为兜底返回尝试次数耗尽错误
	return 0, fmt.Errorf("request attempts exhausted")
}
