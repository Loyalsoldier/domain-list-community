package main

// 导入检查逻辑所需的标准库包
import (
	"context"  // 用于请求的取消与超时控制
	"errors"   // 用于判断错误类型
	"fmt"      // 用于格式化错误信息
	"net/http" // 用于 HTTP 客户端和状态码常量
	"net/url"  // 用于解析 URL 和转义路径/查询参数
	"strings"  // 用于字符串处理
	"sync"     // 提供 sync.Map 以并发安全地保存各主机限速器
	"time"     // 用于解析和比较注册时间
)

// bootstrapURL 是 IANA 发布的 RDAP DNS 引导文件地址，记录了各顶级域对应的 RDAP 服务
const bootstrapURL = "https://data.iana.org/rdap/dns.json"

// 域名检查结果的状态常量
const (
	// 域名已注册
	statusRegistered = "registered"
	// 域名可能未注册（RDAP 返回 404 且两个 DNS 解析器均返回 NXDOMAIN）
	statusPossiblyUnregistered = "possibly_unregistered"
	// 域名可能被重新注册（注册时间晚于规则首次出现的时间）
	statusPossiblyReregistered = "possibly_reregistered"
	// 无法确定状态（网络错误、响应异常等）
	statusUnknown = "unknown"
	// 不支持（该后缀在 IANA 引导文件中没有 HTTPS RDAP 服务）
	statusUnsupported = "unsupported"
)

// DNS RR type and response codes used by the JSON DNS-over-HTTPS APIs.
// 以下为 JSON 格式 DNS-over-HTTPS 接口中使用的 DNS 记录类型和响应码。
const (
	// NS 记录类型的编号为 2
	dnsTypeNS = 2
	// 响应码 0 表示 NOERROR（查询成功）
	dnsRcodeNoError = 0
	// 响应码 3 表示 NXDOMAIN（域名不存在）
	dnsRcodeNXDomain = 3
)

// checkResult 保存单个注册域名的检查结果，会被序列化到 JSON 报告中
type checkResult struct {
	// 嵌入域名条目（域名、来源规则、首次出现时间），其字段会被平铺到 JSON 中
	*domainEntry
	// 检查状态，取值为上面定义的 status* 常量之一
	Status string `json:"status"`
	// 查询所用的 RDAP URL
	RDAPURL string `json:"rdap_url,omitempty"`
	// RDAP 请求返回的 HTTP 状态码
	HTTPStatus int `json:"http_status,omitempty"`
	// RDAP 中记录的最早注册时间
	Registered time.Time `json:"registered,omitzero"`
	// 各 DNS 解析器返回的查询状态（仅在 RDAP 404 时查询）
	DNS []string `json:"dns,omitempty"`
	// 注册局返回的域名状态列表（如 clientTransferProhibited）
	RegistryStatus []string `json:"registry_status,omitempty"`
	// 结果的补充说明或错误详情
	Detail string `json:"detail,omitempty"`
}

// rdapResponse 表示 RDAP 域名查询响应中本程序关心的字段
type rdapResponse struct {
	// 对象类型名称，域名查询应为 "domain"
	ObjectClassName string `json:"objectClassName"`
	// LDH（字母、数字、连字符）格式的域名
	LDHName string `json:"ldhName"`
	// 域名状态列表
	Status []string `json:"status"`
	// RDAP 错误响应中的错误码（例如 404）
	ErrorCode int `json:"errorCode"`
	// 事件列表（注册、续费、过期等）
	Events []struct {
		// 事件动作，例如 "registration"
		Action string `json:"eventAction"`
		// 事件日期（RFC 3339 格式字符串）
		Date string `json:"eventDate"`
	} `json:"events"`
}

// checker 封装执行 RDAP 与 DNS 检查所需的状态
type checker struct {
	// 用于发送请求的 HTTP 客户端
	client *http.Client
	// 域名后缀到 RDAP 服务基础 URL 的映射
	services map[string]string
	// 对同一主机请求之间的最小间隔
	interval time.Duration
	// 主机名到 *hostLimiter 的并发安全映射，用于按主机限速
	limiters sync.Map
	// DNS-over-HTTPS 解析器地址列表
	resolvers []string
}

