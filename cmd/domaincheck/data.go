package main

// 导入数据加载所需的包
import (
	"bufio"         // 用于逐行读取文件和命令输出
	"context"       // 用于控制外部命令的生命周期
	"fmt"           // 用于格式化错误信息
	"io"            // 提供 io.Reader 接口
	"io/fs"         // 提供目录遍历时的条目类型
	"maps"          // 用于获取 map 的键迭代器
	"net"           // 用于判断字符串是否为 IP 地址
	"os"            // 用于打开文件和访问标准错误输出
	"os/exec"       // 用于执行 git 命令
	"path/filepath" // 用于遍历目录和处理路径
	"slices"        // 用于对键进行排序
	"strings"       // 用于字符串处理
	"time"          // 用于解析提交时间

	"github.com/v2fly/domain-list-community/internal/dlc" // 项目内部包，提供规则类型常量
	"golang.org/x/net/publicsuffix"                       // 公共后缀列表（PSL），用于计算可注册域名
)

// source 记录某条规则在数据文件中的位置
type source struct {
	// 规则所在文件路径
	File string `json:"file"`
	// 规则所在行号
	Line int `json:"line"`
	// 规则原文
	Rule string `json:"rule"`
}

// domainEntry 表示一个注册域名及其相关信息
type domainEntry struct {
	// 注册域名（如 example.com）
	Domain string `json:"domain"`
	// 引用该注册域名的所有规则来源
	Sources []source `json:"sources"`
	// 该注册域名在 git 历史中首次出现的提交时间
	FirstSeen time.Time `json:"first_seen,omitzero"`
}

// inventory 是从数据目录中收集到的域名清单
type inventory struct {
	// 注册域名到条目的映射
	Domains map[string]*domainEntry
	// 字面量域名规则（domain: / full: 或无前缀）的总数
	LiteralRules int
	// 被跳过的规则按原因（类型）统计的数量
	Skipped map[string]int
}

// literalDomain 解析一行规则，返回其中的字面量主机名；若该行应被跳过，则在第二个返回值中给出跳过原因
func literalDomain(line string) (string, string) {
	// 去掉 "#" 及其后的注释内容
	line, _, _ = strings.Cut(line, "#")
	// 去掉首尾空白
	line = strings.TrimSpace(line)
	// 空行直接忽略（不计入跳过统计）
	if line == "" {
		// 返回两个空字符串
		return "", ""
	}
	// 转为小写后按第一个 ":" 切分出规则类型与值
	typ, value, specified := strings.Cut(strings.ToLower(line), ":")
	// 没有 ":" 说明未指定类型，默认为 domain 类型
	if !specified {
		// 取第一个字段作为主机名（去掉后面的属性如 @cn）
		return strings.Fields(typ)[0], ""
	}
	// 根据规则类型分别处理
	switch typ {
	// domain: 和 full: 类型都是字面量域名
	case dlc.RuleTypeDomain, dlc.RuleTypeFullDomain:
		// 按空白切分值部分
		fields := strings.Fields(value)
		// 值为空则以 "empty_domain" 原因跳过
		if len(fields) == 0 {
			// 返回跳过原因
			return "", "empty_domain"
		}
		// 返回第一个字段作为主机名
		return fields[0], ""
	// 其他类型（keyword、regexp、include 等）无法作为域名查询
	default:
		// 以规则类型作为跳过原因
		return "", typ
	}
}

