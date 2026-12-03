// Package dlc 定义了 domain-list-community 项目中各个程序（主程序与 datdump 工具）共享的常量。
package dlc

// 源数据文件中支持的规则类型前缀（即每行 "类型:" 中的 "类型" 部分）
const (
	// RuleTypeDomain：子域名规则，匹配该域名本身及其所有子域名，如 "domain:google.com"；省略类型前缀时默认为此类型
	RuleTypeDomain string = "domain"
	// RuleTypeFullDomain：完整域名规则，仅当域名与之完全相同时才匹配，如 "full:www.google.com"
	RuleTypeFullDomain string = "full"
	// RuleTypeKeyword：关键字规则，只要域名中包含该字符串即匹配，如 "keyword:google"
	RuleTypeKeyword string = "keyword"
	// RuleTypeRegexp：正则表达式规则，域名能被该正则匹配即匹配，如 "regexp:^ad\.example\.com$"
	RuleTypeRegexp string = "regexp"
	// RuleTypeInclude：包含规则，把另一个列表中的规则（可按属性筛选）并入当前列表，如 "include:google"
	RuleTypeInclude string = "include"
)
