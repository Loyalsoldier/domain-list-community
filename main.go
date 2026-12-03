// 本程序是 domain-list-community 的主程序：读取 data 目录下的域名列表源文件，
// 解析规则、展开 include 包含与 & 亲属关系、去重并裁剪冗余子域名、排序后，
// 生成供 V2Ray（Project V）使用的 geosite 二进制文件（默认 dlc.dat），并可按需导出纯文本列表。
package main

// 导入本程序依赖的标准库与第三方库
import (
	// bufio：带缓冲的读写，用于按行扫描源文件以及高效写出文本文件
	"bufio"
	// encoding/json：解析自定义 dat 生成任务的 JSON 配置文件
	"encoding/json"
	// flag：解析命令行参数
	"flag"
	// fmt：格式化输出与构造错误信息
	"fmt"
	// os：文件与目录操作、退出进程
	"os"
	// path/filepath：跨平台的路径拼接与目录遍历
	"path/filepath"
	// regexp：校验 regexp 类型的规则是否为合法的正则表达式
	"regexp"
	// slices：切片的排序、去重、查找等泛型工具函数
	"slices"
	// strings：字符串切割、大小写转换、高效拼接等
	"strings"

	// dlc：本项目内部包，定义了各种规则类型的字符串常量
	"github.com/v2fly/domain-list-community/internal/dlc"
	// router：v2ray-core 中 geosite 相关的 protobuf 结构定义（GeoSiteList、GeoSite、Domain 等），起别名为 router
	router "github.com/v2fly/v2ray-core/v5/app/router/routercommon"
	// proto：protobuf 序列化库，用于把 GeoSiteList 编码为二进制数据
	"google.golang.org/protobuf/proto"
)

// 定义命令行参数；flag.String 返回的是 *string 指针，需在 flag.Parse() 之后解引用取值
var (
	// -datapath：域名列表源数据所在的目录，默认为当前目录下的 ./data
	dataPath = flag.String("datapath", "./data", "Path to your custom 'data' directory")
	// -outputname：生成的 dat 文件名，默认为 dlc.dat（仅在未指定 -datprofile 时生效）
	outputName = flag.String("outputname", "dlc.dat", "Name of the generated dat file")
	// -outputdir：所有生成文件的存放目录，默认为当前目录
	outputDir = flag.String("outputdir", "./", "Directory to place all generated files")
	// -datprofile：JSON 任务配置文件路径，用于一次生成多个自定义的 dat 文件；为空则只生成一个包含全部列表的 dat 文件
	datProfile = flag.String("datprofile", "", "Path of config file used to assemble custom dats")
	// -exportlists：需要展开并导出为纯文本（.txt）的列表名，以 "," 分隔
	exportLists = flag.String("exportlists", "", "Lists to be flattened and exported in plaintext format, separated by ',' comma")
)

// Entry 表示一条已解析的域名规则（domain / full / keyword / regexp 四种类型之一）
type Entry struct {
	// Type：规则类型，取值为 dlc.RuleTypeDomain、RuleTypeFullDomain、RuleTypeKeyword 或 RuleTypeRegexp
	Type string
	// Value：规则的值，例如域名 "example.com"、关键字 "google" 或某个正则表达式
	Value string
	// Attrs：规则附带的属性（不含 "@" 前缀），已排序并去重，例如 ["ads", "cn"]
	Attrs []string
	// Plain：规范化后的纯文本形式 "类型:值[:@属性1,@属性2]"，同时用作去重的唯一键和排序依据
	Plain string
}

// Inclusion 表示一条 include 规则：把另一个列表的规则（可按属性筛选）并入当前列表
type Inclusion struct {
	// Source：被包含的源列表名称（已转为大写）
	Source string
	// MustAttrs：必需属性（写法为 @attr），规则必须同时具备全部这些属性才会被包含
	MustAttrs []string
	// BanAttrs：排除属性（写法为 @-attr），规则只要具备其中任意一个就不会被包含
	BanAttrs []string
}

// ParsedList 表示一个列表的解析与展开结果。
// 一个列表对应 data 目录下的一个文件，也可能仅由其他文件中的 &亲属关系 隐式创建
type ParsedList struct {
	// Inclusions：该列表中的全部 include 规则
	Inclusions []*Inclusion
	// Entries：直接写在该列表文件中的规则，以及其他列表通过 &亲属关系 附加进来的规则
	Entries []*Entry // Entries parsed from the list itself
	// The fields below are filled in by resolveList
	// 以下字段由 resolveList 在展开阶段填充
	// Resolving：是否正在展开中，用于检测循环 include
	Resolving bool
	// Resolved：是否已经展开完成，用于缓存结果、避免重复计算
	Resolved bool
	// RoughEntries：直接规则与被包含规则的合集，以 Plain 为键初步去重，尚未裁剪冗余的子域名
	RoughEntries map[string]*Entry // Deduplicated direct and included entries
	// FinalEntries：裁剪掉冗余子域名并排序后的最终规则列表
	FinalEntries []*Entry // Sorted entries without redundant subdomains
}

// Processor 是数据处理器，负责保存并处理所有列表
type Processor struct {
	// parsedListByName：列表名（大写）到其解析结果的映射
	parsedListByName map[string]*ParsedList
}

// GeoSites 保存所有待写入 dat 文件的 GeoSite，以及按名称查找它们的索引
type GeoSites struct {
	// Sites：按名称排序后的全部 GeoSite，每个 GeoSite 对应一个非空的域名列表
	Sites []*router.GeoSite
	// SiteIdx：列表名（大写，即 CountryCode）到其在 Sites 中下标的映射，便于按名称快速查找
	SiteIdx map[string]int
}

