// datdump 是一个辅助工具：读取已生成的 geosite dat 文件（如 dlc.dat），
// 将其中的列表反向导出为易读的 YAML 文本，便于人工查看以及在 CI 中比对两次构建之间的差异。
package main

// 导入本程序依赖的标准库与第三方库
import (
	// bufio：带缓冲的写入器，减少写文件时的系统调用次数
	"bufio"
	// flag：解析命令行参数
	"flag"
	// fmt：格式化输出与构造错误信息
	"fmt"
	// os：读写文件、创建目录、退出进程
	"os"
	// path/filepath：跨平台的路径拼接与处理
	"path/filepath"
	// strings：字符串处理、大小写转换与高效拼接
	"strings"

	// dlc：本项目内部包，提供各种规则类型的字符串常量
	"github.com/v2fly/domain-list-community/internal/dlc"
	// router：v2ray-core 中 geosite 相关的 protobuf 结构定义（GeoSiteList、GeoSite、Domain 等），起别名为 router
	router "github.com/v2fly/v2ray-core/v5/app/router/routercommon"
	// proto：protobuf 序列化库，这里用于把 dat 文件的二进制内容反序列化为结构体
	"google.golang.org/protobuf/proto"
)

// 定义命令行参数；flag.String 返回的是 *string 指针，需在 flag.Parse() 之后解引用取值
var (
	// -inputdata：要读取的 geosite dat 文件路径，默认为当前目录下的 dlc.dat
	inputData = flag.String("inputdata", "dlc.dat", "Name of the geosite dat file")
	// -outputdir：导出文件的存放目录，默认为当前目录
	outputDir = flag.String("outputdir", "./", "Directory to place all generated files")
	// -exportlists：要导出的列表名，以 "," 分隔；为空或指定 _all_ 时，把全部列表导出到同一个文件
	exportLists = flag.String("exportlists", "", "Lists to be exported, separated by ',' (empty for _all_)")
)

// GeoSites 保存从 dat 文件中读取出的全部 GeoSite，以及按名称查找它们的索引
type GeoSites struct {
	// Sites：dat 文件中的全部 GeoSite（每个 GeoSite 对应一个域名列表），顺序与文件中一致
	Sites []*router.GeoSite
	// SiteIdx：列表名（大写）到其在 Sites 中下标的映射，便于按名称快速查找
	SiteIdx map[string]int
}

// loadGeosite 读取并反序列化 path 指定的 geosite dat 文件，构建并返回 GeoSites
func loadGeosite(path string) (*GeoSites, error) {
	// 一次性读取整个文件的内容
	data, err := os.ReadFile(path)
	// 读取失败
	if err != nil {
		// 包装并返回读取错误
		return nil, fmt.Errorf("failed to read geosite file: %w", err)
	}
	// 创建一个空的 GeoSiteList，用于接收反序列化结果
	vgeositeList := new(router.GeoSiteList)
	// 将二进制数据反序列化为 GeoSiteList，失败时进入分支
	if err := proto.Unmarshal(data, vgeositeList); err != nil {
		// 包装并返回反序列化错误
		return nil, fmt.Errorf("failed to unmarshal: %w", err)
	}
	// 用反序列化得到的全部 GeoSite 创建 GeoSites
	gs := &GeoSites{Sites: vgeositeList.Entry}
	// 按 GeoSite 的数量预分配索引映射的容量
	gs.SiteIdx = make(map[string]int, len(gs.Sites))
	// 遍历每个 GeoSite
	for i, site := range gs.Sites {
		// 以大写的列表名（CountryCode）为键，记录其在 Sites 中的下标
		gs.SiteIdx[strings.ToUpper(site.CountryCode)] = i
	}
	// 返回构建好的 GeoSites
	return gs, nil
}