// newChecker 创建检查器，并下载解析 IANA 的 RDAP 引导文件以建立后缀到服务的映射
func newChecker(ctx context.Context, client *http.Client, interval time.Duration) (*checker, error) {
	// 初始化检查器实例
	result := &checker{
		// 设置 HTTP 客户端、请求间隔，并初始化服务映射
		client: client, interval: interval, services: make(map[string]string),
		// 使用 Google 和 Cloudflare 两个 DoH 解析器进行交叉确认
		resolvers: []string{"https://dns.google/resolve", "https://cloudflare-dns.com/dns-query"},
	}
	// 定义用于解码引导文件的结构
	var bootstrap struct {
		// services 为数组，每项是 [[后缀列表], [服务 URL 列表]]
		Services [][][]string `json:"services"`
	}
	// 请求并解码引导文件
	status, err := result.getJSON(ctx, bootstrapURL, acceptJSON, &bootstrap)
	// 请求或解码失败则返回错误
	if err != nil {
		// 返回原始错误
		return nil, err
	}
	// 引导文件必须返回 HTTP 200
	if status != http.StatusOK {
		// 非 200 时返回错误
		return nil, fmt.Errorf("bootstrap returned HTTP %d", status)
	}
	// 遍历引导文件中的每一项服务
	for _, service := range bootstrap.Services {
		// 每项必须恰好包含后缀列表和 URL 列表两部分
		if len(service) != 2 {
			// 格式不正确时返回错误
			return nil, fmt.Errorf("invalid RDAP bootstrap service")
		}
		// 遍历该服务的所有 URL
		for _, endpoint := range service[1] {
			// 解析 URL
			parsed, err := url.Parse(endpoint)
			// 只接受合法的 HTTPS URL，否则跳过
			if err != nil || parsed.Scheme != "https" || parsed.Host == "" {
				// 尝试下一个 URL
				continue
			}
			// 将该服务的所有后缀映射到此 URL
			for _, suffix := range service[0] {
				// 后缀转为小写，URL 去掉末尾斜杠
				result.services[strings.ToLower(suffix)] = strings.TrimRight(endpoint, "/")
			}
			// 找到第一个可用的 HTTPS URL 后即停止
			break
		}
	}
	// 若没有任何可用的 HTTPS 服务
	if len(result.services) == 0 {
		// 返回错误
		return nil, fmt.Errorf("RDAP bootstrap contains no HTTPS services")
	}
	// 返回构建好的检查器
	return result, nil
}

// rdapURL 根据域名的最长匹配后缀找到对应的 RDAP 服务，并生成域名查询 URL
func (checker *checker) rdapURL(domain string) string {
	// 从完整域名开始，逐级去掉最左侧标签进行匹配
	for suffix := domain; suffix != ""; {
		// 如果当前后缀存在对应的 RDAP 服务
		if endpoint := checker.services[suffix]; endpoint != "" {
			// 拼接出 "<服务地址>/domain/<转义后的域名>" 并返回
			return endpoint + "/domain/" + url.PathEscape(domain)
		}
		// 以第一个 "." 为界切分，取剩余部分作为更短的后缀
		_, rest, found := strings.Cut(suffix, ".")
		// 已没有 "." 可切分，说明所有后缀都不匹配
		if !found {
			// 退出循环
			break
		}
		// 继续匹配更短的后缀
		suffix = rest
	}
	// 没有匹配的服务，返回空字符串
	return ""
}

// dnsStatus 使用指定的 DoH 解析器查询域名的 NS 记录，并返回 DNS 响应状态
func (checker *checker) dnsStatus(ctx context.Context, resolver, domain string) string {
	// 构造查询 URL：查询完全限定域名（以 "." 结尾）的 NS 记录
	endpoint := resolver + "?name=" + url.QueryEscape(domain+".") + "&type=NS"
	// 定义用于解码 DoH JSON 响应的结构
	var response struct {
		// DNS 响应码，使用指针以区分字段缺失和值为 0
		Status *int `json:"Status"`
		// 问题段，用于核对响应确实对应本次查询
		Question []struct {
			// 查询的域名
			Name string `json:"name"`
			// 查询的记录类型
			Type int `json:"type"`
		} `json:"Question"`
	}
	// 发送请求并解码响应
	status, err := checker.getJSON(ctx, endpoint, acceptDNS, &response)
	// 请求失败、非 200 或缺少 Status 字段时视为未知
	if err != nil || status != http.StatusOK || response.Status == nil {
		// 返回未知
		return "unknown"
	}
	// 问题段必须只有一条，且域名与类型都与查询一致，否则视为未知
	if len(response.Question) != 1 || !strings.EqualFold(strings.TrimSuffix(response.Question[0].Name, "."), domain) || response.Question[0].Type != dnsTypeNS {
		// 返回未知
		return "unknown"
	}
	// 根据响应码返回对应的文字描述
	switch *response.Status {
	// 响应码为 NOERROR
	case dnsRcodeNoError:
		// 返回 "NOERROR"
		return "NOERROR"
	// 响应码为 NXDOMAIN
	case dnsRcodeNXDomain:
		// 返回 "NXDOMAIN"
		return "NXDOMAIN"
	// 其他响应码
	default:
		// 返回 "RCODE_<数字>" 形式
		return fmt.Sprintf("RCODE_%d", *response.Status)
	}
}