// DatTask 描述一个 dat 文件生成任务，由 -datprofile 指定的 JSON 配置文件提供
type DatTask struct {
	// Name：要生成的 dat 文件名，对应 JSON 字段 "name"
	Name string `json:"name"`
	// Mode：生成模式，取值为 all、allowlist 或 denylist，对应 JSON 字段 "mode"
	Mode string `json:"mode"`
	// Lists：allowlist 模式下表示要包含的列表，denylist 模式下表示要排除的列表，对应 JSON 字段 "lists"
	Lists []string `json:"lists"`
}

// 常量定义
const (
	// ModeAll：全部模式，包含所有列表
	ModeAll string = "all"
	// ModeAllowlist：白名单模式，仅包含 Lists 中指定的列表
	ModeAllowlist string = "allowlist"
	// ModeDenylist：黑名单模式，包含除 Lists 中指定列表以外的所有列表
	ModeDenylist string = "denylist"

	// maxDomainLen：域名的最大总长度为 253 个字符
	maxDomainLen int = 253 // Maximum length of a domain name
	// maxLabelLen：域名中每一级标签（以 "." 分隔的各部分）的最大长度为 63 个字符
	maxLabelLen int = 63 // Maximum length of a label of a domain name
)

// makeProtoList 把一个列表的最终规则转换为 protobuf 格式的 GeoSite 结构
func makeProtoList(listName string, entries []*Entry) *router.GeoSite {
	// 创建 GeoSite
	site := &router.GeoSite{
		// CountryCode：GeoSite 的名称，在 V2Ray 配置中以 "geosite:名称" 的形式引用
		CountryCode: listName,
		// Domain：按规则数量预分配容量，避免追加时多次扩容
		Domain: make([]*router.Domain, 0, len(entries)),
	}
	// 遍历每条规则，逐一转换为 router.Domain
	for _, entry := range entries {
		// 创建 Domain 并设置规则值
		pdomain := &router.Domain{Value: entry.Value}
		// 遍历该规则的全部属性
		for _, attr := range entry.Attrs {
			// 将属性转换为 Domain_Attribute 并追加到 Domain 的属性列表中
			pdomain.Attribute = append(pdomain.Attribute, &router.Domain_Attribute{
				// Key：属性名
				Key: attr,
				// TypedValue：属性值，统一设置为布尔值 true
				TypedValue: &router.Domain_Attribute_BoolValue{BoolValue: true},
			})
		}

		// 根据规则类型设置对应的 protobuf 域名匹配类型
		switch entry.Type {
		// domain 类型：匹配该域名本身及其所有子域名
		case dlc.RuleTypeDomain:
			// 对应 protobuf 中的 RootDomain 类型
			pdomain.Type = router.Domain_RootDomain
		// regexp 类型：正则表达式匹配
		case dlc.RuleTypeRegexp:
			// 对应 protobuf 中的 Regex 类型
			pdomain.Type = router.Domain_Regex
		// keyword 类型：关键字（子串）匹配
		case dlc.RuleTypeKeyword:
			// 对应 protobuf 中的 Plain 类型
			pdomain.Type = router.Domain_Plain
		// full 类型：完整域名匹配
		case dlc.RuleTypeFullDomain:
			// 对应 protobuf 中的 Full 类型
			pdomain.Type = router.Domain_Full
		}
		// 将转换好的 Domain 追加到 GeoSite 中
		site.Domain = append(site.Domain, pdomain)
	}
	// 返回构造好的 GeoSite
	return site
}

// loadTasks 从 path 读取 JSON 格式的 dat 生成任务配置，并校验每个任务是否合法
func loadTasks(path string) ([]DatTask, error) {
	// 打开配置文件
	f, err := os.Open(path)
	// 打开失败
	if err != nil {
		// 直接返回打开文件时的错误
		return nil, err
	}
	// 函数返回前关闭文件
	defer f.Close()

	// 声明用于接收解析结果的任务切片
	var tasks []DatTask
	// 基于文件创建 JSON 解码器
	dec := json.NewDecoder(f)
	// 将 JSON 数组解码到 tasks 中，失败时进入分支
	if err := dec.Decode(&tasks); err != nil {
		// 包装并返回解码错误
		return nil, fmt.Errorf("failed to decode json: %w", err)
	}
	// 逐个校验任务
	for i, t := range tasks {
		// 任务名（即输出的文件名）不能为空
		if t.Name == "" {
			// 返回缺少任务名的错误
			return nil, fmt.Errorf("task[%d]: name is required", i)
		}
		// 校验模式是否为合法值
		switch t.Mode {
		// 三种合法模式：校验通过，无需处理
		case ModeAll, ModeAllowlist, ModeDenylist:
		// 其他任何值（包括空字符串）均为非法模式
		default:
			// 返回非法模式的错误
			return nil, fmt.Errorf("task[%d] %q: invalid mode %q", i, t.Name, t.Mode)
		}
	}
	// 所有任务均校验通过，返回任务列表
	return tasks, nil
}

