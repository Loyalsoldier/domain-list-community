package main

// 导入生成报告所需的包
import (
	"encoding/json" // 用于生成 JSON 报告
	"fmt"           // 用于格式化输出
	"html"          // 用于转义 HTML 特殊字符
	"os"            // 用于创建目录、写文件和读取环境变量
	"path/filepath" // 用于拼接文件路径
	"slices"        // 用于排序
	"strings"       // 用于构建字符串
	"time"          // 用于时间格式化
)

// writeReports 根据检查结果生成 report.json（完整数据）和 summary.md（摘要）两份报告
func writeReports(outputDir string, data *inventory, results []checkResult) error {
	// 按状态统计域名数量
	counts := make(map[string]int)
	// 缺少 git 历史（首次出现时间）的域名数量
	missingHistory := 0
	// 已注册但缺少注册时间的域名数量
	missingRegistration := 0
	// 遍历所有检查结果
	for _, result := range results {
		// 对应状态计数加一
		counts[result.Status]++
		// 没有首次出现时间
		if result.FirstSeen.IsZero() {
			// 缺少历史计数加一
			missingHistory++
		}
		// 已注册但没有注册时间
		if result.Status == statusRegistered && result.Registered.IsZero() {
			// 缺少注册时间计数加一
			missingRegistration++
		}
	}
	// 定义并填充 JSON 报告的结构
	report := struct {
		// 报告生成时间
		GeneratedAt time.Time `json:"generated_at"`
		// 当前提交的 SHA（来自 GitHub Actions 环境变量）
		Commit string `json:"commit,omitempty"`
		// 字面量规则总数
		LiteralRules int `json:"literal_rules"`
		// 注册域名总数
		RegistrationDomains int `json:"registration_domains"`
		// 被跳过的规则统计
		SkippedRules map[string]int `json:"skipped_rules"`
		// 各状态的数量统计
		Counts map[string]int `json:"counts"`
		// 缺少历史的域名数量
		MissingHistory int `json:"missing_history"`
		// 缺少注册时间的域名数量
		MissingRegistration int `json:"missing_registration_date"`
		// 所有检查结果
		Results []checkResult `json:"results"`
	}{
		// 使用 UTC 当前时间和 GITHUB_SHA 环境变量
		GeneratedAt: time.Now().UTC(), Commit: os.Getenv("GITHUB_SHA"),
		// 填充规则与域名统计
		LiteralRules: data.LiteralRules, RegistrationDomains: len(results), SkippedRules: data.Skipped,
		// 填充状态统计、缺失统计及全部结果
		Counts: counts, MissingHistory: missingHistory, MissingRegistration: missingRegistration, Results: results,
	}
	// 以两个空格缩进序列化为 JSON
	encoded, err := json.MarshalIndent(report, "", "  ")
	// 序列化失败
	if err != nil {
		// 返回错误
		return fmt.Errorf("encode audit report: %w", err)
	}
	// 创建输出目录（若已存在则无操作）
	if err := os.MkdirAll(outputDir, 0755); err != nil {
		// 创建失败则返回错误
		return err
	}
	// 写入 report.json，末尾追加换行
	if err := os.WriteFile(filepath.Join(outputDir, "report.json"), append(encoded, '\n'), 0644); err != nil {
		// 写入失败则返回错误
		return err
	}
	// 用于构建 Markdown 摘要
	var summary strings.Builder
	// 写入标题
	fmt.Fprintln(&summary, "# Domain registration audit")
	// 写入扫描规模说明
	fmt.Fprintf(&summary, "\nScanned %d literal rules, grouped into %d registration domains.\n", data.LiteralRules, len(results))
	// 写入免责声明：报告仅供人工复核参考，不会自动删除规则
	fmt.Fprintln(&summary, "\nThis is an advisory report for manual review. No rules are removed automatically. Registered does not mean ownership is correct. A later registration date suggests a lapse but does not prove a change of owner.")
	// 写入状态统计表头
	fmt.Fprintln(&summary, "\n| Result | Domains |\n| --- | ---: |")
	// 按固定顺序遍历所有状态
	for _, status := range []string{statusRegistered, statusPossiblyUnregistered, statusPossiblyReregistered, statusUnknown, statusUnsupported} {
		// 写入每个状态的数量
		fmt.Fprintf(&summary, "| %s | %d |\n", status, counts[status])
	}
	// 说明未知/不支持结果属于覆盖缺口，并列出缺少注册时间和历史的数量
	fmt.Fprintf(&summary, "\nUnknown and unsupported results are coverage gaps, not evidence of expiry. Registration-date comparison was unavailable for %d registered domains without a registration date, and %d domains without rule history.\n", missingRegistration, missingHistory)
	// 存在未知结果时
	if counts[statusUnknown] > 0 {
		// 加粗提示覆盖不完整
		fmt.Fprintln(&summary, "\n**Coverage is incomplete.** Inspect `unknown` results in the JSON report before drawing conclusions.")
	}
	// 写入跳过规则小节标题
	fmt.Fprintln(&summary, "\nSkipped rules:")
	// 收集所有跳过原因
	skipTypes := make([]string, 0, len(data.Skipped))
	// 遍历跳过统计的键
	for typ := range data.Skipped {
		// 追加跳过原因
		skipTypes = append(skipTypes, typ)
	}
	// 排序以保证输出稳定
	slices.Sort(skipTypes)
	// 遍历排序后的跳过原因
	for _, typ := range skipTypes {
		// 写入每个原因及其数量（原因经过 Markdown 转义）
		fmt.Fprintf(&summary, "- %s: %d\n", markdownText(typ), data.Skipped[typ])
	}
	// 说明哪些规则不在审计范围内
	fmt.Fprintln(&summary, "\nIncludes are covered through their source files. Keywords and regular expressions cannot be queried as DNS names. TLD-only names and names without an ICANN registration boundary are excluded, along with Tor .onion names and infrastructure .arpa names.")
	// 写入复核候选小节，并说明判定“未注册”的标准
	fmt.Fprintln(&summary, "\n## Review candidates\n\nA missing registration requires a registry RDAP HTTP 404, with an empty body or `errorCode: 404`, plus NXDOMAIN from both Google and Cloudflare DNS for the registration domain. NOERROR (including NODATA), DNS failures, other 404 bodies and unsupported registries are not classified as unregistered.")
	// 写入候选表头
	fmt.Fprintln(&summary, "\n| Domain | Finding | First in history (UTC) | Registered (UTC) | Source locations |\n| --- | --- | --- | --- | --- |")
	// 候选数量
	candidates := 0
	// 遍历所有结果
	for _, result := range results {
		// 只关注“可能未注册”和“可能被重新注册”的结果
		if result.Status != statusPossiblyUnregistered && result.Status != statusPossiblyReregistered {
			// 跳过其他结果
			continue
		}
		// 候选数量加一
		candidates++
		// 摘要中最多展示 100 个候选
		if candidates > 100 {
			// 超出部分只计数不展示
			continue
		}
		// 最多收集 3 个来源位置
		locations := make([]string, 0, 3)
		// 遍历前 3 个（或更少）来源
		for _, source := range result.Sources[:min(3, len(result.Sources))] {
			// 格式化为 "文件:行号"
			locations = append(locations, fmt.Sprintf("%s:%d", markdownText(source.File), source.Line))
		}
		// 写入表格行：域名、发现、首次出现日期、注册日期、来源位置
		fmt.Fprintf(&summary, "| %s | %s | %s | %s | %s |\n", markdownText(result.Domain), result.Status, reportDate(result.FirstSeen), reportDate(result.Registered), strings.Join(locations, ", "))
	}
	// 写入候选总数并提示下载完整 JSON 报告
	fmt.Fprintf(&summary, "\n%d review candidates. Summary shows at most 100; download `report.json` for every result, source rule, RDAP URL, registry status and DNS confirmation.\n", candidates)
	// 说明历史比较的方法与审计的局限
	fmt.Fprintln(&summary, "\nHistory uses the earliest addition of any rule for the registration domain in this repository, with a 24-hour margin for timestamp differences. Imported lists and registry timestamp changes may need additional verification. DNS is queried only to confirm RDAP-not-found candidates; subdomain availability and live ownership changes without re-registration are outside this audit.")
	// 写入 summary.md
	if err := os.WriteFile(filepath.Join(outputDir, "summary.md"), []byte(summary.String()), 0644); err != nil {
		// 写入失败则返回错误
		return err
	}
	// 在控制台打印报告保存位置及关键统计
	fmt.Printf("Audit reports saved to %s: %d review candidates, %d unknown, %d unsupported\n", outputDir, candidates, counts[statusUnknown], counts[statusUnsupported])
	// 如果没有任何结论性的注册局响应
	if counts[statusRegistered]+counts[statusPossiblyUnregistered]+counts[statusPossiblyReregistered] == 0 {
		// 返回错误，提示报告虽已保存但存在覆盖缺口
		return fmt.Errorf("no conclusive registry responses; reports saved with coverage gaps")
	}
	// 成功
	return nil
}

// markdownText 转义文本，使其可以安全地放入 Markdown 表格单元格
func markdownText(value string) string {
	// 先进行 HTML 转义，再转义竖线并将换行/回车替换为空格
	return strings.NewReplacer("|", "\\|", "\n", " ", "\r", " ").Replace(html.EscapeString(value))
}

// reportDate 将时间格式化为 UTC 日期（YYYY-MM-DD），零值返回 "unknown"
func reportDate(value time.Time) string {
	// 时间为零值
	if value.IsZero() {
		// 返回 "unknown"
		return "unknown"
	}
	// 转为 UTC 并按日期格式输出
	return value.UTC().Format(time.DateOnly)
}