// registrationDomain 根据 ICANN 公共后缀列表计算主机名的注册域名；无法确定时返回空字符串
func registrationDomain(host string) string {
	// PSL inclusion does not make Tor names or infrastructure names registrable.
	// 即使被 PSL 收录，Tor 域名（.onion）和基础设施域名（.arpa）也不可注册。
	if host == "onion" || strings.HasSuffix(host, ".onion") || host == "arpa" || strings.HasSuffix(host, ".arpa") {
		// 返回空字符串表示不可注册
		return ""
	}
	// IP 地址没有注册域名
	if net.ParseIP(host) != nil {
		// 返回空字符串
		return ""
	}
	// Ignore private PSL boundaries: a tenant of github.io is not a registry object.
	// 忽略 PSL 中的私有后缀边界：github.io 的租户并不是注册局中的对象。
	for candidate := host; candidate != ""; {
		// 获取候选名的公共后缀，以及该后缀是否由 ICANN 管理
		suffix, icann := publicsuffix.PublicSuffix(candidate)
		// 只有 ICANN 管理的后缀才作为注册边界
		if icann {
			// 主机名本身就是公共后缀（如 "com"），没有注册域名
			if host == suffix {
				// 返回空字符串
				return ""
			}
			// 去掉后缀得到前缀部分
			prefix := strings.TrimSuffix(host, "."+suffix)
			// 将前缀按 "." 切分成标签
			labels := strings.Split(prefix, ".")
			// 取前缀的最后一个标签加上后缀，即为注册域名
			return labels[len(labels)-1] + "." + suffix
		}
		// 当前后缀为私有后缀，去掉最左侧标签后继续尝试
		_, rest, found := strings.Cut(candidate, ".")
		// 已无法继续切分
		if !found {
			// 返回空字符串
			return ""
		}
		// 以更短的名称作为新的候选
		candidate = rest
	}
	// 未找到 ICANN 后缀，返回空字符串
	return ""
}

// loadInventory 遍历数据目录中的所有文件，收集字面量域名规则并按注册域名分组
func loadInventory(dataPath string) (*inventory, error) {
	// 初始化清单及其内部 map
	result := &inventory{Domains: make(map[string]*domainEntry), Skipped: make(map[string]int)}
	// 递归遍历数据目录
	err := filepath.WalkDir(dataPath, func(path string, entry fs.DirEntry, walkErr error) error {
		// 遍历过程中出错则直接返回该错误
		if walkErr != nil {
			// 返回遍历错误
			return walkErr
		}
		// 跳过目录本身，只处理文件
		if entry.IsDir() {
			// 继续遍历
			return nil
		}
		// 打开文件
		file, err := os.Open(path)
		// 打开失败则返回错误
		if err != nil {
			// 返回错误
			return err
		}
		// 处理完毕后关闭文件
		defer file.Close()
		// 创建逐行扫描器
		scanner := bufio.NewScanner(file)
		// 当前行号
		lineNumber := 0
		// 逐行读取
		for scanner.Scan() {
			// 行号加一
			lineNumber++
			// 解析当前行，得到主机名或跳过原因
			host, skip := literalDomain(scanner.Text())
			// 若需要跳过
			if skip != "" {
				// 按原因计数
				result.Skipped[skip]++
				// 处理下一行
				continue
			}
			// 空行或纯注释行
			if host == "" {
				// 处理下一行
				continue
			}
			// 字面量规则计数加一
			result.LiteralRules++
			// 计算该主机名的注册域名
			domain := registrationDomain(host)
			// 没有可注册域名
			if domain == "" {
				// 以 "no_registry_domain" 原因计数
				result.Skipped["no_registry_domain"]++
				// 处理下一行
				continue
			}
			// 若该注册域名还未出现过
			if result.Domains[domain] == nil {
				// 创建新的条目
				result.Domains[domain] = &domainEntry{Domain: domain}
			}
			// 追加该规则的来源信息
			result.Domains[domain].Sources = append(result.Domains[domain].Sources, source{
				// 记录统一为正斜杠的文件路径、行号和去除首尾空白的规则原文
				File: filepath.ToSlash(path), Line: lineNumber, Rule: strings.TrimSpace(scanner.Text()),
			})
		}
		// 返回扫描过程中的错误（若有）
		return scanner.Err()
	})
	// 遍历出错
	if err != nil {
		// 返回错误
		return nil, err
	}
	// 一个注册域名都没有找到
	if len(result.Domains) == 0 {
		// 返回错误
		return nil, fmt.Errorf("no registrable domains found in %q", dataPath)
	}
	// 返回清单
	return result, nil
}