// assembleDat 根据任务配置，从全部 GeoSite 中挑选出需要的部分，序列化后写入 dat 文件
func (gs *GeoSites) assembleDat(task DatTask) error {
	// 输出文件名：只取任务名的最后一级路径（防止写到输出目录之外），并转为小写
	datFileName := strings.ToLower(filepath.Base(task.Name))
	// 创建一个空的 GeoSiteList，用于存放本任务要输出的 GeoSite
	geoSiteList := new(router.GeoSiteList)

	// 根据任务模式挑选要输出的 GeoSite
	switch task.Mode {
	// all 模式：输出全部 GeoSite
	case ModeAll:
		// 直接使用全部 GeoSite（已按名称排序）
		geoSiteList.Entry = gs.Sites
	// allowlist 模式：只输出 Lists 中指定的 GeoSite
	case ModeAllowlist:
		// 存放被允许的列表在 gs.Sites 中的下标
		allowedIdxes := make([]int, 0, len(task.Lists))
		// 遍历任务中指定的每个列表名
		for _, list := range task.Lists {
			// 将列表名转为大写后查找其下标，找到时进入分支
			if idx, ok := gs.SiteIdx[strings.ToUpper(list)]; ok {
				// 记录该列表的下标
				allowedIdxes = append(allowedIdxes, idx)
			} else {
				// 白名单中指定了不存在（或因为空而被跳过）的列表，视为错误
				return fmt.Errorf("list %q not found for allowlist task", list)
			}
		}
		// 对下标排序，使输出顺序与 gs.Sites 的顺序（即按名称排序）保持一致
		slices.Sort(allowedIdxes)
		// 去除相邻的重复下标，避免同一列表被重复写入
		allowedIdxes = slices.Compact(allowedIdxes) // Avoid duplicated lists
		// 去重后的列表数量
		allowedlen := len(allowedIdxes)
		// 白名单至少需要包含一个有效列表
		if allowedlen == 0 {
			// 白名单为空时返回错误
			return fmt.Errorf("allowlist needs at least one valid list")
		}
		// 按列表数量创建结果切片
		geoSiteList.Entry = make([]*router.GeoSite, allowedlen)
		// 按下标依次取出对应的 GeoSite 填入结果
		for i, idx := range allowedIdxes {
			// 第 i 个输出项为 gs.Sites 中下标为 idx 的 GeoSite
			geoSiteList.Entry[i] = gs.Sites[idx]
		}
	// denylist 模式：输出除 Lists 中指定列表以外的全部 GeoSite
	case ModeDenylist:
		// 用 map 记录需要排除的下标（作为集合使用，天然去重）
		deniedMap := make(map[int]bool, len(task.Lists))
		// 遍历任务中指定的每个列表名
		for _, list := range task.Lists {
			// 将列表名转为大写后查找其下标，找到时进入分支
			if idx, ok := gs.SiteIdx[strings.ToUpper(list)]; ok {
				// 将该下标标记为排除
				deniedMap[idx] = true
			} else {
				// 黑名单中的列表不存在时只打印警告，不中断任务
				fmt.Printf("[Warn] list %q not found in denylist task %q\n", list, task.Name)
			}
		}
		// 实际需要排除的列表数量
		deniedlen := len(deniedMap)
		// 没有任何需要排除的列表
		if deniedlen == 0 {
			// 打印警告：没有可排除的列表
			fmt.Printf("[Warn] nothing to deny in task %q\n", task.Name)
			// 此时等同于 all 模式，输出全部 GeoSite
			geoSiteList.Entry = gs.Sites
		} else {
			// 预分配容量：GeoSite 总数减去被排除的数量
			geoSiteList.Entry = make([]*router.GeoSite, 0, len(gs.Sites)-deniedlen)
			// 按原有顺序遍历全部 GeoSite
			for i, site := range gs.Sites {
				// 只保留未被标记为排除的 GeoSite
				if !deniedMap[i] {
					// 追加到结果中
					geoSiteList.Entry = append(geoSiteList.Entry, site)
				}
			}
		}
	}

	// 将 GeoSiteList 序列化为 protobuf 二进制数据
	protoBytes, err := proto.Marshal(geoSiteList)
	// 序列化失败
	if err != nil {
		// 包装并返回序列化错误
		return fmt.Errorf("failed to marshal: %w", err)
	}
	// 将二进制数据写入 "输出目录/文件名"，文件权限为 0644（所有者可读写，其他人只读），失败时进入分支
	if err := os.WriteFile(filepath.Join(*outputDir, datFileName), protoBytes, 0644); err != nil {
		// 包装并返回写文件错误
		return fmt.Errorf("failed to write file %q: %w", datFileName, err)
	}
	// 打印生成成功的提示
	fmt.Printf("dat %q has been generated successfully\n", datFileName)
	// 任务成功完成
	return nil
}

// writePlainList 将列表的最终规则以纯文本形式（每行一条 Plain 格式的规则）写入 "输出目录/小写列表名.txt"
func writePlainList(listname string, entries []*Entry) error {
	// 在输出目录中创建（或覆盖）以小写列表名命名的 .txt 文件
	file, err := os.Create(filepath.Join(*outputDir, strings.ToLower(listname)+".txt"))
	// 创建失败
	if err != nil {
		// 直接返回创建文件时的错误
		return err
	}
	// 函数返回前关闭文件
	defer file.Close()
	// 使用带缓冲的写入器，减少系统调用次数
	w := bufio.NewWriter(file)
	// 遍历全部规则
	for _, entry := range entries {
		// 每条规则的 Plain 形式单独写成一行
		fmt.Fprintln(w, entry.Plain)
	}
	// 把缓冲区中剩余的数据刷入文件，并返回可能出现的写入错误
	return w.Flush()
}