// domain2Builder 将一条 protobuf 格式的域名规则还原为 "类型:值[:@属性1,@属性2]" 形式的文本，并写入 b
func domain2Builder(d *router.Domain, b *strings.Builder) error {
	// 根据 protobuf 中的域名类型，写入对应的规则类型前缀
	switch d.Type {
	// RootDomain（匹配域名及其子域名）对应 domain 类型
	case router.Domain_RootDomain:
		// 写入 "domain"
		b.WriteString(dlc.RuleTypeDomain)
	// Full（完整匹配）对应 full 类型
	case router.Domain_Full:
		// 写入 "full"
		b.WriteString(dlc.RuleTypeFullDomain)
	// Plain（子串匹配）对应 keyword 类型
	case router.Domain_Plain:
		// 写入 "keyword"
		b.WriteString(dlc.RuleTypeKeyword)
	// Regex（正则匹配）对应 regexp 类型
	case router.Domain_Regex:
		// 写入 "regexp"
		b.WriteString(dlc.RuleTypeRegexp)
	// 其他未知类型
	default:
		// 返回非法规则类型错误，%+v 会输出该类型的详细值
		return fmt.Errorf("invalid rule type: %+v", d.Type)
	}
	// 写入类型与值之间的分隔符 ":"
	b.WriteByte(':')
	// 写入规则值（域名、关键字或正则表达式）
	b.WriteString(d.Value)
	// 依次写入该规则的每个属性
	for i, attr := range d.Attribute {
		// 第一个属性前用 ":" 与规则值分隔
		if i == 0 {
			// 写入 ":"
			b.WriteByte(':')
		} else {
			// 之后的属性之间用 "," 分隔
			b.WriteByte(',')
		}
		// 写入属性前缀 "@"
		b.WriteByte('@')
		// 写入属性名
		b.WriteString(attr.Key)
	}
	// 转换成功
	return nil
}

// exportSite 将名为 name 的单个列表导出到 "输出目录/name.yml" 文件中
func exportSite(name string, gs *GeoSites) error {
	// 以大写名称查找该列表的下标
	idx, ok := gs.SiteIdx[strings.ToUpper(name)]
	// 列表不存在
	if !ok {
		// 返回列表不存在的错误
		return fmt.Errorf("list %q does not exist", name)
	}
	// 取出该列表中的全部域名规则
	vDomains := gs.Sites[idx].Domain
	// 列表中没有任何规则
	if len(vDomains) == 0 {
		// 返回列表为空的错误
		return fmt.Errorf("list %q is empty", name)
	}
	// 创建（或覆盖）输出文件，文件名使用用户输入的原始名称
	file, err := os.Create(filepath.Join(*outputDir, name+".yml"))
	// 创建失败
	if err != nil {
		// 直接返回创建文件时的错误
		return err
	}
	// 函数返回前关闭文件
	defer file.Close()
	// 基于文件创建带缓冲的写入器
	w := bufio.NewWriter(file)
	// 写入 YAML 顶层键（即列表名），%q 会给字符串加上双引号并转义特殊字符（如 "!"）
	fmt.Fprintf(w, "%q:\n", name)
	// 声明一个 strings.Builder，循环中复用它来拼接每条规则的文本
	var b strings.Builder
	// 预分配 64 字节的容量，减少拼接时的扩容
	b.Grow(64)
	// 遍历每条域名规则
	for _, vdomain := range vDomains {
		// 清空 Builder 中上一条规则的内容
		b.Reset()
		// 将规则转换为文本写入 Builder，失败时进入分支
		if err := domain2Builder(vdomain, &b); err != nil {
			// 返回转换错误
			return err
		}
		// 以 YAML 列表项的形式写入该规则（带双引号）
		fmt.Fprintf(w, "  - %q\n", b.String())
	}
	// 把缓冲区中剩余的数据刷入文件，并返回可能出现的写入错误
	return w.Flush()
}