// check 对单个注册域名执行 RDAP 查询（必要时辅以 DNS 查询），并返回检查结果
func (checker *checker) check(ctx context.Context, entry *domainEntry) checkResult {
	// 初始化结果，默认状态为未知
	result := checkResult{domainEntry: entry, Status: statusUnknown}
	// 计算该域名的 RDAP 查询 URL
	result.RDAPURL = checker.rdapURL(entry.Domain)
	// 若找不到对应的 RDAP 服务
	if result.RDAPURL == "" {
		// 标记为不支持
		result.Status = statusUnsupported
		// 记录原因：IANA 引导文件中没有 HTTPS RDAP 服务
		result.Detail = "No HTTPS RDAP service in IANA bootstrap"
		// 直接返回结果
		return result
	}
	// 用于接收 RDAP 响应
	var response rdapResponse
	// 发送 RDAP 请求并解码响应
	status, err := checker.getJSON(ctx, result.RDAPURL, acceptRDAP, &response)
	// 记录 HTTP 状态码
	result.HTTPStatus = status
	// Some registries, including Verisign for .com and .net, answer 404 with an empty body.
	// 部分注册局（如负责 .com 和 .net 的 Verisign）对不存在的域名返回空响应体的 404。
	emptyNotFound := status == http.StatusNotFound && errors.Is(err, errEmptyBody)
	// 若发生错误且不是“空体 404”这种可接受的情况
	if err != nil && !emptyNotFound {
		// 记录错误详情
		result.Detail = err.Error()
		// 以未知状态返回
		return result
	}
	// 处理 RDAP 返回 404 的情况
	if status == http.StatusNotFound {
		// A non-RDAP 404 body, such as a proxy error page, is not evidence of a missing domain.
		// 非 RDAP 格式的 404 响应体（例如代理错误页）不能作为域名不存在的证据。
		if !emptyNotFound && response.ErrorCode != http.StatusNotFound {
			// 记录原因
			result.Detail = "HTTP 404 with a body that is not an RDAP errorCode of 404"
			// 以未知状态返回
			return result
		}
		// 依次使用每个 DNS 解析器查询该域名
		for _, resolver := range checker.resolvers {
			// 将查询结果追加到 DNS 列表中
			result.DNS = append(result.DNS, checker.dnsStatus(ctx, resolver, entry.Domain))
		}
		// 只有两个解析器都返回 NXDOMAIN 时才认为可能未注册
		if len(result.DNS) == 2 && result.DNS[0] == "NXDOMAIN" && result.DNS[1] == "NXDOMAIN" {
			// 标记为可能未注册
			result.Status = statusPossiblyUnregistered
			// 提示需要人工复核后再删除
			result.Detail = "Registry RDAP 404 and NXDOMAIN from two resolvers; review before removal"
		} else {
			// 否则保持未知状态，并说明缺少两次 NXDOMAIN 确认
			result.Detail = "Registry RDAP 404 without two NXDOMAIN confirmations"
		}
		// 返回结果
		return result
	}
	// 校验响应对象类型为 domain 且域名与查询的一致（忽略大小写和末尾的点）
	if response.ObjectClassName != "domain" || !strings.EqualFold(strings.TrimSuffix(response.LDHName, "."), entry.Domain) {
		// 记录原因
		result.Detail = "RDAP response does not identify the queried domain"
		// 以未知状态返回
		return result
	}
	// 标记为已注册
	result.Status = statusRegistered
	// 记录注册局返回的域名状态
	result.RegistryStatus = response.Status
	// 遍历所有事件，寻找最早的注册事件
	for _, event := range response.Events {
		// Ignore "reregistration": some registries, such as Google Registry, use it for renewals.
		// 忽略 "reregistration" 事件：部分注册局（如 Google Registry）用它表示续费。
		if event.Action != "registration" {
			// 跳过非注册事件
			continue
		}
		// 按 RFC 3339 格式解析事件日期
		registered, err := time.Parse(time.RFC3339, event.Date)
		// 日期格式非法
		if err != nil {
			// 状态改回未知
			result.Status = statusUnknown
			// 记录原因
			result.Detail = "Invalid RDAP registration event date"
			// 返回结果
			return result
		}
		// 若尚未记录注册时间，或当前时间更早，则更新为更早的时间
		if result.Registered.IsZero() || registered.Before(result.Registered) {
			// 保存注册时间
			result.Registered = registered
		}
	}
	// Registry timestamps and commit clocks may differ; require a full day of separation.
	// 注册局时间戳与提交时间可能存在偏差，因此要求相差超过整整一天。
	if !entry.FirstSeen.IsZero() && result.Registered.After(entry.FirstSeen.Add(24*time.Hour)) {
		// 注册时间晚于规则首次出现时间 24 小时以上，标记为可能被重新注册
		result.Status = statusPossiblyReregistered
		// 提示需要人工核实所有权
		result.Detail = "Registration postdates earliest rule history by more than 24 hours; ownership needs manual verification"
	}
	// 返回最终结果
	return result
}