// parseEntry 解析一条域名规则。typ 为规则类型，rule 为去掉 "类型:" 前缀后的
// "值 [@属性...] [&亲属列表...]" 形式的字符串。
// 返回解析得到的规则、该规则的亲属列表名（&xxx，已转为大写），以及可能出现的错误
func parseEntry(typ, rule string) (*Entry, []string, error) {
	// 创建规则对象并设置其类型
	entry := &Entry{Type: typ}
	// 按空白字符切分规则：第一部分为规则值，其余部分为属性或亲属关系
	parts := strings.Fields(rule)
	// 切分结果为空，说明规则内容为空
	if len(parts) == 0 {
		// 返回空规则错误
		return entry, nil, fmt.Errorf("empty domain rule")
	}
	// Parse value
	// 解析规则值，不同类型采用不同的校验方式
	switch entry.Type {
	// regexp 类型
	case dlc.RuleTypeRegexp:
		// 尝试编译正则表达式，以校验其语法是否合法（Go 标准库的 RE2 语法），不合法时进入分支
		if _, err := regexp.Compile(parts[0]); err != nil {
			// 返回非法正则表达式的错误
			return entry, nil, fmt.Errorf("invalid regexp %q: %w", parts[0], err)
		}
		// 正则表达式区分大小写，因此原样保存
		entry.Value = parts[0]
	// domain 与 full 类型
	case dlc.RuleTypeDomain, dlc.RuleTypeFullDomain:
		// 域名不区分大小写，统一转为小写
		entry.Value = strings.ToLower(parts[0])
		// 校验是否为合法的域名
		if !validateDomainName(entry.Value) {
			// 返回非法域名的错误
			return entry, nil, fmt.Errorf("invalid domain: %q", entry.Value)
		}
	// keyword 类型
	case dlc.RuleTypeKeyword:
		// 关键字同样统一转为小写
		entry.Value = strings.ToLower(parts[0])
		// 关键字只是域名的一部分，因此只校验字符是否合法，不校验域名结构
		if !validateDomainChars(entry.Value) {
			// 返回非法关键字的错误
			return entry, nil, fmt.Errorf("invalid keyword: %q", entry.Value)
		}
	// 其他未知类型
	default:
		// 返回未知规则类型的错误
		return entry, nil, fmt.Errorf("unknown rule type: %q", entry.Type)
	}
	// 预估 Plain 字符串的长度：类型 + ":" + 值（之后再累加属性部分），用于预分配内存
	plen := len(entry.Type) + len(entry.Value) + 1

	// Parse attributes and affiliations
	// 解析属性（@xxx）与亲属关系（&xxx）
	// 存放亲属列表名
	var affs []string
	// 遍历规则值之后的每个字段
	for _, part := range parts[1:] {
		// 根据首字符判断字段类型（strings.Fields 保证 part 非空，可以安全地取 part[0]）
		switch part[0] {
		// 以 "@" 开头的是属性
		case '@':
			// 去掉 "@" 前缀并转为小写
			attr := strings.ToLower(part[1:])
			// 校验属性名的字符是否合法（同时排除空属性名）
			if !validateAttrChars(attr) {
				// 返回非法属性的错误
				return entry, affs, fmt.Errorf("invalid attribute: %q", attr)
			}
			// 记录该属性
			entry.Attrs = append(entry.Attrs, attr)
			// 每个属性在 Plain 中占用 "分隔符(: 或 ,)" + "@" + 属性名 的长度
			plen += 2 + len(attr)
		// 以 "&" 开头的是亲属关系：该规则还会被额外添加到目标列表中
		case '&':
			// 去掉 "&" 前缀并转为大写（列表名在内部统一使用大写）
			aff := strings.ToUpper(part[1:])
			// 校验目标列表名是否合法
			if !validateSiteName(aff) {
				// 返回非法亲属关系的错误
				return entry, affs, fmt.Errorf("invalid affiliation: %q", aff)
			}
			// 记录该亲属列表名
			affs = append(affs, aff)
		// 以其他字符开头的字段均为非法
		default:
			// 返回未知字段的错误
			return entry, affs, fmt.Errorf("unknown field: %q", part)
		}
	}

	// 对属性排序，确保相同的属性集合总能得到相同的 Plain 字符串
	slices.Sort(entry.Attrs) // Sort attributes
	// 去除重复的属性（排序后重复项必然相邻）
	entry.Attrs = slices.Compact(entry.Attrs) // Remove duplicated attributes
	// Formatted plain entry: type:domain.tld:@attr1,@attr2
	// 构造规范化的纯文本形式：类型:值:@属性1,@属性2
	// 使用 strings.Builder 高效地拼接字符串
	var plain strings.Builder
	// 预先分配足够的容量，避免拼接过程中多次扩容
	plain.Grow(plen)
	// 写入规则类型
	plain.WriteString(entry.Type)
	// 写入类型与值之间的分隔符 ":"
	plain.WriteByte(':')
	// 写入规则值
	plain.WriteString(entry.Value)
	// 依次写入每个属性
	for i, attr := range entry.Attrs {
		// 第一个属性前用 ":" 与规则值分隔
		if i == 0 {
			// 写入 ":"
			plain.WriteByte(':')
		} else {
			// 之后的属性之间用 "," 分隔
			plain.WriteByte(',')
		}
		// 写入属性前缀 "@"
		plain.WriteByte('@')
		// 写入属性名
		plain.WriteString(attr)
	}
	// 保存构造好的 Plain 字符串
	entry.Plain = plain.String()
	// 返回规则及其亲属列表名
	return entry, affs, nil
}

// parseInclusion 解析一条 include 规则。rule 为去掉 "include:" 前缀后的
// "列表名 [@属性...] [@-属性...]" 形式的字符串
func parseInclusion(rule string) (*Inclusion, error) {
	// 按空白字符切分
	parts := strings.Fields(rule)
	// 切分结果为空，说明 include 内容为空
	if len(parts) == 0 {
		// 返回空 include 的错误
		return nil, fmt.Errorf("empty inclusion")
	}
	// 第一部分为被包含的列表名，统一转为大写
	inc := &Inclusion{Source: strings.ToUpper(parts[0])}
	// 校验列表名是否合法
	if !validateSiteName(inc.Source) {
		// 返回非法列表名的错误
		return inc, fmt.Errorf("invalid included list name: %q", inc.Source)
	}

	// Parse attributes
	// 解析用于筛选的属性
	// 遍历列表名之后的每个字段
	for _, part := range parts[1:] {
		// 根据首字符判断字段类型
		switch part[0] {
		// 以 "@" 开头的是属性筛选条件
		case '@':
			// 去掉 "@" 前缀并转为小写
			attr := strings.ToLower(part[1:])
			// 若以 "-" 开头（即 @-attr），表示排除具有该属性的规则；battr 为去掉 "-" 后的属性名
			if battr, ok := strings.CutPrefix(attr, "-"); ok {
				// 校验被排除的属性名是否合法
				if !validateAttrChars(battr) {
					// 返回非法排除属性的错误
					return inc, fmt.Errorf("invalid ban attribute: %q", battr)
				}
				// 加入排除属性列表
				inc.BanAttrs = append(inc.BanAttrs, battr)
			} else {
				// 否则（即 @attr）表示只包含具有该属性的规则；校验属性名是否合法
				if !validateAttrChars(attr) {
					// 返回非法必需属性的错误
					return inc, fmt.Errorf("invalid must attribute: %q", attr)
				}
				// 加入必需属性列表
				inc.MustAttrs = append(inc.MustAttrs, attr)
			}
		// include 规则中不允许使用亲属关系
		case '&':
			// 返回不允许使用亲属关系的错误
			return inc, fmt.Errorf("affiliation is not allowed for inclusion")
		// 以其他字符开头的字段均为非法
		default:
			// 返回未知字段的错误
			return inc, fmt.Errorf("unknown field: %q", part)
		}
	}
	// 返回解析结果
	return inc, nil
}

