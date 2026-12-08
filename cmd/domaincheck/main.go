// domaincheck 命令用于审计域名列表中的注册域名，检查它们是否仍然注册、是否可能已过期或被重新注册。
package main

// 导入程序所需的标准库包
import (
	"context"     // 用于传递取消信号和超时控制
	"errors"      // 用于合并多个错误
	"flag"        // 用于解析命令行参数
	"fmt"         // 用于格式化输出
	"net/http"    // 用于创建 HTTP 客户端
	"os"          // 用于访问标准错误输出和退出进程
	"os/signal"   // 用于捕获操作系统中断信号
	"sync"        // 用于等待所有工作协程结束
	"sync/atomic" // 用于并发安全地统计已完成数量
	"time"        // 用于时间间隔与超时设置
)

// 定义命令行参数
var (
	// dataPath：存放域名列表文件的目录，默认为 "data"
	dataPath = flag.String("datapath", "data", "Directory containing domain lists")
	// outputDir：审计报告的输出目录，默认为 "domain-audit"
	outputDir = flag.String("outputdir", "domain-audit", "Directory for audit reports")
	// workers：并发检查域名的最大协程数，默认为 12
	workers = flag.Int("workers", 12, "Maximum concurrent domain checks")
	// interval：对同一 HTTP 主机发起请求的最小间隔，默认为 500 毫秒
	interval = flag.Duration("interval", 500*time.Millisecond, "Minimum interval between requests to each HTTP host")
	// timeout：整个审计（含重试）的最长持续时间，默认为 5 小时
	timeout = flag.Duration("timeout", 5*time.Hour, "Maximum audit duration, including retries")
)

// run 执行完整的审计流程：校验参数、加载域名清单、加载 git 历史并执行域名审计
func run(ctx context.Context) error {
	// 校验参数：并发数至少为 1，间隔与超时必须为正数
	if *workers < 1 || *interval <= 0 || *timeout <= 0 {
		// 参数非法时返回错误
		return fmt.Errorf("workers, interval and timeout must be positive")
	}
	// 基于传入的上下文创建一个带总超时的子上下文
	ctx, cancel := context.WithTimeout(ctx, *timeout)
	// 函数返回时释放上下文相关资源
	defer cancel()
	// 从数据目录中加载所有域名规则，构建注册域名清单
	data, err := loadInventory(*dataPath)
	// 加载失败时返回包装后的错误
	if err != nil {
		// 包装错误信息，说明是加载域名列表失败
		return fmt.Errorf("load domain lists: %w", err)
	}
	// 打印将要审计的注册域名数量和字面量规则数量
	fmt.Printf("Auditing %d registration domains from %d literal rules\n", len(data.Domains), data.LiteralRules)
	// 通过 git 历史为每个注册域名找出最早出现的时间；失败则返回错误
	if err := loadHistory(ctx, *dataPath, data.Domains); err != nil {
		// 包装错误信息，说明是加载域名历史失败
		return fmt.Errorf("load domain history: %w", err)
	}
	// 创建单次请求超时为 20 秒的 HTTP 客户端
	client := &http.Client{Timeout: 20 * time.Second}
	// 执行域名审计并返回其结果
	return auditDomains(ctx, data, client, *interval, *workers, *outputDir)
}

// auditDomains 使用多个工作协程并发检查所有注册域名，并将结果写入报告
func auditDomains(ctx context.Context, data *inventory, client *http.Client, interval time.Duration, workers int, outputDir string) error {
	// 获取按字母排序的域名列表，保证结果顺序稳定
	names := sortedDomains(data.Domains)
	// 预分配与域名数量相同长度的结果切片，每个下标对应一个域名
	results := make([]checkResult, len(names))
	// 创建检查器（会下载 IANA 的 RDAP 引导文件）
	checker, err := newChecker(ctx, client, interval)
	// 若检查器创建失败（例如无法获取 RDAP 引导数据）
	if err != nil {
		// 构造描述引导数据加载失败的错误
		bootstrapErr := fmt.Errorf("load RDAP bootstrap: %w", err)
		// 遍历所有域名
		for index, name := range names {
			// 将每个域名的结果标记为“未知”，并记录错误详情
			results[index] = checkResult{domainEntry: data.Domains[name], Status: statusUnknown, Detail: bootstrapErr.Error()}
		}
		// 仍然写出报告，并将引导错误与写报告错误合并返回
		return errors.Join(bootstrapErr, writeReports(outputDir, data, results))
	}
	// 创建无缓冲任务通道，传递待检查域名的下标
	jobs := make(chan int)
	// 用于等待所有工作协程退出的等待组
	var group sync.WaitGroup
	// 原子计数器，记录已完成检查的域名数
	var completed atomic.Int64
	// 启动 workers 个工作协程
	for range workers {
		// 通过 WaitGroup.Go 启动协程并自动计数
		group.Go(func() {
			// 不断从任务通道中取出域名下标，直到通道关闭
			for index := range jobs {
				// 检查对应域名，并把结果写入对应下标位置（各协程写入不同下标，无数据竞争）
				results[index] = checker.check(ctx, data.Domains[names[index]])
				// 完成数加一；每完成 1000 个或全部完成时打印进度
				if count := completed.Add(1); count%1000 == 0 || count == int64(len(names)) {
					// 输出当前进度
					fmt.Printf("Checked %d/%d registration domains\n", count, len(names))
				}
			}
		})
	}
	// 依次把每个域名的下标发送到任务通道
	for index := range names {
		// 发送下标（无缓冲通道会阻塞直到某个工作协程接收）
		jobs <- index
	}
	// 所有任务发送完毕后关闭通道，通知工作协程退出循环
	close(jobs)
	// 等待所有工作协程结束
	group.Wait()
	// 根据检查结果写出 JSON 与 Markdown 报告
	reportErr := writeReports(outputDir, data, results)
	// 如果上下文已被取消或超时，说明审计未完整完成
	if ctx.Err() != nil {
		// 返回审计未完成错误与写报告错误的合并结果
		return errors.Join(fmt.Errorf("audit incomplete: %w", ctx.Err()), reportErr)
	}
	// 正常完成时仅返回写报告产生的错误（可能为 nil）
	return reportErr
}

// main 是程序入口
func main() {
	// 解析命令行参数
	flag.Parse()
	// 创建一个在收到 Ctrl+C（中断信号）时自动取消的上下文
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	// 程序结束时停止信号监听
	defer stop()
	// 运行审计流程，若出错则处理
	if err := run(ctx); err != nil {
		// 将错误信息打印到标准错误输出
		fmt.Fprintf(os.Stderr, "[Error] %v\n", err)
		// 以非零状态码退出，表示执行失败
		os.Exit(1)
	}
}