// exportAll 将 dat 文件中的全部列表导出到 "输出目录/filename" 这一个 YAML 文件中，
// 每个列表包含名称（name）、规则数量（length）和规则内容（rules）三项
func exportAll(filename string, gs *GeoSites) error {
	// 创建（或覆盖）输出文件
	file, err := os.Create(filepath.Join(*outputDir, filename))
	// 创建失败
	if err != nil {
		// 直接返回创建文件时的错误
		return err
	}
	// 函数返回前关闭文件
	defer file.Close()
	// 基于文件创建带缓冲的写入器
	w := bufio.NewWriter(file)
	// 写入 YAML 顶层键 lists
	w.WriteString("lists:\n")
	// 声明一个 strings.Builder，循环中复用它来拼接每条规则的文本
	var b strings.Builder
	// 预分配 64 字节的容量，减少拼接时的扩容
	b.Grow(64)
	// 遍历每个 GeoSite（即每个列表）
	for _, site := range gs.Sites {
		// 写入列表名（转为小写并带双引号）
		fmt.Fprintf(w, "  - name: %q\n", strings.ToLower(site.CountryCode))
		// 写入该列表中的规则数量
		fmt.Fprintf(w, "    length: %d\n", len(site.Domain))
		// 写入 rules 键，其下为该列表的全部规则
		w.WriteString("    rules:\n")
		// 遍历该列表中的每条规则
		for _, vdomain := range site.Domain {
			// 清空 Builder 中上一条规则的内容
			b.Reset()
			// 将规则转换为文本写入 Builder，失败时进入分支
			if err := domain2Builder(vdomain, &b); err != nil {
				// 返回转换错误
				return err
			}
			// 以 YAML 列表项的形式写入该规则（带双引号）
			fmt.Fprintf(w, "      - %q\n", b.String())
		}
	}
	// 把缓冲区中剩余的数据刷入文件，并返回可能出现的写入错误
	return w.Flush()
}

// run 是程序的主流程：确保输出目录存在 → 加载 dat 文件 → 解析要导出的列表名 → 逐个导出
func run() error {
	// Make sure output directory exists
	// 确保输出目录存在（不存在时连同各级父目录一起创建，目录权限为 0755），失败时进入分支
	if err := os.MkdirAll(*outputDir, 0755); err != nil {
		// 包装并返回创建目录的错误
		return fmt.Errorf("failed to create output directory: %w", err)
	}

	// 打印正在加载的 dat 文件路径
	fmt.Printf("loading source data %q...\n", *inputData)
	// 加载并解析 dat 文件
	geoSites, err := loadGeosite(*inputData)
	// 加载失败
	if err != nil {
		// 包装并返回加载错误
		return fmt.Errorf("failed to loadGeosite: %w", err)
	}

	// 存放需要导出的列表名
	var exportListSlice []string
	// 按 "," 切分 -exportlists 参数（SplitSeq 返回迭代器，无需额外分配切片）
	for raw := range strings.SplitSeq(*exportLists, ",") {
		// 去除首尾空白，并忽略空名称
		if trimmed := strings.TrimSpace(raw); trimmed != "" {
			// 加入待导出的列表名
			exportListSlice = append(exportListSlice, trimmed)
		}
	}
	// 没有指定任何有效的列表名
	if len(exportListSlice) == 0 {
		// 默认导出全部列表
		exportListSlice = []string{"_all_"}
	}

	// 记录导出失败的数量
	failedCount := 0
	// 逐个处理待导出的列表名
	for _, eplistname := range exportListSlice {
		// 名称为 _all_（不区分大小写）时，导出全部列表
		if strings.EqualFold(eplistname, "_all_") {
			// 导出到 "输入文件名_plain.yml"（如 dlc.dat_plain.yml），失败时进入分支
			if err := exportAll(filepath.Base(*inputData)+"_plain.yml", geoSites); err != nil {
				// 打印导出错误
				fmt.Printf("[Error] failed to exportAll: %v\n", err)
				// 失败计数加一
				failedCount++
				// 继续处理下一个列表名
				continue
			}
		} else {
			// 否则只导出该单个列表，失败时进入分支
			if err := exportSite(eplistname, geoSites); err != nil {
				// 打印导出错误
				fmt.Printf("[Error] failed to exportSite: %v\n", err)
				// 失败计数加一
				failedCount++
				// 继续处理下一个列表名
				continue
			}
		}
		// 打印导出成功的提示
		fmt.Printf("list: %q has been exported successfully\n", eplistname)
	}
	// 存在导出失败的列表
	if failedCount > 0 {
		// 返回汇总错误，使程序以非零状态码退出
		return fmt.Errorf("%d list(s) failed to be exported", failedCount)
	}
	// 全部导出成功
	return nil
}

// main 是程序入口
func main() {
	// 解析命令行参数
	flag.Parse()
	// 执行主流程，出错时进入分支
	if err := run(); err != nil {
		// 打印致命错误信息
		fmt.Printf("[Fatal] critical error: %v\n", err)
		// 以状态码 1 退出程序
		os.Exit(1)
	}
}