// validateDomainChars 校验字符串是否非空，且只包含域名允许的字符：小写字母、数字、"." 和 "-"
func validateDomainChars(domain string) bool {
	// 空字符串不合法
	if domain == "" {
		// 返回不合法
		return false
	}
	// 遍历字符串，i 为每个字符起始字节的下标
	for i := range domain {
		// 取出该下标处的字节（非 ASCII 字符的首字节必定 >= 0x80，不会落在下面的合法范围内）
		c := domain[i]
		// 小写字母、数字、"." 或 "-" 均为合法字符
		if (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '.' || c == '-' {
			// 合法则继续检查下一个字符
			continue
		}
		// 遇到任何其他字符即判定为不合法
		return false
	}
	// 所有字符均合法
	return true
}

// validateDomainName reports whether the domain is a valid domain name, so that
// typos like "example..com" or "-example.com" would not be silently built into
// rules which can never match any domain.
//
// validateDomainName 校验字符串是否为合法的域名，以免类似 "example..com" 或
// "-example.com" 这样的笔误被悄无声息地构建成永远无法匹配任何域名的规则。
func validateDomainName(domain string) bool {
	// 字符必须全部合法，且总长度不能超过 253
	if !validateDomainChars(domain) || len(domain) > maxDomainLen {
		// 不满足条件则不合法
		return false
	}
	// 按 "." 切分出各级标签并逐个检查（SplitSeq 返回迭代器，无需额外分配切片）
	for label := range strings.SplitSeq(domain, ".") {
		// 标签不能为空（即不能有连续的点、开头或结尾的点），长度不能超过 63，且不能以 "-" 开头或结尾
		if label == "" || len(label) > maxLabelLen || label[0] == '-' || label[len(label)-1] == '-' {
			// 任意一级标签不合法，则整个域名不合法
			return false
		}
	}
	// 所有检查均通过
	return true
}

// validateAttrChars 校验属性名是否非空，且只包含小写字母、数字和 "!"
func validateAttrChars(attr string) bool {
	// 空字符串不合法
	if attr == "" {
		// 返回不合法
		return false
	}
	// 遍历字符串，i 为每个字符起始字节的下标
	for i := range attr {
		// 取出该下标处的字节
		c := attr[i]
		// 小写字母、数字或 "!" 均为合法字符
		if (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '!' {
			// 合法则继续检查下一个字符
			continue
		}
		// 遇到任何其他字符即判定为不合法
		return false
	}
	// 所有字符均合法
	return true
}

// validateSiteName 校验列表名是否非空，且只包含大写字母、数字、"!" 和 "-"
// （列表名在内部统一以大写形式处理，例如 "GEOLOCATION-!CN"）
func validateSiteName(name string) bool {
	// 空字符串不合法
	if name == "" {
		// 返回不合法
		return false
	}
	// 遍历字符串，i 为每个字符起始字节的下标
	for i := range name {
		// 取出该下标处的字节
		c := name[i]
		// 大写字母、数字、"!" 或 "-" 均为合法字符
		if (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '!' || c == '-' {
			// 合法则继续检查下一个字符
			continue
		}
		// 遇到任何其他字符即判定为不合法
		return false
	}
	// 所有字符均合法
	return true
}

// getOrCreateParsedList 按名称获取已存在的列表；若不存在，则新建一个空列表并登记后返回
func (p *Processor) getOrCreateParsedList(name string) *ParsedList {
	// 在映射中查找该名称对应的列表
	pl, exist := p.parsedListByName[name]
	// 列表尚不存在
	if !exist {
		// 新建一个空的 ParsedList
		pl = new(ParsedList)
		// 将其登记到映射中
		p.parsedListByName[name] = pl
	}
	// 返回已存在或新建的列表
	return pl
}

// loadData 读取并解析 path 指定的源文件，将其中的规则存入名为 listName 的列表，
// 同时把带有亲属关系（&xxx）的规则额外添加到对应的目标列表中
func (p *Processor) loadData(listName string, path string) error {
	// 打开源文件
	file, err := os.Open(path)
	// 打开失败
	if err != nil {
		// 直接返回打开文件时的错误
		return err
	}
	// 函数返回前关闭文件
	defer file.Close()

	// 获取（或创建）当前文件对应的列表
	pl := p.getOrCreateParsedList(listName)
	// 创建按行读取的扫描器
	scanner := bufio.NewScanner(file)
	// 当前行号，用于出错时定位
	lineIdx := 0
	// 逐行读取，直到文件末尾或出错
	for scanner.Scan() {
		// 行号加一（从 1 开始计数）
		lineIdx++
		// 以第一个 "#" 为界截取，丢弃其后的注释内容
		line, _, _ := strings.Cut(scanner.Text(), "#") // Remove comments
		// 去掉首尾的空白字符
		line = strings.TrimSpace(line)
		// 跳过空行（包括只有注释的行）
		if line == "" {
			// 继续处理下一行
			continue
		}
		// 以第一个 ":" 为界，拆分出规则类型和规则内容；isTypeSpecified 表示是否找到了 ":"
		typ, rule, isTypeSpecified := strings.Cut(line, ":")
		// 没有 ":"，说明省略了类型前缀
		if !isTypeSpecified { // Default RuleType
			// 默认视为 domain 类型，整行都是规则内容
			typ, rule = dlc.RuleTypeDomain, typ
		} else {
			// 显式指定了类型，统一转为小写
			typ = strings.ToLower(typ)
		}
		// 是 include 规则
		if typ == dlc.RuleTypeInclude {
			// 解析 include 规则
			inc, err := parseInclusion(rule)
			// 解析失败
			if err != nil {
				// 返回带有文件路径和行号的错误信息
				return fmt.Errorf("error in %q at line %d: %w", path, lineIdx, err)
			}
			// 记录到当前列表的 include 规则中
			pl.Inclusions = append(pl.Inclusions, inc)
		} else {
			// 其他类型均作为域名规则解析
			entry, affs, err := parseEntry(typ, rule)
			// 解析失败
			if err != nil {
				// 返回带有文件路径和行号的错误信息
				return fmt.Errorf("error in %q at line %d: %w", path, lineIdx, err)
			}
			// 遍历该规则的所有亲属列表
			for _, aff := range affs {
				// 获取（或创建）亲属列表，该列表可以没有对应的源文件
				apl := p.getOrCreateParsedList(aff)
				// 将规则同时添加到亲属列表中
				apl.Entries = append(apl.Entries, entry)
			}
			// 将规则添加到当前列表中
			pl.Entries = append(pl.Entries, entry)
		}
	}
	// 返回扫描过程中可能出现的读取错误（正常读到文件末尾时为 nil）
	return scanner.Err()
}

// isMatchAttrFilters 判断规则是否满足 include 的属性筛选条件：
// 必须拥有全部必需属性（MustAttrs），且不能拥有任何一个排除属性（BanAttrs）
func isMatchAttrFilters(entry *Entry, incFilter *Inclusion) bool {
	// 规则没有任何属性
	if len(entry.Attrs) == 0 {
		// 此时只要没有必需属性即视为匹配（没有属性自然不会命中排除属性）
		return len(incFilter.MustAttrs) == 0
	}
	// 检查每一个必需属性
	for _, m := range incFilter.MustAttrs {
		// 规则缺少任意一个必需属性
		if !slices.Contains(entry.Attrs, m) {
			// 不匹配
			return false
		}
	}
	// 检查每一个排除属性
	for _, b := range incFilter.BanAttrs {
		// 规则含有任意一个排除属性
		if slices.Contains(entry.Attrs, b) {
			// 不匹配
			return false
		}
	}
	// 通过全部筛选条件
	return true
}

// polishList trims redundant full/domain type subdomains and returns sorted lists
// A domain with attr(s) trims subdomains with same attr(s) and subdomains without attr
// A subdomain with attr(s) can only be trimmed by parent domain with same attr(s)
//
// polishList 裁剪掉冗余的 full / domain 类型子域名规则，并返回排序后的列表：
//   - 一条 domain 规则会裁剪掉属性与其完全相同的子域名规则，以及所有不带属性的子域名规则；
//   - 带属性的子域名规则只能被属性完全相同的父域名规则裁剪。
//
// 例如存在 "domain:example.com @cn" 时，"domain:sub.example.com" 与 "full:www.example.com @cn"
// 都是冗余的，而 "domain:ads.example.com @ads" 会被保留。
func polishList(roughMap map[string]*Entry) []*Entry {
	// 最终结果列表，按最大可能的数量预分配容量
	finalList := make([]*Entry, 0, len(roughMap))
	// 待检查是否冗余的 domain / full 规则队列
	queuingList := make([]*Entry, 0, len(roughMap))
	// 父域名集合：键为 "域名"，或带属性时的 "域名:@属性1,@属性2"
	parentsMap := make(map[string]bool)
	// 第一轮遍历：对规则分类，并建立父域名集合
	for _, entry := range roughMap {
		// 根据规则类型分别处理
		switch entry.Type { // Bypass regexp and keyword
		// regexp 和 keyword 规则无法判断包含关系，直接放入最终结果
		case dlc.RuleTypeRegexp, dlc.RuleTypeKeyword:
			// 加入最终结果
			finalList = append(finalList, entry)
		// domain 规则：既可能作为其他规则的父域名，自身也可能是冗余的子域名
		case dlc.RuleTypeDomain:
			// 以纯域名为键登记为父域名（用于裁剪不带属性的子域名规则）
			parentsMap[entry.Value] = true
			// 该规则带有属性
			if len(entry.Attrs) != 0 {
				// `sub.example.org:@attr1,@attr2`
				// Ensure no dot exists except the domain (entry.Value) part
				// 从 Plain（"domain:域名:@属性..."）中去掉 "domain:" 前缀，得到 "域名:@属性1,@属性2"；
				// 属性名中不会出现 "."，因此其中的点只存在于域名部分
				_, domainAndAttrs, _ := strings.Cut(entry.Plain, ":")
				// 以 "域名:@属性..." 为键登记，用于裁剪属性完全相同的子域名规则
				parentsMap[domainAndAttrs] = true
			}
			// 放入待检查队列
			queuingList = append(queuingList, entry)
		// full 规则：只可能是被裁剪的一方，不会作为父域名
		case dlc.RuleTypeFullDomain:
			// 放入待检查队列
			queuingList = append(queuingList, entry)
		}
	}

	// 第二轮遍历：检查队列中的每条规则是否已被某条父域名规则覆盖
	for _, qentry := range queuingList {
		// 是否为冗余规则
		isRedundant := false
		// 用于逐级向上查找的父域名（可能带属性）
		var pd string // To be parent domain (with attrs)
		// 规则不带属性
		if len(qentry.Attrs) == 0 {
			// 从纯域名开始查找，因此任何同域名的父域名规则（无论是否带属性）都能将其裁剪
			pd = qentry.Value
		} else {
			// 带属性时从 "域名:@属性..." 开始查找，这样只会匹配到属性完全相同的父域名规则
			_, pd, _ = strings.Cut(qentry.Plain, ":")
		}
		// 是 full 规则
		if qentry.Type == dlc.RuleTypeFullDomain {
			// 在前面补一个 "."，使第一次去掉最左侧标签后得到的正是其自身域名，
			// 从而让同名的 domain 规则也能覆盖它
			pd = "." + pd // So that `domain:example.org` overrides `full:example.org`
		}
		// 逐级去掉最左侧的标签，向上查找父域名
		for {
			// 是否还存在上一级域名
			var hasParent bool
			// 以第一个 "." 为界，去掉最左侧的一级标签，得到上一级域名
			_, pd, hasParent = strings.Cut(pd, ".") // Go for next parent
			// 已经没有 "." 可以切分，说明已到达顶级，停止查找
			if !hasParent {
				// 跳出循环
				break
			}
			// 上一级域名已被登记为父域名
			if parentsMap[pd] {
				// 标记为冗余规则
				isRedundant = true
				// 无需继续向上查找
				break
			}
		}
		// 只保留非冗余的规则
		if !isRedundant {
			// 加入最终结果
			finalList = append(finalList, qentry)
		}
	}
	// Sort final entries
	// 按 Plain 字符串的字典序排序，保证输出结果稳定、可复现
	slices.SortFunc(finalList, func(a, b *Entry) int {
		// 比较两条规则的 Plain 字符串
		return strings.Compare(a.Plain, b.Plain)
	})
	// 返回最终结果
	return finalList
}

// resolveList resolves the inclusions of the named list and returns it.
//
// resolveList 递归展开指定列表中的所有 include 规则，计算出其最终规则并返回该列表。
// 结果会被缓存，同一列表只展开一次；若检测到循环 include 则返回错误。
func (p *Processor) resolveList(plname string) (*ParsedList, error) {
	// 按名称查找列表
	pl, ok := p.parsedListByName[plname]
	// 列表不存在（例如 include 了一个不存在的列表）
	if !ok {
		// 返回列表不存在的错误
		return nil, fmt.Errorf("list %q not found", plname)
	}
	// 已经展开过
	if pl.Resolved {
		// 直接返回缓存的结果
		return pl, nil
	}
	// 该列表仍在展开过程中却被再次访问，说明存在循环 include
	if pl.Resolving {
		// 返回循环 include 的错误
		return nil, fmt.Errorf("circular inclusion in: %q", plname)
	}
	// 标记为正在展开
	pl.Resolving = true
	// 函数返回时（无论成功或失败）清除"正在展开"标记
	defer func() { pl.Resolving = false }()

	// 以 Plain 为键的映射，用于对规则进行初步去重
	roughEntries := make(map[string]*Entry) // Avoid basic duplicates
	// 先加入当前列表的直接规则
	for _, dentry := range pl.Entries { // Add direct entries
		// 以 Plain 为键存入，相同的规则只保留一份
		roughEntries[dentry.Plain] = dentry
	}
	// 再处理每一条 include 规则
	for _, inc := range pl.Inclusions { // Add included entries
		// 递归展开被包含的列表
		ipl, err := p.resolveList(inc.Source)
		// 展开失败
		if err != nil {
			// 包装错误后返回，逐层形成完整的 include 链路信息
			return nil, fmt.Errorf("failed to resolve inclusion %q: %w", inc.Source, err)
		}
		// 没有任何属性筛选条件，即完整包含
		isFullInc := len(inc.MustAttrs) == 0 && len(inc.BanAttrs) == 0
		// Filter the unpolished entries of the source list, otherwise selective
		// inclusion would lose rules that have been pruned in the source list as
		// redundant subdomains of a parent rule which is filtered out here.
		// 这里筛选的是源列表裁剪前的规则（RoughEntries），而不是裁剪后的 FinalEntries。
		// 否则在选择性包含时，源列表中某些子域名规则因父域名规则存在而被裁剪掉，
		// 而该父域名规则在这里又恰好被筛选条件过滤掉，就会导致这些子域名规则丢失
		// 遍历被包含列表中初步去重后的全部规则
		for _, ientry := range ipl.RoughEntries {
			// 完整包含，或者满足属性筛选条件
			if isFullInc || isMatchAttrFilters(ientry, inc) {
				// 加入当前列表（以 Plain 为键去重）
				roughEntries[ientry.Plain] = ientry
			}
		}
	}
	// 保存初步去重后的规则，供其他包含本列表的列表使用
	pl.RoughEntries = roughEntries
	// 列表中没有任何规则
	if len(roughEntries) == 0 {
		// 打印警告：该空列表将被忽略，不会写入 dat 文件
		fmt.Printf("[Warn] ignore empty list %q\n", plname)
	} else {
		// 裁剪冗余的子域名规则并排序，得到最终规则
		pl.FinalEntries = polishList(roughEntries)
	}
	// 标记为已展开
	pl.Resolved = true
	// 返回展开完成的列表
	return pl, nil
}

// run 是程序的主流程：加载数据 → 展开列表 → 导出纯文本列表 → 生成 GeoSite → 按任务生成 dat 文件
func run() error {
	// 打印所使用的数据目录
	fmt.Printf("using domain lists data in %q\n", *dataPath)

	// Parse all lists in the data directory
	// 解析数据目录中的所有列表
	// 创建数据处理器，并初始化列表映射
	processor := &Processor{parsedListByName: make(map[string]*ParsedList)}
	// 递归遍历数据目录，对其中的每个目录项调用回调函数
	err := filepath.WalkDir(*dataPath, func(path string, d os.DirEntry, err error) error {
		// 访问该路径时出错
		if err != nil {
			// 返回错误，终止遍历
			return err
		}
		// 当前目录项是目录
		if d.IsDir() {
			// 返回 nil 表示不处理目录本身，但会继续遍历其中的文件
			return nil
		}
		// 以大写的文件名作为列表名
		listName := strings.ToUpper(filepath.Base(path))
		// 校验列表名是否合法
		if !validateSiteName(listName) {
			// 列表名不合法则返回错误，终止遍历
			return fmt.Errorf("invalid list name: %q", listName)
		}
		// 加载并解析该文件，出错时会终止遍历
		return processor.loadData(listName, path)
	})
	// 遍历或解析过程中出错
	if err != nil {
		// 包装并返回错误
		return fmt.Errorf("failed to loadData: %w", err)
	}
	// Resolve the inclusions of all lists
	// 展开所有列表的 include 规则
	// 遍历所有列表（包括仅通过亲属关系创建、没有源文件的列表）
	for plname := range processor.parsedListByName {
		// 展开该列表，出错时进入分支
		if _, err := processor.resolveList(plname); err != nil {
			// 包装并返回错误
			return fmt.Errorf("failed to resolveList %q: %w", plname, err)
		}
	}

	// Make sure output directory exists
	// 确保输出目录存在（不存在时连同各级父目录一起创建，目录权限为 0755），失败时进入分支
	if err := os.MkdirAll(*outputDir, 0755); err != nil {
		// 包装并返回创建目录的错误
		return fmt.Errorf("failed to create output directory: %w", err)
	}
	// Export plaintext lists
	// 导出纯文本列表
	// 记录生成失败的输出文件数量
	failedCount := 0
	// 按 "," 切分 -exportlists 参数，逐个处理需要导出的列表
	for rawEpList := range strings.SplitSeq(*exportLists, ",") {
		// 去除首尾空白，并忽略空名称
		if epList := strings.TrimSpace(rawEpList); epList != "" {
			// 以大写名称查找列表
			pl, exist := processor.parsedListByName[strings.ToUpper(epList)]
			// 列表不存在或为空
			if !exist || len(pl.FinalEntries) == 0 {
				// 打印警告
				fmt.Printf("[Warn] list %q does not exist or is empty\n", epList)
				// 跳过该列表
				continue
			}
			// 将列表写入纯文本文件，失败时进入分支
			if err := writePlainList(epList, pl.FinalEntries); err != nil {
				// 打印写入错误
				fmt.Printf("[Error] failed to write list %q: %v\n", epList, err)
				// 失败计数加一
				failedCount++
				// 继续处理下一个列表
				continue
			}
			// 打印导出成功的提示
			fmt.Printf("list %q has been generated successfully\n", epList)
		}
	}

	// Generate proto sites
	// 生成 protobuf 格式的 GeoSite
	// 列表总数
	listsCount := len(processor.parsedListByName)
	// 创建 GeoSites，按列表总数预分配容量
	gs := &GeoSites{
		// 存放全部 GeoSite
		Sites: make([]*router.GeoSite, 0, listsCount),
		// 存放列表名到下标的映射
		SiteIdx: make(map[string]int, listsCount),
	}
	// 遍历所有列表
	for siteName, pl := range processor.parsedListByName {
		// 跳过空列表
		if len(pl.FinalEntries) == 0 { // Skip empty lists
			// 继续处理下一个列表
			continue
		}
		// 将列表转换为 GeoSite 并加入
		gs.Sites = append(gs.Sites, makeProtoList(siteName, pl.FinalEntries))
	}
	// Sort proto sites so the generated file is reproducible
	// Go 中 map 的遍历顺序是随机的，因此需按名称排序，保证每次生成的文件完全相同
	slices.SortFunc(gs.Sites, func(a, b *router.GeoSite) int {
		// 按 CountryCode（即列表名）的字典序比较
		return strings.Compare(a.CountryCode, b.CountryCode)
	})
	// 遍历排序后的 GeoSite
	for i := range gs.Sites {
		// 记录每个列表名对应的下标
		gs.SiteIdx[gs.Sites[i].CountryCode] = i
	}

	// Load tasks and generate dat files
	// 加载任务并生成 dat 文件
	// 任务列表
	var tasks []DatTask
	// 未指定任务配置文件
	if *datProfile == "" {
		// 使用默认任务：以 -outputname 为文件名，包含全部列表
		tasks = []DatTask{{Name: *outputName, Mode: ModeAll}}
	} else {
		// 声明块内的错误变量，以便下一行用 "=" 赋值，避免 ":=" 在块内新建同名的 tasks 变量而遮蔽外层的 tasks
		var err error
		// 从配置文件中加载任务
		tasks, err = loadTasks(*datProfile)
		// 加载失败
		if err != nil {
			// 包装并返回错误
			return fmt.Errorf("failed to loadTasks %q: %w", *datProfile, err)
		}
	}
	// 依次执行每个任务
	for _, task := range tasks {
		// 生成 dat 文件，失败时进入分支
		if err := gs.assembleDat(task); err != nil {
			// 打印错误，但不中断其他任务
			fmt.Printf("[Error] failed to assembleDat %q: %v\n", task.Name, err)
			// 失败计数加一
			failedCount++
		}
	}
	// 存在生成失败的文件
	if failedCount > 0 {
		// 返回汇总错误，使程序以非零状态码退出
		return fmt.Errorf("%d output file(s) failed to be generated", failedCount)
	}
	// 全部成功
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