// readHistory 解析 git log 补丁输出，为每个注册域名记录最早被添加的提交时间
func readHistory(reader io.Reader, domains map[string]*domainEntry) error {
	// 创建逐行扫描器
	scanner := bufio.NewScanner(reader)
	// 将单行最大长度提高到 4 MiB，初始缓冲区为 64 KiB，避免长行导致扫描失败
	scanner.Buffer(make([]byte, 64*1024), 4*1024*1024)
	// 当前所处提交的时间
	var committed time.Time
	// 逐行读取
	for scanner.Scan() {
		// 当前行文本
		line := scanner.Text()
		// 以 "DLC-COMMIT " 开头的行标记一个新提交及其时间
		if strings.HasPrefix(line, "DLC-COMMIT ") {
			// 解析提交时间（严格 ISO 8601 / RFC 3339 格式）
			parsed, err := time.Parse(time.RFC3339, strings.TrimPrefix(line, "DLC-COMMIT "))
			// 解析失败则返回错误
			if err != nil {
				// 返回错误
				return err
			}
			// 更新当前提交时间
			committed = parsed
			// 处理下一行
			continue
		}
		// 只处理新增行（以 "+" 开头），跳过 "+++" 文件头以及尚未遇到提交标记的行
		if !strings.HasPrefix(line, "+") || strings.HasPrefix(line, "+++") || committed.IsZero() {
			// 处理下一行
			continue
		}
		// 去掉 "+" 前缀后解析规则中的主机名
		host, _ := literalDomain(strings.TrimPrefix(line, "+"))
		// 不是字面量域名规则
		if host == "" {
			// 处理下一行
			continue
		}
		// 查找该主机名对应的注册域名条目
		entry := domains[registrationDomain(host)]
		// 条目存在，且尚无首次出现时间或当前提交更早
		if entry != nil && (entry.FirstSeen.IsZero() || committed.Before(entry.FirstSeen)) {
			// 更新首次出现时间
			entry.FirstSeen = committed
		}
	}
	// 返回扫描错误（若有）
	return scanner.Err()
}

// loadHistory 运行 git log 获取数据目录的完整变更历史，并据此填充各域名的首次出现时间
func loadHistory(ctx context.Context, dataPath string, domains map[string]*domainEntry) error {
	// 检查当前仓库是否为浅克隆
	shallow, err := exec.CommandContext(ctx, "git", "rev-parse", "--is-shallow-repository").Output()
	// 命令执行失败
	if err != nil {
		// 返回错误
		return err
	}
	// 输出不是 "false"，说明是浅克隆，历史不完整
	if strings.TrimSpace(string(shallow)) != "false" {
		// 要求使用 fetch-depth: 0 获取完整历史
		return fmt.Errorf("complete git history is required; checkout with fetch-depth: 0")
	}
	// Walk every parent and emit ordinary patches for rules introduced during merges.
	// 遍历每个父提交，并为合并过程中引入的规则输出普通补丁。
	// 参数说明：每个提交输出 "DLC-COMMIT <严格 ISO 时间>"；完整历史；合并提交分别对每个父提交输出差异；
	// 禁用颜色、外部 diff、文本转换和重命名检测；只看新增与修改的文件；无上下文行；输出补丁；仅限数据目录
	command := exec.CommandContext(ctx, "git", "log", "--format=DLC-COMMIT %cI", "--full-history", "--diff-merges=separate", "--no-color", "--no-ext-diff", "--no-textconv", "--no-renames", "--diff-filter=AM", "--unified=0", "-p", "--", dataPath)
	// 将 git 的错误输出直接转发到标准错误
	command.Stderr = os.Stderr
	// 获取命令标准输出的管道
	pipe, err := command.StdoutPipe()
	// 创建管道失败
	if err != nil {
		// 返回错误
		return err
	}
	// 启动命令
	if err := command.Start(); err != nil {
		// 启动失败则返回错误
		return err
	}
	// 以流式方式解析命令输出
	if err := readHistory(pipe, domains); err != nil {
		// Report the parse failure rather than the resulting "signal: killed".
		// 报告解析失败本身，而不是随后产生的 "signal: killed" 错误。
		_ = command.Process.Kill()
		// 等待进程退出以回收资源，忽略其错误
		_ = command.Wait()
		// 返回解析错误
		return err
	}
	// 等待命令结束并返回其退出状态
	return command.Wait()
}

// sortedDomains 返回按字典序排序的注册域名列表
func sortedDomains(domains map[string]*domainEntry) []string {
	// 收集 map 的所有键并排序后返回
	return slices.Sorted(maps.Keys(domains))
}
